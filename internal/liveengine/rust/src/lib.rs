#[allow(
    unsafe_code,
    unsafe_op_in_unsafe_fn,
    unreachable_patterns,
    unused_lifetimes,
    unused_qualifications,
    nonstandard_style,
    clippy::all,
    clippy::pedantic,
    clippy::nursery,
    clippy::restriction
)]
mod mygo;

mod audio;
mod capture;
mod error;
mod ffmpeg;
mod gpu;

use error::LiveError;
use std::sync::Arc;

use mygo::{
    AudioApp, Buffer, CaptureConfig, CodecInventory, EncodedBatch, Engine, Error, LiveAudio,
    LiveAudioConfig, OpusPacketInfo, VideoCapture, VideoDecoder, VideoDecoderConfig, VideoEncoder,
    VideoEncoderConfig, YUVFrameInfo,
};

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    Ok(Arc::new(LiveEngine {
        scaler: ffmpeg::Scaler::new()?,
        #[cfg(target_os = "windows")]
        preview: std::sync::Mutex::new(Some(ffmpeg::Preview::default())),
        gpu_frames: Arc::new(gpu::GpuFrameStore::new()),
    }))
}

struct LiveEngine {
    scaler: ffmpeg::Scaler,
    #[cfg(target_os = "windows")]
    preview: std::sync::Mutex<Option<ffmpeg::Preview>>,
    gpu_frames: Arc<gpu::GpuFrameStore>,
}

fn input_bytes<'a>(buf: &'a Buffer, len: i64, dst: &Buffer) -> Result<&'a [u8], LiveError> {
    let n = usize::try_from(len).map_err(|_| LiveError::Invalid("negative buffer length"))?;
    let input = buf
        .bytes()
        .get(..n)
        .ok_or(LiveError::Invalid("buffer length exceeds capacity"))?;
    // The caller will borrow all of dst mutably while reading this prefix.
    if overlaps(input, dst.bytes()) {
        return Err(LiveError::Invalid("input and output buffers overlap"));
    }
    Ok(input)
}

fn overlaps(a: &[u8], b: &[u8]) -> bool {
    !a.is_empty()
        && !b.is_empty()
        && a.as_ptr_range().start < b.as_ptr_range().end
        && b.as_ptr_range().start < a.as_ptr_range().end
}

#[test]
fn buffer_overlap_includes_partial_aliases_but_not_adjacent_ranges() {
    let buf = [0; 8];
    assert!(overlaps(&buf, &buf));
    assert!(overlaps(&buf[..5], &buf[4..]));
    assert!(overlaps(&buf[4..], &buf[..5]));
    assert!(!overlaps(&buf[..4], &buf[4..]));
    assert!(!overlaps(&buf, &buf[2..2]));
}

impl Engine for LiveEngine {
    fn close(&self) -> Result<(), Error> {
        #[cfg(target_os = "windows")]
        self.preview
            .lock()
            .map_err(|_| LiveError::LockPoisoned("preview"))?
            .take();
        Ok(())
    }

    fn probe_codecs(&self, group: String) -> Result<CodecInventory, Error> {
        Ok(ffmpeg::probe_codecs(&group))
    }

    fn cameras(&self) -> Result<Vec<mygo::CameraDevice>, Error> {
        #[cfg(any(target_os = "windows", target_os = "macos"))]
        return Ok(capture::cameras()?);
        #[cfg(not(any(target_os = "windows", target_os = "macos")))]
        Err(LiveError::Invalid("native camera enumeration unavailable").into())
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
        let enc = ffmpeg::Encoder::open(cfg, Arc::clone(&self.gpu_frames))?;
        Ok(Arc::new(enc))
    }

    fn open_video_decoder(&self, cfg: VideoDecoderConfig) -> Result<Arc<dyn VideoDecoder>, Error> {
        let dec = ffmpeg::Decoder::open(cfg)?;
        Ok(Arc::new(dec))
    }

    fn open_capture(&self, cfg: CaptureConfig) -> Result<Arc<dyn VideoCapture>, Error> {
        Ok(Arc::new(capture::Capture::open(
            cfg,
            Arc::clone(&self.gpu_frames),
        )?))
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
        src: Buffer,
        src_len: i64,
        target_height: i64,
        mut dst: Buffer,
    ) -> Result<YUVFrameInfo, Error> {
        let data = input_bytes(&src, src_len, &dst)?;
        Ok(self.scaler.convert_bgra_to_i420_into(
            width,
            height,
            stride,
            data,
            target_height,
            dst.bytes_mut(),
        )?)
    }

