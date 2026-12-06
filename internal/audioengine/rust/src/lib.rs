#![deny(unsafe_code)]
#![deny(clippy::unwrap_used, clippy::expect_used)]

#[allow(unsafe_code, clippy::all, clippy::unwrap_used, clippy::expect_used)]
mod mygo;

mod codec;
mod denoise;
mod error;
mod jitter;
mod leveler;
mod mixer;
mod resampler;
mod stats;

use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};
use std::sync::mpsc::{self, Receiver, Sender};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use cpal::traits::{DeviceTrait, HostTrait, StreamTrait};
use cpal::{
    BufferSize, FromSample, Host, Sample, SampleFormat, SizedSample, Stream, StreamConfig,
    SupportedBufferSize, SupportedStreamConfig,
};
use ringbuf::traits::{Consumer, Observer, Producer, Split};
use ringbuf::{HeapCons, HeapProd, HeapRb};

use codec::{MAX_OPUS_FRAME_BYTES, VoiceEncoder};
use denoise::NoiseSuppressor;
use error::AudioError;
use mixer::{FRAME_SAMPLES, SpeakerMixer, TARGET_SAMPLE_RATE};
use mygo::{Buffer, Context, Device, Engine, Error, Stats};
use resampler::MonoResampler;
use stats::AtomicStats;

const CAPTURE_RING_SAMPLES: usize = FRAME_SAMPLES * 16; // 320ms lock-free SPSC ring
const LOW_LATENCY_BUFFER_FRAMES: u32 = 480; // 10ms at 48kHz
const DEFAULT_TARGET_LUFS_X10: i32 = -180;
const NEURAL_VAD_THRESHOLD: f32 = 0.50;
const NEURAL_VAD_MIN_DBFS: f64 = -52.0;
const ENERGY_VAD_THRESHOLD_DBFS: f64 = -42.0;
const VAD_HANGOVER_FRAMES: usize = 15; // 15 * 20ms = 300ms tail

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    NativeAudioEngine::new().map(|engine| Arc::new(engine) as Arc<dyn Engine>)
}

impl From<AudioError> for Error {
    fn from(err: AudioError) -> Self {
        Error::other(err.to_string())
    }
}

enum Command {
    InputDevices(Sender<Result<Vec<Device>, AudioError>>),
    OutputDevices(Sender<Result<Vec<Device>, AudioError>>),
    StartPlayback {
        device_id: String,
        reply: Sender<Result<(), AudioError>>,
    },
    StopPlayback(Sender<Result<(), AudioError>>),
    StartCapture {
        device_id: String,
        reply: Sender<Result<HeapCons<f32>, AudioError>>,
    },
    StopCapture(Sender<Result<(), AudioError>>),
}

struct SharedState {
    mixer: Mutex<SpeakerMixer>,
    stats: AtomicStats,
    output_muted: AtomicBool,
    input_muted: AtomicBool,
    noise_suppression: AtomicBool,
    auto_leveling: AtomicBool,
    target_lufs_x10: AtomicI32,
}

struct CapturePipeline {
    consumer: Option<HeapCons<f32>>,
    denoiser: NoiseSuppressor,
    last_denoise_on: bool,
    encoder: VoiceEncoder,
    frame_scratch: [f32; FRAME_SAMPLES],
    speaking: bool,
    hangover: usize,
}

impl CapturePipeline {
    fn new() -> Result<Self, AudioError> {
        Ok(Self {
            consumer: None,
            denoiser: NoiseSuppressor::new(),
            last_denoise_on: true,
            encoder: VoiceEncoder::new()?,
            frame_scratch: [0.0; FRAME_SAMPLES],
            speaking: false,
            hangover: 0,
        })
    }

    fn attach_consumer(&mut self, consumer: HeapCons<f32>) {
        self.consumer = Some(consumer);
        self.denoiser.reset();
        self.encoder.reset();
        self.speaking = false;
        self.hangover = 0;
    }

    fn detach_consumer(&mut self) {
        self.consumer = None;
        self.speaking = false;
        self.hangover = 0;
    }

