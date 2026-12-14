use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::SyncSender;
use std::time::{Duration, Instant};

use opus2::{Channels, SoftClip};
use ringbuf::HeapCons;
use ringbuf::traits::{Consumer, Observer};

use crate::aec::{AEC_FRAME_SAMPLES, WebRtcProcessor};
use crate::codec::VoiceEncoder;
use crate::denoise::{Denoiser, NoiseMode, VoiceEstimate};
use crate::device::{MixerEvent, SharedState};
use crate::dsp::{BusLimiter, FRAME_SAMPLES, rms_dbfs};
use crate::error::AudioError;
use crate::leveler::{DEFAULT_TARGET_LUFS, ShortTermProtection};
use crate::mygo::Stats;

const NEURAL_VAD_THRESHOLD: f32 = 0.50;
const NEURAL_VAD_MIN_DBFS: f64 = -52.0;
const ENERGY_VAD_THRESHOLD_DBFS: f64 = -42.0;
const VAD_HANGOVER_FRAMES: usize = 15; // 15 * 20ms = 300ms tail
const APP_HANGOVER_FRAMES: usize = 5; // 5 * 20ms = 100ms tail to absorb app-capture jitter
const MAX_BACKLOG_FRAMES: usize = 2; // 40ms backlog ceiling before dropping stale whole frames
const APP_MAX_BACKLOG_FRAMES: usize = 4; // 80ms ceiling for smooth music playback
const APP_MIC_STALL_FALLBACK: Duration = Duration::from_millis(30); // tick app audio solo if mic stalls > 1.5 frames
const SILENCE_END_TIMEOUT: Duration = Duration::from_millis(60); // emit end-of-speech if both producers stop producing frames

struct AppAudio {
    consumer: HeapCons<[f32; 2]>,
    alive: Arc<AtomicBool>,
    encoder: VoiceEncoder,
    clip: SoftClip,
    samples: [[f32; 2]; FRAME_SAMPLES],
    primed: bool,
    hangover: usize,
}

impl AppAudio {
    fn read(&mut self, has_mic_frame: bool) -> bool {
        let queued = self.consumer.occupied_len() / FRAME_SAMPLES;
        if queued == 0 {
            if has_mic_frame {
                self.hangover = self.hangover.saturating_sub(1);
            }
            self.primed = self.hangover > 0;
            if has_mic_frame && self.primed {
                self.samples.fill([0.0; 2]);
                return true;
            }
            return false;
        }
        // Keep one frame in reserve when the microphone drives the independent app clock.
        let wait =
            has_mic_frame && !self.primed && queued == 1 && self.alive.load(Ordering::Acquire);
        self.primed = true;
        if wait {
            return false;
        }
        self.consumer
            .skip(queued.saturating_sub(APP_MAX_BACKLOG_FRAMES) * FRAME_SAMPLES);
        self.consumer.pop_slice(&mut self.samples);
        if self.samples.as_flattened().iter().any(|&v| v != 0.0) {
            self.hangover = APP_HANGOVER_FRAMES;
        } else {
            self.hangover = self.hangover.saturating_sub(1);
        }
        self.hangover > 0
    }
}

#[derive(Default)]
struct MicLeveler {
    agc: Option<Box<WebRtcProcessor>>,
    protection: ShortTermProtection,
}

impl MicLeveler {
    fn process_in_place(
        &mut self,
        samples: &mut [f32; FRAME_SAMPLES],
        volume: f32,
        target_lufs: f64,
    ) {
        let agc = self
            .agc
            .get_or_insert_with(|| Box::new(WebRtcProcessor::mic_agc()));
        for frame in samples.as_chunks_mut::<AEC_FRAME_SAMPLES>().0 {
            agc.process_capture_in_place(frame);
        }
        apply_volume(samples, volume);
        self.protection.process_in_place(samples, target_lufs);
    }
}

fn apply_volume(samples: &mut [f32], volume: f32) {
    for sample in samples {
        *sample *= volume;
    }
}

