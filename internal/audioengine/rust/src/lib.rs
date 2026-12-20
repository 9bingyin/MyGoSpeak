#![deny(unsafe_code)]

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

mod aec;
mod app_mix;
mod capture;
mod denoise;
mod device;
mod dsp;
mod error;
mod jitter;
mod leveler;
mod mixer;
mod resampler;
mod speech;
mod state;
mod stats;

pub use device::make_effect;
pub use speech::make_speech;

use std::sync::atomic::Ordering;
use std::sync::mpsc::{self, Sender, SyncSender};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use capture::CapturePipeline;
use denoise::NoiseMode;
use device::{Command, run_controller};
use dsp::FRAME_SAMPLES;
use error::{AudioError, combine};
use mixer::run_mixer_worker;
use mygo::{AudioApp, Buffer, Device, Engine, Error, SpeakerGain, SpeakerLevel, Stats};
use state::{MixerEvent, SharedState};
use stats_alloc::{INSTRUMENTED_SYSTEM, StatsAlloc};

#[global_allocator]
static ALLOCATOR: &StatsAlloc<std::alloc::System> = &INSTRUMENTED_SYSTEM;

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    AudioEngine::new().map(|engine| Arc::new(engine) as Arc<dyn Engine>)
}

impl From<AudioError> for Error {
    fn from(err: AudioError) -> Self {
        Self::other(err.to_string())
    }
}

impl From<device::Device> for Device {
    fn from(src: device::Device) -> Self {
        Self {
            id: src.id,
            name: src.name,
            is_default: src.is_default,
        }
    }
}
impl From<app_audio_capture::AudioApp> for AudioApp {
    fn from(src: app_audio_capture::AudioApp) -> Self {
        Self {
            pid: src.pid,
            id: src.id,
            name: src.name,
            active: src.active,
        }
    }
}
impl From<SpeakerGain> for state::SpeakerGain {
    fn from(src: SpeakerGain) -> Self {
        Self {
            volume: src.volume,
            level_key: src.level_key,
        }
    }
}
impl From<SpeakerLevel> for state::SpeakerLevel {
    fn from(src: SpeakerLevel) -> Self {
        Self {
            level_key: src.level_key,
            speech_lufs: src.speech_lufs,
            learned_at: src.learned_at,
        }
    }
}
impl From<state::SpeakerLevel> for SpeakerLevel {
    fn from(src: state::SpeakerLevel) -> Self {
        Self {
            level_key: src.level_key,
            speech_lufs: src.speech_lufs,
            learned_at: src.learned_at,
        }
    }
}
impl From<stats::Stats> for Stats {
    fn from(src: stats::Stats) -> Self {
        Self {
            rust_heap_bytes: src.rust_heap_bytes,
            playback_stream_errors: src.playback_stream_errors,
            last_decoder_error: src.last_decoder_error,
            capture_stream_errors: src.capture_stream_errors,
            playback_underruns: src.playback_underruns,
            capture_drops: src.capture_drops,
            packets_received: src.packets_received,
            packets_invalid: src.packets_invalid,
            packets_late: src.packets_late,
            packets_duplicate: src.packets_duplicate,
            packets_reordered: src.packets_reordered,
            frames_fec: src.frames_fec,
            frames_plc: src.frames_plc,
            jitter_buffer_ms: src.jitter_buffer_ms,
            mic_level_dbfs: src.mic_level_dbfs,
            speech_probability: src.speech_probability,
            local_snr_db: src.local_snr_db,
            echo_reduction_db: src.echo_reduction_db,
            echo_delay_ms: src.echo_delay_ms,
            mean_gain_db: src.mean_gain_db,
        }
    }
}

struct EngineWorkers {
    cmd_tx: Sender<Command>,
    ctl_handle: JoinHandle<Result<(), AudioError>>,
    mix_handle: JoinHandle<()>,
}

struct AudioEngine {
    workers: Mutex<Option<EngineWorkers>>,
    mixer: SyncSender<MixerEvent>,
    shared: Arc<SharedState>,
    capture: Arc<Mutex<CapturePipeline>>,
}