    fn pop_frame(&mut self) -> bool {
        let Some(cons) = self.consumer.as_mut() else {
            return false;
        };
        if cons.occupied_len() < FRAME_SAMPLES {
            return false;
        }
        cons.pop_slice(&mut self.frame_scratch) == FRAME_SAMPLES
    }

    fn process_denoise(&mut self, denoise_on: bool, input_muted: bool) -> (f32, f64) {
        if input_muted {
            self.frame_scratch.fill(0.0);
            return (0.0, -120.0);
        }
        if denoise_on && !self.last_denoise_on {
            self.denoiser.reset();
        }
        self.last_denoise_on = denoise_on;

        let vad_prob = if denoise_on {
            self.denoiser.process_in_place(&mut self.frame_scratch)
        } else {
            0.0
        };
        let level_db = rms_dbfs(&self.frame_scratch);
        (vad_prob, level_db)
    }
}

struct NativeAudioEngine {
    cmd_tx: Mutex<Sender<Command>>,
    shared: Arc<SharedState>,
    capture: Mutex<CapturePipeline>,
    pcm_write_scratch: Mutex<Vec<f32>>,
}

impl NativeAudioEngine {
    fn new() -> Result<Self, Error> {
        let shared = Arc::new(SharedState {
            mixer: Mutex::new(SpeakerMixer::new()),
            stats: AtomicStats::new(),
            output_muted: AtomicBool::new(false),
            input_muted: AtomicBool::new(false),
            noise_suppression: AtomicBool::new(true),
            auto_leveling: AtomicBool::new(true),
            target_lufs_x10: AtomicI32::new(DEFAULT_TARGET_LUFS_X10),
        });

        let capture = CapturePipeline::new()?;
        let (cmd_tx, cmd_rx) = mpsc::channel::<Command>();

        let worker_shared = Arc::clone(&shared);
        thread::Builder::new()
            .name("audioengine-ctl".to_string())
            .spawn(move || run_controller(cmd_rx, worker_shared))
            .map_err(|err| AudioError::Backend(format!("spawn audio controller thread: {err}")))?;

        Ok(Self {
            cmd_tx: Mutex::new(cmd_tx),
            shared,
            capture: Mutex::new(capture),
            pcm_write_scratch: Mutex::new(Vec::with_capacity(FRAME_SAMPLES)),
        })
    }

    fn send_command<T>(
        &self,
        build: impl FnOnce(Sender<Result<T, AudioError>>) -> Command,
    ) -> Result<T, Error> {
        let (reply_tx, reply_rx) = mpsc::channel();
        {
            let tx = self.cmd_tx.lock().map_err(|_| AudioError::LockPoisoned)?;
            tx.send(build(reply_tx))
                .map_err(|_| AudioError::ControllerStopped)?;
        }
        reply_rx
            .recv()
            .map_err(|_| AudioError::ControllerStopped)?
            .map_err(Into::into)
    }
}

impl Engine for NativeAudioEngine {
    fn input_devices(&self) -> Result<Vec<Device>, Error> {
        self.send_command(Command::InputDevices)
    }

    fn output_devices(&self) -> Result<Vec<Device>, Error> {
        self.send_command(Command::OutputDevices)
    }

    fn start_playback(&self, device_id: String) -> Result<(), Error> {
        self.send_command(|reply| Command::StartPlayback { device_id, reply })
    }

    fn stop_playback(&self) -> Result<(), Error> {
        self.send_command(Command::StopPlayback)
    }

    fn start_capture(&self, device_id: String) -> Result<(), Error> {
        let consumer = self.send_command(|reply| Command::StartCapture { device_id, reply })?;
        let mut cap = self.capture.lock().map_err(|_| AudioError::LockPoisoned)?;
        cap.attach_consumer(consumer);
        Ok(())
    }

    fn stop_capture(&self) -> Result<(), Error> {
        self.send_command(Command::StopCapture)?;
        let mut cap = self.capture.lock().map_err(|_| AudioError::LockPoisoned)?;
        cap.detach_consumer();
        Ok(())
    }

