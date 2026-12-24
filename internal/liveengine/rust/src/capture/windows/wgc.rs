use std::ffi::c_void;
use std::sync::{Arc, Condvar, LazyLock, Mutex};
use std::time::{Duration, Instant};
use windows::Foundation::TypedEventHandler;
use windows::Graphics::Capture::{
    Direct3D11CaptureFramePool, GraphicsCaptureItem, GraphicsCaptureSession,
};
use windows::Graphics::DirectX::Direct3D11::IDirect3DDevice;
use windows::Graphics::DirectX::DirectXPixelFormat;
use windows::Graphics::SizeInt32;
use windows::Win32::Foundation::{HMODULE, HWND};
use windows::Win32::Graphics::Direct3D::{
    D3D_DRIVER_TYPE_HARDWARE, D3D_FEATURE_LEVEL_11_0, D3D_FEATURE_LEVEL_11_1,
};
use windows::Win32::Graphics::Direct3D11::{
    D3D11_CREATE_DEVICE_BGRA_SUPPORT, D3D11_SDK_VERSION, D3D11_TEXTURE2D_DESC, D3D11CreateDevice,
    ID3D11Device, ID3D11DeviceContext, ID3D11Texture2D,
};
use windows::Win32::Graphics::Dxgi::Common::DXGI_FORMAT_R16G16B16A16_FLOAT;
use windows::Win32::Graphics::Dxgi::IDXGIDevice;
use windows::Win32::Graphics::Gdi::{HMONITOR, MONITOR_DEFAULTTONEAREST, MonitorFromWindow};
use windows::Win32::System::WinRT::Direct3D11::{
    CreateDirect3D11DeviceFromDXGIDevice, IDirect3DDxgiInterfaceAccess,
};
use windows::Win32::System::WinRT::Graphics::Capture::IGraphicsCaptureItemInterop;
use windows_core::{IInspectable, Interface, factory};

use super::gpu_nv12::{GpuNv12Processor, SourceCopy};
use super::hdr_lut::{F16SrgbLut, ensure_staging_texture, query_monitor_hdr, read_staging_to_bgra};
use super::{BgraFrame, LiveError, RawFrame};

#[derive(Clone)]
pub(super) enum Target {
    Window(usize),
    Monitor(super::Monitor),
}

impl Target {
    fn handle(&self) -> Result<usize, LiveError> {
        match self {
            Self::Window(hwnd) => Ok(*hwnd),
            Self::Monitor(monitor) => {
                monitor.check()?;
                Ok(monitor.handle)
            }
        }
    }
}

#[derive(Default)]
struct Diagnostics {
    callbacks: u64,
    empty: u64,
    zero_size: u64,
    exhausted: u64,
    delivered: u64,
}

struct WgcSharedState {
    stats: Diagnostics,
    latest: Option<(usize, usize, Vec<u8>, bool)>,
    spare: Vec<u8>,
    latest_gpu: Option<(u32, u32, SourceCopy)>,
    spare_gpu: Option<SourceCopy>,

    closed: bool,
    err: Option<String>,
}

pub(super) struct WgcCapture {
    _item: GraphicsCaptureItem,
    pool: Direct3D11CaptureFramePool,
    session: GraphicsCaptureSession,
    state: Arc<(Mutex<WgcSharedState>, Condvar)>,
    gpu_proc: Option<GpuNv12Processor>,
    target: Target,
    device: ID3D11Device,
    pool_blocked: Option<Instant>,
    recovering: bool,
    max_height: i64,
    color: (bool, f32),
    color_checked: Instant,
    pub(super) fps: u32,
    pub(super) start: Instant,

    info: String,
}

impl Drop for WgcCapture {
    fn drop(&mut self) {
        let _ = self.session.Close();
        let _ = self.pool.Close();
    }
}

