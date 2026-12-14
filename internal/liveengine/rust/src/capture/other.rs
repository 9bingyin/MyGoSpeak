use super::RawCapture;
use crate::{error::LiveError, mygo::CaptureConfig};

pub(super) fn open_capture(_cfg: CaptureConfig) -> Result<Box<dyn RawCapture>, LiveError> {
    Err(LiveError::Invalid(
        "native capture on this platform is handled by Go ScreenCaptureKit",
    ))
}
