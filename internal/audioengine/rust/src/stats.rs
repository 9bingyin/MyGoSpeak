use std::sync::atomic::{AtomicU64, Ordering};

use crate::mygo::Stats;

/// Lock-free atomic telemetry for separating OS xruns, mixer contention, and network jitter.
pub struct AtomicStats {
    playback_xruns: AtomicU64,
    capture_xruns: AtomicU64,
    mixer_lock_misses: AtomicU64,
    packets_received: AtomicU64,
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
            playback_xruns: AtomicU64::new(0),
            capture_xruns: AtomicU64::new(0),
            mixer_lock_misses: AtomicU64::new(0),
            packets_received: AtomicU64::new(0),
            packets_late: AtomicU64::new(0),
            packets_duplicate: AtomicU64::new(0),
            packets_reordered: AtomicU64::new(0),
            frames_fec: AtomicU64::new(0),
            frames_plc: AtomicU64::new(0),
            jitter_buffer_ms: AtomicU64::new(0),
        }
    }

    pub fn inc_playback_xrun(&self) {
        self.playback_xruns.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_capture_xrun(&self) {
        self.capture_xruns.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_mixer_lock_miss(&self) {
        self.mixer_lock_misses.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_packet_received(&self) {
        self.packets_received.fetch_add(1, Ordering::Relaxed);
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
            playback_xruns: self.playback_xruns.load(Ordering::Relaxed),
            capture_xruns: self.capture_xruns.load(Ordering::Relaxed),
            mixer_lock_misses: self.mixer_lock_misses.load(Ordering::Relaxed),
            packets_received: self.packets_received.load(Ordering::Relaxed),
            packets_late: self.packets_late.load(Ordering::Relaxed),
            packets_duplicate: self.packets_duplicate.load(Ordering::Relaxed),
            packets_reordered: self.packets_reordered.load(Ordering::Relaxed),
            frames_fec: self.frames_fec.load(Ordering::Relaxed),
            frames_plc: self.frames_plc.load(Ordering::Relaxed),
            jitter_buffer_ms: self.jitter_buffer_ms.load(Ordering::Relaxed),
        }
    }
}
