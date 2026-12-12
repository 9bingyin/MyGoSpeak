use nnnoiseless::DenoiseState;

use crate::dsp::{TARGET_SAMPLE_RATE, peak_dbfs, rms_dbfs};

pub const DEFAULT_TARGET_LUFS: f64 = -18.0;
const MAX_GAIN_DB: f64 = 30.0;
/// Maximum attenuation for overly hot microphones.
const MIN_GAIN_DB: f64 = -24.0;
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

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum GainLimitReason {
    None,
    ColdStart,
    NoiseFloor,
    PeakHeadroom,
    MaxGain,
}

impl GainLimitReason {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::None => "",
            Self::ColdStart => "cold",
            Self::NoiseFloor => "noise",
            Self::PeakHeadroom => "peak",
            Self::MaxGain => "max",
        }
    }
}

/// Real-time per-speaker loudness and gain telemetry for diagnostics.
#[derive(Clone, Copy, Debug)]
pub struct LevelDebugSnapshot {
    pub input_lufs: f64,
    pub output_lufs: f64,
    pub gain_db: f64,
    pub noise_dbfs: f64,
    pub speech_prob: f64,
    pub limit_reason: GainLimitReason,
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

    gain_db: f64,
    pub bypassed: bool,
    last_speech_prob: f64,
    last_limit_reason: GainLimitReason,
}