    #[cfg(target_os = "windows")]
    fn share_gpu_frame(&self, gpu_frame_id: i64) -> Result<YUVFrameInfo, Error> {
        let frame = self.gpu_frames.get(gpu_frame_id)?;
        let mut guard = self
            .preview
            .lock()
            .map_err(|_| LiveError::LockPoisoned("preview"))?;
        let preview = guard.as_mut().ok_or(LiveError::Closed("engine"))?;
        Ok(preview.share(&frame))
    }

    #[cfg(not(target_os = "windows"))]
    fn share_gpu_frame(&self, _gpu_frame_id: i64) -> Result<YUVFrameInfo, Error> {
        Ok(YUVFrameInfo::default())
    }

    fn reset_gpu_preview(&self) -> Result<(), Error> {
        #[cfg(target_os = "windows")]
        {
            let mut guard = self
                .preview
                .lock()
                .map_err(|_| LiveError::LockPoisoned("preview"))?;
            *guard.as_mut().ok_or(LiveError::Closed("engine"))? = ffmpeg::Preview::default();
        }
        Ok(())
    }

    fn read_gpu_frame(&self, gpu_frame_id: i64, mut dst: Buffer) -> Result<YUVFrameInfo, Error> {
        Ok(self.gpu_frames.read_nv12(gpu_frame_id, dst.bytes_mut())?)
    }

    fn release_gpu_frame(&self, gpu_frame_id: i64) -> Result<(), Error> {
        Ok(self.gpu_frames.release(gpu_frame_id)?)
    }
}

impl From<LiveError> for Error {
    fn from(err: LiveError) -> Self {
        Self::other(err)
    }
}

impl LiveAudio for audio::Session {
    fn close(&self) -> Result<(), Error> {
        Ok(self.close()?)
    }
    fn next_packet(&self, timeout_ms: i64, mut dst: Buffer) -> Result<OpusPacketInfo, Error> {
        Ok(self.next_packet(timeout_ms, dst.bytes_mut())?)
    }
}

#[derive(Clone, Copy)]
enum PackedYuv<'a> {
    I420(&'a [u8]),
    Nv12(&'a [u8]),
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
        src: Buffer,
        src_len: i64,
        pts_us: i64,
        force_keyframe: bool,
        mut out: Buffer,
    ) -> Result<EncodedBatch, Error> {
        let data = input_bytes(&src, src_len, &out)?;
        Ok(self.encode_bgra(
            width,
            height,
            stride,
            data,
            pts_us,
            force_keyframe,
            out.bytes_mut(),
        )?)
    }
    fn encode_i420(
        &self,
        width: i64,
        height: i64,
        pixels: Buffer,
        pts_us: i64,
        force_keyframe: bool,
        mut out: Buffer,
    ) -> Result<EncodedBatch, Error> {
        Ok(self.encode_yuv(
            width,
            height,
            PackedYuv::I420(input_bytes(&pixels, pixels.len() as i64, &out)?),
            pts_us,
            force_keyframe,
            out.bytes_mut(),
        )?)
    }
    fn encode_nv12(
        &self,
        width: i64,
        height: i64,
        pixels: Buffer,
        pts_us: i64,
        force_keyframe: bool,
        mut out: Buffer,
    ) -> Result<EncodedBatch, Error> {
        Ok(self.encode_yuv(
            width,
            height,
            PackedYuv::Nv12(input_bytes(&pixels, pixels.len() as i64, &out)?),
            pts_us,
            force_keyframe,
            out.bytes_mut(),
        )?)
    }
    fn encode_gpu(
        &self,
        gpu_frame_id: i64,
        pts_us: i64,
        force_keyframe: bool,
        mut out: Buffer,
    ) -> Result<EncodedBatch, Error> {
        Ok(self.encode_gpu(gpu_frame_id, pts_us, force_keyframe, out.bytes_mut())?)
    }
    fn drain(&self, mut out: Buffer) -> Result<EncodedBatch, Error> {
        Ok(self.drain(out.bytes_mut())?)
    }
}

impl VideoDecoder for ffmpeg::Decoder {
    fn set_share_texture(&self, enabled: bool) -> Result<(), Error> {
        Ok(self.set_share_texture(enabled)?)
    }

    fn close(&self) -> Result<(), Error> {
        Ok(self.close()?)
    }
    fn decode(
        &self,
        src: Buffer,
        src_len: i64,
        pts_us: i64,
        mut dst: Buffer,
    ) -> Result<YUVFrameInfo, Error> {
        let data = input_bytes(&src, src_len, &dst)?;
        Ok(self.decode(data, pts_us, dst.bytes_mut())?)
    }
    fn drain(&self, mut dst: Buffer) -> Result<YUVFrameInfo, Error> {
        Ok(self.drain(dst.bytes_mut())?)
    }
}
