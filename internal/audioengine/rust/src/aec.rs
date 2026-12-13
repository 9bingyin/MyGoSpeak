use sonora::config::{AdaptiveDigital, EchoCanceller, GainController2, NoiseSuppression};
use sonora::{AudioProcessing, Config, StreamConfig};

use crate::dsp::TARGET_SAMPLE_RATE;

/// AEC3 operates on 10ms frames at 48kHz (480 mono samples).
pub const AEC_FRAME_SAMPLES: usize = (TARGET_SAMPLE_RATE as usize) / 100;

pub struct WebRtcProcessor {
    apm: AudioProcessing,
    render_scratch: [f32; AEC_FRAME_SAMPLES],
    capture_scratch: [f32; AEC_FRAME_SAMPLES],
}

impl WebRtcProcessor {
    pub fn metrics(&self) -> (Option<f64>, Option<i64>) {
        let stats = self.apm.statistics();
        (
            stats.echo_return_loss_enhancement,
            stats.delay_ms.map(i64::from),
        )
    }

    pub fn new(echo: bool, denoise: bool) -> Self {
        Self::from_config(Config {
            echo_canceller: echo.then(EchoCanceller::default),
            noise_suppression: denoise.then(NoiseSuppression::default),
            ..Default::default()
        })
    }

    // A separate pass keeps AGC2 after external denoisers such as RNNoise.
    pub fn mic_agc() -> Self {
        Self::from_config(Config {
            gain_controller2: Some(GainController2 {
                adaptive_digital: Some(AdaptiveDigital {
                    initial_gain_db: 0.0,
                    max_gain_db: 18.0,
                    headroom_db: 6.0,
                    ..Default::default()
                }),
                ..Default::default()
            }),
            ..Default::default()
        })
    }

    fn from_config(config: Config) -> Self {
        let stream = StreamConfig::new(TARGET_SAMPLE_RATE, 1);
        Self {
            apm: AudioProcessing::builder()
                .config(config)
                .capture_config(stream)
                .render_config(stream)
                .build(),
            render_scratch: [0.0; AEC_FRAME_SAMPLES],
            capture_scratch: [0.0; AEC_FRAME_SAMPLES],
        }
    }

    /// Feeds one 10ms (480-sample) 48kHz mono far-end playback reference frame to AEC3.
    pub fn analyze_render(&mut self, render_10ms: &[f32; AEC_FRAME_SAMPLES]) {
        let src: [&[f32]; 1] = [&render_10ms[..]];
        let mut dst: [&mut [f32]; 1] = [&mut self.render_scratch[..]];
        let _ = self.apm.process_render_f32(&src, &mut dst);
    }

    pub fn process_capture_in_place(&mut self, capture_10ms: &mut [f32; AEC_FRAME_SAMPLES]) {
        let src: [&[f32]; 1] = [&capture_10ms[..]];
        let mut dst: [&mut [f32]; 1] = [&mut self.capture_scratch[..]];
        if self.apm.process_capture_f32(&src, &mut dst).is_ok() {
            capture_10ms.copy_from_slice(&self.capture_scratch);
        }
    }
}

#[cfg(test)]
mod tests {
    use std::collections::VecDeque;

    use super::*;
    use crate::dsp::rms_dbfs;

    fn pseudo_speech_chunk(frame_idx: usize, amp: f32) -> [f32; AEC_FRAME_SAMPLES] {
        let base = frame_idx * AEC_FRAME_SAMPLES;
        let mut out = [0.0f32; AEC_FRAME_SAMPLES];
        let mut seed = (frame_idx as u64).wrapping_mul(0x9E37_79B9_7F4A_7C15) ^ 0xA5A5_5A5A;
        for (i, s) in out.iter_mut().enumerate() {
            let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
            seed ^= seed >> 12;
            seed ^= seed << 25;
            seed ^= seed >> 27;
            let noise = ((seed.wrapping_mul(0x2545_F491_4F6C_DD1D) >> 40) as f32
                / ((1u32 << 24) as f32))
                * 2.0
                - 1.0;
            let f0 = 150.0 + 35.0 * (2.0 * std::f32::consts::PI * 3.1 * t).sin();
            let env = 0.65 + 0.35 * (2.0 * std::f32::consts::PI * 4.5 * t).sin();
            let tonal = 0.5 * (2.0 * std::f32::consts::PI * f0 * t).sin()
                + 0.3 * (2.0 * std::f32::consts::PI * 2.0 * f0 * t).sin()
                + 0.2 * noise;
            *s = (amp * env * tonal).clamp(-1.0, 1.0);
        }
        out
    }

    #[test]
    fn suppresses_delayed_far_end_echo() {
        let mut aec = WebRtcProcessor::new(true, false);
        // Simulate a 30ms (3 x 10ms) acoustic speaker-to-mic path with 0.45 echo coupling.
        let delay_samples = AEC_FRAME_SAMPLES * 3;
        let mut delay_line: VecDeque<f32> = VecDeque::from(vec![0.0; delay_samples]);

        let mut echo_in_db = -120.0;
        let mut echo_out_db = -120.0;

        for idx in 0..250 {
            let far = pseudo_speech_chunk(idx, 0.35);
            aec.analyze_render(&far);

            let mut mic = [0.0f32; AEC_FRAME_SAMPLES];
            for (dst, &src) in mic.iter_mut().zip(far.iter()) {
                delay_line.push_back(src);
                let delayed = delay_line.pop_front().unwrap_or(0.0);
                *dst = delayed * 0.45;
            }
            if idx >= 200 {
                echo_in_db = rms_dbfs(&mic);
            }
            aec.process_capture_in_place(&mut mic);
            if idx >= 200 {
                echo_out_db = rms_dbfs(&mic);
            }
            assert!(mic.iter().all(|s| s.is_finite()));
        }

        let erle_db = echo_in_db - echo_out_db;
        assert!(
            erle_db >= 15.0,
            "expected >= 15 dB echo suppression (ERLE), got {erle_db:.1} dB (in={echo_in_db:.1}, out={echo_out_db:.1})"
        );
    }

    #[test]
    fn preserves_near_end_speech_when_no_echo_present() {
        let mut aec = WebRtcProcessor::new(true, false);
        let silence = [0.0f32; AEC_FRAME_SAMPLES];
        let mut out_db = -120.0;

        for idx in 0..80 {
            aec.analyze_render(&silence);
            let mut mic = pseudo_speech_chunk(idx, 0.25);
            let in_db = rms_dbfs(&mic);
            aec.process_capture_in_place(&mut mic);
            out_db = rms_dbfs(&mic);
            assert!(mic.iter().all(|s| s.is_finite()));
            if idx == 79 {
                assert!(
                    (in_db - out_db).abs() < 4.0,
                    "near-end speech should stay intact without echo: in={in_db:.1}, out={out_db:.1}"
                );
            }
        }
        assert!(out_db > -25.0);
    }
}
