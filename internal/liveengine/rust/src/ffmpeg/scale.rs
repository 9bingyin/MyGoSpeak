use super::sys::*;
use crate::{error::LiveError, mygo::YUVFrameInfo};
use std::{
    ffi::{c_char, c_int},
    ptr,
    sync::Mutex,
};

pub(super) fn yuv_frame_info(f: &LeYuvFrameMeta) -> YUVFrameInfo {
    let matrix = match f.matrix {
        0 => "bt601",
        2 => "bt2020",
        _ => "bt709",
    }
    .to_string();
    YUVFrameInfo {
        has_frame: f.has_frame != 0,
        required_bytes: f.required_bytes as i64,
        format: if f.is_nv12 != 0 { "nv12" } else { "i420" }.to_string(),
        width: f.width as i64,
        height: f.height as i64,
        y_stride: f.y_stride as i64,
        u_stride: f.u_stride as i64,
        v_stride: f.v_stride as i64,
        y_len: f.y_len as i64,
        u_len: f.u_len as i64,
        v_len: f.v_len as i64,
        matrix,
        full_range: f.full_range != 0,
        pts_us: f.pts_us,
    }
}

pub(super) fn valid_plane(width: i64, height: i64, stride: i64, len: usize) -> bool {
    width > 0
        && (1..=i64::from(c_int::MAX)).contains(&height)
        && stride >= width
        && stride <= i64::from(c_int::MAX)
        && height as usize <= len / stride as usize
}

struct RawScaler(*mut LeScaler);
// SAFETY: LeScaler is accessed exclusively under Mutex.
unsafe impl Send for RawScaler {}

impl Drop for RawScaler {
    fn drop(&mut self) {
        if !self.0.is_null() {
            // SAFETY: owns self.0 exclusively.
            unsafe { le_scaler_close(self.0) };
            self.0 = ptr::null_mut();
        }
    }
}

/// Reusable SwsContext holder for zero-allocation BGRA -> I420 conversion.
pub struct Scaler {
    inner: Mutex<RawScaler>,
}

impl Scaler {
    pub fn new() -> Result<Self, LiveError> {
        // SAFETY: allocates an opaque LeScaler.
        let ptr = unsafe { le_scaler_open() };
        if ptr.is_null() {
            return Err(LiveError::Backend("failed to allocate scaler".to_string()));
        }
        Ok(Self {
            inner: Mutex::new(RawScaler(ptr)),
        })
    }

    pub fn convert_bgra_to_i420_into(
        &self,
        width: i64,
        height: i64,
        stride: i64,
        data: &[u8],
        target_height: i64,
        dst: &mut [u8],
    ) -> Result<YUVFrameInfo, LiveError> {
        if !valid_plane(width.saturating_mul(4), height, stride, data.len()) {
            return Err(LiveError::Invalid("invalid BGRA frame dimensions"));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("scaler"))?;
        let mut out = LeYuvFrameMeta::default();
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated source bounds and writable destination slice under Mutex.
        let rc = unsafe {
            le_scaler_bgra_to_i420_into(
                guard.0,
                width as c_int,
                height as c_int,
                stride as c_int,
                data.as_ptr(),
                target_height as c_int,
                dst.as_mut_ptr(),
                dst.len(),
                &mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        Ok(yuv_frame_info(&out))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn plane_accepts_exact_and_padded_rows() {
        assert!(valid_plane(12, 2, 12, 24));
        assert!(valid_plane(12, 2, 16, 32));
        assert!(valid_plane(
            1,
            1,
            i64::from(c_int::MAX),
            c_int::MAX as usize
        ));
    }

    #[test]
    fn plane_rejects_invalid_geometry_and_truncated_storage() {
        for (width, height, stride, len) in [
            (0, 2, 16, 32),
            (12, -1, 16, 32),
            (12, 2, 0, 32),
            (12, 2, 11, 32),
            (12, 2, 16, 31),
            (1, 1, i64::from(c_int::MAX) + 1, usize::MAX),
            (1, i64::from(c_int::MAX) + 1, 1, usize::MAX),
        ] {
            assert!(!valid_plane(width, height, stride, len));
        }
    }

    #[test]
    fn narrow_conversion_respects_destination_and_chroma_boundaries() -> Result<(), LiveError> {
        let scaler = Scaler::new()?;
        let src = [0; 6 * 180 * 4 + 64];
        for width in [2, 4, 6] {
            let len = width * 180 * 3 / 2;
            let mut dst = vec![0xab; len + 64];
            let frame = scaler.convert_bgra_to_i420_into(
                width as i64,
                180,
                (width * 4) as i64,
                &src,
                0,
                &mut dst[..len],
            )?;
            assert!(frame.has_frame);
            assert!(dst[width * 180..len].iter().all(|&v| v == 128));
            assert_eq!(&dst[len..], &[0xab; 64]);
        }
        Ok(())
    }

    #[test]
    fn bgra_rejects_truncated_frames_and_overflowing_row_width() -> Result<(), LiveError> {
        let scaler = Scaler::new()?;
        let data = [0; 32];
        let mut dst = [0; 64];
        assert!(matches!(
            scaler.convert_bgra_to_i420_into(4, 3, 16, &data, 0, &mut dst),
            Err(LiveError::Invalid(_))
        ));
        assert!(matches!(
            scaler.convert_bgra_to_i420_into(i64::MAX, 1, 16, &data, 0, &mut dst),
            Err(LiveError::Invalid(_))
        ));
        Ok(())
    }
}
