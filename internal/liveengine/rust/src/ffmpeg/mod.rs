mod decoder;
mod encoder;
mod probe;
mod scale;
mod sys;

pub use decoder::Decoder;
pub use encoder::Encoder;
pub use probe::probe_codecs;
pub use scale::Scaler;

#[cfg(target_os = "windows")]
#[derive(Default)]
pub struct Preview(*mut std::ffi::c_void);

// SAFETY: the engine mutex serializes use of the cache across threads.
#[cfg(target_os = "windows")]
unsafe impl Send for Preview {}

#[cfg(target_os = "windows")]
impl Preview {
    pub fn share(&mut self, frame: &crate::gpu::GpuFrame) -> crate::mygo::YUVFrameInfo {
        let mut out = sys::LeYuvFrameMeta {
            width: frame.width as i32,
            height: frame.height as i32,
            matrix: 1, // Capture produces limited-range BT.709 NV12.
            pts_us: frame.pts_us,
            ..Default::default()
        };
        // SAFETY: frame keeps the single-slice texture alive on a multithread-protected device.
        if unsafe { sys::le_share_nv12(&raw mut self.0, frame.texture_raw(), 0, &raw mut out) } == 0
        {
            return crate::mygo::YUVFrameInfo {
                shared_error: out.shared_error,
                ..Default::default()
            };
        }
        scale::yuv_frame_info(&out)
    }
}

#[cfg(target_os = "windows")]
impl Drop for Preview {
    fn drop(&mut self) {
        // SAFETY: the cache is uniquely owned and may be null.
        unsafe { sys::le_share_close(self.0) };
    }
}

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