/// Owns the non-real-time microphone consumer, WebRTC AEC3, denoiser, VAD gate,
/// shared application audio bypass mixer, and libopus encoder.
pub struct CapturePipeline {
    consumer: Option<HeapCons<f32>>,
    render_ref: Option<HeapCons<f32>>,
    app_audio: Option<AppAudio>,
    webrtc: Option<WebRtcProcessor>,
    echo_enabled: bool,
    denoiser: Denoiser,
    noise: NoiseMode,
    mic_leveler: Option<MicLeveler>,
    pub target_lufs: f64,
    monitor: Option<SyncSender<MixerEvent>>,
    mic_limiter: BusLimiter,
    encoder: VoiceEncoder,
    frame_scratch: [f32; FRAME_SAMPLES],
    render_scratch: [f32; AEC_FRAME_SAMPLES],
    speaking: bool,
    hangover: usize,
    last_mic_at: Option<Instant>,
    mic_level_dbfs: Option<f64>,
    estimate: VoiceEstimate,
    last_tx_at: Option<Instant>,
}

impl CapturePipeline {
    pub fn new() -> Result<Self, AudioError> {
        Ok(Self {
            consumer: None,
            render_ref: None,
            app_audio: None,
            webrtc: None,
            echo_enabled: true,
            denoiser: Denoiser::Bypass,
            noise: NoiseMode::RnNoise,
            mic_leveler: None,
            target_lufs: DEFAULT_TARGET_LUFS,
            monitor: None,
            mic_limiter: BusLimiter::new(),
            encoder: VoiceEncoder::new()?,
            frame_scratch: [0.0; FRAME_SAMPLES],
            render_scratch: [0.0; AEC_FRAME_SAMPLES],
            speaking: false,
            hangover: 0,
            last_mic_at: None,
            mic_level_dbfs: None,
            estimate: VoiceEstimate::None,
            last_tx_at: None,
        })
    }

    pub fn attach_consumer(&mut self, consumer: HeapCons<f32>) {
        self.mic_level_dbfs = None;
        self.consumer = Some(consumer);
        self.last_mic_at = Some(Instant::now());
        self.webrtc = None;
        self.denoiser = Denoiser::new(self.noise);
        self.reset_mic_gain();
        let _ = self.encoder.reset();
        self.hangover = 0;
    }

    pub fn detach_consumer(&mut self) {
        self.consumer = None;
        self.denoiser = Denoiser::Bypass;
        self.reset_mic_gain();
        self.last_mic_at = None;
        self.webrtc = None;
        self.speaking = false;
        self.hangover = 0;
        self.last_tx_at = None;
    }

    pub fn attach_render_ref(&mut self, render_ref: HeapCons<f32>) {
        self.render_ref = Some(render_ref);
        self.webrtc = None;
    }

    pub fn detach_render_ref(&mut self) {
        self.render_ref = None;
        self.webrtc = None;
    }

    pub fn attach_app_audio(
        &mut self,
        consumer: HeapCons<[f32; 2]>,
        alive: Arc<AtomicBool>,
    ) -> Result<(), AudioError> {
        self.app_audio = Some(AppAudio {
            consumer,
            alive,
            encoder: VoiceEncoder::music()?,
            clip: SoftClip::new(Channels::Stereo),
            samples: [[0.0; 2]; FRAME_SAMPLES],
            primed: false,
            hangover: 0,
        });
        Ok(())
    }

    pub fn detach_app_audio(&mut self) {
        self.app_audio = None;
        let _ = self.encoder.reset();
    }

    /// Drops excess whole frames if capture fell behind, keeping microphone latency real-time,
    /// then pops one 20ms (960-sample) frame into `self.frame_scratch`.
    fn pop_latest_mic_frame(&mut self, shared: &SharedState) -> bool {
        let Some(cons) = self.consumer.as_mut() else {
            return false;
        };

        let occupied = cons.occupied_len();
        if occupied < FRAME_SAMPLES {
            return false;
        }

        let max_samples = FRAME_SAMPLES * MAX_BACKLOG_FRAMES;
        if occupied > max_samples {
            let excess_frames = (occupied - max_samples) / FRAME_SAMPLES;
            if excess_frames > 0 {
                let skipped = cons.skip(excess_frames * FRAME_SAMPLES);
                if skipped > 0 {
                    shared.stats.inc_capture_drop();
                }
            }
        }

        cons.pop_slice(&mut self.frame_scratch) == FRAME_SAMPLES
    }

