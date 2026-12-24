#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "macos")]
pub(crate) mod macos;
#[cfg(not(any(target_os = "linux", target_os = "windows", target_os = "macos")))]
mod other;
#[cfg(target_os = "windows")]
mod windows;

#[cfg(target_os = "linux")]
use linux as platform;
#[cfg(target_os = "macos")]
use macos as platform;
#[cfg(not(any(target_os = "linux", target_os = "windows", target_os = "macos")))]
use other as platform;
#[cfg(any(target_os = "windows", target_os = "macos"))]
pub(crate) use platform::cameras;
#[cfg(target_os = "windows")]
use windows as platform;

use std::sync::{Arc, Mutex};

use crate::{
    error::LiveError,
    ffmpeg,
    gpu::GpuFrameStore,
    mygo::{Buffer, CaptureConfig, CapturedFrameInfo, Error, VideoCapture},
};

#[cfg(target_os = "linux")]
type BgraData = linux::BgraData;
#[cfg(not(target_os = "linux"))]
type BgraData = Vec<u8>;

struct BgraFrame {
    width: i64,
    height: i64,
    stride: i64,
    data: BgraData,
    pts_us: i64,
    color_info: String,
}

enum RawFrame {
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    Paused(&'static str),
    Bgra(BgraFrame),
    #[cfg(any(target_os = "windows", target_os = "macos"))]
    Gpu {
        frame: crate::gpu::GpuFrame,
        source_width: i64,
        source_height: i64,
        color_info: String,
    },
}

trait RawCapture: Send + Sync {
    fn close(&self) -> Result<(), LiveError>;
    fn next_frame(&self, timeout_ms: i64) -> Result<Option<RawFrame>, LiveError>;
    fn backend_info(&self) -> Result<String, LiveError>;
    fn recycle(&self, _data: BgraData) {}
}

pub struct Capture {
    raw: Box<dyn RawCapture>,
    scaler: ffmpeg::Scaler,
    pending: Mutex<Option<BgraFrame>>,
    max_height: i64,
    #[cfg(any(target_os = "windows", target_os = "macos"))]
    gpu_store: Arc<GpuFrameStore>,
}

impl Capture {
    #[cfg_attr(
        not(any(target_os = "windows", target_os = "macos")),
        expect(
            clippy::needless_pass_by_value,
            reason = "gpu_store is only moved into Self on GPU capture platforms"
        )
    )]
    pub fn open(
        cfg: CaptureConfig,
        #[cfg_attr(
            not(any(target_os = "windows", target_os = "macos")),
            expect(
                unused_variables,
                reason = "gpu_store is only used on GPU capture platforms"
            )
        )]
        gpu_store: Arc<GpuFrameStore>,
    ) -> Result<Self, LiveError> {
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
            #[cfg(any(target_os = "windows", target_os = "macos"))]
            gpu_store,
        })
    }
}

impl VideoCapture for Capture {
    fn close(&self) -> Result<(), Error> {
        // Linux frames borrow storage from raw until conversion finishes.
        let mut pending = self
            .pending
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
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
        let raw_frame = match pending.take() {
            Some(f) => RawFrame::Bgra(f),
            None => match self.raw.next_frame(timeout_ms)? {
                Some(f) => f,
                None => return Ok(CapturedFrameInfo::default()),
            },
        };
        match raw_frame {
            #[cfg(any(target_os = "linux", target_os = "macos"))]
            RawFrame::Paused(reason) => Ok(CapturedFrameInfo {
                pause_reason: reason.into(),
                ..Default::default()
            }),
            #[cfg(any(target_os = "windows", target_os = "macos"))]
            RawFrame::Gpu {
                frame,
                source_width,
                source_height,
                color_info,
            } => {
                let image = frame.info();
                #[cfg(target_os = "windows")]
                let gpu_device_id = frame.device_id;
                #[cfg(target_os = "macos")]
                let gpu_device_id = 0;
                let Some(gpu_frame_id) = self.gpu_store.register(frame)? else {
                    return Ok(CapturedFrameInfo::default());
                };
                Ok(CapturedFrameInfo {
                    image,
                    source_width,
                    source_height,
                    color_info,
                    gpu_frame_id,
                    gpu_device_id,
                    ..Default::default()
                })
            }
            RawFrame::Bgra(frame) => {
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
                    ..Default::default()
                })
            }
        }
    }
}

#[cfg(target_os = "linux")]
pub use linux::CameraConverter;
