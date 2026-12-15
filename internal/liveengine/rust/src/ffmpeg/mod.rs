mod decoder;
mod encoder;
mod probe;
mod scale;
mod sys;

pub use decoder::Decoder;
pub use encoder::Encoder;
pub use probe::probe_codecs;
pub use scale::Scaler;

#[cfg(target_os = "linux")]
pub fn camera_converter() -> crate::capture::CameraConverter {
    crate::capture::CameraConverter {
        open_mjpeg: sys::le_mjpeg_open,
        mjpeg: sys::le_mjpeg_decode,
        close_mjpeg: sys::le_mjpeg_close,
        open_yuyv: sys::le_yuyv_open,
        yuyv: sys::le_yuyv_convert,
        close_yuyv: sys::le_yuyv_close,
    }
}
