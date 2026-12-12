#![deny(unsafe_code)]
#![deny(clippy::unwrap_used, clippy::expect_used)]

#[allow(
    unsafe_code,
    unreachable_patterns,
    clippy::all,
    clippy::unwrap_used,
    clippy::expect_used
)]
mod mygo;

mod aec;
mod app_capture;
mod capture;
mod codec;
mod denoise;
mod device;
mod dsp;
mod error;
mod jitter;
mod leveler;
mod mixer;
mod resampler;
mod stats;

use std::sync::atomic::Ordering;
use std::sync::mpsc::{self, Sender};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};

use capture::CapturePipeline;
use codec::MAX_OPUS_FRAME_BYTES;
use device::{Command, MixerEvent, SharedState, run_controller, run_mixer_worker};
use dsp::FRAME_SAMPLES;
use error::AudioError;
use mygo::{AudioApp, Buffer, Context, Device, Engine, Error, SpeakerLevel, Stats};

pub fn make_engine() -> Result<Arc<dyn Engine>, Error> {
    NativeAudioEngine::new().map(|engine| Arc::new(engine) as Arc<dyn Engine>)
}

impl From<AudioError> for Error {
    fn from(err: AudioError) -> Self {
        Error::other(err.to_string())
    }
}

struct EngineWorkers {
    cmd_tx: Option<Sender<Command>>,
    mixer_tx: Option<Sender<MixerEvent>>,
    ctl_handle: Option<JoinHandle<()>>,
    mix_handle: Option<JoinHandle<()>>,
}

struct NativeAudioEngine {
    workers: Mutex<EngineWorkers>,
    mixer_tx: Mutex<Option<Sender<MixerEvent>>>,
    shared: Arc<SharedState>,
    capture: Arc<Mutex<CapturePipeline>>,
}

impl NativeAudioEngine {
    fn new() -> Result<Self, Error> {
        let shared = Arc::new(SharedState::new());
        let capture = Arc::new(Mutex::new(CapturePipeline::new()?));

        let (cmd_tx, cmd_rx) = mpsc::channel::<Command>();
        let (mixer_tx, mixer_rx) = mpsc::channel::<MixerEvent>();

        let mix_shared = Arc::clone(&shared);
        let mix_handle = thread::Builder::new()
            .name("audioengine-mix".to_string())
            .spawn(move || run_mixer_worker(mixer_rx, mix_shared))
            .map_err(AudioError::from)?;

        let ctl_shared = Arc::clone(&shared);
        let ctl_capture = Arc::clone(&capture);
        let ctl_mixer_tx = mixer_tx.clone();
        let ctl_handle = thread::Builder::new()
            .name("audioengine-ctl".to_string())
            .spawn(move || run_controller(cmd_rx, ctl_mixer_tx, ctl_shared, ctl_capture))
            .map_err(AudioError::from)?;

        Ok(Self {
            workers: Mutex::new(EngineWorkers {
                cmd_tx: Some(cmd_tx),
                mixer_tx: Some(mixer_tx.clone()),
                ctl_handle: Some(ctl_handle),
                mix_handle: Some(mix_handle),
            }),
            mixer_tx: Mutex::new(Some(mixer_tx)),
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
            let tx = workers.cmd_tx.as_ref().ok_or(AudioError::Closed)?;
            tx.send(build(reply_tx)).map_err(|_| AudioError::Closed)?;
        }
        reply_rx
            .recv()
            .map_err(|_| AudioError::Closed)?
            .map_err(Into::into)
    }

    fn send_mixer(&self, ev: MixerEvent) -> Result<(), Error> {
        let guard = self.mixer_tx.lock().map_err(|_| AudioError::LockPoisoned)?;
        let tx = guard.as_ref().ok_or(AudioError::Closed)?;
        tx.send(ev).map_err(|_| AudioError::Closed)?;
        Ok(())
    }

    fn shutdown(&self) {
        if let Ok(mut tx) = self.mixer_tx.lock() {
            tx.take();
        }
        let (ctl_handle, mix_handle) = {
            let Ok(mut workers) = self.workers.lock() else {
                return;
            };
            if let Some(tx) = workers.cmd_tx.take() {
                let _ = tx.send(Command::Shutdown);
            }
            if let Some(tx) = workers.mixer_tx.take() {
                let _ = tx.send(MixerEvent::Shutdown);
            }
            (workers.ctl_handle.take(), workers.mix_handle.take())
        };
        if let Some(h) = ctl_handle {
            let _ = h.join();
        }
        if let Some(h) = mix_handle {
            let _ = h.join();
        }
    }
}

impl Drop for NativeAudioEngine {
    fn drop(&mut self) {
        self.shutdown();
    }
}

impl Engine for NativeAudioEngine {
    fn close(&self) -> Result<(), Error> {
        self.shutdown();
        Ok(())
    }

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

