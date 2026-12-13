#![cfg(target_os = "linux")]

use std::ffi::{CStr, CString, c_char, c_int};
use std::ptr;
use std::sync::Mutex;

use crate::mygo::{CaptureConfig, CapturedFrame, Error, VideoCapture};

#[repr(C)]
struct LeLinuxCapture {
    _private: [u8; 0],
}

extern "C" {
    fn le_linux_capture_open(
        kind: *const c_char,
        target: *const c_char,
        fd: c_int,
        fps: c_int,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeLinuxCapture;

    fn le_linux_capture_next(
        cap: *mut LeLinuxCapture,
        timeout_ms: c_int,
        out_data: *mut *mut u8,
        out_w: *mut c_int,
        out_h: *mut c_int,
        out_stride: *mut c_int,
        out_pts_us: *mut i64,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;

    fn le_linux_capture_info(cap: *mut LeLinuxCapture) -> *const c_char;
    fn le_linux_capture_close(cap: *mut LeLinuxCapture);
    fn le_free_bytes(ptr: *mut u8);
}

struct RawCap(*mut LeLinuxCapture);
// SAFETY: accessed exclusively under Mutex.
unsafe impl Send for RawCap {}

impl Drop for RawCap {
    fn drop(&mut self) {
        if !self.0.is_null() {
            // SAFETY: owns self.0 exclusively.
            unsafe { le_linux_capture_close(self.0) };
            self.0 = ptr::null_mut();
        }
    }
}

pub struct NativeCapture {
    inner: Mutex<Option<RawCap>>,
    info: String,
    max_height: i64,
}

pub fn open_capture(cfg: CaptureConfig) -> Result<NativeCapture, Error> {
    let kind = CString::new(cfg.kind).map_err(|_| Error::other("invalid capture kind"))?;
    let target = CString::new(cfg.target).map_err(|_| Error::other("invalid capture target"))?;
    let mut err_buf = [0 as c_char; 256];
    // SAFETY: valid CStrings and stack error buffer.
    let ptr = unsafe {
        le_linux_capture_open(
            kind.as_ptr(),
            target.as_ptr(),
            cfg.fd as c_int,
            cfg.fps as c_int,
            err_buf.as_mut_ptr(),
            err_buf.len(),
        )
    };
    if ptr.is_null() {
        // SAFETY: err_buf is NUL-terminated by snprintf.
        let msg = unsafe { CStr::from_ptr(err_buf.as_ptr()) }
            .to_string_lossy()
            .into_owned();
        return Err(Error::other(msg));
    }
    // SAFETY: ptr is non-null and le_linux_capture_info returns a static/owned NUL-terminated buffer.
    let info = unsafe { CStr::from_ptr(le_linux_capture_info(ptr)) }
        .to_string_lossy()
        .into_owned();
    Ok(NativeCapture {
        inner: Mutex::new(Some(RawCap(ptr))),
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
        let g = self
            .inner
            .lock()
            .map_err(|_| Error::other("capture lock poisoned"))?;
        let Some(raw) = g.as_ref() else {
            return Err(Error::other("capture closed"));
        };
        let mut data_ptr: *mut u8 = ptr::null_mut();
        let mut w: c_int = 0;
        let mut h: c_int = 0;
        let mut stride: c_int = 0;
        let mut pts_us: i64 = 0;
        let mut err_buf = [0 as c_char; 256];

        // SAFETY: valid output pointers and exclusive Mutex access.
        let rc = unsafe {
            le_linux_capture_next(
                raw.0,
                timeout_ms as c_int,
                &mut data_ptr,
                &mut w,
                &mut h,
                &mut stride,
                &mut pts_us,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            // SAFETY: err_buf is NUL-terminated by snprintf.
            let msg = unsafe { CStr::from_ptr(err_buf.as_ptr()) }
                .to_string_lossy()
                .into_owned();
            return Err(Error::other(msg));
        }
        if rc == 0 || data_ptr.is_null() || w <= 0 || h <= 0 {
            return Ok(None);
        }
        // SAFETY: capture owns stride * h bytes until le_free_bytes below.
        let data = unsafe { std::slice::from_raw_parts(data_ptr, stride as usize * h as usize) };
        let image = crate::ffmpeg::convert_bgra_to_i420(
            w.into(),
            h.into(),
            stride.into(),
            data,
            self.max_height,
        );
        unsafe { le_free_bytes(data_ptr) };
        let mut image = image?;
        image.pts_us = pts_us;
        Ok(Some(CapturedFrame {
            source_width: w.into(),
            source_height: h.into(),
            image,
            color_info: self.info.clone(),
        }))
    }

    fn backend_info(&self) -> Result<String, Error> {
        Ok(self.info.clone())
    }
}
