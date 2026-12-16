use std::ffi::{CStr, c_void};
use std::ptr;
use std::sync::{
    Arc, OnceLock,
    atomic::{AtomicBool, AtomicI64, Ordering},
};

use windows::Win32::Graphics::Direct3D::{D3D_PRIMITIVE_TOPOLOGY_TRIANGLELIST, ID3DBlob};
use windows::Win32::Graphics::Direct3D11::{
    D3D11_BIND_CONSTANT_BUFFER, D3D11_BIND_RENDER_TARGET, D3D11_BIND_SHADER_RESOURCE,
    D3D11_BUFFER_DESC, D3D11_CPU_ACCESS_WRITE, D3D11_FORMAT_SUPPORT_RENDER_TARGET,
    D3D11_MAP_WRITE_DISCARD, D3D11_MAPPED_SUBRESOURCE, D3D11_RENDER_TARGET_VIEW_DESC,
    D3D11_RTV_DIMENSION_TEXTURE2D, D3D11_TEX2D_RTV, D3D11_TEXTURE2D_DESC, D3D11_USAGE_DEFAULT,
    D3D11_USAGE_DYNAMIC, D3D11_VIEWPORT, ID3D11Buffer, ID3D11Device, ID3D11DeviceContext,
    ID3D11Multithread, ID3D11PixelShader, ID3D11RenderTargetView, ID3D11ShaderResourceView,
    ID3D11Texture2D, ID3D11VertexShader,
};
use windows::Win32::Graphics::Dxgi::Common::{
    DXGI_FORMAT, DXGI_FORMAT_B8G8R8A8_UNORM, DXGI_FORMAT_B8G8R8A8_UNORM_SRGB, DXGI_FORMAT_NV12,
    DXGI_FORMAT_R8_UNORM, DXGI_FORMAT_R8G8_UNORM, DXGI_FORMAT_R8G8B8A8_UNORM,
    DXGI_FORMAT_R16G16B16A16_FLOAT, DXGI_SAMPLE_DESC,
};
use windows::Win32::System::LibraryLoader::{
    GetProcAddress, LOAD_LIBRARY_SEARCH_SYSTEM32, LoadLibraryExW,
};
use windows_core::{HRESULT, Interface, Owned, PCSTR, w};

use crate::{error::LiveError, gpu::GpuFrame};

const NV12_POOL_SIZE: usize = 8;

// Separable Lanczos-3 for downscaling, edge padding at native size, BT.709 limited-range NV12.
const GPU_NV12_HLSL: &str = r"
Texture2D<float4> srcTex : register(t0);

cbuffer Params : register(b0) {
    uint src_w;
    uint src_h;
    uint scale_w;
    uint scale_h;
    float hdr_scale;
    uint is_hdr;
    uint is_16f;
    uint is_downscale;
};

float4 vs_fullscreen(uint vid : SV_VertexID) : SV_Position {
    float2 pos = float2((vid == 1) ? 3.0 : -1.0, (vid == 2) ? -3.0 : 1.0);
    return float4(pos, 0.0, 1.0);
}

float3 to_srgb(float3 c) {
    c = saturate(c);
    return (c <= 0.0031308) ? (c * 12.92) : (1.055 * pow(max(c, 0.0), 1.0 / 2.4) - 0.055);
}

float3 fetch_srgb(int2 p) {
    int2 clamped = clamp(p, int2(0, 0), int2(int(src_w) - 1, int(src_h) - 1));
    float3 c = srcTex.Load(int3(clamped, 0)).rgb;
    if (is_16f != 0u) {
        c = max(c, 0.0) * hdr_scale;
        if (is_hdr != 0u) {
            c = (c > 0.85) ? (1.0 - 0.15 / (1.0 + (c - 0.85) / 0.15)) : c;
        }
        c = to_srgb(c);
    }
    return saturate(c);
}

float lanczos3(float x) {
    float ax = abs(x);
    if (ax < 1e-5) {
        return 1.0;
    }
    if (ax >= 3.0) {
        return 0.0;
    }
    float px = 3.14159265359 * ax;
    float px3 = px * (1.0 / 3.0);
    return (sin(px) / px) * (sin(px3) / px3);
}