    fn drain_backlog(&mut self) {
        if let Some(cons) = self.consumer.as_mut() {
            let n = cons.occupied_len();
            if n > 0 {
                let _ = cons.skip(n);
            }
        }
        self.drain_render_ref();
        if let Some(app) = self.app_audio.as_mut() {
            app.consumer.skip(app.consumer.occupied_len());
            app.primed = false;
            app.hangover = 0;
        }
    }

    fn drain_render_ref(&mut self) {
        if let Some(ref_cons) = self.render_ref.as_mut() {
            let n = ref_cons.occupied_len();
            if n > 0 {
                let _ = ref_cons.skip(n);
            }
        }
    }

    // Discard delayed samples before switching between local monitoring, mute and transmission.
    pub fn reset_mic(&mut self) {
        self.webrtc = None;
        self.denoiser.reset();
        self.reset_mic_gain();
        self.mic_level_dbfs = None;
        self.hangover = 0;
        if let Some(input) = &mut self.consumer {
            input.skip(input.occupied_len());
        }
    }

    pub fn set_monitor(&mut self, sink: Option<SyncSender<MixerEvent>>) {
        self.reset_mic();
        self.monitor = sink;
    }

    pub fn set_noise(&mut self, mode: NoiseMode) {
        if self.noise != mode {
            if self.consumer.is_some() {
                self.denoiser = Denoiser::new(mode);
            }
            self.mic_level_dbfs = None;
            self.hangover = 0;
            if self.noise == NoiseMode::WebRtc || mode == NoiseMode::WebRtc {
                self.webrtc = None;
            }
            self.noise = mode;
        }
    }

    pub fn set_echo(&mut self, enabled: bool) {
        if self.echo_enabled != enabled {
            self.webrtc = None;
            self.drain_render_ref();
            self.echo_enabled = enabled;
        }
    }

    pub fn set_mic_leveling(&mut self, enabled: bool) {
        if self.mic_leveler.is_some() != enabled {
            self.mic_leveler = enabled.then(MicLeveler::default);
            self.mic_limiter = BusLimiter::new();
        }
    }

    fn reset_mic_gain(&mut self) {
        self.mic_leveler = self.mic_leveler.is_some().then(MicLeveler::default);
        self.mic_limiter = BusLimiter::new();
    }

    fn process_webrtc(&mut self) {
        let suppress = self.noise == NoiseMode::WebRtc;
        if !self.echo_enabled {
            self.drain_render_ref();
            if !suppress {
                return;
            }
        }
        let processor = self
            .webrtc
            .get_or_insert_with(|| WebRtcProcessor::new(self.echo_enabled, suppress));
        // Keep far-end reference fresh within the same 40ms window as capture.
        if let Some(ref_cons) = self.render_ref.as_mut() {
            let max_ref = FRAME_SAMPLES * MAX_BACKLOG_FRAMES;
            let occ = ref_cons.occupied_len();
            if occ > max_ref {
                let skip_chunks = (occ - max_ref) / AEC_FRAME_SAMPLES;
                if skip_chunks > 0 {
                    let _ = ref_cons.skip(skip_chunks * AEC_FRAME_SAMPLES);
                }
            }
        }

        // Process the 20ms frame as two 10ms AEC3 frames before neural denoising.
        // Use only the hardware-clocked CPAL playback reference so unaligned app capture never
        // corrupts remote-voice echo cancellation.
        const { assert!(FRAME_SAMPLES.is_multiple_of(AEC_FRAME_SAMPLES)) };
        for frame in self.frame_scratch.as_chunks_mut::<AEC_FRAME_SAMPLES>().0 {
            self.render_scratch.fill(0.0);
            if let Some(ref_cons) = self.render_ref.as_mut() {
                if ref_cons.occupied_len() >= AEC_FRAME_SAMPLES {
                    let _ = ref_cons.pop_slice(&mut self.render_scratch);
                }
            }
            if self.echo_enabled {
                processor.analyze_render(&self.render_scratch);
            }

            processor.process_capture_in_place(frame);
        }
    }

