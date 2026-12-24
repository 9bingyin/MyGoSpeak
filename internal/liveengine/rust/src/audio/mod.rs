mod app;
mod discovery;
#[cfg(target_os = "windows")]
mod wasapi_loopback;

use crate::{
    error::LiveError,
    mygo::{LiveAudioConfig, OpusPacketInfo},
};
use app::{Source, start_app_source};
use app_audio_capture::FRAME_SAMPLES;
use discovery::Discovery;
use opus_codec::Encoder;
use ringbuf::{
    HeapCons,
    traits::{Consumer, Observer},
};
use std::{
    collections::HashSet,
    sync::{Arc, Mutex},
    thread::{self, JoinHandle},
    time::{Duration, Instant},
};
#[cfg(target_os = "windows")]
use wasapi_loopback::start_windows_system_exclude_pid as start_system_loopback;

#[cfg(not(target_os = "windows"))]
fn start_system_loopback(_exclude_pid: u32) -> Result<Source, LiveError> {
    Err(LiveError::Invalid(
        "process-tree loopback is not supported on this platform",
    ))
}

const _: () = {
    assert!(app_audio_capture::SAMPLE_RATE == opus_codec::SAMPLE_RATE);
    assert!(FRAME_SAMPLES == opus_codec::FRAME_SAMPLES);
};
const PERIOD: Duration =
    Duration::from_millis(FRAME_SAMPLES as u64 * 1000 / opus_codec::SAMPLE_RATE as u64);

struct Mixer {
    discovery: Option<Arc<Discovery>>,
    next_refresh: Instant,
    refresh: Option<JoinHandle<Result<Vec<Source>, LiveError>>>,
    sources: Vec<Source>,
    partial_failure: Option<String>,
    encoder: Encoder,
    master_gain: f32,
    next_tick: Instant,
    closed: bool,
}

fn source_failure(mut failures: Vec<LiveError>, empty: bool) -> Result<Option<String>, LiveError> {
    if failures.is_empty() {
        return Ok(None);
    }
    let error = if failures.len() == 1 {
        failures.remove(0)
    } else {
        LiveError::Backend(
            failures
                .iter()
                .map(ToString::to_string)
                .collect::<Vec<_>>()
                .join("; "),
        )
    };
    if empty {
        return Err(error);
    }
    Ok(Some(error.to_string()))
}

