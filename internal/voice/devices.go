package voice

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
)

// Settings returns the currently applied audio settings.
func (p *Pipeline) Settings() storage.AudioConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// ApplySettings restores earlier changes if a later device or DSP update fails.
func (p *Pipeline) ApplySettings(next storage.AudioConfig) error {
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
		return switchDevice(&applied.InputDevice, id, &p.captureRunning, p.engine.StartCapture)
	}
	output := func(id string) error {
		return switchDevice(&applied.OutputDevice, id, &p.playbackRunning, p.engine.StartPlayback)
	}
	err := input(next.InputDevice)
	if err == nil {
		err = output(next.OutputDevice)
	}
	if err == nil {
		err = p.applyDSP(&applied, next, false)
	}
	if err != nil && applied != prev {
		err = combineErrors(err, p.applyDSP(&applied, prev, false), input(prev.InputDevice), output(prev.OutputDevice))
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

func engineNoiseMode(mode string) audioengine.NoiseMode {
	switch mode {
	case storage.NoiseDeepFilterNet3:
		return audioengine.NoiseDeepFilterNet3
	case storage.NoiseWebRTC:
		return audioengine.NoiseWebRTC
	case storage.NoiseOff:
		return audioengine.NoiseOff
	default:
		return audioengine.NoiseRNNoise
	}
}

func (p *Pipeline) applyDSP(current *storage.AudioConfig, next storage.AudioConfig, force bool) error {
	return combineErrors(
		setAudioValue(&current.NoiseSuppression, next.NoiseSuppression, func(mode string) error { return p.engine.SetNoiseSuppression(engineNoiseMode(mode)) }, force),
		setAudioValue(&current.MicLeveling, next.MicLeveling, p.engine.SetMicLeveling, force),
		setAudioValue(&current.EchoCancellation, next.EchoCancellation, p.engine.SetEchoCancellation, force),
		setAudioValue(&current.AutoLeveling, next.AutoLeveling, p.engine.SetAutoLeveling, force),
		setAudioValue(&current.InputGainDB, next.InputGainDB, func(db float64) error { return p.engine.SetInputVolume(storage.LinearGain(db)) }, force),
		setAudioValue(&current.OutputGainDB, next.OutputGainDB, func(db float64) error { return p.engine.SetOutputVolume(storage.LinearGain(db)) }, force),
		setAudioValue(&current.TargetLUFS, next.TargetLUFS, p.engine.SetTargetLUFS, force),
		setAudioValue(&current.AppAudioVolume, next.AppAudioVolume, func(v float64) error { return p.engine.SetAppAudioVolume(v / 100.0) }, force),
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
	if err := p.stopMonitorLocked(); err != nil {
		p.opMu.Unlock()
		return err
	}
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
			p.emitError(p.stopMonitorLocked())
		}
		p.opMu.Unlock()
	}()

	var buf *native.Buffer
	if offline {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		buf = native.NewBuffer(maxOpusFrameBytes)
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
		if err := p.engine.StartPlayback(s.OutputDevice); err != nil {
			return err
		}
		if err := p.engine.StartCapture(s.InputDevice); err != nil {
			return combineErrors(err, p.engine.StopPlayback())
		}
		p.captureRunning, p.playbackRunning = true, true
	} else if !p.captureRunning || !p.playbackRunning {
		return audioengine.ErrNoAudioDevice
	}
	if err := p.engine.SetMicMonitor(true); err != nil {
		if offline {
			return combineErrors(err, p.stopDevicesLocked())
		}
		return err
	}
	return nil
}

func (p *Pipeline) stopDevicesLocked() error {
	err := combineErrors(p.engine.StopCapture(), p.engine.StopPlayback())
	p.captureRunning, p.playbackRunning = false, false
	return err
}

func (p *Pipeline) stopMonitorLocked() error {
	if p.monitor == nil {
		return nil
	}
	p.monitor.cancel()
	<-p.monitor.done
	p.monitor = nil
	err := p.engine.SetMicMonitor(false)
	if p.run == nil {
		return combineErrors(err, p.stopDevicesLocked())
	}
	return err
}

func (p *Pipeline) startMissingDevicesLocked(s storage.AudioConfig, report bool) {
	if !p.playbackRunning {
		err := p.engine.StartPlayback(s.OutputDevice)
		p.playbackRunning = err == nil
		if report {
			p.emitError(err)
		}
	}
	if !p.captureRunning {
		err := p.engine.StartCapture(s.InputDevice)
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
	if stats.LastDecoderError != p.lastDecoderError {
		p.lastDecoderError = stats.LastDecoderError
		if p.lastDecoderError != "" {
			p.emitError(errors.New(p.lastDecoderError))
		}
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
