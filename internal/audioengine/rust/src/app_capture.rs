use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::thread::{self, JoinHandle};
use std::time::Duration;

use capture_system_or_process_audio::{
    discover_query, request, ByteOrder, Cancellation, CaptureManager, CaptureTarget, Channel,
    DiscoveryQuery, DitherMode, Format, Layout, OutputConverterConfig, PartialReason, SampleType,
    Stop,
};
use ringbuf::traits::{Consumer, Producer, Split};
use ringbuf::{HeapCons, HeapProd, HeapRb};

use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::error::AudioError;
use crate::mygo::{AudioApp, BroadcastAudio, Error};
use std::sync::Mutex;

const READ_TIMEOUT: Duration = Duration::from_millis(50);

fn app_discovery_query() -> DiscoveryQuery {
    DiscoveryQuery {
        include_applications: true,
        include_processes: false,
        include_output_devices: false,
        include_input_devices: false,
        ..DiscoveryQuery::default()
    }
}

/// Lists discoverable applications whose audio output can be captured, excluding this process.
pub fn list_audio_apps() -> Result<Vec<AudioApp>, AudioError> {
    let catalog = discover_query(&app_discovery_query())
        .map_err(|e| AudioError::InvalidBuffer(e.to_string()))?;
    let self_pid = std::process::id();

    let mut seen = HashSet::new();
    let mut apps = Vec::new();

    for target in &catalog.applications {
        if target.pid() == Some(self_pid) {
            continue;
        }
        let id = target.logical_id();
        if id.is_empty() || !seen.insert(id) {
            continue;
        }
        let name = target
            .name()
            .filter(|s| !s.trim().is_empty())
            .or_else(|| target.app_id())
            .map_or(id, Arc::as_ref);
        let active = target.active_audio().unwrap_or(false);
        apps.push(AudioApp {
            pid: target.pid().unwrap_or_default(),
            id: id.to_string(),
            name: name.to_string(),
            active,
        });
    }

    apps.sort_by(|a, b| b.active.cmp(&a.active).then_with(|| a.name.cmp(&b.name)));
    Ok(apps)
}

struct AliveGuard(Arc<AtomicBool>);

impl Drop for AliveGuard {
    fn drop(&mut self) {
        self.0.store(false, Ordering::Release);
    }
}

/// Manages a cross-platform single-application audio capture session feeding a lock-free SPSC ring.
pub struct AppAudioCapture {
    app_id: String,
    alive: Arc<AtomicBool>,
    cancel: Cancellation,
    worker: Option<JoinHandle<()>>,
}

impl AppAudioCapture {
    /// Opens an application audio stream for `app_id` and streams 48kHz stereo PCM into `prod`.
    pub fn start(app_id: &str, mut prod: HeapProd<[f32; 2]>) -> Result<Self, AudioError> {
        let target = find_target(app_id)?;
        let stereo_48k = Format::new(
            SampleType::F32,
            ByteOrder::Little,
            TARGET_SAMPLE_RATE,
            2,
            Layout::Known(Arc::from([Channel::FrontLeft, Channel::FrontRight])),
        )
        .map_err(|e| AudioError::InvalidBuffer(format!("format: {e:?}")))?;

        let req = request(vec![target]).with_output_converter(Some(OutputConverterConfig::new(
            stereo_48k,
            DitherMode::None,
        )));
        let mut manager =
            CaptureManager::open(req).map_err(|e| AudioError::InvalidBuffer(e.to_string()))?;

        let alive = Arc::new(AtomicBool::new(true));
        let worker_alive = Arc::clone(&alive);
        let cancel = Cancellation::new();
        let worker_cancel = cancel.clone();
        let worker = thread::Builder::new()
            .name("audioengine-appcap".to_string())
            .spawn(move || {
                let _alive_guard = AliveGuard(worker_alive);
                while !worker_cancel.is_cancelled() {
                    match manager.read_with_cancel(
                        FRAME_SAMPLES,
                        READ_TIMEOUT,
                        worker_cancel.clone(),
                    ) {
                        Ok(result) => {
                            for chunk in &result.chunks {
                                let samples = chunk.bytes().as_chunks::<4>().0;
                                prod.push_iter(
                                    samples
                                        .as_chunks::<2>()
                                        .0
                                        .iter()
                                        .map(|pair| pair.map(f32::from_le_bytes)),
                                );
                            }
                            if matches!(
                                result.reason,
                                PartialReason::Eof
                                    | PartialReason::Cancelled
                                    | PartialReason::Failure(_)
                            ) {
                                break;
                            }
                        }
                        Err(_) => break,
                    }
                }
                manager.stop(Stop::Abort);
                let _ = manager.wait_cleanup(Duration::from_millis(500));
            })
            .map_err(AudioError::from)?;

        Ok(Self {
            app_id: app_id.to_string(),
            alive,
            cancel,
            worker: Some(worker),
        })
    }

