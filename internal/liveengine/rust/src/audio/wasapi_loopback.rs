use super::app::{CaptureWorker, Source};
use crate::error::LiveError;
use app_audio_capture::{Cancellation, FRAME_SAMPLES, SAMPLE_RATE, push_stereo};
use ringbuf::{HeapCons, HeapProd, HeapRb, traits::Split};
use std::{
    sync::{Arc, Condvar, Mutex},
    thread::{self, JoinHandle},
    time::Duration,
};

pub(super) struct Loopback {
    cancel: Cancellation,
    worker: Option<JoinHandle<Result<(), LiveError>>>,
}
impl Loopback {
    pub(super) fn try_finish(&mut self) -> Option<Result<(), LiveError>> {
        let worker = self.worker.take_if(|worker| worker.is_finished())?;
        Some(
            worker
                .join()
                .map_err(|_| LiveError::WorkerPanicked("WASAPI capture"))
                .and_then(|result| result),
        )
    }
}
impl Drop for Loopback {
    fn drop(&mut self) {
        self.cancel.cancel();
        if let Some(worker) = self.worker.take() {
            let _ = worker.join();
        }
    }
}

pub(super) fn start_windows_system_exclude_pid(exclude_pid: u32) -> Result<Source, LiveError> {
    use std::mem::{ManuallyDrop, size_of};
    use windows::Win32::Foundation::{CloseHandle, HANDLE, WAIT_OBJECT_0, WAIT_TIMEOUT};
    use windows::Win32::Media::Audio::{
        AUDCLNT_SHAREMODE_SHARED, AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM,
        AUDCLNT_STREAMFLAGS_EVENTCALLBACK, AUDCLNT_STREAMFLAGS_LOOPBACK,
        AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY, AUDIOCLIENT_ACTIVATION_PARAMS,
        AUDIOCLIENT_ACTIVATION_PARAMS_0, AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK,
        AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS, ActivateAudioInterfaceAsync,
        IActivateAudioInterfaceAsyncOperation, IActivateAudioInterfaceCompletionHandler,
        IActivateAudioInterfaceCompletionHandler_Impl, IAudioCaptureClient, IAudioClient,
        PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE, VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
        WAVEFORMATEX,
    };
    use windows::Win32::System::Com::StructuredStorage::PROPVARIANT;
    use windows::Win32::System::Com::{BLOB, COINIT_MULTITHREADED, CoInitializeEx, CoUninitialize};
    use windows::Win32::System::Threading::{CreateEventW, WaitForSingleObject};
    use windows::Win32::System::Variant::VT_BLOB;
    use windows_core::{HRESULT, Interface, Ref, implement};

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
    let cancel = Cancellation::new();
    let worker_cancel = cancel.clone();

    let (init_tx, init_rx) = std::sync::mpsc::channel::<Result<(), LiveError>>();

    let worker = thread::Builder::new()
        .name("liveengine-wasapi-sys".to_string())
        .spawn(move || {
            // SAFETY: thread-owned COM MTA initialization paired with CoUninitialize on exit.
            if let Err(err) = unsafe { CoInitializeEx(None, COINIT_MULTITHREADED).ok() } {
                let _ = init_tx.send(Err(err.into()));
                return Ok(());
            }

            let setup = || -> Result<(IAudioClient, IAudioCaptureClient, HANDLE), LiveError> {
                // SAFETY: COM is initialized on this worker. Activation receives a
                // VT_BLOB pointing to the loopback params during the call. The client
                // and event it uses are owned here and cleaned up together on failure.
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
                    )?;

                    let (mu, cv) = &*state;
                    let guard = mu
                        .lock()
                        .map_err(|_| LiveError::LockPoisoned("WASAPI activation"))?;
                    let (ready, _) = cv
                        .wait_timeout_while(guard, Duration::from_secs(3), |ready| !*ready)
                        .map_err(|_| LiveError::LockPoisoned("WASAPI activation"))?;
                    if !*ready {
                        return Err(LiveError::Invalid("WASAPI activation timed out"));
                    }
                    drop(ready);

                    let mut hr = HRESULT(0);
                    let mut iface = None;
                    op.GetActivateResult(&mut hr, &mut iface)?;
                    hr.ok()?;
                    let client: IAudioClient = iface
                        .ok_or(LiveError::Invalid(
                            "WASAPI activation did not return IAudioClient",
                        ))?
                        .cast()?;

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
                    client.Initialize(AUDCLNT_SHAREMODE_SHARED, flags, 200_000, 0, &wfx, None)?;

                    let event = CreateEventW(None, false, false, None)?;
                    if let Err(e) = client.SetEventHandle(event) {
                        drop(client);
                        let _ = CloseHandle(event);
                        return Err(e.into());
                    }
                    let cap: IAudioCaptureClient = match client.GetService() {
                        Ok(c) => c,
                        Err(e) => {
                            drop(client);
                            let _ = CloseHandle(event);
                            return Err(e.into());
                        }
                    };
                    if let Err(e) = client.Start() {
                        drop(cap);
                        drop(client);
                        let _ = CloseHandle(event);
                        return Err(e.into());
                    }
                    Ok((client, cap, event))
                }
            };

            let result = match setup() {
                Ok((client, cap, event)) => {
                    let _ = init_tx.send(Ok(()));
                    let mut lost = 0;
                    let result = 'capture: loop {
                        if worker_cancel.is_cancelled() {
                            break Ok(());
                        }
                        // SAFETY: event is valid until CloseHandle after the loop.
                        let wait = unsafe { WaitForSingleObject(event, 40) };
                        if wait == WAIT_TIMEOUT {
                            continue;
                        }
                        if wait != WAIT_OBJECT_0 {
                            break Err(LiveError::Backend(format!("WASAPI wait: {wait:?}")));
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
                                break 'capture Err(err.into());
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
                                let Some(len) = (frames as usize)
                                    .checked_mul(8)
                                    .filter(|&len| len <= isize::MAX as usize)
                                else {
                                    // SAFETY: return the outstanding packet before abandoning capture.
                                    let _ = unsafe { cap.ReleaseBuffer(frames) };
                                    break 'capture Err(LiveError::Invalid(
                                        "invalid WASAPI buffer length",
                                    ));
                                };
                                // SAFETY: GetBuffer supplies two f32 samples per frame until ReleaseBuffer.
                                let bytes = unsafe { std::slice::from_raw_parts(ptr, len) };
                                let samples = bytes
                                    .as_chunks::<4>()
                                    .0
                                    .as_chunks::<2>()
                                    .0
                                    .iter()
                                    .map(|pair| pair.map(f32::from_le_bytes));
                                push_stereo(&mut prod, samples, &mut lost);
                            }
                            // SAFETY: GetBuffer acquired this packet and no borrowed bytes remain.
                            if let Err(err) = unsafe { cap.ReleaseBuffer(frames) } {
                                break 'capture Err(err.into());
                            }
                        }
                    };
                    // SAFETY: this worker owns the started client and has returned its packet.
                    let _ = unsafe { client.Stop() };
                    drop(cap);
                    drop(client);
                    // SAFETY: the worker owns this handle; no wait or client uses it now.
                    let _ = unsafe { CloseHandle(event) };
                    result
                }
                Err(msg) => {
                    let _ = init_tx.send(Err(msg));
                    Ok(())
                }
            };

            // SAFETY: balance this worker's successful CoInitializeEx after releasing its COM objects.
            unsafe { CoUninitialize() };
            result
        })?;

    match init_rx.recv_timeout(Duration::from_secs(5)) {
        Ok(Ok(())) => Ok(Source {
            id: String::new(),
            capture: CaptureWorker::Loopback(Loopback {
                cancel,
                worker: Some(worker),
            }),
            frames: cons,
            gain: 1.0,
        }),
        Ok(Err(msg)) => {
            let _ = worker.join();
            Err(msg)
        }
        Err(err) => {
            cancel.cancel();
            Err(LiveError::Backend(err.to_string()))
        }
    }
}
