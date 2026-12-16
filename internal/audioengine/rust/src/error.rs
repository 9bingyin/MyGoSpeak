use thiserror::Error;

/// Domain and upstream errors returned inside the native audio engine before mapping to MyGo FFI.
#[derive(Debug, Error)]
pub enum AudioError {
    #[error(transparent)]
    Cpal(#[from] cpal::Error),
    #[error(transparent)]
    Capture(#[from] app_audio_capture::CaptureError),
    #[error(transparent)]
    Opus(#[from] opus_codec::Error),
    #[error("{0}; {1}")]
    Multiple(Box<Self>, Box<Self>),
    #[error("{0} thread panicked")]
    WorkerPanicked(&'static str),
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

pub fn combine(
    first: Result<(), AudioError>,
    second: Result<(), AudioError>,
) -> Result<(), AudioError> {
    match (first, second) {
        (Err(a), Err(b)) => Err(AudioError::Multiple(Box::new(a), Box::new(b))),
        (result, Ok(())) | (Ok(()), result) => result,
    }
}