impl WgcCapture {
    fn color_info(is_window: bool, handle_raw: usize) -> (bool, f32) {
        let monitor = if is_window {
            // SAFETY: MonitorFromWindow with HWND.
            unsafe { MonitorFromWindow(HWND(handle_raw as *mut c_void), MONITOR_DEFAULTTONEAREST) }
        } else {
            HMONITOR(handle_raw as *mut c_void)
        };
        query_monitor_hdr(monitor)
    }
    pub(super) fn open(
        target: &Target,
        fps: u32,
        max_height: i64,
        allow_gpu: bool,
    ) -> Result<Self, LiveError> {
        let is_window = matches!(target, Target::Window(_));
        let handle_raw = target.handle()?;
        let (is_hdr, sdr_white_nits) = Self::color_info(is_window, handle_raw);

        let feature_levels = [D3D_FEATURE_LEVEL_11_1, D3D_FEATURE_LEVEL_11_0];
        let mut device = None;
        let mut ctx = None;
        // SAFETY: create D3D11 hardware device with BGRA support.
        unsafe {
            D3D11CreateDevice(
                None,
                D3D_DRIVER_TYPE_HARDWARE,
                HMODULE::default(),
                D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                Some(&feature_levels),
                D3D11_SDK_VERSION,
                Some(&raw mut device),
                None,
                Some(&raw mut ctx),
            )
        }?;
        let device = device.ok_or(LiveError::Invalid("WGC D3D11 device is None"))?;
        let ctx = ctx.ok_or(LiveError::Invalid("WGC D3D11 context is None"))?;
        let gpu_proc = if allow_gpu {
            GpuNv12Processor::open(&device, &ctx)
        } else {
            None
        };
        let use_gpu = gpu_proc.is_some();

        let dxgi_dev: IDXGIDevice = device.cast()?;
        // SAFETY: valid DXGI device.
        let inspectable: IInspectable = unsafe { CreateDirect3D11DeviceFromDXGIDevice(&dxgi_dev) }?;
        let winrt_dev: IDirect3DDevice = inspectable.cast()?;

        let interop = factory::<GraphicsCaptureItem, IGraphicsCaptureItemInterop>()?;
        // SAFETY: valid HWND or HMONITOR passed to WinRT interop factory.
        let item: GraphicsCaptureItem = unsafe {
            if is_window {
                interop.CreateForWindow(HWND(handle_raw as *mut c_void))
            } else {
                interop.CreateForMonitor(HMONITOR(handle_raw as *mut c_void))
            }
        }?;

        let init_size = item.Size()?;
        if init_size.Width <= 0 || init_size.Height <= 0 {
            return Err(LiveError::Invalid("target window is minimized or hidden"));
        }

        let pixel_fmt = if is_hdr {
            DirectXPixelFormat::R16G16B16A16Float
        } else {
            DirectXPixelFormat::B8G8R8A8UIntNormalized
        };
        let pool =
            Direct3D11CaptureFramePool::CreateFreeThreaded(&winrt_dev, pixel_fmt, 2, init_size)?;
        let session = pool.CreateCaptureSession(&item)?;
        let _ = session.SetIsBorderRequired(false);
        let _ = session.SetIsCursorCaptureEnabled(true);

        let state = Arc::new((
            Mutex::new(WgcSharedState {
                stats: Diagnostics::default(),
                latest: None,
                spare: Vec::new(),
                latest_gpu: None,
                spare_gpu: None,

                closed: false,
                err: None,
            }),
            Condvar::new(),
        ));

        struct SendWgcCtx {
            dev: ID3D11Device,
            ctx: ID3D11DeviceContext,
            winrt_dev: IDirect3DDevice,
            staging: Option<ID3D11Texture2D>,
            size: SizeInt32,
        }
        // SAFETY: accessed exclusively under Mutex inside WGC's free-threaded frame callback.
        unsafe impl Send for SendWgcCtx {}

        let cb_state = Arc::clone(&state);
        let cb_lut = LazyLock::new(move || F16SrgbLut::new(is_hdr, sdr_white_nits));
        let cb_wgc = Mutex::new(SendWgcCtx {
            dev: device.clone(),
            ctx,
            winrt_dev,
            staging: None,
            size: init_size,
        });

        pool.FrameArrived(
            &TypedEventHandler::<Direct3D11CaptureFramePool, IInspectable>::new(
                move |sender, _| {
                    if let Ok(mut g) = cb_state.0.lock() {
                        g.stats.callbacks += 1;
                    }
                    let Some(pool_ref) = sender.as_ref() else {
                        return Ok(());
                    };
                    let fail = |err: windows_core::Error| {
                        if let Ok(mut state) = cb_state.0.lock() {
                            state.err = Some(err.to_string());
                            cb_state.1.notify_one();
                        }
                        Ok(())
                    };
                    let frame = match pool_ref.TryGetNextFrame() {
                        Ok(frame) => frame,
                        // A successful call can return a null frame when the pool is empty.
                        Err(err) if err.code().is_ok() => {
                            if let Ok(mut g) = cb_state.0.lock() {
                                g.stats.empty += 1;
                            }
                            return Ok(());
                        }
                        Err(err) => return fail(err),
                    };
                    let content_size = match frame.ContentSize() {
                        Ok(size) => size,
                        Err(err) => {
                            let _ = frame.Close();
                            return fail(err);
                        }
                    };
                    if content_size.Width <= 0 || content_size.Height <= 0 {
                        if let Ok(mut g) = cb_state.0.lock() {
                            g.stats.zero_size += 1;
                        }
                        let _ = frame.Close();
                        return Ok(());
                    }
                    let texture = frame
                        .Surface()
                        .and_then(|surface| surface.cast::<IDirect3DDxgiInterfaceAccess>())
                        // SAFETY: WinRT Direct3D surface wraps an ID3D11Texture2D.
                        .and_then(|access| unsafe { access.GetInterface::<ID3D11Texture2D>() });
                    let tex = match texture {
                        Ok(tex) => tex,
                        Err(err) => {
                            let _ = frame.Close();
                            return fail(err);
                        }
                    };

                    let mut desc = D3D11_TEXTURE2D_DESC::default();
                    // SAFETY: valid texture.
                    unsafe { tex.GetDesc(&raw mut desc) };

                    if let Ok(mut wgc) = cb_wgc.lock() {
                        if wgc.size.Width != content_size.Width
                            || wgc.size.Height != content_size.Height
                        {
                            let _ = frame.Close();
                            if let Err(e) =
                                pool_ref.Recreate(&wgc.winrt_dev, pixel_fmt, 2, content_size)
                            {
                                if let Ok(mut g) = cb_state.0.lock() {
                                    g.err = Some(format!("WGC Recreate: {e}"));
                                    cb_state.1.notify_all();
                                }
                            } else {
                                wgc.size = content_size;
                            }
                            return Ok(());
                        }
                        let cw = (content_size.Width as usize).min(desc.Width as usize);
                        let ch = (content_size.Height as usize).min(desc.Height as usize);
                        if use_gpu {
                            let spare = cb_state.0.lock().ok().and_then(|mut g| g.spare_gpu.take());
                            let result =
                                SourceCopy::capture(&wgc.dev, &wgc.ctx, &tex, &desc, spare);
                            if let Ok(mut g) = cb_state.0.lock() {
                                match result {
                                    Ok(slot) => {
                                        if let Some((_, _, old)) =
                                            g.latest_gpu.replace((cw as u32, ch as u32, slot))
                                        {
                                            g.spare_gpu = Some(old);
                                        }
                                    }
                                    Err(err) => g.err = Some(err.to_string()),
                                }
                                cb_state.1.notify_one();
                            }
                        } else {
                            let mut bgra = cb_state
                                .0
                                .lock()
                                .ok()
                                .map(|mut g| std::mem::take(&mut g.spare))
                                .unwrap_or_default();
                            let wgc = &mut *wgc;
                            let result = ensure_staging_texture(
                                &wgc.dev,
                                &mut wgc.staging,
                                desc.Width,
                                desc.Height,
                                desc.Format,
                            )
                            .and_then(|staging| {
                                // SAFETY: staging matches the source texture, which is still live;
                                // the mutex gives exclusive access to the immediate context.
                                unsafe { wgc.ctx.CopyResource(&staging, &tex) };
                                read_staging_to_bgra(
                                    &wgc.ctx,
                                    &staging,
                                    cw,
                                    ch,
                                    desc.Format,
                                    &cb_lut,
                                    &mut bgra,
                                )
                            });
                            if let Ok(mut g) = cb_state.0.lock() {
                                match result {
                                    Ok(()) => {
                                        let is_16f = desc.Format == DXGI_FORMAT_R16G16B16A16_FLOAT;
                                        if let Some((_, _, old, _)) =
                                            g.latest.replace((cw, ch, bgra, is_16f))
                                        {
                                            g.spare = old;
                                        }
                                    }
                                    Err(err) => {
                                        g.spare = bgra;
                                        g.err = Some(err.to_string());
                                    }
                                }
                                cb_state.1.notify_one();
                            }
                        }
                    }
                    let _ = frame.Close();
                    Ok(())
                },
            ),
        )?;

        let close_state = Arc::clone(&state);
        item.Closed(
            &TypedEventHandler::<GraphicsCaptureItem, IInspectable>::new(move |_, _| {
                if let Ok(mut g) = close_state.0.lock() {
                    g.closed = true;
                    g.latest = None;
                    g.latest_gpu = None;
                    close_state.1.notify_all();
                }
                Ok(())
            }),
        )?;

        target.handle()?;
        session.StartCapture()?;

        let info = format!(
            "win-wgc{} {} hdr={} sdr_white={:.0}nits",
            if use_gpu { "-gpu-nv12" } else { "" },
            if is_window { "window" } else { "monitor" },
            is_hdr,
            sdr_white_nits
        );
        Ok(Self {
            _item: item,
            pool,
            session,
            state,
            gpu_proc,
            target: target.clone(),
            device,
            pool_blocked: None,
            recovering: false,
            max_height,
            color: (is_hdr, sdr_white_nits),
            color_checked: Instant::now(),
            fps,
            start: Instant::now(),
            info,
        })
    }

