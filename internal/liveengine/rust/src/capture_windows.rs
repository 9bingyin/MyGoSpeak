#![cfg(target_os = "windows")]

use std::ffi::c_void;
use std::sync::{Arc, Condvar, Mutex};
use std::time::{Duration, Instant};

use windows::Foundation::TypedEventHandler;
use windows::Graphics::Capture::{
    Direct3D11CaptureFramePool, GraphicsCaptureItem, GraphicsCaptureSession,
};
use windows::Graphics::DirectX::Direct3D11::IDirect3DDevice;
use windows::Graphics::DirectX::DirectXPixelFormat;
use windows::Graphics::SizeInt32;
use windows::Win32::Devices::Display::{
    DISPLAYCONFIG_DEVICE_INFO_GET_SDR_WHITE_LEVEL, DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME,
    DISPLAYCONFIG_MODE_INFO, DISPLAYCONFIG_PATH_INFO, DISPLAYCONFIG_SDR_WHITE_LEVEL,
    DISPLAYCONFIG_SOURCE_DEVICE_NAME, DisplayConfigGetDeviceInfo, GetDisplayConfigBufferSizes,
    QDC_ONLY_ACTIVE_PATHS, QueryDisplayConfig,
};
use windows::Win32::Foundation::{ERROR_INSUFFICIENT_BUFFER, ERROR_SUCCESS, HMODULE, HWND};
use windows::Win32::Graphics::Direct3D::{
    D3D_DRIVER_TYPE_HARDWARE, D3D_DRIVER_TYPE_UNKNOWN, D3D_FEATURE_LEVEL_11_0,
    D3D_FEATURE_LEVEL_11_1,
};
use windows::Win32::Graphics::Direct3D11::{
    D3D11_CPU_ACCESS_READ, D3D11_CREATE_DEVICE_BGRA_SUPPORT, D3D11_MAP_READ,
    D3D11_MAPPED_SUBRESOURCE, D3D11_SDK_VERSION, D3D11_TEXTURE2D_DESC, D3D11_USAGE_STAGING,
    D3D11CreateDevice, ID3D11Device, ID3D11DeviceContext, ID3D11Texture2D,
};
use windows::Win32::Graphics::Dxgi::Common::{
    DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020, DXGI_FORMAT, DXGI_FORMAT_B8G8R8A8_UNORM,
    DXGI_FORMAT_B8G8R8A8_UNORM_SRGB, DXGI_FORMAT_R16G16B16A16_FLOAT, DXGI_MODE_ROTATION_IDENTITY,
    DXGI_MODE_ROTATION_UNSPECIFIED, DXGI_SAMPLE_DESC,
};
use windows::Win32::Graphics::Dxgi::{
    CreateDXGIFactory1, DXGI_ERROR_ACCESS_LOST, DXGI_ERROR_WAIT_TIMEOUT, DXGI_OUTDUPL_FRAME_INFO,
    IDXGIDevice, IDXGIFactory1, IDXGIOutput1, IDXGIOutput5, IDXGIOutput6, IDXGIOutputDuplication,
    IDXGIResource,
};
use windows::Win32::Graphics::Gdi::{
    GetMonitorInfoW, HMONITOR, MONITOR_DEFAULTTONEAREST, MONITORINFO, MONITORINFOEXW,
    MonitorFromWindow,
};
use windows::Win32::Media::MediaFoundation::{
    IMFAttributes, IMFMediaSource, IMFSourceReader, MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE,
    MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_GUID, MF_MT_DEFAULT_STRIDE, MF_MT_FRAME_SIZE,
    MF_MT_MAJOR_TYPE, MF_MT_SUBTYPE, MF_SOURCE_READER_ENABLE_VIDEO_PROCESSING,
    MF_SOURCE_READER_FIRST_VIDEO_STREAM, MF_SOURCE_READERF_CURRENTMEDIATYPECHANGED,
    MF_SOURCE_READERF_ENDOFSTREAM, MF_SOURCE_READERF_ERROR, MF_VERSION, MFCreateAttributes,
    MFCreateMediaType, MFCreateSourceReaderFromMediaSource, MFEnumDeviceSources,
    MFGetStrideForBitmapInfoHeader, MFMediaType_Video, MFSTARTUP_LITE, MFShutdown, MFStartup,
    MFVideoFormat_RGB32,
};
use windows::Win32::System::Com::CoTaskMemFree;
use windows::Win32::System::WinRT::Direct3D11::{
    CreateDirect3D11DeviceFromDXGIDevice, IDirect3DDxgiInterfaceAccess,
};
use windows::Win32::System::WinRT::Graphics::Capture::IGraphicsCaptureItemInterop;
use windows::Win32::System::WinRT::{RO_INIT_MULTITHREADED, RoInitialize, RoUninitialize};
use windows::Win32::UI::HiDpi::{
    DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, SetThreadDpiAwarenessContext,
};
use windows_core::{IInspectable, Interface, factory};

