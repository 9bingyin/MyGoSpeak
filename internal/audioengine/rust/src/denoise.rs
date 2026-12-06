use nnnoiseless::{DenoiseState, FRAME_SIZE as RNNOISE_FRAME_SIZE};

use crate::dsp::FRAME_SAMPLES;

const PCM16_SCALE: f32 = 32_768.0;
const INV_PCM16_SCALE: f32 = 1.0 / PCM16_SCALE;

/// Real-time 48kHz mono microphone noise suppressor backed by RNNoise (nnnoiseless).
pub struct NoiseSuppressor {
    state: Box<DenoiseState<'static>>,
    in_chunk: [f32; RNNOISE_FRAME_SIZE],
    out_chunk: [f32; RNNOISE_FRAME_SIZE],
}

impl NoiseSuppressor {
    pub fn new() -> Self {
        Self {
            state: DenoiseState::new(),
            in_chunk: [0.0; RNNOISE_FRAME_SIZE],
            out_chunk: [0.0; RNNOISE_FRAME_SIZE],
        }
    }

    /// Resets recurrent neural state when toggling denoising on or restarting capture.
    pub fn reset(&mut self) {
        self.state = DenoiseState::new();
    }

    /// Denoises a 20ms (960-sample = 2x480 RNNoise chunks) 48kHz mono f32 frame in place.
    /// Returns the maximum RNNoise speech probability `[0.0, 1.0]` across the two chunks.
    pub fn process_in_place(&mut self, frame: &mut [f32; FRAME_SAMPLES]) -> f32 {
        let mut max_vad = 0.0_f32;
        for chunk in frame.as_chunks_mut::<RNNOISE_FRAME_SIZE>().0 {
            for (dst, &src) in self.in_chunk.iter_mut().zip(chunk.iter()) {
                *dst = (src * PCM16_SCALE).clamp(-PCM16_SCALE, PCM16_SCALE - 1.0);
            }
            let vad = self
                .state
                .process_frame(&mut self.out_chunk, &self.in_chunk);
            if vad > max_vad {
                max_vad = vad;
            }
            for (dst, &src) in chunk.iter_mut().zip(self.out_chunk.iter()) {
                *dst = (src * INV_PCM16_SCALE).clamp(-1.0, 1.0);
            }
        }
        max_vad
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn attenuates_steady_white_noise() {
        let mut ns = NoiseSuppressor::new();
        let mut seed: u32 = 0x1234_5678;
        let mut next_sample = || {
            seed = seed.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
            let norm = (seed >> 8) as f32 / ((1u32 << 24) as f32);
            (norm * 2.0 - 1.0) * 0.05
        };

        let mut in_energy = 0.0_f64;
        let mut out_energy = 0.0_f64;
        for frame_idx in 0..40 {
            let mut frame = [0.0f32; FRAME_SAMPLES];
            for s in &mut frame {
                *s = next_sample();
            }
            if frame_idx >= 15 {
                in_energy += frame
                    .iter()
                    .map(|&s| f64::from(s) * f64::from(s))
                    .sum::<f64>();
            }
            ns.process_in_place(&mut frame);
            if frame_idx >= 15 {
                out_energy += frame
                    .iter()
                    .map(|&s| f64::from(s) * f64::from(s))
                    .sum::<f64>();
            }
        }

        assert!(
            out_energy < in_energy * 0.35,
            "expected RNNoise to attenuate steady noise: in={in_energy}, out={out_energy}"
        );
    }

    #[test]
    fn preserves_finite_output_for_speech_band_signal() {
        let mut ns = NoiseSuppressor::new();
        let mut frame = [0.0f32; FRAME_SAMPLES];
        for (i, s) in frame.iter_mut().enumerate() {
            let t = i as f32 / 48_000.0;
            *s = 0.25 * (2.0 * std::f32::consts::PI * 220.0 * t).sin();
        }
        let vad = ns.process_in_place(&mut frame);
        assert!((0.0..=1.0).contains(&vad));
        assert!(frame.iter().all(|s| s.is_finite() && s.abs() <= 1.0));
    }
}
