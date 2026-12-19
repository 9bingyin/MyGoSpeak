use crate::mygo::{Effect, Error};
use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{Receiver, Sender, SyncSender};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use cpal::traits::{DeviceTrait, HostTrait, StreamTrait};
use cpal::{
    BufferSize, FromSample, Host, Sample, SampleFormat, SizedSample, Stream, StreamConfig,
    SupportedBufferSize, SupportedStreamConfig,
};
use ringbuf::traits::{Consumer, Observer, Producer, Split};
use ringbuf::{HeapCons, HeapProd, HeapRb};

use rubato::Resampler;

use crate::capture::CapturePipeline;
use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::error::{AudioError, combine};
use crate::state::{MixerEvent, SharedState};
use app_audio_capture::{AudioApp, Capture as AppAudioCapture, audio_apps};
pub struct Device {
    pub id: String,
    pub name: String,
    pub is_default: bool,
}

use crate::resampler::{MonoResampler, RESAMPLE_CHUNK, fixed_resampler};

const CAPTURE_RING_SAMPLES: usize = FRAME_SAMPLES * 8; // 160ms lock-free SPSC capture ring
const PLAYBACK_RING_SAMPLES: usize = FRAME_SAMPLES * 4; // 80ms lock-free SPSC playback ring
const RENDER_REF_RING_SAMPLES: usize = FRAME_SAMPLES * 8; // 160ms lock-free SPSC AEC far-end reference ring
const APP_AUDIO_RING_SAMPLES: usize = FRAME_SAMPLES * 8; // 160ms lock-free SPSC shared app audio ring
const LOW_LATENCY_BUFFER_FRAMES: u32 = 480; // 10ms hardware buffer preference at 48kHz
const CALLBACK_CHUNK_FRAMES: usize = 480; // bounded chunk size inside CPAL callbacks

pub enum Command {
    InputDevices(Sender<Result<Vec<Device>, AudioError>>),
    OutputDevices(Sender<Result<Vec<Device>, AudioError>>),
    AudioApps(Sender<Result<Vec<AudioApp>, AudioError>>),
    StartPlayback {
        device_id: String,
        reply: Sender<Result<(), AudioError>>,
    },
    StopPlayback(Sender<Result<(), AudioError>>),
    StartCapture {
        device_id: String,
        reply: Sender<Result<(), AudioError>>,
    },
    StopCapture(Sender<Result<(), AudioError>>),
    StartAppAudio {
        app_id: String,
        reply: Sender<Result<(), AudioError>>,
    },
    StopAppAudio(Sender<Result<(), AudioError>>),
}

