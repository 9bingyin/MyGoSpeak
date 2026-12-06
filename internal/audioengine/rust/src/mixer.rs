use std::collections::{HashMap, VecDeque};

use crate::codec::VoiceDecoder;
use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE, soft_limit};
use crate::error::AudioError;
use crate::jitter::{AdaptiveJitterBuffer, MAX_RECV_OPUS_BYTES, PopAction, PushOutcome};
use crate::leveler::SpeakerLeveler;
use crate::stats::AtomicStats;

const MAX_PCM_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
const IDLE_PRUNE_SAMPLES: usize = (TARGET_SAMPLE_RATE as usize) * 2;

struct SpeakerTrack {
    pcm_queue: VecDeque<f32>,
    jitter: AdaptiveJitterBuffer,
    decoder: Option<VoiceDecoder>,
    leveler: SpeakerLeveler,
    packet_scratch: [u8; MAX_RECV_OPUS_BYTES],
    idle_samples: usize,
}

impl SpeakerTrack {
    fn new(decoder: Option<VoiceDecoder>) -> Result<Self, AudioError> {
        Ok(Self {
            pcm_queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            jitter: AdaptiveJitterBuffer::new(),
            decoder,
            leveler: SpeakerLeveler::new()?,
            packet_scratch: [0; MAX_RECV_OPUS_BYTES],
            idle_samples: 0,
        })
    }

    fn enqueue_pcm(&mut self, samples: &mut [f32], auto_leveling: bool) {
        self.idle_samples = 0;
        if auto_leveling {
            self.leveler.process_in_place(samples);
        }
        Self::push_to_ring(&mut self.pcm_queue, samples);
    }

    fn refill_from_jitter(&mut self, needed: usize, auto_leveling: bool, stats: &AtomicStats) {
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
                            self.leveler.process_in_place(decoded);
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
                            self.leveler.process_in_place(decoded);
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
                            self.leveler.process_in_place(decoded);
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
pub struct SpeakerMixer {
    tracks: HashMap<u64, SpeakerTrack>,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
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

        if let Some(track) = self.tracks.get_mut(&speaker_key) {
            if track.decoder.is_none() {
                track.decoder = Some(VoiceDecoder::new()?);
            }
            track.idle_samples = 0;
            let outcome = track.jitter.push(seq, packet, arrival_us);
            Self::record_outcome(outcome, stats);
            return Ok(outcome);
        }

        let mut track = SpeakerTrack::new(Some(VoiceDecoder::new()?))?;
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
        if let Some(track) = self.tracks.get_mut(&speaker_key) {
            track.enqueue_pcm(samples, auto_leveling);
            return Ok(());
        }
        let mut track = SpeakerTrack::new(None)?;
        track.enqueue_pcm(samples, auto_leveling);
        self.tracks.insert(speaker_key, track);
        Ok(())
    }

    pub fn remove_speaker(&mut self, speaker_key: u64) {
        self.tracks.remove(&speaker_key);
    }

    pub fn clear(&mut self) {
        self.tracks.clear();
    }

    /// Mixes all active speakers into `out` and returns whether any speaker produced samples.
    pub fn mix_into(
        &mut self,
        out: &mut [f32],
        muted: bool,
        auto_leveling: bool,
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

        self.tracks.retain(|_, track| {
            track.refill_from_jitter(frames, auto_leveling, stats);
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
            for sample in out.iter_mut() {
                *sample = soft_limit(*sample);
            }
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
        assert!(mixer.mix_into(&mut out, false, false, &stats));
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
        assert!(mixer.mix_into(&mut out, true, false, &stats));
        assert!(out.iter().all(|&v| v == 0.0));

        assert!(!mixer.mix_into(&mut out, false, false, &stats));
        assert!(out.iter().all(|&v| v == 0.0));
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
        assert!(mixer.mix_into(&mut out, false, false, &stats));

        // Skip seq 2, push seq 3 -> mixer recovers seq 2 with in-band FEC.
        mixer
            .push_opus(7, 3, 40_000, &p3[..n3], &stats)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(mixer.mix_into(&mut out, false, false, &stats));

        let snap = stats.snapshot();
        assert_eq!(snap.packets_received, 2);
        assert_eq!(snap.frames_fec, 1);
        assert!(out.iter().all(|s| s.is_finite()));
    }
}
