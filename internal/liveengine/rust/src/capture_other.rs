#![cfg(not(any(target_os = "linux", target_os = "windows")))]

use crate::mygo::{CaptureConfig, CapturedFrame, Error, VideoCapture};

pub struct NativeCapture;

pub fn open_capture(_cfg: CaptureConfig) -> Result<NativeCapture, Error> {
    Err(Error::other(
        "native capture on this platform is handled by Go ScreenCaptureKit",
    ))
}

impl VideoCapture for NativeCapture {
    fn close(&self) -> Result<(), Error> {
        Ok(())
    }

    fn next_frame(&self, _timeout_ms: i64) -> Result<Option<CapturedFrame>, Error> {
        Err(Error::other("unsupported"))
    }

    fn backend_info(&self) -> Result<String, Error> {
        Ok(String::new())
    }
}
