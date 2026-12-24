use super::{
    scale::yuv_frame_info,
    sys::{
        LeDecoder, LeYuvFrameMeta, c_err_string, le_decoder_close, le_decoder_decode_into,
        le_decoder_drain_into, le_decoder_open, le_decoder_set_share_texture,
    },
};
use crate::{
    error::LiveError,
    mygo::{VideoDecoderConfig, YUVFrameInfo},
};
use std::{
    ffi::{CString, c_char},
    ptr,
    sync::Mutex,
};

struct RawDecoder(*mut LeDecoder);
// SAFETY: LeDecoder is exclusively accessed under Mutex.
unsafe impl Send for RawDecoder {}

impl Drop for RawDecoder {
    fn drop(&mut self) {
        if !self.0.is_null() {
            // SAFETY: owns self.0 exclusively.
            unsafe { le_decoder_close(self.0) };
            self.0 = ptr::null_mut();
        }
    }
}

pub struct Decoder {
    inner: Mutex<Option<RawDecoder>>,
}

impl Decoder {
    pub fn open(cfg: VideoDecoderConfig) -> Result<Self, LiveError> {
        let codec = CString::new(cfg.codec).map_err(|_| LiveError::Invalid("invalid codec"))?;
        let backend =
            CString::new(cfg.backend).map_err(|_| LiveError::Invalid("invalid backend"))?;
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: valid CStrings and error buffer.
        let ptr = unsafe {
            le_decoder_open(
                codec.as_ptr(),
                backend.as_ptr(),
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if ptr.is_null() {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        // SAFETY: the new decoder has not been published yet.
        unsafe { le_decoder_set_share_texture(ptr, cfg.share_texture.into()) };
        Ok(Self {
            inner: Mutex::new(Some(RawDecoder(ptr))),
        })
    }

    pub fn set_share_texture(&self, enabled: bool) -> Result<(), LiveError> {
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("decoder"))?;
        let raw = guard.as_ref().ok_or(LiveError::Closed("decoder"))?;
        // SAFETY: serialized with decode, drain and close.
        unsafe { le_decoder_set_share_texture(raw.0, enabled.into()) };
        Ok(())
    }

    pub fn close(&self) -> Result<(), LiveError> {
        let mut guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("decoder"))?;
        *guard = None;
        Ok(())
    }

    pub fn decode(
        &self,
        data: &[u8],
        pts_us: i64,
        dst: &mut [u8],
    ) -> Result<YUVFrameInfo, LiveError> {
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("decoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("decoder"));
        };
        let mut out = LeYuvFrameMeta::default();
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: valid slices and exclusive Mutex access.
        let rc = unsafe {
            le_decoder_decode_into(
                raw.0,
                data.as_ptr(),
                data.len(),
                pts_us,
                dst.as_mut_ptr(),
                dst.len(),
                &raw mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        decode_result(rc, &out, &err_buf)
    }

    pub fn drain(&self, dst: &mut [u8]) -> Result<YUVFrameInfo, LiveError> {
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("decoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("decoder"));
        };
        let mut out = LeYuvFrameMeta::default();
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: valid destination slice and exclusive Mutex access.
        let rc = unsafe {
            le_decoder_drain_into(
                raw.0,
                dst.as_mut_ptr(),
                dst.len(),
                &raw mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        decode_result(rc, &out, &err_buf)
    }
}

fn decode_result(
    rc: i32,
    out: &LeYuvFrameMeta,
    err_buf: &[c_char],
) -> Result<YUVFrameInfo, LiveError> {
    if rc >= 0 {
        return Ok(yuv_frame_info(out));
    }
    let err = c_err_string(err_buf);
    if out.shared_error != 0 {
        return Err(LiveError::Backend(format!(
            "D3D11 HRESULT 0x{:08X}; {err}",
            out.shared_error
        )));
    }
    Err(LiveError::Backend(err))
}
