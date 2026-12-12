use dfn3_rs::FRAME_SIZE;
use nnnoiseless::DenoiseState;

use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};

const _: () = assert!(
    TARGET_SAMPLE_RATE == dfn3_rs::SAMPLE_RATE
        && FRAME_SAMPLES == 2 * FRAME_SIZE
        && FRAME_SIZE == nnnoiseless::FRAME_SIZE
);

const PCM16_SCALE: f32 = 32_768.0;
const INV_PCM16_SCALE: f32 = 1.0 / PCM16_SCALE;

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum NoiseMode {
    RnNoise,
    DeepFilterNet3,
    WebRtc,
    Off,
}

#[derive(Clone, Copy)]
pub enum VoiceEstimate {
    Probability(f32),
    LocalSnr(f32),
    None,
}

pub enum Denoiser {
    RnNoise(Box<DenoiseState<'static>>),
    DeepFilterNet3(Box<dfn3_rs::Denoiser>),
    Bypass,
}

impl Denoiser {
    pub fn new(mode: NoiseMode) -> Self {
        match mode {
            NoiseMode::RnNoise => Self::RnNoise(DenoiseState::new()),
            NoiseMode::DeepFilterNet3 => {
                let mut ns = Box::<dfn3_rs::Denoiser>::default();
                // Retain quiet consonants with the model's delay-aligned dry signal.
                ns.set_attenuation_limit(12.0);
                Self::DeepFilterNet3(ns)
            }
            NoiseMode::WebRtc | NoiseMode::Off => Self::Bypass,
        }
    }

    pub fn reset(&mut self) {
        match self {
            Self::RnNoise(ns) => *ns = DenoiseState::new(),
            Self::DeepFilterNet3(ns) => ns.reset(),
            Self::Bypass => {}
        }
    }

    pub fn process_in_place(&mut self, frame: &mut [f32; FRAME_SAMPLES]) -> VoiceEstimate {
        let chunks = frame.as_chunks_mut::<FRAME_SIZE>().0;
        match self {
            Self::RnNoise(ns) => {
                let mut max_vad = 0.0_f32;
                for chunk in chunks {
                    let input =
                        chunk.map(|s| (s * PCM16_SCALE).clamp(-PCM16_SCALE, PCM16_SCALE - 1.0));
                    max_vad = max_vad.max(ns.process_frame(chunk, &input));
                    for sample in chunk {
                        *sample = (*sample * INV_PCM16_SCALE).clamp(-1.0, 1.0);
                    }
                }
                VoiceEstimate::Probability(max_vad)
            }
            Self::DeepFilterNet3(ns) => {
                let mut snr = f32::NEG_INFINITY;
                for chunk in chunks {
                    snr = snr.max(ns.process_frame(chunk));
                }
                VoiceEstimate::LocalSnr(snr)
            }
            Self::Bypass => VoiceEstimate::None,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn attenuates_steady_white_noise() {
        let energy = |frame: &[f32]| frame.iter().map(|&s| f64::from(s).powi(2)).sum::<f64>();
        for mode in [NoiseMode::RnNoise, NoiseMode::DeepFilterNet3] {
            let mut ns = Denoiser::new(mode);
            let mut seed = 0x1234_5678_u32;
            let mut in_energy = 0.0;
            let mut out_energy = 0.0;
            for i in 0..40 {
                let input = std::array::from_fn(|_| {
                    seed = seed.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
                    (seed as f32 / u32::MAX as f32 - 0.5) * 0.1
                });
                let mut output = input;
                let vad = ns.process_in_place(&mut output);
                assert!(matches!(
                    (mode, vad),
                    (NoiseMode::RnNoise, VoiceEstimate::Probability(_))
                        | (NoiseMode::DeepFilterNet3, VoiceEstimate::LocalSnr(_))
                ));
                if i >= 15 {
                    in_energy += energy(&input);
                    out_energy += energy(&output);
                }
            }
            assert!(
                out_energy < in_energy * 0.35,
                "in={in_energy}, out={out_energy}"
            );
            ns.reset();
            let mut silence = [0.0; FRAME_SAMPLES];
            ns.process_in_place(&mut silence);
            assert_eq!(energy(&silence), 0.0);
        }
    }

    #[test]
    fn preserves_finite_output_for_speech_band_signal() {
        let mut ns = Denoiser::new(NoiseMode::RnNoise);
        let mut frame = [0.0f32; FRAME_SAMPLES];
        for (i, s) in frame.iter_mut().enumerate() {
            let t = i as f32 / 48_000.0;
            *s = 0.25 * (2.0 * std::f32::consts::PI * 220.0 * t).sin();
        }
        let vad = ns.process_in_place(&mut frame);
        assert!(matches!(vad, VoiceEstimate::Probability(p) if (0.0..=1.0).contains(&p)));
        assert!(frame.iter().all(|s| s.is_finite() && s.abs() <= 1.0));
    }
}
