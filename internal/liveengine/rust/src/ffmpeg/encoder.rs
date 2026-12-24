#[cfg(any(target_os = "windows", target_os = "macos"))]
use super::sys::le_encoder_encode_gpu_into;
use super::{
    scale::valid_plane,
    sys::{
        LeEncoder, LePacketMeta, c_err_string, le_encoder_close, le_encoder_drain_into,
        le_encoder_encode_bgra_into, le_encoder_encode_yuv_into, le_encoder_open,
    },
};
use crate::{
    PackedYuv,
    error::LiveError,
    gpu::GpuFrameStore,
    mygo::{EncodedBatch, EncodedPacketInfo, VideoEncoderConfig},
};
use std::{
    ffi::{CString, c_char, c_int},
    ptr,
    sync::{Arc, Mutex},
};

struct RawEncoder(*mut LeEncoder);
// SAFETY: LeEncoder is exclusively accessed under Mutex.
unsafe impl Send for RawEncoder {}

impl Drop for RawEncoder {
    fn drop(&mut self) {
        if !self.0.is_null() {
            // SAFETY: owns self.0 exclusively.
            unsafe { le_encoder_close(self.0) };
            self.0 = ptr::null_mut();
        }
    }
}

pub struct Encoder {
    inner: Mutex<Option<RawEncoder>>,
    #[cfg(any(target_os = "windows", target_os = "macos"))]
    gpu_store: Arc<GpuFrameStore>,
}

