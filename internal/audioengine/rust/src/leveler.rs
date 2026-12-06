use ebur128::{EbuR128, Mode};

use crate::dsp::{TARGET_SAMPLE_RATE, rms_dbfs, soft_limit};
use crate::error::AudioError;

const TARGET_LUFS: f64 = -18.0;
const SPEECH_GATE_DBFS: f64 = -45.0;
const MIN_GAIN_DB: f64 = -18.0;
const MAX_GAIN_DB: f64 = 15.0;
const ATTACK_TAU_SECS: f64 = 0.07;
const RELEASE_TAU_SECS: f64 = 0.32;

/// Normalizes a single speaker's 48kHz mono stream toward `-18 LUFS` via EBU R128.
pub struct SpeakerLeveler {
    meter: EbuR128,
    gain: f32,
}

impl SpeakerLeveler {
    pub fn new() -> Result<Self, AudioError> {
        let meter = EbuR128::new(1, TARGET_SAMPLE_RATE, Mode::M | Mode::S)?;
        Ok(Self { meter, gain: 1.0 })
    }

    /// Measures active speech loudness via EBU R128 and smoothly scales `samples` in place.
    pub fn process_in_place(&mut self, samples: &mut [f32]) {
        if samples.is_empty() {
            return;
        }

        if rms_dbfs(samples) >= SPEECH_GATE_DBFS && self.meter.add_frames_f32(samples).is_ok() {
            if let Some(measured) = measured_lufs(&self.meter) {
                let desired_db = (TARGET_LUFS - measured).clamp(MIN_GAIN_DB, MAX_GAIN_DB);
                let desired_gain = db_to_linear(desired_db);
                let dt = samples.len() as f64 / f64::from(TARGET_SAMPLE_RATE);
                let tau = if desired_gain < self.gain {
                    ATTACK_TAU_SECS
                } else {
                    RELEASE_TAU_SECS
                };
                let alpha = (1.0 - (-dt / tau).exp()) as f32;
                self.gain += alpha * (desired_gain - self.gain);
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

fn db_to_linear(db: f64) -> f32 {
    10.0_f64.powf(db / 20.0) as f32
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::dsp::FRAME_SAMPLES;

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
        let mut quiet_lvl = SpeakerLeveler::new().unwrap_or_else(|e| panic!("{e}"));
        let mut loud_lvl = SpeakerLeveler::new().unwrap_or_else(|e| panic!("{e}"));

        let mut quiet_out_db = -120.0;
        let mut loud_out_db = -120.0;

        for idx in 0..80 {
            let mut q = sine_frame(0.03, idx);
            let mut l = sine_frame(0.50, idx);
            quiet_lvl.process_in_place(&mut q);
            loud_lvl.process_in_place(&mut l);
            quiet_out_db = rms_dbfs(&q);
            loud_out_db = rms_dbfs(&l);
        }

        let diff = (quiet_out_db - loud_out_db).abs();
        assert!(
            diff < 4.5,
            "expected quiet ({quiet_out_db:.1} dBFS) and loud ({loud_out_db:.1} dBFS) to converge, diff={diff:.1} dB"
        );
    }

    #[test]
    fn does_not_boost_silence() {
        let mut lvl = SpeakerLeveler::new().unwrap_or_else(|e| panic!("{e}"));
        let mut silence = vec![0.0001f32; FRAME_SAMPLES];
        for _ in 0..40 {
            lvl.process_in_place(&mut silence);
        }
        assert!(
            (lvl.gain - 1.0).abs() < 1e-4,
            "expected gain unchanged for silence, got {}",
            lvl.gain
        );
    }
}
