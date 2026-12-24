use crate::{error::LiveError, mygo::YUVFrameInfo};

#[cfg(any(target_os = "windows", target_os = "macos"))]
mod imp {
    use super::{LiveError, YUVFrameInfo};
    #[cfg(target_os = "macos")]
    pub use crate::capture::macos::GpuFrame;
    use std::collections::HashMap;
    use std::sync::{
        Arc, Mutex,
        atomic::{AtomicI64, Ordering},
    };
    #[cfg(target_os = "windows")]
    use std::{ffi::c_void, sync::atomic::AtomicBool};
    #[cfg(target_os = "windows")]
    use windows::Win32::Graphics::Direct3D11::{
        D3D11_CPU_ACCESS_READ, D3D11_MAP_READ, D3D11_MAPPED_SUBRESOURCE, D3D11_TEXTURE2D_DESC,
        D3D11_USAGE_STAGING, ID3D11Device, ID3D11DeviceContext, ID3D11Texture2D,
    };
    #[cfg(target_os = "windows")]
    use windows::Win32::Graphics::Dxgi::Common::{DXGI_FORMAT_NV12, DXGI_SAMPLE_DESC};
    #[cfg(target_os = "windows")]
    use windows_core::Interface;

    const MAX_LIVE_GPU_FRAMES: usize = 16;

    #[cfg(target_os = "windows")]
    pub struct GpuFrame {
        pub device_id: i64,
        pub device: ID3D11Device,
        pub ctx: ID3D11DeviceContext,
        pub texture: Arc<ID3D11Texture2D>,
        pub readback_failed: Arc<AtomicBool>,
        pub width: i64,
        pub height: i64,
        pub pts_us: i64,
    }

    impl GpuFrame {
        pub fn info(&self) -> YUVFrameInfo {
            let y_len = self.width * self.height;
            YUVFrameInfo {
                has_frame: true,
                format: "nv12".to_string(),
                width: self.width,
                height: self.height,
                y_stride: self.width,
                u_stride: self.width,
                y_len,
                u_len: y_len / 2,
                matrix: "bt709".to_string(),
                pts_us: self.pts_us,
                ..Default::default()
            }
        }

        #[cfg(target_os = "windows")]
        pub fn device_raw(&self) -> *mut c_void {
            self.device.as_raw()
        }

        #[cfg(target_os = "windows")]
        pub fn texture_raw(&self) -> *mut c_void {
            self.texture.as_raw()
        }
    }

    #[cfg(target_os = "windows")]
    struct StagingCache {
        device_id: i64,
        width: u32,
        height: u32,
        tex: ID3D11Texture2D,
    }

    pub struct GpuFrameStore {
        next_id: AtomicI64,
        frames: Mutex<HashMap<i64, Arc<GpuFrame>>>,
        #[cfg(target_os = "windows")]
        staging: Mutex<Option<StagingCache>>,
    }

    impl GpuFrameStore {
        pub fn new() -> Self {
            Self {
                next_id: AtomicI64::new(1),
                frames: Mutex::new(HashMap::new()),
                #[cfg(target_os = "windows")]
                staging: Mutex::new(None),
            }
        }

        pub fn register(&self, frame: GpuFrame) -> Result<Option<i64>, LiveError> {
            let id = self.next_id.fetch_add(1, Ordering::Relaxed);
            let mut g = self
                .frames
                .lock()
                .map_err(|_| LiveError::LockPoisoned("gpu_frames"))?;
            if g.len() >= MAX_LIVE_GPU_FRAMES {
                return Ok(None);
            }
            g.insert(id, Arc::new(frame));
            Ok(Some(id))
        }

        pub fn get(&self, id: i64) -> Result<Arc<GpuFrame>, LiveError> {
            let g = self
                .frames
                .lock()
                .map_err(|_| LiveError::LockPoisoned("gpu_frames"))?;
            g.get(&id)
                .cloned()
                .ok_or(LiveError::Invalid("unknown or released GPU frame"))
        }

        pub fn release(&self, id: i64) -> Result<(), LiveError> {
            if id <= 0 {
                return Ok(());
            }
            let mut g = self
                .frames
                .lock()
                .map_err(|_| LiveError::LockPoisoned("gpu_frames"))?;
            g.remove(&id);
            Ok(())
        }

