use super::Monitor;
use std::ffi::c_void;
use std::time::{Duration, Instant};
use windows::Win32::Foundation::HMODULE;
use windows::Win32::Graphics::Direct3D::{
    D3D_DRIVER_TYPE_UNKNOWN, D3D_FEATURE_LEVEL_11_0, D3D_FEATURE_LEVEL_11_1,
};
use windows::Win32::Graphics::Direct3D11::{
    D3D11_CREATE_DEVICE_BGRA_SUPPORT, D3D11_SDK_VERSION, D3D11_TEXTURE2D_DESC, D3D11CreateDevice,
    ID3D11Device, ID3D11DeviceContext, ID3D11Texture2D,
};
use windows::Win32::Graphics::Dxgi::Common::{
    DXGI_FORMAT_B8G8R8A8_UNORM, DXGI_FORMAT_B8G8R8A8_UNORM_SRGB, DXGI_FORMAT_R16G16B16A16_FLOAT,
    DXGI_MODE_ROTATION_IDENTITY, DXGI_MODE_ROTATION_UNSPECIFIED,
};
use windows::Win32::Graphics::Dxgi::{
    CreateDXGIFactory1, DXGI_ERROR_ACCESS_LOST, DXGI_ERROR_DEVICE_REMOVED, DXGI_ERROR_DEVICE_RESET,
    DXGI_ERROR_WAIT_TIMEOUT, DXGI_OUTDUPL_FRAME_INFO, IDXGIFactory1, IDXGIOutput1, IDXGIOutput5,
    IDXGIOutputDuplication, IDXGIResource,
};
use windows::Win32::Graphics::Gdi::HMONITOR;
use windows::Win32::UI::HiDpi::{
    DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, SetThreadDpiAwarenessContext,
};
use windows_core::Interface;

use super::gpu_nv12::GpuNv12Processor;
use super::hdr_lut::{F16SrgbLut, ensure_staging_texture, query_monitor_hdr, read_staging_to_bgra};
use super::{BgraFrame, LiveError, RawFrame};

pub(super) struct DxgiScreenCapture {
    pub(super) monitor: Monitor,
    checked: Instant,
    device: ID3D11Device,
    ctx: ID3D11DeviceContext,
    dupl: IDXGIOutputDuplication,
    gpu_proc: Option<GpuNv12Processor>,
    staging: Option<ID3D11Texture2D>,
    bgra_scratch: Vec<u8>,
    is_hdr: bool,
    sdr_white_nits: f32,
    lut: Option<F16SrgbLut>,
    pub(super) fps: u32,
    pub(super) max_height: i64,
    pub(super) start: Instant,
    pub(super) lost: bool,
    pub(super) recovering: bool,

    pub(super) info: String,
}

