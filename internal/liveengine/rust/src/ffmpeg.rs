use std::ffi::{c_char, c_int, CStr, CString};
use std::ptr;
use std::sync::Mutex;

use crate::mygo::{
    Buffer, CodecInventory, EncodedPacket, Error, VideoDecoder, VideoDecoderConfig, VideoEncoder,
    VideoEncoderConfig, YUVFrame,
};

#[repr(C)]
struct LeEncoder {
    _private: [u8; 0],
}

#[repr(C)]
struct LeDecoder {
    _private: [u8; 0],
}

#[repr(C)]
struct LePacketOut {
    data: *mut u8,
    size: usize,
    pts_us: i64,
    keyframe: c_int,
}

#[repr(C)]
struct LePacketList {
    items: *mut LePacketOut,
    count: usize,
}

#[repr(C)]
struct LeYuvFrameOut {
    is_nv12: c_int,
    width: c_int,
    height: c_int,
    y: *mut u8,
    y_len: usize,
    y_stride: c_int,
    u: *mut u8,
    u_len: usize,
    u_stride: c_int,
    v: *mut u8,
    v_len: usize,
    v_stride: c_int,
    matrix: c_int,
    full_range: c_int,
    pts_us: i64,
}

#[repr(C)]
struct LeYuvList {
    items: *mut LeYuvFrameOut,
    count: usize,
}