    fn set_output_muted(&self, muted: bool) -> Result<(), Error> {
        self.shared.output_muted.store(muted, Ordering::Relaxed);
        Ok(())
    }

    fn set_input_muted(&self, muted: bool) -> Result<(), Error> {
        self.shared.input_muted.store(muted, Ordering::Relaxed);
        Ok(())
    }

    fn set_noise_suppression(&self, enabled: bool) -> Result<(), Error> {
        self.shared
            .noise_suppression
            .store(enabled, Ordering::Relaxed);
        Ok(())
    }

    fn set_auto_leveling(&self, enabled: bool, target_lufs: f64) -> Result<(), Error> {
        let clamped = target_lufs.clamp(-30.0, -10.0);
        self.shared.auto_leveling.store(enabled, Ordering::Relaxed);
        self.shared
            .target_lufs_x10
            .store((clamped * 10.0).round() as i32, Ordering::Relaxed);
        Ok(())
    }

    fn stats(&self) -> Result<Stats, Error> {
        Ok(self.shared.stats.snapshot())
    }

    fn write_speaker_opus(
        &self,
        speaker_id: u64,
        seq: u16,
        opus_packet: Vec<u8>,
    ) -> Result<(), Error> {
        let mut mixer = self
            .shared
            .mixer
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        mixer
            .push_opus(
                speaker_id,
                seq,
                &opus_packet,
                Instant::now(),
                &self.shared.stats,
            )
            .map(|_| ())
            .map_err(Into::into)
    }

    fn write_speaker_pcm(&self, speaker_id: u64, buf: Buffer, byte_len: i64) -> Result<(), Error> {
        let len = usize::try_from(byte_len)
            .map_err(|_| AudioError::InvalidBuffer(format!("negative byte_len: {byte_len}")))?;
        let raw = buf.bytes();
        if len > raw.len() || !len.is_multiple_of(4) {
            return Err(AudioError::InvalidBuffer(format!(
                "invalid pcm byte_len={len} for buffer len={}",
                raw.len()
            ))
            .into());
        }

        let mut scratch = self
            .pcm_write_scratch
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        scratch.clear();
        for &chunk in raw[..len].as_chunks::<4>().0 {
            scratch.push(f32::from_le_bytes(chunk));
        }

        let auto_leveling = self.shared.auto_leveling.load(Ordering::Relaxed);
        let target_lufs = f64::from(self.shared.target_lufs_x10.load(Ordering::Relaxed)) / 10.0;

        let mut mixer = self
            .shared
            .mixer
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        mixer.push_pcm(speaker_id, &mut scratch, auto_leveling, target_lufs);
        Ok(())
    }

    fn remove_speaker(&self, speaker_id: u64) -> Result<(), Error> {
        let mut mixer = self
            .shared
            .mixer
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        mixer.remove_speaker(speaker_id);
        Ok(())
    }

    fn read_capture_opus(&self, ctx: &Context, mut buf: Buffer) -> Result<i64, Error> {
        if buf.len() < MAX_OPUS_FRAME_BYTES {
            return Err(AudioError::InvalidBuffer(format!(
                "opus capture buffer too small: {} < {MAX_OPUS_FRAME_BYTES}",
                buf.len()
            ))
            .into());
        }

        loop {
            ctx.check()?;

            let denoise_on = self.shared.noise_suppression.load(Ordering::Relaxed);
            let input_muted = self.shared.input_muted.load(Ordering::Relaxed);

            let frame_result = {
                let mut cap = self.capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                if !cap.pop_frame() {
                    None
                } else if input_muted {
                    if cap.speaking {
                        cap.speaking = false;
                        cap.hangover = 0;
                        cap.encoder.reset();
                        Some(Ok(0))
                    } else {
                        None
                    }
                } else {
                    let (vad_prob, level_db) = cap.process_denoise(denoise_on, false);
                    let voice_active = if denoise_on {
                        vad_prob >= NEURAL_VAD_THRESHOLD && level_db >= NEURAL_VAD_MIN_DBFS
                    } else {
                        level_db >= ENERGY_VAD_THRESHOLD_DBFS
                    };

                    if voice_active {
                        cap.hangover = VAD_HANGOVER_FRAMES;
                    } else if cap.hangover > 0 {
                        cap.hangover -= 1;
                    }

                    if cap.hangover == 0 {
                        if cap.speaking {
                            cap.speaking = false;
                            cap.encoder.reset();
                            Some(Ok(0))
                        } else {
                            None
                        }
                    } else {
                        cap.speaking = true;
                        let pcm = cap.frame_scratch;
                        Some(cap.encoder.encode_frame(&pcm, buf.bytes_mut()))
                    }
                }
            };

            match frame_result {
                Some(Ok(n)) => return Ok(n as i64),
                Some(Err(err)) => return Err(err.into()),
                None => thread::sleep(Duration::from_millis(2)),
            }
        }
    }

