use ebur128::{EbuR128, Mode};

use crate::mixer::TARGET_SAMPLE_RATE;

const MIN_TARGET_LUFS: f64 = -30.0;
const MAX_TARGET_LUFS: f64 = -10.0;
const SPEECH_GATE_DBFS: f64 = -45.0;
const MIN_GAIN_DB: f64 = -18.0;
const MAX_GAIN_DB: f64 = 15.0;
const ATTACK_ALPHA: f32 = 0.25;
const RELEASE_ALPHA: f32 = 0.06;
const LIMITER_KNEE: f32 = 0.85;

/// Normalizes a single speaker's 48kHz mono stream toward a target EBU R128 loudness.
pub struct SpeakerLeveler {
    meter: Option<EbuR128>,
    gain: f32,
}

impl SpeakerLeveler {
    pub fn new() -> Self {
        let meter = EbuR128::new(1, TARGET_SAMPLE_RATE, Mode::M | Mode::S).ok();
        Self { meter, gain: 1.0 }
    }

    /// Measures active speech loudness via EBU R128 and smoothly scales `samples` in place.
    pub fn process_in_place(&mut self, samples: &mut [f32], target_lufs: f64) {
        if samples.is_empty() {
            return;
        }

        let target = target_lufs.clamp(MIN_TARGET_LUFS, MAX_TARGET_LUFS);
        let frame_db = rms_dbfs(samples);

        if frame_db >= SPEECH_GATE_DBFS {
            if let Some(meter) = self.meter.as_mut() {
                if meter.add_frames_f32(samples).is_ok() {
                    if let Some(measured) = measured_lufs(meter) {
                        let desired_db = (target - measured).clamp(MIN_GAIN_DB, MAX_GAIN_DB);
                        let desired_gain = db_to_linear(desired_db);
                        let alpha = if desired_gain < self.gain {
                            ATTACK_ALPHA
                        } else {
                            RELEASE_ALPHA
                        };
                        self.gain += alpha * (desired_gain - self.gain);
                    }
                }
            }
        }

        let g = self.gain;
        for sample in samples.iter_mut() {
            *sample = soft_limit(*sample * g);
        }
    }
}

fn measured_lufs(meter: &EbuR128) -> Option<f64> {
    let momentary = meter
        .loudness_momentary()
        .ok()
        .filter(|v| v.is_finite() && *v > -70.0);
    let shortterm = meter
        .loudness_shortterm()
        .ok()
        .filter(|v| v.is_finite() && *v > -70.0);

    match (momentary, shortterm) {
        (Some(m), Some(s)) => Some(0.65 * m + 0.35 * s),
        (Some(m), None) => Some(m),
        (None, Some(s)) => Some(s),
        (None, None) => None,
    }
}

fn rms_dbfs(samples: &[f32]) -> f64 {
    let sum: f64 = samples.iter().map(|&s| f64::from(s) * f64::from(s)).sum();
    let rms = (sum / samples.len() as f64).sqrt();
    if rms <= 1e-6 {
        return -120.0;
    }
    20.0 * rms.log10()
}

fn db_to_linear(db: f64) -> f32 {
    10.0_f64.powf(db / 20.0) as f32
}

fn soft_limit(x: f32) -> f32 {
    if x.abs() <= LIMITER_KNEE {
        return x;
    }
    let sign = x.signum();
    let excess = (x.abs() - LIMITER_KNEE) / (1.0 - LIMITER_KNEE);
    sign * (LIMITER_KNEE + (1.0 - LIMITER_KNEE) * excess.tanh())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::mixer::FRAME_SAMPLES;

    fn sine_frame(amp: f32, frame_idx: usize) -> Vec<f32> {
        let base = frame_idx * FRAME_SAMPLES;
        (0..FRAME_SAMPLES)
            .map(|i| {
                let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                amp * (2.0 * std::f32::consts::PI * 300.0 * t).sin()
            })
            .collect()
    }

    #[test]
    fn balances_quiet_and_loud_speakers_toward_same_level() {
        let mut quiet_lvl = SpeakerLeveler::new();
        let mut loud_lvl = SpeakerLeveler::new();

        let mut quiet_out_db = -120.0;
        let mut loud_out_db = -120.0;

        // Run ~1.6 seconds (80 frames * 20ms) so EBU R128 and smoothing converge.
        for idx in 0..80 {
            let mut quiet = sine_frame(0.05, idx); // ~ -29 dBFS
            let mut loud = sine_frame(0.75, idx); // ~ -5.5 dBFS

            quiet_lvl.process_in_place(&mut quiet, -18.0);
            loud_lvl.process_in_place(&mut loud, -18.0);

            quiet_out_db = rms_dbfs(&quiet);
            loud_out_db = rms_dbfs(&loud);
        }

        let diff = (quiet_out_db - loud_out_db).abs();
        assert!(
            diff < 3.0,
            "expected balanced levels within 3 dB, got quiet={quiet_out_db:.2} dBFS, loud={loud_out_db:.2} dBFS"
        );
    }

    #[test]
    fn does_not_boost_silence() {
        let mut leveler = SpeakerLeveler::new();
        let mut frame = vec![0.0002f32; FRAME_SAMPLES]; // ~ -74 dBFS
        for _ in 0..40 {
            leveler.process_in_place(&mut frame, -18.0);
        }
        assert!(
            (leveler.gain - 1.0).abs() < 1e-4,
            "expected gain unchanged on silence, got {}",
            leveler.gain
        );
    }
}