use crate::mygo::{CaptureConfig, CapturedFrame, Error, VideoCapture};

struct BGRAFrame {
    width: i64,
    height: i64,
    stride: i64,
    data: Vec<u8>,
    pts_us: i64,
    color_info: String,
}

/// Converts IEEE-754 half-precision float bits to f32.
fn f16_to_f32(bits: u16) -> f32 {
    let sign = ((bits >> 15) & 1) as u32;
    let exp = ((bits >> 10) & 0x1f) as u32;
    let mant = (bits & 0x3ff) as u32;
    let f32_bits = if exp == 0 {
        if mant == 0 {
            sign << 31
        } else {
            let mut m = mant;
            let mut e = 127 - 14;
            while (m & 0x400) == 0 {
                m <<= 1;
                e -= 1;
            }
            m &= 0x3ff;
            (sign << 31) | (e << 23) | (m << 13)
        }
    } else if exp == 31 {
        (sign << 31) | (0xff << 23) | (mant << 13)
    } else {
        (sign << 31) | ((exp + (127 - 15)) << 23) | (mant << 13)
    };
    f32::from_bits(f32_bits)
}

fn srgb_encode(linear: f32) -> u8 {
    let c = linear.clamp(0.0, 1.0);
    let encoded = if c <= 0.0031308 {
        c * 12.92
    } else {
        1.055 * c.powf(1.0 / 2.4) - 0.055
    };
    (encoded * 255.0 + 0.5).clamp(0.0, 255.0) as u8
}

/// Precomputed 65536-entry f16 -> sRGB u8 lookup table for ACM (linear 16F) and HDR (scRGB).
struct F16SrgbLut {
    table: Box<[u8; 65536]>,
}

impl F16SrgbLut {
    fn new(is_hdr: bool, sdr_white_nits: f32) -> Self {
        let mut table = Box::new([0u8; 65536]);
        let scale = if is_hdr && sdr_white_nits > 1.0 {
            80.0 / sdr_white_nits
        } else {
            1.0
        };
        for bits in 0u32..65536u32 {
            let mut v = f16_to_f32(bits as u16);
            if !v.is_finite() || v <= 0.0 {
                table[bits as usize] = 0;
                continue;
            }
            v *= scale;
            if is_hdr && v > 0.85 {
                // Continuous shoulder with unit slope at the knee.
                v = 1.0 - 0.15 / (1.0 + (v - 0.85) / 0.15);
            }

            table[bits as usize] = srgb_encode(v);
        }
        Self { table }
    }

    #[inline]
    fn map(&self, bits: u16) -> u8 {
        self.table[bits as usize]
    }
}

fn query_sdr_white_level(device_name: &[u16]) -> f32 {
    let mut n_path = 0u32;
    let mut n_mode = 0u32;
    let mut paths = Vec::<DISPLAYCONFIG_PATH_INFO>::new();
    let mut modes = Vec::<DISPLAYCONFIG_MODE_INFO>::new();
    for _ in 0..8 {
        // SAFETY: Win32 display config query with valid out pointers.
        let r =
            unsafe { GetDisplayConfigBufferSizes(QDC_ONLY_ACTIVE_PATHS, &mut n_path, &mut n_mode) };
        if r != ERROR_SUCCESS {
            return 80.0;
        }
        paths.resize(n_path as usize, DISPLAYCONFIG_PATH_INFO::default());
        modes.resize(n_mode as usize, DISPLAYCONFIG_MODE_INFO::default());
        // SAFETY: buffers sized according to GetDisplayConfigBufferSizes.
        let r2 = unsafe {
            QueryDisplayConfig(
                QDC_ONLY_ACTIVE_PATHS,
                &mut n_path,
                paths.as_mut_ptr(),
                &mut n_mode,
                modes.as_mut_ptr(),
                None,
            )
        };
        if r2 == ERROR_INSUFFICIENT_BUFFER {
            continue;
        }
        if r2 != ERROR_SUCCESS {
            return 80.0;
        }
        paths.truncate(n_path as usize);
        break;
    }

    for path in &paths {
        let mut src_name = DISPLAYCONFIG_SOURCE_DEVICE_NAME::default();
        src_name.header.r#type = DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME;
        src_name.header.size = std::mem::size_of::<DISPLAYCONFIG_SOURCE_DEVICE_NAME>() as u32;
        src_name.header.adapterId = path.sourceInfo.adapterId;
        src_name.header.id = path.sourceInfo.id;
        // SAFETY: header size and type initialized properly.
        if unsafe { DisplayConfigGetDeviceInfo(&mut src_name.header) } != 0 {
            continue;
        }
        let len_a = src_name
            .viewGdiDeviceName
            .iter()
            .position(|&c| c == 0)
            .unwrap_or(src_name.viewGdiDeviceName.len());
        let len_b = device_name
            .iter()
            .position(|&c| c == 0)
            .unwrap_or(device_name.len());
        if src_name.viewGdiDeviceName[..len_a] == device_name[..len_b] {
            let mut level = DISPLAYCONFIG_SDR_WHITE_LEVEL::default();
            level.header.r#type = DISPLAYCONFIG_DEVICE_INFO_GET_SDR_WHITE_LEVEL;
            level.header.size = std::mem::size_of::<DISPLAYCONFIG_SDR_WHITE_LEVEL>() as u32;
            level.header.adapterId = path.targetInfo.adapterId;
            level.header.id = path.targetInfo.id;
            // SAFETY: header size and type initialized properly.
            if unsafe { DisplayConfigGetDeviceInfo(&mut level.header) } == 0
                && level.SDRWhiteLevel > 0
            {
                return (level.SDRWhiteLevel as f32 * 80.0) / 1000.0;
            }
        }
    }
    80.0
}