        pub fn read_nv12(&self, id: i64, dst: &mut [u8]) -> Result<YUVFrameInfo, LiveError> {
            let frame = self.get(id)?;
            #[cfg(target_os = "macos")]
            return frame.read_nv12(dst);
            #[cfg(target_os = "windows")]
            self.read_frame(&frame, dst).inspect_err(|_| {
                frame.readback_failed.store(true, Ordering::Release);
            })
        }

        #[cfg(target_os = "windows")]
        fn read_frame(&self, frame: &GpuFrame, dst: &mut [u8]) -> Result<YUVFrameInfo, LiveError> {
            let w = frame.width as usize;
            let h = frame.height as usize;
            let info = frame.info();
            let total = (info.y_len + info.u_len) as usize;
            if dst.len() < total {
                return Ok(YUVFrameInfo {
                    has_frame: false,
                    required_bytes: total as i64,
                    ..info
                });
            }

            let mut staging_guard = self
                .staging
                .lock()
                .map_err(|_| LiveError::LockPoisoned("gpu_staging"))?;
            if staging_guard.as_ref().is_none_or(|cache| {
                cache.device_id != frame.device_id
                    || cache.width != w as u32
                    || cache.height != h as u32
            }) {
                let desc = D3D11_TEXTURE2D_DESC {
                    Width: w as u32,
                    Height: h as u32,
                    MipLevels: 1,
                    ArraySize: 1,
                    Format: DXGI_FORMAT_NV12,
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
                // SAFETY: valid device and texture descriptor.
                unsafe {
                    frame
                        .device
                        .CreateTexture2D(&raw const desc, None, Some(&raw mut tex))
                }?;
                let tex = tex.ok_or(LiveError::Invalid("CreateTexture2D NV12 staging is None"))?;
                *staging_guard = Some(StagingCache {
                    device_id: frame.device_id,
                    width: w as u32,
                    height: h as u32,
                    tex,
                });
            }
            let staging = &staging_guard
                .as_ref()
                .ok_or(LiveError::Invalid("NV12 staging missing"))?
                .tex;

            // SAFETY: both textures are DXGI_FORMAT_NV12 of identical dimensions on the same
            // multithread-protected D3D11 device.
            unsafe { frame.ctx.CopyResource(staging, frame.texture.as_ref()) };

            let mut mapped = D3D11_MAPPED_SUBRESOURCE::default();
            // SAFETY: staging was created with D3D11_USAGE_STAGING | D3D11_CPU_ACCESS_READ.
            unsafe {
                frame
                    .ctx
                    .Map(staging, 0, D3D11_MAP_READ, 0, Some(&raw mut mapped))
            }?;

            let pitch = mapped.RowPitch as usize;
            let src_base = mapped.pData as *const u8;
            if pitch == w {
                // SAFETY: pitch == w means Y (h rows) and UV (h/2 rows) are tightly contiguous.
                let src = unsafe { std::slice::from_raw_parts(src_base, total) };
                dst[..total].copy_from_slice(src);
            } else {
                // NV12 stores h Y rows followed by h/2 UV rows with the same pitch.
                for (row, dest) in dst[..total].chunks_exact_mut(w).enumerate() {
                    // SAFETY: RowPitch covers w bytes of each mapped row.
                    let src = unsafe { std::slice::from_raw_parts(src_base.add(row * pitch), w) };
                    dest.copy_from_slice(src);
                }
            }
            // SAFETY: paired with Map above.
            unsafe { frame.ctx.Unmap(staging, 0) };

            Ok(info)
        }
    }
}

#[cfg(not(any(target_os = "windows", target_os = "macos")))]
mod imp {
    use super::{LiveError, YUVFrameInfo};

    pub struct GpuFrameStore;

    impl GpuFrameStore {
        pub fn new() -> Self {
            Self
        }

        #[expect(
            clippy::unused_self,
            clippy::unnecessary_wraps,
            reason = "stub matching Windows GpuFrameStore interface"
        )]
        pub fn release(&self, _id: i64) -> Result<(), LiveError> {
            Ok(())
        }

        #[expect(
            clippy::unused_self,
            reason = "stub matching Windows GpuFrameStore interface"
        )]
        pub fn read_nv12(&self, _id: i64, _dst: &mut [u8]) -> Result<YUVFrameInfo, LiveError> {
            Err(LiveError::Invalid(
                "GPU frames are unsupported on this platform",
            ))
        }
    }
}

pub use imp::*;
