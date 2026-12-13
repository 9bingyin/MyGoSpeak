use nnnoiseless::DenoiseState;

use crate::dsp::{TARGET_SAMPLE_RATE, amplitude_dbfs, peak_dbfs, rms_dbfs};

pub const DEFAULT_TARGET_LUFS: f64 = -18.0;
pub(super) const MAX_GAIN_DB: f64 = 30.0;
/// Maximum attenuation for overly hot microphones.
pub(super) const MIN_GAIN_DB: f64 = -24.0;
/// Upper bound on amplified output noise floor so noisy microphones don't pump hiss.
const MAX_OUTPUT_NOISE_DBFS: f64 = -50.0;
/// Peak ceiling reserved by the per-speaker saturation protector (-1 dBFS).
const PEAK_CEILING_DBFS: f64 = -1.0;

/// Minimum RNNoise neural speech probability for speech-level estimation.
const VAD_SPEECH_THRESHOLD: f32 = 0.55;
/// Maximum probability treated as background noise for noise-floor estimation.
const VAD_NOISE_THRESHOLD: f32 = 0.25;
/// Below -80 dBFS peak is treated as digital silence (excluded from noise floor).
const DIGITAL_SILENCE_PEAK: f32 = 1e-4;

/// RNNoise internal frame size (10ms at 48kHz).
const VAD_CHUNK_SAMPLES: usize = DenoiseState::FRAME_SIZE;

/// Consecutive 10ms speech subframes required to confirm genuine speech vs. transient noise/warmup.
const ADJACENT_SPEECH_CHUNKS: u32 = 8; // 80ms
/// Consecutive 10ms non-speech subframes required before updating background noise floor so
/// inter-word dips and soft consonants are never mistaken for ambient hiss.
const ADJACENT_NOISE_CHUNKS: u32 = 20; // 200ms
/// Speech accumulation horizon (~1.5s) for leaky power-domain speech level estimator.
const SPEECH_ESTIMATOR_HORIZON_SECS: f64 = 1.5;
const GAIN_DB_PER_SEC: f64 = 6.0;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FrameKind {
    Normal,
    Fec,
    Plc,
}

/// ITU-R BS.1770-4 two-stage K-weighting biquad filter at 48kHz.
struct KWeightFilter {
    // Stage 1: pre-filter high-shelf (+4 dB @ ~1.68 kHz)
    s1_z1: f64,
    s1_z2: f64,
    // Stage 2: RLB high-pass (~38 Hz)
    s2_z1: f64,
    s2_z2: f64,
}

impl KWeightFilter {
    const fn new() -> Self {
        Self {
            s1_z1: 0.0,
            s1_z2: 0.0,
            s2_z1: 0.0,
            s2_z2: 0.0,
        }
    }

    /// Filters `samples` through BS.1770-4 K-weighting and returns the mean-square power.
    fn filter_mean_square(&mut self, samples: &[f32]) -> f64 {
        if samples.is_empty() {
            return 0.0;
        }
        // Standard ITU-R BS.1770-4 Table 1 & Table 2 coefficients for fs = 48 kHz.
        const B1_0: f64 = 1.535_124_859_586_97;
        const B1_1: f64 = -2.691_696_189_406_38;
        const B1_2: f64 = 1.198_392_810_852_85;
        const A1_1: f64 = -1.690_659_293_182_41;
        const A1_2: f64 = 0.732_480_774_215_85;

        const B2_0: f64 = 1.0;
        const B2_1: f64 = -2.0;
        const B2_2: f64 = 1.0;
        const A2_1: f64 = -1.990_047_454_833_98;
        const A2_2: f64 = 0.990_072_250_366_21;

        let mut sum_sq = 0.0f64;
        for &x_f32 in samples {
            let x = f64::from(x_f32);
            // Direct Form II Transposed for stage 1
            let y1 = B1_0 * x + self.s1_z1;
            self.s1_z1 = B1_1 * x - A1_1 * y1 + self.s1_z2;
            self.s1_z2 = B1_2 * x - A1_2 * y1;
            // Direct Form II Transposed for stage 2
            let y2 = B2_0 * y1 + self.s2_z1;
            self.s2_z1 = B2_1 * y1 - A2_1 * y2 + self.s2_z2;
            self.s2_z2 = B2_2 * y1 - A2_2 * y2;
            sum_sq += y2 * y2;
        }
        sum_sq / (samples.len() as f64)
    }
}

#[derive(Clone, Copy)]
struct PowerAccumulator {
    weighted_power: f64,
    weight_sum: f64,
    speech_secs: f64,
}

