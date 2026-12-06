use std::collections::{HashMap, VecDeque};
use std::time::Instant;

use crate::codec::{MAX_OPUS_FRAME_BYTES, VoiceDecoder};
use crate::error::AudioError;
use crate::jitter::{AdaptiveJitterBuffer, PopAction, PushOutcome};
use crate::leveler::SpeakerLeveler;
use crate::stats::AtomicStats;

pub const TARGET_SAMPLE_RATE: u32 = 48_000;
pub const FRAME_SAMPLES: usize = 960;
const MAX_PCM_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
const IDLE_PRUNE_SAMPLES: usize = (TARGET_SAMPLE_RATE as usize) * 2;

struct SpeakerTrack {
    pcm_queue: VecDeque<f32>,
    jitter: AdaptiveJitterBuffer,
    decoder: Option<VoiceDecoder>,
    leveler: SpeakerLeveler,
    packet_scratch: [u8; MAX_OPUS_FRAME_BYTES],
    idle_samples: usize,
}

impl SpeakerTrack {
    fn new(decoder: Option<VoiceDecoder>) -> Self {
        Self {
            pcm_queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            jitter: AdaptiveJitterBuffer::new(),
            decoder,
            leveler: SpeakerLeveler::new(),
            packet_scratch: [0; MAX_OPUS_FRAME_BYTES],
            idle_samples: 0,
        }
    }

    fn enqueue_pcm(&mut self, samples: &mut [f32], auto_leveling: bool, target_lufs: f64) {
        self.idle_samples = 0;
        if auto_leveling {
            self.leveler.process_in_place(samples, target_lufs);
        }

        let overflow = self
            .pcm_queue
            .len()
            .saturating_add(samples.len())
            .saturating_sub(MAX_PCM_QUEUE_SAMPLES);
        if overflow > 0 {
            let to_drop = overflow.min(self.pcm_queue.len());
            self.pcm_queue.drain(..to_drop);
        }
        self.pcm_queue.extend(samples.iter().copied());
    }

    /// Refills `pcm_queue` from the jitter buffer on playout deadline without heap allocations.
    fn refill_from_jitter(
        &mut self,
        needed: usize,
        auto_leveling: bool,
        target_lufs: f64,
        stats: &AtomicStats,
    ) {
        while self.pcm_queue.len() < needed {
            let action = self.jitter.pop_deadline(&mut self.packet_scratch);
            match action {
                PopAction::Idle => break,
                PopAction::EndOfSpeech => {
                    if let Some(dec) = self.decoder.as_mut() {
                        dec.reset();
                    }
                    break;
                }
                PopAction::Decode { len } => {
                    let Some(dec) = self.decoder.as_mut() else {
                        break;
                    };
                    if let Ok(decoded) = dec.decode_packet(&self.packet_scratch[..len]) {
                        if auto_leveling {
                            self.leveler.process_in_place(decoded, target_lufs);
                        }
                        Self::push_to_ring(&mut self.pcm_queue, decoded);
                    }
                }
                PopAction::Fec {
                    len,
                    expected_samples,
                } => {
                    stats.inc_frame_fec();
                    let Some(dec) = self.decoder.as_mut() else {
                        break;
                    };
                    if let Ok(decoded) =
                        dec.decode_fec(&self.packet_scratch[..len], expected_samples)
                    {
                        if auto_leveling {
                            self.leveler.process_in_place(decoded, target_lufs);
                        }
                        Self::push_to_ring(&mut self.pcm_queue, decoded);
                    }
                }
                PopAction::Plc { expected_samples } => {
                    stats.inc_frame_plc();
                    let Some(dec) = self.decoder.as_mut() else {
                        break;
                    };
                    if let Ok(decoded) = dec.decode_plc(expected_samples) {
                        if auto_leveling {
                            self.leveler.process_in_place(decoded, target_lufs);
                        }
                        Self::push_to_ring(&mut self.pcm_queue, decoded);
                    }
                }
            }
        }
    }