    fn audio_apps(&self) -> Result<Vec<AudioApp>, Error> {
        self.send_command(Command::AudioApps)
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
        self.shared.input_muted.store(muted, Ordering::Relaxed);
        Ok(())
    }

    fn set_noise_suppression(&self, enabled: bool) -> Result<(), Error> {
        self.shared
            .noise_suppression
            .store(enabled, Ordering::Relaxed);
        Ok(())
    }

    fn set_echo_cancellation(&self, enabled: bool) -> Result<(), Error> {
        self.shared
            .echo_cancellation
            .store(enabled, Ordering::Relaxed);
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
        self.send_mixer(MixerEvent::TargetLufs(target))
    }

    fn write_speaker_opus(
        &self,
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        opus_packet: Vec<u8>,
    ) -> Result<(), Error> {
        self.send_mixer(MixerEvent::Opus {
            speaker_key,
            seq,
            arrival_us,
            packet: opus_packet,
        })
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

        let samples: Vec<f32> = raw[..len]
            .as_chunks::<4>()
            .0
            .iter()
            .map(|&chunk| f32::from_le_bytes(chunk))
            .collect();

        self.send_mixer(MixerEvent::Pcm {
            speaker_key,
            samples,
        })
    }

    fn remove_speaker(&self, speaker_key: u64) -> Result<(), Error> {
        self.send_mixer(MixerEvent::RemoveSpeaker(speaker_key))
    }

    fn reset_speakers(&self) -> Result<(), Error> {
        self.send_mixer(MixerEvent::ResetAll)
    }

    fn read_capture_opus(&self, ctx: &Context, mut buf: Buffer) -> Result<i64, Error> {
        if buf.len() < MAX_OPUS_FRAME_BYTES {
            return Err(AudioError::InvalidBuffer(format!(
                "opus capture buffer too small: {} < {MAX_OPUS_FRAME_BYTES}",
                buf.len()
            ))
            .into());
        }
        let n = CapturePipeline::read_opus(&self.capture, &self.shared, ctx, buf.bytes_mut())?;
        Ok(n as i64)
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
        let n = CapturePipeline::read_pcm(&self.capture, &self.shared, ctx, buf.bytes_mut())?;
        Ok(n as i64)
    }

    fn stats(&self) -> Result<Stats, Error> {
        Ok(self.shared.stats.snapshot())
    }

    fn speaker_levels(&self) -> Result<Vec<SpeakerLevel>, Error> {
        let guard = self
            .shared
            .speaker_levels
            .lock()
            .map_err(|_| AudioError::LockPoisoned)?;
        Ok(guard.clone())
    }
}

#[cfg(test)]
mod latency_tests {
    use std::time::Instant;

