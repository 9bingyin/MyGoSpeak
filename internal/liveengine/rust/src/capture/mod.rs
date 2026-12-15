#[cfg(target_os = "linux")]
mod linux;
#[cfg(not(any(target_os = "linux", target_os = "windows")))]
mod other;
#[cfg(target_os = "windows")]
mod windows;

#[cfg(target_os = "linux")]
use linux as platform;
#[cfg(not(any(target_os = "linux", target_os = "windows")))]
use other as platform;
#[cfg(target_os = "windows")]
use windows as platform;

use std::sync::Mutex;

use crate::{
    error::LiveError,
    ffmpeg,
    mygo::{Buffer, CaptureConfig, CapturedFrameInfo, Error, VideoCapture, YUVFrameInfo},
};

#[cfg(target_os = "windows")]
type BgraData = Vec<u8>;
#[cfg(target_os = "linux")]
type BgraData = linux::BgraData;
#[cfg(not(any(target_os = "linux", target_os = "windows")))]
type BgraData = Vec<u8>;

struct BgraFrame {
    width: i64,
    height: i64,
    stride: i64,
    data: BgraData,
    pts_us: i64,
    color_info: String,
}

trait RawCapture: Send + Sync {
    fn close(&self) -> Result<(), LiveError>;
    fn next_frame(&self, timeout_ms: i64) -> Result<Option<BgraFrame>, LiveError>;
    fn backend_info(&self) -> Result<String, LiveError>;
    fn recycle(&self, _data: BgraData) {}
}

pub struct Capture {
    raw: Box<dyn RawCapture>,
    scaler: ffmpeg::Scaler,
    pending: Mutex<Option<BgraFrame>>,
    max_height: i64,
}

impl Capture {
    pub fn open(cfg: CaptureConfig) -> Result<Self, LiveError> {
        let max_height = cfg.max_height;
        let scaler = ffmpeg::Scaler::new()?;
        #[cfg(target_os = "linux")]
        let raw = platform::open_capture(cfg, ffmpeg::camera_converter())?;
        #[cfg(not(target_os = "linux"))]
        let raw = platform::open_capture(cfg)?;
        Ok(Self {
            raw,
            scaler,
            pending: Mutex::new(None),
            max_height,
        })
    }
}

impl VideoCapture for Capture {
    fn close(&self) -> Result<(), Error> {
        // Linux frames borrow storage from raw until conversion finishes.
        let mut pending = self.pending.lock().unwrap_or_else(|err| err.into_inner());
        *pending = None;
        Ok(self.raw.close()?)
    }

    fn backend_info(&self) -> Result<String, Error> {
        Ok(self.raw.backend_info()?)
    }

    fn next_frame(&self, timeout_ms: i64, mut dst: Buffer) -> Result<CapturedFrameInfo, Error> {
        // Negative or truncated timeouts can turn poll/AcquireNextFrame into an
        // infinite wait while close is waiting for the borrowed frame.
        if !(0..=i64::from(i32::MAX)).contains(&timeout_ms) {
            return Err(LiveError::Invalid("invalid capture timeout").into());
        }
        let mut pending = self
            .pending
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        let frame = match pending.take() {
            Some(f) => f,
            None => match self.raw.next_frame(timeout_ms)? {
                Some(f) => f,
                None => {
                    return Ok(CapturedFrameInfo {
                        image: YUVFrameInfo::default(),
                        source_width: 0,
                        source_height: 0,
                        color_info: String::new(),
                    });
                }
            },
        };
        let mut image = self.scaler.convert_bgra_to_i420_into(
            frame.width,
            frame.height,
            frame.stride,
            frame.data.as_ref(),
            self.max_height,
            dst.bytes_mut(),
        )?;
        image.pts_us = frame.pts_us;
        let source_width = frame.width;
        let source_height = frame.height;
        let color_info = if !image.has_frame && image.required_bytes > 0 {
            let color_info = frame.color_info.clone();
            *pending = Some(frame);
            color_info
        } else {
            self.raw.recycle(frame.data);
            frame.color_info
        };
        Ok(CapturedFrameInfo {
            image,
            source_width,
            source_height,
            color_info,
        })
    }
}

#[cfg(target_os = "linux")]
pub use linux::CameraConverter;
