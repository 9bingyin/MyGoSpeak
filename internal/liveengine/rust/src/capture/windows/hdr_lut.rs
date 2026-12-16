use windows::Win32::Devices::Display::{
    DISPLAYCONFIG_DEVICE_INFO_GET_SDR_WHITE_LEVEL, DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME,
    DISPLAYCONFIG_MODE_INFO, DISPLAYCONFIG_PATH_INFO, DISPLAYCONFIG_SDR_WHITE_LEVEL,
    DISPLAYCONFIG_SOURCE_DEVICE_NAME, DisplayConfigGetDeviceInfo, GetDisplayConfigBufferSizes,
    QDC_ONLY_ACTIVE_PATHS, QueryDisplayConfig,
};
use windows::Win32::Foundation::{ERROR_INSUFFICIENT_BUFFER, ERROR_SUCCESS};
use windows::Win32::Graphics::Direct3D11::{
    D3D11_CPU_ACCESS_READ, D3D11_MAP_READ, D3D11_MAPPED_SUBRESOURCE, D3D11_TEXTURE2D_DESC,
    D3D11_USAGE_STAGING, ID3D11Device, ID3D11DeviceContext, ID3D11Texture2D,
};
use windows::Win32::Graphics::Dxgi::Common::{
    DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020, DXGI_FORMAT, DXGI_FORMAT_B8G8R8A8_UNORM,
    DXGI_FORMAT_B8G8R8A8_UNORM_SRGB, DXGI_FORMAT_R16G16B16A16_FLOAT, DXGI_SAMPLE_DESC,
};
use windows::Win32::Graphics::Dxgi::{CreateDXGIFactory1, IDXGIFactory1, IDXGIOutput6};
use windows::Win32::Graphics::Gdi::{GetMonitorInfoW, HMONITOR, MONITORINFOEXW};
use windows_core::Interface;

use crate::error::LiveError;

/// Converts IEEE-754 half-precision float bits to f32.
fn f16_to_f32(bits: u16) -> f32 {
    let sign = u32::from((bits >> 15) & 1);
    let exp = u32::from((bits >> 10) & 0x1f);
    let mant = u32::from(bits & 0x3ff);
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
    let encoded = if c <= 0.003_130_8 {
        c * 12.92
    } else {
        1.055 * c.powf(1.0 / 2.4) - 0.055
    };
    (encoded * 255.0 + 0.5).clamp(0.0, 255.0) as u8
}

/// Precomputed 65536-entry f16 -> sRGB u8 lookup table for ACM (linear 16F) and HDR (scRGB).
pub(super) struct F16SrgbLut {
    table: Box<[u8]>,
}