    pub(super) fn backend_info(&self) -> Result<String, LiveError> {
        let s = {
            let mut g = self
                .state
                .0
                .lock()
                .map_err(|_| LiveError::LockPoisoned("WGC"))?;
            std::mem::take(&mut g.stats)
        };
        Ok(format!(
            "{} callbacks={} empty={} zero_size={} nv12_pool_exhausted={} delivered={}",
            self.info, s.callbacks, s.empty, s.zero_size, s.exhausted, s.delivered
        ))
    }

    pub(super) fn recycle_bgra(&self, buf: Vec<u8>) {
        if let Ok(mut g) = self.state.0.lock() {
            g.spare = buf;
        }
    }

    fn reopen(&mut self, allow_gpu: bool) -> Result<(), LiveError> {
        let start = self.start;
        let recovering = self.recovering;
        *self = Self::open(&self.target, self.fps, self.max_height, allow_gpu)?;
        self.recovering = recovering;
        self.start = start;
        Ok(())
    }

    pub(super) fn next_frame(&mut self, timeout_ms: u32) -> Result<Option<RawFrame>, LiveError> {
        if self
            .gpu_proc
            .as_ref()
            .is_some_and(GpuNv12Processor::readback_failed)
        {
            self.reopen(false)?;
        }
        if self.color_checked.elapsed() >= Duration::from_secs(1) {
            self.color_checked = Instant::now();
            let handle = self.target.handle()?;
            // SAFETY: the capture holds this device for the session lifetime.
            if let Err(err) = unsafe { self.device.GetDeviceRemovedReason() } {
                if self.recovering {
                    return Err(err.into());
                }
                eprintln!("WGC device lost, reopening: {err}");
                self.reopen(self.gpu_proc.is_some())?;
                self.recovering = true;
            } else if Self::color_info(matches!(self.target, Target::Window(_)), handle)
                != self.color
            {
                self.reopen(self.gpu_proc.is_some())?;
            }
        }
        let result = self.take_frame(timeout_ms);
        if result.as_ref().is_ok_and(Option::is_some) {
            self.recovering = false;
        }
        match result {
            Err(err @ (LiveError::Closed(_) | LiveError::Backend(_)))
                if matches!(self.target, Target::Monitor(_))
                    && !self.recovering
                    && (self.gpu_proc.is_none() || matches!(err, LiveError::Closed(_))) =>
            {
                eprintln!("WGC monitor session lost, reopening: {err}");
                self.reopen(self.gpu_proc.is_some())?;
                self.recovering = true;
                Ok(None)
            }
            Err(LiveError::Closed(reason)) => Err(LiveError::Closed(reason)),
            Err(err) if self.gpu_proc.is_some() => {
                // FrameArrived captured the selected path. Reopen it on this apartment
                // so subsequent callbacks use CPU staging, even for a static desktop.
                eprintln!("WGC GPU capture failed, switching to CPU: {err}");
                self.reopen(false)?;
                self.take_frame(timeout_ms)
            }
            result => result,
        }
    }

