use std::collections::VecDeque;
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use cpal::traits::{DeviceTrait, HostTrait, StreamTrait};
use cpal::{
    BufferSize, FromSample, Host, Sample, SampleFormat, SizedSample, Stream, StreamConfig,
    SupportedBufferSize, SupportedStreamConfig,
};
use ringbuf::traits::{Consumer, Observer, Producer, Split};
use ringbuf::{HeapCons, HeapProd, HeapRb};

use crate::app_capture::{AppAudioCapture, list_audio_apps};
use crate::capture::CapturePipeline;
use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::error::AudioError;
use crate::mixer::SpeakerMixer;
use crate::mygo::{AudioApp, Device, SpeakerLevel};
use crate::resampler::{MonoResampler, RESAMPLE_CHUNK};
use crate::stats::AtomicStats;

const CAPTURE_RING_SAMPLES: usize = FRAME_SAMPLES * 8; // 160ms lock-free SPSC capture ring
const PLAYBACK_RING_SAMPLES: usize = FRAME_SAMPLES * 4; // 80ms lock-free SPSC playback ring
const RENDER_REF_RING_SAMPLES: usize = FRAME_SAMPLES * 8; // 160ms lock-free SPSC AEC far-end reference ring
const APP_AUDIO_RING_SAMPLES: usize = FRAME_SAMPLES * 8; // 160ms lock-free SPSC shared app audio ring
const DEFAULT_APP_AUDIO_VOLUME: f32 = 0.5;
const DEFAULT_GAIN: f32 = 1.0;
const MAX_GAIN: f32 = 2.0;
const PLAYBACK_CHUNK_SAMPLES: usize = 480; // 10ms chunk at 48kHz
const PLAYBACK_TARGET_RING_SAMPLES: usize = PLAYBACK_CHUNK_SAMPLES * 2; // keep <= 20ms buffered ahead
const LOW_LATENCY_BUFFER_FRAMES: u32 = 480; // 10ms hardware buffer preference at 48kHz
const CALLBACK_CHUNK_FRAMES: usize = 480; // bounded chunk size inside CPAL callbacks
const LEVEL_PUBLISH_INTERVAL: Duration = Duration::from_millis(60);

pub struct SharedState {
    pub stats: AtomicStats,
    pub output_muted: AtomicBool,
    pub input_muted: AtomicBool,
    pub noise_suppression: AtomicBool,
    pub echo_cancellation: AtomicBool,
    pub auto_leveling: AtomicBool,
    pub playback_active: AtomicBool,
    app_audio_volume_bits: AtomicU32,
    input_volume_bits: AtomicU32,
    output_volume_bits: AtomicU32,
    app_audio_alive: Mutex<Option<Arc<AtomicBool>>>,
    pub speaker_levels: Mutex<Vec<SpeakerLevel>>,
}

impl SharedState {
    pub fn new() -> Self {
        Self {
            stats: AtomicStats::new(),
            output_muted: AtomicBool::new(false),
            input_muted: AtomicBool::new(false),
            noise_suppression: AtomicBool::new(true),
            echo_cancellation: AtomicBool::new(true),
            auto_leveling: AtomicBool::new(true),
            playback_active: AtomicBool::new(false),
            app_audio_volume_bits: AtomicU32::new(DEFAULT_APP_AUDIO_VOLUME.to_bits()),
            input_volume_bits: AtomicU32::new(DEFAULT_GAIN.to_bits()),
            output_volume_bits: AtomicU32::new(DEFAULT_GAIN.to_bits()),
            app_audio_alive: Mutex::new(None),
            speaker_levels: Mutex::new(Vec::new()),
        }
    }

    pub fn set_app_audio_alive(&self, flag: Option<Arc<AtomicBool>>) {
        if let Ok(mut guard) = self.app_audio_alive.lock() {
            *guard = flag;
        }
    }

    pub fn is_app_audio_active(&self) -> bool {
        self.app_audio_alive
            .lock()
            .ok()
            .and_then(|guard| guard.as_ref().map(|flag| flag.load(Ordering::Acquire)))
            .unwrap_or(false)
    }

    pub fn set_app_audio_volume(&self, volume: f32) {
        let clamped = if volume.is_finite() {
            volume.clamp(0.0, 1.0)
        } else {
            DEFAULT_APP_AUDIO_VOLUME
        };
        self.app_audio_volume_bits
            .store(clamped.to_bits(), Ordering::Relaxed);
    }

