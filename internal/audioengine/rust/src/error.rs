use thiserror::Error;

/// Domain errors returned inside the native audio engine before mapping to MyGo FFI errors.
#[derive(Debug, Error)]
pub enum AudioError {
    #[error("audio controller lock poisoned")]
    LockPoisoned,
    #[error("audio controller thread stopped")]
    ControllerStopped,
    #[error("device not found: {0}")]
    DeviceNotFound(String),
    #[error("no default audio device available")]
    NoDefaultDevice,
    #[error("unsupported sample format: {0}")]
    UnsupportedFormat(String),
    #[error("invalid buffer size: {0}")]
    InvalidBuffer(String),
    #[error("audio backend error: {0}")]
    Backend(String),
    #[error("opus codec error: {0}")]
    Codec(String),
    #[error("resampler error: {0}")]
    Resampler(String),
}