fn query_monitor_hdr(monitor: HMONITOR) -> (bool, f32) {
    // SAFETY: CreateDXGIFactory1 and enumeration use standard COM interfaces.
    unsafe {
        let Ok(factory) = CreateDXGIFactory1::<IDXGIFactory1>() else {
            return (false, 80.0);
        };
        let mut ai = 0u32;
        while let Ok(adapter) = factory.EnumAdapters1(ai) {
            ai += 1;
            let mut oi = 0u32;
            while let Ok(output) = adapter.EnumOutputs(oi) {
                oi += 1;
                if let Ok(out6) = output.cast::<IDXGIOutput6>() {
                    if let Ok(desc1) = out6.GetDesc1() {
                        if desc1.Monitor == monitor {
                            let is_hdr =
                                desc1.ColorSpace == DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020;
                            let mut mi = MONITORINFOEXW::default();
                            mi.monitorInfo.cbSize = std::mem::size_of::<MONITORINFOEXW>() as u32;
                            let nits = if is_hdr
                                && GetMonitorInfoW(monitor, &mut mi.monitorInfo as *mut MONITORINFO)
                                    .as_bool()
                            {
                                query_sdr_white_level(&mi.szDevice)
                            } else {
                                80.0
                            };
                            return (is_hdr, nits);
                        }
                    }
                }
            }
        }
    }
    (false, 80.0)
}

fn ensure_staging_texture(
    device: &ID3D11Device,
    staging: &mut Option<ID3D11Texture2D>,
    w: u32,
    h: u32,
    fmt: DXGI_FORMAT,
) -> Result<ID3D11Texture2D, String> {
    if let Some(existing) = staging.as_ref() {
        let mut desc = D3D11_TEXTURE2D_DESC::default();
        // SAFETY: valid D3D11 texture.
        unsafe { existing.GetDesc(&mut desc) };
        if desc.Width == w && desc.Height == h && desc.Format == fmt {
            return Ok(existing.clone());
        }
    }
    let desc = D3D11_TEXTURE2D_DESC {
        Width: w,
        Height: h,
        MipLevels: 1,
        ArraySize: 1,
        Format: fmt,
        SampleDesc: DXGI_SAMPLE_DESC {
            Count: 1,
            Quality: 0,
        },
        Usage: D3D11_USAGE_STAGING,
        BindFlags: 0,
        CPUAccessFlags: D3D11_CPU_ACCESS_READ.0 as u32,
        MiscFlags: 0,
    };
    let mut tex = None;
    // SAFETY: valid descriptor and output pointer.
    unsafe { device.CreateTexture2D(&desc, None, Some(&mut tex)) }
        .map_err(|e| format!("CreateTexture2D staging: {e}"))?;
    let tex = tex.ok_or_else(|| "CreateTexture2D returned None".to_string())?;
    *staging = Some(tex.clone());
    Ok(tex)
}