    pub fn app_audio_volume(&self) -> f32 {
        f32::from_bits(self.app_audio_volume_bits.load(Ordering::Relaxed))
    }

    pub fn set_input_volume(&self, volume: f32) {
        let clamped = if volume.is_finite() {
            volume.clamp(0.0, MAX_GAIN)
        } else {
            DEFAULT_GAIN
        };
        self.input_volume_bits
            .store(clamped.to_bits(), Ordering::Relaxed);
    }

    pub fn input_volume(&self) -> f32 {
        f32::from_bits(self.input_volume_bits.load(Ordering::Relaxed))
    }

    pub fn set_output_volume(&self, volume: f32) {
        let clamped = if volume.is_finite() {
            volume.clamp(0.0, MAX_GAIN)
        } else {
            DEFAULT_GAIN
        };
        self.output_volume_bits
            .store(clamped.to_bits(), Ordering::Relaxed);
    }

    pub fn output_volume(&self) -> f32 {
        f32::from_bits(self.output_volume_bits.load(Ordering::Relaxed))
    }
}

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
    Shutdown,
}

pub enum MixerEvent {
    Opus {
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        packet: Vec<u8>,
    },
    Pcm {
        speaker_key: u64,
        samples: Vec<f32>,
    },
    RemoveSpeaker(u64),
    ResetAll,
    AttachSink(HeapProd<f32>),
    DetachSink,
    Shutdown,
}

/// Runs the dedicated non-RT playback DSP worker thread that owns `SpeakerMixer` exclusively
/// and feeds the CPAL playback callback through a lock-free SPSC ring buffer.
pub fn run_mixer_worker(rx: Receiver<MixerEvent>, shared: Arc<SharedState>) {
    let mut mixer = SpeakerMixer::new();
    let mut sink: Option<HeapProd<f32>> = None;
    let mut mix_buf = [0.0f32; PLAYBACK_CHUNK_SAMPLES];
    let mut last_level_publish = Instant::now() - LEVEL_PUBLISH_INTERVAL;

    let publish_levels = |mixer: &SpeakerMixer| {
        let levels: Vec<SpeakerLevel> = mixer
            .speaker_debug_snapshots()
            .into_iter()
            .map(|(speaker_key, snap)| SpeakerLevel {
                speaker_key,
                input_lufs: snap.input_lufs,
                output_lufs: snap.output_lufs,
                gain_db: snap.gain_db,
                noise_dbfs: snap.noise_dbfs,
                speech_prob: snap.speech_prob,
                limit_reason: snap.limit_reason.as_str().to_string(),
            })
            .collect();
        if let Ok(mut guard) = shared.speaker_levels.lock() {
            *guard = levels;
        }
    };

    let apply_event =
        |ev: MixerEvent, mixer: &mut SpeakerMixer, sink: &mut Option<HeapProd<f32>>| -> bool {
            match ev {
                MixerEvent::Opus {
                    speaker_key,
                    seq,
                    arrival_us,
                    packet,
                } => {
                    let _ = mixer.push_opus(speaker_key, seq, arrival_us, &packet, &shared.stats);
                }
                MixerEvent::Pcm {
                    speaker_key,
                    mut samples,
                } => {
                    let auto_leveling = shared.auto_leveling.load(Ordering::Relaxed);
                    let _ = mixer.push_pcm(speaker_key, &mut samples, auto_leveling);
                }
                MixerEvent::RemoveSpeaker(key) => {
                    mixer.remove_speaker(key);
                    publish_levels(mixer);
                }
                MixerEvent::ResetAll => {
                    mixer.clear();
                    publish_levels(mixer);
                }
                MixerEvent::AttachSink(prod) => {
                    *sink = Some(prod);
                    shared.playback_active.store(false, Ordering::Relaxed);
                }
                MixerEvent::DetachSink => {
                    *sink = None;
                    mixer.clear();
                    publish_levels(mixer);
                    shared.playback_active.store(false, Ordering::Relaxed);
                    shared.stats.set_jitter_buffer_ms(0);
                }
                MixerEvent::Shutdown => return false,
            }
            true
        };

    loop {
        while let Ok(ev) = rx.try_recv() {
            if !apply_event(ev, &mut mixer, &mut sink) {
                return;
            }
        }

        if let Some(prod) = sink.as_mut() {
            let mut produced_any = false;
            while !mixer.is_idle()
                && prod.occupied_len() < PLAYBACK_TARGET_RING_SAMPLES
                && prod.vacant_len() >= PLAYBACK_CHUNK_SAMPLES
            {
                let muted = shared.output_muted.load(Ordering::Relaxed);
                let auto_leveling = shared.auto_leveling.load(Ordering::Relaxed);
                let produced = mixer.mix_into(&mut mix_buf, muted, auto_leveling, &shared.stats);
                if produced {
                    produced_any = true;
                    let out_vol = shared.output_volume();
                    if (out_vol - 1.0).abs() > 1e-4 {
                        for sample in &mut mix_buf {
                            *sample = (*sample * out_vol).clamp(-1.0, 1.0);
                        }
                    }
                    let _ = prod.push_slice(&mix_buf);
                } else {
                    break;
                }
            }
            if produced_any && last_level_publish.elapsed() >= LEVEL_PUBLISH_INTERVAL {
                publish_levels(&mixer);
                last_level_publish = Instant::now();
            }
            shared
                .playback_active
                .store(!mixer.is_idle(), Ordering::Relaxed);
        }

        if mixer.is_idle() || sink.is_none() {
            match rx.recv() {
                Ok(ev) => {
                    if !apply_event(ev, &mut mixer, &mut sink) {
                        return;
                    }
                }
                Err(_) => return,
            }
        } else {
            match rx.recv_timeout(Duration::from_millis(2)) {
                Ok(ev) => {
                    if !apply_event(ev, &mut mixer, &mut sink) {
                        return;
                    }
                }
                Err(RecvTimeoutError::Timeout) => {}
                Err(RecvTimeoutError::Disconnected) => return,
            }
        }
    }
}

