use super::sys::*;
use crate::{error::LiveError, mygo::YUVFrame};
use std::{
    ffi::{c_char, c_int},
    ptr,
};

/// # Safety
/// Non-null planes with nonzero lengths must point to initialized data from a
/// successful shim call and remain allocated until this copy returns.
pub(super) unsafe fn yuv_frame(f: &LeYuvFrameOut) -> YUVFrame {
    let copy_plane = |data: *const u8, len| {
        if data.is_null() || len == 0 {
            Vec::new()
        } else {
            // SAFETY: called only for f's planes, which the caller guarantees are readable.
            unsafe { std::slice::from_raw_parts(data, len) }.to_vec()
        }
    };
    let y = copy_plane(f.y, f.y_len);
    let u = copy_plane(f.u, f.u_len);
    let v = copy_plane(f.v, f.v_len);
    let matrix = match f.matrix {
        0 => "bt601",
        2 => "bt2020",
        _ => "bt709",
    }
    .to_string();
    YUVFrame {
        format: if f.is_nv12 != 0 { "nv12" } else { "i420" }.to_string(),
        width: f.width as i64,
        height: f.height as i64,
        y,
        u,
        v,
        y_stride: f.y_stride as i64,
        u_stride: f.u_stride as i64,
        v_stride: f.v_stride as i64,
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

pub fn convert_bgra_to_i420(
    width: i64,
    height: i64,
    stride: i64,
    data: &[u8],
    target_height: i64,
) -> Result<YUVFrame, LiveError> {
    if !valid_plane(width.saturating_mul(4), height, stride, data.len()) {
        return Err(LiveError::Invalid("invalid BGRA frame dimensions"));
    }
    let mut out = LeYuvFrameOut {
        is_nv12: 0,
        width: 0,
        height: 0,
        y: ptr::null_mut(),
        y_len: 0,
        y_stride: 0,
        u: ptr::null_mut(),
        u_len: 0,
        u_stride: 0,
        v: ptr::null_mut(),
        v_len: 0,
        v_stride: 0,
        matrix: 1,
        full_range: 0,
        pts_us: 0,
    };
    let mut err_buf = [0 as c_char; 256];
    // SAFETY: validated buffer bounds; out and err_buf are valid stack allocations.
    let rc = unsafe {
        le_bgra_to_i420(
            width as c_int,
            height as c_int,
            stride as c_int,
            data.as_ptr(),
            target_height as c_int,
            &mut out,
            err_buf.as_mut_ptr(),
            err_buf.len(),
        )
    };
    if rc < 0 {
        return Err(LiveError::Backend(c_err_string(&err_buf)));
    }
    // SAFETY: on success the shim initialized the planes; they are still owned by out.
    let frame = unsafe { yuv_frame(&out) };
    // SAFETY: out was populated by le_bgra_to_i420.
    unsafe { le_yuv_frame_free(&mut out) };
    Ok(frame)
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
    fn bgra_rejects_truncated_frames_and_overflowing_row_width() {
        let data = [0; 32];
        assert!(matches!(
            convert_bgra_to_i420(4, 3, 16, &data, 0),
            Err(LiveError::Invalid(_))
        ));
        assert!(matches!(
            convert_bgra_to_i420(i64::MAX, 1, 16, &data, 0),
            Err(LiveError::Invalid(_))
        ));
    }
}