// Pass 0 (downscale only): horizontal Lanczos-3 + HDR->sRGB into scale_w x src_h RGBA8.
float4 ps_horiz(float4 pos : SV_Position) : SV_Target {
    uint2 p = uint2(pos.xy);
    float inv_x = float(src_w) / float(scale_w);
    float filter_scale = max(1.0, inv_x * 0.80);
    float center = (float(p.x) + 0.5) * inv_x - 0.5;
    int radius = min(int(ceil(3.0 * filter_scale)), 16);
    int base = int(floor(center));
    int y = min(int(p.y), int(src_h) - 1);

    float3 sum = 0.0;
    float wsum = 0.0;
    float3 lo = 1.0, hi = 0.0;
    [loop] for (int x = base - radius; x <= base + radius; x++) {
        float w = lanczos3((float(x) - center) / filter_scale);
        if (w != 0.0) {
            float3 c = fetch_srgb(int2(x, y));
            if (abs(float(x) - center) <= max(1.0, 0.5 * inv_x)) {
                lo = min(lo, c);
                hi = max(hi, c);
            }
            sum += c * w;
            wsum += w;
        }
    }
    float3 rgb = (abs(wsum) > 1e-6) ? saturate(sum / wsum) : fetch_srgb(int2(base, y));
    // Include the pixel footprint so thin lines survive reductions beyond 2:1.
    return float4(clamp(rgb, lo - 0.03, hi + 0.03), 1.0);
}

// Pass 1: vertical Lanczos-3 from horiz_temp (when downscaling) or 1:1 native fetch -> Y plane.
float4 ps_luma(float4 pos : SV_Position) : SV_Target {
    uint2 p = uint2(pos.xy);
    float3 rgb;
    if (is_downscale == 0u) {
        rgb = fetch_srgb(int2(min(p.x, src_w - 1u), min(p.y, src_h - 1u)));
    } else {
        float inv_y = float(src_h) / float(scale_h);
        float filter_scale = max(1.0, inv_y * 0.80);
        float center = (float(p.y) + 0.5) * inv_y - 0.5;
        int radius = min(int(ceil(3.0 * filter_scale)), 16);
        int base = int(floor(center));
        int x = min(int(p.x), int(scale_w) - 1);
        int max_y = int(src_h) - 1;

        float3 sum = 0.0;
        float wsum = 0.0;
        float3 lo = 1.0, hi = 0.0;
        [loop] for (int y = base - radius; y <= base + radius; y++) {
            float w = lanczos3((float(y) - center) / filter_scale);
            if (w != 0.0) {
                int cy = clamp(y, 0, max_y);
                float3 c = srcTex.Load(int3(x, cy, 0)).rgb;
                if (abs(float(y) - center) <= max(1.0, 0.5 * inv_y)) {
                    lo = min(lo, c);
                    hi = max(hi, c);
                }
                sum += c * w;
                wsum += w;
            }
        }
        rgb = (abs(wsum) > 1e-6)
            ? saturate(sum / wsum)
            : srcTex.Load(int3(x, clamp(base, 0, max_y), 0)).rgb;
        rgb = clamp(rgb, lo - 0.03, hi + 0.03);
    }
    float y = dot(rgb, float3(0.2126, 0.7152, 0.0722));
    return float4((16.0 + 219.0 * y) / 255.0, 0.0, 0.0, 1.0);
}

