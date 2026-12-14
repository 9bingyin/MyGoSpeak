use std::ffi::{CStr, c_char, c_int};

#[repr(C)]
pub(super) struct LeEncoder {
    _private: [u8; 0],
}

#[repr(C)]
pub(super) struct LeDecoder {
    _private: [u8; 0],
}

#[repr(C)]
pub(super) struct LePacketOut {
    pub(super) data: *mut u8,
    pub(super) size: usize,
    pub(super) pts_us: i64,
    pub(super) keyframe: c_int,
}

#[repr(C)]
pub(super) struct LePacketList {
    pub(super) items: *mut LePacketOut,
    pub(super) count: usize,
}

#[repr(C)]
pub(super) struct LeYuvFrameOut {
    pub(super) is_nv12: c_int,
    pub(super) width: c_int,
    pub(super) height: c_int,
    pub(super) y: *mut u8,
    pub(super) y_len: usize,
    pub(super) y_stride: c_int,
    pub(super) u: *mut u8,
    pub(super) u_len: usize,
    pub(super) u_stride: c_int,
    pub(super) v: *mut u8,
    pub(super) v_len: usize,
    pub(super) v_stride: c_int,
    pub(super) matrix: c_int,
    pub(super) full_range: c_int,
    pub(super) pts_us: i64,
}

#[repr(C)]
pub(super) struct LeYuvList {
    pub(super) items: *mut LeYuvFrameOut,
    pub(super) count: usize,
}

unsafe extern "C" {
    pub(super) fn le_has_encoder(name: *const c_char) -> c_int;
    pub(super) fn le_has_decoder(name: *const c_char) -> c_int;
    pub(super) fn le_has_hw_type(hw_name: *const c_char) -> c_int;
    pub(super) fn le_probe_vaapi_available() -> c_int;

    pub(super) fn le_encoder_open(
        codec: *const c_char,
        backend: *const c_char,
        width: c_int,
        height: c_int,
        fps: c_int,
        kbps: c_int,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeEncoder;
    pub(super) fn le_encoder_close(enc: *mut LeEncoder);
    pub(super) fn le_encoder_encode_bgra(
        enc: *mut LeEncoder,
        width: c_int,
        height: c_int,
        stride: c_int,
        data: *const u8,
        pts_us: i64,
        force_keyframe: c_int,
        out: *mut LePacketList,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_encoder_encode_i420(
        enc: *mut LeEncoder,
        width: c_int,
        height: c_int,
        y: *const u8,
        y_stride: c_int,
        u: *const u8,
        u_stride: c_int,
        v: *const u8,
        v_stride: c_int,
        pts_us: i64,
        force_keyframe: c_int,
        out: *mut LePacketList,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_packet_list_free(list: *mut LePacketList);

    pub(super) fn le_decoder_open(
        codec: *const c_char,
        backend: *const c_char,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeDecoder;
    pub(super) fn le_decoder_close(dec: *mut LeDecoder);
    pub(super) fn le_decoder_decode(
        dec: *mut LeDecoder,
        data: *const u8,
        size: usize,
        pts_us: i64,
        out: *mut LeYuvList,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_yuv_list_free(list: *mut LeYuvList);

    pub(super) fn le_bgra_to_i420(
        src_w: c_int,
        src_h: c_int,
        src_stride: c_int,
        src_data: *const u8,
        target_height: c_int,
        out: *mut LeYuvFrameOut,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_yuv_frame_free(f: *mut LeYuvFrameOut);
}

pub(super) fn c_err_string(buf: &[c_char]) -> String {
    // SAFETY: buf is always NUL-terminated by snprintf in C shim.
    unsafe { CStr::from_ptr(buf.as_ptr()) }
        .to_string_lossy()
        .into_owned()
}

#[cfg(target_os = "linux")]
unsafe extern "C" {
    pub(super) fn le_decode_mjpeg_to_bgra(
        src: *const u8,
        size: usize,
        dst: *mut *mut u8,
        w: *mut c_int,
        h: *mut c_int,
    ) -> c_int;
    pub(super) fn le_yuyv_open(
        w: c_int,
        h: c_int,
        bt709: c_int,
        full_range: c_int,
    ) -> *mut std::ffi::c_void;
    pub(super) fn le_yuyv_convert(
        ctx: *mut std::ffi::c_void,
        src: *const u8,
        stride: c_int,
        w: c_int,
        h: c_int,
        dst: *mut *mut u8,
    ) -> c_int;
    pub(super) fn le_yuyv_close(ctx: *mut std::ffi::c_void);
}
