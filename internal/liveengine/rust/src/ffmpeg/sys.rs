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
pub(super) struct LeScaler {
    _private: [u8; 0],
}

#[repr(C)]
pub(super) struct LePacketMeta {
    pub(super) offset: usize,
    pub(super) size: usize,
    pub(super) pts_us: i64,
    pub(super) keyframe: c_int,
}

#[repr(C)]
#[derive(Default)]
pub(super) struct LeYuvFrameMeta {
    pub(super) has_frame: c_int,
    pub(super) required_bytes: usize,
    pub(super) is_nv12: c_int,
    pub(super) width: c_int,
    pub(super) height: c_int,
    pub(super) y_len: usize,
    pub(super) y_stride: c_int,
    pub(super) u_len: usize,
    pub(super) u_stride: c_int,
    pub(super) v_len: usize,
    pub(super) v_stride: c_int,
    pub(super) matrix: c_int,
    pub(super) full_range: c_int,
    pub(super) pts_us: i64,
    pub(super) shared_handle: u64,
    pub(super) shared_id: u64,
    pub(super) shared_error: u32,
}

unsafe extern "C" {
    pub(super) fn le_has_encoder(name: *const c_char) -> c_int;
    pub(super) fn le_has_decoder(name: *const c_char) -> c_int;
    pub(super) fn le_has_hw_decoder(codec: *const c_char, group: *const c_char) -> c_int;
    pub(super) fn le_probe_device(group: *const c_char) -> c_int;
    pub(super) fn le_probe_encoder(codec: *const c_char, backend: *const c_char) -> c_int;
    pub(super) fn le_probe_decoder(
        codec: *const c_char,
        backend: *const c_char,
        data: *const u8,
        size: usize,
    ) -> c_int;

    pub(super) fn le_scaler_open() -> *mut LeScaler;
    pub(super) fn le_scaler_close(scaler: *mut LeScaler);
    pub(super) fn le_scaler_bgra_to_i420_into(
        scaler: *mut LeScaler,
        src_w: c_int,
        src_h: c_int,
        src_stride: c_int,
        src_data: *const u8,
        target_height: c_int,
        dst: *mut u8,
        dst_cap: usize,
        out: *mut LeYuvFrameMeta,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;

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
    pub(super) fn le_encoder_encode_bgra_into(
        enc: *mut LeEncoder,
        width: c_int,
        height: c_int,
        stride: c_int,
        data: *const u8,
        pts_us: i64,
        force_keyframe: c_int,
        out_buf: *mut u8,
        out_cap: usize,
        out_metas: *mut *const LePacketMeta,
        out_count: *mut usize,
        required_bytes: *mut usize,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_encoder_encode_yuv_into(
        enc: *mut LeEncoder,
        width: c_int,
        height: c_int,
        pixels: *const u8,
        pixels_len: usize,
        nv12: c_int,
        pts_us: i64,
        force_keyframe: c_int,
        out_buf: *mut u8,
        out_cap: usize,
        out_metas: *mut *const LePacketMeta,
        out_count: *mut usize,
        required_bytes: *mut usize,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_encoder_drain_into(
        enc: *mut LeEncoder,
        out_buf: *mut u8,
        out_cap: usize,
        out_metas: *mut *const LePacketMeta,
        out_count: *mut usize,
        required_bytes: *mut usize,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;

    pub(super) fn le_decoder_open(
        codec: *const c_char,
        backend: *const c_char,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeDecoder;
    pub(super) fn le_decoder_close(dec: *mut LeDecoder);
    pub(super) fn le_decoder_set_share_texture(dec: *mut LeDecoder, enabled: c_int);
    #[cfg(target_os = "windows")]
    pub(super) fn le_share_close(share: *mut std::ffi::c_void);
    #[cfg(target_os = "windows")]
    pub(super) fn le_share_nv12(
        cache: *mut *mut std::ffi::c_void,
        texture: *mut std::ffi::c_void,
        slice: usize,
        frame: *mut LeYuvFrameMeta,
    ) -> c_int;
    pub(super) fn le_decoder_decode_into(
        dec: *mut LeDecoder,
        data: *const u8,
        size: usize,
        pts_us: i64,
        dst: *mut u8,
        dst_cap: usize,
        out: *mut LeYuvFrameMeta,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    pub(super) fn le_decoder_drain_into(
        dec: *mut LeDecoder,
        dst: *mut u8,
        dst_cap: usize,
        out: *mut LeYuvFrameMeta,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
}

pub(super) fn c_err_string(buf: &[c_char]) -> String {
    // SAFETY: buf is always NUL-terminated by snprintf in C shim.
    unsafe { CStr::from_ptr(buf.as_ptr()) }
        .to_string_lossy()
        .into_owned()
}

#[cfg(any(target_os = "windows", target_os = "macos"))]
unsafe extern "C" {
    pub(super) fn le_encoder_encode_gpu_into(
        enc: *mut LeEncoder,
        device: *mut std::ffi::c_void,
        texture: *mut std::ffi::c_void,
        width: c_int,
        height: c_int,
        pts_us: i64,
        force_keyframe: c_int,
        out_buf: *mut u8,
        out_cap: usize,
        out_metas: *mut *const LePacketMeta,
        out_count: *mut usize,
        required_bytes: *mut usize,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
}

#[cfg(target_os = "linux")]
unsafe extern "C" {
    pub(super) fn le_mjpeg_open() -> *mut std::ffi::c_void;
    pub(super) fn le_mjpeg_decode(
        ctx: *mut std::ffi::c_void,
        src: *const u8,
        size: usize,
        dst: *mut *mut u8,
        w: *mut c_int,
        h: *mut c_int,
    ) -> c_int;
    pub(super) fn le_mjpeg_close(ctx: *mut std::ffi::c_void);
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