impl Mixer {
    fn refresh_sources(&mut self, now: Instant) -> Result<(), LiveError> {
        let mut failures = Vec::new();
        self.sources.retain_mut(|source| {
            let Some(result) = source.capture.try_finish() else {
                return true;
            };
            match result {
                Err(err) => failures.push(err),
                Ok(()) if self.discovery.is_none() => {
                    failures.push(LiveError::Closed("live audio source"));
                }
                Ok(()) => {}
            }
            false
        });
        let failure = source_failure(failures, self.sources.is_empty())?;
        let Some(discovery) = &self.discovery else {
            self.partial_failure = failure;
            return Ok(());
        };
        if let Some(reason) = failure {
            eprintln!("audio capture: {reason}");
        }
        if let Some(task) = self.refresh.take_if(|task| task.is_finished()) {
            match task
                .join()
                .map_err(|_| LiveError::WorkerPanicked("audio discovery"))
                .and_then(|result| result)
            {
                Ok(new) => self.sources.extend(new),
                Err(err) if self.sources.is_empty() => return Err(err),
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

fn mix_frame<'a>(
    sources: impl IntoIterator<Item = (&'a mut HeapCons<[f32; 2]>, f32)>,
    master_gain: f32,
) -> [f32; FRAME_SAMPLES * 2] {
    let mut pcm = [0.0; FRAME_SAMPLES * 2];
    for (frames, gain) in sources {
        let stale = frames.occupied_len().saturating_sub(2 * FRAME_SAMPLES);
        if stale > 0 {
            frames.skip(stale);
        }
        let gain = gain * master_gain;
        for pair in pcm.as_chunks_mut::<2>().0 {
            let Some([l, r]) = frames.try_pop() else {
                break;
            };
            pair[0] += l * gain;
            pair[1] += r * gain;
        }
    }
    for sample in &mut pcm {
        *sample = sample.clamp(-1.0, 1.0);
    }
    pcm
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
        let bps = i32::try_from(cfg.bitrate_kbps)
            .ok()
            .and_then(|kbps| kbps.checked_mul(1000))
            .filter(|&bps| bps > 0)
            .ok_or(LiveError::Invalid("invalid live audio bitrate"))?;
        let encoder = Encoder::live(bps)?;
        let mut discovery = None;
        let mut sources = Vec::new();
        let mut failures = Vec::new();
        if cfg.system_exclude_pid != 0 {
            sources.push(start_system_loopback(cfg.system_exclude_pid)?);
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
            #[cfg(not(target_os = "windows"))]
            let mut available = app_audio_capture::targets(0)?;
            for (id, gain) in cfg.apps.iter().zip(cfg.gains) {
                #[cfg(target_os = "windows")]
                let target = app_audio_capture::windows_app_target(id);
                #[cfg(not(target_os = "windows"))]
                let target = available
                    .iter()
                    .position(|t| t.logical_id() == id)
                    .map(|i| available.swap_remove(i))
                    .ok_or_else(|| app_audio_capture::CaptureError::AppNotFound(id.to_owned()));
                match target
                    .map_err(LiveError::from)
                    .and_then(|target| start_app_source(target, gain as f32))
                {
                    Ok(source) => sources.push(source),
                    Err(err) => failures.push(err),
                }
            }
        }

        Ok(Self {
            inner: Mutex::new(Mixer {
                discovery,
                refresh: None,
                next_refresh: Instant::now() + Duration::from_secs(2),
                partial_failure: source_failure(failures, sources.is_empty())?,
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

    pub fn next_packet(
        &self,
        timeout_ms: i64,
        dst: &mut [u8],
    ) -> Result<OpusPacketInfo, LiveError> {
        if dst.len() < 1200 {
            return Err(LiveError::Invalid("opus output buffer too small"));
        }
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
                    if g.partial_failure.is_none() {
                        g.refresh_sources(now)?;
                    }
                    let master_gain = g.master_gain;
                    let pcm = mix_frame(
                        g.sources.iter_mut().map(|src| (&mut src.frames, src.gain)),
                        master_gain,
                    );
                    let n = g.encoder.encode_frame(&pcm, dst)?;
                    g.next_tick += PERIOD;
                    if g.next_tick <= now {
                        g.next_tick = now + PERIOD;
                    }
                    return Ok(OpusPacketInfo {
                        size: n as i64,
                        samples: FRAME_SAMPLES as i64,
                        source_error: g.partial_failure.take().unwrap_or_default(),
                    });
                }
                if now >= deadline {
                    return Ok(OpusPacketInfo {
                        size: 0,
                        samples: 0,
                        source_error: String::new(),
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

#[cfg(test)]
mod tests {
    use super::*;
    use ringbuf::{
        HeapRb,
        traits::{Producer, Split},
    };

    fn buffered(frames: &[[f32; 2]]) -> HeapCons<[f32; 2]> {
        let (mut prod, cons) = HeapRb::new(frames.len()).split();
        assert_eq!(prod.push_slice(frames), frames.len());
        cons
    }

    #[test]
    fn only_total_source_failure_ends_capture() -> Result<(), LiveError> {
        let failures = || vec![LiveError::Closed("a"), LiveError::Closed("b")];
        assert_eq!(
            source_failure(failures(), false)?.as_deref(),
            Some("a closed; b closed")
        );
        assert!(matches!(
            source_failure(failures(), true),
            Err(LiveError::Backend(_))
        ));
        assert!(matches!(source_failure(vec![], true), Ok(None)));
        Ok(())
    }

    #[test]
    fn invalid_bitrate_is_rejected_before_opening_capture() {
        for bitrate_kbps in [-1, 0, i64::from(i32::MAX), i64::MAX] {
            let cfg = LiveAudioConfig {
                bitrate_kbps,
                ..Default::default()
            };
            assert!(matches!(
                Session::open(cfg),
                Err(LiveError::Invalid("invalid live audio bitrate"))
            ));
        }
    }

    #[test]
    fn mix_preserves_left_right_and_applies_both_gains() {
        let mut first = buffered(&[[0.5, -0.5], [0.25, 0.0]]);
        let mut second = buffered(&[[0.125, 0.25]]);
        let pcm = mix_frame([(&mut first, 0.5), (&mut second, 2.0)], 0.5);
        assert_eq!(&pcm[..4], &[0.25, 0.125, 0.0625, 0.0]);
        assert!(pcm[4..].iter().all(|&sample| sample == 0.0));
    }

    #[test]
    fn mix_clips_both_channels_after_summing() {
        let mut first = buffered(&[[0.75, -0.75]]);
        let mut second = buffered(&[[0.5, -0.5]]);
        let pcm = mix_frame([(&mut first, 1.0), (&mut second, 1.0)], 1.0);
        assert_eq!(&pcm[..2], &[1.0, -1.0]);
    }

    #[test]
    fn zero_master_gain_silences_output_without_retaining_audio() {
        let mut source = buffered(&[[0.75, -0.75]]);
        let pcm = mix_frame([(&mut source, 4.0)], 0.0);
        assert_eq!(pcm, [0.0; FRAME_SAMPLES * 2]);
        assert!(source.is_empty());
    }
}
