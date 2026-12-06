use rubato::{FastFixedIn, PolynomialDegree, Resampler};

const RESAMPLE_CHUNK: usize = 256;

/// Resamples a continuous mono f32 stream between arbitrary hardware rates and 48kHz.
pub struct MonoResampler {
    inner: Option<FastFixedIn<f32>>,
    input_buf: Vec<f32>,
    output_scratch: Vec<Vec<f32>>,
}

impl MonoResampler {
    pub fn new(from_rate: u32, to_rate: u32) -> Result<Self, String> {
        if from_rate == to_rate {
            return Ok(Self {
                inner: None,
                input_buf: Vec::new(),
                output_scratch: Vec::new(),
            });
        }

        let ratio = f64::from(to_rate) / f64::from(from_rate);
        let resampler =
            FastFixedIn::<f32>::new(ratio, 1.1, PolynomialDegree::Cubic, RESAMPLE_CHUNK, 1)
                .map_err(|err| format!("create resampler {from_rate}->{to_rate}: {err}"))?;

        let out_max = resampler.output_frames_max();
        Ok(Self {
            inner: Some(resampler),
            input_buf: Vec::with_capacity(RESAMPLE_CHUNK * 2),
            output_scratch: vec![vec![0.0; out_max]],
        })
    }

    pub fn process(&mut self, input: &[f32], out: &mut Vec<f32>) {
        let Some(resampler) = self.inner.as_mut() else {
            out.extend_from_slice(input);
            return;
        };

        self.input_buf.extend_from_slice(input);
        while self.input_buf.len() >= RESAMPLE_CHUNK {
            let chunk: Vec<f32> = self.input_buf.drain(..RESAMPLE_CHUNK).collect();
            let waves_in = [chunk.as_slice()];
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
        let mut out = Vec::new();
        r.process(&input, &mut out);
        assert!(
            out.len() > 4400 && out.len() < 4900,
            "unexpected len {}",
            out.len()
        );
    }
}
