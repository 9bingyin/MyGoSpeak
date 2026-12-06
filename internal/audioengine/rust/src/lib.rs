#![deny(unsafe_code)]
#![deny(clippy::unwrap_used, clippy::expect_used)]

#[allow(unsafe_code, clippy::all, clippy::unwrap_used, clippy::expect_used)]
mod mygo;

mod denoise;
mod leveler;
mod mixer;
mod resampler;

use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};
use std::sync::mpsc::{self, Receiver, RecvTimeoutError, Sender, SyncSender};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use cpal::traits::{DeviceTrait, HostTrait, StreamTrait};
use cpal::{
    FromSample, Host, Sample, SampleFormat, SizedSample, Stream, StreamConfig,
    SupportedStreamConfig,
};

use denoise::NoiseSuppressor;
use mixer::{FRAME_SAMPLES, SpeakerMixer, TARGET_SAMPLE_RATE};
use mygo::{Buffer, Context, Device, Engine, Error};
use resampler::MonoResampler;

const CAPTURE_QUEUE_FRAMES: usize = 16;
const DEFAULT_TARGET_LUFS_X10: i32 = -180;

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    NativeAudioEngine::new().map(|engine| Arc::new(engine) as Arc<dyn Engine>)
}

enum Command {
    InputDevices(Sender<Result<Vec<Device>, String>>),
    OutputDevices(Sender<Result<Vec<Device>, String>>),
    StartPlayback {
        device_id: String,
        reply: Sender<Result<(), String>>,
    },
    StopPlayback(Sender<Result<(), String>>),
    StartCapture {
        device_id: String,
        reply: Sender<Result<(), String>>,
    },
    StopCapture(Sender<Result<(), String>>),
}

struct SharedState {
    mixer: Mutex<SpeakerMixer>,
    output_muted: AtomicBool,
    input_muted: AtomicBool,
    noise_suppression: AtomicBool,
    auto_leveling: AtomicBool,
    target_lufs_x10: AtomicI32,
}

struct NativeAudioEngine {
    cmd_tx: Mutex<Sender<Command>>,
    shared: Arc<SharedState>,
    capture_rx: Mutex<Receiver<Vec<f32>>>,
    denoiser: Mutex<(bool, NoiseSuppressor)>,
}

impl NativeAudioEngine {
    fn new() -> Result<Self, Error> {
        let shared = Arc::new(SharedState {
            mixer: Mutex::new(SpeakerMixer::new()),
            output_muted: AtomicBool::new(false),
            input_muted: AtomicBool::new(false),
            noise_suppression: AtomicBool::new(true),
            auto_leveling: AtomicBool::new(true),
            target_lufs_x10: AtomicI32::new(DEFAULT_TARGET_LUFS_X10),
        });

        let (cmd_tx, cmd_rx) = mpsc::channel::<Command>();
        let (capture_tx, capture_rx) = mpsc::sync_channel::<Vec<f32>>(CAPTURE_QUEUE_FRAMES);

        let worker_shared = Arc::clone(&shared);
        thread::Builder::new()
            .name("audioengine-ctl".to_string())
            .spawn(move || run_controller(cmd_rx, worker_shared, capture_tx))
            .map_err(|err| Error::other(format!("spawn audio controller thread: {err}")))?;

        Ok(Self {
            cmd_tx: Mutex::new(cmd_tx),
            shared,
            capture_rx: Mutex::new(capture_rx),
            denoiser: Mutex::new((true, NoiseSuppressor::new())),
        })
    }

    fn send_command<T>(
        &self,
        build: impl FnOnce(Sender<Result<T, String>>) -> Command,
    ) -> Result<T, Error> {
        let (reply_tx, reply_rx) = mpsc::channel();
        {
            let tx = self
                .cmd_tx
                .lock()
                .map_err(|_| Error::other("audio controller lock poisoned"))?;
            tx.send(build(reply_tx))
                .map_err(|_| Error::other("audio controller stopped"))?;
        }
        reply_rx
            .recv()
            .map_err(|_| Error::other("audio controller dropped reply"))?
            .map_err(Error::other)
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
        self.send_command(|reply| Command::StartCapture { device_id, reply })
    }

