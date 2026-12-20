package desktop

import (
	"errors"
	"sync"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type appAudioPopoverState struct {
	open       *ui.Signal[bool]
	loading    *ui.Signal[bool]
	busy       *ui.Signal[bool]
	loadGen    uint64
	loadError  *ui.Signal[string]
	apps       *ui.Signal[[]audioengine.AudioApp]
	activeID   *ui.Signal[string]
	activeName *ui.Signal[string]
	volume     *ui.Signal[float64]
}

type audioApply struct {
	settings storage.AudioConfig
	gen      uint64
}

type audioController struct {
	service                   AudioService
	dispatch                  func(func())
	notifyError               func(string, error)
	snapshot                  func() teamspeak.ServerSnapshot
	settings                  *settingsState
	appliedAudio              *ui.Signal[storage.AudioConfig]
	inputDevice, outputDevice deviceSelector
	appAudio                  appAudioPopoverState
	deviceListGen             uint64
	audioApplyMu              sync.Mutex
	audioApplyWG              sync.WaitGroup
	pending                   *audioApply
	audioApplyRunning         bool
	audioSettingsGen          uint64
}

func newAudioController(settings *settingsState, dispatch func(func()), notifyError func(string, error), snapshot func() teamspeak.ServerSnapshot) audioController {
	defaults := storage.DefaultAudioConfig()
	return audioController{
		settings:     settings,
		appliedAudio: ui.NewSignal(defaults),
		dispatch:     dispatch,
		notifyError:  notifyError,
		snapshot:     snapshot,
		inputDevice:  newDeviceSelector(),
		outputDevice: newDeviceSelector(),
		appAudio: appAudioPopoverState{
			open:       ui.NewSignal(false),
			loading:    ui.NewSignal(false),
			busy:       ui.NewSignal(false),
			loadError:  ui.NewSignal(""),
			apps:       ui.NewSignalFunc([]audioengine.AudioApp(nil), nil),
			activeID:   ui.NewSignal(""),
			activeName: ui.NewSignal(""),
			volume:     ui.NewSignal(defaults.AppAudioVolume),
		},
	}
}

func (a *audioController) close() {
	a.audioApplyWG.Wait()
	if a.service != nil {
		a.service.SetAppAudioCallback(nil)
		a.service.SetVoiceNotifications(false, nil)
	}
}

func (w *Window) SetAudioControls(audio AudioService) {
	w.ptt.stop()
	w.audio.setService(audio)
	if audio != nil {
		audio.SetTransmission(w.ptt.mode.Peek())
	}
	w.ptt.retry.Set(w.ptt.retry.Peek() + 1)
	if w.mounted != nil {
		w.bindVoiceNotifications(ui.Untrack(w.sounds.detectMutedSpeech))
	}
}

func (w *Window) bindVoiceNotifications(detectMuted bool) {
	if w.audio.service == nil {
		return
	}
	w.audio.service.SetVoiceNotifications(detectMuted, func(gen, session uint64, id string) {
		w.dispatch(func() {
			snap := w.snapshot.Peek()
			if snap.SessionGen != gen || snap.ConnectionID != session || snap.Reconnecting || snap.Status != ts.StatusConnected {
				return
			}
			if id == "muted_speech" && (!snap.MicrophoneMuted || snap.SpeakerMuted) {
				return
			}
			w.sounds.notify(id)
		})
	})
}

func (a *audioController) setService(audio AudioService) {
	if a.service != nil {
		a.service.SetAppAudioCallback(nil)
		a.service.SetVoiceNotifications(false, nil)
	}
	a.service = audio
	if audio == nil {
		return
	}
	cur := audio.Settings().Normalized()
	a.syncQuickAudioSignals(cur)
	a.appliedAudio.Set(cur)
	a.refreshAppAudioState()
	audio.SetAppAudioCallback(func(string) {
		a.dispatch(func() {
			if !a.appAudio.busy.Peek() {
				a.refreshAppAudioState()
			}
		})
	})
}

func (a *audioController) syncConfig(cur storage.AudioConfig) {
	cur = cur.Normalized()
	a.syncQuickAudioSignals(cur)
	a.appliedAudio.Set(cur)
}

func (a *audioController) syncQuickAudioSignals(cur storage.AudioConfig) {
	a.inputDevice.selectedID.Set(cur.InputDevice)
	a.outputDevice.selectedID.Set(cur.OutputDevice)
	a.settings.inputDB.Set(cur.InputGainDB)
	a.settings.outputDB.Set(cur.OutputGainDB)
	a.settings.noiseSuppression.Set(cur.NoiseSuppression)
	a.settings.micLeveling.Set(cur.MicLeveling)
	a.settings.echoCancellation.Set(cur.EchoCancellation)
	a.settings.autoLeveling.Set(cur.AutoLeveling)
	a.settings.targetLUFS.Set(cur.TargetLUFS)
	a.appAudio.volume.Set(cur.AppAudioVolume)
}

func (a *audioController) applyAudioSettings() {
	next := storage.AudioConfig{
		InputDevice:      a.inputDevice.selectedID.Peek(),
		OutputDevice:     a.outputDevice.selectedID.Peek(),
		InputGainDB:      a.settings.inputDB.Peek(),
		OutputGainDB:     a.settings.outputDB.Peek(),
		NoiseSuppression: a.settings.noiseSuppression.Peek(),
		MicLeveling:      a.settings.micLeveling.Peek(),
		EchoCancellation: a.settings.echoCancellation.Peek(),
		AutoLeveling:     a.settings.autoLeveling.Peek(),
		TargetLUFS:       a.settings.targetLUFS.Peek(),
		AppAudioVolume:   a.appAudio.volume.Peek(),
	}.Normalized()
	a.syncQuickAudioSignals(next)
	a.enqueueAudioSettingsApply(next)
}

func (a *audioController) refreshQuickAudioDevices() {
	if a.service == nil {
		return
	}
	a.deviceListGen++
	gen := a.deviceListGen
	svc := a.service
	go func() {
		inputs, inErr := svc.InputDevices()
		outputs, outErr := svc.OutputDevices()
		a.dispatch(func() {
			if gen != a.deviceListGen {
				return
			}
			if inErr == nil {
				a.inputDevice.devices.Set(inputs)
			} else {
				a.notifyError(locales.ListInputsFailed(), inErr)
			}
			if outErr == nil {
				a.outputDevice.devices.Set(outputs)
			} else {
				a.notifyError(locales.ListOutputsFailed(), outErr)
			}
		})
	}()
}

func (a *audioController) enqueueAudioSettingsApply(next storage.AudioConfig) {
	a.audioSettingsGen++
	targetGen := a.audioSettingsGen

	if a.service == nil {
		a.appliedAudio.Set(next)
		return
	}

	a.audioApplyMu.Lock()
	a.pending = &audioApply{settings: next, gen: targetGen}
	if a.audioApplyRunning {
		a.audioApplyMu.Unlock()
		return
	}
	a.audioApplyRunning = true
	a.audioApplyMu.Unlock()

	svc := a.service
	a.audioApplyWG.Go(func() {
		for {
			a.audioApplyMu.Lock()
			if a.pending == nil {
				a.audioApplyRunning = false
				a.audioApplyMu.Unlock()
				return
			}
			target := a.pending
			a.pending = nil
			a.audioApplyMu.Unlock()

			if err := svc.ApplySettings(target.settings); err != nil {
				actual := svc.Settings().Normalized()
				a.dispatch(func() {
					if a.audioSettingsGen == target.gen {
						a.syncQuickAudioSignals(actual)
					}
				})
				a.notifyError(locales.ApplyAudioFailed(), err)
				continue
			}

			a.dispatch(func() {
				a.appliedAudio.Set(target.settings)
			})
		}
	})
}

func (a *audioController) refreshAppAudioState() {
	if a.service == nil {
		return
	}
	id, _ := a.service.AppAudioState()
	a.appAudio.activeID.Set(id)
	a.appAudio.activeName.Set(appDisplayName(a.appAudio.apps.Peek(), id, a.appAudio.activeName.Peek()))
}

func (a *audioController) toggleAppAudioPopover() {
	if a.appAudio.open.Peek() {
		a.appAudio.open.Set(false)
		return
	}
	a.appAudio.open.Set(true)
	if a.service != nil && !a.appAudio.busy.Peek() {
		a.refreshAppAudioState()
	}
	a.refreshAppAudioList()
}

func (a *audioController) refreshAppAudioList() {
	a.appAudio.loadGen++
	gen := a.appAudio.loadGen
	if a.service == nil {
		a.appAudio.loading.Set(false)
		a.appAudio.loadError.Set("")
		a.appAudio.apps.Set(nil)
		return
	}
	a.appAudio.loading.Set(true)
	a.appAudio.loadError.Set("")
	svc := a.service
	go func() {
		apps, err := svc.AudioApps()
		a.dispatch(func() {
			if a.appAudio.loadGen != gen {
				return
			}
			a.appAudio.loading.Set(false)
			if err != nil {
				a.appAudio.loadError.Set(errorText(err))
				a.notifyError(locales.ListAppsFailed(), err)
				return
			}
			a.appAudio.loadError.Set("")
			a.appAudio.apps.Set(apps)
			a.appAudio.activeName.Set(appDisplayName(apps, a.appAudio.activeID.Peek(), a.appAudio.activeName.Peek()))
		})
	}()
}

func (a *audioController) selectAppAudio(app audioengine.AudioApp) {
	if app.ID == "" || a.appAudio.busy.Peek() {
		return
	}
	if app.ID == a.appAudio.activeID.Peek() {
		a.stopAppAudio()
		return
	}
	snap := a.snapshot()
	if snap.Status != ts.StatusConnected {
		a.notifyError(locales.ShareAudioFailed(), errors.New(locales.JoinVoiceFirst()))
		return
	}
	if a.service == nil {
		a.notifyError(locales.ShareAudioFailed(), errors.New(locales.AudioUnavailable()))
		return
	}

	a.appAudio.busy.Set(true)
	svc := a.service
	go func() {
		err := svc.StartAppAudio(app.ID)
		a.dispatch(func() {
			a.appAudio.busy.Set(false)
			cur := a.snapshot()
			if cur.SessionGen != snap.SessionGen || cur.ConnectionID != snap.ConnectionID || cur.Status != ts.StatusConnected {
				if err == nil {
					a.stopAppAudio()
				}
				return
			}
			a.refreshAppAudioState()
			if err != nil {
				a.notifyError(locales.ShareAudioFailed(), err)
			}
		})
	}()
}

func (a *audioController) stopAppAudio() {
	if a.appAudio.busy.Peek() || a.service == nil {
		return
	}
	a.appAudio.busy.Set(true)
	svc := a.service
	go func() {
		err := svc.StopAppAudio()
		a.dispatch(func() {
			a.appAudio.busy.Set(false)
			a.refreshAppAudioState()
			if err != nil {
				a.notifyError(locales.StopShareFailed(), err)
			}
		})
	}()
}

func appDisplayName(apps []audioengine.AudioApp, id, fallback string) string {
	if id == "" {
		return ""
	}
	for _, app := range apps {
		if app.ID == id {
			return app.Name
		}
	}
	if fallback != "" {
		return fallback
	}
	return id
}
