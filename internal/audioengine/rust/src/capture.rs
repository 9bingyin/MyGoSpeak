use std::sync::Mutex;
use std::sync::atomic::Ordering;
use std::time::Duration;

use ringbuf::HeapCons;
use ringbuf::traits::{Consumer, Observer};

use crate::aec::{AEC_FRAME_SAMPLES, EchoCanceller3};
use crate::codec::VoiceEncoder;
use crate::denoise::NoiseSuppressor;
use crate::device::SharedState;
use crate::dsp::{FRAME_SAMPLES, rms_dbfs};
use crate::error::AudioError;
use crate::mygo::{Context, Error};

const NEURAL_VAD_THRESHOLD: f32 = 0.50;
const NEURAL_VAD_MIN_DBFS: f64 = -52.0;
const ENERGY_VAD_THRESHOLD_DBFS: f64 = -42.0;
const VAD_HANGOVER_FRAMES: usize = 15; // 15 * 20ms = 300ms tail
const MAX_BACKLOG_FRAMES: usize = 2; // 40ms backlog ceiling before dropping stale whole frames

/// Owns the non-real-time microphone consumer, WebRTC AEC3, RNNoise denoiser, VAD gate, and libopus encoder.
pub struct CapturePipeline {
    consumer: Option<HeapCons<f32>>,
    render_ref: Option<HeapCons<f32>>,
    aec: EchoCanceller3,
    last_aec_on: bool,
    denoiser: NoiseSuppressor,
    last_denoise_on: bool,
    encoder: VoiceEncoder,
    frame_scratch: [f32; FRAME_SAMPLES],
    render_scratch: [f32; AEC_FRAME_SAMPLES],
    speaking: bool,
    hangover: usize,
}

impl CapturePipeline {
    pub fn new() -> Result<Self, AudioError> {
        Ok(Self {
            consumer: None,
            render_ref: None,
            aec: EchoCanceller3::new(),
            last_aec_on: true,
            denoiser: NoiseSuppressor::new(),
            last_denoise_on: true,
            encoder: VoiceEncoder::new()?,
            frame_scratch: [0.0; FRAME_SAMPLES],
            render_scratch: [0.0; AEC_FRAME_SAMPLES],
            speaking: false,
            hangover: 0,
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

    /// Drops excess whole frames if capture fell behind, keeping microphone latency real-time,
    /// then pops one 20ms (960-sample) frame into `self.frame_scratch`.
    fn pop_latest_frame(&mut self, shared: &SharedState) -> bool {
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
        for chunk_idx in 0..2 {
            self.render_scratch.fill(0.0);
            if let Some(ref_cons) = self.render_ref.as_mut() {
                if ref_cons.occupied_len() >= AEC_FRAME_SAMPLES {
                    let _ = ref_cons.pop_slice(&mut self.render_scratch);
                }
            }
            self.aec.analyze_render(&self.render_scratch);

            let start = chunk_idx * AEC_FRAME_SAMPLES;
            let mut cap_10ms = [0.0f32; AEC_FRAME_SAMPLES];
            cap_10ms.copy_from_slice(&self.frame_scratch[start..start + AEC_FRAME_SAMPLES]);
            self.aec.process_capture_in_place(&mut cap_10ms);
            self.frame_scratch[start..start + AEC_FRAME_SAMPLES].copy_from_slice(&cap_10ms);
        }
    }

    fn process_dsp(&mut self, aec_on: bool, denoise_on: bool, input_muted: bool) -> (f32, f64) {
        if input_muted {
            self.frame_scratch.fill(0.0);
            self.drain_render_ref();
            return (0.0, -120.0);
        }

        self.process_aec(aec_on);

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

    /// Blocks until a voiced Opus frame (> 0) or end-of-speech transition (0) is produced.
    pub fn read_opus(
        capture: &Mutex<Self>,
        shared: &SharedState,
        ctx: &Context,
        out: &mut [u8],
    ) -> Result<usize, Error> {
        loop {
            ctx.check()?;

            let aec_on = shared.echo_cancellation.load(Ordering::Relaxed);
            let denoise_on = shared.noise_suppression.load(Ordering::Relaxed);
            let input_muted = shared.input_muted.load(Ordering::Relaxed);

            let result = {
                let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                if input_muted {
                    cap.drain_backlog();
                    if cap.speaking {
                        cap.speaking = false;
                        cap.hangover = 0;
                        let _ = cap.encoder.reset();
                        Some(Ok(0))
                    } else {
                        None
                    }
                } else if !cap.pop_latest_frame(shared) {
                    None
                } else {
                    let (vad_prob, level_db) = cap.process_dsp(aec_on, denoise_on, false);
                    let voice_active = if denoise_on {
                        vad_prob >= NEURAL_VAD_THRESHOLD && level_db >= NEURAL_VAD_MIN_DBFS
                    } else {
                        level_db >= ENERGY_VAD_THRESHOLD_DBFS
                    };

                    if voice_active {
                        cap.hangover = VAD_HANGOVER_FRAMES;
                    } else if cap.hangover > 0 {
                        cap.hangover -= 1;
                    }

                    if cap.hangover == 0 {
                        if cap.speaking {
                            cap.speaking = false;
                            let _ = cap.encoder.reset();
                            Some(Ok(0))
                        } else {
                            None
                        }
                    } else {
                        cap.speaking = true;
                        let pcm = cap.frame_scratch;
                        Some(cap.encoder.encode_frame(&pcm, out))
                    }
                }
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
                if cap.pop_latest_frame(shared) {
                    let _ = cap.process_dsp(aec_on, denoise_on, input_muted);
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
