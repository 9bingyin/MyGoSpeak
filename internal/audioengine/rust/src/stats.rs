use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

#[derive(Default)]
pub struct Stats {
    pub rust_heap_bytes: u64,
    pub playback_stream_errors: u64,
    pub last_decoder_error: String,
    pub capture_stream_errors: u64,
    pub playback_underruns: u64,
    pub capture_drops: u64,
    pub packets_received: u64,
    pub packets_invalid: u64,
    pub packets_late: u64,
    pub packets_duplicate: u64,
    pub packets_reordered: u64,
    pub frames_fec: u64,
    pub frames_plc: u64,
    pub jitter_buffer_ms: u64,
    pub mic_level_dbfs: Option<f64>,
    pub speech_probability: Option<f64>,
    pub local_snr_db: Option<f64>,
    pub echo_reduction_db: Option<f64>,
    pub echo_delay_ms: Option<i64>,
    pub mean_gain_db: Option<f64>,
}

/// Lock-free atomic counters separating OS stream errors, ring underruns/drops,
/// and network jitter/recovery outcomes.
#[derive(Default)]
pub struct AtomicStats {
    enabled: AtomicBool,
    playback_stream_errors: AtomicU64,
    last_decoder_error: Mutex<Option<opus_codec::Error>>,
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
    mean_gain_db: AtomicU64,
}

impl AtomicStats {
    pub fn new() -> Self {
        Self {
            mean_gain_db: AtomicU64::new(f64::NAN.to_bits()),
            ..Self::default()
        }
    }

    pub fn set_enabled(&self, enabled: bool) {
        self.enabled.store(enabled, Ordering::Relaxed);
        self.set_playback_metrics(0, None);
    }

    pub fn enabled(&self) -> bool {
        self.enabled.load(Ordering::Relaxed)
    }

    pub fn set_decoder_error(&self, error: Option<opus_codec::Error>) {
        *self
            .last_decoder_error
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner) = error;
    }

    pub fn inc_playback_stream_error(&self) {
        self.playback_stream_errors.fetch_add(1, Ordering::Relaxed);
    }

    pub fn inc_capture_stream_error(&self) {
        self.capture_stream_errors.fetch_add(1, Ordering::Relaxed);
    }

    fn count(&self, counter: &AtomicU64) {
        if self.enabled() {
            counter.fetch_add(1, Ordering::Relaxed);
        }
    }

    pub fn inc_playback_underrun(&self) {
        self.count(&self.playback_underruns);
    }

    pub fn inc_capture_drop(&self) {
        self.count(&self.capture_drops);
    }

    pub fn inc_packet_received(&self) {
        self.count(&self.packets_received);
    }

    pub fn inc_packet_invalid(&self) {
        self.count(&self.packets_invalid);
    }

    pub fn inc_packet_late(&self) {
        self.count(&self.packets_late);
    }

    pub fn inc_packet_duplicate(&self) {
        self.count(&self.packets_duplicate);
    }

    pub fn inc_packet_reordered(&self) {
        self.count(&self.packets_reordered);
    }

    pub fn inc_frame_fec(&self) {
        self.count(&self.frames_fec);
    }

    pub fn inc_frame_plc(&self) {
        self.count(&self.frames_plc);
    }

    pub fn set_playback_metrics(&self, ms: u64, gain: Option<f64>) {
        self.mean_gain_db
            .store(gain.unwrap_or(f64::NAN).to_bits(), Ordering::Relaxed);
        self.jitter_buffer_ms.store(ms, Ordering::Relaxed);
    }

    pub fn snapshot(&self) -> Stats {
        let errors = Stats {
            last_decoder_error: self
                .last_decoder_error
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .as_ref()
                .map(ToString::to_string)
                .unwrap_or_default(),
            playback_stream_errors: self.playback_stream_errors.load(Ordering::Relaxed),
            capture_stream_errors: self.capture_stream_errors.load(Ordering::Relaxed),
            ..Stats::default()
        };
        if !self.enabled() {
            return errors;
        }
        let gain = f64::from_bits(self.mean_gain_db.load(Ordering::Relaxed));
        Stats {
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
            mean_gain_db: gain.is_finite().then_some(gain),
            ..errors
        }
    }
}
