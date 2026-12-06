use nnnoiseless::DenoiseState;

const RNNOISE_FRAME_SIZE: usize = DenoiseState::FRAME_SIZE; // 480 samples (10ms at 48kHz)
const PCM16_SCALE: f32 = 32_767.0;
const INV_PCM16_SCALE: f32 = 1.0 / PCM16_SCALE;

/// Wraps nnnoiseless (RNNoise) to denoise 48kHz mono normalized [-1, 1] f32 audio frames.
pub struct NoiseSuppressor {
    state: Box<DenoiseState<'static>>,
    in_buf: [f32; RNNOISE_FRAME_SIZE],
    out_buf: [f32; RNNOISE_FRAME_SIZE],
}

impl NoiseSuppressor {
    pub fn new() -> Self {
        Self {
            state: DenoiseState::new(),
            in_buf: [0.0; RNNOISE_FRAME_SIZE],
            out_buf: [0.0; RNNOISE_FRAME_SIZE],
        }
    }

    pub fn reset(&mut self) {
        self.state = DenoiseState::new();
    }

    /// Denoises `samples` in place in 10ms (480-sample) chunks and returns the peak VAD probability.
    pub fn process_in_place(&mut self, samples: &mut [f32]) -> f32 {
        let mut max_vad = 0.0f32;
        for chunk in samples.as_chunks_mut::<RNNOISE_FRAME_SIZE>().0 {
            for (dst, &src) in self.in_buf.iter_mut().zip(chunk.iter()) {
                *dst = (src * PCM16_SCALE).clamp(-PCM16_SCALE, PCM16_SCALE);
            }

            let vad = self.state.process_frame(&mut self.out_buf, &self.in_buf);
            if vad > max_vad {
                max_vad = vad;
            }

            for (dst, &src) in chunk.iter_mut().zip(self.out_buf.iter()) {
                *dst = (src * INV_PCM16_SCALE).clamp(-1.0, 1.0);
            }
        }
        max_vad
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn rms(samples: &[f32]) -> f32 {
        let sum: f32 = samples.iter().map(|s| s * s).sum();
        (sum / samples.len() as f32).sqrt()
    }

    #[test]
    fn attenuates_steady_white_noise() {
        let mut ns = NoiseSuppressor::new();
        let mut seed: u32 = 0x1234_5678;
        let mut last_in_rms = 0.0f32;
        let mut last_out_rms = 0.0f32;

        // Run ~1s so RNNoise's internal noise floor estimator converges.
        for _ in 0..50 {
            let mut frame = vec![0.0f32; RNNOISE_FRAME_SIZE * 2];
            for s in &mut frame {
                seed = seed.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
                let normalized = ((seed >> 16) as f32 / 32_768.0) - 1.0;
                *s = normalized * 0.02;
            }
            last_in_rms = rms(&frame);
            ns.process_in_place(&mut frame);
            last_out_rms = rms(&frame);
        }

        assert!(
            last_out_rms < last_in_rms * 0.6,
            "expected noise reduction: in={last_in_rms:.4}, out={last_out_rms:.4}"
        );
    }

    #[test]
    fn preserves_finite_output_for_speech_band_signal() {
        let mut ns = NoiseSuppressor::new();
        let mut frame: Vec<f32> = (0..RNNOISE_FRAME_SIZE * 2)
            .map(|i| {
                let t = i as f32 / 48_000.0;
                0.25 * (2.0 * std::f32::consts::PI * 220.0 * t).sin()
                    + 0.15 * (2.0 * std::f32::consts::PI * 440.0 * t).sin()
            })
            .collect();

        ns.process_in_place(&mut frame);
        assert!(frame.iter().all(|s| s.is_finite()));
        assert!(rms(&frame) > 0.02);
    }
}
