use crate::dsp::FRAME_SAMPLES;
use crate::error::AudioError;
use crate::jitter::MAX_RECV_OPUS_BYTES;
use crate::stats::AtomicStats;
use ringbuf::HeapProd;
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::mpsc::{self, Receiver, Sender, SyncSender};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

#[derive(Clone, Copy)]
pub struct SpeakerGain {
    pub volume: f64,
    pub level_key: u64,
}
#[derive(Clone, Debug, PartialEq)]
pub struct SpeakerLevel {
    pub level_key: u64,
    pub speech_lufs: f64,
    pub learned_at: SystemTime,
}
impl SpeakerGain {
    pub const UNITY: Self = Self {
        volume: 1.0,
        level_key: 0,
    };
}

const DEFAULT_APP_AUDIO_VOLUME: f32 = 0.5;
const DEFAULT_GAIN: f32 = 1.0;
const MAX_GAIN: f32 = 10.0; // +20 dB
pub struct SharedState {
    pub stats: AtomicStats,
    pub output_muted: AtomicBool,
    pub input_muted: AtomicBool,
    pub muted_detector: Mutex<Option<crate::denoise::MutedDetector>>,
    pub auto_leveling: AtomicBool,
    pub playback_active: AtomicBool,
    app_audio_volume_bits: AtomicU32,
    input_volume_bits: AtomicU32,
    output_volume_bits: AtomicU32,
    app_audio_alive: Mutex<Option<Arc<AtomicBool>>>,
    capture_ready: SyncSender<()>,
    capture_rx: Mutex<Receiver<()>>,
}

impl SharedState {
    pub fn new() -> Self {
        let (capture_ready, capture_rx) = mpsc::sync_channel(1);
        Self {
            stats: AtomicStats::new(),
            output_muted: AtomicBool::new(false),
            input_muted: AtomicBool::new(false),
            muted_detector: Mutex::new(None),
            auto_leveling: AtomicBool::new(true),
            playback_active: AtomicBool::new(false),
            app_audio_volume_bits: AtomicU32::new(DEFAULT_APP_AUDIO_VOLUME.to_bits()),
            input_volume_bits: AtomicU32::new(DEFAULT_GAIN.to_bits()),
            output_volume_bits: AtomicU32::new(DEFAULT_GAIN.to_bits()),
            app_audio_alive: Mutex::new(None),
            capture_ready,
            capture_rx: Mutex::new(capture_rx),
        }
    }

    // A pending token covers all frames that arrived before the next poll.
    pub fn notify_capture_ready(&self) {
        let _ = self.capture_ready.try_send(());
    }

    pub fn wait_capture(&self, timeout: Duration) -> Result<(), AudioError> {
        let rx = self
            .capture_rx
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        let _ = rx.recv_timeout(timeout);
        Ok(())
    }

    pub fn set_app_audio_alive(&self, flag: Option<Arc<AtomicBool>>) {
        if let Ok(mut guard) = self.app_audio_alive.lock() {
            *guard = flag;
        }
    }

    pub fn is_app_audio_active(&self) -> bool {
        self.app_audio_alive
            .lock()
            .ok()
            .and_then(|guard| guard.as_ref().map(|flag| flag.load(Ordering::Acquire)))
            .unwrap_or(false)
    }

    pub fn set_app_audio_volume(&self, volume: f32) {
        let clamped = if volume.is_finite() {
            volume.clamp(0.0, 1.0)
        } else {
            DEFAULT_APP_AUDIO_VOLUME
        };
        self.app_audio_volume_bits
            .store(clamped.to_bits(), Ordering::Relaxed);
    }

    pub fn app_audio_volume(&self) -> f32 {
        f32::from_bits(self.app_audio_volume_bits.load(Ordering::Relaxed))
    }

    pub fn set_input_volume(&self, volume: f32) {
        let clamped = if volume.is_finite() {
            volume.clamp(0.0, MAX_GAIN)
        } else {
            DEFAULT_GAIN
        };
        self.input_volume_bits
            .store(clamped.to_bits(), Ordering::Relaxed);
    }

    pub fn input_volume(&self) -> f32 {
        f32::from_bits(self.input_volume_bits.load(Ordering::Relaxed))
    }

    pub fn set_output_volume(&self, volume: f32) {
        let clamped = if volume.is_finite() {
            volume.clamp(0.0, MAX_GAIN)
        } else {
            DEFAULT_GAIN
        };
        self.output_volume_bits
            .store(clamped.to_bits(), Ordering::Relaxed);
    }

    pub fn output_volume(&self) -> f32 {
        f32::from_bits(self.output_volume_bits.load(Ordering::Relaxed))
    }
}

// Audio and control events share one FIFO so a reset cannot overtake a packet.
#[expect(
    clippy::large_enum_variant,
    reason = "bounded inline frames avoid per-packet allocation"
)]
pub enum MixerEvent {
    Opus {
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        gain: SpeakerGain,
        packet: [u8; MAX_RECV_OPUS_BYTES],
        len: usize,
    },
    Pcm {
        speaker_key: u64,
        samples: [f32; FRAME_SAMPLES],
        len: usize,
    },
    RestoreSpeakerLevels(Vec<SpeakerLevel>),
    SpeakerLevels(Sender<Vec<SpeakerLevel>>),
    RemoveSpeaker(u64),
    TargetLufs(f64),
    ResetAll,
    AttachSink(HeapProd<[f32; 2]>),
    DetachSink,
    Shutdown,
}

impl MixerEvent {
    pub fn opus(
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        gain: SpeakerGain,
        data: &[u8],
    ) -> Result<Self, AudioError> {
        let mut packet = [0; MAX_RECV_OPUS_BYTES];
        let len = data.len();
        packet
            .get_mut(..len)
            .ok_or(AudioError::InvalidPacket)?
            .copy_from_slice(data);
        Ok(Self::Opus {
            speaker_key,
            seq,
            arrival_us,
            gain,
            packet,
            len,
        })
    }
}