impl SpeakerLeveler {
    pub fn new() -> Self {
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
            bypassed: false,
            last_speech_prob: 0.0,
            last_limit_reason: GainLimitReason::ColdStart,
        }
    }

    /// Processes decoded speaker audio in place, scaling smoothly with intra-frame interpolation.
    pub fn process_in_place(&mut self, samples: &mut [f32], kind: FrameKind, target_lufs: f64) {
        if samples.is_empty() {
            return;
        }

        self.bypassed = false;
        let prev_gain = db_to_linear(self.gain_db);
        let frame_dt = samples.len() as f64 / f64::from(TARGET_SAMPLE_RATE);

        // PLC frames are synthetic concealment audio: apply current gain without learning from them.
        if kind != FrameKind::Plc {
            let quality_weight = match kind {
                FrameKind::Normal => 1.0,
                FrameKind::Fec => 0.5,
                FrameKind::Plc => 0.0,
            };
            self.analyze_frame(samples, quality_weight);
            self.update_gain(frame_dt, target_lufs);
        }

        ramp_gain(samples, 1, prev_gain, db_to_linear(self.gain_db));
    }

    // Release a previous voice gain without learning from music or boosting it into the limiter.
    pub fn release_voice_gain(&mut self, samples: &mut [f32], channels: usize) -> bool {
        self.bypassed = true;
        let headroom = (PEAK_CEILING_DBFS - peak_dbfs(samples)).max(0.0);
        self.gain_db = self.gain_db.min(headroom);
        let start = db_to_linear(self.gain_db);
        let dt = (samples.len() / channels) as f64 / f64::from(TARGET_SAMPLE_RATE);
        self.slew_to(0.0, dt);
        ramp_gain(samples, channels, start, db_to_linear(self.gain_db));
        self.gain_db == 0.0
    }

    pub fn debug_snapshot(&self) -> LevelDebugSnapshot {
        let input_lufs = self.speech_lufs.unwrap_or(-90.0);
        LevelDebugSnapshot {
            input_lufs,
            output_lufs: input_lufs + self.gain_db,
            gain_db: self.gain_db,
            noise_dbfs: self.noise_floor_dbfs.unwrap_or(-90.0),
            speech_prob: self.last_speech_prob,
            limit_reason: self.last_limit_reason,
        }
    }

    fn analyze_frame(&mut self, samples: &[f32], quality_weight: f64) {
        let mut max_prob = 0.0f32;
        let mut chunk_offset = 0usize;

        while chunk_offset < samples.len() {
            let end = (chunk_offset + VAD_CHUNK_SAMPLES).min(samples.len());
            let chunk = &samples[chunk_offset..end];
            chunk_offset = end;

            let dt = chunk.len() as f64 / f64::from(TARGET_SAMPLE_RATE);
            let k_power = self.k_filter.filter_mean_square(chunk);
            let prob = self.estimate_speech_prob(chunk);
            if prob > max_prob {
                max_prob = prob;
            }

            let peak = chunk.iter().fold(0.0f32, |acc, &s| acc.max(s.abs()));
            if peak < DIGITAL_SILENCE_PEAK {
                self.finish_speech_run();
                continue;
            }

            if prob >= VAD_SPEECH_THRESHOLD {
                self.adjacent_noise = 0;
                self.adjacent_speech = self.adjacent_speech.saturating_add(1);
                let weight = f64::from(prob) * quality_weight;
                self.preliminary.update(k_power, weight, dt);

                if self.adjacent_speech >= ADJACENT_SPEECH_CHUNKS {
                    if let Some(lufs) = self.preliminary.lufs() {
                        self.speech_lufs = Some(lufs);
                        // Update peak headroom (crest factor) conservatively on active speech.
                        let chunk_peak_db = peak_dbfs(chunk);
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

        self.last_speech_prob = f64::from(max_prob);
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
        let peak = chunk.iter().fold(0.0f32, |acc, &s| acc.max(s.abs()));
        if peak < DIGITAL_SILENCE_PEAK {
            return 0.0;
        }

        // Feed original amplitude directly to RNNoise so its absolute-energy and spectral
        // features stay within the distribution it was trained on (no fake noise boost).
        self.vad_in.fill(0.0);
        for (dst, &src) in self.vad_in.iter_mut().zip(chunk.iter()) {
            *dst = (src * 32768.0).clamp(-32768.0, 32767.0);
        }
        self.vad.process_frame(&mut self.vad_out, &self.vad_in)
    }

    fn update_gain(&mut self, dt_secs: f64, target_lufs: f64) {
        let Some(speech_lufs) = self.speech_lufs else {
            self.last_limit_reason = GainLimitReason::ColdStart;
            return;
        };

        let raw_desired = target_lufs - speech_lufs;
        let (target_gain_db, reason) = if raw_desired <= 0.0 {
            (raw_desired.max(MIN_GAIN_DB), GainLimitReason::None)
        } else {
            let mut allowed = raw_desired;
            let mut limit_reason = GainLimitReason::None;

            if allowed > MAX_GAIN_DB {
                allowed = MAX_GAIN_DB;
                limit_reason = GainLimitReason::MaxGain;
            }

            // Peak headroom constraint: avoid driving typical speech peaks into the bus limiter.
            let peak_allowed = (PEAK_CEILING_DBFS - (speech_lufs + self.headroom_db)).max(0.0);
            if peak_allowed < allowed {
                allowed = peak_allowed;
                limit_reason = GainLimitReason::PeakHeadroom;
            }

            // Noise floor constraint: cap boost so background hiss stays below MAX_OUTPUT_NOISE_DBFS.
            if let Some(noise_db) = self.noise_floor_dbfs {
                let noise_allowed = (MAX_OUTPUT_NOISE_DBFS - noise_db).max(0.0);
                if noise_allowed < allowed {
                    allowed = noise_allowed;
                    limit_reason = GainLimitReason::NoiseFloor;
                }
            }

            (allowed, limit_reason)
        };

        self.last_limit_reason = reason;

        if target_gain_db < self.gain_db || self.last_speech_prob >= f64::from(VAD_SPEECH_THRESHOLD)
        {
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
        let mut quiet = SpeakerLeveler::new();
        let mut loud = SpeakerLeveler::new();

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

        let snap = quiet.debug_snapshot();
        assert!(
            snap.gain_db > 15.0,
            "expected > +15 dB boost for very quiet speech, got {:.1} dB (input={:.1} LUFS, limit={:?})",
            snap.gain_db,
            snap.input_lufs,
            snap.limit_reason
        );
        let diff = (quiet_out_db - loud_out_db).abs();
        assert!(
            diff < 5.0,
            "expected quiet ({quiet_out_db:.1} dBFS) and loud ({loud_out_db:.1} dBFS) to converge, diff={diff:.1} dB"
        );
    }

    #[test]
    fn changing_target_slews_speech_gain_at_six_db_per_second() {
        let mut leveler = SpeakerLeveler::new();
        leveler.speech_lufs = Some(-24.0);
        leveler.last_speech_prob = 1.0;
        for target in [-18.0, -24.0] {
            for _ in 0..50 {
                let before = leveler.gain_db;
                leveler.update_gain(0.02, target);
                assert!((leveler.gain_db - before).abs() <= 0.12 + 1e-9);
            }
            assert!((leveler.debug_snapshot().output_lufs - target).abs() < 1e-9);
        }
    }

    #[test]
    fn does_not_boost_pure_noise_or_silence() {
        let mut lvl = SpeakerLeveler::new();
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
        let mut lvl = SpeakerLeveler::new();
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

        let snap = lvl.debug_snapshot();
        assert_eq!(
            snap.limit_reason,
            GainLimitReason::NoiseFloor,
            "expected noise floor constraint to engage, got {:?}",
            snap
        );
        assert!(
            snap.gain_db <= (MAX_OUTPUT_NOISE_DBFS - snap.noise_dbfs).max(0.0) + 1e-6,
            "amplified noise should stay bounded: noise={:.1}, gain={:.1}",
            snap.noise_dbfs,
            snap.gain_db
        );
    }

    #[test]
    fn plc_frames_do_not_corrupt_learned_gain() {
        let mut lvl = SpeakerLeveler::new();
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