impl Encoder {
    #[cfg_attr(
        not(any(target_os = "windows", target_os = "macos")),
        expect(
            clippy::needless_pass_by_value,
            reason = "gpu_store is only moved into Self on GPU capture platforms"
        )
    )]
    pub fn open(
        cfg: VideoEncoderConfig,
        #[cfg_attr(
            not(any(target_os = "windows", target_os = "macos")),
            expect(
                unused_variables,
                reason = "gpu_store is only used on GPU capture platforms"
            )
        )]
        gpu_store: Arc<GpuFrameStore>,
    ) -> Result<Self, LiveError> {
        let codec = CString::new(cfg.codec).map_err(|_| LiveError::Invalid("invalid codec"))?;
        let backend =
            CString::new(cfg.backend).map_err(|_| LiveError::Invalid("invalid backend"))?;
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: valid CStrings and error buffer.
        let ptr = unsafe {
            le_encoder_open(
                codec.as_ptr(),
                backend.as_ptr(),
                cfg.width as c_int,
                cfg.height as c_int,
                cfg.fps as c_int,
                cfg.kbps as c_int,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if ptr.is_null() {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        Ok(Self {
            inner: Mutex::new(Some(RawEncoder(ptr))),
            #[cfg(any(target_os = "windows", target_os = "macos"))]
            gpu_store,
        })
    }
}

fn collect_batch(
    rc: c_int,
    metas_ptr: *const LePacketMeta,
    count: usize,
    required_bytes: usize,
    err_buf: &[c_char],
) -> Result<EncodedBatch, LiveError> {
    if rc < 0 {
        return Err(LiveError::Backend(c_err_string(err_buf)));
    }
    if rc == 2 {
        return Ok(EncodedBatch {
            gpu_fallback: true,
            ..Default::default()
        });
    }
    if rc == 1 {
        return Ok(EncodedBatch {
            required_bytes: required_bytes as i64,
            ..Default::default()
        });
    }
    let mut packets = Vec::with_capacity(count);
    if !metas_ptr.is_null() && count > 0 {
        // SAFETY: metas_ptr points to count initialized LePacketMeta entries valid under the encoder Mutex.
        let items = unsafe { std::slice::from_raw_parts(metas_ptr, count) };
        for item in items {
            packets.push(EncodedPacketInfo {
                offset: item.offset as i64,
                size: item.size as i64,
                pts_us: item.pts_us,
                keyframe: item.keyframe != 0,
            });
        }
    }
    Ok(EncodedBatch {
        packets,
        ..Default::default()
    })
}

impl Encoder {
    pub fn close(&self) -> Result<(), LiveError> {
        let mut guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        *guard = None;
        Ok(())
    }

    #[expect(
        clippy::too_many_arguments,
        reason = "mirrors FFI frame encoding parameters"
    )]
    pub fn encode_bgra(
        &self,
        width: i64,
        height: i64,
        stride: i64,
        data: &[u8],
        pts_us: i64,
        force_keyframe: bool,
        out: &mut [u8],
    ) -> Result<EncodedBatch, LiveError> {
        if !valid_plane(width.saturating_mul(4), height, stride, data.len()) {
            return Err(LiveError::Invalid("invalid BGRA frame"));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("encoder"));
        };
        let mut metas: *const LePacketMeta = ptr::null();
        let mut count: usize = 0;
        let mut required: usize = 0;
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated buffer bounds and exclusive access via Mutex.
        let rc = unsafe {
            le_encoder_encode_bgra_into(
                raw.0,
                width as c_int,
                height as c_int,
                stride as c_int,
                data.as_ptr(),
                pts_us,
                i32::from(force_keyframe),
                out.as_mut_ptr(),
                out.len(),
                &raw mut metas,
                &raw mut count,
                &raw mut required,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        collect_batch(rc, metas, count, required, &err_buf)
    }

    pub fn encode_yuv(
        &self,
        width: i64,
        height: i64,
        pixels: PackedYuv<'_>,
        pts_us: i64,
        force_keyframe: bool,
        out: &mut [u8],
    ) -> Result<EncodedBatch, LiveError> {
        let (data, nv12) = match pixels {
            PackedYuv::I420(data) => (data, false),
            PackedYuv::Nv12(data) => (data, true),
        };
        if !(2..=16384).contains(&width)
            || !(2..=16384).contains(&height)
            || width % 2 != 0
            || height % 2 != 0
        {
            return Err(LiveError::Invalid(if nv12 {
                "invalid NV12 frame dimensions"
            } else {
                "invalid I420 frame dimensions"
            }));
        }
        let area = (width * height) as usize;
        if data.len() < area + area / 2 {
            return Err(LiveError::Invalid(if nv12 {
                "truncated NV12 frame"
            } else {
                "truncated I420 frame"
            }));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("encoder"));
        };
        let mut metas: *const LePacketMeta = ptr::null();
        let mut count: usize = 0;
        let mut required: usize = 0;
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated plane bounds and exclusive access via Mutex.
        let rc = unsafe {
            le_encoder_encode_yuv_into(
                raw.0,
                width as c_int,
                height as c_int,
                data.as_ptr(),
                data.len(),
                i32::from(nv12),
                pts_us,
                i32::from(force_keyframe),
                out.as_mut_ptr(),
                out.len(),
                &raw mut metas,
                &raw mut count,
                &raw mut required,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        collect_batch(rc, metas, count, required, &err_buf)
    }

    #[cfg_attr(
        not(any(target_os = "windows", target_os = "macos")),
        expect(
            unused_variables,
            clippy::unused_self,
            clippy::unnecessary_wraps,
            reason = "GPU encoding path uses self and returns errors"
        )
    )]
    pub fn encode_gpu(
        &self,
        gpu_frame_id: i64,
        pts_us: i64,
        force_keyframe: bool,
        out: &mut [u8],
    ) -> Result<EncodedBatch, LiveError> {
        #[cfg(any(target_os = "windows", target_os = "macos"))]
        {
            let frame = self.gpu_store.get(gpu_frame_id)?;
            let guard = self
                .inner
                .lock()
                .map_err(|_| LiveError::LockPoisoned("encoder"))?;
            let Some(raw) = guard.as_ref() else {
                return Err(LiveError::Closed("encoder"));
            };
            let mut metas: *const LePacketMeta = ptr::null();
            let mut count: usize = 0;
            let mut required: usize = 0;
            let mut err_buf = [0 as c_char; 256];
            // SAFETY: frame holds the native image and device alive for the duration
            // of this call; encoder is protected by Mutex.
            let rc = unsafe {
                le_encoder_encode_gpu_into(
                    raw.0,
                    #[cfg(target_os = "windows")]
                    frame.device_raw(),
                    #[cfg(target_os = "macos")]
                    ptr::null_mut(),
                    frame.texture_raw(),
                    frame.width as c_int,
                    frame.height as c_int,
                    pts_us,
                    i32::from(force_keyframe),
                    out.as_mut_ptr(),
                    out.len(),
                    &raw mut metas,
                    &raw mut count,
                    &raw mut required,
                    err_buf.as_mut_ptr(),
                    err_buf.len(),
                )
            };
            collect_batch(rc, metas, count, required, &err_buf)
        }
        #[cfg(not(any(target_os = "windows", target_os = "macos")))]
        {
            Ok(EncodedBatch {
                gpu_fallback: true,
                ..Default::default()
            })
        }
    }

    pub fn drain(&self, out: &mut [u8]) -> Result<EncodedBatch, LiveError> {
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("encoder"));
        };
        let mut metas: *const LePacketMeta = ptr::null();
        let mut count: usize = 0;
        let mut required: usize = 0;
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: exclusive Mutex access and valid output slice.
        let rc = unsafe {
            le_encoder_drain_into(
                raw.0,
                out.as_mut_ptr(),
                out.len(),
                &raw mut metas,
                &raw mut count,
                &raw mut required,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        collect_batch(rc, metas, count, required, &err_buf)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ffmpeg::probe_codecs;

    #[test]
    fn encode_nv12_produces_keyframe_and_rejects_invalid_inputs() -> Result<(), LiveError> {
        let inv = probe_codecs("");
        let Some(backend) = inv.h264_encoders.first() else {
            return Ok(());
        };
        let store = Arc::new(GpuFrameStore::new());
        let enc = Encoder::open(
            VideoEncoderConfig {
                codec: "H264".to_string(),
                backend: backend.clone(),
                width: 0,
                height: 0,
                fps: 30,
                kbps: 500,
            },
            store,
        )?;
        let mut out = vec![0u8; 64 * 1024];
        let mut nv12 = vec![128u8; 64 * 96];
        for frame in [PackedYuv::I420(&nv12), PackedYuv::Nv12(&nv12)] {
            assert!(enc.encode_yuv(63, 64, frame, 0, true, &mut out).is_err());
        }
        for frame in [PackedYuv::I420(&nv12[..100]), PackedYuv::Nv12(&nv12[..100])] {
            assert!(enc.encode_yuv(64, 64, frame, 0, true, &mut out).is_err());
        }
        for y in 0..64 {
            for x in 0..64 {
                nv12[y * 64 + x] = if (x / 8 + y / 8) % 2 == 0 { 220 } else { 32 };
            }
        }
        let batch = enc.encode_yuv(64, 64, PackedYuv::Nv12(&nv12), 0, true, &mut out)?;
        assert!(!batch.gpu_fallback);
        assert!(batch.packets.iter().any(|p| p.keyframe && p.size > 0));

        #[cfg(not(any(target_os = "windows", target_os = "macos")))]
        assert!(enc.encode_gpu(1, 33_333, false, &mut out)?.gpu_fallback);
        Ok(())
    }
}