impl PowerAccumulator {
    const fn new() -> Self {
        Self {
            weighted_power: 0.0,
            weight_sum: 0.0,
            speech_secs: 0.0,
        }
    }

    fn update(&mut self, mean_square: f64, weight: f64, dt_secs: f64) {
        let leak = (-dt_secs / SPEECH_ESTIMATOR_HORIZON_SECS).exp();
        self.weighted_power = self.weighted_power * leak + mean_square * weight;
        self.weight_sum = self.weight_sum * leak + weight;
        self.speech_secs = (self.speech_secs + dt_secs).min(10.0);
    }

    fn lufs(&self) -> Option<f64> {
        if self.weight_sum <= 1e-9 {
            return None;
        }
        let mean_sq = self.weighted_power / self.weight_sum;
        if mean_sq <= 1e-12 {
            return None;
        }
        Some(-0.691 + 10.0 * mean_sq.log10())
    }
}

/// Attenuates loud syllables within the current frame, independently of learned gain.
#[derive(Default)]
pub struct ShortTermProtection {
    trim_db: f64,
}

impl ShortTermProtection {
    pub fn process_in_place(&mut self, samples: &mut [f32], target_lufs: f64) {
        const RMS_MARGIN_DB: f64 = 6.0;
        const RELEASE_SECS: f64 = 0.15;
        let limit = |block: &[f32]| {
            let (sum, peak) = block.iter().fold((0.0, 0.0f32), |(sum, peak), &s| {
                (sum + f64::from(s) * f64::from(s), peak.max(s.abs()))
            });
            let rms = (sum / block.len() as f64).sqrt();
            (target_lufs + RMS_MARGIN_DB - amplitude_dbfs(rms))
                .min(PEAK_CEILING_DBFS - amplitude_dbfs(f64::from(peak)))
                .min(0.0)
        };
        for block in samples.chunks_mut(TARGET_SAMPLE_RATE as usize / 100) {
            let ceiling = limit(block);
            let previous = self.trim_db;
            if ceiling < previous {
                // Ramp over the first millisecond only as far as its own headroom allows.
                let (attack, rest) =
                    block.split_at_mut(block.len().min(TARGET_SAMPLE_RATE as usize / 1000));
                let attack_start_db = previous.min(limit(attack));
                let gain = db_to_linear(ceiling);
                ramp_gain(attack, 1, db_to_linear(attack_start_db), gain);
                for sample in rest {
                    *sample *= gain;
                }
                self.trim_db = ceiling;
            } else if previous < 0.0 {
                let dt = block.len() as f64 / f64::from(TARGET_SAMPLE_RATE);
                let released = previous * (-dt / RELEASE_SECS).exp();
                self.trim_db = if released > -0.01 {
                    ceiling
                } else {
                    released.min(ceiling)
                };
                ramp_gain(block, 1, db_to_linear(previous), db_to_linear(self.trim_db));
            }
        }
    }
}

/// WebRTC AGC2-inspired per-speaker adaptive loudness leveler:
/// - ITU-R BS.1770 K-weighted active-speech power estimation (no fixed -45 dBFS blind gate)
/// - RNNoise neural VAD on a pre-conditioned copy (original speaker audio is never denoised/altered)
/// - Background noise floor & peak crest-factor headroom constraints
/// - Persistent across speech pauses, dB-domain slew-limited gain with per-sample frame interpolation
pub struct SpeakerLeveler {
    k_filter: KWeightFilter,
    vad: Box<DenoiseState<'static>>,
    vad_in: [f32; VAD_CHUNK_SAMPLES],
    vad_out: [f32; VAD_CHUNK_SAMPLES],

    preliminary: PowerAccumulator,
    reliable: PowerAccumulator,
    adjacent_speech: u32,
    adjacent_noise: u32,
    speech_lufs: Option<f64>,

    noise_floor_dbfs: Option<f64>,
    headroom_db: f64,

    pub(super) gain_db: f64,
    previous_gain_db: Option<f64>,
    protection: ShortTermProtection,
}

impl SpeakerLeveler {
    pub fn new(previous_gain_db: Option<f64>) -> Self {
        Self {
            k_filter: KWeightFilter::new(),
            vad: DenoiseState::new(),
            vad_in: [0.0; VAD_CHUNK_SAMPLES],
            vad_out: [0.0; VAD_CHUNK_SAMPLES],
            preliminary: PowerAccumulator::new(),
            reliable: PowerAccumulator::new(),
            adjacent_speech: 0,
            adjacent_noise: 0,
            speech_lufs: None,
            noise_floor_dbfs: None,
            headroom_db: 14.0,
            gain_db: 0.0,
            previous_gain_db,
            protection: ShortTermProtection::default(),
        }
    }

