use std::sync::Mutex;
use std::sync::atomic::Ordering;
use std::time::Duration;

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
const APP_AUDIO_ACTIVE_DBFS: f64 = -65.0;
const VAD_HANGOVER_FRAMES: usize = 15; // 15 * 20ms = 300ms tail
const APP_HANGOVER_FRAMES: usize = 5; // 5 * 20ms = 100ms tail to absorb app-capture jitter
const MAX_BACKLOG_FRAMES: usize = 2; // 40ms backlog ceiling before dropping stale whole frames
const APP_MAX_BACKLOG_FRAMES: usize = 4; // 80ms ceiling for smooth music playback

/// Owns the non-real-time microphone consumer, WebRTC AEC3, RNNoise denoiser, VAD gate,
/// shared application audio bypass mixer, and libopus encoder.
pub struct CapturePipeline {
    consumer: Option<HeapCons<f32>>,
    render_ref: Option<HeapCons<f32>>,
    app_audio: Option<HeapCons<f32>>,
    aec: EchoCanceller3,
    last_aec_on: bool,
    denoiser: NoiseSuppressor,
    last_denoise_on: bool,
    tx_limiter: BusLimiter,
    encoder: VoiceEncoder,
    frame_scratch: [f32; FRAME_SAMPLES],
    app_scratch: [f32; FRAME_SAMPLES],
    render_scratch: [f32; AEC_FRAME_SAMPLES],
    speaking: bool,
    hangover: usize,
    app_hangover: usize,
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
            tx_limiter: BusLimiter::new(),
            encoder: VoiceEncoder::new()?,
            frame_scratch: [0.0; FRAME_SAMPLES],
            app_scratch: [0.0; FRAME_SAMPLES],
            render_scratch: [0.0; AEC_FRAME_SAMPLES],
            speaking: false,
            hangover: 0,
            app_hangover: 0,
        })
    }

    pub fn attach_consumer(&mut self, consumer: HeapCons<f32>) {
        self.consumer = Some(consumer);
        self.aec.reset();
        self.denoiser.reset();
        let _ = self.encoder.reset();
        self.speaking = false;
        self.hangover = 0;
    }

    pub fn detach_consumer(&mut self) {
        self.consumer = None;
        self.aec.reset();
        self.speaking = false;
        self.hangover = 0;
    }

    pub fn attach_render_ref(&mut self, render_ref: HeapCons<f32>) {
        self.render_ref = Some(render_ref);
        self.aec.reset();
    }

    pub fn detach_render_ref(&mut self) {
        self.render_ref = None;
        self.aec.reset();
    }

    pub fn attach_app_audio(&mut self, app_audio: HeapCons<f32>) {
        self.app_audio = Some(app_audio);
        self.encoder.set_music_mode(true);
    }

    pub fn detach_app_audio(&mut self) {
        self.app_audio = None;
        self.app_scratch.fill(0.0);
        self.app_hangover = 0;
        self.encoder.set_music_mode(false);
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

    /// Pops one 20ms frame from the captured application audio stream into `self.app_scratch`
    /// while keeping latency bounded to <= 80ms. Returns true if a full frame was available.
    fn pop_latest_app_frame(&mut self) -> bool {
        self.app_scratch.fill(0.0);
        let Some(app_cons) = self.app_audio.as_mut() else {
            return false;
        };

        let occupied = app_cons.occupied_len();
        if occupied < FRAME_SAMPLES {
            return false;
        }

        let max_samples = FRAME_SAMPLES * APP_MAX_BACKLOG_FRAMES;
        if occupied > max_samples {
            let excess_frames = (occupied - max_samples) / FRAME_SAMPLES;
            if excess_frames > 0 {
                let _ = app_cons.skip(excess_frames * FRAME_SAMPLES);
            }
        }

        app_cons.pop_slice(&mut self.app_scratch) == FRAME_SAMPLES
    }

    fn drain_backlog(&mut self) {
        if let Some(cons) = self.consumer.as_mut() {
            let n = cons.occupied_len();
            if n > 0 {
                let _ = cons.skip(n);
            }
        }
        self.drain_render_ref();
        self.drain_app_audio();
    }

    fn drain_render_ref(&mut self) {
        if let Some(ref_cons) = self.render_ref.as_mut() {
            let n = ref_cons.occupied_len();
            if n > 0 {
                let _ = ref_cons.skip(n);
            }
        }
    }

    fn drain_app_audio(&mut self) {
        if let Some(app_cons) = self.app_audio.as_mut() {
            let n = app_cons.occupied_len();
            if n > 0 {
                let _ = app_cons.skip(n);
            }
        }
    }

    fn process_aec(&mut self, aec_on: bool, has_app_ref: bool) {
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
        // Include locally shared app audio in the far-end reference so speaker leakage of
        // shared music does not echo back through the microphone.
        for chunk_idx in 0..2 {
            let start = chunk_idx * AEC_FRAME_SAMPLES;
            self.render_scratch.fill(0.0);
            if let Some(ref_cons) = self.render_ref.as_mut() {
                if ref_cons.occupied_len() >= AEC_FRAME_SAMPLES {
                    let _ = ref_cons.pop_slice(&mut self.render_scratch);
                }
            }
            if has_app_ref {
                for (dst, &app_s) in self
                    .render_scratch
                    .iter_mut()
                    .zip(self.app_scratch[start..start + AEC_FRAME_SAMPLES].iter())
                {
                    *dst = (*dst + app_s).clamp(-1.0, 1.0);
                }
            }
            self.aec.analyze_render(&self.render_scratch);

            let mut cap_10ms = [0.0f32; AEC_FRAME_SAMPLES];
            cap_10ms.copy_from_slice(&self.frame_scratch[start..start + AEC_FRAME_SAMPLES]);
            self.aec.process_capture_in_place(&mut cap_10ms);
            self.frame_scratch[start..start + AEC_FRAME_SAMPLES].copy_from_slice(&cap_10ms);
        }
    }

    fn process_mic_dsp(
        &mut self,
        aec_on: bool,
        denoise_on: bool,
        input_muted: bool,
        has_app_ref: bool,
    ) -> (f32, f64) {
        if input_muted {
            self.frame_scratch.fill(0.0);
            self.drain_render_ref();
            return (0.0, -120.0);
        }

        self.process_aec(aec_on, has_app_ref);

        if denoise_on && !self.last_denoise_on {
            self.denoiser.reset();
        }
        self.last_denoise_on = denoise_on;

        let vad_prob = if denoise_on {
            self.denoiser.process_in_place(&mut self.frame_scratch)
        } else {
            0.0
        };
        let level_db = rms_dbfs(&self.frame_scratch);
        (vad_prob, level_db)
    }

    fn step_opus(
        &mut self,
        shared: &SharedState,
        out: &mut [u8],
    ) -> Option<Result<usize, AudioError>> {
        let aec_on = shared.echo_cancellation.load(Ordering::Relaxed);
        let denoise_on = shared.noise_suppression.load(Ordering::Relaxed);
        let input_muted = shared.input_muted.load(Ordering::Relaxed);
        let app_vol = shared.app_audio_volume();

        if input_muted {
            // Muting cuts all outgoing audio completely (both microphone and shared app audio).
            self.drain_backlog();
            self.app_hangover = 0;
            if self.speaking {
                self.speaking = false;
                self.hangover = 0;
                let _ = self.encoder.reset();
                return Some(Ok(0));
            }
            return None;
        }

        let has_mic = self.pop_latest_mic_frame(shared);
        let has_app = if has_mic || self.consumer.is_none() {
            self.pop_latest_app_frame()
        } else {
            false
        };

        if !has_mic && !has_app {
            return None;
        }

        let mic_active = if has_mic {
            let (vad_prob, level_db) = self.process_mic_dsp(aec_on, denoise_on, false, has_app);
            let voice_active = if denoise_on {
                vad_prob >= NEURAL_VAD_THRESHOLD && level_db >= NEURAL_VAD_MIN_DBFS
            } else {
                level_db >= ENERGY_VAD_THRESHOLD_DBFS
            };
            if voice_active {
                self.hangover = VAD_HANGOVER_FRAMES;
            } else if self.hangover > 0 {
                self.hangover -= 1;
            }
            self.hangover > 0
        } else {
            self.frame_scratch.fill(0.0);
            self.hangover = 0;
            false
        };

        let app_signal =
            has_app && app_vol > 0.001 && rms_dbfs(&self.app_scratch) >= APP_AUDIO_ACTIVE_DBFS;
        if app_signal {
            self.app_hangover = APP_HANGOVER_FRAMES;
        } else if self.app_audio.is_none() || app_vol <= 0.001 {
            self.app_hangover = 0;
        } else if self.app_hangover > 0 {
            self.app_hangover -= 1;
        }
        let app_active = self.app_hangover > 0;

        if !mic_active && !app_active {
            if self.speaking {
                self.speaking = false;
                let _ = self.encoder.reset();
                return Some(Ok(0));
            }
            return None;
        }

        let mut mix = [0.0f32; FRAME_SAMPLES];
        match (mic_active, app_active) {
            (true, true) => {
                for ((dst, &mic_s), &app_s) in mix
                    .iter_mut()
                    .zip(self.frame_scratch.iter())
                    .zip(self.app_scratch.iter())
                {
                    *dst = mic_s + app_s * app_vol;
                }
                self.tx_limiter.process_in_place(&mut mix);
            }
            (true, false) => {
                mix = self.frame_scratch;
            }
            (false, true) => {
                // Pure bypassed app audio: never leak idle mic background noise.
                for (dst, &s) in mix.iter_mut().zip(self.app_scratch.iter()) {
                    *dst = s * app_vol;
                }
                self.tx_limiter.process_in_place(&mut mix);
            }
            (false, false) => {}
        }
        self.speaking = true;
        Some(self.encoder.encode_frame(&mix, out))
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
                cap.step_opus(shared, out)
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
            let aec_on = shared.echo_cancellation.load(Ordering::Relaxed);
            let denoise_on = shared.noise_suppression.load(Ordering::Relaxed);
            let input_muted = shared.input_muted.load(Ordering::Relaxed);

            let got_frame = {
                let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                if cap.pop_latest_mic_frame(shared) {
                    let _ = cap.process_mic_dsp(aec_on, denoise_on, input_muted, false);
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
    fn app_audio_bypasses_vad_and_input_mute_cuts_everything() -> Result<(), AudioError> {
        let shared = SharedState::new();
        shared.set_app_audio_volume(0.8);

        let mut pipeline = CapturePipeline::new()?;
        let (mut mic_prod, mic_cons) = HeapRb::<f32>::new(FRAME_SAMPLES * 8).split();
        let (mut app_prod, app_cons) = HeapRb::<f32>::new(FRAME_SAMPLES * 8).split();
        pipeline.attach_consumer(mic_cons);
        pipeline.attach_app_audio(app_cons);

        let mut out = [0u8; 1024];

        // Silent mic + musical tone in app audio -> must still emit non-empty Opus payload.
        let _ = mic_prod.push_slice(&[0.0f32; FRAME_SAMPLES]);
        let _ = app_prod.push_slice(&sine_frame(440.0, 0.3));
        match pipeline.step_opus(&shared, &mut out) {
            Some(Ok(n)) => assert!(n > 0, "expected encoded app audio payload, got {n}"),
            other => panic!("expected opus frame for active app audio, got {other:?}"),
        }

        // Muting must cut ALL outgoing audio (including app audio) with a single 0-byte stop marker.
        shared.input_muted.store(true, Ordering::Relaxed);
        let _ = mic_prod.push_slice(&[0.0f32; FRAME_SAMPLES]);
        let _ = app_prod.push_slice(&sine_frame(440.0, 0.3));
        assert!(
            matches!(pipeline.step_opus(&shared, &mut out), Some(Ok(0))),
            "expected 0-byte end-of-speech transition when muting"
        );

        // Subsequent muted frames with loud app audio must produce nothing and drain rings.
        let _ = mic_prod.push_slice(&[0.0f32; FRAME_SAMPLES]);
        let _ = app_prod.push_slice(&sine_frame(440.0, 0.5));
        assert!(
            pipeline.step_opus(&shared, &mut out).is_none(),
            "muted pipeline must not transmit app audio"
        );
        Ok(())
    }
}