// Pass 2: vertically area-average the horizontal pass for 4:2:0 chroma.
float4 ps_chroma(float4 pos : SV_Position) : SV_Target {
    uint2 cp = uint2(pos.xy);
    float3 rgb;
    if (is_downscale == 0u) {
        int x0 = int(min(cp.x * 2u, src_w - 1u));
        int x1 = int(min(cp.x * 2u + 1u, src_w - 1u));
        int y0 = int(min(cp.y * 2u, src_h - 1u));
        int y1 = int(min(cp.y * 2u + 1u, src_h - 1u));
        rgb = 0.25 * (
            fetch_srgb(int2(x0, y0)) +
            fetch_srgb(int2(x1, y0)) +
            fetch_srgb(int2(x0, y1)) +
            fetch_srgb(int2(x1, y1))
        );
    } else {
        float inv_y = float(src_h) / float(scale_h);
        float s_min = float(cp.y * 2u) * inv_y;
        float s_max = float(cp.y * 2u + 2u) * inv_y;
        int y0 = int(floor(s_min));
        int y1 = int(ceil(s_max));
        int x0 = int(min(cp.x * 2u, scale_w - 1u));
        int x1 = int(min(cp.x * 2u + 1u, scale_w - 1u));
        int max_y = int(src_h) - 1;

        float3 sum = 0.0;
        float wsum = 0.0;
        [loop] for (int y = y0; y < y1; y++) {
            float wy = max(0.0, min(float(y + 1), s_max) - max(float(y), s_min));
            int cy = clamp(y, 0, max_y);
            float3 pair = 0.5 * (
                srcTex.Load(int3(x0, cy, 0)).rgb +
                srcTex.Load(int3(x1, cy, 0)).rgb
            );
            sum += pair * wy;
            wsum += wy;
        }
        rgb = (wsum > 1e-6)
            ? (sum / wsum)
            : 0.5 * (
                srcTex.Load(int3(x0, clamp(y0, 0, max_y), 0)).rgb +
                srcTex.Load(int3(x1, clamp(y0, 0, max_y), 0)).rgb
            );
    }
    float y = dot(rgb, float3(0.2126, 0.7152, 0.0722));
    float cb = (128.0 + 224.0 * ((rgb.b - y) / 1.8556)) / 255.0;
    float cr = (128.0 + 224.0 * ((rgb.r - y) / 1.5748)) / 255.0;
    return float4(saturate(cb), saturate(cr), 0.0, 1.0);
}
";

#[repr(C)]
struct ShaderParams {
    src_w: u32,
    src_h: u32,
    scale_w: u32,
    scale_h: u32,
    hdr_scale: f32,
    is_hdr: u32,
    is_16f: u32,
    is_downscale: u32,
}

type D3DCompileFn = unsafe extern "system" fn(
    p_src_data: *const c_void,
    src_data_size: usize,
    p_source_name: PCSTR,
    p_defines: *const c_void,
    p_include: *const c_void,
    p_entrypoint: PCSTR,
    p_target: PCSTR,
    flags1: u32,
    flags2: u32,
    pp_code: *mut *mut c_void,
    pp_error_msgs: *mut *mut c_void,
) -> HRESULT;

fn compile_shaders() -> Result<[Vec<u8>; 4], LiveError> {
    // SAFETY: the system module stays loaded until all compiled blobs are copied and released.
    let module = unsafe {
        Owned::new(LoadLibraryExW(
            w!("d3dcompiler_47.dll"),
            None,
            LOAD_LIBRARY_SEARCH_SYSTEM32,
        )?)
    };
    // SAFETY: D3DCompileFn matches the system D3DCompile ABI.
    let compile_fn: D3DCompileFn = unsafe {
        let proc = GetProcAddress(*module, PCSTR(c"D3DCompile".as_ptr().cast())).ok_or(
            LiveError::Invalid("D3DCompile not found in d3dcompiler_47.dll"),
        )?;
        std::mem::transmute(proc)
    };
    Ok([
        compile_hlsl(compile_fn, c"vs_fullscreen", c"vs_5_0")?,
        compile_hlsl(compile_fn, c"ps_horiz", c"ps_5_0")?,
        compile_hlsl(compile_fn, c"ps_luma", c"ps_5_0")?,
        compile_hlsl(compile_fn, c"ps_chroma", c"ps_5_0")?,
    ])
}