impl DxgiScreenCapture {
    pub(super) fn open(
        target: &Monitor,
        fps: u32,
        max_height: i64,
        allow_gpu: bool,
    ) -> Result<Self, LiveError> {
        target.check()?;
        let monitor = HMONITOR(target.handle as *mut c_void);

        // SAFETY: standard DXGI/D3D11 creation and DuplicateOutput1.
        unsafe {
            let factory: IDXGIFactory1 = CreateDXGIFactory1()?;
            let mut found = None;
            let mut ai = 0u32;
            while let Ok(adapter) = factory.EnumAdapters1(ai) {
                ai += 1;
                let mut oi = 0u32;
                while let Ok(output) = adapter.EnumOutputs(oi) {
                    oi += 1;
                    if let Ok(desc) = output.GetDesc() {
                        if desc.Monitor == monitor && desc.AttachedToDesktop.as_bool() {
                            // Desktop Duplication returns an unrotated surface. WGC applies the display rotation.
                            if !matches!(
                                desc.Rotation,
                                DXGI_MODE_ROTATION_IDENTITY | DXGI_MODE_ROTATION_UNSPECIFIED
                            ) {
                                return Err(LiveError::Invalid(
                                    "rotated display requires Windows Graphics Capture",
                                ));
                            }
                            found = Some((adapter.clone(), output, desc.Monitor));
                            break;
                        }
                    }
                }
                if found.is_some() {
                    break;
                }
            }
            let (adapter, output, monitor) =
                found.ok_or(LiveError::Invalid("DXGI monitor output not found"))?;
            let (is_hdr, sdr_white_nits) = query_monitor_hdr(monitor);

            let feature_levels = [D3D_FEATURE_LEVEL_11_1, D3D_FEATURE_LEVEL_11_0];
            let mut device = None;
            let mut ctx = None;
            D3D11CreateDevice(
                &adapter,
                D3D_DRIVER_TYPE_UNKNOWN,
                HMODULE::default(),
                D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                Some(&feature_levels),
                D3D11_SDK_VERSION,
                Some(&raw mut device),
                None,
                Some(&raw mut ctx),
            )?;
            let device = device.ok_or(LiveError::Invalid("D3D11 device is None"))?;
            let ctx = ctx.ok_or(LiveError::Invalid("D3D11 context is None"))?;
            let gpu_proc = if allow_gpu {
                GpuNv12Processor::open(&device, &ctx)
            } else {
                None
            };

            let prev_dpi = SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
            let formats = [DXGI_FORMAT_R16G16B16A16_FLOAT, DXGI_FORMAT_B8G8R8A8_UNORM];
            let dupl = output
                .cast::<IDXGIOutput5>()
                .and_then(|out| out.DuplicateOutput1(&device, 0, &formats))
                .or_else(|_| output.cast::<IDXGIOutput1>()?.DuplicateOutput(&device));
            if !prev_dpi.is_invalid() {
                let _ = SetThreadDpiAwarenessContext(prev_dpi);
            }
            let dupl = dupl?;
            target.check()?;

            let info = format!(
                "win-dxgi-dupl1{} hdr={} sdr_white={:.0}nits",
                if gpu_proc.is_some() { "-gpu-nv12" } else { "" },
                is_hdr,
                sdr_white_nits
            );
            Ok(Self {
                monitor: target.clone(),
                checked: Instant::now(),
                device,
                ctx,
                dupl,
                gpu_proc,
                staging: None,
                bgra_scratch: Vec::new(),
                is_hdr,
                sdr_white_nits,
                lut: None,
                fps: fps.max(1),
                max_height,
                start: Instant::now(),
                lost: false,
                recovering: false,

                info,
            })
        }
    }

    pub(super) fn recycle_bgra(&mut self, buf: Vec<u8>) {
        self.bgra_scratch = buf;
    }

    pub(super) fn uses_gpu(&self) -> bool {
        self.gpu_proc.is_some()
    }

