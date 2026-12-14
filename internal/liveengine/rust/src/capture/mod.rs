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

use crate::{
    error::LiveError,
    ffmpeg,
    mygo::{CaptureConfig, CapturedFrame, Error, VideoCapture},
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
}

pub struct Capture {
    raw: Box<dyn RawCapture>,
    max_height: i64,
}

impl Capture {
    pub fn open(cfg: CaptureConfig) -> Result<Self, LiveError> {
        let max_height = cfg.max_height;
        #[cfg(target_os = "linux")]
        let raw = platform::open_capture(cfg, ffmpeg::camera_converter())?;
        #[cfg(not(target_os = "linux"))]
        let raw = platform::open_capture(cfg)?;
        Ok(Self { raw, max_height })
    }
}

impl VideoCapture for Capture {
    fn close(&self) -> Result<(), Error> {
        Ok(self.raw.close()?)
    }
    fn backend_info(&self) -> Result<String, Error> {
        Ok(self.raw.backend_info()?)
    }
    fn next_frame(&self, timeout_ms: i64) -> Result<Option<CapturedFrame>, Error> {
        let Some(frame) = self.raw.next_frame(timeout_ms)? else {
            return Ok(None);
        };
        let mut image = ffmpeg::convert_bgra_to_i420(
            frame.width,
            frame.height,
            frame.stride,
            frame.data.as_ref(),
            self.max_height,
        )?;
        image.pts_us = frame.pts_us;
        Ok(Some(CapturedFrame {
            source_width: frame.width,
            source_height: frame.height,
            image,
            color_info: frame.color_info,
        }))
    }
}

#[cfg(target_os = "linux")]
pub use linux::CameraConverter;