    pub fn learned_gain_db(&self) -> Option<f64> {
        (self.adjacent_speech >= ADJACENT_SPEECH_CHUNKS && self.preliminary.speech_secs >= 0.5)
            .then_some(self.gain_db)
    }

    pub fn playback_gain_db(&self) -> f64 {
        self.gain_db + self.protection.trim_db
    }

    pub fn end_talkspurt(&mut self) {
        self.protection = ShortTermProtection::default();
        self.finish_speech_run();
    }

    /// Processes decoded speaker audio in place, scaling smoothly with intra-frame interpolation.
    pub fn process_in_place(&mut self, samples: &mut [f32], kind: FrameKind, target_lufs: f64) {
        if samples.is_empty() {
            return;
        }

        let prev_gain = db_to_linear(self.gain_db);
        let frame_dt = samples.len() as f64 / f64::from(TARGET_SAMPLE_RATE);

        // PLC frames are synthetic concealment audio: apply current gain without learning from them.
        if kind != FrameKind::Plc {
            let quality_weight = match kind {
                FrameKind::Normal => 1.0,
                FrameKind::Fec => 0.5,
                FrameKind::Plc => 0.0,
            };
            let has_speech = self.analyze_frame(samples, quality_weight);
            self.update_gain(frame_dt, target_lufs, has_speech);
        }

        ramp_gain(samples, 1, prev_gain, db_to_linear(self.gain_db));
        self.protection.process_in_place(samples, target_lufs);
    }

    // Release a previous voice gain without learning from music or boosting it into the limiter.
    pub fn release_voice_gain(&mut self, samples: &mut [f32], channels: usize) -> bool {
        let headroom = (PEAK_CEILING_DBFS - peak_dbfs(samples)).max(0.0);
        self.gain_db = self.playback_gain_db().min(headroom);
        self.protection = ShortTermProtection::default();
        let start = db_to_linear(self.gain_db);
        let dt = (samples.len() / channels) as f64 / f64::from(TARGET_SAMPLE_RATE);
        self.slew_to(0.0, dt);
        ramp_gain(samples, channels, start, db_to_linear(self.gain_db));
        self.gain_db == 0.0
    }

    fn analyze_frame(&mut self, samples: &[f32], quality_weight: f64) -> bool {
        let mut has_speech = false;
        for chunk in samples.chunks(VAD_CHUNK_SAMPLES) {
            let dt = chunk.len() as f64 / f64::from(TARGET_SAMPLE_RATE);
            let k_power = self.k_filter.filter_mean_square(chunk);
            let peak = chunk.iter().fold(0.0f32, |acc, &s| acc.max(s.abs()));
            if peak < DIGITAL_SILENCE_PEAK {
                self.finish_speech_run();
                continue;
            }

            let prob = self.estimate_speech_prob(chunk);
            if prob >= VAD_SPEECH_THRESHOLD {
                has_speech = true;
                self.adjacent_noise = 0;
                self.adjacent_speech = self.adjacent_speech.saturating_add(1);
                let weight = f64::from(prob) * quality_weight;
                self.preliminary.update(k_power, weight, dt);

                if self.adjacent_speech >= ADJACENT_SPEECH_CHUNKS {
                    if let Some(lufs) = self.preliminary.lufs() {
                        self.speech_lufs = Some(lufs);
                        // Update peak headroom (crest factor) conservatively on active speech.
                        let chunk_peak_db = amplitude_dbfs(f64::from(peak));
                        let crest = (chunk_peak_db - lufs).clamp(6.0, 24.0);
                        let alpha = if crest > self.headroom_db { 0.15 } else { 0.02 };
                        self.headroom_db += alpha * (crest - self.headroom_db);
                    }
                }
            } else {
                self.finish_speech_run();

                if prob <= VAD_NOISE_THRESHOLD {
                    self.adjacent_noise = self.adjacent_noise.saturating_add(1);
                    if self.adjacent_noise >= ADJACENT_NOISE_CHUNKS {
                        let noise_db = rms_dbfs(chunk);
                        if noise_db > -90.0 {
                            self.noise_floor_dbfs = Some(match self.noise_floor_dbfs {
                                None => noise_db,
                                Some(prev) => {
                                    // Track drops quickly, rises slowly so speech tails don't inflate noise floor.
                                    let alpha = if noise_db < prev { 0.12 } else { 0.02 };
                                    prev + alpha * (noise_db - prev)
                                }
                            });
                        }
                    }
                } else {
                    self.adjacent_noise = 0;
                }
            }
        }

        has_speech
    }

