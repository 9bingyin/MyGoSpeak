use rubato::{FastFixedIn, PolynomialDegree, Resampler};

use crate::error::AudioError;

const RESAMPLE_CHUNK: usize = 256;

/// Zero-allocation mono f32 stream resampler between arbitrary hardware rates and 48kHz.
pub struct MonoResampler {
    inner: Option<FastFixedIn<f32>>,
    input_buf: [f32; RESAMPLE_CHUNK * 4],
    input_len: usize,
    chunk_scratch: [f32; RESAMPLE_CHUNK],
    output_scratch: Vec<Vec<f32>>,
}

impl MonoResampler {
    pub fn new(from_rate: u32, to_rate: u32) -> Result<Self, AudioError> {
        if from_rate == to_rate {
            return Ok(Self {
                inner: None,
                input_buf: [0.0; RESAMPLE_CHUNK * 4],
                input_len: 0,
                chunk_scratch: [0.0; RESAMPLE_CHUNK],
                output_scratch: Vec::new(),
            });
        }

        let ratio = f64::from(to_rate) / f64::from(from_rate);
        let resampler =
            FastFixedIn::<f32>::new(ratio, 1.1, PolynomialDegree::Cubic, RESAMPLE_CHUNK, 1)
                .map_err(|err| AudioError::Resampler(format!("{from_rate}->{to_rate}: {err}")))?;

        let out_max = resampler.output_frames_max();
        Ok(Self {
            inner: Some(resampler),
            input_buf: [0.0; RESAMPLE_CHUNK * 4],
            input_len: 0,
            chunk_scratch: [0.0; RESAMPLE_CHUNK],
            output_scratch: vec![vec![0.0; out_max]],
        })
    }

    /// Processes `input` into `out` without any heap allocations (assuming `out` has capacity).
    pub fn process(&mut self, input: &[f32], out: &mut Vec<f32>) {
        let Some(resampler) = self.inner.as_mut() else {
            out.extend_from_slice(input);
            return;
        };

        let mut offset = 0;
        while offset < input.len() {
            let space = self.input_buf.len() - self.input_len;
            let take = space.min(input.len() - offset);
            self.input_buf[self.input_len..self.input_len + take]
                .copy_from_slice(&input[offset..offset + take]);
            self.input_len += take;
            offset += take;

            while self.input_len >= RESAMPLE_CHUNK {
                self.chunk_scratch
                    .copy_from_slice(&self.input_buf[..RESAMPLE_CHUNK]);
                self.input_buf
                    .copy_within(RESAMPLE_CHUNK..self.input_len, 0);
                self.input_len -= RESAMPLE_CHUNK;

                let waves_in = [self.chunk_scratch.as_slice()];
                if let Ok((_, produced)) =
                    resampler.process_into_buffer(&waves_in, &mut self.output_scratch, None)
                {
                    if let Some(ch0) = self.output_scratch.first() {
                        out.extend_from_slice(&ch0[..produced]);
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn passthrough_preserves_samples() {
        let mut r = MonoResampler::new(48_000, 48_000).unwrap_or_else(|e| panic!("{e}"));
        let input = vec![0.1, -0.2, 0.3, 0.4];
        let mut out = Vec::new();
        r.process(&input, &mut out);
        assert_eq!(out, input);
    }

    #[test]
    fn resamples_44100_to_48000_length() {
        let mut r = MonoResampler::new(44_100, 48_000).unwrap_or_else(|e| panic!("{e}"));
        let input = vec![0.25; 4410];
        let mut out = Vec::with_capacity(5000);
        r.process(&input, &mut out);
        assert!(
            out.len() > 4400 && out.len() < 4900,
            "unexpected len {}",
            out.len()
        );
    }
}
