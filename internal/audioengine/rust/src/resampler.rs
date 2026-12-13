use rubato::{FastFixedIn, PolynomialDegree, Resampler};

use crate::error::AudioError;

pub const RESAMPLE_CHUNK: usize = 256;

pub fn fixed_resampler(
    from_rate: u32,
    to_rate: u32,
    channels: usize,
) -> Result<FastFixedIn<f32>, AudioError> {
    let ratio = f64::from(to_rate) / f64::from(from_rate);
    Ok(FastFixedIn::new(
        ratio,
        1.0,
        PolynomialDegree::Cubic,
        RESAMPLE_CHUNK,
        channels,
    )?)
}

/// Zero-allocation mono f32 stream resampler between hardware rates and 48kHz.
pub struct MonoResampler {
    inner: Option<FastFixedIn<f32>>,
    input_buf: [f32; RESAMPLE_CHUNK],
    input_len: usize,
    output_scratch: [Vec<f32>; 1],
}

impl MonoResampler {
    pub fn new(from_rate: u32, to_rate: u32) -> Result<Self, AudioError> {
        let inner = (from_rate != to_rate)
            .then(|| fixed_resampler(from_rate, to_rate, 1))
            .transpose()?;
        let out_max = inner.as_ref().map_or(0, Resampler::output_frames_max);
        Ok(Self {
            inner,
            input_buf: [0.0; RESAMPLE_CHUNK],
            input_len: 0,
            output_scratch: [vec![0.0; out_max]],
        })
    }

    /// Upper bound on samples produced by a single `process` call of at most `input_frames`.
    pub fn max_output_frames(&self, input_frames: usize) -> usize {
        match &self.inner {
            None => input_frames,
            Some(r) => input_frames.div_ceil(RESAMPLE_CHUNK) * r.output_frames_max(),
        }
    }

    /// Processes `input` into `out` without heap allocations when `out` has capacity
    /// at least `max_output_frames(input.len())`.
    pub fn process(&mut self, mut input: &[f32], out: &mut Vec<f32>) -> Result<(), AudioError> {
        let Some(resampler) = self.inner.as_mut() else {
            out.extend_from_slice(input);
            return Ok(());
        };

        while !input.is_empty() {
            let take = (RESAMPLE_CHUNK - self.input_len).min(input.len());
            self.input_buf[self.input_len..self.input_len + take].copy_from_slice(&input[..take]);
            self.input_len += take;
            input = &input[take..];
            if self.input_len == RESAMPLE_CHUNK {
                let (_, produced) = resampler.process_into_buffer(
                    &[&self.input_buf],
                    &mut self.output_scratch,
                    None,
                )?;
                self.input_len = 0;
                out.extend_from_slice(&self.output_scratch[0][..produced]);
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn passthrough_preserves_samples() -> Result<(), AudioError> {
        let mut r = MonoResampler::new(48_000, 48_000)?;
        let input = vec![0.1, -0.2, 0.3, 0.4];
        let mut out = Vec::with_capacity(r.max_output_frames(input.len()));
        r.process(&input, &mut out)?;
        assert_eq!(out, input);
        Ok(())
    }

    #[test]
    fn resamples_44100_to_48000_across_callback_boundaries() -> Result<(), AudioError> {
        let mut r = MonoResampler::new(44_100, 48_000)?;
        let input: Vec<_> = (0..4410).map(|i| i as f32 / 4410.0).collect();
        let mut out = Vec::with_capacity(r.max_output_frames(input.len()));
        r.process(&input, &mut out)?;
        assert!(
            out.len() > 4400 && out.len() < 4900,
            "unexpected len {}",
            out.len()
        );
        let mut chunked = MonoResampler::new(44_100, 48_000)?;
        let mut actual = Vec::new();
        for chunk in input.chunks(480) {
            chunked.process(chunk, &mut actual)?;
        }
        assert_eq!(actual, out);
        Ok(())
    }
}