    fn finish_speech_run(&mut self) {
        if self.adjacent_speech >= ADJACENT_SPEECH_CHUNKS {
            self.reliable = self.preliminary;
        } else if self.adjacent_speech > 0 {
            self.preliminary = self.reliable;
        }
        self.adjacent_speech = 0;
    }

    fn estimate_speech_prob(&mut self, chunk: &[f32]) -> f32 {
        // Feed original amplitude directly to RNNoise so its absolute-energy and spectral
        // features stay within the distribution it was trained on (no fake noise boost).
        self.vad_in.fill(0.0);
        for (dst, &src) in self.vad_in.iter_mut().zip(chunk.iter()) {
            *dst = (src * 32768.0).clamp(-32768.0, 32767.0);
        }
        self.vad.process_frame(&mut self.vad_out, &self.vad_in)
    }

    fn update_gain(&mut self, dt_secs: f64, target_lufs: f64, has_speech: bool) {
        let Some(speech_lufs) = self.speech_lufs else {
            return;
        };

        let mut target_gain_db = (target_lufs - speech_lufs).clamp(MIN_GAIN_DB, MAX_GAIN_DB);
        if target_gain_db > 0.0 {
            let peak_limit = PEAK_CEILING_DBFS - (speech_lufs + self.headroom_db);
            target_gain_db = target_gain_db.min(peak_limit.max(0.0));
            if let Some(noise_db) = self.noise_floor_dbfs {
                target_gain_db = target_gain_db.min((MAX_OUTPUT_NOISE_DBFS - noise_db).max(0.0));
            }
        }
        if let Some(previous) = self.previous_gain_db.take() {
            self.gain_db = previous.clamp(target_gain_db.min(0.0), target_gain_db.max(0.0));
        }
        if target_gain_db < self.gain_db || has_speech {
            self.slew_to(target_gain_db, dt_secs);
        }
    }

    fn slew_to(&mut self, target: f64, dt_secs: f64) {
        let step = GAIN_DB_PER_SEC * dt_secs;
        self.gain_db = target.clamp(self.gain_db - step, self.gain_db + step);
    }
}

fn ramp_gain(samples: &mut [f32], channels: usize, start: f32, end: f32) {
    let frames = samples.len() / channels;
    if frames == 0 {
        return;
    }
    let step = (end - start) / frames as f32;
    for (i, frame) in samples.chunks_exact_mut(channels).enumerate() {
        let gain = start + step * (i + 1) as f32;
        for sample in frame {
            *sample *= gain;
        }
    }
}

