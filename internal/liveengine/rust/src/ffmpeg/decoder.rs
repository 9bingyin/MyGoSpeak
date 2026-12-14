use super::{scale::yuv_frame, sys::*};
use crate::{
    error::LiveError,
    mygo::{VideoDecoderConfig, YUVFrame},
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
        Ok(Self {
            inner: Mutex::new(Some(RawDecoder(ptr))),
        })
    }
}

impl Decoder {
    pub fn close(&self) -> Result<(), LiveError> {
        let mut guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("decoder"))?;
        *guard = None;
        Ok(())
    }

    pub fn decode(&self, data: &[u8], pts_us: i64) -> Result<Vec<YUVFrame>, LiveError> {
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("decoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("decoder"));
        };
        let mut out = LeYuvList {
            items: ptr::null_mut(),
            count: 0,
        };
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: valid buffer and exclusive Mutex access.
        let rc = unsafe {
            le_decoder_decode(
                raw.0,
                data.as_ptr(),
                data.len(),
                pts_us,
                &mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        let mut frames = Vec::with_capacity(out.count);
        if !out.items.is_null() && out.count > 0 {
            // SAFETY: out.items has out.count initialized items.
            let items = unsafe { std::slice::from_raw_parts(out.items, out.count) };
            for item in items {
                // SAFETY: the successful decode owns each initialized plane until the list is freed.
                frames.push(unsafe { yuv_frame(item) });
            }
        }
        // SAFETY: frees C-allocated YUV planes and array.
        unsafe { le_yuv_list_free(&mut out) };
        Ok(frames)
    }
}
