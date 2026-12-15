use super::{scale::valid_plane, sys::*};
use crate::{
    error::LiveError,
    mygo::{EncodedBatch, EncodedPacketInfo, VideoEncoderConfig},
};
use std::{
    ffi::{CString, c_char, c_int},
    ptr,
    sync::Mutex,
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
}

impl Encoder {
    pub fn open(cfg: VideoEncoderConfig) -> Result<Self, LiveError> {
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
    if rc == 1 {
        return Ok(EncodedBatch {
            packets: Vec::new(),
            required_bytes: required_bytes as i64,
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
        required_bytes: 0,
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

    #[allow(clippy::too_many_arguments)]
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
                &mut metas,
                &mut count,
                &mut required,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        collect_batch(rc, metas, count, required, &err_buf)
    }

    pub fn encode_i420(
        &self,
        width: i64,
        height: i64,
        data: &[u8],
        pts_us: i64,
        force_keyframe: bool,
        out: &mut [u8],
    ) -> Result<EncodedBatch, LiveError> {
        if !(2..=16384).contains(&width)
            || !(2..=16384).contains(&height)
            || width % 2 != 0
            || height % 2 != 0
        {
            return Err(LiveError::Invalid("invalid I420 frame dimensions"));
        }
        let area = (width * height) as usize;
        if data.len() < area + area / 2 {
            return Err(LiveError::Invalid("truncated I420 frame"));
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
            le_encoder_encode_i420_into(
                raw.0,
                width as c_int,
                height as c_int,
                data.as_ptr(),
                width as c_int,
                data[area..].as_ptr(),
                (width / 2) as c_int,
                data[area + area / 4..].as_ptr(),
                (width / 2) as c_int,
                pts_us,
                i32::from(force_keyframe),
                out.as_mut_ptr(),
                out.len(),
                &mut metas,
                &mut count,
                &mut required,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        collect_batch(rc, metas, count, required, &err_buf)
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
                &mut metas,
                &mut count,
                &mut required,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        collect_batch(rc, metas, count, required, &err_buf)
    }
}
