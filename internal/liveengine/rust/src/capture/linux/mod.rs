use std::ffi::{CStr, CString, c_char, c_int, c_void};
use std::ptr::{self, NonNull};
use std::sync::Mutex;

use super::{BgraFrame, RawCapture, RawFrame};
use crate::{error::LiveError, mygo::CaptureConfig};

#[repr(C)]
struct LeLinuxCapture {
    _private: [u8; 0],
}

unsafe extern "C" {
    fn le_linux_capture_open(
        kind: *const c_char,
        target: *const c_char,
        fd: c_int,
        fps: c_int,
        converter: CameraConverter,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeLinuxCapture;

    fn le_linux_capture_next(
        cap: *mut LeLinuxCapture,
        timeout_ms: c_int,
        out_data: *mut *mut u8,
        out_owned: *mut c_int,
        out_w: *mut c_int,
        out_h: *mut c_int,
        out_stride: *mut c_int,
        out_pts_us: *mut i64,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;

    fn le_linux_capture_info(cap: *mut LeLinuxCapture) -> *const c_char;
    fn le_linux_capture_close(cap: *mut LeLinuxCapture);
    fn le_capture_free_bytes(ptr: *mut u8);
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

struct LinuxCapture {
    inner: Mutex<Option<RawCap>>,
    info: String,
}

pub(super) fn open_capture(
    cfg: CaptureConfig,
    converter: CameraConverter,
) -> Result<Box<dyn RawCapture>, LiveError> {
    let kind = CString::new(cfg.kind).map_err(|_| LiveError::Invalid("invalid capture kind"))?;
    let target =
        CString::new(cfg.target).map_err(|_| LiveError::Invalid("invalid capture target"))?;
    let mut err_buf = [0 as c_char; 256];
    // SAFETY: valid CStrings and stack error buffer.
    let ptr = unsafe {
        le_linux_capture_open(
            kind.as_ptr(),
            target.as_ptr(),
            cfg.fd as c_int,
            cfg.fps as c_int,
            converter,
            err_buf.as_mut_ptr(),
            err_buf.len(),
        )
    };
    if ptr.is_null() {
        // SAFETY: err_buf is NUL-terminated by snprintf.
        let msg = unsafe { CStr::from_ptr(err_buf.as_ptr()) }
            .to_string_lossy()
            .into_owned();
        return Err(LiveError::Backend(msg));
    }
    // SAFETY: ptr is non-null and le_linux_capture_info returns a static/owned NUL-terminated buffer.
    let info = unsafe { CStr::from_ptr(le_linux_capture_info(ptr)) }
        .to_string_lossy()
        .into_owned();
    Ok(Box::new(LinuxCapture {
        inner: Mutex::new(Some(RawCap(ptr))),
        info,
    }))
}

impl RawCapture for LinuxCapture {
    fn close(&self) -> Result<(), LiveError> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        *g = None;
        Ok(())
    }

    fn next_frame(&self, timeout_ms: i64) -> Result<Option<RawFrame>, LiveError> {
        let g = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("capture"))?;
        let Some(raw) = g.as_ref() else {
            return Err(LiveError::Closed("capture"));
        };
        let mut data_ptr: *mut u8 = ptr::null_mut();
        let mut owned: c_int = 0;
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
                &raw mut data_ptr,
                &raw mut owned,
                &raw mut w,
                &raw mut h,
                &raw mut stride,
                &raw mut pts_us,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        let data = NonNull::new(data_ptr).map(|ptr| BgraData {
            ptr,
            len: 0,
            owned: owned != 0,
        });
        if rc < 0 {
            // SAFETY: err_buf is NUL-terminated by snprintf.
            let msg = unsafe { CStr::from_ptr(err_buf.as_ptr()) }
                .to_string_lossy()
                .into_owned();
            return Err(LiveError::Backend(msg));
        }
        match rc {
            0 => return Ok(None),
            2 => return Ok(Some(RawFrame::Paused("unavailable"))),
            3 => return Ok(Some(RawFrame::Paused("minimized"))),
            _ => {}
        }
        let mut data = data.ok_or(LiveError::Invalid("missing BGRA capture buffer"))?;
        data.len =
            bgra_len(w, h, stride).ok_or(LiveError::Invalid("invalid BGRA capture dimensions"))?;
        Ok(Some(RawFrame::Bgra(BgraFrame {
            width: w.into(),
            height: h.into(),
            stride: stride.into(),
            pts_us,
            data,
            color_info: self.info.clone(),
        })))
    }

    fn backend_info(&self) -> Result<String, LiveError> {
        Ok(self.info.clone())
    }
}

fn bgra_len(width: c_int, height: c_int, stride: c_int) -> Option<usize> {
    let (width, height, stride) = (
        usize::try_from(width).ok()?,
        usize::try_from(height).ok()?,
        usize::try_from(stride).ok()?,
    );
    if width == 0 || height == 0 || stride < width.checked_mul(4)? {
        return None;
    }
    stride
        .checked_mul(height)
        .filter(|&len| isize::try_from(len).is_ok())
}

pub(super) struct BgraData {
    ptr: NonNull<u8>,
    len: usize,
    owned: bool,
}

// SAFETY: BgraData is only accessed while the owning Capture mutex holds exclusive frame lifetime.
unsafe impl Send for BgraData {}

impl AsRef<[u8]> for BgraData {
    fn as_ref(&self) -> &[u8] {
        // SAFETY: the shim guarantees ptr is readable for len bytes until drop or next capture call.
        unsafe { std::slice::from_raw_parts(self.ptr.as_ptr(), self.len) }
    }
}

impl Drop for BgraData {
    fn drop(&mut self) {
        if self.owned {
            // SAFETY: owned buffers were allocated for transfer to us and freed only once.
            unsafe { le_capture_free_bytes(self.ptr.as_ptr()) }
        }
    }
}

#[repr(C)]
pub struct CameraConverter {
    pub open_mjpeg: unsafe extern "C" fn() -> *mut c_void,
    pub mjpeg: unsafe extern "C" fn(
        *mut c_void,
        *const u8,
        usize,
        *mut *mut u8,
        *mut c_int,
        *mut c_int,
    ) -> c_int,
    pub close_mjpeg: unsafe extern "C" fn(*mut c_void),
    pub open_yuyv: unsafe extern "C" fn(c_int, c_int, c_int, c_int) -> *mut c_void,
    pub yuyv:
        unsafe extern "C" fn(*mut c_void, *const u8, c_int, c_int, c_int, *mut *mut u8) -> c_int,
    pub close_yuyv: unsafe extern "C" fn(*mut c_void),
}

#[cfg(test)]
mod tests {
    use super::bgra_len;

    #[test]
    fn rejects_invalid_bgra_dimensions_and_stride() {
        for (w, h, stride) in [
            (0, 2, 16),
            (1, -1, 16),
            (1, 2, -1),
            (1, 2, 0),
            (5, 2, 16),
            (i32::MAX, 2, i32::MAX),
        ] {
            assert_eq!(bgra_len(w, h, stride), None);
        }
        assert_eq!(bgra_len(3, 2, 16), Some(32));
    }
}
