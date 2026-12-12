use std::collections::{HashMap, VecDeque};

use crate::codec::VoiceDecoder;
use crate::dsp::{BusLimiter, FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::error::AudioError;
use crate::jitter::{AdaptiveJitterBuffer, MAX_RECV_OPUS_BYTES, PopAction, PushOutcome};
use crate::leveler::{FrameKind, LevelDebugSnapshot, SpeakerLeveler};
use crate::stats::AtomicStats;

const MAX_PCM_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
const IDLE_PRUNE_SAMPLES: usize = (TARGET_SAMPLE_RATE as usize) * 2;

struct SpeakerTrack {
    pcm_queue: VecDeque<f32>,
    jitter: AdaptiveJitterBuffer,
    decoder: Option<VoiceDecoder>,
    packet_scratch: [u8; MAX_RECV_OPUS_BYTES],
    idle_samples: usize,
}

impl SpeakerTrack {
    fn new(decoder: Option<VoiceDecoder>) -> Self {
        Self {
            pcm_queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            jitter: AdaptiveJitterBuffer::new(),
            decoder,
            packet_scratch: [0; MAX_RECV_OPUS_BYTES],
            idle_samples: 0,
        }
    }

    fn enqueue_pcm(
        &mut self,
        samples: &mut [f32],
        leveler: &mut SpeakerLeveler,
        auto_leveling: bool,
    ) {
        self.idle_samples = 0;
        if auto_leveling {
            leveler.process_in_place(samples, FrameKind::Normal);
        }
        Self::push_to_ring(&mut self.pcm_queue, samples);
    }

    fn refill_from_jitter(
        &mut self,
        needed: usize,
        leveler: &mut SpeakerLeveler,
        auto_leveling: bool,
        stats: &AtomicStats,
    ) {
        while self.pcm_queue.len() < needed {
            let action = self.jitter.pop_deadline(&mut self.packet_scratch);
            match action {
                PopAction::Idle => break,
                PopAction::EndOfSpeech => {
                    if let Some(dec) = self.decoder.as_mut() {
                        let _ = dec.reset();
                    }
                    break;
                }
                PopAction::Decode { len } => {
                    let Some(dec) = self.decoder.as_mut() else {
                        break;
                    };
                    if let Ok(decoded) = dec.decode_packet(&self.packet_scratch[..len]) {
                        if auto_leveling {
                            leveler.process_in_place(decoded, FrameKind::Normal);
                        }
                        Self::push_to_ring(&mut self.pcm_queue, decoded);
                    }
                }
                PopAction::Fec {
                    len,
                    expected_samples,
                } => {
                    let Some(dec) = self.decoder.as_mut() else {
                        break;
                    };
                    if let Ok(decoded) =
                        dec.decode_fec(&self.packet_scratch[..len], expected_samples)
                    {
                        stats.inc_frame_fec();
                        if auto_leveling {
                            leveler.process_in_place(decoded, FrameKind::Fec);
                        }
                        Self::push_to_ring(&mut self.pcm_queue, decoded);
                    }
                }
                PopAction::Plc { expected_samples } => {
                    let Some(dec) = self.decoder.as_mut() else {
                        break;
                    };
                    if let Ok(decoded) = dec.decode_plc(expected_samples) {
                        stats.inc_frame_plc();
                        if auto_leveling {
                            leveler.process_in_place(decoded, FrameKind::Plc);
                        }
                        Self::push_to_ring(&mut self.pcm_queue, decoded);
                    }
                }
            }
        }
    }

    fn push_to_ring(queue: &mut VecDeque<f32>, samples: &[f32]) {
        let to_copy = if samples.len() > MAX_PCM_QUEUE_SAMPLES {
            &samples[samples.len() - MAX_PCM_QUEUE_SAMPLES..]
        } else {
            samples
        };
        let overflow = queue
            .len()
            .saturating_add(to_copy.len())
            .saturating_sub(MAX_PCM_QUEUE_SAMPLES);
        if overflow > 0 {
            let to_drop = overflow.min(queue.len());
            queue.drain(..to_drop);
        }
        queue.extend(to_copy.iter().copied());
    }
}

/// Mixes independent per-speaker 48kHz mono streams on the dedicated playback DSP thread.
///
/// `levelers` are stored separately from transient `tracks` so a speaker's learned loudness
/// and gain persist across speech pauses rather than resetting every 2 seconds.
pub struct SpeakerMixer {
    tracks: HashMap<u64, SpeakerTrack>,
    levelers: HashMap<u64, SpeakerLeveler>,
    bus_limiter: BusLimiter,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
            levelers: HashMap::new(),
            bus_limiter: BusLimiter::new(),
        }
    }

    pub fn is_idle(&self) -> bool {
        self.tracks
            .values()
            .all(|t| t.pcm_queue.is_empty() && t.jitter.is_idle())
    }

    pub fn push_opus(
        &mut self,
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        packet: &[u8],
        stats: &AtomicStats,
    ) -> Result<PushOutcome, AudioError> {
        if packet.is_empty() {
            if let Some(track) = self.tracks.get_mut(&speaker_key) {
                return Ok(track.jitter.push(seq, packet, arrival_us));
            }
            return Ok(PushOutcome::EndOfSpeech);
        }

        stats.inc_packet_received();
        self.levelers
            .entry(speaker_key)
            .or_insert_with(SpeakerLeveler::new);

        if let Some(track) = self.tracks.get_mut(&speaker_key) {
            if track.decoder.is_none() {
                track.decoder = Some(VoiceDecoder::new()?);
            }
            track.idle_samples = 0;
            let outcome = track.jitter.push(seq, packet, arrival_us);
            Self::record_outcome(outcome, stats);
            return Ok(outcome);
        }

        let mut track = SpeakerTrack::new(Some(VoiceDecoder::new()?));
        let outcome = track.jitter.push(seq, packet, arrival_us);
        Self::record_outcome(outcome, stats);
        self.tracks.insert(speaker_key, track);
        Ok(outcome)
    }

    pub fn push_pcm(
        &mut self,
        speaker_key: u64,
        samples: &mut [f32],
        auto_leveling: bool,
    ) -> Result<(), AudioError> {
        if samples.is_empty() {
            return Ok(());
        }
        let leveler = self
            .levelers
            .entry(speaker_key)
            .or_insert_with(SpeakerLeveler::new);
        if let Some(track) = self.tracks.get_mut(&speaker_key) {
            track.enqueue_pcm(samples, leveler, auto_leveling);
            return Ok(());
        }
        let mut track = SpeakerTrack::new(None);
        track.enqueue_pcm(samples, leveler, auto_leveling);
        self.tracks.insert(speaker_key, track);
        Ok(())
    }

    pub fn remove_speaker(&mut self, speaker_key: u64) {
        self.tracks.remove(&speaker_key);
        self.levelers.remove(&speaker_key);
    }

    pub fn clear(&mut self) {
        self.tracks.clear();
        self.levelers.clear();
        self.bus_limiter = BusLimiter::new();
    }

    /// Exports current per-speaker loudness and gain telemetry for DEBUG display.
    pub fn speaker_debug_snapshots(&self) -> Vec<(u64, LevelDebugSnapshot)> {
        self.levelers
            .iter()
            .map(|(&key, lvl)| (key, lvl.debug_snapshot()))
            .collect()
    }

    /// Mixes all active speakers into `out` and returns whether any speaker produced samples.
    pub fn mix_into(
        &mut self,
        out: &mut [f32],
        muted: bool,
        auto_leveling: bool,
        output_volume: f32,
        stats: &AtomicStats,
    ) -> bool {
        out.fill(0.0);
        if self.tracks.is_empty() {
            stats.set_jitter_buffer_ms(0);
            return false;
        }

        let frames = out.len();
        let mut max_jitter_ms = 0u64;
        let mut produced_any = false;
        let levelers = &mut self.levelers;

        self.tracks.retain(|&key, track| {
            let leveler = levelers.entry(key).or_insert_with(SpeakerLeveler::new);
            track.refill_from_jitter(frames, leveler, auto_leveling, stats);
            if !track.jitter.is_idle() {
                max_jitter_ms = max_jitter_ms.max(track.jitter.target_buffer_ms());
            }

            if track.pcm_queue.is_empty() {
                track.idle_samples = track.idle_samples.saturating_add(frames);
                return !track.jitter.is_idle() || track.idle_samples < IDLE_PRUNE_SAMPLES;
            }

            produced_any = true;
            let available = track.pcm_queue.len().min(frames);
            if muted {
                track.pcm_queue.drain(..available);
            } else {
                for (dst, sample) in out.iter_mut().zip(track.pcm_queue.drain(..available)) {
                    *dst += sample;
                }
            }

            if available < frames {
                track.idle_samples = track.idle_samples.saturating_add(frames - available);
            } else {
                track.idle_samples = 0;
            }
            !track.jitter.is_idle() || track.idle_samples < IDLE_PRUNE_SAMPLES
        });

        stats.set_jitter_buffer_ms(max_jitter_ms);

        if !muted && produced_any {
            if (output_volume - 1.0).abs() > 1e-4 {
                for sample in out.iter_mut() {
                    *sample *= output_volume;
                }
            }
            self.bus_limiter.process_in_place(out);
        }
        produced_any
    }

    fn record_outcome(outcome: PushOutcome, stats: &AtomicStats) {
        match outcome {
            PushOutcome::Reordered => stats.inc_packet_reordered(),
            PushOutcome::Duplicate => stats.inc_packet_duplicate(),
            PushOutcome::Late => stats.inc_packet_late(),
            PushOutcome::Invalid => stats.inc_packet_invalid(),
            PushOutcome::Accepted | PushOutcome::EndOfSpeech => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::codec::{MAX_OPUS_FRAME_BYTES, VoiceEncoder};

    #[test]
    fn mix_combines_multiple_speakers() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut s1 = [0.25f32; 4];
        let mut s2 = [0.35f32; 4];
        mixer
            .push_pcm(1, &mut s1, false)
            .unwrap_or_else(|e| panic!("{e}"));
        mixer
            .push_pcm(2, &mut s2, false)
            .unwrap_or_else(|e| panic!("{e}"));

        let mut out = [0.0f32; 4];
        assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));
        for sample in out {
            assert!((sample - 0.60).abs() < 1e-5, "got {sample}");
        }
    }

    #[test]
    fn muted_drains_and_outputs_silence() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut s = [0.5f32; 8];
        mixer
            .push_pcm(1, &mut s, false)
            .unwrap_or_else(|e| panic!("{e}"));

        let mut out = [1.0f32; 8];
        assert!(mixer.mix_into(&mut out, true, false, 1.0, &stats));
        assert!(out.iter().all(|&v| v == 0.0));

        assert!(!mixer.mix_into(&mut out, false, false, 1.0, &stats));
        assert!(out.iter().all(|&v| v == 0.0));
    }

    #[test]
    fn leveler_state_persists_across_long_idle_pauses() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut out = [0.0f32; FRAME_SAMPLES];

        // Feed quiet speech-like signal for ~1s so leveler learns positive boost.
        for idx in 0..50 {
            let base = idx * FRAME_SAMPLES;
            let mut pcm: Vec<f32> = (0..FRAME_SAMPLES)
                .map(|i| {
                    let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                    let f0 = 160.0 + 15.0 * (2.0 * std::f32::consts::PI * 3.0 * t).sin();
                    0.015
                        * (0.6 * (2.0 * std::f32::consts::PI * f0 * t).sin()
                            + 0.3 * (2.0 * std::f32::consts::PI * 2.0 * f0 * t).sin()
                            + 0.15 * (2.0 * std::f32::consts::PI * 3.0 * f0 * t).sin())
                })
                .collect();
            mixer
                .push_pcm(42, &mut pcm, true)
                .unwrap_or_else(|e| panic!("{e}"));
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }

        let gain_before = mixer
            .speaker_debug_snapshots()
            .into_iter()
            .find(|(k, _)| *k == 42)
            .map(|(_, s)| s.gain_db)
            .unwrap_or(0.0);
        assert!(
            gain_before > 8.0,
            "expected learned boost > 8 dB before pause, got {gain_before:.2}"
        );

        // Simulate > 3s of silence so the transient SpeakerTrack is pruned.
        for _ in 0..160 {
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }
        assert!(
            mixer.tracks.is_empty(),
            "expected idle SpeakerTrack to be pruned"
        );

        let gain_after = mixer
            .speaker_debug_snapshots()
            .into_iter()
            .find(|(k, _)| *k == 42)
            .map(|(_, s)| s.gain_db)
            .unwrap_or(0.0);
        assert!(
            (gain_after - gain_before).abs() < 1e-6,
            "expected leveler gain to persist across pause: before={gain_before:.2}, after={gain_after:.2}"
        );
    }

    #[test]
    fn push_opus_reorders_and_recovers_missing_frame_with_fec() {
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();

        let mut pcm = [0.0f32; FRAME_SAMPLES];
        for (i, s) in pcm.iter_mut().enumerate() {
            *s = 0.25
                * (2.0 * std::f32::consts::PI * 280.0 * i as f32 / TARGET_SAMPLE_RATE as f32).sin();
        }

        let mut p1 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n1 = enc
            .encode_frame(&pcm, &mut p1)
            .unwrap_or_else(|e| panic!("{e}"));
        let mut p2 = [0u8; MAX_OPUS_FRAME_BYTES];
        let _ = enc
            .encode_frame(&pcm, &mut p2)
            .unwrap_or_else(|e| panic!("{e}"));
        let mut p3 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n3 = enc
            .encode_frame(&pcm, &mut p3)
            .unwrap_or_else(|e| panic!("{e}"));

        mixer
            .push_opus(7, 1, 0, &p1[..n1], &stats)
            .unwrap_or_else(|e| panic!("{e}"));
        let mut out = [0.0f32; FRAME_SAMPLES];
        assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));

        // Skip seq 2, push seq 3 -> mixer recovers seq 2 with in-band FEC.
        mixer
            .push_opus(7, 3, 40_000, &p3[..n3], &stats)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));

        let snap = stats.snapshot();
        assert_eq!(snap.packets_received, 2);
        assert_eq!(snap.frames_fec, 1);
        assert!(out.iter().all(|s| s.is_finite()));
    }

    #[test]
    fn output_gain_200_percent_passes_through_bus_limiter() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut pcm = [0.75f32; 128];
        mixer
            .push_pcm(1, &mut pcm, false)
            .unwrap_or_else(|e| panic!("{e}"));

        let mut out = [0.0f32; 128];
        assert!(mixer.mix_into(&mut out, false, false, 2.0, &stats));
        let max_abs = out.iter().fold(0.0f32, |acc, &v| acc.max(v.abs()));
        // 0.75 * 2.0 = 1.50 must be softly limited by BusLimiter (< 1.0) instead of hard-clipping at 1.0.
        assert!(
            max_abs > 0.75 && max_abs < 0.99,
            "expected BusLimiter ceiling < 0.99, got {max_abs}"
        );
    }
}
