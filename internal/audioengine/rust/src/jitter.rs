use std::time::{Duration, Instant};

use crate::codec::packet_sample_count;
use crate::dsp::{FRAME_SAMPLES, PLAYBACK_TARGET_RING_SAMPLES, TARGET_SAMPLE_RATE};

/// RFC 6716 maximum single-frame Opus payload size in bytes.
pub const MAX_RECV_OPUS_BYTES: usize = 1_276;

const JITTER_CAPACITY: usize = 16; // bounded packet window (~320ms at 20ms/frame)
const MIN_TARGET_FRAMES: usize = 1;
const MAX_TARGET_FRAMES: usize = 6;
const MAX_CONSECUTIVE_PLC: usize = 5;
const CLEAN_FRAMES_BEFORE_DECAY: usize = 150;

#[derive(Clone)]
struct PacketSlot {
    occupied: bool,
    is_end: bool,
    seq: u16,
    len: u16,
    samples: u16,
    data: [u8; MAX_RECV_OPUS_BYTES],
}

impl PacketSlot {
    const fn empty() -> Self {
        Self {
            occupied: false,
            is_end: false,
            seq: 0,
            len: 0,
            samples: 0,
            data: [0; MAX_RECV_OPUS_BYTES],
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PushOutcome {
    Accepted,
    Reordered,
    Duplicate,
    Late,
    Invalid,
    EndOfSpeech,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PopAction {
    Idle,
    Decode { len: usize },
    Fec { len: usize, expected_samples: usize },
    Plc { expected_samples: usize },
    EndOfSpeech,
}

fn seq_diff(a: u16, b: u16) -> i16 {
    a.wrapping_sub(b) as i16
}

/// Allocation-free per-speaker adaptive jitter buffer storing compressed Opus packets.
///
/// Reorders out-of-order packets by wrapped `u16` sequence number, rejects invalid,
/// duplicate, and late packets without corrupting decoder state, adapts playout depth
/// using RFC 3550 EWMA arrival jitter (including mid-talkspurt expansion), preserves
/// subsequent talkspurt packets across ordered end-of-speech markers, and drives
/// deadline playout in order: Decode -> In-band FEC -> PLC.
pub struct AdaptiveJitterBuffer {
    slots: [PacketSlot; JITTER_CAPACITY],
    queued_count: usize,
    primed: bool,
    startup: Option<Instant>,
    next_seq: u16,
    highest_seq: Option<u16>,
    last_arrival_us: Option<i64>,
    last_frame_samples: usize,
    jitter_ms: f64,
    target_frames: usize,
    expand_credits: usize,
    clean_streak: usize,
    consecutive_plc: usize,
}

impl AdaptiveJitterBuffer {
    pub fn new() -> Self {
        Self {
            slots: std::array::from_fn(|_| PacketSlot::empty()),
            queued_count: 0,
            primed: false,
            startup: None,
            next_seq: 0,
            highest_seq: None,
            last_arrival_us: None,
            last_frame_samples: FRAME_SAMPLES,
            jitter_ms: 0.0,
            target_frames: MIN_TARGET_FRAMES,
            expand_credits: 0,
            clean_streak: 0,
            consecutive_plc: 0,
        }
    }

    pub fn is_primed(&self) -> bool {
        self.primed
            || self
                .startup
                .is_some_and(|at| at.elapsed() >= Duration::from_millis(self.target_buffer_ms()))
    }

    pub fn is_idle(&self) -> bool {
        !self.primed && self.queued_count == 0
    }

    // Reserve the mixer's read-ahead before deciding that a packet missed its deadline.
    fn playout_depth(&self) -> usize {
        self.target_frames
            .max(1 + PLAYBACK_TARGET_RING_SAMPLES.div_ceil(self.last_frame_samples))
    }

    pub fn target_buffer_ms(&self) -> u64 {
        (self.playout_depth() as u64 * self.last_frame_samples as u64 * 1000)
            / u64::from(TARGET_SAMPLE_RATE)
    }

    pub fn push(&mut self, seq: u16, packet: &[u8], arrival_us: i64) -> PushOutcome {
        if packet.is_empty() {
            return self.push_end_marker(seq);
        }

        if packet.len() > MAX_RECV_OPUS_BYTES {
            return PushOutcome::Invalid;
        }
        let Ok(samples) = packet_sample_count(packet) else {
            return PushOutcome::Invalid;
        };

        if !self.primed
            && self.queued_count > 0
            && self.last_arrival_us.is_some_and(|last| {
                arrival_us.saturating_sub(last) > self.target_buffer_ms() as i64 * 1000
            })
        {
            self.reset_to_idle();
        }

        let reordered = if let Some(high) = self.highest_seq {
            let d = seq_diff(seq, high);
            if d > 0 {
                self.highest_seq = Some(seq);
                false
            } else {
                d < 0
            }
        } else {
            self.highest_seq = Some(seq);
            self.next_seq = seq;
            false
        };

        let was_primed = self.primed;

        if self.primed || self.queued_count > 0 {
            let ahead = seq_diff(seq, self.next_seq);
            if ahead < 0 {
                if self.primed {
                    self.bump_target_depth(true);
                    return PushOutcome::Late;
                }
                if ahead > -(JITTER_CAPACITY as i16) {
                    self.next_seq = seq;
                } else {
                    return PushOutcome::Late;
                }
            } else if ahead >= JITTER_CAPACITY as i16 {
                self.resync_to(seq);
            }
        } else {
            self.next_seq = seq;
        }

        if self.is_idle() {
            self.startup = Some(Instant::now());
        }
        let idx = usize::from(seq) % JITTER_CAPACITY;
        let slot = &mut self.slots[idx];
        if slot.occupied && slot.seq == seq {
            return PushOutcome::Duplicate;
        }
        if !slot.occupied {
            self.queued_count += 1;
        }
        slot.occupied = true;
        slot.is_end = false;
        slot.seq = seq;
        slot.len = packet.len() as u16;
        slot.samples = samples as u16;
        slot.data[..packet.len()].copy_from_slice(packet);
        self.update_jitter_estimate(arrival_us, samples);
        self.last_frame_samples = samples;

        if !self.primed && self.queued_count >= self.playout_depth() {
            self.primed = true;
            self.expand_credits = 0;
        }

        if reordered {
            self.bump_target_depth(was_primed);
            PushOutcome::Reordered
        } else {
            PushOutcome::Accepted
        }
    }

    fn push_end_marker(&mut self, seq: u16) -> PushOutcome {
        self.last_arrival_us = None;
        if !self.primed && self.queued_count == 0 {
            return PushOutcome::EndOfSpeech;
        }

        let ahead = seq_diff(seq, self.next_seq);
        if ahead < 0 || ahead >= JITTER_CAPACITY as i16 {
            return PushOutcome::EndOfSpeech;
        }

        if self.highest_seq.is_none_or(|h| seq_diff(seq, h) > 0) {
            self.highest_seq = Some(seq);
        }

        let idx = usize::from(seq) % JITTER_CAPACITY;
        let slot = &mut self.slots[idx];
        if slot.occupied && slot.seq == seq {
            return PushOutcome::Duplicate;
        }
        if !slot.occupied {
            self.queued_count += 1;
        }
        slot.occupied = true;
        slot.is_end = true;
        slot.seq = seq;
        slot.len = 0;
        slot.samples = 0;

        if !self.primed && self.queued_count > 0 {
            self.primed = true;
        }
        PushOutcome::EndOfSpeech
    }

    /// Consumes the next deadline slot into `out_packet` without heap allocations.
    pub fn pop_deadline(&mut self, out_packet: &mut [u8; MAX_RECV_OPUS_BYTES]) -> PopAction {
        if !self.is_primed() {
            return PopAction::Idle;
        }
        self.primed = true;
        self.startup = None;

        let seq = self.next_seq;
        let idx = usize::from(seq) % JITTER_CAPACITY;
        if self.slots[idx].occupied && self.slots[idx].seq == seq {
            if self.slots[idx].is_end {
                self.slots[idx].occupied = false;
                self.slots[idx].is_end = false;
                self.queued_count = self.queued_count.saturating_sub(1);
                self.next_seq = seq.wrapping_add(1);
                self.finish_talkspurt_preserving_next();
                return PopAction::EndOfSpeech;
            }

            // If target depth increased mid-talkspurt, insert one concealed frame
            // without advancing `next_seq` so queued depth builds toward `target_frames`.
            if self.expand_credits > 0 && self.queued_count < self.target_frames {
                self.expand_credits -= 1;
                return PopAction::Plc {
                    expected_samples: self.last_frame_samples,
                };
            }

            let len = usize::from(self.slots[idx].len);
            let samples = usize::from(self.slots[idx].samples);
            out_packet[..len].copy_from_slice(&self.slots[idx].data[..len]);
            self.slots[idx].occupied = false;
            self.queued_count = self.queued_count.saturating_sub(1);
            self.next_seq = seq.wrapping_add(1);
            self.last_frame_samples = samples;
            self.consecutive_plc = 0;
            self.clean_streak += 1;
            if self.clean_streak >= CLEAN_FRAMES_BEFORE_DECAY
                && self.target_frames > MIN_TARGET_FRAMES
            {
                self.target_frames -= 1;
                self.clean_streak = 0;
            }
            return PopAction::Decode { len };
        }

        // Missing packet: check if the immediate successor is an audio packet for in-band FEC.
        let next_plus_one = seq.wrapping_add(1);
        let next_idx = usize::from(next_plus_one) % JITTER_CAPACITY;
        if self.slots[next_idx].occupied
            && self.slots[next_idx].seq == next_plus_one
            && !self.slots[next_idx].is_end
        {
            let len = usize::from(self.slots[next_idx].len);
            out_packet[..len].copy_from_slice(&self.slots[next_idx].data[..len]);
            self.next_seq = next_plus_one;
            self.consecutive_plc += 1;
            self.clean_streak = 0;
            return PopAction::Fec {
                len,
                expected_samples: self.last_frame_samples,
            };
        }

        if self.consecutive_plc < MAX_CONSECUTIVE_PLC {
            self.next_seq = seq.wrapping_add(1);
            self.consecutive_plc += 1;
            self.clean_streak = 0;
            self.bump_target_depth(true);
            return PopAction::Plc {
                expected_samples: self.last_frame_samples,
            };
        }

        // A burst of loss can end with good packets already waiting beyond the gap.
        if let Some(next) = self
            .slots
            .iter()
            .filter(|s| s.occupied)
            .map(|s| s.seq)
            .min_by_key(|&candidate| candidate.wrapping_sub(seq))
        {
            self.next_seq = next;
            self.consecutive_plc = 0;
            self.expand_credits = 0;
        } else {
            self.reset_to_idle();
        }
        PopAction::EndOfSpeech
    }

    fn update_jitter_estimate(&mut self, arrival_us: i64, samples: usize) {
        let frame_ms = (samples as f64 * 1000.0) / f64::from(TARGET_SAMPLE_RATE);
        if let Some(prev_us) = self.last_arrival_us {
            let delta_ms = (arrival_us.saturating_sub(prev_us)).max(0) as f64 / 1000.0;
            if delta_ms < 250.0 && frame_ms > 0.0 {
                let transit_diff = (delta_ms - frame_ms).abs();
                self.jitter_ms += (transit_diff - self.jitter_ms) / 16.0;
                let desired = ((self.jitter_ms * 2.5) / frame_ms).ceil() as usize;
                let desired = desired.clamp(MIN_TARGET_FRAMES, MAX_TARGET_FRAMES);
                if desired > self.target_frames {
                    let delta = desired - self.target_frames;
                    self.target_frames = desired;
                    if self.primed {
                        self.expand_credits = (self.expand_credits + delta).min(MAX_TARGET_FRAMES);
                    }
                    self.clean_streak = 0;
                }
            }
        }
        self.last_arrival_us = Some(arrival_us);
    }

    fn bump_target_depth(&mut self, allow_expand: bool) {
        if self.target_frames < MAX_TARGET_FRAMES {
            self.target_frames += 1;
            if allow_expand {
                self.expand_credits = (self.expand_credits + 1).min(MAX_TARGET_FRAMES);
            }
        }
        self.clean_streak = 0;
    }

    fn resync_to(&mut self, seq: u16) {
        self.clear_slots();
        self.next_seq = seq;
        self.highest_seq = Some(seq);
        self.primed = false;
        self.last_arrival_us = None;
        self.consecutive_plc = 0;
        self.expand_credits = 0;
    }

    fn finish_talkspurt_preserving_next(&mut self) {
        self.last_arrival_us = None;
        self.consecutive_plc = 0;
        self.expand_credits = 0;

        if self.queued_count == 0 {
            self.primed = false;
            self.highest_seq = None;
            if self.target_frames > MIN_TARGET_FRAMES && self.jitter_ms < 8.0 {
                self.target_frames -= 1;
            }
        } else {
            self.primed = self.queued_count >= self.playout_depth()
                || self.slots.iter().any(|slot| slot.occupied && slot.is_end);
            self.startup = (!self.primed).then(Instant::now);
        }
    }

    fn reset_to_idle(&mut self) {
        self.clear_slots();
        self.primed = false;
        self.highest_seq = None;
        self.last_arrival_us = None;
        self.consecutive_plc = 0;
        self.expand_credits = 0;
        if self.target_frames > MIN_TARGET_FRAMES && self.jitter_ms < 8.0 {
            self.target_frames -= 1;
        }
    }

    fn clear_slots(&mut self) {
        self.startup = None;
        for slot in &mut self.slots {
            slot.occupied = false;
            slot.is_end = false;
        }
        self.queued_count = 0;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::codec::VoiceEncoder;

    fn make_valid_opus_packet() -> Vec<u8> {
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let pcm = [0.1f32; FRAME_SAMPLES];
        let mut out = [0u8; MAX_RECV_OPUS_BYTES];
        let n = enc
            .encode_frame(&pcm, &mut out)
            .unwrap_or_else(|e| panic!("{e}"));
        out[..n].to_vec()
    }

    #[test]
    fn lone_packet_has_a_deadline_and_long_loss_preserves_recovered_audio() {
        let mut jb = AdaptiveJitterBuffer::new();
        let pkt = make_valid_opus_packet();
        let mut out = [0; MAX_RECV_OPUS_BYTES];
        jb.push(0, &pkt, 0);
        assert!(!jb.is_primed());
        std::thread::sleep(Duration::from_millis(jb.target_buffer_ms()));
        assert!(matches!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { .. }
        ));
        for _ in 0..MAX_CONSECUTIVE_PLC {
            assert!(matches!(jb.pop_deadline(&mut out), PopAction::Plc { .. }));
        }
        jb.push(9, &pkt, 180_000);
        jb.push(10, &pkt, 200_000);
        assert_eq!(jb.pop_deadline(&mut out), PopAction::EndOfSpeech);
        for _ in 0..2 {
            assert!(matches!(
                jb.pop_deadline(&mut out),
                PopAction::Decode { .. }
            ));
        }
    }

    #[test]
    fn reorders_out_of_order_and_drops_duplicates_late_and_invalid() {
        let mut jb = AdaptiveJitterBuffer::new();
        let pkt = make_valid_opus_packet();
        let mut out = [0u8; MAX_RECV_OPUS_BYTES];

        assert_eq!(
            jb.push(1, &[0u8; MAX_RECV_OPUS_BYTES + 1], 0),
            PushOutcome::Invalid
        );

        assert_eq!(jb.push(2, &pkt, 0), PushOutcome::Accepted);
        assert_eq!(jb.pop_deadline(&mut out), PopAction::Idle);

        assert_eq!(jb.push(1, &pkt, 5_000), PushOutcome::Reordered);
        assert_eq!(jb.push(1, &pkt, 6_000), PushOutcome::Duplicate);

        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );
        // Late packet for seq 1 after playout passed it.
        assert_eq!(jb.push(1, &pkt, 25_000), PushOutcome::Late);
        // Drain expansion credit or decode seq 2.
        let mut decoded_second = false;
        for _ in 0..3 {
            if matches!(jb.pop_deadline(&mut out), PopAction::Decode { len } if len == pkt.len()) {
                decoded_second = true;
                break;
            }
        }
        assert!(decoded_second);
    }

    #[test]
    fn uses_fec_when_next_packet_present_and_plc_otherwise() {
        let mut jb = AdaptiveJitterBuffer::new();
        let pkt = make_valid_opus_packet();
        let mut out = [0u8; MAX_RECV_OPUS_BYTES];

        assert_eq!(jb.push(10, &pkt, 0), PushOutcome::Accepted);
        assert_eq!(jb.pop_deadline(&mut out), PopAction::Idle);
        assert_eq!(jb.push(12, &pkt, 40_000), PushOutcome::Accepted);
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );

        // Seq 11 is lost, seq 12 is available for FEC.
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Fec {
                len: pkt.len(),
                expected_samples: FRAME_SAMPLES,
            }
        );
        // Seq 12 itself is decoded next.
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );

        // Seq 13 and 14 both lost -> PLC.
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Plc {
                expected_samples: FRAME_SAMPLES,
            }
        );
    }

    #[test]
    fn ordered_end_marker_preserves_next_talkspurt_and_handles_u16_wraparound() {
        let mut jb = AdaptiveJitterBuffer::new();
        let pkt = make_valid_opus_packet();
        let mut out = [0u8; MAX_RECV_OPUS_BYTES];

        assert_eq!(jb.push(65534, &pkt, 0), PushOutcome::Accepted);
        // End of speech at 65535 and next talkspurt packet at 0 already queued!
        assert_eq!(jb.push(65535, &[], 20_000), PushOutcome::EndOfSpeech);
        assert_eq!(jb.push(0, &pkt, 60_000), PushOutcome::Accepted);
        assert_eq!(jb.push(1, &pkt, 80_000), PushOutcome::Accepted);

        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );
        assert_eq!(jb.pop_deadline(&mut out), PopAction::EndOfSpeech);
        // Next talkspurt packets 0 and 1 were NOT wiped by end marker at 65535!
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );
    }

    #[test]
    fn expands_depth_during_continuous_speech_under_jitter() {
        let mut jb = AdaptiveJitterBuffer::new();
        let pkt = make_valid_opus_packet();
        let mut out = [0u8; MAX_RECV_OPUS_BYTES];

        assert_eq!(jb.push(0, &pkt, 0), PushOutcome::Accepted);
        assert_eq!(jb.push(1, &pkt, 20_000), PushOutcome::Accepted);
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Decode { len: pkt.len() }
        );

        // Inject heavy jitter so target_frames rises mid-talkspurt.
        let mut t_us = 20_000i64;
        for seq in 2u16..15 {
            let delta = if seq % 2 == 0 { 55_000 } else { 3_000 };
            t_us += delta;
            let _ = jb.push(seq, &pkt, t_us);
            let _ = jb.pop_deadline(&mut out);
        }

        assert!(
            jb.target_frames > MIN_TARGET_FRAMES,
            "expected target_frames > 1 under jitter, got {}",
            jb.target_frames
        );
    }
}
