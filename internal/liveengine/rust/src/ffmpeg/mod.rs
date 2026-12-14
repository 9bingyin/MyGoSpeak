mod decoder;
mod encoder;
mod probe;
mod scale;
mod sys;

pub use decoder::Decoder;
pub use encoder::Encoder;
pub use probe::probe_codecs;
pub use scale::convert_bgra_to_i420;

#[cfg(target_os = "linux")]
pub fn camera_converter() -> crate::capture::CameraConverter {
    crate::capture::CameraConverter {
        mjpeg: sys::le_decode_mjpeg_to_bgra,
        open_yuyv: sys::le_yuyv_open,
        yuyv: sys::le_yuyv_convert,
        close_yuyv: sys::le_yuyv_close,
    }
}
