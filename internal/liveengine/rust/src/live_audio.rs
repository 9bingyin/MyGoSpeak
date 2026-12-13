use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, Ordering};
#[cfg(target_os = "windows")]
use std::sync::Condvar;
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use capture_system_or_process_audio::{
    discover_query, request, ByteOrder, Cancellation, CaptureManager, CaptureTarget, Channel,
    DiscoveryQuery, DitherMode, Format, Layout, OutputConverterConfig, PartialReason, SampleType,
    Stop,
};
use opus2::{Application, Bitrate, Channels, Encoder};
use ringbuf::traits::{Consumer, Observer, Producer, Split};
use ringbuf::HeapRb;
use ringbuf::{HeapCons, HeapProd};

use crate::mygo::{AudioApp, Error, LiveAudio, LiveAudioConfig, OpusPacket};

const SAMPLE_RATE: u32 = 48_000;
const FRAME_SAMPLES: usize = 960; // 20ms stereo
const PERIOD: Duration = Duration::from_millis(20);
const READ_TIMEOUT: Duration = Duration::from_millis(40);

fn app_discovery_query() -> DiscoveryQuery {
    DiscoveryQuery {
        include_applications: true,
        include_processes: false,
        include_output_devices: false,
        include_input_devices: false,
        ..DiscoveryQuery::default()
    }
}

fn audio_targets(exclude_pid: u32) -> Result<Vec<CaptureTarget>, Error> {
    let catalog =
        discover_query(&app_discovery_query()).map_err(|e| Error::other(e.to_string()))?;
    let self_pid = std::process::id();
    let mut seen = HashSet::new();
    let mut apps = Vec::new();

    for target in catalog.applications {
        let pid = target.pid().unwrap_or_default();
        if pid != 0 && (pid == self_pid || (exclude_pid != 0 && pid == exclude_pid)) {
            continue;
        }
        let id = target.logical_id();
        if id.is_empty() || !seen.insert(id.to_owned()) {
            continue;
        }
        apps.push(target);
    }
    Ok(apps)
}

