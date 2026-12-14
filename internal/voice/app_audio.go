package voice

import (
	"errors"
	"math"

	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/audioengine"
)

var ErrInvalidVolume = errors.New("invalid application audio volume")

// SetAppAudioCallback registers an optional callback invoked when shared app audio stops
// unexpectedly (e.g. target application exited or session detached).
func (p *Pipeline) SetAppAudioCallback(fn func(activeID string)) {
	p.mu.Lock()
	p.onAppAudioChange = fn
	p.mu.Unlock()
}

// AudioApps lists discoverable applications whose audio output can be shared.
func (p *Pipeline) AudioApps() ([]audioengine.AudioApp, error) {
	return p.engine.AudioApps()
}

// StartAppAudio captures audio from appID and mixes it into the outgoing voice stream.
// Requires an active attached voice session so capture never outlives disconnect.
func (p *Pipeline) StartAppAudio(appID string) error {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	attached := p.run != nil
	p.mu.Unlock()
	if !attached {
		return ts.ErrNotConnected
	}

	if err := p.engine.StartAppAudio(appID); err != nil {
		p.stopInactiveAppAudioLocked()
		return err
	}

	p.mu.Lock()
	p.appAudioID = appID
	p.mu.Unlock()
	return nil
}

// StopAppAudio stops sharing application audio and restores voice-mode encoding.
func (p *Pipeline) StopAppAudio() error {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	err := p.engine.StopAppAudio()
	p.mu.Lock()
	p.appAudioID = ""
	p.mu.Unlock()
	return err
}

// SetAppAudioVolume updates the linear mix gain (0.0 to 1.0) for shared application audio.
func (p *Pipeline) SetAppAudioVolume(volume float64) error {
	if math.IsNaN(volume) || math.IsInf(volume, 0) {
		return ErrInvalidVolume
	}
	volume = max(0.0, min(1.0, volume))

	p.opMu.Lock()
	defer p.opMu.Unlock()
	if err := p.engine.SetAppAudioVolume(volume); err != nil {
		return err
	}
	p.mu.Lock()
	p.settings.AppAudioVolume = volume * 100
	p.mu.Unlock()
	return nil
}

// AppAudioState returns the currently shared application ID (empty if stopped) and mix volume.
func (p *Pipeline) AppAudioState() (string, float64) {
	p.syncAppAudioLiveness()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.appAudioID, p.settings.AppAudioLinearGain()
}

func (p *Pipeline) syncAppAudioLiveness() {
	// Detach waits for the speaker expiry loop while holding opMu.
	if !p.opMu.TryLock() {
		return
	}
	cb := p.stopInactiveAppAudioLocked()
	p.opMu.Unlock()
	if cb != nil {
		cb("")
	}
}

func (p *Pipeline) stopInactiveAppAudioLocked() func(string) {
	if p.appAudioID == "" {
		return nil
	}
	active, err := p.engine.AppAudioActive()
	if err != nil || active {
		return nil
	}
	p.emitError(p.engine.StopAppAudio())
	p.mu.Lock()
	defer p.mu.Unlock()
	p.appAudioID = ""
	return p.onAppAudioChange
}