    fn read_capture_pcm(&self, ctx: &Context, mut buf: Buffer) -> Result<i64, Error> {
        let required_bytes = FRAME_SAMPLES * 4;
        if buf.len() < required_bytes {
            return Err(AudioError::InvalidBuffer(format!(
                "pcm capture buffer too small: {} < {required_bytes}",
                buf.len()
            ))
            .into());
        }

        loop {
            ctx.check()?;
            let denoise_on = self.shared.noise_suppression.load(Ordering::Relaxed);
            let input_muted = self.shared.input_muted.load(Ordering::Relaxed);

            let got_frame = {
                let mut cap = self.capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                if cap.pop_frame() {
                    let _ = cap.process_denoise(denoise_on, input_muted);
                    let dst = buf.bytes_mut();
                    for (i, sample) in cap.frame_scratch.iter().enumerate() {
                        let off = i * 4;
                        dst[off..off + 4].copy_from_slice(&sample.to_le_bytes());
                    }
                    true
                } else {
                    false
                }
            };

            if got_frame {
                return Ok(required_bytes as i64);
            }
            thread::sleep(Duration::from_millis(2));
        }
    }
}

fn rms_dbfs(samples: &[f32]) -> f64 {
    if samples.is_empty() {
        return -120.0;
    }
    let sum: f64 = samples.iter().map(|&s| f64::from(s) * f64::from(s)).sum();
    let rms = (sum / samples.len() as f64).sqrt();
    if rms <= 1e-6 {
        return -120.0;
    }
    20.0 * rms.log10()
}

fn select_host() -> Host {
    #[cfg(target_os = "linux")]
    {
        if let Ok(host) = cpal::host_from_id(cpal::HostId::PulseAudio) {
            if host.default_output_device().is_some() || host.default_input_device().is_some() {
                return host;
            }
        }
    }
    cpal::default_host()
}

