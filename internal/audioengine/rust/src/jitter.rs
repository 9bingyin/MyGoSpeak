use std::time::Instant;

use crate::codec::{MAX_OPUS_FRAME_BYTES, packet_sample_count};
use crate::mixer::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};

const JITTER_CAPACITY: usize = 16; // 16 packet slots (~320ms at 20ms/frame)
const MIN_TARGET_FRAMES: usize = 1;
const MAX_TARGET_FRAMES: usize = 6;
const MAX_CONSECUTIVE_PLC: usize = 5; // 100ms concealment ceiling before returning to idle
const CLEAN_FRAMES_BEFORE_DECAY: usize = 150; // ~3s of clean arrival before shrinking depth

#[derive(Clone)]
struct PacketSlot {
    occupied: bool,
    seq: u16,
    len: u16,
    samples: u16,
    data: [u8; MAX_OPUS_FRAME_BYTES],
}

impl PacketSlot {
    const fn empty() -> Self {
        Self {
            occupied: false,
            seq: 0,
            len: 0,
            samples: 0,
            data: [0; MAX_OPUS_FRAME_BYTES],
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PushOutcome {
    Accepted,
    Reordered,
    Duplicate,
    Late,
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
/// Reorders out-of-order packets by wrapped `u16` sequence number, drops duplicates and
/// late packets without corrupting decoder state, adapts playout depth to measured RFC 3550
/// arrival jitter, and drives deadline playout in order: Decode -> In-band FEC -> PLC.
pub struct AdaptiveJitterBuffer {
    slots: [PacketSlot; JITTER_CAPACITY],
    queued_count: usize,
    primed: bool,
    next_seq: u16,
    highest_seq: Option<u16>,
    end_seq: Option<u16>,
    last_arrival: Option<Instant>,
    last_frame_samples: usize,
    jitter_ms: f64,
    target_frames: usize,
    clean_streak: usize,
    consecutive_plc: usize,
}

impl AdaptiveJitterBuffer {
    pub fn new() -> Self {
        Self {
            slots: std::array::from_fn(|_| PacketSlot::empty()),
            queued_count: 0,
            primed: false,
            next_seq: 0,
            highest_seq: None,
            end_seq: None,
            last_arrival: None,
            last_frame_samples: FRAME_SAMPLES,
            jitter_ms: 0.0,
            target_frames: MIN_TARGET_FRAMES,
            clean_streak: 0,
            consecutive_plc: 0,
        }
    }

    pub fn is_idle(&self) -> bool {
        !self.primed && self.queued_count == 0
    }

    pub fn target_buffer_ms(&self) -> u64 {
        let frame_ms = (self.last_frame_samples as u64 * 1000) / u64::from(TARGET_SAMPLE_RATE);
        (self.target_frames as u64) * frame_ms.max(10)
    }

    pub fn push(&mut self, seq: u16, packet: &[u8], now: Instant) -> PushOutcome {
        if packet.is_empty() {
            self.end_seq = Some(seq);
            self.last_arrival = None;
            if self.queued_count > 0 && !self.primed {
                self.primed = true;
            }
            return PushOutcome::EndOfSpeech;
        }

        if packet.len() > MAX_OPUS_FRAME_BYTES {
            return PushOutcome::Late;
        }

        let samples = packet_sample_count(packet);
        self.update_jitter_estimate(now, samples);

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

        // If the talker jumped far ahead (long pause or reconnect), resync cleanly.
        if self.primed || self.queued_count > 0 {
            let ahead = seq_diff(seq, self.next_seq);
            if ahead < 0 {
                if self.primed {
                    // Already passed playout deadline: discard without touching decoder state.
                    self.bump_target_depth();
                    return PushOutcome::Late;
                }
                // Still priming: pull next_seq back if an earlier packet arrived out of order.
                if ahead > -(JITTER_CAPACITY as i16) {
                    self.next_seq = seq;
                } else {
                    return PushOutcome::Late;
                }
            } else if ahead >= JITTER_CAPACITY as i16 {
                self.clear_slots();
                self.next_seq = seq;
                self.highest_seq = Some(seq);
                self.primed = false;
                self.consecutive_plc = 0;
            }
        } else {
            self.next_seq = seq;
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
        slot.seq = seq;
        slot.len = packet.len() as u16;
        slot.samples = samples as u16;
        slot.data[..packet.len()].copy_from_slice(packet);
        self.last_frame_samples = samples;

        if !self.primed && self.queued_count >= self.target_frames {
            self.primed = true;
        }

        if reordered {
            self.bump_target_depth();
            PushOutcome::Reordered
        } else {
            PushOutcome::Accepted
        }
    }

    /// Consumes the next deadline slot into `out_packet` without heap allocations.
    pub fn pop_deadline(&mut self, out_packet: &mut [u8; MAX_OPUS_FRAME_BYTES]) -> PopAction {
        if !self.primed {
            return PopAction::Idle;
        }

        let seq = self.next_seq;
        let idx = usize::from(seq) % JITTER_CAPACITY;
        if self.slots[idx].occupied && self.slots[idx].seq == seq {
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

        // Clean talkspurt boundary reached.
        if self.end_seq == Some(seq) {
            self.finish_talkspurt();
            return PopAction::EndOfSpeech;
        }

        // Missing packet: check if the immediate successor arrived so libopus can run in-band FEC.
        let next_plus_one = seq.wrapping_add(1);
        let next_idx = usize::from(next_plus_one) % JITTER_CAPACITY;
        if self.slots[next_idx].occupied && self.slots[next_idx].seq == next_plus_one {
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

        // Neither current nor next packet present: conceal with PLC up to ceiling.
        if self.consecutive_plc < MAX_CONSECUTIVE_PLC {
            self.next_seq = seq.wrapping_add(1);
            self.consecutive_plc += 1;
            self.clean_streak = 0;
            self.bump_target_depth();
            return PopAction::Plc {
                expected_samples: self.last_frame_samples,
            };
        }

        self.finish_talkspurt();
        PopAction::EndOfSpeech
    }

    fn update_jitter_estimate(&mut self, now: Instant, samples: usize) {
        let frame_ms = (samples as f64 * 1000.0) / f64::from(TARGET_SAMPLE_RATE);
        if let Some(prev) = self.last_arrival {
            let delta_ms = now.saturating_duration_since(prev).as_secs_f64() * 1000.0;
            // Ignore long silence gaps between talkspurts so they don't pollute jitter.
            if delta_ms < 250.0 {
                let transit_diff = (delta_ms - frame_ms).abs();
                self.jitter_ms += (transit_diff - self.jitter_ms) / 16.0;
                let desired = ((self.jitter_ms * 2.5) / frame_ms.max(10.0)).ceil() as usize;
                let desired = desired.clamp(MIN_TARGET_FRAMES, MAX_TARGET_FRAMES);
                if desired > self.target_frames {
                    self.target_frames = desired;
                    self.clean_streak = 0;
                }
            }
        }
        self.last_arrival = Some(now);
    }

    fn bump_target_depth(&mut self) {
        if self.target_frames < MAX_TARGET_FRAMES {
            self.target_frames += 1;
        }
        self.clean_streak = 0;
    }

    fn finish_talkspurt(&mut self) {
        self.clear_slots();
        self.primed = false;
        self.highest_seq = None;
        self.end_seq = None;
        self.last_arrival = None;
        self.consecutive_plc = 0;
        // Prefer reclaiming jitter depth cleanly between talkspurts.
        if self.target_frames > MIN_TARGET_FRAMES && self.jitter_ms < 8.0 {
            self.target_frames -= 1;
        }
    }

    fn clear_slots(&mut self) {
        for slot in &mut self.slots {
            slot.occupied = false;
        }
        self.queued_count = 0;
    }
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use super::*;

    #[test]
    fn reorders_out_of_order_and_drops_duplicates_and_late_packets() {
        let mut jb = AdaptiveJitterBuffer::new();
        let t0 = Instant::now();
        let mut out = [0u8; MAX_OPUS_FRAME_BYTES];

        // Force depth to 2 so both packets buffer before playout starts.
        jb.target_frames = 2;

        // Packet 2 arrives before packet 1.
        assert_eq!(jb.push(2, &[0x78, 2], t0), PushOutcome::Accepted);
        assert_eq!(jb.pop_deadline(&mut out), PopAction::Idle);

        assert_eq!(
            jb.push(1, &[0x78, 1], t0 + Duration::from_millis(5)),
            PushOutcome::Reordered
        );
        // Duplicate of seq 1 is rejected.
        assert_eq!(
            jb.push(1, &[0x78, 1], t0 + Duration::from_millis(6)),
            PushOutcome::Duplicate
        );

        // Playout delivers seq 1 first, then seq 2.
        assert_eq!(jb.pop_deadline(&mut out), PopAction::Decode { len: 2 });
        assert_eq!(&out[..2], &[0x78, 1]);

        assert_eq!(jb.pop_deadline(&mut out), PopAction::Decode { len: 2 });
        assert_eq!(&out[..2], &[0x78, 2]);

        // Late packet for seq 1 after deadline is discarded.
        assert_eq!(
            jb.push(1, &[0x78, 1], t0 + Duration::from_millis(50)),
            PushOutcome::Late
        );
    }

    #[test]
    fn uses_fec_when_next_packet_present_and_plc_otherwise() {
        let mut jb = AdaptiveJitterBuffer::new();
        let t0 = Instant::now();
        let mut out = [0u8; MAX_OPUS_FRAME_BYTES];

        // Receive seq 10, skip 11, receive 12.
        assert_eq!(jb.push(10, &[0x78, 10], t0), PushOutcome::Accepted);
        assert_eq!(
            jb.push(12, &[0x78, 12], t0 + Duration::from_millis(40)),
            PushOutcome::Accepted
        );

        assert_eq!(jb.pop_deadline(&mut out), PopAction::Decode { len: 2 });
        assert_eq!(&out[..2], &[0x78, 10]);

        // Seq 11 is missing, seq 12 is already present -> FEC using seq 12!
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Fec {
                len: 2,
                expected_samples: FRAME_SAMPLES
            }
        );
        assert_eq!(&out[..2], &[0x78, 12]);

        // Next deadline decodes seq 12 normally.
        assert_eq!(jb.pop_deadline(&mut out), PopAction::Decode { len: 2 });
        assert_eq!(&out[..2], &[0x78, 12]);

        // Seq 13 is missing with no successor -> PLC.
        assert_eq!(
            jb.pop_deadline(&mut out),
            PopAction::Plc {
                expected_samples: FRAME_SAMPLES
            }
        );
    }

    #[test]
    fn adapts_target_depth_under_jitter_and_recovers_between_talkspurts() {
        let mut jb = AdaptiveJitterBuffer::new();
        let mut now = Instant::now();
        let mut out = [0u8; MAX_OPUS_FRAME_BYTES];

        // Simulate heavy alternating arrival jitter (5ms / 65ms instead of steady 20ms).
        for seq in 0u16..24 {
            let step = if seq % 2 == 0 { 5 } else { 65 };
            now += Duration::from_millis(step);
            let _ = jb.push(seq, &[0x78, seq as u8], now);
        }
        assert!(
            jb.target_frames > MIN_TARGET_FRAMES,
            "expected jitter buffer to expand under heavy jitter, got {}",
            jb.target_frames
        );

        // Drain to end-of-speech cleanly.
        let _ = jb.push(24, &[], now + Duration::from_millis(20));
        while !matches!(
            jb.pop_deadline(&mut out),
            PopAction::EndOfSpeech | PopAction::Idle
        ) {}
        assert!(jb.is_idle());
    }
}