    fn push_to_ring(queue: &mut VecDeque<f32>, samples: &[f32]) {
        let overflow = queue
            .len()
            .saturating_add(samples.len())
            .saturating_sub(MAX_PCM_QUEUE_SAMPLES);
        if overflow > 0 {
            let to_drop = overflow.min(queue.len());
            queue.drain(..to_drop);
        }
        queue.extend(samples.iter().copied());
    }
}

/// Mixes independent per-speaker 48kHz mono streams into a single output buffer,
/// using a per-speaker adaptive jitter buffer (with FEC + PLC) and EBU R128 leveling.
pub struct SpeakerMixer {
    tracks: HashMap<u64, SpeakerTrack>,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
        }
    }

    /// Enqueues a compressed Opus packet on the non-real-time network/FFI thread.
    pub fn push_opus(
        &mut self,
        speaker_id: u64,
        seq: u16,
        packet: &[u8],
        now: Instant,
        stats: &AtomicStats,
    ) -> Result<PushOutcome, AudioError> {
        if packet.is_empty() {
            if let Some(track) = self.tracks.get_mut(&speaker_id) {
                return Ok(track.jitter.push(seq, packet, now));
            }
            return Ok(PushOutcome::EndOfSpeech);
        }

        stats.inc_packet_received();

        if let Some(track) = self.tracks.get_mut(&speaker_id) {
            if track.decoder.is_none() {
                track.decoder = Some(VoiceDecoder::new()?);
            }
            track.idle_samples = 0;
            let outcome = track.jitter.push(seq, packet, now);
            Self::record_outcome(outcome, stats);
            return Ok(outcome);
        }

        let mut track = SpeakerTrack::new(Some(VoiceDecoder::new()?));
        let outcome = track.jitter.push(seq, packet, now);
        Self::record_outcome(outcome, stats);
        self.tracks.insert(speaker_id, track);
        Ok(outcome)
    }

    /// Enqueues raw 48kHz mono f32 PCM directly (used for local tones and loopback tests).
    pub fn push_pcm(
        &mut self,
        speaker_id: u64,
        samples: &mut [f32],
        auto_leveling: bool,
        target_lufs: f64,
    ) {
        if samples.is_empty() {
            return;
        }
        self.tracks
            .entry(speaker_id)
            .or_insert_with(|| SpeakerTrack::new(None))
            .enqueue_pcm(samples, auto_leveling, target_lufs);
    }

    pub fn remove_speaker(&mut self, speaker_id: u64) {
        self.tracks.remove(&speaker_id);
    }

    pub fn clear(&mut self) {
        self.tracks.clear();
    }

    /// Mixes all active speakers into `out` on the real-time playback thread with zero allocations.
    pub fn mix_into(
        &mut self,
        out: &mut [f32],
        muted: bool,
        auto_leveling: bool,
        target_lufs: f64,
        stats: &AtomicStats,
    ) {
        out.fill(0.0);
        if self.tracks.is_empty() {
            stats.set_jitter_buffer_ms(0);
            return;
        }

        let frames = out.len();
        let mut max_jitter_ms = 0u64;

        self.tracks.retain(|_, track| {
            track.refill_from_jitter(frames, auto_leveling, target_lufs, stats);
            if !track.jitter.is_idle() {
                max_jitter_ms = max_jitter_ms.max(track.jitter.target_buffer_ms());
            }

            if track.pcm_queue.is_empty() {
                track.idle_samples = track.idle_samples.saturating_add(frames);
                return !track.jitter.is_idle() || track.idle_samples < IDLE_PRUNE_SAMPLES;
            }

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

        if !muted {
            for sample in out.iter_mut() {
                if sample.abs() > 0.9 {
                    *sample = sample.tanh();
                }
            }
        }
    }

    fn record_outcome(outcome: PushOutcome, stats: &AtomicStats) {
        match outcome {
            PushOutcome::Reordered => stats.inc_packet_reordered(),
            PushOutcome::Duplicate => stats.inc_packet_duplicate(),
            PushOutcome::Late => stats.inc_packet_late(),
            PushOutcome::Accepted | PushOutcome::EndOfSpeech => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use super::*;
    use crate::codec::VoiceEncoder;

    #[test]
    fn mix_combines_multiple_speakers() {
        let stats = AtomicStats::new();
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.25; FRAME_SAMPLES];
        let mut s2 = vec![0.35; FRAME_SAMPLES];
        mixer.push_pcm(1, &mut s1, false, -18.0);
        mixer.push_pcm(2, &mut s2, false, -18.0);

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false, false, -18.0, &stats);

        assert!((out[0] - 0.60).abs() < 1e-5);
        assert!((out[FRAME_SAMPLES - 1] - 0.60).abs() < 1e-5);
    }

    #[test]
    fn muted_drains_and_outputs_silence() {
        let stats = AtomicStats::new();
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.5; FRAME_SAMPLES];
        mixer.push_pcm(1, &mut s1, false, -18.0);

        let mut out = vec![1.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, true, false, -18.0, &stats);
        assert!(out.iter().all(|&s| s == 0.0));

        mixer.mix_into(&mut out, false, false, -18.0, &stats);
        assert!(out.iter().all(|&s| s == 0.0));
    }

    #[test]
    fn remove_speaker_drops_buffered_audio() {
        let stats = AtomicStats::new();
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.4; FRAME_SAMPLES];
        mixer.push_pcm(7, &mut s1, false, -18.0);
        mixer.remove_speaker(7);

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false, false, -18.0, &stats);
        assert!(out.iter().all(|&s| s == 0.0));
    }

    #[test]
    fn push_opus_reorders_and_recovers_missing_frame_with_fec() {
        let stats = AtomicStats::new();
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut mixer = SpeakerMixer::new();
        let t0 = Instant::now();

        let make_pkt = |enc: &mut VoiceEncoder, idx: usize| -> Vec<u8> {
            let pcm: Vec<f32> = (0..FRAME_SAMPLES)
                .map(|i| {
                    let t = (idx * FRAME_SAMPLES + i) as f32 / TARGET_SAMPLE_RATE as f32;
                    0.35 * (2.0 * std::f32::consts::PI * 300.0 * t).sin()
                })
                .collect();
            let mut pkt = [0u8; MAX_OPUS_FRAME_BYTES];
            let n = enc
                .encode_frame(&pcm, &mut pkt)
                .unwrap_or_else(|e| panic!("{e}"));
            pkt[..n].to_vec()
        };

        let pkt1 = make_pkt(&mut enc, 0);
        let _pkt2_lost = make_pkt(&mut enc, 1);
        let pkt3 = make_pkt(&mut enc, 2);

        // Arrive seq 1, drop seq 2, arrive seq 3.
        mixer
            .push_opus(42, 1, &pkt1, t0, &stats)
            .unwrap_or_else(|e| panic!("{e}"));
        mixer
            .push_opus(42, 3, &pkt3, t0 + Duration::from_millis(40), &stats)
            .unwrap_or_else(|e| panic!("{e}"));

        let mut out = vec![0.0; FRAME_SAMPLES];
        // Frame 1: normal decode of seq 1.
        mixer.mix_into(&mut out, false, true, -18.0, &stats);
        assert!(out.iter().map(|s| s * s).sum::<f32>() > 0.01);

        // Frame 2: seq 2 missing while seq 3 is buffered -> FEC recovery!
        mixer.mix_into(&mut out, false, true, -18.0, &stats);
        let snap = stats.snapshot();
        assert_eq!(snap.frames_fec, 1);
        assert_eq!(snap.packets_received, 2);

        // Frame 3: normal decode of seq 3.
        mixer.mix_into(&mut out, false, true, -18.0, &stats);
        assert!(out.iter().map(|s| s * s).sum::<f32>() > 0.01);
    }
}