fn compile_hlsl(
    compile_fn: D3DCompileFn,
    entry: &CStr,
    target: &CStr,
) -> Result<Vec<u8>, LiveError> {
    let mut code_raw: *mut c_void = ptr::null_mut();
    let mut err_raw: *mut c_void = ptr::null_mut();
    // D3DCOMPILE_OPTIMIZATION_LEVEL3 = 1 << 15
    const OPT_L3: u32 = 1 << 15;
    // SAFETY: valid HLSL source, NUL-terminated entry/target, and out pointers.
    let hr = unsafe {
        compile_fn(
            GPU_NV12_HLSL.as_ptr().cast(),
            GPU_NV12_HLSL.len(),
            PCSTR(c"gpu_nv12.hlsl".as_ptr().cast()),
            ptr::null(),
            ptr::null(),
            PCSTR(entry.as_ptr().cast()),
            PCSTR(target.as_ptr().cast()),
            OPT_L3,
            0,
            &raw mut code_raw,
            &raw mut err_raw,
        )
    };
    let err_blob = if err_raw.is_null() {
        None
    } else {
        // SAFETY: take ownership of returned COM ID3DBlob pointer when non-null.
        Some(unsafe { ID3DBlob::from_raw(err_raw) })
    };
    if hr.is_err() || code_raw.is_null() {
        let msg = err_blob.map_or_else(
            || format!("D3DCompile failed: 0x{:08x}", hr.0 as u32),
            |b| {
                // SAFETY: ID3DBlob buffer is valid for GetBufferSize bytes.
                let slice = unsafe {
                    std::slice::from_raw_parts(b.GetBufferPointer().cast::<u8>(), b.GetBufferSize())
                };
                String::from_utf8_lossy(slice).into_owned()
            },
        );
        return Err(LiveError::Backend(msg));
    }
    // SAFETY: code_raw is a valid non-null ID3DBlob owned by us.
    let code_blob = unsafe { ID3DBlob::from_raw(code_raw) };
    // SAFETY: ID3DBlob buffer is valid for GetBufferSize bytes.
    let bytes = unsafe {
        std::slice::from_raw_parts(
            code_blob.GetBufferPointer().cast::<u8>(),
            code_blob.GetBufferSize(),
        )
    }
    .to_vec();
    Ok(bytes)
}

struct Nv12Target {
    tex: Arc<ID3D11Texture2D>,
    y_rtv: ID3D11RenderTargetView,
    uv_rtv: ID3D11RenderTargetView,
}

fn texture_desc(w: u32, h: u32, format: DXGI_FORMAT, bind_flags: u32) -> D3D11_TEXTURE2D_DESC {
    D3D11_TEXTURE2D_DESC {
        Width: w,
        Height: h,
        MipLevels: 1,
        ArraySize: 1,
        Format: format,
        SampleDesc: DXGI_SAMPLE_DESC {
            Count: 1,
            Quality: 0,
        },
        Usage: D3D11_USAGE_DEFAULT,
        BindFlags: bind_flags,
        ..Default::default()
    }
}

pub(super) struct SourceCopy {
    width: u32,
    height: u32,
    pub(super) format: DXGI_FORMAT,
    pub(super) tex: ID3D11Texture2D,
    pub(super) srv: ID3D11ShaderResourceView,
}

impl SourceCopy {
    // Neither WGC nor DXGI guarantees a shader-readable surface that we can keep.
    pub(super) fn capture(
        device: &ID3D11Device,
        ctx: &ID3D11DeviceContext,
        src: &ID3D11Texture2D,
        desc: &D3D11_TEXTURE2D_DESC,
        spare: Option<Self>,
    ) -> Result<Self, LiveError> {
        let (width, height, format) = (desc.Width, desc.Height, desc.Format);
        let copy = match spare {
            Some(copy) if (copy.width, copy.height, copy.format) == (width, height, format) => copy,
            _ => {
                // Sample sRGB bytes without the implicit linearization of an sRGB view.
                let view_format = if format == DXGI_FORMAT_B8G8R8A8_UNORM_SRGB {
                    DXGI_FORMAT_B8G8R8A8_UNORM
                } else {
                    format
                };
                let desc = texture_desc(
                    width,
                    height,
                    view_format,
                    D3D11_BIND_SHADER_RESOURCE.0 as u32,
                );
                let mut tex = None;
                let mut srv = None;
                // SAFETY: the typed single-mip copy supports a default shader view.
                unsafe { device.CreateTexture2D(&raw const desc, None, Some(&raw mut tex)) }?;
                let tex = tex.ok_or(LiveError::Invalid("CreateTexture2D src copy is None"))?;
                // SAFETY: tex belongs to device and has shader-resource binding.
                unsafe { device.CreateShaderResourceView(&tex, None, Some(&raw mut srv)) }?;
                let srv = srv.ok_or(LiveError::Invalid("CreateShaderResourceView is None"))?;
                Self {
                    width,
                    height,
                    format,
                    tex,
                    srv,
                }
            }
        };
        // SAFETY: src is still acquired, with matching dimensions and format family.
        unsafe { ctx.CopyResource(&copy.tex, src) };
        Ok(copy)
    }
}

