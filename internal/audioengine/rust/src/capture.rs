use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use opus2::{Channels, SoftClip};
use ringbuf::HeapCons;
use ringbuf::traits::{Consumer, Observer};

use crate::aec::{AEC_FRAME_SAMPLES, EchoCanceller3};
use crate::codec::VoiceEncoder;
use crate::denoise::NoiseSuppressor;
use crate::device::SharedState;
use crate::dsp::{BusLimiter, FRAME_SAMPLES, rms_dbfs};
use crate::error::AudioError;
use crate::mygo::{Context, Error};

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

/// Owns the non-real-time microphone consumer, WebRTC AEC3, RNNoise denoiser, VAD gate,
/// shared application audio bypass mixer, and libopus encoder.
pub struct CapturePipeline {
    consumer: Option<HeapCons<f32>>,
    render_ref: Option<HeapCons<f32>>,
    app_audio: Option<AppAudio>,
    aec: EchoCanceller3,
    last_aec_on: bool,
    denoiser: NoiseSuppressor,
    last_denoise_on: bool,
    mic_limiter: BusLimiter,
    encoder: VoiceEncoder,
    frame_scratch: [f32; FRAME_SAMPLES],
    render_scratch: [f32; AEC_FRAME_SAMPLES],
    speaking: bool,
    hangover: usize,
    last_mic_at: Option<Instant>,
    last_tx_at: Option<Instant>,
}

impl CapturePipeline {
    pub fn new() -> Result<Self, AudioError> {
        Ok(Self {
            consumer: None,
            render_ref: None,
            app_audio: None,
            aec: EchoCanceller3::new(),
            last_aec_on: true,
            denoiser: NoiseSuppressor::new(),
            last_denoise_on: true,
            mic_limiter: BusLimiter::new(),
            encoder: VoiceEncoder::new()?,
            frame_scratch: [0.0; FRAME_SAMPLES],
            render_scratch: [0.0; AEC_FRAME_SAMPLES],
            speaking: false,
            hangover: 0,
            last_mic_at: None,
            last_tx_at: None,
        })
    }

    pub fn attach_consumer(&mut self, consumer: HeapCons<f32>) {
        self.consumer = Some(consumer);
        self.last_mic_at = Some(Instant::now());
        self.aec.reset();
        self.denoiser.reset();
        self.mic_limiter = BusLimiter::new();
        let _ = self.encoder.reset();
        self.hangover = 0;
    }

    pub fn detach_consumer(&mut self) {
        self.consumer = None;
        self.last_mic_at = None;
        self.aec.reset();
        self.speaking = false;
        self.hangover = 0;
        self.last_tx_at = None;
    }

    pub fn attach_render_ref(&mut self, render_ref: HeapCons<f32>) {
        self.render_ref = Some(render_ref);
        self.aec.reset();
    }

    pub fn detach_render_ref(&mut self) {
        self.render_ref = None;
        self.aec.reset();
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

    fn process_aec(&mut self, aec_on: bool) {
        if !aec_on {
            self.last_aec_on = false;
            self.drain_render_ref();
            return;
        }
        if !self.last_aec_on {
            self.aec.reset();
            self.drain_render_ref();
        }
        self.last_aec_on = true;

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

        // Process the 20ms frame as two 10ms AEC3 frames before non-linear RNNoise denoising.
        // Use only the hardware-clocked CPAL playback reference so unaligned app capture never
        // corrupts remote-voice echo cancellation.
        for chunk_idx in 0..2 {
            let start = chunk_idx * AEC_FRAME_SAMPLES;
            self.render_scratch.fill(0.0);
            if let Some(ref_cons) = self.render_ref.as_mut() {
                if ref_cons.occupied_len() >= AEC_FRAME_SAMPLES {
                    let _ = ref_cons.pop_slice(&mut self.render_scratch);
                }
            }
            self.aec.analyze_render(&self.render_scratch);

            let mut cap_10ms = [0.0f32; AEC_FRAME_SAMPLES];
            cap_10ms.copy_from_slice(&self.frame_scratch[start..start + AEC_FRAME_SAMPLES]);
            self.aec.process_capture_in_place(&mut cap_10ms);
            self.frame_scratch[start..start + AEC_FRAME_SAMPLES].copy_from_slice(&cap_10ms);
        }
    }

    fn process_mic_dsp(&mut self, shared: &SharedState) -> bool {
        if shared.input_muted.load(Ordering::Relaxed) {
            self.frame_scratch.fill(0.0);
            self.drain_render_ref();
            return false;
        }

        self.process_aec(shared.echo_cancellation.load(Ordering::Relaxed));

        let denoise_on = shared.noise_suppression.load(Ordering::Relaxed);
        if denoise_on && !self.last_denoise_on {
            self.denoiser.reset();
        }
        self.last_denoise_on = denoise_on;

        let vad_prob = if denoise_on {
            self.denoiser.process_in_place(&mut self.frame_scratch)
        } else {
            0.0
        };
        let volume = shared.input_volume();
        for sample in &mut self.frame_scratch {
            *sample *= volume;
        }
        self.mic_limiter.process_in_place(&mut self.frame_scratch);
        let level_db = rms_dbfs(&self.frame_scratch);
        let active = if denoise_on {
            vad_prob >= NEURAL_VAD_THRESHOLD && level_db >= NEURAL_VAD_MIN_DBFS
        } else {
            level_db >= ENERGY_VAD_THRESHOLD_DBFS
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

    fn step_opus_at(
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
            self.process_mic_dsp(shared)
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

    /// Blocks until a voiced or app-audio Opus frame (> 0) or end-of-speech transition (0) is produced.
    pub fn read_opus(
        capture: &Mutex<Self>,
        shared: &SharedState,
        ctx: &Context,
        out: &mut [u8],
    ) -> Result<usize, Error> {
        loop {
            ctx.check()?;
            let result = {
                let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                cap.step_opus_at(shared, out, Instant::now())
            };

            match result {
                Some(res) => return res.map_err(Into::into),
                None => ctx.sleep(Duration::from_millis(2))?,
            }
        }
    }

    /// Blocks until the next 20ms mono f32 LE frame is written into `out`.
    pub fn read_pcm(
        capture: &Mutex<Self>,
        shared: &SharedState,
        ctx: &Context,
        out: &mut [u8],
    ) -> Result<usize, Error> {
        let required_bytes = FRAME_SAMPLES * 4;
        loop {
            ctx.check()?;
            let got_frame = {
                let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                if cap.pop_latest_mic_frame(shared) {
                    cap.process_mic_dsp(shared);
                    for (i, sample) in cap.frame_scratch.iter().enumerate() {
                        let off = i * 4;
                        out[off..off + 4].copy_from_slice(&sample.to_le_bytes());
                    }
                    true
                } else {
                    false
                }
            };

            if got_frame {
                return Ok(required_bytes);
            }
            ctx.sleep(Duration::from_millis(2))?;
        }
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
            mixer.push_opus(1, seq, i64::from(seq) * 20_000, &out[..n], &stats)?;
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
    fn mic_gain_opens_gate_and_share_keeps_stereo_across_pauses() -> Result<(), AudioError> {
        let state = SharedState::new();
        state.echo_cancellation.store(false, Ordering::Relaxed);
        state.noise_suppression.store(false, Ordering::Relaxed);
        state.set_input_volume(2.0);
        let mut cap = CapturePipeline::new()?;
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
