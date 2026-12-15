mod camera;
mod dxgi;
mod hdr_lut;
mod wgc;

use super::{BgraFrame, RawCapture};
use crate::{error::LiveError, mygo::CaptureConfig};
use camera::MfCameraCapture;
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
    info: String,
}

struct WindowsCapture {
    inner: Mutex<CaptureState>,
}

pub(super) fn open_capture(cfg: CaptureConfig) -> Result<Box<dyn RawCapture>, LiveError> {
    // SAFETY: initialize WinRT on this thread; the guard below balances a successful call.
    unsafe { RoInitialize(RO_INIT_MULTITHREADED) }?;
    let apartment = Apartment(thread::current().id());
    let fps = cfg.fps.max(1) as u32;
    let backend = match cfg.kind.as_str() {
        "screen" => {
            let hmon: usize = cfg.target.parse().unwrap_or(0);
            match DxgiScreenCapture::open(hmon, fps) {
                Ok(dxgi) => WinBackend::Dxgi(dxgi),
                Err(dxgi_err) => {
                    let hmon = if hmon == 0 {
                        // SAFETY: the point is passed by value; the flag requests a valid fallback monitor.
                        unsafe { MonitorFromPoint(POINT::default(), MONITOR_DEFAULTTOPRIMARY) }.0
                            as usize
                    } else {
                        hmon
                    };
                    WinBackend::Wgc(WgcCapture::open(false, hmon, fps).map_err(|err| {
                        LiveError::WindowsFallback {
                            dxgi: Box::new(dxgi_err),
                            wgc: Box::new(err),
                        }
                    })?)
                }
            }
        }
        "window" => {
            let hwnd: usize = cfg
                .target
                .parse()
                .map_err(|_| LiveError::Invalid("invalid HWND"))?;
            WinBackend::Wgc(WgcCapture::open(true, hwnd, fps)?)
        }
        "camera" => WinBackend::Camera(MfCameraCapture::open()?),
        other => return Err(LiveError::CaptureKind(other.to_owned())),
    };
    let info = backend.info().to_owned();
    Ok(Box::new(WindowsCapture {
        inner: Mutex::new(CaptureState {
            active: Some(Active { backend, apartment }),
            info,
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

    fn next_frame(&self, timeout_ms: i64) -> Result<Option<BgraFrame>, LiveError> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        let active = g.active.as_mut().ok_or(LiveError::Closed("capture"))?;
        active.apartment.check_thread()?;
        let frame = match &mut active.backend {
            WinBackend::Dxgi(d) => d.next_frame(timeout_ms.max(1) as u32),
            WinBackend::Wgc(w) => w.next_frame(timeout_ms.max(1) as u32),
            WinBackend::Camera(c) => c.next_frame(),
        }?;
        if let WinBackend::Dxgi(d) = &active.backend {
            if d.lost {
                let (monitor, fps, start) = (d.monitor_raw, d.fps, d.start);
                let Active { backend, apartment } =
                    g.active.take().ok_or(LiveError::Closed("capture"))?;
                drop(backend);
                let backend = recover_screen(monitor, fps, start)?;
                g.info = backend.info().to_owned();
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
        Ok(g.info.clone())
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
    start: std::time::Instant,
) -> Result<WinBackend, LiveError> {
    let reopen = |delay| {
        thread::sleep(Duration::from_millis(delay));
        DxgiScreenCapture::open(monitor, fps)
    };
    match reopen(50).or_else(|_| reopen(150)).or_else(|_| reopen(400)) {
        Ok(mut dxgi) => {
            dxgi.start = start;
            Ok(WinBackend::Dxgi(dxgi))
        }
        Err(dxgi) => {
            let mut wgc = WgcCapture::open(false, monitor, fps).map_err(|wgc| {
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
