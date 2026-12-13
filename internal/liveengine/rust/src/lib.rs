#![deny(clippy::unwrap_used, clippy::expect_used)]

#[allow(
    unsafe_code,
    unreachable_patterns,
    clippy::all,
    clippy::unwrap_used,
    clippy::expect_used
)]
mod mygo;

#[cfg(target_os = "linux")]
mod capture_linux;
#[cfg(not(any(target_os = "linux", target_os = "windows")))]
mod capture_other;
#[cfg(target_os = "windows")]
mod capture_windows;
mod ffmpeg;
mod live_audio;

use std::sync::Arc;

use mygo::{
    AudioApp, CaptureConfig, CodecInventory, Engine, Error, LiveAudio, LiveAudioConfig,
    VideoCapture, VideoDecoder, VideoDecoderConfig, VideoEncoder, VideoEncoderConfig, YUVFrame,
};

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    Ok(Arc::new(NativeLiveEngine))
}

struct NativeLiveEngine;

impl Engine for NativeLiveEngine {
    fn close(&self) -> Result<(), Error> {
        Ok(())
    }

    fn probe_codecs(
        &self,
        software_only: bool,
        disable_openh264: bool,
    ) -> Result<CodecInventory, Error> {
        Ok(ffmpeg::probe_codecs(software_only, disable_openh264))
    }

    fn list_audio_apps(&self, exclude_pid: u32) -> Result<Vec<AudioApp>, Error> {
        live_audio::list_audio_apps(exclude_pid)
    }

    fn open_video_encoder(&self, cfg: VideoEncoderConfig) -> Result<Arc<dyn VideoEncoder>, Error> {
        let enc = ffmpeg::FfmpegEncoder::open(cfg)?;
        Ok(Arc::new(enc))
    }

    fn open_video_decoder(&self, cfg: VideoDecoderConfig) -> Result<Arc<dyn VideoDecoder>, Error> {
        let dec = ffmpeg::FfmpegDecoder::open(cfg)?;
        Ok(Arc::new(dec))
    }

    fn open_capture(&self, cfg: CaptureConfig) -> Result<Arc<dyn VideoCapture>, Error> {
        #[cfg(target_os = "windows")]
        let cap = capture_windows::open_capture(cfg)?;
        #[cfg(target_os = "linux")]
        let cap = capture_linux::open_capture(cfg)?;
        #[cfg(not(any(target_os = "linux", target_os = "windows")))]
        let cap = capture_other::open_capture(cfg)?;
        Ok(Arc::new(cap))
    }

    fn open_live_audio(&self, cfg: LiveAudioConfig) -> Result<Arc<dyn LiveAudio>, Error> {
        let audio = live_audio::NativeLiveAudio::open(cfg)?;
        Ok(Arc::new(audio))
    }

    fn convert_bgra_to_i420(
        &self,
        width: i64,
        height: i64,
        stride: i64,
        data: Vec<u8>,
        target_height: i64,
    ) -> Result<YUVFrame, Error> {
        ffmpeg::convert_bgra_to_i420(width, height, stride, &data, target_height)
    }
}
