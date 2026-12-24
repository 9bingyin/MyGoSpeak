use super::sys::{
    le_has_decoder, le_has_encoder, le_has_hw_decoder, le_probe_decoder, le_probe_device,
    le_probe_encoder,
};
use crate::mygo::{CodecInventory, HardwareGroup};
use std::ffi::{CStr, CString};

const GROUPS: &[&str] = &[
    "nvenc",
    "amf",
    "qsv",
    "mf",
    "d3d11va",
    "dxva2",
    "videotoolbox",
    "vaapi",
];

type Sample = (&'static CStr, &'static CStr, &'static [u8]);
const H264: Sample = (c"H264", c"h264", include_bytes!("probe.h264"));
const HEVC: Sample = (c"H265", c"hevc", include_bytes!("probe.hevc"));
const AV1: Sample = (c"AV1", c"av1", include_bytes!("probe.obu"));
const VP8: Sample = (c"VP8", c"vp8", include_bytes!("probe.vp8"));
const VP9: Sample = (c"VP9", c"vp9", include_bytes!("probe.vp9"));

fn software(
    names: &[&str],
    has: unsafe extern "C" fn(*const std::ffi::c_char) -> i32,
) -> Vec<String> {
    names
        .iter()
        .filter_map(|&name| {
            let c = CString::new(name).ok()?;
            // SAFETY: the lookup only reads the NUL-terminated name.
            (unsafe { has(c.as_ptr()) } != 0).then(|| name.to_owned())
        })
        .collect()
}

pub fn probe_codecs(group: &str) -> CodecInventory {
    let enumerate = group.is_empty();
    let mut inv = CodecInventory::default();
    if enumerate {
        inv.h264_encoders = software(&["libx264"], le_has_encoder);
        inv.h265_encoders = software(&["libx265"], le_has_encoder);
        inv.av1_encoders = software(&["libsvtav1", "libaom-av1"], le_has_encoder);
        inv.h264_decoders = software(&["h264"], le_has_decoder);
        inv.h265_decoders = software(&["hevc"], le_has_decoder);
        // FFmpeg's native "av1" decoder requires a hardware acceleration context.
        inv.av1_decoders = software(&["libdav1d"], le_has_decoder);
        inv.vp8_decoders = software(&["vp8"], le_has_decoder);
        inv.vp9_decoders = software(&["vp9"], le_has_decoder);
    }
    for &name in GROUPS {
        if !enumerate && group != name {
            continue;
        }
        let Ok(device) = CString::new(name) else {
            continue;
        };
        // Encoder-only backends select their own adapter when opening the codec.
        let uses_device = matches!(name, "d3d11va" | "dxva2" | "videotoolbox" | "vaapi");
        // SAFETY: only the dedicated worker opens its device, using a static group name.
        if !enumerate && uses_device && unsafe { le_probe_device(device.as_ptr()) } == 0 {
            break;
        }
        let mut candidates = HardwareGroup::default();
        for ((codec, base, sample), encoders, decoders) in [
            (H264, Some(&mut inv.h264_encoders), &mut inv.h264_decoders),
            (HEVC, Some(&mut inv.h265_encoders), &mut inv.h265_decoders),
            (AV1, Some(&mut inv.av1_encoders), &mut inv.av1_decoders),
            (VP8, None, &mut inv.vp8_decoders),
            (VP9, None, &mut inv.vp9_decoders),
        ] {
            let backend = format!("{}_{name}", base.to_string_lossy());
            let Ok(c) = CString::new(backend.as_str()) else {
                continue;
            };
            // SAFETY: strings and the complete sample remain valid for these synchronous calls.
            unsafe {
                let encode = encoders.filter(|_| le_has_encoder(c.as_ptr()) != 0);
                let decode = uses_device && le_has_hw_decoder(base.as_ptr(), device.as_ptr()) != 0;
                if enumerate {
                    if encode.is_some() {
                        candidates
                            .encoders
                            .push(codec.to_string_lossy().into_owned());
                    }
                    if decode {
                        candidates
                            .decoders
                            .push(codec.to_string_lossy().into_owned());
                    }
                    continue;
                }
                if let Some(encoders) =
                    encode.filter(|_| le_probe_encoder(codec.as_ptr(), c.as_ptr()) != 0)
                {
                    encoders.push(backend.clone());
                }
                if decode
                    && le_probe_decoder(codec.as_ptr(), c.as_ptr(), sample.as_ptr(), sample.len())
                        != 0
                {
                    decoders.push(backend);
                }
            }
        }
        if !candidates.encoders.is_empty() || !candidates.decoders.is_empty() {
            inv.hardware_groups.push(HardwareGroup {
                name: name.to_owned(),
                ..candidates
            });
        }
    }
    inv
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{error::LiveError, ffmpeg::Decoder, mygo::VideoDecoderConfig};

    #[cfg(target_os = "windows")]
    #[test]
    #[ignore = "requires D3D11VA H.264 and NV12 to shared BGRA video processing"]
    fn d3d11va_reuses_texture_until_cpu_fallback() -> Result<(), LiveError> {
        let decoder = Decoder::open(VideoDecoderConfig {
            codec: "H264".into(),
            backend: "h264_d3d11va".into(),
            share_texture: true,
        })?;
        let first = decoder.decode(H264.2, 1, &mut [])?;
        assert!(first.has_frame && first.shared_handle != 0 && first.shared_id != 0);
        assert_eq!((first.width, first.height), (256, 144));
        let next = decoder.decode(H264.2, 2, &mut [])?;
        assert_eq!(next.shared_handle, first.shared_handle);
        assert_eq!(next.shared_id, first.shared_id);
        assert_eq!(next.pts_us, 2);

        decoder.set_share_texture(false)?;
        let pending = decoder.decode(H264.2, 3, &mut [])?;
        assert!(!pending.has_frame && pending.required_bytes > 0);
        let cpu = decoder.drain(&mut vec![0; pending.required_bytes as usize])?;
        assert!(cpu.has_frame && cpu.shared_handle == 0 && cpu.shared_id == 0);
        assert_eq!(cpu.pts_us, 3);
        Ok(())
    }

    #[test]
    fn samples_decode_but_software_output_never_passes_a_hardware_probe() -> Result<(), LiveError> {
        let inv = probe_codecs("");
        let mut dst = vec![0; 256 * 144 * 3 / 2];
        for ((codec, _, data), decoders) in [
            (H264, inv.h264_decoders),
            (HEVC, inv.h265_decoders),
            (AV1, inv.av1_decoders),
            (VP8, inv.vp8_decoders),
            (VP9, inv.vp9_decoders),
        ] {
            for backend in decoders {
                let decoder = Decoder::open(VideoDecoderConfig {
                    codec: codec.to_string_lossy().into_owned(),
                    backend: backend.clone(),
                    share_texture: true,
                })?;
                let out = decoder.decode(data, 0, &mut dst)?;
                assert!(out.has_frame, "{backend}");
                assert_eq!((out.shared_handle, out.shared_id), (0, 0));
                assert_eq!((out.width, out.height), (256, 144));
                let name = CString::new(backend).map_err(|_| LiveError::Invalid("backend"))?;
                // SAFETY: the C strings and keyframe live through the probe.
                let accepted = unsafe {
                    le_probe_decoder(codec.as_ptr(), name.as_ptr(), data.as_ptr(), data.len())
                };
                assert_eq!(accepted, 0);
            }
        }
        Ok(())
    }
}