extern "C" {
    fn le_has_encoder(name: *const c_char) -> c_int;
    fn le_has_decoder(name: *const c_char) -> c_int;
    fn le_has_hw_type(hw_name: *const c_char) -> c_int;
    fn le_probe_vaapi_available() -> c_int;

    fn le_encoder_open(
        codec: *const c_char,
        backend: *const c_char,
        width: c_int,
        height: c_int,
        fps: c_int,
        kbps: c_int,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeEncoder;
    fn le_encoder_close(enc: *mut LeEncoder);
    fn le_encoder_encode_bgra(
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
    fn le_encoder_encode_i420(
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
    fn le_packet_list_free(list: *mut LePacketList);

    fn le_decoder_open(
        codec: *const c_char,
        backend: *const c_char,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> *mut LeDecoder;
    fn le_decoder_close(dec: *mut LeDecoder);
    fn le_decoder_decode(
        dec: *mut LeDecoder,
        data: *const u8,
        size: usize,
        pts_us: i64,
        out: *mut LeYuvList,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    fn le_yuv_list_free(list: *mut LeYuvList);

    fn le_bgra_to_i420(
        src_w: c_int,
        src_h: c_int,
        src_stride: c_int,
        src_data: *const u8,
        target_height: c_int,
        out: *mut LeYuvFrameOut,
        err_buf: *mut c_char,
        err_cap: usize,
    ) -> c_int;
    fn le_yuv_frame_free(f: *mut LeYuvFrameOut);
}

fn c_err_string(buf: &[c_char]) -> String {
    // SAFETY: buf is always NUL-terminated by snprintf in C shim.
    unsafe { CStr::from_ptr(buf.as_ptr()) }
        .to_string_lossy()
        .into_owned()
}

fn has_encoder(name: &str) -> bool {
    let Ok(c) = CString::new(name) else {
        return false;
    };
    // SAFETY: c is a valid NUL-terminated string.
    unsafe { le_has_encoder(c.as_ptr()) != 0 }
}

fn has_decoder(name: &str) -> bool {
    let Ok(c) = CString::new(name) else {
        return false;
    };
    // SAFETY: c is a valid NUL-terminated string.
    unsafe { le_has_decoder(c.as_ptr()) != 0 }
}

fn has_hw_type(name: &str) -> bool {
    let Ok(c) = CString::new(name) else {
        return false;
    };
    // SAFETY: c is a valid NUL-terminated string.
    unsafe { le_has_hw_type(c.as_ptr()) != 0 }
}

pub fn probe_codecs(software_only: bool, disable_openh264: bool) -> CodecInventory {
    let vaapi_ok = if cfg!(target_os = "linux") && !software_only {
        // SAFETY: stateless probe into libavutil hwdevice.
        unsafe { le_probe_vaapi_available() != 0 }
    } else {
        false
    };

    let push_enc = |out: &mut Vec<String>, names: &[&str]| {
        for &n in names {
            if n.ends_with("_vaapi") && !vaapi_ok {
                continue;
            }
            if has_encoder(n) {
                out.push(n.to_string());
            }
        }
    };

    let push_hw_dec = |out: &mut Vec<String>, base_codec: &str, prefix: &str| {
        if software_only || !has_decoder(base_codec) {
            return;
        }
        if cfg!(target_os = "windows") {
            if has_hw_type("d3d11va") {
                out.push(format!("{prefix}_d3d11va"));
            }
            if base_codec != "av1" && has_hw_type("dxva2") {
                out.push(format!("{prefix}_dxva2"));
            }
        } else if cfg!(target_os = "macos") {
            if has_hw_type("videotoolbox") {
                out.push(format!("{prefix}_videotoolbox"));
            }
        } else if cfg!(target_os = "linux") && vaapi_ok {
            out.push(format!("{prefix}_vaapi"));
        }
    };

    let mut inv = CodecInventory {
        h264_encoders: Vec::new(),
        h264_decoders: Vec::new(),
        h265_encoders: Vec::new(),
        h265_decoders: Vec::new(),
        av1_encoders: Vec::new(),
        av1_decoders: Vec::new(),
    };

    // H.264
    if !software_only {
        push_enc(
            &mut inv.h264_encoders,
            &[
                "h264_nvenc",
                "h264_amf",
                "h264_qsv",
                "h264_mf",
                "h264_videotoolbox",
                "h264_vaapi",
            ],
        );
    }
    if !disable_openh264 {
        push_enc(&mut inv.h264_encoders, &["libopenh264"]);
    }
    push_enc(&mut inv.h264_encoders, &["libx264"]);

    push_hw_dec(&mut inv.h264_decoders, "h264", "h264");
    if !disable_openh264 && has_decoder("libopenh264") {
        inv.h264_decoders.push("libopenh264".to_string());
    }
    if has_decoder("h264") {
        inv.h264_decoders.push("h264".to_string());
    }

    // H.265 / HEVC
    if !software_only {
        push_enc(
            &mut inv.h265_encoders,
            &[
                "hevc_nvenc",
                "hevc_amf",
                "hevc_qsv",
                "hevc_mf",
                "hevc_videotoolbox",
                "hevc_vaapi",
            ],
        );
    }
    push_enc(&mut inv.h265_encoders, &["libx265"]);

    push_hw_dec(&mut inv.h265_decoders, "hevc", "hevc");
    if has_decoder("hevc") {
        inv.h265_decoders.push("hevc".to_string());
    }

    // AV1
    if !software_only {
        push_enc(
            &mut inv.av1_encoders,
            &[
                "av1_nvenc",
                "av1_amf",
                "av1_qsv",
                "av1_videotoolbox",
                "av1_vaapi",
            ],
        );
    }
    push_enc(&mut inv.av1_encoders, &["libsvtav1", "libaom-av1"]);

    push_hw_dec(&mut inv.av1_decoders, "av1", "av1");
    if has_decoder("libdav1d") {
        inv.av1_decoders.push("libdav1d".to_string());
    }
    if has_decoder("av1") {
        inv.av1_decoders.push("av1".to_string());
    }

    inv
}

fn yuv_out_to_mygo(f: &LeYuvFrameOut) -> YUVFrame {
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

fn valid_plane(width: i64, height: i64, stride: i64, len: usize) -> bool {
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
) -> Result<YUVFrame, Error> {
    if !valid_plane(width.saturating_mul(4), height, stride, data.len()) {
        return Err(Error::other("invalid BGRA frame dimensions"));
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
        return Err(Error::other(c_err_string(&err_buf)));
    }
    let frame = yuv_out_to_mygo(&out);
    // SAFETY: out was populated by le_bgra_to_i420.
    unsafe { le_yuv_frame_free(&mut out) };
    Ok(frame)
}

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

pub struct FfmpegEncoder {
    inner: Mutex<Option<RawEncoder>>,
}

impl FfmpegEncoder {
    pub fn open(cfg: VideoEncoderConfig) -> Result<Self, Error> {
        let codec = CString::new(cfg.codec).map_err(|_| Error::other("invalid codec"))?;
        let backend = CString::new(cfg.backend).map_err(|_| Error::other("invalid backend"))?;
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
            return Err(Error::other(c_err_string(&err_buf)));
        }
        Ok(Self {
            inner: Mutex::new(Some(RawEncoder(ptr))),
        })
    }
}

fn take_packets(list: &mut LePacketList) -> Vec<EncodedPacket> {
    let mut packets = Vec::with_capacity(list.count);
    if !list.items.is_null() && list.count > 0 {
        // SAFETY: list.items points to list.count initialized LePacketOut entries.
        let items = unsafe { std::slice::from_raw_parts(list.items, list.count) };
        for item in items {
            let data = if item.data.is_null() || item.size == 0 {
                Vec::new()
            } else {
                // SAFETY: item.data is valid for item.size bytes until le_packet_list_free.
                unsafe { std::slice::from_raw_parts(item.data, item.size) }.to_vec()
            };
            packets.push(EncodedPacket {
                data,
                pts_us: item.pts_us,
                keyframe: item.keyframe != 0,
            });
        }
    }
    // SAFETY: frees all C-allocated packet buffers and array.
    unsafe { le_packet_list_free(list) };
    packets
}

impl VideoEncoder for FfmpegEncoder {
    fn close(&self) -> Result<(), Error> {
        let mut guard = self
            .inner
            .lock()
            .map_err(|_| Error::other("encoder lock poisoned"))?;
        *guard = None;
        Ok(())
    }

    fn encode_bgra(
        &self,
        width: i64,
        height: i64,
        stride: i64,
        data: Vec<u8>,
        pts_us: i64,
        force_keyframe: bool,
    ) -> Result<Vec<EncodedPacket>, Error> {
        if !valid_plane(width.saturating_mul(4), height, stride, data.len()) {
            return Err(Error::other("invalid BGRA frame"));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| Error::other("encoder lock poisoned"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(Error::other("encoder closed"));
        };
        let mut out = LePacketList {
            items: ptr::null_mut(),
            count: 0,
        };
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated buffer bounds and exclusive access via Mutex.
        let rc = unsafe {
            le_encoder_encode_bgra(
                raw.0,
                width as c_int,
                height as c_int,
                stride as c_int,
                data.as_ptr(),
                pts_us,
                i32::from(force_keyframe),
                &mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            return Err(Error::other(c_err_string(&err_buf)));
        }
        Ok(take_packets(&mut out))
    }

    fn encode_i420(
        &self,
        width: i64,
        height: i64,
        pixels: Buffer,
        pts_us: i64,
        force_keyframe: bool,
    ) -> Result<Vec<EncodedPacket>, Error> {
        if !(2..=16384).contains(&width)
            || !(2..=16384).contains(&height)
            || width % 2 != 0
            || height % 2 != 0
        {
            return Err(Error::other("invalid I420 frame dimensions"));
        }
        let area = (width * height) as usize;
        let data = pixels.bytes();
        if data.len() < area + area / 2 {
            return Err(Error::other("truncated I420 frame"));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| Error::other("encoder lock poisoned"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(Error::other("encoder closed"));
        };
        let mut out = LePacketList {
            items: ptr::null_mut(),
            count: 0,
        };
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated plane bounds and exclusive access via Mutex.
        let rc = unsafe {
            le_encoder_encode_i420(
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
                &mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            return Err(Error::other(c_err_string(&err_buf)));
        }
        Ok(take_packets(&mut out))
    }
}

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

pub struct FfmpegDecoder {
    inner: Mutex<Option<RawDecoder>>,
}

impl FfmpegDecoder {
    pub fn open(cfg: VideoDecoderConfig) -> Result<Self, Error> {
        let codec = CString::new(cfg.codec).map_err(|_| Error::other("invalid codec"))?;
        let backend = CString::new(cfg.backend).map_err(|_| Error::other("invalid backend"))?;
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
            return Err(Error::other(c_err_string(&err_buf)));
        }
        Ok(Self {
            inner: Mutex::new(Some(RawDecoder(ptr))),
        })
    }
}

impl VideoDecoder for FfmpegDecoder {
    fn close(&self) -> Result<(), Error> {
        let mut guard = self
            .inner
            .lock()
            .map_err(|_| Error::other("decoder lock poisoned"))?;
        *guard = None;
        Ok(())
    }

    fn decode(&self, data: Vec<u8>, pts_us: i64) -> Result<Vec<YUVFrame>, Error> {
        let guard = self
            .inner
            .lock()
            .map_err(|_| Error::other("decoder lock poisoned"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(Error::other("decoder closed"));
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
            return Err(Error::other(c_err_string(&err_buf)));
        }
        let mut frames = Vec::with_capacity(out.count);
        if !out.items.is_null() && out.count > 0 {
            // SAFETY: out.items has out.count initialized items.
            let items = unsafe { std::slice::from_raw_parts(out.items, out.count) };
            for item in items {
                frames.push(yuv_out_to_mygo(item));
            }
        }
        // SAFETY: frees C-allocated YUV planes and array.
        unsafe { le_yuv_list_free(&mut out) };
        Ok(frames)
    }
}