fn run_controller(cmd_rx: Receiver<Command>, shared: Arc<SharedState>) {
    let host = select_host();
    let mut playback_stream: Option<Stream> = None;
    let mut capture_stream: Option<Stream> = None;

    while let Ok(cmd) = cmd_rx.recv() {
        match cmd {
            Command::InputDevices(reply) => {
                let _ = reply.send(list_input_devices(&host));
            }
            Command::OutputDevices(reply) => {
                let _ = reply.send(list_output_devices(&host));
            }
            Command::StartPlayback { device_id, reply } => {
                drop(playback_stream.take());
                let res = open_playback_stream(&host, &device_id, Arc::clone(&shared)).map(|s| {
                    playback_stream = Some(s);
                });
                let _ = reply.send(res);
            }
            Command::StopPlayback(reply) => {
                drop(playback_stream.take());
                if let Ok(mut mixer) = shared.mixer.lock() {
                    mixer.clear();
                }
                let _ = reply.send(Ok(()));
            }
            Command::StartCapture { device_id, reply } => {
                drop(capture_stream.take());
                let rb = HeapRb::<f32>::new(CAPTURE_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let res =
                    open_capture_stream(&host, &device_id, Arc::clone(&shared), prod).map(|s| {
                        capture_stream = Some(s);
                        cons
                    });
                let _ = reply.send(res);
            }
            Command::StopCapture(reply) => {
                drop(capture_stream.take());
                let _ = reply.send(Ok(()));
            }
        }
    }
}

fn device_to_dto(dev: &cpal::Device, default_id: Option<&str>) -> Device {
    let id = dev
        .id()
        .map(|d| d.to_string())
        .unwrap_or_else(|_| dev.to_string());
    let name = dev
        .description()
        .map(|d| d.name().to_string())
        .unwrap_or_else(|_| dev.to_string());
    let is_default = default_id.is_some_and(|def| def == id);
    Device {
        id,
        name,
        is_default,
    }
}

fn list_input_devices(host: &Host) -> Result<Vec<Device>, AudioError> {
    let default_id = host
        .default_input_device()
        .and_then(|d| d.id().ok().map(|id| id.to_string()));
    let iter = host
        .input_devices()
        .map_err(|err| AudioError::Backend(format!("enumerate input devices: {err}")))?;
    Ok(iter
        .map(|d| device_to_dto(&d, default_id.as_deref()))
        .collect())
}

fn list_output_devices(host: &Host) -> Result<Vec<Device>, AudioError> {
    let default_id = host
        .default_output_device()
        .and_then(|d| d.id().ok().map(|id| id.to_string()));
    let iter = host
        .output_devices()
        .map_err(|err| AudioError::Backend(format!("enumerate output devices: {err}")))?;
    Ok(iter
        .map(|d| device_to_dto(&d, default_id.as_deref()))
        .collect())
}

fn find_input_device(host: &Host, device_id: &str) -> Result<cpal::Device, AudioError> {
    if device_id.is_empty() {
        return host
            .default_input_device()
            .ok_or(AudioError::NoDefaultDevice);
    }
    let devices = host
        .input_devices()
        .map_err(|err| AudioError::Backend(format!("enumerate input devices: {err}")))?;
    for dev in devices {
        if let Ok(id) = dev.id() {
            if id.to_string() == device_id {
                return Ok(dev);
            }
        }
    }
    Err(AudioError::DeviceNotFound(device_id.to_string()))
}

fn find_output_device(host: &Host, device_id: &str) -> Result<cpal::Device, AudioError> {
    if device_id.is_empty() {
        return host
            .default_output_device()
            .ok_or(AudioError::NoDefaultDevice);
    }
    let devices = host
        .output_devices()
        .map_err(|err| AudioError::Backend(format!("enumerate output devices: {err}")))?;
    for dev in devices {
        if let Ok(id) = dev.id() {
            if id.to_string() == device_id {
                return Ok(dev);
            }
        }
    }
    Err(AudioError::DeviceNotFound(device_id.to_string()))
}

fn choose_preferred_config<I>(
    ranges: Result<I, cpal::Error>,
    fallback: Result<SupportedStreamConfig, cpal::Error>,
    prefer_mono: bool,
) -> Result<SupportedStreamConfig, AudioError>
where
    I: Iterator<Item = cpal::SupportedStreamConfigRange>,
{
    if let Ok(iter) = ranges {
        let mut best: Option<(i32, SupportedStreamConfig)> = None;
        for range in iter {
            let fmt_score = match range.sample_format() {
                SampleFormat::F32 => 30,
                SampleFormat::I16 => 20,
                SampleFormat::I32 => 10,
                SampleFormat::U16 => 5,
                _ => continue,
            };
            let rate = if range.min_sample_rate() <= TARGET_SAMPLE_RATE
                && range.max_sample_rate() >= TARGET_SAMPLE_RATE
            {
                TARGET_SAMPLE_RATE
            } else {
                range.max_sample_rate()
            };
            let rate_score = if rate == TARGET_SAMPLE_RATE { 100 } else { 0 };
            let ch_score = if prefer_mono && range.channels() == 1 {
                20
            } else if !prefer_mono && range.channels() == 2 {
                10
            } else {
                0
            };
            let score = rate_score + fmt_score + ch_score;
            let cfg = range.with_sample_rate(rate);
            if best
                .as_ref()
                .is_none_or(|(best_score, _)| score > *best_score)
            {
                best = Some((score, cfg));
            }
        }
        if let Some((_, cfg)) = best {
            return Ok(cfg);
        }
    }
    fallback.map_err(|err| AudioError::Backend(format!("default stream config: {err}")))
}

fn to_low_latency_config(supported: &SupportedStreamConfig) -> StreamConfig {
    let mut config: StreamConfig = supported.config();
    if let SupportedBufferSize::Range { min, max } = supported.buffer_size() {
        let target = ((u64::from(config.sample_rate) * u64::from(LOW_LATENCY_BUFFER_FRAMES))
            / u64::from(TARGET_SAMPLE_RATE)) as u32;
        let clamped = target.clamp(*min, *max);
        if clamped > 0 {
            config.buffer_size = BufferSize::Fixed(clamped);
        }
    }
    config
}

fn open_playback_stream(
    host: &Host,
    device_id: &str,
    shared: Arc<SharedState>,
) -> Result<Stream, AudioError> {
    let device = find_output_device(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_output_configs(),
        device.default_output_config(),
        false,
    )?;
    let sample_format = supported.sample_format();
    let config = to_low_latency_config(&supported);

    let stream = match sample_format {
        SampleFormat::F32 => build_playback_typed::<f32>(&device, &config, shared)?,
        SampleFormat::I16 => build_playback_typed::<i16>(&device, &config, shared)?,
        SampleFormat::I32 => build_playback_typed::<i32>(&device, &config, shared)?,
        SampleFormat::U16 => build_playback_typed::<u16>(&device, &config, shared)?,
        other => return Err(AudioError::UnsupportedFormat(format!("{other:?}"))),
    };
    stream
        .play()
        .map_err(|err| AudioError::Backend(format!("start playback stream: {err}")))?;
    Ok(stream)
}

fn build_playback_typed<T>(
    device: &cpal::Device,
    config: &StreamConfig,
    shared: Arc<SharedState>,
) -> Result<Stream, AudioError>
where
    T: SizedSample + FromSample<f32>,
{
    let channels = usize::from(config.channels.max(1));
    let out_rate = config.sample_rate;
    let mut resampler = MonoResampler::new(TARGET_SAMPLE_RATE, out_rate)?;
    let mut mix_scratch = vec![0.0f32; FRAME_SAMPLES];
    let mut resampled = Vec::with_capacity(FRAME_SAMPLES * 4);
    let mut out_queue: VecDeque<f32> = VecDeque::with_capacity(FRAME_SAMPLES * 4);
    let err_shared = Arc::clone(&shared);

    device
        .build_output_stream(
            *config,
            move |data: &mut [T], _| {
                let needed_frames = data.len() / channels;
                let muted = shared.output_muted.load(Ordering::Relaxed);
                let auto_leveling = shared.auto_leveling.load(Ordering::Relaxed);
                let target_lufs = f64::from(shared.target_lufs_x10.load(Ordering::Relaxed)) / 10.0;

                while out_queue.len() < needed_frames {
                    let pull = if out_rate == TARGET_SAMPLE_RATE {
                        needed_frames.min(mix_scratch.len())
                    } else {
                        256
                    };
                    let slice = &mut mix_scratch[..pull];
                    if let Ok(mut mixer) = shared.mixer.try_lock() {
                        mixer.mix_into(slice, muted, auto_leveling, target_lufs, &shared.stats);
                    } else {
                        shared.stats.inc_mixer_lock_miss();
                        slice.fill(0.0);
                    }

                    resampled.clear();
                    resampler.process(slice, &mut resampled);
                    if resampled.is_empty() {
                        continue;
                    }
                    out_queue.extend(resampled.iter().copied());
                }

                for frame in data.chunks_exact_mut(channels) {
                    let sample = out_queue.pop_front().unwrap_or(0.0);
                    let converted = T::from_sample(sample);
                    frame.fill(converted);
                }
            },
            move |_err| {
                err_shared.stats.inc_playback_xrun();
            },
            None,
        )
        .map_err(|err| AudioError::Backend(format!("build playback stream: {err}")))
}

fn open_capture_stream(
    host: &Host,
    device_id: &str,
    shared: Arc<SharedState>,
    producer: HeapProd<f32>,
) -> Result<Stream, AudioError> {
    let device = find_input_device(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_input_configs(),
        device.default_input_config(),
        true,
    )?;
    let sample_format = supported.sample_format();
    let config = to_low_latency_config(&supported);

    let stream = match sample_format {
        SampleFormat::F32 => build_capture_typed::<f32>(&device, &config, shared, producer)?,
        SampleFormat::I16 => build_capture_typed::<i16>(&device, &config, shared, producer)?,
        SampleFormat::I32 => build_capture_typed::<i32>(&device, &config, shared, producer)?,
        SampleFormat::U16 => build_capture_typed::<u16>(&device, &config, shared, producer)?,
        other => return Err(AudioError::UnsupportedFormat(format!("{other:?}"))),
    };
    stream
        .play()
        .map_err(|err| AudioError::Backend(format!("start capture stream: {err}")))?;
    Ok(stream)
}

fn build_capture_typed<T>(
    device: &cpal::Device,
    config: &StreamConfig,
    shared: Arc<SharedState>,
    mut producer: HeapProd<f32>,
) -> Result<Stream, AudioError>
where
    T: SizedSample,
    f32: FromSample<T>,
{
    let channels = usize::from(config.channels.max(1));
    let in_rate = config.sample_rate;
    let mut resampler = MonoResampler::new(in_rate, TARGET_SAMPLE_RATE)?;
    let mut mono_scratch = Vec::with_capacity(FRAME_SAMPLES * 4);
    let mut resampled = Vec::with_capacity(FRAME_SAMPLES * 4);
    let err_shared = Arc::clone(&shared);

    device
        .build_input_stream(
            *config,
            move |data: &[T], _| {
                let muted = shared.input_muted.load(Ordering::Relaxed);
                let frame_count = data.len() / channels;
                mono_scratch.clear();

                if muted {
                    mono_scratch.resize(frame_count, 0.0);
                } else {
                    let inv = 1.0 / (channels as f32);
                    for frame in data.chunks_exact(channels) {
                        let sum: f32 = frame.iter().map(|&s| f32::from_sample(s)).sum();
                        mono_scratch.push(sum * inv);
                    }
                }

                resampled.clear();
                resampler.process(&mono_scratch, &mut resampled);
                // Lock-free, allocation-free write into the SPSC capture ring.
                let pushed = producer.push_slice(&resampled);
                if pushed < resampled.len() {
                    shared.stats.inc_capture_xrun();
                }
            },
            move |_err| {
                err_shared.stats.inc_capture_xrun();
            },
            None,
        )
        .map_err(|err| AudioError::Backend(format!("build capture stream: {err}")))
}

#[cfg(test)]
mod latency_tests {
    use std::time::Instant;

    use crate::codec::{MAX_OPUS_FRAME_BYTES, VoiceDecoder, VoiceEncoder};
    use crate::denoise::NoiseSuppressor;
    use crate::leveler::SpeakerLeveler;
    use crate::mixer::{FRAME_SAMPLES, SpeakerMixer, TARGET_SAMPLE_RATE};
    use crate::resampler::MonoResampler;
    use crate::stats::AtomicStats;

    fn make_speech_frame(idx: usize, amp: f32) -> Vec<f32> {
        let base = idx * FRAME_SAMPLES;
        (0..FRAME_SAMPLES)
            .map(|i| {
                let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                amp * (2.0 * std::f32::consts::PI * 240.0 * t).sin()
                    + (amp * 0.4) * (2.0 * std::f32::consts::PI * 620.0 * t).sin()
            })
            .collect()
    }

    fn summarize_us(name: &str, mut samples_us: Vec<f64>) {
        samples_us.sort_by(|a, b| a.total_cmp(b));
        let n = samples_us.len();
        let p50 = samples_us[n * 50 / 100];
        let p95 = samples_us[n * 95 / 100];
        let p99 = samples_us[(n * 99 / 100).min(n - 1)];
        let max = samples_us[n - 1];
        println!("{name:<40} p50={p50:7.1}us  p95={p95:7.1}us  p99={p99:7.1}us  max={max:7.1}us");
    }

    #[test]
    fn rust_dsp_frame_latency_report() {
        const WARMUP: usize = 25;
        const ITERS: usize = 300;

        let mut ns = NoiseSuppressor::new();
        let mut ns_times = Vec::with_capacity(ITERS);
        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            ns.process_in_place(&mut frame);
            if i >= WARMUP {
                ns_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut dec = VoiceDecoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut enc_times = Vec::with_capacity(ITERS);
        let mut dec_times = Vec::with_capacity(ITERS);
        let mut full_times = Vec::with_capacity(ITERS);
        let mut pkt = [0u8; MAX_OPUS_FRAME_BYTES];
        let mut lvl = SpeakerLeveler::new();
        let mut lvl_times = Vec::with_capacity(ITERS);

        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            ns.process_in_place(&mut frame);
            let t1 = Instant::now();
            let n = enc
                .encode_frame(&frame, &mut pkt)
                .unwrap_or_else(|e| panic!("{e}"));
            let t2 = Instant::now();
            let decoded = dec
                .decode_packet(&pkt[..n])
                .unwrap_or_else(|e| panic!("{e}"));
            let t3 = Instant::now();
            lvl.process_in_place(decoded, -18.0);
            let t4 = Instant::now();

            if i >= WARMUP {
                enc_times.push((t2 - t1).as_secs_f64() * 1e6);
                dec_times.push((t3 - t2).as_secs_f64() * 1e6);
                lvl_times.push((t4 - t3).as_secs_f64() * 1e6);
                full_times.push((t4 - t0).as_secs_f64() * 1e6);
            }
        }

        let mut mixer_lvl = SpeakerMixer::new();
        let bench_stats = AtomicStats::new();
        let mut mix_lvl_times = Vec::with_capacity(ITERS);
        let mut out = vec![0.0f32; FRAME_SAMPLES];
        for i in 0..(WARMUP + ITERS) {
            let mut f1 = make_speech_frame(i, 0.2);
            let mut f2 = make_speech_frame(i, 0.15);
            let mut f3 = make_speech_frame(i, 0.3);
            let mut f4 = make_speech_frame(i, 0.1);
            let t0 = Instant::now();
            mixer_lvl.push_pcm(1, &mut f1, true, -18.0);
            mixer_lvl.push_pcm(2, &mut f2, true, -18.0);
            mixer_lvl.push_pcm(3, &mut f3, true, -18.0);
            mixer_lvl.push_pcm(4, &mut f4, true, -18.0);
            mixer_lvl.mix_into(&mut out, false, true, -18.0, &bench_stats);
            if i >= WARMUP {
                mix_lvl_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let mut resamp = MonoResampler::new(44_100, 48_000).unwrap_or_else(|e| panic!("{e}"));
        let mut resamp_times = Vec::with_capacity(ITERS);
        let mut resamp_out = Vec::with_capacity(FRAME_SAMPLES * 2);
        for i in 0..(WARMUP + ITERS) {
            let frame = make_speech_frame(i, 0.2);
            resamp_out.clear();
            let t0 = Instant::now();
            resamp.process(&frame[..882], &mut resamp_out);
            if i >= WARMUP {
                resamp_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        println!("--- Pure Rust Full Audio Pipeline (per 20ms frame) ---");
        summarize_us("RNNoise (nnnoiseless, 2x10ms)", ns_times);
        summarize_us("libopus 1.6.1 Encode (VoIP 48k mono)", enc_times);
        summarize_us("libopus 1.6.1 Decode (VoIP 48k mono)", dec_times);
        summarize_us("EBU R128 Leveler (1 speaker)", lvl_times);
        summarize_us("Full Rust Chain (NS+Enc+Dec+Leveler)", full_times);
        summarize_us("Mixer (4 speakers + EBU R128)", mix_lvl_times);
        summarize_us("Resampler (44.1k -> 48k, 20ms)", resamp_times);
    }
}
