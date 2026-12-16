use super::sys::{le_has_decoder, le_has_encoder, le_has_hw_type, le_probe_vaapi_available};
use crate::mygo::CodecInventory;
use std::ffi::CString;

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