impl F16SrgbLut {
    pub(super) fn new(is_hdr: bool, sdr_white_nits: f32) -> Self {
        let mut table = vec![0u8; 65536].into_boxed_slice();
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

pub(super) fn query_sdr_white_level(device_name: &[u16]) -> f32 {
    let mut n_path = 0u32;
    let mut n_mode = 0u32;
    let mut paths = Vec::<DISPLAYCONFIG_PATH_INFO>::new();
    let mut modes = Vec::<DISPLAYCONFIG_MODE_INFO>::new();
    for _ in 0..8 {
        // SAFETY: Win32 display config query with valid out pointers.
        let r = unsafe {
            GetDisplayConfigBufferSizes(QDC_ONLY_ACTIVE_PATHS, &raw mut n_path, &raw mut n_mode)
        };
        if r != ERROR_SUCCESS {
            return 80.0;
        }
        paths.resize(n_path as usize, DISPLAYCONFIG_PATH_INFO::default());
        modes.resize(n_mode as usize, DISPLAYCONFIG_MODE_INFO::default());
        // SAFETY: buffers sized according to GetDisplayConfigBufferSizes.
        let r2 = unsafe {
            QueryDisplayConfig(
                QDC_ONLY_ACTIVE_PATHS,
                &raw mut n_path,
                paths.as_mut_ptr(),
                &raw mut n_mode,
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
        src_name.header.size = size_of::<DISPLAYCONFIG_SOURCE_DEVICE_NAME>() as u32;
        src_name.header.adapterId = path.sourceInfo.adapterId;
        src_name.header.id = path.sourceInfo.id;
        // SAFETY: header size and type initialized properly.
        if unsafe { DisplayConfigGetDeviceInfo(&raw mut src_name.header) } != 0 {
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
            level.header.size = size_of::<DISPLAYCONFIG_SDR_WHITE_LEVEL>() as u32;
            level.header.adapterId = path.targetInfo.adapterId;
            level.header.id = path.targetInfo.id;
            // SAFETY: header size and type initialized properly.
            if unsafe { DisplayConfigGetDeviceInfo(&raw mut level.header) } == 0
                && level.SDRWhiteLevel > 0
            {
                return (level.SDRWhiteLevel as f32 * 80.0) / 1000.0;
            }
        }
    }
    80.0
}

pub(super) fn query_monitor_hdr(monitor: HMONITOR) -> (bool, f32) {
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
                            mi.monitorInfo.cbSize = size_of::<MONITORINFOEXW>() as u32;
                            let nits = if is_hdr
                                && GetMonitorInfoW(monitor, &raw mut mi.monitorInfo).as_bool()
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

pub(super) fn ensure_staging_texture(
    device: &ID3D11Device,
    staging: &mut Option<ID3D11Texture2D>,
    w: u32,
    h: u32,
    fmt: DXGI_FORMAT,
) -> Result<ID3D11Texture2D, LiveError> {
    if let Some(existing) = staging.as_ref() {
        let mut desc = D3D11_TEXTURE2D_DESC::default();
        // SAFETY: valid D3D11 texture.
        unsafe { existing.GetDesc(&raw mut desc) };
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
    unsafe { device.CreateTexture2D(&raw const desc, None, Some(&raw mut tex)) }?;
    let tex = tex.ok_or(LiveError::Invalid("CreateTexture2D returned None"))?;
    *staging = Some(tex.clone());
    Ok(tex)
}

pub(super) fn read_staging_to_bgra(
    ctx: &ID3D11DeviceContext,
    staging: &ID3D11Texture2D,
    width: usize,
    height: usize,
    fmt: DXGI_FORMAT,
    lut: &F16SrgbLut,
    bgra: &mut Vec<u8>,
) -> Result<(), LiveError> {
    let mut mapped = D3D11_MAPPED_SUBRESOURCE::default();
    // SAFETY: staging texture was created with D3D11_USAGE_STAGING | D3D11_CPU_ACCESS_READ.
    unsafe { ctx.Map(staging, 0, D3D11_MAP_READ, 0, Some(&raw mut mapped)) }?;

    let pitch = mapped.RowPitch as usize;
    let total = width * height * 4;
    if bgra.len() != total {
        bgra.resize(total, 0);
    }

    if fmt == DXGI_FORMAT_R16G16B16A16_FLOAT {
        // RGBA16F linear (HDR scRGB or Win11 ACM GS_CS_SRGB_16F) -> BGRA8 sRGB via LUT.
        for row in 0..height {
            // SAFETY: pitch >= width * 8 for R16G16B16A16_FLOAT staging texture.
            let src_row = unsafe {
                std::slice::from_raw_parts(mapped.pData.cast::<u8>().add(row * pitch), width * 8)
            };
            let dst_row = &mut bgra[row * width * 4..(row + 1) * width * 4];
            for (src_px, dst_px) in src_row
                .as_chunks::<8>()
                .0
                .iter()
                .zip(dst_row.as_chunks_mut::<4>().0.iter_mut())
            {
                let r = lut.map(u16::from_ne_bytes([src_px[0], src_px[1]]));
                let g = lut.map(u16::from_ne_bytes([src_px[2], src_px[3]]));
                let b = lut.map(u16::from_ne_bytes([src_px[4], src_px[5]]));
                *dst_px = [b, g, r, 255];
            }
        }
    } else if fmt == DXGI_FORMAT_B8G8R8A8_UNORM || fmt == DXGI_FORMAT_B8G8R8A8_UNORM_SRGB {
        let row_bytes = width * 4;
        if pitch == row_bytes {
            // SAFETY: pitch == width * 4 and mapped covers height rows.
            let src = unsafe { std::slice::from_raw_parts(mapped.pData.cast::<u8>(), total) };
            bgra.copy_from_slice(src);
        } else {
            for row in 0..height {
                // SAFETY: pitch >= width * 4 for BGRA8 staging texture.
                let src_row = unsafe {
                    std::slice::from_raw_parts(
                        mapped.pData.cast::<u8>().add(row * pitch),
                        row_bytes,
                    )
                };
                bgra[row * row_bytes..(row + 1) * row_bytes].copy_from_slice(src_row);
            }
        }
    } else {
        // SAFETY: unmap before returning error.
        unsafe { ctx.Unmap(staging, 0) };
        return Err(LiveError::Backend(format!(
            "unsupported captured DXGI format: {}",
            fmt.0
        )));
    }

    // SAFETY: paired with Map above.
    unsafe { ctx.Unmap(staging, 0) };
    Ok(())
}

#[cfg(test)]
mod lut_tests {
    use super::*;

    #[test]
    fn f16_subnormals_follow_ieee_exponents() {
        assert_eq!(f16_to_f32(0x0001), 2.0_f32.powi(-24));
        assert_eq!(f16_to_f32(0x03ff), 1023.0 * 2.0_f32.powi(-24));
        assert_eq!(f16_to_f32(0x0400), 2.0_f32.powi(-14));
    }

    #[test]
    fn lut_maps_linear_midpoint_and_handles_special_values() {
        let lut = F16SrgbLut::new(false, 80.0);
        assert_eq!(lut.map(0x3800), 188); // 0.5 linear
        assert_eq!(lut.map(0x3c00), 255); // 1.0 linear
        for bits in [0x0000, 0x03ff, 0x8000, 0xbc00, 0x7c00, 0x7e00] {
            assert_eq!(lut.map(bits), 0, "half bits {bits:#06x}");
        }
    }

    #[test]
    fn hdr_lut_applies_sdr_white_scaling_and_compresses_highlights() {
        let lut = F16SrgbLut::new(true, 160.0);
        assert_eq!(lut.map(0x3c00), 188); // Scales 1.0 linear to 0.5.
        let highlight = lut.map(0x4000);
        assert!(highlight > 188 && highlight < 255);
        assert!(lut.map(0x4400) > highlight);
    }
}
