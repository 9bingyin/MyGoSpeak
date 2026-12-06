/// Internal PCM sample rate used across capture, Opus, leveling, and mixing.
pub const TARGET_SAMPLE_RATE: u32 = 48_000;
/// One 20ms mono frame at 48kHz.
pub const FRAME_SAMPLES: usize = 960;

const LIMITER_KNEE: f32 = 0.85;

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

/// C1-continuous soft limiter that passes `|x| <= LIMITER_KNEE` unchanged and
/// smoothly compresses peaks into `(-1.0, 1.0)` without step discontinuities.
pub fn soft_limit(x: f32) -> f32 {
    let ax = x.abs();
    if ax <= LIMITER_KNEE {
        return x;
    }
    let headroom = 1.0 - LIMITER_KNEE;
    let excess = (ax - LIMITER_KNEE) / headroom;
    x.signum() * (LIMITER_KNEE + headroom * excess.tanh())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn soft_limit_is_continuous_and_bounded() {
        let below = soft_limit(LIMITER_KNEE - 1e-4);
        let at = soft_limit(LIMITER_KNEE);
        let above = soft_limit(LIMITER_KNEE + 1e-4);
        assert!((at - below).abs() < 2e-4);
        assert!((above - at).abs() < 2e-4);
        assert!(soft_limit(10.0) <= 1.0 && soft_limit(10.0) > LIMITER_KNEE);
        assert!(soft_limit(-10.0) >= -1.0 && soft_limit(-10.0) < -LIMITER_KNEE);
    }
}