    fn take_frame(&mut self, timeout_ms: u32) -> Result<Option<RawFrame>, LiveError> {
        let (mu, cv) = &*self.state;
        let g = mu.lock().map_err(|_| LiveError::LockPoisoned("WGC"))?;
        let (mut g, _) = cv
            .wait_timeout_while(g, Duration::from_millis(u64::from(timeout_ms)), |g| {
                g.latest_gpu.is_none() && g.latest.is_none() && g.err.is_none() && !g.closed
            })
            .map_err(|_| LiveError::LockPoisoned("WGC"))?;
        if g.closed {
            return Err(LiveError::Closed(match self.target {
                Target::Window(_) => "shared window",
                Target::Monitor(_) => "shared monitor",
            }));
        }
        if let Some(ref e) = g.err {
            return Err(LiveError::Backend(e.clone()));
        }
        if let Some((cw, ch, slot)) = g.latest_gpu.take() {
            drop(g);
            let pts_us = self.start.elapsed().as_micros() as i64;
            let format = slot.format;
            let res = self
                .gpu_proc
                .as_mut()
                .ok_or(LiveError::Invalid("WGC GPU processor missing"))
                .and_then(|proc| {
                    proc.process(
                        &slot.tex,
                        Some(&slot.srv),
                        cw,
                        ch,
                        self.max_height,
                        self.color.0,
                        self.color.1,
                        pts_us,
                    )
                });
            if let Ok(mut g) = self.state.0.lock() {
                g.spare_gpu = Some(slot);
                match &res {
                    Ok(None) => {
                        g.stats.exhausted += 1;
                        // No callback on a still window is normal. Only count
                        // actual failed attempts to obtain an NV12 surface.
                        let blocked = self.pool_blocked.get_or_insert_with(Instant::now);
                        if blocked.elapsed() >= Duration::from_secs(5) {
                            return Err(LiveError::Invalid("WGC NV12 pool stalled"));
                        }
                    }
                    Ok(Some(_)) => {
                        self.pool_blocked = None;
                        g.stats.delivered += 1;
                    }
                    Err(_) => {}
                }
            }
            return Ok(res?.map(|frame| RawFrame::Gpu {
                frame,
                source_width: i64::from(cw),
                source_height: i64::from(ch),
                color_info: if format == DXGI_FORMAT_R16G16B16A16_FLOAT {
                    format!("wgc-gpu-16f-hdr({:.0}nits)->nv12", self.color.1)
                } else {
                    "wgc-gpu-nv12".to_string()
                },
            }));
        }
        Ok(g.latest.take().map(|(w, h, data, is_16f)| {
            g.stats.delivered += 1;
            RawFrame::Bgra(BgraFrame {
                width: w as i64,
                height: h as i64,
                stride: (w * 4) as i64,
                data,
                pts_us: self.start.elapsed().as_micros() as i64,
                color_info: if is_16f {
                    format!("wgc-16f-hdr({:.0}nits)->srgb", self.color.1)
                } else {
                    "wgc-bgra".to_string()
                },
            })
        }))
    }
}