/// Runs the single-owner audio device controller thread managing CPAL streams.
pub fn run_controller(
    cmd_rx: &Receiver<Command>,
    mixer: &SyncSender<MixerEvent>,
    shared: &Arc<SharedState>,
    capture: &Mutex<CapturePipeline>,
) -> Result<(), AudioError> {
    let host = cpal::default_host();
    let mut playback_stream: Option<Stream> = None;
    let mut capture_stream: Option<Stream> = None;
    let mut app_capture: Option<AppAudioCapture> = None;

    while let Ok(cmd) = cmd_rx.recv() {
        match cmd {
            Command::InputDevices(reply) => {
                let _ = reply.send(Direction::Input.list(&host));
            }
            Command::OutputDevices(reply) => {
                let _ = reply.send(Direction::Output.list(&host));
            }
            Command::AudioApps(reply) => {
                let _ = reply.send(audio_apps(0).map_err(Into::into));
            }
            Command::StartPlayback { device_id, reply } => {
                let rb = HeapRb::new(PLAYBACK_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let ref_rb = HeapRb::<f32>::new(RENDER_REF_RING_SAMPLES);
                let (ref_prod, ref_cons) = ref_rb.split();
                // Open the replacement stream before dropping the existing one so a bad device
                // never kills an active working stream.
                let res = open_playback_stream(
                    &host,
                    &device_id,
                    Playback::Voice(Arc::clone(shared)),
                    cons,
                    ref_prod,
                )
                .and_then(|new_stream| {
                    let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                    mixer
                        .send(MixerEvent::AttachSink(prod))
                        .map_err(|_| AudioError::Closed)?;
                    cap.attach_render_ref(ref_cons);
                    playback_stream = Some(new_stream);
                    Ok(())
                });
                let _ = reply.send(res);
            }
            Command::StopPlayback(reply) => {
                drop(playback_stream.take());
                let detach = cleanup_capture(capture, |cap| {
                    cap.detach_render_ref();
                    Ok(())
                });
                let sink = mixer
                    .send(MixerEvent::DetachSink)
                    .map_err(|_| AudioError::Closed);
                let _ = reply.send(combine(detach, sink));
            }
            Command::StartCapture { device_id, reply } => {
                let rb = HeapRb::<f32>::new(CAPTURE_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let res = open_capture_stream(&host, &device_id, Arc::clone(shared), prod)
                    .and_then(|new_stream| {
                        let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                        cap.attach_consumer(cons)?;
                        capture_stream = Some(new_stream);
                        Ok(())
                    });
                let _ = reply.send(res);
            }
            Command::StopCapture(reply) => {
                drop(capture_stream.take());
                let _ = reply.send(cleanup_capture(capture, |cap| {
                    cap.detach_consumer();
                    Ok(())
                }));
            }
            Command::StartAppAudio { app_id, reply } => {
                if app_capture
                    .as_ref()
                    .is_some_and(|cur| cur.app_id() == app_id && cur.is_alive())
                {
                    let _ = reply.send(Ok(()));
                    continue;
                }

                // Open the replacement capture stream first so switching to an unavailable target
                // preserves any active working capture without desynchronizing state.
                let rb = HeapRb::new(APP_AUDIO_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let wake = Arc::clone(shared);
                let res = AppAudioCapture::start(&app_id, prod, move || {
                    if !wake.input_muted.load(Ordering::Relaxed) {
                        wake.notify_capture_ready();
                    }
                })
                .map_err(AudioError::from)
                .and_then(|new_cap| {
                    let alive = new_cap.alive_flag();
                    capture
                        .lock()
                        .map_err(|_| AudioError::LockPoisoned)?
                        .attach_app_audio(cons, Arc::clone(&alive))?;
                    shared.set_app_audio_alive(Some(alive));
                    app_capture = Some(new_cap);
                    Ok(())
                });
                let _ = reply.send(res);
            }
            Command::StopAppAudio(reply) => {
                let _ = reply.send(stop_app_audio(&mut app_capture, capture, shared));
            }
        }
    }

    let stop = stop_app_audio(&mut app_capture, capture, shared);
    drop(capture_stream);
    drop(playback_stream);
    let mut cap = capture
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    cap.detach_consumer();
    cap.detach_render_ref();
    stop
}

fn cleanup_capture(
    capture: &Mutex<CapturePipeline>,
    cleanup: impl FnOnce(&mut CapturePipeline) -> Result<(), AudioError>,
) -> Result<(), AudioError> {
    match capture.lock() {
        Ok(mut cap) => cleanup(&mut cap),
        Err(err) => combine(
            Err(AudioError::LockPoisoned),
            cleanup(&mut err.into_inner()),
        ),
    }
}

/// Detaches app audio from the mixer first so no stale samples are transmitted while the
/// capture worker joins and cleans up OS resources.
fn stop_app_audio(
    app_capture: &mut Option<AppAudioCapture>,
    capture: &Mutex<CapturePipeline>,
    shared: &SharedState,
) -> Result<(), AudioError> {
    shared.set_app_audio_alive(None);
    let detach = cleanup_capture(capture, CapturePipeline::detach_app_audio);
    let stop = match app_capture.take() {
        Some(mut app) => app.stop().map_err(AudioError::from),
        None => Ok(()),
    };
    combine(detach, stop)
}

fn device_to_dto(dev: &cpal::Device, default_id: Option<&str>) -> Option<Device> {
    let id = dev.id().ok()?.to_string();
    let name = dev
        .description()
        .map_or_else(|_| id.clone(), |d| d.name().to_string());
    let is_default = default_id.is_some_and(|def| def == id);
    Some(Device {
        id,
        name,
        is_default,
    })
}

enum Direction {
    Input,
    Output,
}

impl Direction {
    fn default_device(&self, host: &Host) -> Option<cpal::Device> {
        match self {
            Self::Input => host.default_input_device(),
            Self::Output => host.default_output_device(),
        }
    }

    fn devices(&self, host: &Host) -> Result<impl Iterator<Item = cpal::Device>, cpal::Error> {
        match self {
            Self::Input => host.input_devices(),
            Self::Output => host.output_devices(),
        }
    }

    fn list(&self, host: &Host) -> Result<Vec<Device>, AudioError> {
        let default_id = self
            .default_device(host)
            .and_then(|d| d.id().ok())
            .map(|id| id.to_string());
        Ok(self
            .devices(host)?
            .filter_map(|d| device_to_dto(&d, default_id.as_deref()))
            .collect())
    }

    fn find(&self, host: &Host, device_id: &str) -> Result<cpal::Device, AudioError> {
        if device_id.is_empty() {
            return self.default_device(host).ok_or(AudioError::NoDefaultDevice);
        }
        self.devices(host)?
            .find(|dev| dev.id().is_ok_and(|id| id.to_string() == device_id))
            .ok_or_else(|| AudioError::DeviceNotFound(device_id.to_string()))
    }
}

fn format_rank(fmt: SampleFormat) -> Option<u8> {
    match fmt {
        SampleFormat::F32 => Some(3),
        SampleFormat::I16 => Some(2),
        SampleFormat::I32 => Some(1),
        SampleFormat::U16 => Some(0),
        _ => None,
    }
}

fn choose_preferred_config<I>(
    ranges: Result<I, cpal::Error>,
    default_fn: impl FnOnce() -> Result<SupportedStreamConfig, cpal::Error>,
    prefer_mono: bool,
) -> Result<SupportedStreamConfig, AudioError>
where
    I: Iterator<Item = cpal::SupportedStreamConfigRange>,
{
    let preferred_channels: u16 = if prefer_mono { 1 } else { 2 };

    if let Ok(iter) = ranges {
        let mut best: Option<((bool, bool, u8, bool), SupportedStreamConfig)> = None;
        for range in iter {
            let Some(fmt_rank) = format_rank(range.sample_format()) else {
                continue;
            };
            let supports_48k = range.min_sample_rate() <= TARGET_SAMPLE_RATE
                && range.max_sample_rate() >= TARGET_SAMPLE_RATE;
            let rate = if supports_48k {
                TARGET_SAMPLE_RATE
            } else {
                range
                    .min_sample_rate()
                    .max(44_100)
                    .min(range.max_sample_rate())
            };
            let key = (
                !prefer_mono && range.channels() == 2,
                supports_48k,
                fmt_rank,
                range.channels() == preferred_channels,
            );
            if best.as_ref().is_none_or(|(best_key, _)| key > *best_key) {
                best = Some((key, range.with_sample_rate(rate)));
            }
        }
        if let Some((_, cfg)) = best {
            return Ok(cfg);
        }
    }

    Ok(default_fn()?)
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

struct Notification(AtomicBool);

pub fn make_effect() -> Result<Arc<dyn Effect>, Error> {
    Ok(Arc::new(Notification(AtomicBool::new(false))))
}

impl Effect for Notification {
    fn close(&self) -> Result<(), Error> {
        self.0.store(true, Ordering::Relaxed);
        Ok(())
    }

    fn play(&self, device_id: String, rate: i32, samples: Vec<f32>) -> Result<(), Error> {
        if !(8_000..=192_000).contains(&rate)
            || samples.is_empty()
            || !samples.len().is_multiple_of(2)
        {
            return Err(AudioError::InvalidBuffer("invalid stereo notification".into()).into());
        }
        let mut stereo = [Vec::new(), Vec::new()];
        for (channel, output) in stereo.iter_mut().enumerate() {
            let mut resampler = MonoResampler::new(rate as u32, TARGET_SAMPLE_RATE)?;
            let mut mono: Vec<_> = samples.iter().skip(channel).step_by(2).copied().collect();
            mono.resize(mono.len() + RESAMPLE_CHUNK, 0.0);
            resampler.process(&mono, output)?;
        }
        let [left, right] = stereo;
        let timeout = Duration::from_secs_f64(left.len() as f64 / f64::from(TARGET_SAMPLE_RATE))
            + Duration::from_secs(2);
        let (mut producer, consumer) = HeapRb::new(left.len()).split();
        producer.push_iter(left.into_iter().zip(right).map(|(l, r)| [l, r]));
        let failure = Arc::new(OnceLock::new());
        let _stream = open_playback_stream(
            &cpal::default_host(),
            &device_id,
            Playback::Notification(Arc::clone(&failure)),
            consumer,
            HeapRb::new(1).split().0,
        )?;
        self.wait_for_playback(&producer, &failure, timeout)?;
        Ok(())
    }
}

impl Notification {
    fn wait_for_playback(
        &self,
        producer: &HeapProd<[f32; 2]>,
        failure: &OnceLock<cpal::Error>,
        timeout: Duration,
    ) -> Result<(), AudioError> {
        let start = Instant::now();
        while !self.0.load(Ordering::Relaxed) && failure.get().is_none() {
            if producer.is_empty() {
                std::thread::sleep(Duration::from_millis(80));
                break;
            }
            if start.elapsed() >= timeout {
                return Err(std::io::Error::new(
                    std::io::ErrorKind::TimedOut,
                    "notification playback timed out",
                )
                .into());
            }
            std::thread::sleep(Duration::from_millis(10));
        }
        if let Some(err) = failure.get() {
            return Err(err.clone().into());
        }
        Ok(())
    }
}

#[test]
fn notification_distinguishes_stream_failure_timeout_and_stop() {
    let notification = Notification(AtomicBool::new(false));
    let (mut producer, _consumer) = HeapRb::new(1).split();
    assert!(producer.try_push([0.0; 2]).is_ok());
    let failure = Arc::new(OnceLock::new());
    let playback = Playback::Notification(Arc::clone(&failure));
    let wait = || notification.wait_for_playback(&producer, &failure, Duration::ZERO);

    playback.stream_error(cpal::Error::new(cpal::ErrorKind::Xrun));
    assert!(matches!(wait(), Err(AudioError::Io(e)) if e.kind() == std::io::ErrorKind::TimedOut));
    let cause = cpal::Error::with_message(cpal::ErrorKind::DeviceNotAvailable, "output unplugged");
    playback.stream_error(cause.clone());
    assert!(matches!(wait(), Err(AudioError::Cpal(e)) if e == cause));

    assert!(notification.close().is_ok());
    assert!(
        notification
            .wait_for_playback(&producer, &OnceLock::new(), Duration::ZERO)
            .is_ok()
    );
}

#[derive(Clone)]
enum Playback {
    Voice(Arc<SharedState>),
    Notification(Arc<OnceLock<cpal::Error>>),
}

impl Playback {
    fn stream_error(&self, err: cpal::Error) {
        if !stream_failed(&err) {
            return;
        }
        match self {
            Self::Voice(shared) => shared.stats.inc_playback_stream_error(),
            Self::Notification(failure) => {
                let _ = failure.set(err);
            }
        }
    }
}

fn open_playback_stream(
    host: &Host,
    device_id: &str,
    playback: Playback,
    consumer: HeapCons<[f32; 2]>,
    render_ref: HeapProd<f32>,
) -> Result<Stream, AudioError> {
    let device = Direction::Output.find(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_output_configs(),
        || device.default_output_config(),
        false,
    )?;
    let sample_format = supported.sample_format();
    let config = to_low_latency_config(&supported);

    let stream = match sample_format {
        SampleFormat::F32 => {
            build_playback_typed::<f32>(&device, &config, playback, consumer, render_ref)?
        }
        SampleFormat::I16 => {
            build_playback_typed::<i16>(&device, &config, playback, consumer, render_ref)?
        }
        SampleFormat::I32 => {
            build_playback_typed::<i32>(&device, &config, playback, consumer, render_ref)?
        }
        SampleFormat::U16 => {
            build_playback_typed::<u16>(&device, &config, playback, consumer, render_ref)?
        }
        other => return Err(AudioError::UnsupportedFormat(format!("{other:?}"))),
    };
    stream.play()?;
    Ok(stream)
}

fn build_playback_typed<T>(
    device: &cpal::Device,
    config: &StreamConfig,
    playback: Playback,
    mut consumer: HeapCons<[f32; 2]>,
    mut render_ref: HeapProd<f32>,
) -> Result<Stream, AudioError>
where
    T: SizedSample + FromSample<f32>,
{
    let channels = usize::from(config.channels);
    if channels == 0 {
        return Err(AudioError::InvalidBuffer(
            "output stream has 0 channels".into(),
        ));
    }
    let mut resampler = (config.sample_rate != TARGET_SAMPLE_RATE)
        .then(|| fixed_resampler(TARGET_SAMPLE_RATE, config.sample_rate, 2))
        .transpose()?;
    let max_resampled = resampler.as_ref().map_or(0, Resampler::output_frames_max);
    let mut resampled = [vec![0.0; max_resampled], vec![0.0; max_resampled]];
    let mut out_queue = VecDeque::with_capacity(max_resampled + CALLBACK_CHUNK_FRAMES);
    let errors = playback.clone();
    let mut pull = move |pairs: &mut [[f32; 2]]| {
        let popped = consumer.pop_slice(pairs);
        if popped < pairs.len() {
            pairs[popped..].fill([0.0; 2]);
            if let Playback::Voice(shared) = &playback {
                if shared.playback_active.load(Ordering::Relaxed) {
                    shared.stats.inc_playback_underrun();
                }
            }
        }
        // AEC uses a mono reference on the hardware playback clock.
        render_ref.push_iter(pairs.iter().map(|[l, r]| (l + r) * 0.5));
    };
    let write = move |frame: &mut [T], [left, right]: [f32; 2]| {
        if channels >= 2 {
            frame[0] = T::from_sample(left);
            frame[1] = T::from_sample(right);
            frame[2..].fill(T::from_sample(0.0));
        } else {
            frame.fill(T::from_sample(f32::midpoint(left, right)));
        }
    };
    Ok(device.build_output_stream(
        *config,
        move |data: &mut [T], _| {
            let mut pairs = [[0.0; 2]; CALLBACK_CHUNK_FRAMES];
            for chunk in data.chunks_mut(CALLBACK_CHUNK_FRAMES * channels) {
                let frames = chunk.len() / channels;
                if let Some(resampler) = resampler.as_mut() {
                    while out_queue.len() < frames {
                        pull(&mut pairs[..RESAMPLE_CHUNK]);
                        let input: [[f32; RESAMPLE_CHUNK]; 2] =
                            std::array::from_fn(|ch| std::array::from_fn(|i| pairs[i][ch]));
                        let Ok((_, n)) =
                            resampler.process_into_buffer(&input, &mut resampled, None)
                        else {
                            break;
                        };
                        if n == 0 {
                            break;
                        }
                        out_queue.extend((0..n).map(|i| [resampled[0][i], resampled[1][i]]));
                    }
                    for frame in chunk.chunks_exact_mut(channels) {
                        write(frame, out_queue.pop_front().unwrap_or_default());
                    }
                } else {
                    pull(&mut pairs[..frames]);
                    for (frame, &pair) in chunk.chunks_exact_mut(channels).zip(&pairs) {
                        write(frame, pair);
                    }
                }
            }
        },
        move |err| errors.stream_error(err),
        None,
    )?)
}

fn stream_failed(err: &cpal::Error) -> bool {
    !matches!(
        err.kind(),
        cpal::ErrorKind::DeviceChanged | cpal::ErrorKind::RealtimeDenied | cpal::ErrorKind::Xrun
    )
}

fn open_capture_stream(
    host: &Host,
    device_id: &str,
    shared: Arc<SharedState>,
    producer: HeapProd<f32>,
) -> Result<Stream, AudioError> {
    let device = Direction::Input.find(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_input_configs(),
        || device.default_input_config(),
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
    stream.play()?;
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
    let channels = usize::from(config.channels);
    if channels == 0 {
        return Err(AudioError::InvalidBuffer(
            "input stream has 0 channels".into(),
        ));
    }
    let in_rate = config.sample_rate;
    let mut resampler = MonoResampler::new(in_rate, TARGET_SAMPLE_RATE)?;
    let mut muted_resampler = MonoResampler::new(in_rate, TARGET_SAMPLE_RATE)?;
    let mut mono_scratch = [0.0f32; CALLBACK_CHUNK_FRAMES];
    let mut resampled = Vec::with_capacity(resampler.max_output_frames(CALLBACK_CHUNK_FRAMES));
    let err_shared = Arc::clone(&shared);

    Ok(device.build_input_stream(
        *config,
        move |data: &[T], _| {
            let muted = shared.input_muted.load(Ordering::Relaxed);
            let inv = 1.0 / (channels as f32);

            // Process arbitrarily large host callbacks in bounded chunks so scratch never reallocates.
            for chunk in data.chunks(CALLBACK_CHUNK_FRAMES * channels) {
                let chunk_frames = chunk.len() / channels;
                let mut detector = muted
                    .then(|| shared.muted_detector.try_lock().ok())
                    .flatten();
                if !muted || detector.as_ref().is_some_and(|d| d.is_some()) {
                    for (dst, frame) in mono_scratch[..chunk_frames]
                        .iter_mut()
                        .zip(chunk.chunks_exact(channels))
                    {
                        let sum: f32 = frame.iter().map(|&s| f32::from_sample(s)).sum();
                        *dst = sum * inv;
                    }
                }

                if muted {
                    if let Some(d) = detector.as_mut().and_then(|d| d.as_mut()) {
                        resampled.clear();
                        if muted_resampler
                            .process(&mono_scratch[..chunk_frames], &mut resampled)
                            .is_ok()
                        {
                            d.push(&resampled);
                        }
                    }
                    mono_scratch[..chunk_frames].fill(0.0);
                }
                resampled.clear();
                if resampler
                    .process(&mono_scratch[..chunk_frames], &mut resampled)
                    .is_err()
                {
                    continue;
                }

                let pushed = producer.push_slice(&resampled);
                if pushed < resampled.len() {
                    shared.stats.inc_capture_drop();
                }
                if !muted && producer.occupied_len() >= FRAME_SAMPLES {
                    shared.notify_capture_ready();
                }
            }
        },
        move |err| {
            if stream_failed(&err) {
                err_shared.stats.inc_capture_stream_error();
            }
        },
        None,
    )?)
}