    pub fn app_id(&self) -> &str {
        &self.app_id
    }

    pub fn alive_flag(&self) -> Arc<AtomicBool> {
        Arc::clone(&self.alive)
    }

    pub fn is_alive(&self) -> bool {
        self.alive.load(Ordering::Acquire)
    }
}

impl Drop for AppAudioCapture {
    fn drop(&mut self) {
        self.alive.store(false, Ordering::Release);
        self.cancel.cancel();
        if let Some(handle) = self.worker.take() {
            let _ = handle.join();
        }
    }
}

fn find_target(app_id: &str) -> Result<CaptureTarget, AudioError> {
    let catalog = discover_query(&app_discovery_query())
        .map_err(|e| AudioError::InvalidBuffer(e.to_string()))?;
    let self_pid = std::process::id();

    for target in &catalog.applications {
        if target.pid() == Some(self_pid) {
            continue;
        }
        if target.logical_id() == app_id {
            return Ok(target.clone());
        }
    }
    Err(AudioError::DeviceNotFound(app_id.to_string()))
}

struct BroadcastInput {
    capture: AppAudioCapture,
    frames: HeapCons<[f32; 2]>,
    gain: f32,
}
struct BroadcastMix(Mutex<Vec<BroadcastInput>>);

pub fn open_broadcast(ids: Vec<String>, gains: Vec<f64>) -> Result<Arc<dyn BroadcastAudio>, Error> {
    if ids.is_empty() || ids.len() != gains.len() {
        return Err(Error::other("invalid audio sources"));
    }
    let mut inputs = Vec::with_capacity(ids.len());
    for (id, gain) in ids.into_iter().zip(gains) {
        let (tx, frames) = HeapRb::new(FRAME_SAMPLES * 5).split();
        inputs.push(BroadcastInput {
            capture: AppAudioCapture::start(&id, tx)?,
            frames,
            gain: gain.clamp(0.0, 4.0) as f32,
        });
    }
    Ok(Arc::new(BroadcastMix(Mutex::new(inputs))))
}

impl BroadcastAudio for BroadcastMix {
    fn close(&self) -> Result<(), Error> {
        self.0
            .lock()
            .map_err(|_| Error::other("audio mix unavailable"))?
            .clear();
        Ok(())
    }
    fn read_pcm(&self) -> Result<Vec<u8>, Error> {
        let mut inputs = self
            .0
            .lock()
            .map_err(|_| Error::other("audio mix unavailable"))?;
        let mut mix = [[0.0_f32; 2]; FRAME_SAMPLES];
        for input in inputs.iter_mut().filter(|i| i.capture.is_alive()) {
            for frame in &mut mix {
                let Some([l, r]) = input.frames.try_pop() else {
                    break;
                };
                frame[0] += l * input.gain;
                frame[1] += r * input.gain;
            }
        }
        Ok(mix
            .into_iter()
            .flatten()
            .flat_map(|x| x.clamp(-1.0, 1.0).to_le_bytes())
            .collect())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    #[ignore = "requires a live desktop audio daemon (PipeWire/PulseAudio/WASAPI/CoreAudio)"]
    fn host_discovery_smoke() -> Result<(), AudioError> {
        list_audio_apps().map(drop)
    }
}