fn read_staging_to_bgra(
    ctx: &ID3D11DeviceContext,
    staging: &ID3D11Texture2D,
    w: usize,
    h: usize,
    fmt: DXGI_FORMAT,
    lut: &F16SrgbLut,
) -> Result<Vec<u8>, String> {
    let mut mapped = D3D11_MAPPED_SUBRESOURCE::default();
    // SAFETY: staging texture was created with D3D11_USAGE_STAGING | D3D11_CPU_ACCESS_READ.
    unsafe { ctx.Map(staging, 0, D3D11_MAP_READ, 0, Some(&mut mapped)) }
        .map_err(|e| format!("D3D11 Map: {e}"))?;

    let pitch = mapped.RowPitch as usize;
    let mut bgra = vec![0u8; w * h * 4];

    if fmt == DXGI_FORMAT_R16G16B16A16_FLOAT {
        // RGBA16F linear (HDR scRGB or Win11 ACM GS_CS_SRGB_16F) -> BGRA8 sRGB via LUT.
        for row in 0..h {
            // SAFETY: pitch >= w * 8 for R16G16B16A16_FLOAT staging texture.
            let src_row = unsafe {
                std::slice::from_raw_parts(
                    (mapped.pData as *const u8).add(row * pitch) as *const u16,
                    w * 4,
                )
            };
            let dst_row = &mut bgra[row * w * 4..(row + 1) * w * 4];
            for x in 0..w {
                let r = lut.map(src_row[x * 4]);
                let g = lut.map(src_row[x * 4 + 1]);
                let b = lut.map(src_row[x * 4 + 2]);
                dst_row[x * 4] = b;
                dst_row[x * 4 + 1] = g;
                dst_row[x * 4 + 2] = r;
                dst_row[x * 4 + 3] = 255;
            }
        }
    } else if fmt == DXGI_FORMAT_B8G8R8A8_UNORM || fmt == DXGI_FORMAT_B8G8R8A8_UNORM_SRGB {
        for row in 0..h {
            // SAFETY: pitch >= w * 4 for BGRA8 staging texture.
            let src_row = unsafe {
                std::slice::from_raw_parts((mapped.pData as *const u8).add(row * pitch), w * 4)
            };
            let dst_row = &mut bgra[row * w * 4..(row + 1) * w * 4];
            dst_row.copy_from_slice(src_row);
            for px in dst_row.chunks_exact_mut(4) {
                px[3] = 255;
            }
        }
    } else {
        // SAFETY: unmap before returning error.
        unsafe { ctx.Unmap(staging, 0) };
        return Err(format!("unsupported captured DXGI format: {}", fmt.0));
    }

    // SAFETY: paired with Map above.
    unsafe { ctx.Unmap(staging, 0) };
    Ok(bgra)
}

/* ---------------- DXGI Desktop Duplication (OBS-style) ---------------- */

struct DxgiScreenCapture {
    monitor_raw: usize,
    device: ID3D11Device,
    ctx: ID3D11DeviceContext,
    dupl: IDXGIOutputDuplication,
    staging: Option<ID3D11Texture2D>,
    is_hdr: bool,
    sdr_white_nits: f32,
    lut: F16SrgbLut,
    fps: u32,
    start: Instant,
    lost: bool,

    info: String,
}

// SAFETY: DxgiScreenCapture is owned exclusively inside a Mutex.
unsafe impl Send for DxgiScreenCapture {}