impl AudioEngine {
    fn new() -> Result<Self, Error> {
        let shared = Arc::new(SharedState::new());
        let capture = Arc::new(Mutex::new(CapturePipeline::new()?));

        let (cmd_tx, cmd_rx) = mpsc::channel::<Command>();
        let (mixer, mixer_rx) = mpsc::sync_channel(128);

        let mix_shared = Arc::clone(&shared);
        let mix_handle = thread::Builder::new()
            .name("audioengine-mix".to_string())
            .spawn(move || run_mixer_worker(&mixer_rx, &mix_shared))
            .map_err(AudioError::from)?;

        let ctl_shared = Arc::clone(&shared);
        let ctl_capture = Arc::clone(&capture);
        let ctl_mixer = mixer.clone();
        let ctl_handle = thread::Builder::new()
            .name("audioengine-ctl".to_string())
            .spawn(move || run_controller(&cmd_rx, &ctl_mixer, &ctl_shared, &ctl_capture))
            .map_err(AudioError::from)?;

        Ok(Self {
            workers: Mutex::new(Some(EngineWorkers {
                cmd_tx,
                ctl_handle,
                mix_handle,
            })),
            mixer,
            shared,
            capture,
        })
    }

    fn send_command<T>(
        &self,
        build: impl FnOnce(Sender<Result<T, AudioError>>) -> Command,
    ) -> Result<T, Error> {
        let (reply_tx, reply_rx) = mpsc::channel();
        {
            let workers = self.workers.lock().map_err(|_| AudioError::LockPoisoned)?;
            let tx = &workers.as_ref().ok_or(AudioError::Closed)?.cmd_tx;
            tx.send(build(reply_tx)).map_err(|_| AudioError::Closed)?;
        }
        reply_rx
            .recv()
            .map_err(|_| AudioError::Closed)?
            .map_err(Into::into)
    }

    fn send_mixer(&self, ev: MixerEvent) -> Result<(), Error> {
        self.mixer.send(ev).map_err(|_| AudioError::Closed)?;
        Ok(())
    }

    fn poll_capture(
        &self,
        mut buf: Buffer,
        required: usize,
        mut step: impl FnMut(&mut CapturePipeline, &mut [u8]) -> Option<Result<usize, AudioError>>,
    ) -> Result<i64, Error> {
        if buf.len() < required {
            return Err(AudioError::InvalidBuffer(format!(
                "capture buffer too small: {} < {required}",
                buf.len()
            ))
            .into());
        }
        // Return to Go once per frame even during silence so cancellation stays bounded.
        let deadline = Instant::now() + Duration::from_millis(20);
        loop {
            {
                let mut cap = self.capture.lock().map_err(|_| AudioError::LockPoisoned)?;
                if let Some(result) = step(&mut cap, buf.bytes_mut()) {
                    return Ok(result? as i64);
                }
            }
            let now = Instant::now();
            if now >= deadline {
                return Ok(-1);
            }
            self.shared.wait_capture(deadline - now)?;
        }
    }

    fn shutdown(&self) -> Result<(), AudioError> {
        let (workers, lock) = match self.workers.lock() {
            Ok(mut guard) => (guard.take(), Ok(())),
            Err(err) => (err.into_inner().take(), Err(AudioError::LockPoisoned)),
        };
        let Some(workers) = workers else {
            return lock;
        };
        // Closing the only command sender lets the controller drain accepted requests.
        drop(workers.cmd_tx);
        let controller = workers
            .ctl_handle
            .join()
            .unwrap_or(Err(AudioError::WorkerPanicked("audio controller")));
        // A disconnected mixer is already exiting; join reports its actual failure.
        let _ = self.mixer.send(MixerEvent::Shutdown);
        let mixer = workers
            .mix_handle
            .join()
            .map_err(|_| AudioError::WorkerPanicked("audio mixer"));
        combine(lock, combine(controller, mixer))
    }
}

