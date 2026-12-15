use std::ffi::c_void;
use std::time::Instant;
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
    CreateDXGIFactory1, DXGI_ERROR_ACCESS_LOST, DXGI_ERROR_WAIT_TIMEOUT, DXGI_OUTDUPL_FRAME_INFO,
    IDXGIFactory1, IDXGIOutput1, IDXGIOutput5, IDXGIOutputDuplication, IDXGIResource,
};
use windows::Win32::Graphics::Gdi::HMONITOR;
use windows::Win32::UI::HiDpi::{
    DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, SetThreadDpiAwarenessContext,
};
use windows_core::Interface;

use super::hdr_lut::{F16SrgbLut, ensure_staging_texture, query_monitor_hdr, read_staging_to_bgra};
use super::{BgraFrame, LiveError};

pub(super) struct DxgiScreenCapture {
    pub(super) monitor_raw: usize,
    device: ID3D11Device,
    ctx: ID3D11DeviceContext,
    dupl: IDXGIOutputDuplication,
    staging: Option<ID3D11Texture2D>,
    bgra_scratch: Vec<u8>,
    is_hdr: bool,
    sdr_white_nits: f32,
    lut: F16SrgbLut,
    pub(super) fps: u32,
    pub(super) start: Instant,
    pub(super) lost: bool,

    pub(super) info: String,
}

// SAFETY: DxgiScreenCapture is owned exclusively inside a Mutex.
unsafe impl Send for DxgiScreenCapture {}

impl DxgiScreenCapture {
    pub(super) fn open(monitor_raw: usize, fps: u32) -> Result<Self, LiveError> {
        let monitor = HMONITOR(monitor_raw as *mut c_void);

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
                        if monitor_raw == 0 || desc.Monitor == monitor {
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
                Some(&mut device),
                None,
                Some(&mut ctx),
            )?;
            let device = device.ok_or(LiveError::Invalid("D3D11 device is None"))?;
            let ctx = ctx.ok_or(LiveError::Invalid("D3D11 context is None"))?;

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

            let lut = F16SrgbLut::new(is_hdr, sdr_white_nits);
            let info = format!(
                "win-dxgi-dupl1 hdr={} sdr_white={:.0}nits",
                is_hdr, sdr_white_nits
            );
            Ok(Self {
                monitor_raw: monitor.0 as usize,
                device,
                ctx,
                dupl,
                staging: None,
                bgra_scratch: Vec::new(),
                is_hdr,
                sdr_white_nits,
                lut,
                fps: fps.max(1),
                start: Instant::now(),
                lost: false,

                info,
            })
        }
    }

    pub(super) fn recycle_bgra(&mut self, buf: Vec<u8>) {
        self.bgra_scratch = buf;
    }

    pub(super) fn next_frame(&mut self, timeout_ms: u32) -> Result<Option<BgraFrame>, LiveError> {
        let mut frame_info = DXGI_OUTDUPL_FRAME_INFO::default();
        let mut resource: Option<IDXGIResource> = None;
        // SAFETY: valid out pointers; ReleaseFrame paired on success.
        let hr = unsafe {
            self.dupl
                .AcquireNextFrame(timeout_ms, &mut frame_info, &mut resource)
        };

        match hr {
            Ok(()) => {
                let read_res = (|| -> Result<(usize, usize, Vec<u8>, String), LiveError> {
                    let res =
                        resource.ok_or(LiveError::Invalid("AcquireNextFrame resource is None"))?;
                    let tex: ID3D11Texture2D = res.cast()?;
                    let mut desc = D3D11_TEXTURE2D_DESC::default();
                    // SAFETY: valid texture.
                    unsafe { tex.GetDesc(&mut desc) };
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
                        &self.lut,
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
                    Ok((desc.Width as usize, desc.Height as usize, bgra, color_tag))
                })();
                // SAFETY: paired with AcquireNextFrame Ok(()).
                if let Err(err) = unsafe { self.dupl.ReleaseFrame() } {
                    if err.code() == DXGI_ERROR_ACCESS_LOST {
                        self.lost = true;
                        return Ok(None);
                    }
                    return Err(err.into());
                }
                let (w, h, bgra, color_tag) = read_res?;
                self.info = color_tag.clone();

                Ok(Some(BgraFrame {
                    width: w as i64,
                    height: h as i64,
                    stride: (w * 4) as i64,
                    data: bgra,
                    pts_us: self.start.elapsed().as_micros() as i64,
                    color_info: color_tag,
                }))
            }
            Err(e) if e.code() == DXGI_ERROR_WAIT_TIMEOUT => Ok(None),
            Err(e) if e.code() == DXGI_ERROR_ACCESS_LOST => {
                self.lost = true;
                Ok(None)
            }

            Err(e) => Err(e.into()),
        }
    }
}