    fn stop_capture(&self) -> Result<(), Error> {
        self.send_command(Command::StopCapture)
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

    fn write_speaker_frame(&self, speaker_id: u64, pcm: Vec<u8>) -> Result<(), Error> {
        if !pcm.len().is_multiple_of(4) {
            return Err(Error::other("pcm byte length must be a multiple of 4"));
        }
        let mut samples: Vec<f32> = pcm
            .as_chunks::<4>()
            .0
            .iter()
            .map(|&b| f32::from_le_bytes(b))
            .collect();

        let auto_leveling = self.shared.auto_leveling.load(Ordering::Relaxed);
        let target_lufs = f64::from(self.shared.target_lufs_x10.load(Ordering::Relaxed)) / 10.0;

        let mut mixer = self
            .shared
            .mixer
            .lock()
            .map_err(|_| Error::other("mixer lock poisoned"))?;
        mixer.push_frame(speaker_id, &mut samples, auto_leveling, target_lufs);
        Ok(())
    }

    fn remove_speaker(&self, speaker_id: u64) -> Result<(), Error> {
        let mut mixer = self
            .shared
            .mixer
            .lock()
            .map_err(|_| Error::other("mixer lock poisoned"))?;
        mixer.remove_speaker(speaker_id);
        Ok(())
    }

    fn read_capture_frame(&self, ctx: &Context, mut buf: Buffer) -> Result<i64, Error> {
        let required_bytes = FRAME_SAMPLES * 4;
        if buf.len() < required_bytes {
            return Err(Error::other(format!(
                "capture buffer too small: {} < {required_bytes}",
                buf.len()
            )));
        }

        loop {
            ctx.check()?;
            let recv_result = {
                let rx = self
                    .capture_rx
                    .lock()
                    .map_err(|_| Error::other("capture receiver lock poisoned"))?;
                rx.recv_timeout(Duration::from_millis(20))
            };

            match recv_result {
                Ok(mut frame) => {
                    let denoise_on = self.shared.noise_suppression.load(Ordering::Relaxed);
                    let input_muted = self.shared.input_muted.load(Ordering::Relaxed);
                    if let Ok(mut guard) = self.denoiser.lock() {
                        if denoise_on && !guard.0 {
                            guard.1.reset();
                        }
                        guard.0 = denoise_on;
                        if denoise_on && !input_muted {
                            guard.1.process_in_place(&mut frame);
                        }
                    }

                    let dst = buf.bytes_mut();
                    let count = frame.len().min(dst.len() / 4);
                    for (i, sample) in frame.iter().take(count).enumerate() {
                        let bytes = sample.to_le_bytes();
                        let off = i * 4;
                        dst[off..off + 4].copy_from_slice(&bytes);
                    }
                    return Ok((count * 4) as i64);
                }
                Err(RecvTimeoutError::Timeout) => continue,
                Err(RecvTimeoutError::Disconnected) => {
                    return Err(Error::other("capture channel closed"));
                }
            }
        }
    }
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

fn run_controller(
    cmd_rx: Receiver<Command>,
    shared: Arc<SharedState>,
    capture_tx: SyncSender<Vec<f32>>,
) {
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
                let res =
                    open_capture_stream(&host, &device_id, Arc::clone(&shared), capture_tx.clone())
                        .map(|s| {
                            capture_stream = Some(s);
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

fn list_input_devices(host: &Host) -> Result<Vec<Device>, String> {
    let default_id = host
        .default_input_device()
        .and_then(|d| d.id().ok().map(|id| id.to_string()));
    let iter = host
        .input_devices()
        .map_err(|err| format!("enumerate input devices: {err}"))?;
    Ok(iter
        .map(|d| device_to_dto(&d, default_id.as_deref()))
        .collect())
}

fn list_output_devices(host: &Host) -> Result<Vec<Device>, String> {
    let default_id = host
        .default_output_device()
        .and_then(|d| d.id().ok().map(|id| id.to_string()));
    let iter = host
        .output_devices()
        .map_err(|err| format!("enumerate output devices: {err}"))?;
    Ok(iter
        .map(|d| device_to_dto(&d, default_id.as_deref()))
        .collect())
}

fn find_input_device(host: &Host, device_id: &str) -> Result<cpal::Device, String> {
    if device_id.is_empty() {
        return host
            .default_input_device()
            .ok_or_else(|| "no default input device available".to_string());
    }
    let devices = host
        .input_devices()
        .map_err(|err| format!("enumerate input devices: {err}"))?;
    for dev in devices {
        if let Ok(id) = dev.id() {
            if id.to_string() == device_id {
                return Ok(dev);
            }
        }
    }
    Err(format!("input device not found: {device_id}"))
}

fn find_output_device(host: &Host, device_id: &str) -> Result<cpal::Device, String> {
    if device_id.is_empty() {
        return host
            .default_output_device()
            .ok_or_else(|| "no default output device available".to_string());
    }
    let devices = host
        .output_devices()
        .map_err(|err| format!("enumerate output devices: {err}"))?;
    for dev in devices {
        if let Ok(id) = dev.id() {
            if id.to_string() == device_id {
                return Ok(dev);
            }
        }
    }
    Err(format!("output device not found: {device_id}"))
}

fn choose_preferred_config<I>(
    ranges: Result<I, cpal::Error>,
    fallback: Result<SupportedStreamConfig, cpal::Error>,
    prefer_mono: bool,
) -> Result<SupportedStreamConfig, String>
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
    fallback.map_err(|err| format!("default stream config: {err}"))
}

fn open_playback_stream(
    host: &Host,
    device_id: &str,
    shared: Arc<SharedState>,
) -> Result<Stream, String> {
    let device = find_output_device(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_output_configs(),
        device.default_output_config(),
        false,
    )?;
    let sample_format = supported.sample_format();
    let config: StreamConfig = supported.into();

    let stream = match sample_format {
        SampleFormat::F32 => build_playback_typed::<f32>(&device, &config, shared)?,
        SampleFormat::I16 => build_playback_typed::<i16>(&device, &config, shared)?,
        SampleFormat::I32 => build_playback_typed::<i32>(&device, &config, shared)?,
        SampleFormat::U16 => build_playback_typed::<u16>(&device, &config, shared)?,
        other => return Err(format!("unsupported playback sample format: {other:?}")),
    };
    stream
        .play()
        .map_err(|err| format!("start playback stream: {err}"))?;
    Ok(stream)
}

fn build_playback_typed<T>(
    device: &cpal::Device,
    config: &StreamConfig,
    shared: Arc<SharedState>,
) -> Result<Stream, String>
where
    T: SizedSample + FromSample<f32>,
{
    let channels = usize::from(config.channels.max(1));
    let out_rate = config.sample_rate;
    let mut resampler = MonoResampler::new(TARGET_SAMPLE_RATE, out_rate)?;
    let mut mix_scratch = vec![0.0f32; FRAME_SAMPLES];
    let mut resampled = Vec::with_capacity(FRAME_SAMPLES * 2);
    let mut out_queue: VecDeque<f32> = VecDeque::with_capacity(FRAME_SAMPLES * 4);

    device
        .build_output_stream(
            *config,
            move |data: &mut [T], _| {
                let needed_frames = data.len() / channels;
                let muted = shared.output_muted.load(Ordering::Relaxed);

                while out_queue.len() < needed_frames {
                    let pull = if out_rate == TARGET_SAMPLE_RATE {
                        needed_frames.min(mix_scratch.len())
                    } else {
                        256
                    };
                    let slice = &mut mix_scratch[..pull];
                    if let Ok(mut mixer) = shared.mixer.try_lock() {
                        mixer.mix_into(slice, muted);
                    } else {
                        slice.fill(0.0);
                    }

                    resampled.clear();
                    resampler.process(slice, &mut resampled);
                    if resampled.is_empty() {
                        // Resampler needs another input chunk before producing output.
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
            |_err| {},
            None,
        )
        .map_err(|err| format!("build playback stream: {err}"))
}

fn open_capture_stream(
    host: &Host,
    device_id: &str,
    shared: Arc<SharedState>,
    capture_tx: SyncSender<Vec<f32>>,
) -> Result<Stream, String> {
    let device = find_input_device(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_input_configs(),
        device.default_input_config(),
        true,
    )?;
    let sample_format = supported.sample_format();
    let config: StreamConfig = supported.into();

    let stream = match sample_format {
        SampleFormat::F32 => build_capture_typed::<f32>(&device, &config, shared, capture_tx)?,
        SampleFormat::I16 => build_capture_typed::<i16>(&device, &config, shared, capture_tx)?,
        SampleFormat::I32 => build_capture_typed::<i32>(&device, &config, shared, capture_tx)?,
        SampleFormat::U16 => build_capture_typed::<u16>(&device, &config, shared, capture_tx)?,
        other => return Err(format!("unsupported capture sample format: {other:?}")),
    };
    stream
        .play()
        .map_err(|err| format!("start capture stream: {err}"))?;
    Ok(stream)
}

fn build_capture_typed<T>(
    device: &cpal::Device,
    config: &StreamConfig,
    shared: Arc<SharedState>,
    capture_tx: SyncSender<Vec<f32>>,
) -> Result<Stream, String>
where
    T: SizedSample,
    f32: FromSample<T>,
{
    let channels = usize::from(config.channels.max(1));
    let in_rate = config.sample_rate;
    let mut resampler = MonoResampler::new(in_rate, TARGET_SAMPLE_RATE)?;
    let mut mono_scratch = Vec::with_capacity(FRAME_SAMPLES);
    let mut resampled = Vec::with_capacity(FRAME_SAMPLES * 2);
    let mut pending: Vec<f32> = Vec::with_capacity(FRAME_SAMPLES * 2);

    device
        .build_input_stream(
            *config,
            move |data: &[T], _| {
                let muted = shared.input_muted.load(Ordering::Relaxed);
                mono_scratch.clear();

                if muted {
                    mono_scratch.resize(data.len() / channels, 0.0);
                } else {
                    let inv = 1.0 / (channels as f32);
                    for frame in data.chunks_exact(channels) {
                        let sum: f32 = frame.iter().map(|&s| f32::from_sample(s)).sum();
                        mono_scratch.push(sum * inv);
                    }
                }

                resampled.clear();
                resampler.process(&mono_scratch, &mut resampled);
                pending.extend_from_slice(&resampled);

                while pending.len() >= FRAME_SAMPLES {
                    let frame: Vec<f32> = pending.drain(..FRAME_SAMPLES).collect();
                    let _ = capture_tx.try_send(frame);
                }
            },
            |_err| {},
            None,
        )
        .map_err(|err| format!("build capture stream: {err}"))
}