impl Drop for AudioEngine {
    fn drop(&mut self) {
        if let Err(err) = self.shutdown() {
            eprintln!("{err}");
        }
    }
}

impl Engine for AudioEngine {
    fn close(&self) -> Result<(), Error> {
        self.shutdown()?;
        Ok(())
    }

    fn input_devices(&self) -> Result<Vec<Device>, Error> {
        Ok(self
            .send_command(Command::InputDevices)?
            .into_iter()
            .map(Into::into)
            .collect())
    }

    fn output_devices(&self) -> Result<Vec<Device>, Error> {
        Ok(self
            .send_command(Command::OutputDevices)?
            .into_iter()
            .map(Into::into)
            .collect())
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

    fn audio_apps(&self) -> Result<Vec<AudioApp>, Error> {
        Ok(self
            .send_command(Command::AudioApps)?
            .into_iter()
            .map(Into::into)
            .collect())
    }

    fn start_app_audio(&self, app_id: String) -> Result<(), Error> {
        self.send_command(|reply| Command::StartAppAudio { app_id, reply })
    }

    fn stop_app_audio(&self) -> Result<(), Error> {
        self.send_command(Command::StopAppAudio)
    }

    fn app_audio_active(&self) -> Result<bool, Error> {
        Ok(self.shared.is_app_audio_active())
    }

    fn set_app_audio_volume(&self, volume: f64) -> Result<(), Error> {
        self.shared.set_app_audio_volume(volume as f32);
        Ok(())
    }

    fn set_input_volume(&self, volume: f64) -> Result<(), Error> {
        self.shared.set_input_volume(volume as f32);
        Ok(())
    }

    fn set_output_volume(&self, volume: f64) -> Result<(), Error> {
        self.shared.set_output_volume(volume as f32);
        Ok(())
    }

    fn set_output_muted(&self, muted: bool) -> Result<(), Error> {
        self.shared.output_muted.store(muted, Ordering::Relaxed);
        Ok(())
    }

    fn set_input_muted(&self, muted: bool) -> Result<(), Error> {
        let was_muted = self.shared.input_muted.swap(muted, Ordering::Relaxed);
        if muted && !was_muted {
            self.capture
                .lock()
                .map_err(|_| AudioError::LockPoisoned)?
                .reset_mic();
        }
        Ok(())
    }

    fn set_muted_speech_detection(&self, enabled: bool) -> Result<(), Error> {
        let detector = enabled.then(denoise::MutedDetector::new);
        *self
            .shared
            .muted_detector
            .lock()
            .map_err(|_| AudioError::LockPoisoned)? = detector;
        Ok(())
    }

    fn take_muted_speech(&self) -> Result<bool, Error> {
        let mut detector = self
            .shared
            .muted_detector
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        Ok(detector
            .as_mut()
            .is_some_and(denoise::MutedDetector::take_speech))
    }

    fn set_voice_packet_loss(&self, percent: i32) -> Result<(), Error> {
        self.capture
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?
            .set_voice_packet_loss(percent)?;
        Ok(())
    }

    fn set_noise_suppression(&self, mode: mygo::NoiseMode) -> Result<(), Error> {
        let mode = match mode {
            mygo::NoiseMode::NoiseRNNoise => NoiseMode::RnNoise,
            mygo::NoiseMode::NoiseDeepFilterNet3 => NoiseMode::DeepFilterNet3,
            mygo::NoiseMode::NoiseWebRTC => NoiseMode::WebRtc,
            mygo::NoiseMode::NoiseOff => NoiseMode::Off,
        };
        self.capture
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?
            .set_noise(mode);
        Ok(())
    }

    fn set_echo_cancellation(&self, enabled: bool) -> Result<(), Error> {
        self.capture
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?
            .set_echo(enabled);
        Ok(())
    }

    fn set_mic_leveling(&self, enabled: bool) -> Result<(), Error> {
        self.capture
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?
            .set_mic_leveling(enabled);
        Ok(())
    }

    fn set_auto_leveling(&self, enabled: bool) -> Result<(), Error> {
        self.shared.auto_leveling.store(enabled, Ordering::Relaxed);
        Ok(())
    }

    fn set_target_lufs(&self, target: f64) -> Result<(), Error> {
        if !target.is_finite() || target >= 0.0 {
            return Err(Error::other("invalid target loudness".to_string()));
        }
        self.send_mixer(MixerEvent::TargetLufs(target))?;
        self.capture
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?
            .target_lufs = target;
        Ok(())
    }

    fn restore_speaker_levels(&self, levels: Vec<SpeakerLevel>) -> Result<(), Error> {
        self.send_mixer(MixerEvent::RestoreSpeakerLevels(
            levels.into_iter().map(Into::into).collect(),
        ))
    }

    fn speaker_levels(&self) -> Result<Vec<SpeakerLevel>, Error> {
        let (tx, rx) = mpsc::channel();
        self.send_mixer(MixerEvent::SpeakerLevels(tx))?;
        Ok(rx
            .recv()
            .map_err(|_| AudioError::Closed)?
            .into_iter()
            .map(Into::into)
            .collect())
    }

    fn write_speaker_opus(
        &self,
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        gain: SpeakerGain,
        buf: Buffer,
        byte_len: i64,
    ) -> Result<(), Error> {
        let len = usize::try_from(byte_len)
            .map_err(|_| AudioError::InvalidBuffer(format!("negative byte_len: {byte_len}")))?;
        let raw = buf.bytes();
        if len > raw.len() {
            return Err(AudioError::InvalidBuffer(format!(
                "invalid opus byte_len={len} for buffer len={}",
                raw.len()
            ))
            .into());
        }
        self.send_mixer(MixerEvent::opus(
            speaker_key,
            seq,
            arrival_us,
            gain.into(),
            &raw[..len],
        )?)
    }

    fn write_speaker_pcm(&self, speaker_key: u64, buf: Buffer, byte_len: i64) -> Result<(), Error> {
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
        for chunk in raw[..len].as_chunks::<4>().0.chunks(FRAME_SAMPLES) {
            let mut samples = [0.0; FRAME_SAMPLES];
            for (dst, &bytes) in samples.iter_mut().zip(chunk) {
                *dst = f32::from_le_bytes(bytes);
            }
            self.send_mixer(MixerEvent::Pcm {
                speaker_key,
                samples,
                len: chunk.len(),
            })?;
        }
        Ok(())
    }

    fn remove_speaker(&self, speaker_key: u64) -> Result<(), Error> {
        self.send_mixer(MixerEvent::RemoveSpeaker(speaker_key))
    }

    fn reset_speakers(&self) -> Result<(), Error> {
        self.send_mixer(MixerEvent::ResetAll)
    }

    fn poll_capture_opus(&self, buf: Buffer, gate: mygo::MicGate) -> Result<i64, Error> {
        self.poll_capture(buf, 1, |cap, out| {
            cap.step_opus_at(&self.shared, out, Instant::now(), gate)
        })
    }

    fn poll_capture_pcm(&self, buf: Buffer) -> Result<i64, Error> {
        self.poll_capture(buf, FRAME_SAMPLES * 4, |cap, out| {
            cap.step_pcm(&self.shared, out)
        })
    }

    fn set_mic_monitor(&self, enabled: bool) -> Result<(), Error> {
        self.capture
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?
            .set_monitor(enabled.then(|| self.mixer.clone()));
        if !enabled {
            self.send_mixer(MixerEvent::RemoveSpeaker(0))?;
        }
        Ok(())
    }

    fn set_diagnostics(&self, enabled: bool) -> Result<(), Error> {
        self.shared.stats.set_enabled(enabled);
        Ok(())
    }

    fn stats(&self) -> Result<Stats, Error> {
        let mut stats = self.shared.stats.snapshot();
        let heap = ALLOCATOR.stats();
        stats.rust_heap_bytes = heap.bytes_allocated.saturating_sub(heap.bytes_deallocated) as u64;
        if !self.shared.input_muted.load(Ordering::Relaxed) {
            self.capture
                .lock()
                .map_err(|_| AudioError::LockPoisoned)?
                .update_stats(&mut stats, self.shared.stats.enabled(), Instant::now());
        }
        Ok(stats.into())
    }
}

#[test]
fn shutdown_returns_controller_error_after_joining_mixer() -> Result<(), AudioError> {
    let (cmd_tx, cmd_rx) = mpsc::channel();
    let (mixer, rx) = mpsc::sync_channel(1);
    let ctl_handle = thread::spawn(move || {
        assert!(cmd_rx.recv().is_err());
        Err(AudioError::LockPoisoned)
    });
    let mix_handle = thread::spawn(move || {
        assert!(matches!(rx.recv(), Ok(MixerEvent::Shutdown)));
    });
    let engine = AudioEngine {
        workers: Mutex::new(Some(EngineWorkers {
            cmd_tx,
            ctl_handle,
            mix_handle,
        })),
        mixer,
        shared: Arc::new(SharedState::new()),
        capture: Arc::new(Mutex::new(CapturePipeline::new()?)),
    };
    assert!(matches!(engine.shutdown(), Err(AudioError::LockPoisoned)));
    engine.shutdown()?;

    // A poisoned lock must still be reported after both workers have exited.
    let workers = &engine.workers;
    let _ = std::panic::catch_unwind(|| {
        let _guard = workers.lock();
        panic!("poison workers");
    });
    assert!(matches!(engine.shutdown(), Err(AudioError::LockPoisoned)));
    workers.clear_poison();
    Ok(())
}

#[cfg(test)]
mod latency_tests {
    use std::time::Instant;