impl DxgiScreenCapture {
    fn open(monitor_raw: usize, fps: u32) -> Result<Self, String> {
        let monitor = HMONITOR(monitor_raw as *mut c_void);
        let (is_hdr, sdr_white_nits) = query_monitor_hdr(monitor);

        // SAFETY: standard DXGI/D3D11 creation and DuplicateOutput1.
        unsafe {
            let factory: IDXGIFactory1 =
                CreateDXGIFactory1().map_err(|e| format!("CreateDXGIFactory1: {e}"))?;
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
                                return Err("旋转显示器需要使用 WGC".into());
                            }
                            found = Some((adapter.clone(), output));
                            break;
                        }
                    }
                }
                if found.is_some() {
                    break;
                }
            }
            let (adapter, output) = found.ok_or_else(|| "找不到对应的显示器输出".to_string())?;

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
            )
            .map_err(|e| format!("D3D11CreateDevice: {e}"))?;
            let device = device.ok_or_else(|| "D3D11 device is None".to_string())?;
            let ctx = ctx.ok_or_else(|| "D3D11 context is None".to_string())?;

            let prev_dpi = SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
            let formats = [DXGI_FORMAT_R16G16B16A16_FLOAT, DXGI_FORMAT_B8G8R8A8_UNORM];
            let dupl = output
                .cast::<IDXGIOutput5>()
                .and_then(|out| out.DuplicateOutput1(&device, 0, &formats))
                .or_else(|_| output.cast::<IDXGIOutput1>()?.DuplicateOutput(&device));
            if !prev_dpi.is_invalid() {
                let _ = SetThreadDpiAwarenessContext(prev_dpi);
            }
            let dupl = dupl.map_err(|e| format!("DuplicateOutput1: {e}"))?;

            let lut = F16SrgbLut::new(is_hdr, sdr_white_nits);
            let info = format!(
                "win-dxgi-dupl1 hdr={} sdr_white={:.0}nits",
                is_hdr, sdr_white_nits
            );
            Ok(Self {
                monitor_raw,
                device,
                ctx,
                dupl,
                staging: None,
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

    fn next_frame(&mut self, timeout_ms: u32) -> Result<Option<BGRAFrame>, String> {
        let mut frame_info = DXGI_OUTDUPL_FRAME_INFO::default();
        let mut resource: Option<IDXGIResource> = None;
        // SAFETY: valid out pointers; ReleaseFrame paired on success.
        let hr = unsafe {
            self.dupl
                .AcquireNextFrame(timeout_ms, &mut frame_info, &mut resource)
        };

        match hr {
            Ok(()) => {
                let read_res = (|| -> Result<(usize, usize, Vec<u8>, String), String> {
                    let res =
                        resource.ok_or_else(|| "AcquireNextFrame resource is None".to_string())?;
                    let tex: ID3D11Texture2D = res
                        .cast()
                        .map_err(|e| format!("cast ID3D11Texture2D: {e}"))?;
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
                    let bgra = read_staging_to_bgra(
                        &self.ctx,
                        &staging,
                        desc.Width as usize,
                        desc.Height as usize,
                        desc.Format,
                        &self.lut,
                    )?;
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
                    return Err(format!("ReleaseFrame: {err}"));
                }
                let (w, h, bgra, color_tag) = read_res?;
                self.info = color_tag.clone();

                Ok(Some(BGRAFrame {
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

            Err(e) => Err(format!("AcquireNextFrame: {e}")),
        }
    }
}

/* ---------------- WinRT Windows Graphics Capture (WGC) ---------------- */

struct WgcSharedState {
    latest: Option<(usize, usize, Vec<u8>, String)>,

    closed: bool,
    err: Option<String>,
}

struct WgcCapture {
    _item: GraphicsCaptureItem,
    pool: Direct3D11CaptureFramePool,
    session: GraphicsCaptureSession,
    state: Arc<(Mutex<WgcSharedState>, Condvar)>,
    window: bool,
    handle: usize,
    color: (bool, f32),
    color_checked: Instant,
    fps: u32,
    start: Instant,

    info: String,
}

// SAFETY: WgcCapture is accessed exclusively under Mutex; WinRT frame pool uses CreateFreeThreaded.
unsafe impl Send for WgcCapture {}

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
    fn open(is_window: bool, handle_raw: usize, fps: u32) -> Result<Self, String> {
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
                Some(&mut device),
                None,
                Some(&mut ctx),
            )
        }
        .map_err(|e| format!("WGC D3D11CreateDevice: {e}"))?;
        let device = device.ok_or_else(|| "WGC D3D11 device is None".to_string())?;
        let ctx = ctx.ok_or_else(|| "WGC D3D11 context is None".to_string())?;

        let dxgi_dev: IDXGIDevice = device
            .cast()
            .map_err(|e| format!("WGC cast IDXGIDevice: {e}"))?;
        // SAFETY: valid DXGI device.
        let inspectable: IInspectable = unsafe { CreateDirect3D11DeviceFromDXGIDevice(&dxgi_dev) }
            .map_err(|e| format!("CreateDirect3D11DeviceFromDXGIDevice: {e}"))?;
        let winrt_dev: IDirect3DDevice = inspectable
            .cast()
            .map_err(|e| format!("cast IDirect3DDevice: {e}"))?;

        let interop = factory::<GraphicsCaptureItem, IGraphicsCaptureItemInterop>()
            .map_err(|e| format!("IGraphicsCaptureItemInterop: {e}"))?;
        // SAFETY: valid HWND or HMONITOR passed to WinRT interop factory.
        let item: GraphicsCaptureItem = unsafe {
            if is_window {
                interop.CreateForWindow(HWND(handle_raw as *mut c_void))
            } else {
                interop.CreateForMonitor(HMONITOR(handle_raw as *mut c_void))
            }
        }
        .map_err(|e| format!("WGC CreateForWindow/Monitor: {e}"))?;

        let init_size = item
            .Size()
            .map_err(|e| format!("GraphicsCaptureItem::Size: {e}"))?;
        if init_size.Width <= 0 || init_size.Height <= 0 {
            return Err("目标窗口已最小化或不可见".to_string());
        }

        let pixel_fmt = if is_hdr {
            DirectXPixelFormat::R16G16B16A16Float
        } else {
            DirectXPixelFormat::B8G8R8A8UIntNormalized
        };
        let pool =
            Direct3D11CaptureFramePool::CreateFreeThreaded(&winrt_dev, pixel_fmt, 2, init_size)
                .map_err(|e| format!("Direct3D11CaptureFramePool::CreateFreeThreaded: {e}"))?;
        let session = pool
            .CreateCaptureSession(&item)
            .map_err(|e| format!("CreateCaptureSession: {e}"))?;
        let _ = session.SetIsBorderRequired(false);
        let _ = session.SetIsCursorCaptureEnabled(true);

        let state = Arc::new((
            Mutex::new(WgcSharedState {
                latest: None,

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
        let cb_lut = Arc::new(F16SrgbLut::new(is_hdr, sdr_white_nits));
        let cb_wgc = Arc::new(Mutex::new(SendWgcCtx {
            dev: device,
            ctx,
            winrt_dev,
            staging: None,
            size: init_size,
        }));

        pool.FrameArrived(
            &TypedEventHandler::<Direct3D11CaptureFramePool, IInspectable>::new(
                move |sender, _| {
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
                        Err(err) if err.code().is_ok() => return Ok(()),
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
                    unsafe { tex.GetDesc(&mut desc) };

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
                        let dev = wgc.dev.clone();
                        let cw = (content_size.Width as usize).min(desc.Width as usize);
                        let ch = (content_size.Height as usize).min(desc.Height as usize);
                        let result = ensure_staging_texture(
                            &dev,
                            &mut wgc.staging,
                            desc.Width,
                            desc.Height,
                            desc.Format,
                        )
                        .and_then(|staging| {
                            unsafe { wgc.ctx.CopyResource(&staging, &tex) };
                            read_staging_to_bgra(&wgc.ctx, &staging, cw, ch, desc.Format, &cb_lut)
                        });
                        if let Ok(mut g) = cb_state.0.lock() {
                            match result {
                                Ok(bgra) => {
                                    let tag = if desc.Format == DXGI_FORMAT_R16G16B16A16_FLOAT {
                                        format!("wgc-16f-hdr({sdr_white_nits:.0}nits)->srgb")
                                    } else {
                                        "wgc-bgra".to_string()
                                    };
                                    g.latest = Some((cw, ch, bgra, tag));
                                }
                                Err(err) => g.err = Some(err),
                            }
                            cb_state.1.notify_one();
                        }
                    }
                    let _ = frame.Close();
                    Ok(())
                },
            ),
        )
        .map_err(|e| format!("WGC FrameArrived: {e}"))?;

        let close_state = Arc::clone(&state);
        item.Closed(
            &TypedEventHandler::<GraphicsCaptureItem, IInspectable>::new(move |_, _| {
                if let Ok(mut g) = close_state.0.lock() {
                    g.closed = true;
                    g.latest = None;
                    close_state.1.notify_all();
                }
                Ok(())
            }),
        )
        .map_err(|e| format!("WGC Closed: {e}"))?;

        session
            .StartCapture()
            .map_err(|e| format!("WGC StartCapture: {e}"))?;

        let info = format!(
            "win-wgc {} hdr={} sdr_white={:.0}nits",
            if is_window { "window" } else { "monitor" },
            is_hdr,
            sdr_white_nits
        );
        Ok(Self {
            _item: item,
            pool,
            session,
            state,
            window: is_window,
            handle: handle_raw,
            color: (is_hdr, sdr_white_nits),
            color_checked: Instant::now(),
            fps,
            start: Instant::now(),
            info,
        })
    }

    fn next_frame(&mut self, timeout_ms: u32) -> Result<Option<BGRAFrame>, String> {
        if self.color_checked.elapsed() >= Duration::from_secs(1) {
            self.color_checked = Instant::now();
            if Self::color_info(self.window, self.handle) != self.color {
                let start = self.start;
                *self = Self::open(self.window, self.handle, self.fps)?;
                self.start = start;
            }
        }
        let (mu, cv) = &*self.state;
        let g = mu.lock().map_err(|_| "wgc lock poisoned")?;
        let (mut g, _) = cv
            .wait_timeout_while(g, Duration::from_millis(timeout_ms as u64), |g| {
                g.latest.is_none() && g.err.is_none() && !g.closed
            })
            .map_err(|_| "wgc condvar poisoned")?;
        if g.closed {
            return Err("共享窗口已关闭".to_string());
        }
        if let Some(ref e) = g.err {
            return Err(e.clone());
        }
        Ok(g.latest.take().map(|(w, h, data, color_info)| BGRAFrame {
            width: w as i64,
            height: h as i64,
            stride: (w * 4) as i64,
            data,
            pts_us: self.start.elapsed().as_micros() as i64,
            color_info,
        }))
    }
}

/* ---------------- Media Foundation Camera Capture ---------------- */

struct MfCameraCapture {
    reader: IMFSourceReader,
    width: usize,
    height: usize,
    start: Instant,
    info: String,
    stride: i32,
    _mf: MediaFoundation,
}

// The worker pins the whole capture session to the initializing OS thread.
unsafe impl Send for MfCameraCapture {}

struct MediaFoundation;
impl Drop for MediaFoundation {
    fn drop(&mut self) {
        unsafe {
            let _ = MFShutdown();
        }
    }
}

impl MfCameraCapture {
    fn open() -> Result<Self, String> {
        // SAFETY: standard Media Foundation webcam initialization.
        unsafe {
            MFStartup(MF_VERSION, MFSTARTUP_LITE).map_err(|e| format!("MFStartup: {e}"))?;
            let mf = MediaFoundation;

            let mut attr: Option<IMFAttributes> = None;
            MFCreateAttributes(&mut attr, 1).map_err(|e| format!("MFCreateAttributes: {e}"))?;
            let attr = attr.ok_or_else(|| "MFCreateAttributes returned None".to_string())?;
            attr.SetGUID(
                &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE,
                &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_GUID,
            )
            .map_err(|e| format!("SetGUID vidcap: {e}"))?;

            let mut devices = std::ptr::null_mut();
            let mut count = 0u32;
            MFEnumDeviceSources(&attr, &mut devices, &mut count)
                .map_err(|e| format!("MFEnumDeviceSources: {e}"))?;
            if devices.is_null() {
                return Err("未找到可用的摄像头设备".to_string());
            }
            let slice = std::slice::from_raw_parts_mut(devices, count as usize);
            let activate = slice.first_mut().and_then(Option::take);
            // Release every other activation object before freeing the COM-owned array.
            std::ptr::drop_in_place(slice);
            CoTaskMemFree(Some(devices.cast()));
            let activate = activate.ok_or_else(|| "未找到可用的摄像头设备".to_string())?;

            let source: IMFMediaSource = activate
                .ActivateObject()
                .map_err(|e| format!("ActivateObject camera: {e}"))?;

            let mut reader_attr: Option<IMFAttributes> = None;
            MFCreateAttributes(&mut reader_attr, 1)
                .map_err(|e| format!("MFCreateAttributes reader: {e}"))?;
            let reader_attr = reader_attr.ok_or_else(|| "reader attr None".to_string())?;
            reader_attr
                .SetUINT32(&MF_SOURCE_READER_ENABLE_VIDEO_PROCESSING, 1)
                .map_err(|e| format!("MF enable video processing: {e}"))?;

            let reader = MFCreateSourceReaderFromMediaSource(&source, &reader_attr)
                .map_err(|e| format!("MFCreateSourceReaderFromMediaSource: {e}"))?;

            let mt = MFCreateMediaType().map_err(|e| format!("MFCreateMediaType: {e}"))?;
            mt.SetGUID(&MF_MT_MAJOR_TYPE, &MFMediaType_Video)
                .map_err(|e| format!("SetGUID major: {e}"))?;
            mt.SetGUID(&MF_MT_SUBTYPE, &MFVideoFormat_RGB32)
                .map_err(|e| format!("SetGUID RGB32: {e}"))?;
            reader
                .SetCurrentMediaType(MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32, None, &mt)
                .map_err(|e| format!("SetCurrentMediaType RGB32: {e}"))?;

            let actual = reader
                .GetCurrentMediaType(MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32)
                .map_err(|e| format!("GetCurrentMediaType: {e}"))?;
            let packed = actual
                .GetUINT64(&MF_MT_FRAME_SIZE)
                .map_err(|e| format!("GetUINT64 frame size: {e}"))?;
            let width = (packed >> 32) as usize;
            let height = (packed & 0xffff_ffff) as usize;
            if width == 0 || height == 0 || width > 16384 || height > 16384 {
                return Err(format!("摄像头尺寸无效: {width}x{height}"));
            }
            let stride = match actual.GetUINT32(&MF_MT_DEFAULT_STRIDE) {
                Ok(s) => s as i32,
                Err(_) => MFGetStrideForBitmapInfoHeader(MFVideoFormat_RGB32.data1, width as u32)
                    .map_err(|e| format!("MF RGB32 stride: {e}"))?,
            };
            Ok(Self {
                reader,
                width,
                height,
                start: Instant::now(),
                info: format!("win-mf-camera {}x{}", width, height),
                stride,
                _mf: mf,
            })
        }
    }

    fn next_frame(&mut self) -> Result<Option<BGRAFrame>, String> {
        let mut flags = 0u32;
        let mut sample = None;
        // SAFETY: ReadSample on initialized IMFSourceReader.
        unsafe {
            self.reader
                .ReadSample(
                    MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32,
                    0,
                    None,
                    Some(&mut flags),
                    None,
                    Some(&mut sample),
                )
                .map_err(|e| format!("MF ReadSample: {e}"))?;
            if flags
                & (MF_SOURCE_READERF_ENDOFSTREAM.0
                    | MF_SOURCE_READERF_ERROR.0
                    | MF_SOURCE_READERF_CURRENTMEDIATYPECHANGED.0) as u32
                != 0
            {
                return Err(format!("摄像头已断开或格式发生变化 (flags={flags:#x})"));
            }
            let Some(sample) = sample else {
                return Ok(None);
            };
            let buf = sample
                .ConvertToContiguousBuffer()
                .map_err(|e| format!("ConvertToContiguousBuffer: {e}"))?;
            let mut ptr = std::ptr::null_mut();
            let mut cur_len = 0u32;
            buf.Lock(&mut ptr, None, Some(&mut cur_len))
                .map_err(|e| format!("IMFMediaBuffer::Lock: {e}"))?;
            let row_bytes = self.width * 4;
            let stride = self.stride.unsigned_abs() as usize;
            let valid = !ptr.is_null()
                && stride >= row_bytes
                && self.height > 0
                && stride * (self.height - 1) + row_bytes <= cur_len as usize;
            if !valid {
                let _ = buf.Unlock();
                return Err("摄像头缓冲区与格式不匹配".to_string());
            }
            let mut data = Vec::with_capacity(row_bytes * self.height);
            for y in 0..self.height {
                let row = if self.stride < 0 {
                    self.height - y - 1
                } else {
                    y
                };
                data.extend_from_slice(std::slice::from_raw_parts(
                    ptr.add(row * stride),
                    row_bytes,
                ));
            }
            let _ = buf.Unlock();
            Ok(Some(BGRAFrame {
                width: self.width as i64,
                height: self.height as i64,
                stride: row_bytes as i64,
                data,
                pts_us: self.start.elapsed().as_micros() as i64,
                color_info: self.info.clone(),
            }))
        }
    }
}

/* ---------------- Unified Windows Capture Wrapper ---------------- */

enum WinBackend {
    Dxgi(DxgiScreenCapture),
    Wgc(WgcCapture),
    Camera(MfCameraCapture),
}

struct Apartment;
impl Drop for Apartment {
    fn drop(&mut self) {
        unsafe { RoUninitialize() };
    }
}

pub struct NativeCapture {
    max_height: i64,
    inner: Mutex<Option<WinBackend>>,
    info: String,
    // Drop after the COM objects, including on failed opens.
    _apartment: Apartment,
}

pub fn open_capture(cfg: CaptureConfig) -> Result<NativeCapture, Error> {
    unsafe { RoInitialize(RO_INIT_MULTITHREADED) }
        .map_err(|e| Error::other(format!("RoInitialize: {e}")))?;
    let apartment = Apartment;
    let fps = cfg.fps.max(1) as u32;
    let backend = match cfg.kind.as_str() {
        "screen" => {
            let hmon: usize = cfg.target.parse().unwrap_or(0);
            match DxgiScreenCapture::open(hmon, fps) {
                Ok(dxgi) => WinBackend::Dxgi(dxgi),
                Err(dxgi_err) => WinBackend::Wgc(
                    WgcCapture::open(false, hmon, fps)
                        .map_err(|err| Error::other(format!("DXGI: {dxgi_err}, WGC: {err}")))?,
                ),
            }
        }
        "window" => {
            let hwnd: usize = cfg
                .target
                .parse()
                .map_err(|_| Error::other("invalid HWND"))?;
            WinBackend::Wgc(WgcCapture::open(true, hwnd, fps).map_err(Error::other)?)
        }
        "camera" => WinBackend::Camera(MfCameraCapture::open().map_err(Error::other)?),
        other => return Err(Error::other(format!("不支持的 Windows 采集类型: {other}"))),
    };
    let info = match &backend {
        WinBackend::Dxgi(d) => d.info.clone(),
        WinBackend::Wgc(w) => w.info.clone(),
        WinBackend::Camera(c) => c.info.clone(),
    };
    Ok(NativeCapture {
        inner: Mutex::new(Some(backend)),
        _apartment: apartment,
        max_height: cfg.max_height,
        info,
    })
}

impl VideoCapture for NativeCapture {
    fn close(&self) -> Result<(), Error> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| Error::other("capture lock poisoned"))?;
        *g = None;
        Ok(())
    }

    fn next_frame(&self, timeout_ms: i64) -> Result<Option<CapturedFrame>, Error> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| Error::other("capture lock poisoned"))?;
        let Some(backend) = g.as_mut() else {
            return Err(Error::other("capture closed"));
        };
        let frame = match backend {
            WinBackend::Dxgi(d) => d.next_frame(timeout_ms.max(1) as u32),
            WinBackend::Wgc(w) => w.next_frame(timeout_ms.max(1) as u32),
            WinBackend::Camera(c) => c.next_frame(),
        }
        .map_err(Error::other)?;
        if let WinBackend::Dxgi(d) = backend {
            if d.lost {
                let (monitor, fps, start) = (d.monitor_raw, d.fps, d.start);
                *g = None;
                let mut last_error = String::new();
                for delay in [50, 150, 400] {
                    std::thread::sleep(Duration::from_millis(delay));
                    match DxgiScreenCapture::open(monitor, fps) {
                        Ok(mut next) => {
                            next.start = start;
                            *g = Some(WinBackend::Dxgi(next));
                            break;
                        }
                        Err(e) => last_error = e,
                    }
                }
                if g.is_none() {
                    let mut next = WgcCapture::open(false, monitor, fps).map_err(|e| {
                        Error::other(format!("DXGI recovery: {last_error}, WGC: {e}"))
                    })?;
                    next.start = start;
                    *g = Some(WinBackend::Wgc(next));
                }
            }
        }
        let Some(f) = frame else {
            return Ok(None);
        };
        let mut image = crate::ffmpeg::convert_bgra_to_i420(
            f.width,
            f.height,
            f.stride,
            &f.data,
            self.max_height,
        )?;
        image.pts_us = f.pts_us;
        Ok(Some(CapturedFrame {
            source_width: f.width,
            source_height: f.height,
            image,
            color_info: f.color_info,
        }))
    }

    fn backend_info(&self) -> Result<String, Error> {
        Ok(self.info.clone())
    }
}