/// Runs the single-owner audio device controller thread managing CPAL streams.
pub fn run_controller(
    cmd_rx: Receiver<Command>,
    mixer_tx: Sender<MixerEvent>,
    shared: Arc<SharedState>,
    capture: Arc<Mutex<CapturePipeline>>,
) {
    let host = cpal::default_host();
    let mut playback_stream: Option<Stream> = None;
    let mut capture_stream: Option<Stream> = None;
    let mut app_capture: Option<AppAudioCapture> = None;

    while let Ok(cmd) = cmd_rx.recv() {
        match cmd {
            Command::InputDevices(reply) => {
                let _ = reply.send(list_input_devices(&host));
            }
            Command::OutputDevices(reply) => {
                let _ = reply.send(list_output_devices(&host));
            }
            Command::AudioApps(reply) => {
                let _ = reply.send(list_audio_apps());
            }
            Command::StartPlayback { device_id, reply } => {
                let rb = HeapRb::<f32>::new(PLAYBACK_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let ref_rb = HeapRb::<f32>::new(RENDER_REF_RING_SAMPLES);
                let (ref_prod, ref_cons) = ref_rb.split();
                // Open the replacement stream before dropping the existing one so a bad device
                // never kills an active working stream.
                let res =
                    open_playback_stream(&host, &device_id, Arc::clone(&shared), cons, ref_prod)
                        .map(|new_stream| {
                            if let Ok(mut cap) = capture.lock() {
                                cap.attach_render_ref(ref_cons);
                            }
                            let _ = mixer_tx.send(MixerEvent::AttachSink(prod));
                            playback_stream = Some(new_stream);
                        });
                let _ = reply.send(res);
            }
            Command::StopPlayback(reply) => {
                drop(playback_stream.take());
                if let Ok(mut cap) = capture.lock() {
                    cap.detach_render_ref();
                }
                let _ = mixer_tx.send(MixerEvent::DetachSink);
                let _ = reply.send(Ok(()));
            }
            Command::StartCapture { device_id, reply } => {
                let rb = HeapRb::<f32>::new(CAPTURE_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let res = open_capture_stream(&host, &device_id, Arc::clone(&shared), prod)
                    .and_then(|new_stream| {
                        let mut cap = capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                        cap.attach_consumer(cons);
                        capture_stream = Some(new_stream);
                        Ok(())
                    });
                let _ = reply.send(res);
            }
            Command::StopCapture(reply) => {
                drop(capture_stream.take());
                if let Ok(mut cap) = capture.lock() {
                    cap.detach_consumer();
                }
                let _ = reply.send(Ok(()));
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
                let rb = HeapRb::<f32>::new(APP_AUDIO_RING_SAMPLES);
                let (prod, cons) = rb.split();
                let res = AppAudioCapture::start(&app_id, prod).and_then(|mut new_cap| {
                    let alive = new_cap.alive_flag();
                    let attach_res = capture
                        .lock()
                        .map_err(|_| AudioError::LockPoisoned)
                        .and_then(|mut cap| cap.attach_app_audio(cons, Arc::clone(&alive)));
                    if let Err(err) = attach_res {
                        new_cap.stop();
                        return Err(err);
                    }
                    shared.set_app_audio_alive(Some(alive));
                    let old = app_capture.replace(new_cap);
                    if let Some(mut old_cap) = old {
                        old_cap.stop();
                    }
                    Ok(())
                });
                let _ = reply.send(res);
            }
            Command::StopAppAudio(reply) => {
                stop_app_audio(&mut app_capture, &capture, &shared);
                let _ = reply.send(Ok(()));
            }
            Command::Shutdown => {
                stop_app_audio(&mut app_capture, &capture, &shared);
                drop(capture_stream.take());
                drop(playback_stream.take());
                if let Ok(mut cap) = capture.lock() {
                    cap.detach_consumer();
                    cap.detach_render_ref();
                }
                let _ = mixer_tx.send(MixerEvent::DetachSink);
                break;
            }
        }
    }
}

/// Detaches app audio from the mixer first so no stale samples are transmitted while the
/// capture worker joins and cleans up OS resources.
fn stop_app_audio(
    app_capture: &mut Option<AppAudioCapture>,
    capture: &Mutex<CapturePipeline>,
    shared: &SharedState,
) {
    shared.set_app_audio_alive(None);
    if let Ok(mut cap) = capture.lock() {
        cap.detach_app_audio();
    }
    if let Some(mut old) = app_capture.take() {
        old.stop();
    }
}

fn device_to_dto(dev: &cpal::Device, default_id: Option<&str>) -> Option<Device> {
    let id = dev.id().ok()?.to_string();
    let name = dev
        .description()
        .map(|d| d.name().to_string())
        .unwrap_or_else(|_| id.clone());
    let is_default = default_id.is_some_and(|def| def == id);
    Some(Device {
        id,
        name,
        is_default,
    })
}

fn list_input_devices(host: &Host) -> Result<Vec<Device>, AudioError> {
    let default_id = host
        .default_input_device()
        .and_then(|d| d.id().ok().map(|id| id.to_string()));
    let iter = host.input_devices()?;
    Ok(iter
        .filter_map(|d| device_to_dto(&d, default_id.as_deref()))
        .collect())
}

fn list_output_devices(host: &Host) -> Result<Vec<Device>, AudioError> {
    let default_id = host
        .default_output_device()
        .and_then(|d| d.id().ok().map(|id| id.to_string()));
    let iter = host.output_devices()?;
    Ok(iter
        .filter_map(|d| device_to_dto(&d, default_id.as_deref()))
        .collect())
}

fn find_input_device(host: &Host, device_id: &str) -> Result<cpal::Device, AudioError> {
    if device_id.is_empty() {
        return host
            .default_input_device()
            .ok_or(AudioError::NoDefaultDevice);
    }
    for dev in host.input_devices()? {
        if dev.id().ok().is_some_and(|id| id.to_string() == device_id) {
            return Ok(dev);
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
    for dev in host.output_devices()? {
        if dev.id().ok().is_some_and(|id| id.to_string() == device_id) {
            return Ok(dev);
        }
    }
    Err(AudioError::DeviceNotFound(device_id.to_string()))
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
        let mut best: Option<((bool, u8, bool), SupportedStreamConfig)> = None;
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

fn open_playback_stream(
    host: &Host,
    device_id: &str,
    shared: Arc<SharedState>,
    consumer: HeapCons<f32>,
    render_ref: HeapProd<f32>,
) -> Result<Stream, AudioError> {
    let device = find_output_device(host, device_id)?;
    let supported = choose_preferred_config(
        device.supported_output_configs(),
        || device.default_output_config(),
        false,
    )?;
    let sample_format = supported.sample_format();
    let config = to_low_latency_config(&supported);

    let stream = match sample_format {
        SampleFormat::F32 => {
            build_playback_typed::<f32>(&device, &config, shared, consumer, render_ref)?
        }
        SampleFormat::I16 => {
            build_playback_typed::<i16>(&device, &config, shared, consumer, render_ref)?
        }
        SampleFormat::I32 => {
            build_playback_typed::<i32>(&device, &config, shared, consumer, render_ref)?
        }
        SampleFormat::U16 => {
            build_playback_typed::<u16>(&device, &config, shared, consumer, render_ref)?
        }
        other => return Err(AudioError::UnsupportedFormat(format!("{other:?}"))),
    };
    stream.play()?;
    Ok(stream)
}

fn build_playback_typed<T>(
    device: &cpal::Device,
    config: &StreamConfig,
    shared: Arc<SharedState>,
    mut consumer: HeapCons<f32>,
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
    let out_rate = config.sample_rate;
    let mut resampler = MonoResampler::new(TARGET_SAMPLE_RATE, out_rate)?;
    let mut pull_scratch = [0.0f32; CALLBACK_CHUNK_FRAMES];
    let max_resampled = resampler.max_output_frames(RESAMPLE_CHUNK);
    let mut resampled = Vec::with_capacity(max_resampled);
    let mut out_queue: VecDeque<f32> =
        VecDeque::with_capacity(max_resampled * 2 + CALLBACK_CHUNK_FRAMES);
    let err_shared = Arc::clone(&shared);

    Ok(device.build_output_stream(
        *config,
        move |data: &mut [T], _| {
            let err_flag = &shared;
            if out_rate == TARGET_SAMPLE_RATE {
                // Fast path: direct bounded chunk transfer from lock-free SPSC, zero allocs.
                for chunk in data.chunks_mut(CALLBACK_CHUNK_FRAMES * channels) {
                    let chunk_frames = chunk.len() / channels;
                    let popped = consumer.pop_slice(&mut pull_scratch[..chunk_frames]);
                    if popped < chunk_frames {
                        pull_scratch[popped..chunk_frames].fill(0.0);
                        if err_flag.playback_active.load(Ordering::Relaxed) {
                            err_flag.stats.inc_playback_underrun();
                        }
                    }
                    // Mirror exact hardware-clocked playback samples (including silence) to AEC3.
                    let _ = render_ref.push_slice(&pull_scratch[..chunk_frames]);
                    for (frame, &sample) in chunk
                        .chunks_exact_mut(channels)
                        .zip(pull_scratch[..chunk_frames].iter())
                    {
                        frame.fill(T::from_sample(sample));
                    }
                }
                return;
            }

            // Resampled path: bounded chunks with explicit error exit (never loops forever).
            for chunk in data.chunks_mut(CALLBACK_CHUNK_FRAMES * channels) {
                let chunk_frames = chunk.len() / channels;
                let mut iterations = 0usize;
                while out_queue.len() < chunk_frames && iterations < 8 {
                    iterations += 1;
                    let popped = consumer.pop_slice(&mut pull_scratch[..RESAMPLE_CHUNK]);
                    if popped < RESAMPLE_CHUNK {
                        pull_scratch[popped..RESAMPLE_CHUNK].fill(0.0);
                        if err_flag.playback_active.load(Ordering::Relaxed) {
                            err_flag.stats.inc_playback_underrun();
                        }
                    }
                    let _ = render_ref.push_slice(&pull_scratch[..RESAMPLE_CHUNK]);
                    resampled.clear();
                    if resampler
                        .process(&pull_scratch[..RESAMPLE_CHUNK], &mut resampled)
                        .is_err()
                    {
                        break;
                    }
                    for &s in &resampled {
                        if out_queue.len() == out_queue.capacity() {
                            out_queue.pop_front();
                        }
                        out_queue.push_back(s);
                    }
                }

                for frame in chunk.chunks_exact_mut(channels) {
                    let sample = out_queue.pop_front().unwrap_or(0.0);
                    frame.fill(T::from_sample(sample));
                }
            }
        },
        move |_err| {
            err_shared.stats.inc_playback_stream_error();
        },
        None,
    )?)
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
                if muted {
                    mono_scratch[..chunk_frames].fill(0.0);
                } else {
                    for (dst, frame) in mono_scratch[..chunk_frames]
                        .iter_mut()
                        .zip(chunk.chunks_exact(channels))
                    {
                        let sum: f32 = frame.iter().map(|&s| f32::from_sample(s)).sum();
                        *dst = sum * inv;
                    }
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
            }
        },
        move |_err| {
            err_shared.stats.inc_capture_stream_error();
        },
        None,
    )?)
}