    use crate::aec::{AEC_FRAME_SAMPLES, WebRtcProcessor};
    use crate::denoise::{Denoiser, NoiseMode};
    use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};
    use crate::error::AudioError;
    use crate::jitter::MAX_RECV_OPUS_BYTES;
    use crate::leveler::{FrameKind, SpeakerLeveler};
    use crate::mixer::SpeakerMixer;
    use crate::resampler::MonoResampler;
    use crate::stats::AtomicStats;
    use opus_codec::{Channels, Decoder, Encoder};

    fn make_speech_frame(idx: usize, amp: f32) -> [f32; FRAME_SAMPLES] {
        let base = idx * FRAME_SAMPLES;
        let mut frame = [0.0f32; FRAME_SAMPLES];
        for (i, s) in frame.iter_mut().enumerate() {
            let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
            *s = amp * (2.0 * std::f32::consts::PI * 240.0 * t).sin()
                + (amp * 0.4) * (2.0 * std::f32::consts::PI * 620.0 * t).sin();
        }
        frame
    }

    fn summarize_us(name: &str, mut samples_us: Vec<f64>) {
        samples_us.sort_by(f64::total_cmp);
        let n = samples_us.len();
        let p50 = samples_us[n * 50 / 100];
        let p95 = samples_us[n * 95 / 100];
        let p99 = samples_us[(n * 99 / 100).min(n - 1)];
        let max = samples_us[n - 1];
        println!("{name:<40} p50={p50:7.1}us  p95={p95:7.1}us  p99={p99:7.1}us  max={max:7.1}us");
    }

