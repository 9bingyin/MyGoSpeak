#![deny(unsafe_code)]

use std::collections::HashSet;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread::{self, JoinHandle};
use std::time::Duration;

use capture_system_or_process_audio::core::schema::Reason;
#[cfg(any(windows, test))]
use capture_system_or_process_audio::core::schema::{OnRootExit, ProcessIdentity, ProcessScope};
use capture_system_or_process_audio::{
    ByteOrder, CaptureManager, Channel, DiscoveryQuery, DitherMode, Failure, Format, Layout,
    OutputConverterConfig, PartialReason, ReadError, SampleType, Stop, discover_query, request,
};
use ringbuf::HeapProd;
use ringbuf::traits::{Observer, Producer};

pub use capture_system_or_process_audio::{Cancellation, CaptureTarget};
use thiserror::Error;

pub const SAMPLE_RATE: u32 = 48_000;
pub const FRAME_SAMPLES: usize = 960;

#[derive(Debug, Error)]
pub enum CaptureError {
    #[error(transparent)]
    Capability(#[from] capture_system_or_process_audio::CapabilityError),
    #[error(transparent)]
    Io(#[from] std::io::Error),
    #[error("{0:?}")]
    Format(Reason),
    #[error("{0:?}")]
    Read(ReadError),
    #[error("{0:?}")]
    Stream(Failure),
    #[error("audio capture thread panicked")]
    WorkerPanicked,
    #[error("audio application not found: {0}")]
    AppNotFound(String),
}

// WASAPI validates the process creation time at activation. A render session
// may have disappeared since selection, so do not look up the audio catalog again.
#[cfg(any(windows, test))]
pub fn windows_app_target(id: &str) -> Result<CaptureTarget, CaptureError> {
    let invalid = || capture_system_or_process_audio::CapabilityError::InvalidTarget;
    let (pid, generation) = id
        .strip_prefix("application:")
        .and_then(|s| s.split_once(':'))
        .ok_or_else(invalid)?;
    let identity = ProcessIdentity {
        pid: pid.parse().map_err(|_| invalid())?,
        generation: generation.parse().map_err(|_| invalid())?,
    };
    if identity.generation == 0 {
        return Err(invalid().into());
    }
    Ok(
        CaptureTarget::process(identity, ProcessScope::Tree, OnRootExit::Stop)
            .map_err(capture_system_or_process_audio::CapabilityError::from)?,
    )
}

pub struct AudioApp {
    pub pid: u32,
    pub id: String,
    pub name: String,
    pub active: bool,
}

fn app_discovery_query() -> DiscoveryQuery {
    DiscoveryQuery {
        include_applications: true,
        include_processes: false,
        include_output_devices: false,
        include_input_devices: false,
        ..DiscoveryQuery::default()
    }
}

pub fn targets(exclude_pid: u32) -> Result<Vec<CaptureTarget>, CaptureError> {
    let catalog = discover_query(&app_discovery_query())?;
    let self_pid = std::process::id();
    let mut seen = HashSet::new();
    Ok(catalog
        .applications
        .into_iter()
        .filter(|target| {
            let pid = target.pid();
            let id = target.logical_id();
            pid != Some(self_pid)
                && (exclude_pid == 0 || pid != Some(exclude_pid))
                && !id.is_empty()
                && seen.insert(id.to_owned())
        })
        .collect())
}

pub fn audio_apps(exclude_pid: u32) -> Result<Vec<AudioApp>, CaptureError> {
    let mut apps = Vec::new();
    for target in targets(exclude_pid)? {
        let id = target.logical_id();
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
pub struct Capture {
    app_id: String,
    alive: Arc<AtomicBool>,
    cancel: Cancellation,
    worker: Option<JoinHandle<Result<(), CaptureError>>>,
}

impl Capture {
    /// Opens an application audio stream for `app_id` and streams 48kHz stereo PCM into `prod`.
    pub fn start(
        app_id: &str,
        prod: HeapProd<[f32; 2]>,
        on_ready: impl Fn() + Send + 'static,
    ) -> Result<Self, CaptureError> {
        let target = targets(0)?
            .into_iter()
            .find(|target| target.logical_id() == app_id)
            .ok_or_else(|| CaptureError::AppNotFound(app_id.to_owned()))?;
        Self::start_target(target, prod, Duration::from_millis(50), false, on_ready)
    }

    pub fn start_target(
        target: CaptureTarget,
        mut prod: HeapProd<[f32; 2]>,
        timeout: Duration,
        log_drops: bool,
        on_ready: impl Fn() + Send + 'static,
    ) -> Result<Self, CaptureError> {
        let app_id = target.logical_id().to_owned();
        let stereo_48k = Format::new(
            SampleType::F32,
            ByteOrder::Little,
            SAMPLE_RATE,
            2,
            Layout::Known(Arc::from([Channel::FrontLeft, Channel::FrontRight])),
        )
        .map_err(CaptureError::Format)?;

        let req = request(vec![target]).with_output_converter(Some(OutputConverterConfig::new(
            stereo_48k,
            DitherMode::None,
        )));
        let mut manager = CaptureManager::open(req)?;

        let alive = Arc::new(AtomicBool::new(true));
        let worker_alive = Arc::clone(&alive);
        let cancel = Cancellation::new();
        let worker_cancel = cancel.clone();
        let worker = thread::Builder::new()
            .name("app-audio-capture".to_string())
            .spawn(move || {
                let _alive_guard = AliveGuard(worker_alive);
                let mut lost = 0;
                let result = loop {
                    if worker_cancel.is_cancelled() {
                        break Ok(());
                    }
                    match manager.read_with_cancel(FRAME_SAMPLES, timeout, worker_cancel.clone()) {
                        Ok(result) => {
                            for chunk in &result.chunks {
                                let samples = chunk.bytes().as_chunks::<4>().0;
                                let frames = samples
                                    .as_chunks::<2>()
                                    .0
                                    .iter()
                                    .map(|pair| pair.map(f32::from_le_bytes));
                                push_chunk(
                                    &mut prod,
                                    frames,
                                    log_drops.then_some(&mut lost),
                                    &on_ready,
                                );
                            }
                            match result.reason {
                                PartialReason::Eof | PartialReason::Cancelled => break Ok(()),
                                PartialReason::Failure(err) => {
                                    break Err(CaptureError::Stream(err));
                                }
                                _ => {}
                            }
                        }
                        Err(err) => break Err(CaptureError::Read(err)),
                    }
                };
                manager.stop(Stop::Abort);
                let _ = manager.wait_cleanup(Duration::from_millis(500));
                result
            })?;
        Ok(Self {
            app_id,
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

    pub fn try_finish(&mut self) -> Option<Result<(), CaptureError>> {
        let handle = self.worker.take_if(|worker| worker.is_finished())?;
        Some(
            handle
                .join()
                .map_err(|_| CaptureError::WorkerPanicked)
                .and_then(|result| result),
        )
    }

    pub fn stop(&mut self) -> Result<(), CaptureError> {
        if let Some(handle) = self.worker.take() {
            self.alive.store(false, Ordering::Release);
            self.cancel.cancel();
            return handle.join().map_err(|_| CaptureError::WorkerPanicked)?;
        }
        Ok(())
    }
}

impl Drop for Capture {
    fn drop(&mut self) {
        let _ = self.stop();
    }
}

fn push_chunk(
    prod: &mut HeapProd<[f32; 2]>,
    samples: impl ExactSizeIterator<Item = [f32; 2]>,
    lost: Option<&mut u64>,
    on_ready: impl Fn(),
) {
    if let Some(lost) = lost {
        push_stereo(prod, samples, lost);
    } else {
        prod.push_iter(samples);
    }
    if prod.occupied_len() >= FRAME_SAMPLES {
        on_ready();
    }
}

pub fn push_stereo(
    prod: &mut HeapProd<[f32; 2]>,
    samples: impl ExactSizeIterator<Item = [f32; 2]>,
    lost: &mut u64,
) {
    let count = samples.len();
    let dropped = count.saturating_sub(prod.push_iter(samples)) as u64;
    if dropped != 0 {
        let prev = *lost;
        *lost = lost.saturating_add(dropped);
        if prev == 0 || prev / u64::from(SAMPLE_RATE) != *lost / u64::from(SAMPLE_RATE) {
            eprintln!("audio capture buffer full: dropped_frames={lost}");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use ringbuf::{
        HeapRb,
        traits::{Consumer, Split},
    };

    #[test]
    fn windows_app_identity_survives_session_changes() -> Result<(), CaptureError> {
        let identity = ProcessIdentity {
            pid: 200,
            generation: 134_408_381_239_876_543,
        };
        let app = CaptureTarget::application(
            identity,
            None,
            None,
            None,
            ProcessScope::Tree,
            OnRootExit::Stop,
        )
        .map_err(capture_system_or_process_audio::CapabilityError::from)?;
        assert_eq!(app.logical_id(), "application:200:134408381239876543");
        let target = windows_app_target(app.logical_id())?;
        assert_eq!(target.process_identity(), Some(identity));
        assert_eq!(target.scope(), ProcessScope::Tree);
        for id in [
            "application:200",
            "application:0:1",
            "application:200:0",
            "device:200:1",
        ] {
            assert!(windows_app_target(id).is_err());
        }
        Ok(())
    }

    #[test]
    fn app_audio_wakes_without_a_microphone_only_after_a_full_frame() {
        let (mut prod, mut cons) = HeapRb::new(FRAME_SAMPLES * 2).split();
        let (tx, rx) = std::sync::mpsc::sync_channel(1);
        let notify = || {
            let _ = tx.try_send(());
        };
        for _ in 0..3 {
            push_chunk(
                &mut prod,
                std::iter::repeat_n([0.25; 2], FRAME_SAMPLES - 1),
                None,
                notify,
            );
            assert!(rx.try_recv().is_err());
            push_chunk(&mut prod, std::iter::once([0.25; 2]), None, notify);
            assert_eq!(rx.try_recv(), Ok(()));
            assert_eq!(cons.skip(FRAME_SAMPLES), FRAME_SAMPLES);
        }
    }

    #[test]
    fn stereo_ring_keeps_order_and_counts_drops() {
        let (mut prod, mut cons) = HeapRb::new(2).split();
        let mut lost = 0;
        push_stereo(
            &mut prod,
            [[0.25, -0.25], [0.5, -0.5], [1.0, -1.0]].into_iter(),
            &mut lost,
        );
        assert_eq!(
            (cons.try_pop(), cons.try_pop(), cons.try_pop(), lost),
            (Some([0.25, -0.25]), Some([0.5, -0.5]), None, 1)
        );
    }

    #[test]
    #[ignore = "requires a live desktop audio daemon (PipeWire/PulseAudio/WASAPI/CoreAudio)"]
    fn host_discovery_smoke() -> Result<(), CaptureError> {
        audio_apps(0).map(drop)
    }
}
