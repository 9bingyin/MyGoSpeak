mod app;
mod discovery;
#[cfg(target_os = "windows")]
mod wasapi_loopback;

use crate::{
    error::LiveError,
    mygo::{LiveAudioConfig, OpusPacket},
};
use app::{Source, start_app_source};
use app_audio_capture::{FRAME_SAMPLES, SAMPLE_RATE, targets};
use discovery::Discovery;
use opus2::{Application, Bitrate, Channels, Encoder};
use ringbuf::traits::{Consumer, Observer};
use std::{
    collections::HashSet,
    sync::{Arc, Mutex},
    thread::{self, JoinHandle},
    time::{Duration, Instant},
};
#[cfg(target_os = "windows")]
use wasapi_loopback::start_windows_system_exclude_pid;

const PERIOD: Duration = Duration::from_millis(20);

struct Mixer {
    discovery: Option<Arc<Discovery>>,
    next_refresh: Instant,
    refresh: Option<JoinHandle<Result<Vec<Source>, LiveError>>>,
    sources: Vec<Source>,
    encoder: Encoder,
    master_gain: f32,
    next_tick: Instant,
    closed: bool,
}

impl Mixer {
    fn refresh_sources(&mut self, now: Instant) -> Result<(), LiveError> {
        let mut failures = Vec::new();
        self.sources.retain_mut(|source| {
            let Some(result) = source.capture.try_finish() else {
                return true;
            };
            if let Err(err) = result {
                failures.push(err);
            }
            false
        });
        if !failures.is_empty() && self.discovery.is_none() && self.sources.is_empty() {
            if failures.len() == 1 {
                return Err(failures.remove(0));
            }
            return Err(LiveError::Backend(
                failures
                    .iter()
                    .map(ToString::to_string)
                    .collect::<Vec<_>>()
                    .join("; "),
            ));
        }
        for err in failures {
            eprintln!("audio capture: {err}");
        }
        let Some(discovery) = &self.discovery else {
            if self.sources.is_empty() {
                return Err(LiveError::Closed("live audio source"));
            }
            return Ok(());
        };
        if let Some(task) = self.refresh.take_if(|task| task.is_finished()) {
            match task
                .join()
                .map_err(|_| LiveError::WorkerPanicked("audio discovery"))?
            {
                Ok(new) => self.sources.extend(new),
                Err(err) => eprintln!("refresh application audio: {err}"),
            }
        }
        // Device enumeration and opening may block. Keep them off the Opus clock.
        if now >= self.next_refresh && self.refresh.is_none() {
            let known = self.sources.iter().map(|s| s.id.clone()).collect();
            let discovery = discovery.clone();
            self.refresh = Some(thread::spawn(move || discovery.open_new(known)));
            self.next_refresh = now + Duration::from_secs(2);
        }
        Ok(())
    }
}

pub struct Session {
    inner: Mutex<Mixer>,
}

impl Session {
    pub fn open(cfg: LiveAudioConfig) -> Result<Self, LiveError> {
        if cfg.apps.len() != cfg.gains.len() {
            return Err(LiveError::Invalid(
                "audio apps and gains have different lengths",
            ));
        }
        let mut discovery = None;
        let mut sources = Vec::new();
        if cfg.system_exclude_pid != 0 {
            #[cfg(target_os = "windows")]
            sources.push(start_windows_system_exclude_pid(cfg.system_exclude_pid)?);
            #[cfg(not(target_os = "windows"))]
            return Err(LiveError::Invalid(
                "process-tree loopback is not supported on this platform",
            ));
        } else if cfg.discover_pid != 0 {
            let d = Discovery {
                pid: cfg.discover_pid,
                gains: cfg
                    .apps
                    .into_iter()
                    .zip(cfg.gains.into_iter().map(|g| g as f32))
                    .collect(),
            };
            sources = d.open_new(HashSet::new())?;
            discovery = Some(Arc::new(d));
        } else {
            if cfg.apps.is_empty() {
                return Err(LiveError::Invalid("no application audio source selected"));
            }
            let mut targets = targets(0)?;
            for (id, gain) in cfg.apps.iter().zip(cfg.gains) {
                let i = targets
                    .iter()
                    .position(|t| t.logical_id() == id)
                    .ok_or_else(|| app_audio_capture::CaptureError::AppNotFound(id.to_owned()))?;
                sources.push(start_app_source(targets.swap_remove(i), gain as f32)?);
            }
        }

        let mut encoder = Encoder::new(SAMPLE_RATE, Channels::Stereo, Application::Audio)?;
        let bps = (cfg.bitrate_kbps.clamp(32, 510) as i32) * 1000;
        encoder
            .set_bitrate(Bitrate::Bits(bps))
            .and_then(|_| encoder.set_inband_fec(true))?;

        Ok(Self {
            inner: Mutex::new(Mixer {
                discovery,
                refresh: None,
                next_refresh: Instant::now() + Duration::from_secs(2),
                sources,
                encoder,
                master_gain: (cfg.master_gain as f32).clamp(0.0, 4.0),
                next_tick: Instant::now() + PERIOD,
                closed: false,
            }),
        })
    }
}

impl Session {
    pub fn close(&self) -> Result<(), LiveError> {
        let (sources, refresh) = {
            let mut g = self
                .inner
                .lock()
                .map_err(|_| LiveError::LockPoisoned("audio"))?;
            g.closed = true;
            (std::mem::take(&mut g.sources), g.refresh.take())
        };
        // A running discovery drops its results on exit; close need not wait for enumeration.
        drop(refresh);
        drop(sources);
        Ok(())
    }

    pub fn next_packet(&self, timeout_ms: i64) -> Result<OpusPacket, LiveError> {
        let deadline = Instant::now() + Duration::from_millis(timeout_ms.max(1) as u64);
        loop {
            let sleep_dur = {
                let mut g = self
                    .inner
                    .lock()
                    .map_err(|_| LiveError::LockPoisoned("audio"))?;
                if g.closed {
                    return Err(LiveError::Closed("live audio"));
                }
                let now = Instant::now();
                if now >= g.next_tick {
                    g.refresh_sources(now)?;
                    let mut pcm = [0.0f32; FRAME_SAMPLES * 2];
                    let master = g.master_gain;
                    for src in &mut g.sources {
                        let stale = src.frames.occupied_len().saturating_sub(2 * FRAME_SAMPLES);
                        if stale > 0 {
                            src.frames.skip(stale);
                        }
                        let gain = src.gain * master;
                        for i in 0..FRAME_SAMPLES {
                            let Some([l, r]) = src.frames.try_pop() else {
                                break;
                            };
                            pcm[i * 2] += l * gain;
                            pcm[i * 2 + 1] += r * gain;
                        }
                    }
                    for sample in &mut pcm {
                        *sample = sample.clamp(-1.0, 1.0);
                    }
                    let mut out = vec![0u8; 1200];
                    let n = g.encoder.encode_float(&pcm, &mut out)?;
                    out.truncate(n);
                    g.next_tick += PERIOD;
                    if g.next_tick <= now {
                        g.next_tick = now + PERIOD;
                    }
                    return Ok(OpusPacket {
                        data: out,
                        samples: FRAME_SAMPLES as i64,
                    });
                }
                if now >= deadline {
                    return Ok(OpusPacket {
                        data: Vec::new(),
                        samples: 0,
                    });
                }
                g.next_tick
                    .min(deadline)
                    .saturating_duration_since(now)
                    .min(Duration::from_millis(5))
            };
            thread::sleep(sleep_dur);
        }
    }
}