    pub(super) fn next_frame(&mut self, timeout_ms: u32) -> Result<Option<RawFrame>, LiveError> {
        if self
            .gpu_proc
            .as_ref()
            .is_some_and(GpuNv12Processor::readback_failed)
        {
            // Recreate duplication to obtain a fresh first frame on an idle desktop.
            self.gpu_proc = None;
            self.lost = true;
            return Ok(None);
        }
        if self.checked.elapsed() >= Duration::from_secs(1) {
            self.monitor.check()?;
            self.checked = Instant::now();
            if query_monitor_hdr(HMONITOR(self.monitor.handle as *mut c_void))
                != (self.is_hdr, self.sdr_white_nits)
            {
                self.lost = true;
                return Ok(None);
            }
        }
        let mut frame_info = DXGI_OUTDUPL_FRAME_INFO::default();
        let mut resource: Option<IDXGIResource> = None;
        // SAFETY: valid out pointers; ReleaseFrame paired on success.
        let hr = unsafe {
            self.dupl
                .AcquireNextFrame(timeout_ms, &raw mut frame_info, &raw mut resource)
        };

        match hr {
            Ok(()) => {
                let pts_us = self.start.elapsed().as_micros() as i64;
                let read_res = (|| -> Result<Option<RawFrame>, LiveError> {
                    let res =
                        resource.ok_or(LiveError::Invalid("AcquireNextFrame resource is None"))?;
                    let tex: ID3D11Texture2D = res.cast()?;
                    let mut desc = D3D11_TEXTURE2D_DESC::default();
                    // SAFETY: valid texture.
                    unsafe { tex.GetDesc(&raw mut desc) };
                    if let Some(gpu_proc) = self.gpu_proc.as_mut() {
                        match gpu_proc.process(
                            &tex,
                            None,
                            desc.Width,
                            desc.Height,
                            self.max_height,
                            self.is_hdr,
                            self.sdr_white_nits,
                            pts_us,
                        ) {
                            Ok(None) => return Ok(None),
                            Ok(Some(frame)) => {
                                let color_tag = if desc.Format == DXGI_FORMAT_R16G16B16A16_FLOAT {
                                    if self.is_hdr {
                                        format!(
                                            "dxgi-gpu-16f-hdr({:.0}nits)->nv12",
                                            self.sdr_white_nits
                                        )
                                    } else {
                                        "dxgi-gpu-16f-acm->nv12".to_string()
                                    }
                                } else if desc.Format == DXGI_FORMAT_B8G8R8A8_UNORM_SRGB {
                                    "dxgi-gpu-bgra-srgb->nv12".to_string()
                                } else {
                                    "dxgi-gpu-nv12".to_string()
                                };
                                return Ok(Some(RawFrame::Gpu {
                                    frame,
                                    source_width: i64::from(desc.Width),
                                    source_height: i64::from(desc.Height),
                                    color_info: color_tag,
                                }));
                            }
                            Err(err) => {
                                eprintln!("DXGI GPU capture failed, switching to CPU: {err}");
                                self.gpu_proc = None;
                                self.info = self.info.replace("-gpu-nv12", "");
                            }
                        }
                    }
                    let staging = ensure_staging_texture(
                        &self.device,
                        &mut self.staging,
                        desc.Width,
                        desc.Height,
                        desc.Format,
                    )?;
                    // SAFETY: CopyResource preserves raw pixel bits with zero shader conversion.
                    unsafe { self.ctx.CopyResource(&staging, &tex) };
                    let mut bgra = std::mem::take(&mut self.bgra_scratch);
                    let res = read_staging_to_bgra(
                        &self.ctx,
                        &staging,
                        desc.Width as usize,
                        desc.Height as usize,
                        desc.Format,
                        self.lut.get_or_insert_with(|| {
                            F16SrgbLut::new(self.is_hdr, self.sdr_white_nits)
                        }),
                        &mut bgra,
                    );
                    if let Err(err) = res {
                        self.bgra_scratch = bgra;
                        return Err(err);
                    }
                    let color_tag = if desc.Format == DXGI_FORMAT_R16G16B16A16_FLOAT {
                        if self.is_hdr {
                            format!("dxgi-16f-hdr({:.0}nits)->srgb", self.sdr_white_nits)
                        } else {
                            "dxgi-16f-acm->srgb".to_string()
                        }
                    } else if desc.Format == DXGI_FORMAT_B8G8R8A8_UNORM_SRGB {
                        "dxgi-bgra-srgb-raw".to_string()
                    } else {
                        "dxgi-bgra-unorm".to_string()
                    };
                    Ok(Some(RawFrame::Bgra(BgraFrame {
                        width: i64::from(desc.Width),
                        height: i64::from(desc.Height),
                        stride: i64::from(desc.Width) * 4,
                        data: bgra,
                        pts_us,
                        color_info: color_tag,
                    })))
                })();
                // SAFETY: paired with AcquireNextFrame Ok(()).
                if let Err(err) = unsafe { self.dupl.ReleaseFrame() } {
                    if matches!(
                        err.code(),
                        DXGI_ERROR_ACCESS_LOST
                            | DXGI_ERROR_DEVICE_REMOVED
                            | DXGI_ERROR_DEVICE_RESET
                    ) {
                        self.lost = true;
                        return Ok(None);
                    }
                    return Err(err.into());
                }
                read_res
            }
            Err(e) if e.code() == DXGI_ERROR_WAIT_TIMEOUT => Ok(None),
            Err(e)
                if matches!(
                    e.code(),
                    DXGI_ERROR_ACCESS_LOST | DXGI_ERROR_DEVICE_REMOVED | DXGI_ERROR_DEVICE_RESET
                ) =>
            {
                self.lost = true;
                Ok(None)
            }

            Err(e) => Err(e.into()),
        }
    }
}
