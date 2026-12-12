/// Internal PCM sample rate used across capture, Opus, leveling, and mixing.
pub const TARGET_SAMPLE_RATE: u32 = 48_000;
/// Samples per channel in one 20ms frame at 48kHz.
pub const FRAME_SAMPLES: usize = 960;
pub const PLAYBACK_TARGET_RING_SAMPLES: usize = FRAME_SAMPLES;

/// -1.0 dBFS ceiling used by the master bus envelope limiter.
const BUS_LIMITER_CEILING: f32 = 0.891_250_9;
const BUS_LIMITER_RELEASE_TAU_SECS: f32 = 0.050;

/// Computes RMS level in dBFS for a slice of mono f32 samples.
pub fn rms_dbfs(samples: &[f32]) -> f64 {
    if samples.is_empty() {
        return -120.0;
    }
    let sum: f64 = samples.iter().map(|&s| f64::from(s) * f64::from(s)).sum();
    let rms = (sum / samples.len() as f64).sqrt();
    if rms <= 1e-6 {
        return -120.0;
    }
    20.0 * rms.log10()
}

/// Computes peak absolute amplitude in dBFS for a slice of mono f32 samples.
pub fn peak_dbfs(samples: &[f32]) -> f64 {
    let peak = samples.iter().fold(0.0f32, |acc, &s| acc.max(s.abs()));
    if peak <= 1e-6 {
        return -120.0;
    }
    20.0 * f64::from(peak).log10()
}

/// Zero-latency peak envelope limiter protecting the summed playback bus from clipping
/// without harsh instantaneous waveshaping distortion.
pub struct BusLimiter {
    gain: f32,
    release_coeff: f32,
}

impl BusLimiter {
    pub fn new() -> Self {
        let release_coeff =
            (-1.0 / (TARGET_SAMPLE_RATE as f32 * BUS_LIMITER_RELEASE_TAU_SECS)).exp();
        Self {
            gain: 1.0,
            release_coeff,
        }
    }

    fn peak_gain(&mut self, peak: f32) -> f32 {
        let desired = if peak > BUS_LIMITER_CEILING {
            BUS_LIMITER_CEILING / peak
        } else {
            1.0
        };
        self.gain = (1.0 - (1.0 - self.gain) * self.release_coeff).min(desired);
        self.gain
    }

    pub fn process_in_place(&mut self, samples: &mut [f32]) {
        for sample in samples {
            *sample *= self.peak_gain(sample.abs());
        }
    }

    pub fn process_stereo(&mut self, samples: &mut [[f32; 2]]) {
        for [left, right] in samples {
            let gain = self.peak_gain(left.abs().max(right.abs()));
            *left *= gain;
            *right *= gain;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bus_limiter_keeps_peaks_within_ceiling_and_recovers() {
        let mut limiter = BusLimiter::new();
        let mut loud = [2.5f32; FRAME_SAMPLES];
        limiter.process_in_place(&mut loud);
        for &s in &loud {
            assert!(
                s.abs() <= BUS_LIMITER_CEILING + 1e-4,
                "expected peak <= {BUS_LIMITER_CEILING}, got {s}"
            );
        }

        // After silence, limiter gain recovers smoothly toward unity.
        let mut quiet = [0.0f32; FRAME_SAMPLES * 20];
        limiter.process_in_place(&mut quiet);
        assert!(
            limiter.gain > 0.99,
            "expected limiter gain recovery, got {}",
            limiter.gain
        );
    }
}
