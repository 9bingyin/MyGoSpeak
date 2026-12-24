mod camera;
mod dxgi;
mod gpu_nv12;
mod hdr_lut;
mod wgc;

use super::{BgraFrame, RawCapture, RawFrame};
use crate::{error::LiveError, mygo::CaptureConfig};
use camera::MfCameraCapture;
pub(crate) use camera::cameras;
use dxgi::DxgiScreenCapture;
use std::sync::Mutex;
use std::{
    thread::{self, ThreadId},
    time::Duration,
};
use wgc::WgcCapture;
use windows::Win32::Foundation::POINT;
use windows::Win32::Graphics::Gdi::{MONITOR_DEFAULTTOPRIMARY, MonitorFromPoint};
use windows::Win32::System::WinRT::{RO_INIT_MULTITHREADED, RoInitialize, RoUninitialize};

enum WinBackend {
    Dxgi(DxgiScreenCapture),
    Wgc(WgcCapture),
    Camera(MfCameraCapture),
}

impl WinBackend {
    fn info(&self) -> &str {
        match self {
            Self::Dxgi(d) => &d.info,
            Self::Wgc(w) => &w.info,
            Self::Camera(c) => &c.info,
        }
    }
}

struct Apartment(ThreadId);
impl Apartment {
    fn check_thread(&self) -> Result<(), LiveError> {
        if self.0 != thread::current().id() {
            return Err(LiveError::Invalid(
                "Windows capture used outside its opening thread",
            ));
        }
        Ok(())
    }
}

impl Drop for Apartment {
    fn drop(&mut self) {
        if self.check_thread().is_ok() {
            // SAFETY: this guard owns one successful RoInitialize on the current thread.
            unsafe { RoUninitialize() };
        }
    }
}

struct Active {
    // Drop the COM objects before uninitializing the apartment.
    backend: WinBackend,
    apartment: Apartment,
}

struct CaptureState {
    active: Option<Active>,
}

struct WindowsCapture {
    inner: Mutex<CaptureState>,
}

#[expect(
    clippy::needless_pass_by_value,
    reason = "matches platform open_capture signature"
)]
pub(super) fn open_capture(cfg: CaptureConfig) -> Result<Box<dyn RawCapture>, LiveError> {
    // SAFETY: initialize WinRT on this thread; the guard below balances a successful call.
    unsafe { RoInitialize(RO_INIT_MULTITHREADED) }?;
    let apartment = Apartment(thread::current().id());
    let fps = cfg.fps.max(1) as u32;
    let max_height = cfg.max_height;
    let backend = match cfg.kind.as_str() {
        "screen" => {
            let mut monitor: usize = cfg.target.parse().unwrap_or(0);
            if monitor == 0 {
                // SAFETY: the point is passed by value; the flag requests the primary monitor.
                monitor = unsafe { MonitorFromPoint(POINT::default(), MONITOR_DEFAULTTOPRIMARY) }.0
                    as usize;
            }
            match WgcCapture::open(false, monitor, fps, max_height, true) {
                Ok(wgc) => WinBackend::Wgc(wgc),
                Err(wgc) => WinBackend::Dxgi(
                    DxgiScreenCapture::open(monitor, fps, max_height, true).map_err(|dxgi| {
                        LiveError::WindowsFallback {
                            dxgi: Box::new(dxgi),
                            wgc: Box::new(wgc),
                        }
                    })?,
                ),
            }
        }
        "window" => {
            let hwnd: usize = cfg
                .target
                .parse()
                .map_err(|_| LiveError::Invalid("invalid HWND"))?;
            WinBackend::Wgc(WgcCapture::open(true, hwnd, fps, max_height, true)?)
        }
        "camera" => WinBackend::Camera(MfCameraCapture::open(&cfg.target)?),
        other => return Err(LiveError::CaptureKind(other.to_owned())),
    };
    Ok(Box::new(WindowsCapture {
        inner: Mutex::new(CaptureState {
            active: Some(Active { backend, apartment }),
        }),
    }))
}

impl RawCapture for WindowsCapture {
    fn close(&self) -> Result<(), LiveError> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        if let Some(active) = &g.active {
            active.apartment.check_thread()?;
        }
        drop(g.active.take());
        Ok(())
    }

    fn next_frame(&self, timeout_ms: i64) -> Result<Option<RawFrame>, LiveError> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        let active = g.active.as_mut().ok_or(LiveError::Closed("capture"))?;
        active.apartment.check_thread()?;
        let frame = match &mut active.backend {
            WinBackend::Dxgi(d) => d.next_frame(timeout_ms.max(1) as u32),
            WinBackend::Wgc(w) => w.next_frame(timeout_ms.max(1) as u32),
            WinBackend::Camera(c) => c.next_frame().map(|opt| opt.map(RawFrame::Bgra)),
        }?;
        if let WinBackend::Dxgi(d) = &active.backend {
            if d.lost {
                let allow_gpu = d.uses_gpu();
                let (monitor, fps, max_height, start) =
                    (d.monitor_raw, d.fps, d.max_height, d.start);
                let Active { backend, apartment } =
                    g.active.take().ok_or(LiveError::Closed("capture"))?;
                drop(backend);
                let backend = recover_screen(monitor, fps, max_height, start, allow_gpu)?;
                g.active = Some(Active { backend, apartment });
            }
        }
        Ok(frame)
    }

    fn backend_info(&self) -> Result<String, LiveError> {
        let g = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        let active = g.active.as_ref().ok_or(LiveError::Closed("capture"))?;
        Ok(active.backend.info().to_owned())
    }

    fn recycle(&self, data: Vec<u8>) {
        let Ok(mut g) = self.inner.lock() else {
            return;
        };
        let Some(active) = g.active.as_mut() else {
            return;
        };
        match &mut active.backend {
            WinBackend::Dxgi(d) => d.recycle_bgra(data),
            WinBackend::Wgc(w) => w.recycle_bgra(data),
            WinBackend::Camera(_) => {}
        }
    }
}

fn recover_screen(
    monitor: usize,
    fps: u32,
    max_height: i64,
    start: std::time::Instant,
    allow_gpu: bool,
) -> Result<WinBackend, LiveError> {
    let reopen = |delay| {
        thread::sleep(Duration::from_millis(delay));
        DxgiScreenCapture::open(monitor, fps, max_height, allow_gpu)
    };
    match reopen(50).or_else(|_| reopen(150)).or_else(|_| reopen(400)) {
        Ok(mut dxgi) => {
            dxgi.start = start;
            Ok(WinBackend::Dxgi(dxgi))
        }
        Err(dxgi) => {
            let mut wgc =
                WgcCapture::open(false, monitor, fps, max_height, allow_gpu).map_err(|wgc| {
                    LiveError::WindowsFallback {
                        dxgi: Box::new(dxgi),
                        wgc: Box::new(wgc),
                    }
                })?;
            wgc.start = start;
            Ok(WinBackend::Wgc(wgc))
        }
    }
}