pub fn list_audio_apps(exclude_pid: u32) -> Result<Vec<AudioApp>, Error> {
    let mut apps = Vec::new();
    for target in audio_targets(exclude_pid)? {
        let pid = target.pid().unwrap_or_default();
        let id = target.logical_id();
        let name = target
            .name()
            .filter(|s| !s.trim().is_empty())
            .or_else(|| target.app_id())
            .map_or(id, Arc::as_ref);
        apps.push(AudioApp {
            pid,
            id: id.to_string(),
            name: name.to_string(),
            active: target.active_audio().unwrap_or(false),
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

struct AudioCaptureSource {
    id: String,
    alive: Arc<AtomicBool>,
    stop: Arc<AtomicBool>,
    cancel: Cancellation,
    worker: Option<JoinHandle<()>>,
    frames: HeapCons<[f32; 2]>,
    gain: f32,
}

impl Drop for AudioCaptureSource {
    fn drop(&mut self) {
        self.alive.store(false, Ordering::Release);
        self.stop.store(true, Ordering::Release);
        self.cancel.cancel();
        if let Some(h) = self.worker.take() {
            let _ = h.join();
        }
    }
}

fn push_stereo(
    prod: &mut HeapProd<[f32; 2]>,
    samples: impl ExactSizeIterator<Item = [f32; 2]>,
    lost: &mut u64,
) {
    let count = samples.len();
    let dropped = (count - prod.push_iter(samples)) as u64;
    if dropped > 0 {
        let prev = *lost;
        *lost += dropped;
        if prev == 0 || prev / SAMPLE_RATE as u64 != *lost / SAMPLE_RATE as u64 {
            eprintln!("直播音频缓冲已满，累计丢弃 {lost} 个采样帧");
        }
    }
}

fn start_app_source(target: CaptureTarget, gain: f32) -> Result<AudioCaptureSource, Error> {
    let id = target.logical_id().to_owned();
    let stereo_48k = Format::new(
        SampleType::F32,
        ByteOrder::Little,
        SAMPLE_RATE,
        2,
        Layout::Known(Arc::from([Channel::FrontLeft, Channel::FrontRight])),
    )
    .map_err(|e| Error::other(format!("format: {e:?}")))?;

    let req = request(vec![target]).with_output_converter(Some(OutputConverterConfig::new(
        stereo_48k,
        DitherMode::None,
    )));
    let mut manager = CaptureManager::open(req).map_err(|e| Error::other(e.to_string()))?;

    let (mut prod, cons) = HeapRb::<[f32; 2]>::new(FRAME_SAMPLES * 8).split();
    let alive = Arc::new(AtomicBool::new(true));
    let worker_alive = Arc::clone(&alive);
    let stop = Arc::new(AtomicBool::new(false));
    let worker_stop = Arc::clone(&stop);
    let cancel = Cancellation::new();
    let worker_cancel = cancel.clone();

    let worker = thread::Builder::new()
        .name("liveengine-appcap".to_string())
        .spawn(move || {
            let _guard = AliveGuard(worker_alive);
            let mut lost = 0;
            while !worker_stop.load(Ordering::Acquire) && !worker_cancel.is_cancelled() {
                match manager.read_with_cancel(FRAME_SAMPLES, READ_TIMEOUT, worker_cancel.clone()) {
                    Ok(result) => {
                        for chunk in &result.chunks {
                            let floats = chunk.bytes().as_chunks::<4>().0;
                            push_stereo(
                                &mut prod,
                                floats
                                    .as_chunks::<2>()
                                    .0
                                    .iter()
                                    .map(|pair| pair.map(f32::from_le_bytes)),
                                &mut lost,
                            );
                        }
                        if matches!(
                            result.reason,
                            PartialReason::Eof
                                | PartialReason::Cancelled
                                | PartialReason::Failure(_)
                        ) {
                            eprintln!("直播应用音频结束: {:?}", result.reason);
                            break;
                        }
                    }
                    Err(err) => {
                        eprintln!("直播应用音频读取失败: {err:?}");
                        break;
                    }
                }
            }
            manager.stop(Stop::Abort);
            let _ = manager.wait_cleanup(Duration::from_millis(500));
        })
        .map_err(|e| Error::other(e.to_string()))?;

    Ok(AudioCaptureSource {
        id,
        alive,
        stop,
        cancel,
        worker: Some(worker),
        frames: cons,
        gain: gain.clamp(0.0, 4.0),
    })
}

#[cfg(target_os = "windows")]
fn start_windows_system_exclude_pid(exclude_pid: u32) -> Result<AudioCaptureSource, Error> {
    use std::mem::{size_of, ManuallyDrop};
    use windows::Win32::Foundation::{CloseHandle, HANDLE, WAIT_OBJECT_0, WAIT_TIMEOUT};
    use windows::Win32::Media::Audio::{
        ActivateAudioInterfaceAsync, IActivateAudioInterfaceAsyncOperation,
        IActivateAudioInterfaceCompletionHandler, IActivateAudioInterfaceCompletionHandler_Impl,
        IAudioCaptureClient, IAudioClient, AUDCLNT_SHAREMODE_SHARED,
        AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM, AUDCLNT_STREAMFLAGS_EVENTCALLBACK,
        AUDCLNT_STREAMFLAGS_LOOPBACK, AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY,
        AUDIOCLIENT_ACTIVATION_PARAMS, AUDIOCLIENT_ACTIVATION_PARAMS_0,
        AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK, AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS,
        PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE, VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
        WAVEFORMATEX,
    };
    use windows::Win32::System::Com::StructuredStorage::PROPVARIANT;
    use windows::Win32::System::Com::{CoInitializeEx, CoUninitialize, BLOB, COINIT_MULTITHREADED};
    use windows::Win32::System::Threading::{CreateEventW, WaitForSingleObject};
    use windows::Win32::System::Variant::VT_BLOB;
    use windows_core::{implement, Interface, Ref, HRESULT};

    #[implement(IActivateAudioInterfaceCompletionHandler)]
    struct ActivationHandler {
        state: Arc<(Mutex<bool>, Condvar)>,
    }

    impl IActivateAudioInterfaceCompletionHandler_Impl for ActivationHandler_Impl {
        fn ActivateCompleted(
            &self,
            _: Ref<'_, IActivateAudioInterfaceAsyncOperation>,
        ) -> windows_core::Result<()> {
            let (mu, cv) = &*self.state;
            if let Ok(mut ready) = mu.lock() {
                *ready = true;
                cv.notify_one();
            }
            Ok(())
        }
    }

    let (mut prod, cons): (HeapProd<[f32; 2]>, HeapCons<[f32; 2]>) =
        HeapRb::<[f32; 2]>::new(FRAME_SAMPLES * 8).split();
    let alive = Arc::new(AtomicBool::new(true));
    let worker_alive = Arc::clone(&alive);
    let stop = Arc::new(AtomicBool::new(false));
    let worker_stop = Arc::clone(&stop);

    let (init_tx, init_rx) = std::sync::mpsc::channel::<Result<(), String>>();

    let worker = thread::Builder::new()
        .name("liveengine-wasapi-sys".to_string())
        .spawn(move || {
            let _guard = AliveGuard(worker_alive);
            // SAFETY: thread-owned COM MTA initialization paired with CoUninitialize on exit.
            if let Err(err) = unsafe { CoInitializeEx(None, COINIT_MULTITHREADED).ok() } {
                let _ = init_tx.send(Err(format!("WASAPI COM 初始化失败: {err}")));
                return;
            }

            let setup = || -> Result<(IAudioClient, IAudioCaptureClient, HANDLE), String> {
                unsafe {
                    let mut params = AUDIOCLIENT_ACTIVATION_PARAMS {
                        ActivationType: AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK,
                        Anonymous: AUDIOCLIENT_ACTIVATION_PARAMS_0 {
                            ProcessLoopbackParams: AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS {
                                TargetProcessId: exclude_pid,
                                ProcessLoopbackMode:
                                    PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE,
                            },
                        },
                    };
                    let mut variant = ManuallyDrop::new(PROPVARIANT::default());
                    let inner = &mut *variant.Anonymous.Anonymous;
                    inner.vt = VT_BLOB;
                    inner.Anonymous.blob = BLOB {
                        cbSize: size_of::<AUDIOCLIENT_ACTIVATION_PARAMS>() as u32,
                        pBlobData: (&mut params as *mut AUDIOCLIENT_ACTIVATION_PARAMS).cast(),
                    };

                    let state = Arc::new((Mutex::new(false), Condvar::new()));
                    let handler: IActivateAudioInterfaceCompletionHandler = ActivationHandler {
                        state: Arc::clone(&state),
                    }
                    .into();

                    let op = ActivateAudioInterfaceAsync(
                        VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
                        &IAudioClient::IID,
                        Some(&*variant),
                        &handler,
                    )
                    .map_err(|e| format!("ActivateAudioInterfaceAsync 失败: {e}"))?;

                    let (mu, cv) = &*state;
                    let guard = mu.lock().map_err(|_| "wasapi lock poisoned".to_string())?;
                    let (ready, _) = cv
                        .wait_timeout_while(guard, Duration::from_secs(3), |ready| !*ready)
                        .map_err(|_| "wasapi lock poisoned".to_string())?;
                    if !*ready {
                        return Err("WASAPI 激活超时".to_string());
                    }
                    drop(ready);

                    let mut hr = HRESULT(0);
                    let mut iface = None;
                    op.GetActivateResult(&mut hr, &mut iface)
                        .map_err(|e| format!("GetActivateResult 失败: {e}"))?;
                    hr.ok().map_err(|e| {
                        format!("系统音频环回初始化失败 (需要 Windows 10 20348+ / Win11): {e}")
                    })?;
                    let client: IAudioClient = iface
                        .ok_or_else(|| "未返回 IAudioClient".to_string())?
                        .cast()
                        .map_err(|e| format!("cast IAudioClient 失败: {e}"))?;

                    const WAVE_FORMAT_IEEE_FLOAT: u16 = 3;
                    let wfx = WAVEFORMATEX {
                        wFormatTag: WAVE_FORMAT_IEEE_FLOAT,
                        nChannels: 2,
                        nSamplesPerSec: SAMPLE_RATE,
                        nAvgBytesPerSec: SAMPLE_RATE * 2 * 4,
                        nBlockAlign: 2 * 4,
                        wBitsPerSample: 32,
                        cbSize: 0,
                    };

                    let flags = AUDCLNT_STREAMFLAGS_LOOPBACK
                        | AUDCLNT_STREAMFLAGS_EVENTCALLBACK
                        | AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM
                        | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY;
                    client
                        .Initialize(AUDCLNT_SHAREMODE_SHARED, flags, 200_000, 0, &wfx, None)
                        .map_err(|e| format!("IAudioClient::Initialize 失败: {e}"))?;

                    let event = CreateEventW(None, false, false, None)
                        .map_err(|e| format!("CreateEventW 失败: {e}"))?;
                    if let Err(e) = client.SetEventHandle(event) {
                        let _ = CloseHandle(event);
                        return Err(format!("SetEventHandle 失败: {e}"));
                    }
                    let cap: IAudioCaptureClient = match client.GetService() {
                        Ok(c) => c,
                        Err(e) => {
                            let _ = CloseHandle(event);
                            return Err(format!("GetService(IAudioCaptureClient) 失败: {e}"));
                        }
                    };
                    if let Err(e) = client.Start() {
                        let _ = CloseHandle(event);
                        return Err(format!("IAudioClient::Start 失败: {e}"));
                    }
                    Ok((client, cap, event))
                }
            };

            match setup() {
                Ok((client, cap, event)) => {
                    let _ = init_tx.send(Ok(()));
                    let mut lost = 0;
                    'capture: while !worker_stop.load(Ordering::Acquire) {
                        // SAFETY: event is valid until CloseHandle after the loop.
                        let wait = unsafe { WaitForSingleObject(event, 40) };
                        if wait == WAIT_TIMEOUT {
                            continue;
                        }
                        if wait != WAIT_OBJECT_0 {
                            eprintln!("WASAPI 事件等待失败: {wait:?}");
                            break;
                        }
                        loop {
                            let mut ptr = std::ptr::null_mut();
                            let mut frames = 0u32;
                            let mut flags = 0u32;
                            // SAFETY: valid capture client pointers; matched with ReleaseBuffer.
                            let hr = unsafe {
                                cap.GetBuffer(&mut ptr, &mut frames, &mut flags, None, None)
                            };
                            if let Err(err) = hr {
                                eprintln!("WASAPI GetBuffer: {err}");
                                break 'capture;
                            }
                            if frames == 0 {
                                break;
                            }
                            const AUDCLNT_BUFFERFLAGS_SILENT: u32 = 0x2;
                            if flags & AUDCLNT_BUFFERFLAGS_SILENT != 0 || ptr.is_null() {
                                push_stereo(
                                    &mut prod,
                                    std::iter::repeat_n([0.; 2], frames as usize),
                                    &mut lost,
                                );
                            } else {
                                // SAFETY: shared-mode conversion supplies stereo f32 until ReleaseBuffer.
                                let samples = unsafe {
                                    std::slice::from_raw_parts(
                                        ptr.cast::<[f32; 2]>(),
                                        frames as usize,
                                    )
                                };
                                push_stereo(&mut prod, samples.iter().copied(), &mut lost);
                            }
                            if let Err(err) = unsafe { cap.ReleaseBuffer(frames) } {
                                eprintln!("WASAPI ReleaseBuffer: {err}");
                                break 'capture;
                            }
                        }
                    }
                    // SAFETY: stop client and close event handle on worker shutdown.
                    unsafe {
                        let _ = client.Stop();
                        let _ = CloseHandle(event);
                    }
                }
                Err(msg) => {
                    let _ = init_tx.send(Err(msg));
                }
            }

            unsafe { CoUninitialize() };
        })
        .map_err(|e| Error::other(e.to_string()))?;

    match init_rx.recv_timeout(Duration::from_secs(5)) {
        Ok(Ok(())) => Ok(AudioCaptureSource {
            id: String::new(),
            alive,
            stop,
            cancel: Cancellation::new(),
            worker: Some(worker),
            frames: cons,
            gain: 1.0,
        }),
        Ok(Err(msg)) => {
            let _ = worker.join();
            Err(Error::other(msg))
        }
        Err(err) => {
            stop.store(true, Ordering::Release);
            Err(Error::other(format!("WASAPI 采集线程启动失败: {err}")))
        }
    }
}

struct Discovery {
    pid: u32,
    excluded: HashSet<String>,
    gains: HashMap<String, f32>,
}

impl Discovery {
    fn open_new(&self, mut known: HashSet<String>) -> Result<Vec<AudioCaptureSource>, Error> {
        let mut sources = Vec::new();
        for target in audio_targets(self.pid)? {
            let id = target.logical_id();
            if self.excluded.contains(id)
                || !known.insert(id.to_owned())
                || target.active_audio() == Some(false)
            {
                continue;
            }
            let gain = self.gains.get(id).copied().unwrap_or(1.0);
            match start_app_source(target, gain) {
                Ok(src) => sources.push(src),
                Err(e) => eprintln!("无法采集应用音频: {e}"),
            }
        }
        Ok(sources)
    }
}

struct LiveAudioInner {
    discovery: Option<Arc<Discovery>>,
    next_refresh: Instant,
    refresh: Option<JoinHandle<Result<Vec<AudioCaptureSource>, Error>>>,
    sources: Vec<AudioCaptureSource>,
    encoder: Encoder,
    master_gain: f32,
    next_tick: Instant,
    closed: bool,
}

impl LiveAudioInner {
    fn refresh_sources(&mut self, now: Instant) -> Result<(), Error> {
        self.sources.retain(|s| s.alive.load(Ordering::Acquire));
        let Some(discovery) = &self.discovery else {
            if self.sources.is_empty() {
                return Err(Error::other("直播音频来源已关闭或失效"));
            }
            return Ok(());
        };
        if let Some(task) = self.refresh.take_if(|task| task.is_finished()) {
            match task
                .join()
                .map_err(|_| Error::other("音频应用枚举线程异常"))?
            {
                Ok(new) => self.sources.extend(new),
                Err(err) => eprintln!("刷新音频应用失败: {err}"),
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

pub struct NativeLiveAudio {
    inner: Mutex<LiveAudioInner>,
}

impl NativeLiveAudio {
    pub fn open(cfg: LiveAudioConfig) -> Result<Self, Error> {
        if cfg.apps.len() != cfg.gains.len() {
            return Err(Error::other("无效的音频来源配置"));
        }
        let mut discovery = None;
        let mut sources = Vec::new();
        if cfg.system_exclude_pid != 0 {
            #[cfg(target_os = "windows")]
            sources.push(start_windows_system_exclude_pid(cfg.system_exclude_pid)?);
            #[cfg(not(target_os = "windows"))]
            return Err(Error::other("当前平台不支持进程树环回"));
        } else if cfg.discover_pid != 0 {
            let d = Discovery {
                pid: cfg.discover_pid,
                excluded: cfg.excluded_apps.into_iter().collect(),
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
                return Err(Error::other("请选择要共享音频的应用"));
            }
            let mut targets = audio_targets(0)?;
            for (id, gain) in cfg.apps.iter().zip(cfg.gains) {
                let i = targets
                    .iter()
                    .position(|t| t.logical_id() == id)
                    .ok_or_else(|| Error::other(format!("找不到音频应用: {id}")))?;
                sources.push(start_app_source(targets.swap_remove(i), gain as f32)?);
            }
        }

        let mut encoder = Encoder::new(SAMPLE_RATE, Channels::Stereo, Application::Audio)
            .map_err(|e| Error::other(format!("创建 Opus 编码器失败: {e}")))?;
        let bps = (cfg.bitrate_kbps.clamp(32, 510) as i32) * 1000;
        encoder
            .set_bitrate(Bitrate::Bits(bps))
            .and_then(|_| encoder.set_inband_fec(true))
            .map_err(|e| Error::other(format!("Opus 参数设置失败: {e}")))?;

        Ok(Self {
            inner: Mutex::new(LiveAudioInner {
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

impl LiveAudio for NativeLiveAudio {
    fn close(&self) -> Result<(), Error> {
        let mut g = self
            .inner
            .lock()
            .map_err(|_| Error::other("audio lock poisoned"))?;
        g.closed = true;
        g.sources.clear();
        Ok(())
    }

    fn next_packet(&self, timeout_ms: i64) -> Result<OpusPacket, Error> {
        let deadline = Instant::now() + Duration::from_millis(timeout_ms.max(1) as u64);
        loop {
            let sleep_dur = {
                let mut g = self
                    .inner
                    .lock()
                    .map_err(|_| Error::other("audio lock poisoned"))?;
                if g.closed {
                    return Err(Error::other("live audio closed"));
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
                    let n = g
                        .encoder
                        .encode_float(&pcm, &mut out)
                        .map_err(|e| Error::other(format!("Opus 编码失败: {e}")))?;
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
