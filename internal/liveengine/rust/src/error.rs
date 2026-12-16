use thiserror::Error;

#[derive(Debug, Error)]
pub enum LiveError {
    #[error(transparent)]
    AppCapture(#[from] app_audio_capture::CaptureError),
    #[error(transparent)]
    Opus(#[from] opus_codec::Error),
    #[cfg(target_os = "windows")]
    #[error(transparent)]
    Io(#[from] std::io::Error),
    #[cfg(target_os = "windows")]
    #[error(transparent)]
    Windows(#[from] windows_core::Error),
    #[error("{0}")]
    Invalid(&'static str),
    #[error("{0} lock poisoned")]
    LockPoisoned(&'static str),
    #[error("{0} closed")]
    Closed(&'static str),
    #[error("{0}")]
    Backend(String),
    #[cfg(target_os = "windows")]
    #[error("unsupported Windows capture kind: {0}")]
    CaptureKind(String),
    #[cfg(target_os = "windows")]
    #[error("DXGI: {dxgi}; WGC: {wgc}")]
    WindowsFallback { dxgi: Box<Self>, wgc: Box<Self> },
    #[error("{0} thread panicked")]
    WorkerPanicked(&'static str),
}
