#[allow(
    unsafe_code,
    unsafe_op_in_unsafe_fn,
    clippy::undocumented_unsafe_blocks,
    clippy::redundant_clone,
    unreachable_patterns,
    clippy::all,
    clippy::unwrap_used,
    clippy::expect_used
)]
mod mygo;

mod audio;
mod capture;
mod error;
mod ffmpeg;

use error::LiveError;
use std::sync::Arc;

use mygo::{
    AudioApp, Buffer, CaptureConfig, CodecInventory, EncodedPacket, Engine, Error, LiveAudio,
    LiveAudioConfig, OpusPacket, VideoCapture, VideoDecoder, VideoDecoderConfig, VideoEncoder,
    VideoEncoderConfig, YUVFrame,
};

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    Ok(Arc::new(LiveEngine))
}

struct LiveEngine;

impl Engine for LiveEngine {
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

    fn audio_apps(&self, exclude_pid: u32) -> Result<Vec<AudioApp>, Error> {
        Ok(app_audio_capture::audio_apps(exclude_pid)
            .map_err(LiveError::from)?
            .into_iter()
            .map(|app| AudioApp {
                pid: app.pid,
                id: app.id,
                name: app.name,
                active: app.active,
            })
            .collect())
    }

    fn open_video_encoder(&self, cfg: VideoEncoderConfig) -> Result<Arc<dyn VideoEncoder>, Error> {
        let enc = ffmpeg::Encoder::open(cfg)?;
        Ok(Arc::new(enc))
    }

    fn open_video_decoder(&self, cfg: VideoDecoderConfig) -> Result<Arc<dyn VideoDecoder>, Error> {
        let dec = ffmpeg::Decoder::open(cfg)?;
        Ok(Arc::new(dec))
    }

    fn open_capture(&self, cfg: CaptureConfig) -> Result<Arc<dyn VideoCapture>, Error> {
        Ok(Arc::new(capture::Capture::open(cfg)?))
    }

    fn open_live_audio(&self, cfg: LiveAudioConfig) -> Result<Arc<dyn LiveAudio>, Error> {
        let audio = audio::Session::open(cfg)?;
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
        Ok(ffmpeg::convert_bgra_to_i420(
            width,
            height,
            stride,
            &data,
            target_height,
        )?)
    }
}

impl From<LiveError> for Error {
    fn from(err: LiveError) -> Self {
        Error::other(err)
    }
}

impl LiveAudio for audio::Session {
    fn close(&self) -> Result<(), Error> {
        Ok(self.close()?)
    }
    fn next_packet(&self, timeout_ms: i64) -> Result<OpusPacket, Error> {
        Ok(self.next_packet(timeout_ms)?)
    }
}

impl VideoEncoder for ffmpeg::Encoder {
    fn close(&self) -> Result<(), Error> {
        Ok(self.close()?)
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
        Ok(self.encode_bgra(width, height, stride, &data, pts_us, force_keyframe)?)
    }
    fn encode_i420(
        &self,
        width: i64,
        height: i64,
        data: Buffer,
        pts_us: i64,
        force_keyframe: bool,
    ) -> Result<Vec<EncodedPacket>, Error> {
        Ok(self.encode_i420(width, height, data.bytes(), pts_us, force_keyframe)?)
    }
}

impl VideoDecoder for ffmpeg::Decoder {
    fn close(&self) -> Result<(), Error> {
        Ok(self.close()?)
    }
    fn decode(&self, data: Vec<u8>, pts_us: i64) -> Result<Vec<YUVFrame>, Error> {
        Ok(self.decode(&data, pts_us)?)
    }
}
