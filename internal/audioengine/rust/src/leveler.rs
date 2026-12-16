use nnnoiseless::DenoiseState;

use crate::dsp::{TARGET_SAMPLE_RATE, amplitude_dbfs, peak_dbfs, rms_dbfs};

pub const DEFAULT_TARGET_LUFS: f64 = -18.0;
pub(super) const MIN_SPEECH_LUFS: f64 = -70.0;
pub(super) const MAX_SPEECH_LUFS: f64 = -1.0;

const MAX_GAIN_DB: f64 = 30.0;
/// Maximum attenuation for overly hot microphones.
const MIN_GAIN_DB: f64 = -24.0;
/// Upper bound on amplified output noise floor so noisy microphones don't pump hiss.
const MAX_OUTPUT_NOISE_DBFS: f64 = -50.0;
/// Peak ceiling reserved by short-term protection and voice-gain release (-1 dBFS).
const PEAK_CEILING_DBFS: f64 = -1.0;

/// Minimum RNNoise neural speech probability for speech-level estimation.
const VAD_SPEECH_THRESHOLD: f32 = 0.55;
/// Maximum probability treated as background noise for noise-floor estimation.
const VAD_NOISE_THRESHOLD: f32 = 0.25;
/// Below -80 dBFS peak is treated as digital silence (excluded from noise floor and speech).
const DIGITAL_SILENCE_PEAK: f32 = 1e-4;
/// RNNoise internal frame size (10 ms at 48 kHz).
const VAD_CHUNK_SAMPLES: usize = DenoiseState::FRAME_SIZE;

/// Consecutive 10 ms speech subframes (80 ms) required to confirm active speech vs. RNNoise warmup/noise.
const SPEECH_CONFIRM_CHUNKS: u32 = 8;
/// Consecutive 10 ms non-speech subframes (200 ms) required before updating the noise floor so
/// inter-word dips and soft consonants are never mistaken for ambient hiss.
const NOISE_CONFIRM_CHUNKS: u32 = 20;

/// Exponential time constant (~1.5 s) for active speech loudness estimation.
const SPEECH_ESTIMATOR_HORIZON_SECS: f64 = 1.5;
/// Active speech duration after which remembered boost startup is retired in favor of live tracking.
const REMEMBERED_BOOST_WINDOW_SECS: f64 = 0.5;
/// Minimum active speech observed in the current session before updating persisted loudness.
const MIN_LEARNED_SPEECH_SECS: f64 = 1.5;

/// Steady-state gain slew rate for small adjustments.
const STEADY_GAIN_DB_PER_SEC: f64 = 6.0;
/// Fast capture gain slew rate when far from target loudness.
const FAST_GAIN_DB_PER_SEC: f64 = 24.0;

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
            let y1 = B1_0 * x + self.s1_z1;
            self.s1_z1 = B1_1 * x - A1_1 * y1 + self.s1_z2;
            self.s1_z2 = B1_2 * x - A1_2 * y1;
            let y2 = B2_0 * y1 + self.s2_z1;
            self.s2_z1 = B2_1 * y1 - A2_1 * y2 + self.s2_z2;
            self.s2_z2 = B2_2 * y1 - A2_2 * y2;
            sum_sq += y2 * y2;
        }
        sum_sq / (samples.len() as f64)
    }
}

struct PowerAccumulator {
    weighted_power: f64,
    weight_sum: f64,
}

impl PowerAccumulator {
    const fn new() -> Self {
        Self {
            weighted_power: 0.0,
            weight_sum: 0.0,
        }
    }

    fn update(&mut self, mean_square: f64, weight: f64, dt_secs: f64) {
        let leak = (-dt_secs / SPEECH_ESTIMATOR_HORIZON_SECS).exp();
        self.weighted_power = self.weighted_power * leak + mean_square * weight;
        self.weight_sum = self.weight_sum * leak + weight;
    }