    #[test]
    #[ignore = "run with `cargo test --release -- --ignored --nocapture` for DSP benchmark"]
    fn rust_dsp_frame_latency_report() -> Result<(), AudioError> {
        const WARMUP: usize = 25;
        const ITERS: usize = 300;

        let mut aec = WebRtcProcessor::new(true, false);
        let mut aec_times = Vec::with_capacity(ITERS);
        let far_zero = [0.0f32; AEC_FRAME_SAMPLES];
        let mut process_aec = |frame: &mut [f32; FRAME_SAMPLES]| {
            for chunk in frame.as_chunks_mut::<AEC_FRAME_SAMPLES>().0 {
                aec.analyze_render(&far_zero);
                aec.process_capture_in_place(chunk);
            }
        };
        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            process_aec(&mut frame);
            if i >= WARMUP {
                aec_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let measure_denoiser = |ns: &mut Denoiser| {
            let mut times = Vec::with_capacity(ITERS);
            for i in 0..(WARMUP + ITERS) {
                let mut frame = make_speech_frame(i, 0.25);
                let t0 = Instant::now();
                ns.process_in_place(&mut frame);
                if i >= WARMUP {
                    times.push(t0.elapsed().as_secs_f64() * 1e6);
                }
            }
            times
        };
        let mut ns = Denoiser::new(NoiseMode::RnNoise);
        let ns_times = measure_denoiser(&mut ns);
        let df_times = measure_denoiser(&mut Denoiser::new(NoiseMode::DeepFilterNet3));

        let mut enc = Encoder::voice()?;
        let mut dec = Decoder::new(Channels::Mono)?;
        let mut enc_times = Vec::with_capacity(ITERS);
        let mut dec_times = Vec::with_capacity(ITERS);
        let mut full_times = Vec::with_capacity(ITERS);
        let mut pkt = [0u8; MAX_RECV_OPUS_BYTES];
        let mut lvl = SpeakerLeveler::new(None, crate::leveler::DEFAULT_TARGET_LUFS);
        let mut lvl_times = Vec::with_capacity(ITERS);

        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            process_aec(&mut frame);
            ns.process_in_place(&mut frame);
            let t1 = Instant::now();
            let n = enc.encode_frame(&frame, &mut pkt)?;
            let t2 = Instant::now();
            let decoded = dec.decode_packet(&pkt[..n])?;
            let t3 = Instant::now();
            lvl.process_in_place(
                decoded,
                FrameKind::Normal,
                crate::leveler::DEFAULT_TARGET_LUFS,
            );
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
        let mut out = [[0.0f32; 2]; FRAME_SAMPLES];
        for i in 0..(WARMUP + ITERS) {
            let mut f1 = make_speech_frame(i, 0.2);
            let mut f2 = make_speech_frame(i, 0.15);
            let mut f3 = make_speech_frame(i, 0.3);
            let mut f4 = make_speech_frame(i, 0.1);
            let t0 = Instant::now();
            mixer_lvl.push_pcm(1, &mut f1, true);
            mixer_lvl.push_pcm(2, &mut f2, true);
            mixer_lvl.push_pcm(3, &mut f3, true);
            mixer_lvl.push_pcm(4, &mut f4, true);
            mixer_lvl.mix_into(&mut out, false, true, 1.0, &bench_stats);
            if i >= WARMUP {
                mix_lvl_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let mut resamp = MonoResampler::new(44_100, 48_000)?;
        let mut resamp_times = Vec::with_capacity(ITERS);
        let mut resamp_out = Vec::with_capacity(resamp.max_output_frames(882));
        for i in 0..(WARMUP + ITERS) {
            let frame = make_speech_frame(i, 0.2);
            resamp_out.clear();
            let t0 = Instant::now();
            resamp.process(&frame[..882], &mut resamp_out)?;
            if i >= WARMUP {
                resamp_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        println!("--- Pure Rust Full Audio Pipeline (per 20ms frame) ---");
        summarize_us("AEC3 (sonora, 2x10ms)", aec_times);
        summarize_us("RNNoise (nnnoiseless, 2x10ms)", ns_times);
        summarize_us("DeepFilterNet 3 (2x10ms)", df_times);
        summarize_us("libopus Encode (VoIP 48k mono)", enc_times);
        summarize_us("libopus Decode (VoIP 48k mono)", dec_times);
        summarize_us("BS.1770 Speech Leveler (1 speaker)", lvl_times);
        summarize_us("Full Rust Chain (AEC3+NS+Opus+Leveling)", full_times);
        summarize_us("Mixer (4 speakers + Leveling + Limiter)", mix_lvl_times);
        summarize_us("Resampler (44.1k -> 48k, 20ms)", resamp_times);
        Ok(())
    }
}