    pub fn update_stats(&self, stats: &mut Stats, diagnostics: bool, now: Instant) {
        if (!diagnostics && self.monitor.is_none())
            || self.mic_level_dbfs.is_none()
            || self
                .last_mic_at
                .is_none_or(|t| now.saturating_duration_since(t) >= SILENCE_END_TIMEOUT)
        {
            return;
        }
        stats.mic_level_dbfs = self.mic_level_dbfs;
        if !diagnostics {
            return;
        }
        match self.estimate {
            VoiceEstimate::Probability(p) => stats.speech_probability = Some(p.into()),
            VoiceEstimate::LocalSnr(db) => stats.local_snr_db = Some(db.into()),
            VoiceEstimate::None => {}
        }
        if self.echo_enabled && self.render_ref.is_some() {
            if let Some(apm) = &self.webrtc {
                (stats.echo_reduction_db, stats.echo_delay_ms) = apm.metrics();
            }
        }
    }

    fn process_mic_dsp(&mut self, shared: &SharedState) -> bool {
        if shared.input_muted.load(Ordering::Relaxed) {
            self.frame_scratch.fill(0.0);
            self.drain_render_ref();
            return false;
        }

        self.process_webrtc();
        self.estimate = self.denoiser.process_in_place(&mut self.frame_scratch);
        let volume = shared.input_volume();
        if let Some(leveler) = &mut self.mic_leveler {
            leveler.process_in_place(&mut self.frame_scratch, volume, self.target_lufs);
        } else {
            apply_volume(&mut self.frame_scratch, volume);
        }
        self.mic_limiter.process_in_place(&mut self.frame_scratch);
        let level_db = rms_dbfs(&self.frame_scratch);
        let diagnostics = shared.stats.enabled();
        self.mic_level_dbfs = (diagnostics || self.monitor.is_some()).then_some(level_db);
        let active = match self.estimate {
            VoiceEstimate::Probability(p) => {
                p >= NEURAL_VAD_THRESHOLD && level_db >= NEURAL_VAD_MIN_DBFS
            }
            VoiceEstimate::LocalSnr(db) => db >= 0.0 && level_db >= NEURAL_VAD_MIN_DBFS,
            VoiceEstimate::None => level_db >= ENERGY_VAD_THRESHOLD_DBFS,
        };
        self.hangover = if active {
            VAD_HANGOVER_FRAMES
        } else {
            self.hangover.saturating_sub(1)
        };
        self.hangover > 0 && volume > 0.0
    }

    fn finish_talkspurt(&mut self) -> Option<Result<usize, AudioError>> {
        self.hangover = 0;
        self.last_tx_at = None;
        if self.speaking {
            self.speaking = false;
            self.mic_limiter = BusLimiter::new();
            let _ = self.encoder.reset();
            if let Some(app) = self.app_audio.as_mut() {
                let _ = app.encoder.reset();
                app.clip = SoftClip::new(Channels::Stereo);
            }
            return Some(Ok(0));
        }
        None
    }

    pub fn step_opus_at(
        &mut self,
        shared: &SharedState,
        out: &mut [u8],
        now: Instant,
    ) -> Option<Result<usize, AudioError>> {
        if self.app_audio.as_ref().is_some_and(|app| {
            !app.alive.load(Ordering::Acquire) && app.consumer.occupied_len() < FRAME_SAMPLES
        }) {
            self.detach_app_audio();
        }

        let input_muted = shared.input_muted.load(Ordering::Relaxed);
        let app_vol = shared.app_audio_volume();

        if input_muted {
            self.mic_level_dbfs = None;
            // Muting cuts all outgoing audio completely (both microphone and shared app audio).
            self.drain_backlog();
            return self.finish_talkspurt();
        }

        let has_mic = self.pop_latest_mic_frame(shared);
        if has_mic {
            self.last_mic_at = Some(now);
        }

        // Normally tick app audio in lockstep with the 20ms mic clock; if no mic is attached
        // or the mic stream stalls, let app audio tick independently so music never freezes.
        let mic_stalled = self.consumer.is_none()
            || self
                .last_mic_at
                .is_none_or(|t| now.saturating_duration_since(t) >= APP_MIC_STALL_FALLBACK);
        let app = self.app_audio.as_mut().filter(|_| has_mic || mic_stalled);
        let app_active = app.is_some_and(|app| app.read(has_mic)) && app_vol > 0.0;
        if !has_mic && !app_active {
            if self.speaking
                && self
                    .last_tx_at
                    .is_some_and(|t| now.saturating_duration_since(t) >= SILENCE_END_TIMEOUT)
            {
                return self.finish_talkspurt();
            }
            return None;
        }

        let mic_active = if has_mic {
            let active = self.process_mic_dsp(shared);
            if let Some(sink) = &self.monitor {
                let _ = sink.try_send(MixerEvent::Pcm {
                    speaker_key: 0,
                    samples: self.frame_scratch.to_vec(),
                });
                false
            } else {
                active
            }
        } else {
            self.hangover = 0;
            false
        };

        if !mic_active && !app_active {
            return self.finish_talkspurt();
        }
        if !mic_active {
            self.frame_scratch.fill(0.0);
        }
        self.speaking = true;
        self.last_tx_at = Some(now);
        // Keep one encoder history for the entire share, including pauses in the music.
        if let Some(app) = self.app_audio.as_mut() {
            for (pair, &mic) in app.samples.iter_mut().zip(&self.frame_scratch) {
                for sample in pair {
                    *sample = if app_active {
                        *sample * app_vol + mic
                    } else {
                        mic
                    };
                }
            }
            let stereo = app.samples.as_flattened_mut();
            app.clip.apply(stereo);
            Some(app.encoder.encode_frame(stereo, out))
        } else {
            Some(self.encoder.encode_frame(&self.frame_scratch, out))
        }
    }