    fn lufs(&self) -> Option<f64> {
        if self.weight_sum <= 1e-9 {
            return None;
        }
        let mean_sq = self.weighted_power / self.weight_sum;
        if mean_sq <= 1e-12 {
            return None;
        }
        Some((-0.691 + 10.0 * mean_sq.log10()).clamp(MIN_SPEECH_LUFS, MAX_SPEECH_LUFS))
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

/// Per-speaker adaptive loudness leveler:
/// - ITU-R BS.1770 K-weighted active-speech loudness estimation (current session only)
/// - RNNoise neural VAD on a copy (original speaker audio is never denoised)
/// - Background noise floor constraint and error-adaptive gain slew (6..24 dB/s)
/// - Short-term RMS and peak protection against sudden loud speech
pub struct SpeakerLeveler {
    k_filter: KWeightFilter,
    vad: Option<Box<DenoiseState<'static>>>,
    vad_in: [f32; VAD_CHUNK_SAMPLES],
    vad_out: [f32; VAD_CHUNK_SAMPLES],

    speech_power: PowerAccumulator,
    speech_lufs: Option<f64>,
    speech_secs: f64,
    speech_run: u32,
    noise_run: u32,
    noise_floor_dbfs: Option<f64>,

    remembered_speech_lufs: Option<f64>,
    pub(super) gain_db: f64,
    protection: ShortTermProtection,
}

impl SpeakerLeveler {
    pub fn new(remembered_speech_lufs: Option<f64>, target_lufs: f64) -> Self {
        let remembered =
            remembered_speech_lufs.filter(|v| (MIN_SPEECH_LUFS..=MAX_SPEECH_LUFS).contains(v));
        // Apply remembered attenuation immediately to guard hot mics, but wait for confirmed
        // speech before applying positive boost so background noise is never amplified.
        let gain_db = remembered.map_or(0.0, |lufs| (target_lufs - lufs).clamp(MIN_GAIN_DB, 0.0));
        Self {
            k_filter: KWeightFilter::new(),
            vad: None,
            vad_in: [0.0; VAD_CHUNK_SAMPLES],
            vad_out: [0.0; VAD_CHUNK_SAMPLES],
            speech_power: PowerAccumulator::new(),
            speech_lufs: None,
            speech_secs: 0.0,
            speech_run: 0,
            noise_run: 0,
            noise_floor_dbfs: None,
            remembered_speech_lufs: remembered,
            gain_db,
            protection: ShortTermProtection::default(),
        }
    }

    pub fn playback_gain_db(&self) -> f64 {
        self.gain_db + self.protection.trim_db
    }

    pub fn end_talkspurt(&mut self) {
        self.k_filter = KWeightFilter::new();
        // Drop RNNoise temporal state across talkspurts so stale GRU state cannot trigger
        // false speech detection on the next talkspurt (and frees memory for idle speakers).
        self.vad = None;
        self.protection = ShortTermProtection::default();
        self.speech_run = 0;
    }

    /// Processes decoded speaker audio in place with intra-frame gain interpolation.
    /// Returns the learned speech loudness when this frame updated an established speech estimate.
    pub fn process_in_place(
        &mut self,
        samples: &mut [f32],
        kind: FrameKind,
        target_lufs: f64,
    ) -> Option<f64> {
        if samples.is_empty() {
            return None;
        }

        let prev_gain = db_to_linear(self.gain_db);
        let frame_dt = samples.len() as f64 / f64::from(TARGET_SAMPLE_RATE);

        let mut confirmed_speech = false;
        // A recovered slot can include synthetic samples even when it contains FEC.
        if kind == FrameKind::Normal {
            confirmed_speech = self.analyze_frame(samples);
            self.update_gain(frame_dt, target_lufs, confirmed_speech);
        }

        ramp_gain(samples, 1, prev_gain, db_to_linear(self.gain_db));
        self.protection.process_in_place(samples, target_lufs);

        (confirmed_speech && self.speech_secs >= MIN_LEARNED_SPEECH_SECS)
            .then_some(self.speech_lufs)
            .flatten()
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

    fn analyze_frame(&mut self, samples: &[f32]) -> bool {
        let mut confirmed_speech = false;
        for chunk in samples.chunks(VAD_CHUNK_SAMPLES) {
            let dt = chunk.len() as f64 / f64::from(TARGET_SAMPLE_RATE);
            let k_power = self.k_filter.filter_mean_square(chunk);
            let peak = chunk.iter().fold(0.0f32, |acc, &s| acc.max(s.abs()));
            if peak < DIGITAL_SILENCE_PEAK {
                self.speech_run = 0;
                continue;
            }

            let prob = self.estimate_speech_prob(chunk);
            if prob >= VAD_SPEECH_THRESHOLD {
                self.noise_run = 0;
                self.speech_run = self.speech_run.saturating_add(1);
                if self.speech_run >= SPEECH_CONFIRM_CHUNKS {
                    self.speech_power.update(k_power, f64::from(prob), dt);
                    self.speech_secs = (self.speech_secs + dt).min(MIN_LEARNED_SPEECH_SECS);
                    if let Some(lufs) = self.speech_power.lufs() {
                        self.speech_lufs = Some(lufs);
                        confirmed_speech = true;
                    }
                }
            } else {
                self.speech_run = 0;
                if prob <= VAD_NOISE_THRESHOLD {
                    self.noise_run = self.noise_run.saturating_add(1);
                    if self.noise_run >= NOISE_CONFIRM_CHUNKS {
                        let noise_db = rms_dbfs(chunk);
                        if noise_db > -90.0 {
                            update_floor(&mut self.noise_floor_dbfs, noise_db, 0.12, 0.02);
                        }
                    }
                } else {
                    self.noise_run = 0;
                }
            }
        }
        confirmed_speech
    }

    fn estimate_speech_prob(&mut self, chunk: &[f32]) -> f32 {
        // Feed original amplitude directly to RNNoise so its absolute-energy and spectral
        // features stay within the distribution it was trained on.
        self.vad_in.fill(0.0);
        for (dst, &src) in self.vad_in.iter_mut().zip(chunk.iter()) {
            *dst = (src * 32768.0).clamp(-32768.0, 32767.0);
        }
        self.vad
            .get_or_insert_with(DenoiseState::new)
            .process_frame(&mut self.vad_out, &self.vad_in)
    }

    fn update_gain(&mut self, dt_secs: f64, target_lufs: f64, confirmed_speech: bool) {
        let Some(speech_lufs) = self.speech_lufs else {
            return;
        };

        let mut target_gain_db = (target_lufs - speech_lufs).clamp(MIN_GAIN_DB, MAX_GAIN_DB);
        if target_gain_db > 0.0 {
            if let Some(noise_db) = self.noise_floor_dbfs {
                target_gain_db = target_gain_db.min((MAX_OUTPUT_NOISE_DBFS - noise_db).max(0.0));
            }
        }

        if confirmed_speech {
            if let Some(remembered_lufs) = self.remembered_speech_lufs {
                let remembered_gain =
                    (target_lufs - remembered_lufs).clamp(MIN_GAIN_DB, MAX_GAIN_DB);
                let safe_remembered =
                    remembered_gain.clamp(target_gain_db.min(0.0), target_gain_db.max(0.0));
                if target_gain_db > 0.0 && safe_remembered > self.gain_db {
                    self.gain_db = safe_remembered;
                }
                if self.speech_secs >= REMEMBERED_BOOST_WINDOW_SECS
                    || (self.gain_db - remembered_gain).abs() <= 0.5
                {
                    self.remembered_speech_lufs = None;
                }
            }
        }

        if target_gain_db < self.gain_db || confirmed_speech {
            self.slew_to(target_gain_db, dt_secs);
        }
    }

    fn slew_to(&mut self, target: f64, dt_secs: f64) {
        let diff = (target - self.gain_db).abs();
        let rate = (STEADY_GAIN_DB_PER_SEC + 3.0 * (diff - 3.0).max(0.0)).min(FAST_GAIN_DB_PER_SEC);
        let step = rate * dt_secs;
        self.gain_db = target.clamp(self.gain_db - step, self.gain_db + step);
    }
}

fn update_floor(floor: &mut Option<f64>, sample_db: f64, alpha_down: f64, alpha_up: f64) {
    *floor = Some(match *floor {
        None => sample_db,
        Some(prev) => {
            let alpha = if sample_db < prev {
                alpha_down
            } else {
                alpha_up
            };
            prev + alpha * (sample_db - prev)
        }
    });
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
    use crate::jitter::MAX_RECV_OPUS_BYTES;
    use opus_codec::{Channels, Decoder, Encoder};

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

    fn lowpass_noise_frame(amp: f32, seed: &mut u64, state: &mut f32) -> Vec<f32> {
        white_noise_frame(amp, seed)
            .into_iter()
            .map(|x| {
                *state += 0.08 * (x - *state);
                *state
            })
            .collect()
    }

    fn sine_frame(amp: f32, freq_hz: f32, frame_idx: usize) -> Vec<f32> {
        let base = frame_idx * FRAME_SAMPLES;
        (0..FRAME_SAMPLES)
            .map(|i| {
                let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                amp * (2.0 * std::f32::consts::PI * freq_hz * t).sin()
            })
            .collect()
    }

    #[test]
    fn boosts_very_quiet_speech_quickly_toward_target() {
        let mut quiet = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        let mut loud = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);

        let mut quiet_out_db = -120.0;
        let mut loud_out_db = -120.0;

        // 0.008 amp (~-50 LUFS) should boost quickly within 1 s and converge within ~2.4 s.
        for idx in 0..120 {
            let mut q = speech_like_frame(0.008, idx);
            let mut l = speech_like_frame(0.45, idx);
            quiet.process_in_place(&mut q, FrameKind::Normal, DEFAULT_TARGET_LUFS);
            loud.process_in_place(&mut l, FrameKind::Normal, DEFAULT_TARGET_LUFS);
            if idx == 49 {
                assert!(
                    quiet.gain_db > 15.0,
                    "expected >15 dB boost within 1s, got {:.1} dB",
                    quiet.gain_db
                );
            }
            quiet_out_db = rms_dbfs(&q);
            loud_out_db = rms_dbfs(&l);
        }

        assert!(quiet.gain_db > 25.0, "gain = {} dB", quiet.gain_db);
        let diff = (quiet_out_db - loud_out_db).abs();
        assert!(
            diff < 5.0,
            "expected quiet ({quiet_out_db:.1} dBFS) and loud ({loud_out_db:.1} dBFS) to converge, diff={diff:.1} dB"
        );
    }

    #[test]
    fn remembered_boost_waits_for_speech_without_amplifying_opus_noise()
    -> Result<(), opus_codec::Error> {
        let mut lvl = SpeakerLeveler::new(Some(-42.0), DEFAULT_TARGET_LUFS);
        assert_eq!(lvl.gain_db, 0.0);

        // Intermittent 160 ms white-noise bursts round-tripped through real Opus encode/decode
        // must never trigger remembered boost, spike gain, or persist bogus history.
        let mut encoder = Encoder::voice()?;
        let mut decoder = Decoder::new(Channels::Mono)?;
        let mut packet = [0u8; MAX_RECV_OPUS_BYTES];
        let mut seed = 0xDEAD_BEEF_1234_5678u64;
        let mut max_gain_db = 0.0f64;
        for _ in 0..25 {
            for _ in 0..8 {
                let noise = white_noise_frame(0.004, &mut seed);
                let len = encoder.encode_frame(&noise, &mut packet)?;
                let decoded = decoder.decode_packet(&packet[..len])?;
                let in_db = rms_dbfs(decoded);
                assert_eq!(
                    lvl.process_in_place(decoded, FrameKind::Normal, DEFAULT_TARGET_LUFS),
                    None
                );
                max_gain_db = max_gain_db.max(lvl.gain_db);
                assert!(rms_dbfs(decoded) <= in_db + 0.5);
            }
            lvl.end_talkspurt();
            encoder = Encoder::voice()?;
            decoder.reset()?;
        }
        assert_eq!(max_gain_db, 0.0);
        assert_eq!(lvl.gain_db, 0.0);

        // Once real speech arrives, remembered boost recovers immediately for the current target.
        let mut adapted = SpeakerLeveler::new(Some(-42.0), -14.0);
        for idx in 0..8 {
            let mut f = speech_like_frame(0.015, idx);
            adapted.process_in_place(&mut f, FrameKind::Normal, -14.0);
        }
        assert!(
            adapted.gain_db > 20.0,
            "expected fast remembered boost recovery, got {:.1} dB",
            adapted.gain_db
        );
        Ok(())
    }

    #[test]
    fn unconfirmed_short_bursts_do_not_ratchet_gain_upward() {
        let mut lvl = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        // Establish an initial quiet speech estimate (~240 ms).
        for idx in 0..12 {
            let mut f = speech_like_frame(0.01, idx);
            lvl.process_in_place(&mut f, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }
        let baseline = lvl.gain_db;
        assert!(baseline > 0.0);
        lvl.end_talkspurt();

        // Repeated 60 ms bursts (< 80 ms confirmation) of loud audio must not push gain higher.
        for burst in 0..30 {
            for frame in 0..3 {
                let mut loud = speech_like_frame(0.2, burst * 3 + frame);
                assert_eq!(
                    lvl.process_in_place(&mut loud, FrameKind::Normal, DEFAULT_TARGET_LUFS),
                    None
                );
            }
            lvl.end_talkspurt();
        }
        assert!(
            lvl.gain_db <= baseline + 1e-9,
            "unconfirmed bursts raised gain: {baseline:.2} -> {:.2}",
            lvl.gain_db
        );
    }

    #[test]
    fn loud_history_attenuates_immediately_and_recovers_fast_when_mic_gets_quiet() {
        // Remembered -15 LUFS speaker starts attenuated (-3 dB) for -18 LUFS target.
        let mut lvl = SpeakerLeveler::new(Some(-15.0), DEFAULT_TARGET_LUFS);
        assert!((lvl.gain_db - (-3.0)).abs() < 1e-9);

        // Switching to a very quiet mic (~-48 LUFS) must not be dragged down by old power.
        for idx in 0..75 {
            let mut f = speech_like_frame(0.01, idx);
            lvl.process_in_place(&mut f, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }
        assert!(
            lvl.gain_db > 20.0,
            "expected quiet mic after loud history to boost >20 dB within 1.5s, got {:.1} dB",
            lvl.gain_db
        );
    }

    #[test]
    fn steady_adjustments_slew_gently_while_large_gaps_capture_fast() {
        let mut leveler = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        leveler.speech_lufs = Some(-20.0);
        // Within 3 dB gap: strictly <= 6 dB/s (0.12 dB per 20 ms frame).
        for _ in 0..20 {
            let before = leveler.gain_db;
            leveler.update_gain(0.02, -18.0, true);
            assert!((leveler.gain_db - before).abs() <= 0.12 + 1e-9);
        }
        assert!((leveler.gain_db - 2.0).abs() < 1e-9);

        // Large 24 dB gap: fast capture up to 24 dB/s (0.48 dB per 20 ms frame).
        leveler.gain_db = 0.0;
        leveler.speech_lufs = Some(-42.0);
        let before = leveler.gain_db;
        leveler.update_gain(0.02, -18.0, true);
        assert!((leveler.gain_db - before - 0.48).abs() < 1e-9);
    }

    #[test]
    fn does_not_boost_broadband_lowpass_noise_or_steady_hum() {
        // Broadband white noise.
        let mut white = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        let mut seed = 0xCAFE_BABE_1234_5678u64;
        for _ in 0..100 {
            let mut noise = white_noise_frame(0.015, &mut seed);
            assert_eq!(
                white.process_in_place(&mut noise, FrameKind::Normal, DEFAULT_TARGET_LUFS),
                None
            );
        }
        assert!(white.gain_db < 1.0, "white noise gain={:.2}", white.gain_db);

        // Low-pass filtered in-band random noise (~-55 dBFS).
        let mut lowpass = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        let mut lp_state = 0.0f32;
        for _ in 0..150 {
            let mut noise = lowpass_noise_frame(0.015, &mut seed, &mut lp_state);
            assert_eq!(
                lowpass.process_in_place(&mut noise, FrameKind::Normal, DEFAULT_TARGET_LUFS),
                None
            );
        }
        assert!(
            lowpass.gain_db < 3.0,
            "low-pass noise gain={:.2}",
            lowpass.gain_db
        );

        // Steady 100 Hz hum (~-55 dBFS).
        let mut hum = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        for idx in 0..150 {
            let mut frame = sine_frame(0.0025, 100.0, idx);
            assert_eq!(
                hum.process_in_place(&mut frame, FrameKind::Normal, DEFAULT_TARGET_LUFS),
                None
            );
        }
        assert!(hum.gain_db < 12.0, "100 Hz hum gain={:.2}", hum.gain_db);
    }

    #[test]
    fn noise_floor_constraint_caps_boost_for_noisy_quiet_mic() {
        let mut lvl = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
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
    fn recovered_frames_do_not_corrupt_learned_gain() {
        let mut lvl = SpeakerLeveler::new(None, DEFAULT_TARGET_LUFS);
        for idx in 0..60 {
            let mut f = speech_like_frame(0.02, idx);
            lvl.process_in_place(&mut f, FrameKind::Normal, DEFAULT_TARGET_LUFS);
        }
        let learned = lvl.gain_db;
        assert!(learned > 6.0);

        for kind in [FrameKind::Plc, FrameKind::Fec] {
            for idx in 0..20 {
                let mut frame = speech_like_frame(0.9, idx);
                assert_eq!(
                    lvl.process_in_place(&mut frame, kind, DEFAULT_TARGET_LUFS),
                    None
                );
            }
        }
        assert!(
            (lvl.gain_db - learned).abs() < 1e-6,
            "recovered frames must not alter learned gain: before={learned:.2}, after={:.2}",
            lvl.gain_db
        );
    }
}
