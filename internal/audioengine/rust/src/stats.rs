use std::sync::atomic::{AtomicU64, Ordering};

use crate::mygo::Stats;

/// Lock-free atomic counters separating OS stream errors, ring underruns/drops,
/// and network jitter/recovery outcomes.
pub struct AtomicStats {
    playback_stream_errors: AtomicU64,
    capture_stream_errors: AtomicU64,
    playback_underruns: AtomicU64,
    capture_drops: AtomicU64,
    packets_received: AtomicU64,
    packets_invalid: AtomicU64,
    packets_late: AtomicU64,
    packets_duplicate: AtomicU64,
    packets_reordered: AtomicU64,
    frames_fec: AtomicU64,
    frames_plc: AtomicU64,
    jitter_buffer_ms: AtomicU64,
}

impl AtomicStats {
    pub const fn new() -> Self {
        Self {
            playback_stream_errors: AtomicU64::new(0),
            capture_stream_errors: AtomicU64::new(0),
            playback_underruns: AtomicU64::new(0),
            capture_drops: AtomicU64::new(0),
            packets_received: AtomicU64::new(0),
            packets_invalid: AtomicU64::new(0),
            packets_late: AtomicU64::new(0),
            packets_duplicate: AtomicU64::new(0),
            packets_reordered: AtomicU64::new(0),
            frames_fec: AtomicU64::new(0),
            frames_plc: AtomicU64::new(0),
            jitter_buffer_ms: AtomicU64::new(0),
        }
    }

    pub fn inc_playback_stream_error(&self) {
        self.playback_stream_errors.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_capture_stream_error(&self) {
        self.capture_stream_errors.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_playback_underrun(&self) {
        self.playback_underruns.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_capture_drop(&self) {
        self.capture_drops.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_packet_received(&self) {
        self.packets_received.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_packet_invalid(&self) {
        self.packets_invalid.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_packet_late(&self) {
        self.packets_late.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_packet_duplicate(&self) {
        self.packets_duplicate.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_packet_reordered(&self) {
        self.packets_reordered.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_frame_fec(&self) {
        self.frames_fec.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_frame_plc(&self) {
        self.frames_plc.fetch_add(1, Ordering::Relaxed);
    }

    pub fn set_jitter_buffer_ms(&self, ms: u64) {
        self.jitter_buffer_ms.store(ms, Ordering::Relaxed);
    }

    pub fn snapshot(&self) -> Stats {
        Stats {
            playback_stream_errors: self.playback_stream_errors.load(Ordering::Relaxed),
            capture_stream_errors: self.capture_stream_errors.load(Ordering::Relaxed),
            playback_underruns: self.playback_underruns.load(Ordering::Relaxed),
            capture_drops: self.capture_drops.load(Ordering::Relaxed),
            packets_received: self.packets_received.load(Ordering::Relaxed),
            packets_invalid: self.packets_invalid.load(Ordering::Relaxed),
            packets_late: self.packets_late.load(Ordering::Relaxed),
            packets_duplicate: self.packets_duplicate.load(Ordering::Relaxed),
            packets_reordered: self.packets_reordered.load(Ordering::Relaxed),
            frames_fec: self.frames_fec.load(Ordering::Relaxed),
            frames_plc: self.frames_plc.load(Ordering::Relaxed),
            jitter_buffer_ms: self.jitter_buffer_ms.load(Ordering::Relaxed),
        }
    }
}