struct HorizTemp {
    width: u32,
    height: u32,
    rtv: ID3D11RenderTargetView,
    srv: ID3D11ShaderResourceView,
}

pub(super) struct GpuNv12Processor {
    device_id: i64,
    device: ID3D11Device,
    ctx: ID3D11DeviceContext,
    vs: ID3D11VertexShader,
    ps_horiz: ID3D11PixelShader,
    ps_luma: ID3D11PixelShader,
    ps_chroma: ID3D11PixelShader,
    cbuf: ID3D11Buffer,
    src_copy: Option<SourceCopy>,
    horiz_temp: Option<HorizTemp>,
    pool: Vec<Nv12Target>,
    pool_w: u32,
    pool_h: u32,
    readback_failed: Arc<AtomicBool>,
}

fn make_even(v: u32) -> u32 {
    if v <= 2 { 2 } else { (v + 1) & !1 }
}

impl GpuNv12Processor {
    pub(super) fn readback_failed(&self) -> bool {
        self.readback_failed.load(Ordering::Acquire)
    }

    pub(super) fn open(device: &ID3D11Device, ctx: &ID3D11DeviceContext) -> Option<Self> {
        Self::new(device.clone(), ctx.clone())
            .map_err(|err| {
                eprintln!("GPU capture disabled: {err}");
            })
            .ok()
    }

    fn new(device: ID3D11Device, ctx: ID3D11DeviceContext) -> Result<Self, LiveError> {
        let mt = ctx.cast::<ID3D11Multithread>()?;
        // SAFETY: no callback or encoder shares this immediate context yet.
        unsafe {
            let _ = mt.SetMultithreadProtected(true);
            if !mt.GetMultithreadProtected().as_bool() {
                return Err(LiveError::Invalid(
                    "D3D11 multithread protection unavailable",
                ));
            }
        }
        // SAFETY: valid device and format query.
        let support = unsafe { device.CheckFormatSupport(DXGI_FORMAT_NV12) }?;
        if (support & D3D11_FORMAT_SUPPORT_RENDER_TARGET.0 as u32) == 0 {
            return Err(LiveError::Invalid(
                "D3D11 device does not support NV12 render targets",
            ));
        }

        static SHADERS: OnceLock<Result<[Vec<u8>; 4], String>> = OnceLock::new();
        let [vs_bc, ps_horiz_bc, ps_luma_bc, ps_chroma_bc] = SHADERS
            .get_or_init(|| compile_shaders().map_err(|err| err.to_string()))
            .as_ref()
            .map_err(|msg| LiveError::Backend(msg.clone()))?;

        let mut vs = None;
        let mut ps_horiz = None;
        let mut ps_luma = None;
        let mut ps_chroma = None;
        // SAFETY: valid compiled DXBC bytecodes.
        unsafe {
            device.CreateVertexShader(vs_bc, None, Some(&raw mut vs))?;
            device.CreatePixelShader(ps_horiz_bc, None, Some(&raw mut ps_horiz))?;
            device.CreatePixelShader(ps_luma_bc, None, Some(&raw mut ps_luma))?;
            device.CreatePixelShader(ps_chroma_bc, None, Some(&raw mut ps_chroma))?;
        }
        let vs = vs.ok_or(LiveError::Invalid("CreateVertexShader returned None"))?;
        let ps_horiz =
            ps_horiz.ok_or(LiveError::Invalid("CreatePixelShader horiz returned None"))?;
        let ps_luma = ps_luma.ok_or(LiveError::Invalid("CreatePixelShader luma returned None"))?;
        let ps_chroma =
            ps_chroma.ok_or(LiveError::Invalid("CreatePixelShader chroma returned None"))?;

        let buf_desc = D3D11_BUFFER_DESC {
            ByteWidth: size_of::<ShaderParams>() as u32,
            Usage: D3D11_USAGE_DYNAMIC,
            BindFlags: D3D11_BIND_CONSTANT_BUFFER.0 as u32,
            CPUAccessFlags: D3D11_CPU_ACCESS_WRITE.0 as u32,
            MiscFlags: 0,
            StructureByteStride: 0,
        };
        let mut cbuf = None;
        // SAFETY: process writes all constants with WRITE_DISCARD before drawing.
        unsafe { device.CreateBuffer(&raw const buf_desc, None, Some(&raw mut cbuf)) }?;
        let cbuf = cbuf.ok_or(LiveError::Invalid("CreateBuffer returned None"))?;

        static NEXT_DEVICE_ID: AtomicI64 = AtomicI64::new(1);
        Ok(Self {
            device_id: NEXT_DEVICE_ID.fetch_add(1, Ordering::Relaxed),
            device,
            ctx,
            vs,
            ps_horiz,
            ps_luma,
            ps_chroma,
            cbuf,
            src_copy: None,
            horiz_temp: None,
            pool: Vec::new(),
            pool_w: 0,
            pool_h: 0,
            readback_failed: Arc::new(AtomicBool::new(false)),
        })
    }