    use crate::aec::{AEC_FRAME_SAMPLES, EchoCanceller3};
    use crate::codec::{MAX_OPUS_FRAME_BYTES, VoiceDecoder, VoiceEncoder};
    use crate::denoise::NoiseSuppressor;
    use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};
    use crate::leveler::{FrameKind, SpeakerLeveler};
    use crate::mixer::SpeakerMixer;
    use crate::resampler::MonoResampler;
    use crate::stats::AtomicStats;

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
        samples_us.sort_by(|a, b| a.total_cmp(b));
        let n = samples_us.len();
        let p50 = samples_us[n * 50 / 100];
        let p95 = samples_us[n * 95 / 100];
        let p99 = samples_us[(n * 99 / 100).min(n - 1)];
        let max = samples_us[n - 1];
        println!("{name:<40} p50={p50:7.1}us  p95={p95:7.1}us  p99={p99:7.1}us  max={max:7.1}us");
    }

    #[test]
    #[ignore = "run with `cargo test --release -- --ignored --nocapture` for DSP benchmark"]
    fn rust_dsp_frame_latency_report() {
        const WARMUP: usize = 25;
        const ITERS: usize = 300;

        let mut aec = EchoCanceller3::new();
        let mut aec_times = Vec::with_capacity(ITERS);
        let far_zero = [0.0f32; AEC_FRAME_SAMPLES];
        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            for chunk_idx in 0..2 {
                let start = chunk_idx * AEC_FRAME_SAMPLES;
                let mut cap = [0.0f32; AEC_FRAME_SAMPLES];
                cap.copy_from_slice(&frame[start..start + AEC_FRAME_SAMPLES]);
                aec.analyze_render(&far_zero);
                aec.process_capture_in_place(&mut cap);
                frame[start..start + AEC_FRAME_SAMPLES].copy_from_slice(&cap);
            }
            if i >= WARMUP {
                aec_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let mut ns = NoiseSuppressor::new();
        let mut ns_times = Vec::with_capacity(ITERS);
        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            for chunk_idx in 0..2 {
                let start = chunk_idx * AEC_FRAME_SAMPLES;
                let mut cap = [0.0f32; AEC_FRAME_SAMPLES];
                cap.copy_from_slice(&frame[start..start + AEC_FRAME_SAMPLES]);
                aec.analyze_render(&far_zero);
                aec.process_capture_in_place(&mut cap);
                frame[start..start + AEC_FRAME_SAMPLES].copy_from_slice(&cap);
            }
            ns.process_in_place(&mut frame);
            if i >= WARMUP {
                ns_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut dec = VoiceDecoder::new(opus2::Channels::Mono).unwrap_or_else(|e| panic!("{e}"));
        let mut enc_times = Vec::with_capacity(ITERS);
        let mut dec_times = Vec::with_capacity(ITERS);
        let mut full_times = Vec::with_capacity(ITERS);
        let mut pkt = [0u8; MAX_OPUS_FRAME_BYTES];
        let mut lvl = SpeakerLeveler::new();
        let mut lvl_times = Vec::with_capacity(ITERS);

        for i in 0..(WARMUP + ITERS) {
            let mut frame = make_speech_frame(i, 0.25);
            let t0 = Instant::now();
            for chunk_idx in 0..2 {
                let start = chunk_idx * AEC_FRAME_SAMPLES;
                let mut cap = [0.0f32; AEC_FRAME_SAMPLES];
                cap.copy_from_slice(&frame[start..start + AEC_FRAME_SAMPLES]);
                aec.analyze_render(&far_zero);
                aec.process_capture_in_place(&mut cap);
                frame[start..start + AEC_FRAME_SAMPLES].copy_from_slice(&cap);
            }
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
            let _ = mixer_lvl.push_pcm(1, &mut f1, true);
            let _ = mixer_lvl.push_pcm(2, &mut f2, true);
            let _ = mixer_lvl.push_pcm(3, &mut f3, true);
            let _ = mixer_lvl.push_pcm(4, &mut f4, true);
            mixer_lvl.mix_into(&mut out, false, true, 1.0, &bench_stats);
            if i >= WARMUP {
                mix_lvl_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        let mut resamp = MonoResampler::new(44_100, 48_000).unwrap_or_else(|e| panic!("{e}"));
        let mut resamp_times = Vec::with_capacity(ITERS);
        let mut resamp_out = Vec::with_capacity(resamp.max_output_frames(882));
        for i in 0..(WARMUP + ITERS) {
            let frame = make_speech_frame(i, 0.2);
            resamp_out.clear();
            let t0 = Instant::now();
            resamp
                .process(&frame[..882], &mut resamp_out)
                .unwrap_or_else(|e| panic!("{e}"));
            if i >= WARMUP {
                resamp_times.push(t0.elapsed().as_secs_f64() * 1e6);
            }
        }

        println!("--- Pure Rust Full Audio Pipeline (per 20ms frame) ---");
        summarize_us("AEC3 (sonora, 2x10ms)", aec_times);
        summarize_us("RNNoise (nnnoiseless, 2x10ms)", ns_times);
        summarize_us("libopus Encode (VoIP 48k mono)", enc_times);
        summarize_us("libopus Decode (VoIP 48k mono)", dec_times);
        summarize_us("BS.1770 Speech Leveler (1 speaker)", lvl_times);
        summarize_us("Full Rust Chain (AEC3+NS+Opus+Leveling)", full_times);
        summarize_us("Mixer (4 speakers + Leveling + Limiter)", mix_lvl_times);
        summarize_us("Resampler (44.1k -> 48k, 20ms)", resamp_times);
    }
}
