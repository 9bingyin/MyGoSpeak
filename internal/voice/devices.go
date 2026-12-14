package voice

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"time"

	"github.com/egoist/mygo/native"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

// Settings returns the currently applied audio settings.
func (p *Pipeline) Settings() storage.AudioSettings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// ApplySettings restores earlier changes if a later device or DSP update fails.
func (p *Pipeline) ApplySettings(next storage.AudioSettings) error {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	prev := p.settings
	attached := p.run != nil || p.monitor != nil
	p.mu.Unlock()

	next = next.Normalized()
	applied := prev
	switchDevice := func(id *string, target string, running *bool, start func(string) error) error {
		if !attached {
			*id = target
			return nil
		}
		if *id == target && (*running || next != prev) {
			return nil
		}
		if err := start(target); err != nil {
			return err
		}
		*id, *running = target, true
		return nil
	}
	input := func(id string) error {
		return switchDevice(&applied.InputDeviceID, id, &p.captureRunning, p.engine.StartCapture)
	}
	output := func(id string) error {
		return switchDevice(&applied.OutputDeviceID, id, &p.playbackRunning, p.engine.StartPlayback)
	}
	err := input(next.InputDeviceID)
	if err == nil {
		err = output(next.OutputDeviceID)
	}
	if err == nil {
		err = p.applyDSP(&applied, next, false)
	}
	if err != nil && applied != prev {
		err = combineErrors(err, p.applyDSP(&applied, prev, false), input(prev.InputDeviceID), output(prev.OutputDeviceID))
	}
	p.mu.Lock()
	p.settings = applied
	p.mu.Unlock()
	return err
}

// Keep the reported settings in sync with the engine even if a rollback fails.
func setAudioValue[T comparable](current *T, value T, set func(T) error, force bool) error {
	if !force && *current == value {
		return nil
	}
	if err := set(value); err != nil {
		return err
	}
	*current = value
	return nil
}

func combineErrors(errs ...error) error {
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

func (p *Pipeline) applyDSP(current *storage.AudioSettings, next storage.AudioSettings, force bool) error {
	return combineErrors(
		setAudioValue(&current.NoiseSuppression, next.NoiseSuppression, func(mode string) error { return p.engine.SetNoiseSuppression(audioengine.NoiseMode(mode)) }, force),
		setAudioValue(&current.MicLeveling, next.MicLeveling, p.engine.SetMicLeveling, force),
		setAudioValue(&current.EchoCancellation, next.EchoCancellation, p.engine.SetEchoCancellation, force),
		setAudioValue(&current.AutoLeveling, next.AutoLeveling, p.engine.SetAutoLeveling, force),
		setAudioValue(&current.InputVolume, next.InputVolume, p.engine.SetInputVolume, force),
		setAudioValue(&current.OutputVolume, next.OutputVolume, p.engine.SetOutputVolume, force),
		setAudioValue(&current.TargetLUFS, next.TargetLUFS, p.engine.SetTargetLUFS, force),
		setAudioValue(&current.AppAudioVolume, next.AppAudioVolume, p.engine.SetAppAudioVolume, force),
	)
}

// InputDevices lists addressable microphone devices from the native audio engine.
func (p *Pipeline) InputDevices() ([]audioengine.Device, error) {
	return p.engine.InputDevices()
}

// OutputDevices lists addressable playback devices from the native audio engine.
func (p *Pipeline) OutputDevices() ([]audioengine.Device, error) {
	return p.engine.OutputDevices()
}

// MonitorMicrophone keeps one capture reader, including when testing before joining a server.
func (p *Pipeline) MonitorMicrophone(ctx context.Context, level func(float64)) error {
	p.opMu.Lock()
	if p.closed || ctx.Err() != nil {
		p.opMu.Unlock()
		return context.Canceled
	}
	p.stopMonitorLocked()
	offline := p.run == nil
	if err := p.startMonitorLocked(offline); err != nil {
		p.opMu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	test := &activeRun{cancel: cancel, done: make(chan struct{})}
	p.monitor = test
	p.opMu.Unlock()
	defer func() {
		close(test.done)
		p.opMu.Lock()
		if p.monitor == test {
			p.stopMonitorLocked()
		}
		p.opMu.Unlock()
	}()

	var buf *native.Buffer
	if offline {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		buf = native.NewBuffer(audioengine.MaxOpusFrameBytes)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if offline {
			if _, err := p.engine.PollCaptureOpus(buf); err != nil {
				return err
			}
			select {
			case <-ticker.C:
			default:
				continue
			}
		} else {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
		stats, err := p.engine.Stats()
		if err != nil {
			return err
		}
		if stats.MicLevelDBFS == nil {
			level(math.Inf(-1))
		} else {
			level(*stats.MicLevelDBFS)
		}
	}
	return nil
}

func (p *Pipeline) startMonitorLocked(offline bool) error {
	if offline {
		s := p.Settings()
		if err := p.engine.StartPlayback(s.OutputDeviceID); err != nil {
			return err
		}
		if err := p.engine.StartCapture(s.InputDeviceID); err != nil {
			return combineErrors(err, p.engine.StopPlayback())
		}
		p.captureRunning, p.playbackRunning = true, true
	} else if !p.captureRunning || !p.playbackRunning {
		return audioengine.ErrNoAudioDevice
	}
	if err := p.engine.SetMicMonitor(true); err != nil {
		if offline {
			p.stopDevicesLocked()
		}
		return err
	}
	return nil
}

func (p *Pipeline) stopDevicesLocked() {
	p.emitError(p.engine.StopCapture())
	p.emitError(p.engine.StopPlayback())
	p.captureRunning, p.playbackRunning = false, false
}

func (p *Pipeline) stopMonitorLocked() {
	if p.monitor == nil {
		return
	}
	p.monitor.cancel()
	<-p.monitor.done
	p.monitor = nil
	p.emitError(p.engine.SetMicMonitor(false))
	if p.run == nil {
		p.stopDevicesLocked()
	}
}

func (p *Pipeline) startMissingDevicesLocked(s storage.AudioSettings, report bool) {
	if !p.playbackRunning {
		err := p.engine.StartPlayback(s.OutputDeviceID)
		p.playbackRunning = err == nil
		if report {
			p.emitError(err)
		}
	}
	if !p.captureRunning {
		err := p.engine.StartCapture(s.InputDeviceID)
		p.captureRunning = err == nil
		if report {
			p.emitError(err)
		}
	}
}

func (p *Pipeline) recoverDevices() {
	// Detach waits for this worker while holding opMu.
	if !p.opMu.TryLock() {
		return
	}
	defer p.opMu.Unlock()
	stats, err := p.engine.Stats()
	if err != nil {
		return
	}
	captureFailed := stats.CaptureStreamErrors != p.captureErrors
	playbackFailed := stats.PlaybackStreamErrors != p.playbackErrors
	p.captureErrors, p.playbackErrors = stats.CaptureStreamErrors, stats.PlaybackStreamErrors
	p.captureRunning = p.captureRunning && !captureFailed
	if playbackFailed {
		p.playbackRunning = false
		p.emitError(p.engine.StopPlayback())
	}
	p.startMissingDevicesLocked(p.Settings(), captureFailed || playbackFailed)
}
