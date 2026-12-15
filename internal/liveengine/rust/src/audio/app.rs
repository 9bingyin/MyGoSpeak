use crate::error::LiveError;
use app_audio_capture::{Capture, CaptureTarget, FRAME_SAMPLES};
use ringbuf::{HeapCons, HeapRb, traits::Split};
use std::time::Duration;

pub(super) struct Source {
    pub(super) id: String,
    pub(super) capture: CaptureWorker,
    pub(super) frames: HeapCons<[f32; 2]>,
    pub(super) gain: f32,
}

pub(super) enum CaptureWorker {
    App(Capture),
    #[cfg(target_os = "windows")]
    Loopback(super::wasapi_loopback::Loopback),
}

impl CaptureWorker {
    pub(super) fn try_finish(&mut self) -> Option<Result<(), LiveError>> {
        match self {
            Self::App(app) => app.try_finish().map(|result| result.map_err(Into::into)),
            #[cfg(target_os = "windows")]
            Self::Loopback(loopback) => loopback.try_finish(),
        }
    }
}

pub(super) fn start_app_source(target: CaptureTarget, gain: f32) -> Result<Source, LiveError> {
    let id = target.logical_id().to_owned();
    let (prod, frames) = HeapRb::<[f32; 2]>::new(FRAME_SAMPLES * 8).split();
    let capture = Capture::start_target(target, prod, Duration::from_millis(40), true, || {})?;
    Ok(Source {
        id,
        capture: CaptureWorker::App(capture),
        frames,
        gain: gain.clamp(0.0, 4.0),
    })
}