    pub fn step_pcm(
        &mut self,
        shared: &SharedState,
        out: &mut [u8],
    ) -> Option<Result<usize, AudioError>> {
        if !self.pop_latest_mic_frame(shared) {
            return None;
        }
        self.last_mic_at = Some(Instant::now());
        self.process_mic_dsp(shared);
        for (bytes, sample) in out
            .as_chunks_mut::<4>()
            .0
            .iter_mut()
            .zip(&self.frame_scratch)
        {
            *bytes = sample.to_le_bytes();
        }
        Some(Ok(FRAME_SAMPLES * 4))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::mixer::SpeakerMixer;
    use crate::stats::AtomicStats;
    use ringbuf::HeapRb;
    use ringbuf::traits::{Producer, Split};
    use std::f32::consts::TAU;

    fn sine_frame(freq_hz: f32, amp: f32) -> [f32; FRAME_SAMPLES] {
        let mut frame = [0.0f32; FRAME_SAMPLES];
        for (i, sample) in frame.iter_mut().enumerate() {
            *sample = (TAU * freq_hz * (i as f32) / 48_000.0).sin() * amp;
        }
        frame
    }

    #[test]
    fn app_audio_bypasses_vad_decodes_signal_and_mute_cuts_everything() -> Result<(), AudioError> {
        let shared = SharedState::new();
        shared.set_app_audio_volume(0.8);

        let mut pipeline = CapturePipeline::new()?;
        let (mut mic, mic_cons) = HeapRb::new(FRAME_SAMPLES * 2).split();
        let (mut app, app_cons) = HeapRb::new(FRAME_SAMPLES * 2).split();
        pipeline.attach_consumer(mic_cons);
        pipeline.attach_app_audio(app_cons, Arc::new(AtomicBool::new(true)))?;
        let mut now = Instant::now();
        let mut tick = |out: &mut [u8]| {
            mic.push_slice(&[0.0; FRAME_SAMPLES]);
            now += Duration::from_millis(20);
            pipeline.step_opus_at(&shared, out, now).transpose()
        };

        // Opposite channels would cancel if either capture or playback collapsed to mono.
        let music = sine_frame(440.0, 0.3).map(|v| [v, -v]);
        let mut out = [0; 1024];
        app.push_slice(&music);
        assert_eq!(tick(&mut out)?, None);
        app.push_slice(&music);
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        // The second tick must use the reserve even when the producer is a frame late.
        for seq in 0..2 {
            let Some(n) = tick(&mut out)? else {
                panic!("missing music packet")
            };
            assert!(n > 0);
            mixer.push_opus(
                1,
                seq,
                i64::from(seq) * 20_000,
                crate::mygo::SpeakerGain::UNITY,
                &out[..n],
                &stats,
            );
        }
        let mut decoded = [[0.0; 2]; FRAME_SAMPLES];
        assert!(mixer.mix_into(&mut decoded, false, true, 1.0, &stats));
        assert!(rms_dbfs(decoded.as_flattened()) > -30.0);
        assert!(decoded.iter().map(|[l, r]| l * r).sum::<f32>() < 0.0);

        for _ in 0..=APP_HANGOVER_FRAMES {
            app.push_slice(&[[0.0001; 2]; FRAME_SAMPLES]);
            assert!(tick(&mut out)?.is_some_and(|n| n > 0));
        }
        shared.input_muted.store(true, Ordering::Relaxed);
        app.push_slice(&music);
        assert_eq!(tick(&mut out)?, Some(0));
        app.push_slice(&music);
        assert_eq!(tick(&mut out)?, None);
        Ok(())
    }

    #[test]
    fn monitor_plays_processed_gain_locally_without_transmitting() -> Result<(), AudioError> {
        let state = SharedState::new();
        let mut cap = CapturePipeline::new()?;
        cap.set_echo(false);
        cap.set_noise(NoiseMode::Off);
        let (mut mic, input) = HeapRb::new(FRAME_SAMPLES).split();
        cap.attach_consumer(input);
        let (tx, rx) = std::sync::mpsc::sync_channel(1);
        cap.set_monitor(Some(tx));
        let frame = sine_frame(440.0, 0.02);
        let mut out = [0; 484];
        for gain in [1.0, 2.0, 10.0] {
            state.set_input_volume(gain);
            mic.push_slice(&frame);
            assert!(cap.step_opus_at(&state, &mut out, Instant::now()).is_none());
            let Ok(MixerEvent::Pcm {
                speaker_key: 0,
                samples,
            }) = rx.try_recv()
            else {
                panic!("missing local monitor frame")
            };
            let measured = rms_dbfs(&samples) - rms_dbfs(&frame);
            assert!((measured - 20.0 * f64::from(gain).log10()).abs() < 0.01);
        }
        mic.push_slice(&frame);
        cap.set_monitor(None);
        assert!(cap.step_opus_at(&state, &mut out, Instant::now()).is_none());
        Ok(())
    }

    #[test]
    fn mic_agc_protects_after_manual_gain_without_shifting_samples() -> Result<(), AudioError> {
        let shared = SharedState::new();
        shared.set_input_volume(4.0);
        let mut cap = CapturePipeline::new()?;
        cap.set_echo(false);
        cap.set_noise(NoiseMode::Off);
        cap.set_mic_leveling(true);
        let (mut mic, input) = HeapRb::new(FRAME_SAMPLES).split();
        cap.attach_consumer(input);
        let mut process = |cap: &mut CapturePipeline,
                           frame: &[f32]|
         -> Result<[f32; FRAME_SAMPLES], AudioError> {
            assert_eq!(mic.push_slice(frame), FRAME_SAMPLES);
            let mut out = [0; FRAME_SAMPLES * 4];
            assert_eq!(
                cap.step_pcm(&shared, &mut out).transpose()?,
                Some(out.len())
            );
            let bytes = out.as_chunks::<4>().0;
            Ok(std::array::from_fn(|i| f32::from_le_bytes(bytes[i])))
        };
        let mut impulses = [0.0; FRAME_SAMPLES];
        impulses[31] = 0.5;
        impulses[712] = -0.5;
        for (sample, original) in process(&mut cap, &impulses)?.into_iter().zip(impulses) {
            assert_eq!(sample != 0.0, original != 0.0);
            assert!(sample.abs() <= 0.892);
        }

        let loud = sine_frame(500.0, 0.2);
        let protected = process(&mut cap, &loud)?;
        assert!((rms_dbfs(&protected) - (DEFAULT_TARGET_LUFS + 6.0)).abs() < 0.2);
        cap.set_mic_leveling(false);
        assert_eq!(process(&mut cap, &loud)?, loud.map(|x| x * 4.0));
        Ok(())
    }

    #[test]
    fn diagnostics_follow_the_active_denoiser() -> Result<(), AudioError> {
        let shared = SharedState::new();
        shared.stats.set_enabled(true);
        let mut cap = CapturePipeline::new()?;
        cap.set_echo(false);
        let (mut mic, input) = HeapRb::new(FRAME_SAMPLES).split();
        cap.attach_consumer(input);
        let mut out = [0; FRAME_SAMPLES * 4];
        for mode in [
            NoiseMode::RnNoise,
            NoiseMode::DeepFilterNet3,
            NoiseMode::Off,
        ] {
            cap.set_noise(mode);
            mic.push_slice(&sine_frame(440.0, 0.01));
            cap.step_pcm(&shared, &mut out).transpose()?;
            let mut stats = shared.stats.snapshot();
            let Some(captured) = cap.last_mic_at else {
                panic!("missing microphone timestamp");
            };
            cap.update_stats(&mut stats, true, captured);
            assert_eq!(
                stats.speech_probability.is_some(),
                mode == NoiseMode::RnNoise
            );
            assert_eq!(
                stats.local_snr_db.is_some(),
                mode == NoiseMode::DeepFilterNet3
            );
        }
        Ok(())
    }

    #[test]
    fn mic_gain_opens_gate_and_share_keeps_stereo_across_pauses() -> Result<(), AudioError> {
        let state = SharedState::new();
        state.stats.set_enabled(true);
        state.set_input_volume(2.0);
        let mut cap = CapturePipeline::new()?;
        cap.set_echo(false);
        cap.set_noise(NoiseMode::Off);
        let (mut mic, input) = HeapRb::new(FRAME_SAMPLES).split();
        let (mut app, music) = HeapRb::new(FRAME_SAMPLES * 2).split();
        cap.attach_consumer(input);
        cap.attach_app_audio(music, Arc::new(AtomicBool::new(true)))?;
        let mut out = [0; 484];
        let mut now = Instant::now();
        for tick in 0..12 {
            now += Duration::from_millis(20);
            mic.push_slice(&sine_frame(440.0, 0.01));
            if tick < 2 || tick == 11 {
                app.push_slice(&[[0.1; 2]; FRAME_SAMPLES]);
            }
            let n = cap
                .step_opus_at(&state, &mut out, now)
                .transpose()?
                .unwrap_or_default();
            assert!(n > 0 && opus2::packet::get_nb_channels(&out[..n])? == Channels::Stereo);
        }
        let mut stats = state.stats.snapshot();
        cap.update_stats(&mut stats, true, now);
        assert!(stats.mic_level_dbfs.is_some());
        assert_eq!(stats.speech_probability, None);
        assert_eq!(stats.echo_reduction_db, None);
        cap.detach_app_audio();
        let (mut replacement, input) = HeapRb::new(FRAME_SAMPLES).split();
        cap.attach_consumer(input);
        replacement.push_slice(&[0.0; FRAME_SAMPLES]);
        assert_eq!(
            cap.step_opus_at(&state, &mut out, now).transpose()?,
            Some(0)
        );
        Ok(())
    }

    #[test]
    fn stalled_mic_does_not_starve_app_audio_and_dead_worker_restores_voice_mode()
    -> Result<(), AudioError> {
        let shared = SharedState::new();
        shared.set_app_audio_volume(0.7);

        let mut pipeline = CapturePipeline::new()?;
        let (_mic_prod, mic_cons) = HeapRb::<f32>::new(FRAME_SAMPLES * 8).split();
        let (mut app_prod, app_cons) = HeapRb::<[f32; 2]>::new(FRAME_SAMPLES * 8).split();
        let alive = Arc::new(AtomicBool::new(true));
        pipeline.attach_consumer(mic_cons);
        pipeline.attach_app_audio(app_cons, Arc::clone(&alive))?;

        let mut out = [0u8; 1024];
        let t_stalled = Instant::now() + APP_MIC_STALL_FALLBACK + Duration::from_millis(5);

        // Mic is attached but produces zero frames; after stall fallback, app audio must still send.
        app_prod.push_slice(&sine_frame(523.25, 0.35).map(|v| [v; 2]));
        match pipeline.step_opus_at(&shared, &mut out, t_stalled) {
            Some(Ok(n)) => assert!(n > 0, "expected app audio frame during mic stall"),
            other => panic!("expected app audio frame during mic stall, got {other:?}"),
        }

        // Simulate target app exiting (worker marks alive=false) and both rings going dry.
        alive.store(false, Ordering::Release);
        let t_end = t_stalled + SILENCE_END_TIMEOUT + Duration::from_millis(5);
        assert!(
            matches!(pipeline.step_opus_at(&shared, &mut out, t_end), Some(Ok(0))),
            "expected end-of-speech marker once both streams stop producing frames"
        );
        assert!(
            pipeline.app_audio.is_none(),
            "dead app worker must restore Opus voice mode automatically"
        );
        Ok(())
    }
}