    fn ensure_horiz_temp(
        &mut self,
        w: u32,
        h: u32,
    ) -> Result<(ID3D11RenderTargetView, ID3D11ShaderResourceView), LiveError> {
        if self
            .horiz_temp
            .as_ref()
            .is_none_or(|ht| (ht.width, ht.height) != (w, h))
        {
            let desc = texture_desc(
                w,
                h,
                DXGI_FORMAT_R8G8B8A8_UNORM,
                (D3D11_BIND_RENDER_TARGET.0 | D3D11_BIND_SHADER_RESOURCE.0) as u32,
            );
            let mut tex = None;
            // SAFETY: valid intermediate RGBA8 texture descriptor.
            unsafe {
                self.device
                    .CreateTexture2D(&raw const desc, None, Some(&raw mut tex))
            }?;
            let tex = tex.ok_or(LiveError::Invalid("CreateTexture2D horiz temp is None"))?;
            let mut rtv = None;
            let mut srv = None;
            // SAFETY: valid RGBA8 texture supporting both RTV and SRV bindings.
            unsafe {
                self.device
                    .CreateRenderTargetView(&tex, None, Some(&raw mut rtv))?;
                self.device
                    .CreateShaderResourceView(&tex, None, Some(&raw mut srv))?;
            }
            let rtv = rtv.ok_or(LiveError::Invalid("CreateRenderTargetView horiz is None"))?;
            let srv = srv.ok_or(LiveError::Invalid("CreateShaderResourceView horiz is None"))?;
            self.horiz_temp = Some(HorizTemp {
                width: w,
                height: h,
                rtv,
                srv,
            });
        }
        let ht = self
            .horiz_temp
            .as_ref()
            .ok_or(LiveError::Invalid("horiz temp missing"))?;
        Ok((ht.rtv.clone(), ht.srv.clone()))
    }