fn db_to_linear(db: f64) -> f32 {
    10.0_f64.powf(db / 20.0) as f32
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::dsp::FRAME_SAMPLES;

    /// Generates voiced-speech-like multi-harmonic signal with pitch modulation so neural VAD
    /// classifies it as human speech rather than steady tone/noise.
    fn speech_like_frame(amp: f32, frame_idx: usize) -> Vec<f32> {
        let base = frame_idx * FRAME_SAMPLES;
        (0..FRAME_SAMPLES)
            .map(|i| {
                let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                let f0 = 155.0 + 18.0 * (2.0 * std::f32::consts::PI * 3.5 * t).sin();
                let env = 0.7 + 0.3 * (2.0 * std::f32::consts::PI * 4.2 * t).sin();
                let wave = 0.55 * (2.0 * std::f32::consts::PI * f0 * t).sin()
                    + 0.30 * (2.0 * std::f32::consts::PI * 2.0 * f0 * t).sin()
                    + 0.20 * (2.0 * std::f32::consts::PI * 3.0 * f0 * t).sin()
                    + 0.12 * (2.0 * std::f32::consts::PI * 5.0 * f0 * t).sin();
                amp * env * wave
            })
            .collect()
    }

    fn white_noise_frame(amp: f32, seed: &mut u64) -> Vec<f32> {
        (0..FRAME_SAMPLES)
            .map(|_| {
                // Deterministic xorshift64*
                *seed ^= *seed >> 12;
                *seed ^= *seed << 25;
                *seed ^= *seed >> 27;
                let v = seed.wrapping_mul(0x2545_F491_4F6C_DD1D);
                let unit = ((v >> 40) as f32 / ((1u32 << 24) as f32)) * 2.0 - 1.0;
                amp * unit
            })
            .collect()
    }

    #[test]
    fn boosts_very_quiet_speech_at_minus_50_dbfs_toward_target() {
        let mut quiet = SpeakerLeveler::new(None);
        let mut loud = SpeakerLeveler::new(None);

        let mut quiet_out_db = -120.0;
        let mut loud_out_db = -120.0;

        // 0.008 amp yields roughly -48 dBFS speech; previously got 0 dB gain due to -45 dBFS gate.
        for idx in 0..320 {
            let mut q = speech_like_frame(0.008, idx);
            let mut l = speech_like_frame(0.45, idx);
            quiet.process_in_place(&mut q, FrameKind::Normal, DEFAULT_TARGET_LUFS);
            loud.process_in_place(&mut l, FrameKind::Normal, DEFAULT_TARGET_LUFS);
            quiet_out_db = rms_dbfs(&q);
            loud_out_db = rms_dbfs(&l);
        }

        assert!(quiet.gain_db > 15.0, "gain = {} dB", quiet.gain_db);
        let diff = (quiet_out_db - loud_out_db).abs();
        assert!(
            diff < 5.0,
            "expected quiet ({quiet_out_db:.1} dBFS) and loud ({loud_out_db:.1} dBFS) to converge, diff={diff:.1} dB"
        );
    }

    #[test]
    fn previous_gain_waits_for_speech_and_respects_current_level() {
        let mut leveler = SpeakerLeveler::new(Some(20.0));
        leveler.process_in_place(
            &mut [0.0; FRAME_SAMPLES],
            FrameKind::Normal,
            DEFAULT_TARGET_LUFS,
        );
        assert_eq!(leveler.gain_db, 0.0);
        leveler.speech_lufs = Some(-21.0);
        leveler.update_gain(0.02, DEFAULT_TARGET_LUFS, true);
        assert_eq!(leveler.gain_db, 3.0);
    }

    #[test]
    fn changing_target_slews_speech_gain_at_six_db_per_second() {
        let mut leveler = SpeakerLeveler::new(None);
        leveler.speech_lufs = Some(-24.0);
        for target in [-18.0, -24.0] {
            for _ in 0..50 {
                let before = leveler.gain_db;
                leveler.update_gain(0.02, target, true);
                assert!((leveler.gain_db - before).abs() <= 0.12 + 1e-9);
            }
            assert!((-24.0 + leveler.gain_db - target).abs() < 1e-9);
        }
    }

    #[test]
    fn does_not_boost_pure_noise_or_silence() {
        let mut lvl = SpeakerLeveler::new(None);
        let mut seed = 0xCAFE_BABE_1234_5678u64;
        for _ in 0..80 {
            let mut noise = white_noise_frame(0.015, &mut seed);
            lvl.process_in_place(&mut noise, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }
        assert!(
            lvl.gain_db.abs() < 1.0,
            "expected no boost on broadband noise, got {:.2} dB",
            lvl.gain_db
        );
    }

    #[test]
    fn noise_floor_constraint_caps_boost_for_noisy_quiet_mic() {
        let mut lvl = SpeakerLeveler::new(None);
        let mut seed = 0x1234_5678_9ABC_DEF0u64;

        // First establish a noticeable background noise floor around -48 dBFS.
        for _ in 0..40 {
            let mut noise = white_noise_frame(0.007, &mut seed);
            lvl.process_in_place(&mut noise, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }
        // Then mix very quiet speech with that noise floor.
        for idx in 0..60 {
            let mut frame = speech_like_frame(0.012, idx);
            let noise = white_noise_frame(0.007, &mut seed);
            for (s, n) in frame.iter_mut().zip(noise.iter()) {
                *s += *n;
            }
            lvl.process_in_place(&mut frame, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }

        let Some(noise) = lvl.noise_floor_dbfs else {
            panic!("noise floor was not learned")
        };
        let limit = (MAX_OUTPUT_NOISE_DBFS - noise).max(0.0);
        assert!(
            lvl.speech_lufs
                .is_some_and(|lufs| DEFAULT_TARGET_LUFS - lufs > limit)
        );
        assert!(
            lvl.gain_db <= limit + 1e-6,
            "noise={noise}, gain={}",
            lvl.gain_db
        );
    }

    #[test]
    fn plc_frames_do_not_corrupt_learned_gain() {
        let mut lvl = SpeakerLeveler::new(None);
        for idx in 0..60 {
            let mut f = speech_like_frame(0.02, idx);
            lvl.process_in_place(&mut f, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }
        let learned = lvl.gain_db;
        assert!(learned > 6.0);

        for _ in 0..20 {
            let mut plc = vec![0.9f32; FRAME_SAMPLES];
            lvl.process_in_place(&mut plc, FrameKind::Plc, DEFAULT_TARGET_LUFS);
        }
        assert!(
            (lvl.gain_db - learned).abs() < 1e-6,
            "PLC frames must not alter learned gain: before={learned:.2}, after={:.2}",
            lvl.gain_db
        );
    }
}
