use thiserror::Error;

/// Domain and upstream errors returned inside the native audio engine before mapping to MyGo FFI.
#[derive(Debug, Error)]
pub enum AudioError {
    #[error(transparent)]
    Cpal(#[from] cpal::Error),
    #[error(transparent)]
    Capture(#[from] capture_system_or_process_audio::CapabilityError),
    #[error("{0}")]
    CaptureFailure(String),
    #[error(transparent)]
    Opus(#[from] opus2::Error),
    #[error(transparent)]
    ResamplerBuild(#[from] rubato::ResamplerConstructionError),
    #[error(transparent)]
    Resample(#[from] rubato::ResampleError),
    #[error(transparent)]
    Io(#[from] std::io::Error),
    #[error("audio engine closed")]
    Closed,
    #[error("audio engine lock poisoned")]
    LockPoisoned,
    #[error("device not found: {0}")]
    DeviceNotFound(String),
    #[error("no default audio device available")]
    NoDefaultDevice,
    #[error("unsupported sample format: {0}")]
    UnsupportedFormat(String),
    #[error("invalid buffer size: {0}")]
    InvalidBuffer(String),
    #[error("invalid opus packet")]
    InvalidPacket,
}