    fn acquire_target(&mut self, w: u32, h: u32) -> Result<Option<usize>, LiveError> {
        if (self.pool_w, self.pool_h) != (w, h) {
            self.pool.clear();
            self.pool_w = w;
            self.pool_h = h;
        }
        // Only the capture thread can lend these textures. The handle store and
        // in-flight readers hold the lease even when Go has queued newer frames.
        if let Some(i) = self
            .pool
            .iter()
            .position(|t| Arc::strong_count(&t.tex) == 1)
        {
            return Ok(Some(i));
        }
        if self.pool.len() == NV12_POOL_SIZE {
            return Ok(None);
        }
        let tex_desc = texture_desc(
            w,
            h,
            DXGI_FORMAT_NV12,
            (D3D11_BIND_RENDER_TARGET.0 | D3D11_BIND_SHADER_RESOURCE.0) as u32,
        );
        let y_rtv_desc = D3D11_RENDER_TARGET_VIEW_DESC {
            Format: DXGI_FORMAT_R8_UNORM,
            ViewDimension: D3D11_RTV_DIMENSION_TEXTURE2D,
            Anonymous: windows::Win32::Graphics::Direct3D11::D3D11_RENDER_TARGET_VIEW_DESC_0 {
                Texture2D: D3D11_TEX2D_RTV { MipSlice: 0 },
            },
        };
        let uv_rtv_desc = D3D11_RENDER_TARGET_VIEW_DESC {
            Format: DXGI_FORMAT_R8G8_UNORM,
            ..y_rtv_desc
        };

        let mut tex = None;
        // SAFETY: valid NV12 texture descriptor.
        unsafe {
            self.device
                .CreateTexture2D(&raw const tex_desc, None, Some(&raw mut tex))
        }?;
        let tex = tex.ok_or(LiveError::Invalid("CreateTexture2D NV12 target is None"))?;
        let mut y_rtv = None;
        let mut uv_rtv = None;
        // SAFETY: valid R8_UNORM and R8G8_UNORM RTVs on DXGI_FORMAT_NV12 texture.
        unsafe {
            self.device.CreateRenderTargetView(
                &tex,
                Some(&raw const y_rtv_desc),
                Some(&raw mut y_rtv),
            )?;
            self.device.CreateRenderTargetView(
                &tex,
                Some(&raw const uv_rtv_desc),
                Some(&raw mut uv_rtv),
            )?;
        }
        let y_rtv = y_rtv.ok_or(LiveError::Invalid("CreateRenderTargetView Y is None"))?;
        let uv_rtv = uv_rtv.ok_or(LiveError::Invalid("CreateRenderTargetView UV is None"))?;
        self.pool.push(Nv12Target {
            tex: Arc::new(tex),
            y_rtv,
            uv_rtv,
        });
        Ok(Some(self.pool.len() - 1))
    }

