use super::sys::*;
use crate::{error::LiveError, mygo::YUVFrame};
use std::{
    ffi::{c_char, c_int},
    ptr,
};

pub(super) fn yuv_frame(f: &LeYuvFrameOut) -> YUVFrame {
    // SAFETY: slices are valid for the reported lengths while f is alive before free.
    let y = if f.y.is_null() || f.y_len == 0 {
        Vec::new()
    } else {
        unsafe { std::slice::from_raw_parts(f.y, f.y_len) }.to_vec()
    };
    let u = if f.u.is_null() || f.u_len == 0 {
        Vec::new()
    } else {
        unsafe { std::slice::from_raw_parts(f.u, f.u_len) }.to_vec()
    };
    let v = if f.v.is_null() || f.v_len == 0 {
        Vec::new()
    } else {
        unsafe { std::slice::from_raw_parts(f.v, f.v_len) }.to_vec()
    };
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
        && height > 0
        && stride >= width
        && stride <= i32::MAX as i64
        && height <= len as i64 / stride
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
    let frame = yuv_frame(&out);
    // SAFETY: out was populated by le_bgra_to_i420.
    unsafe { le_yuv_frame_free(&mut out) };
    Ok(frame)
}