    #[expect(
        clippy::too_many_arguments,
        reason = "GPU conversion requires texture, HDR, and frame timing parameters"
    )]
    pub(super) fn process(
        &mut self,
        src_tex: &ID3D11Texture2D,
        src_srv: Option<&ID3D11ShaderResourceView>,
        content_w: u32,
        content_h: u32,
        target_height: i64,
        is_hdr: bool,
        sdr_white_nits: f32,
        pts_us: i64,
    ) -> Result<Option<GpuFrame>, LiveError> {
        let mut desc = D3D11_TEXTURE2D_DESC::default();
        // SAFETY: valid source texture.
        unsafe { src_tex.GetDesc(&raw mut desc) };
        if !matches!(
            desc.Format,
            DXGI_FORMAT_B8G8R8A8_UNORM
                | DXGI_FORMAT_B8G8R8A8_UNORM_SRGB
                | DXGI_FORMAT_R16G16B16A16_FLOAT
        ) {
            return Err(LiveError::Backend(format!(
                "unsupported GPU capture DXGI format: {}",
                desc.Format.0
            )));
        }

        let cw = content_w.min(desc.Width).max(1);
        let ch = content_h.min(desc.Height).max(1);
        let downscale = target_height > 0 && ch > target_height as u32;
        let dst_h = make_even(if downscale { target_height as u32 } else { ch });
        let dst_w = make_even(if downscale {
            ((u64::from(cw) * u64::from(target_height as u32)) / u64::from(ch)) as u32
        } else {
            cw
        });
        let scale_w = if downscale { dst_w } else { cw };
        let scale_h = if downscale { dst_h } else { ch };

        let Some(index) = self.acquire_target(dst_w, dst_h)? else {
            return Ok(None);
        };
        let srv = if let Some(srv) = src_srv {
            srv.clone()
        } else {
            let copy = SourceCopy::capture(
                &self.device,
                &self.ctx,
                src_tex,
                &desc,
                self.src_copy.take(),
            )?;
            let srv = copy.srv.clone();
            self.src_copy = Some(copy);
            srv
        };

        let is_16f = desc.Format == DXGI_FORMAT_R16G16B16A16_FLOAT;
        let hdr_scale = if is_hdr && sdr_white_nits > 1.0 {
            80.0 / sdr_white_nits
        } else {
            1.0
        };
        let params = ShaderParams {
            src_w: cw,
            src_h: ch,
            scale_w,
            scale_h,
            hdr_scale,
            is_hdr: u32::from(is_hdr),
            is_16f: u32::from(is_16f),
            is_downscale: u32::from(downscale),
        };
        let mut mapped = D3D11_MAPPED_SUBRESOURCE::default();
        // SAFETY: dynamic constant buffer mapped with WRITE_DISCARD.
        unsafe {
            self.ctx.Map(
                &self.cbuf,
                0,
                D3D11_MAP_WRITE_DISCARD,
                0,
                Some(&raw mut mapped),
            )?;
            ptr::copy_nonoverlapping(&raw const params, mapped.pData.cast::<ShaderParams>(), 1);
            self.ctx.Unmap(&self.cbuf, 0);
        }

        let horiz_views = if downscale {
            Some(self.ensure_horiz_temp(scale_w, ch)?)
        } else {
            None
        };
        let target = &self.pool[index];

        let viewport = |w, h| D3D11_VIEWPORT {
            Width: w as f32,
            Height: h as f32,
            MaxDepth: 1.0,
            ..Default::default()
        };

        // SAFETY: all pipeline states, views, and buffers belong to self.device and are live.
        unsafe {
            self.ctx.IASetInputLayout(None);
            self.ctx
                .IASetPrimitiveTopology(D3D_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
            self.ctx.VSSetShader(&self.vs, None);
            self.ctx
                .PSSetConstantBuffers(0, Some(&[Some(self.cbuf.clone())]));
            self.ctx.OMSetBlendState(None, None, 0xFFFF_FFFF);
            self.ctx.RSSetState(None);

            let nv12_srv = if let Some((h_rtv, h_srv)) = horiz_views {
                // Pass 0: Horizontal Lanczos-3 + HDR->sRGB into scale_w x ch RGBA8.
                self.ctx.RSSetViewports(Some(&[viewport(scale_w, ch)]));
                self.ctx.OMSetRenderTargets(Some(&[Some(h_rtv)]), None);
                self.ctx.PSSetShaderResources(0, Some(&[Some(srv)]));
                self.ctx.PSSetShader(&self.ps_horiz, None);
                self.ctx.Draw(3, 0);
                // Detach h_rtv before binding h_srv to avoid D3D11 read/write hazard.
                self.ctx.OMSetRenderTargets(Some(&[None]), None);
                h_srv
            } else {
                srv
            };

            // Pass 1: Luma plane (R8_UNORM)
            self.ctx.RSSetViewports(Some(&[viewport(dst_w, dst_h)]));
            self.ctx
                .OMSetRenderTargets(Some(&[Some(target.y_rtv.clone())]), None);
            self.ctx.PSSetShaderResources(0, Some(&[Some(nv12_srv)]));
            self.ctx.PSSetShader(&self.ps_luma, None);
            self.ctx.Draw(3, 0);

            // Pass 2: Chroma plane (R8G8_UNORM)
            self.ctx
                .RSSetViewports(Some(&[viewport(dst_w / 2, dst_h / 2)]));
            self.ctx
                .OMSetRenderTargets(Some(&[Some(target.uv_rtv.clone())]), None);
            self.ctx.PSSetShader(&self.ps_chroma, None);
            self.ctx.Draw(3, 0);

            // Unbind RTV and SRV so downstream NVENC/AMF/CopyResource has no hazard.
            self.ctx.OMSetRenderTargets(Some(&[None]), None);
            self.ctx.PSSetShaderResources(0, Some(&[None]));
        }

        Ok(Some(GpuFrame {
            device_id: self.device_id,
            device: self.device.clone(),
            ctx: self.ctx.clone(),
            texture: Arc::clone(&target.tex),
            readback_failed: Arc::clone(&self.readback_failed),
            width: i64::from(dst_w),
            height: i64::from(dst_h),
            pts_us,
        }))
    }
}
