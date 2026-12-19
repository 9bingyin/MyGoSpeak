package voice

import (
	"context"
	"maps"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
)

func (p *Pipeline) runSpeakerExpiry(ctx context.Context, gen, session uint64) {
	detecting := false
	defer func() {
		if detecting {
			p.emitError(p.engine.SetMutedSpeechDetection(false))
		}
	}()
	ticker := time.NewTicker(speakerPollInterval)
	defer ticker.Stop()
	retry := time.NewTicker(deviceRetryInterval)
	defer retry.Stop()
	save := time.NewTicker(15 * time.Second)
	defer save.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-save.C:
			p.emitError(p.saveSpeakerLevels())
		case <-retry.C:
			p.recoverDevices()
		case now := <-ticker.C:
			p.pruneSpeakers(now)
			wanted := p.detectMuted.Load() && !p.speakerMuted.Load()
			if wanted {
				p.sendMu.Lock()
				wanted = p.micMuted
				p.sendMu.Unlock()
			}
			if wanted != detecting {
				if err := p.engine.SetMutedSpeechDetection(wanted); err != nil {
					p.emitError(err)
					continue
				}
				detecting = wanted
			}
			if detecting {
				active, err := p.engine.TakeMutedSpeech()
				if err != nil {
					p.emitError(err)
				} else if active {
					p.voiceNotification(gen, session, "muted_speech")
				}
			}
		}
	}
}

func (p *Pipeline) refreshSelfID(id ts.ClientID) {
	if id == 0 {
		return
	}
	p.mu.Lock()
	p.selfID = id
	p.mu.Unlock()
}

func (p *Pipeline) markRemoteSpeaking(id ts.ClientID) {
	p.mu.Lock()
	_, wasSpeaking := p.speakingLastAt[id]
	p.speakingLastAt[id] = time.Now()
	if wasSpeaking {
		p.mu.Unlock()
		return
	}
	cb, snap := p.nextSpeakingSnapshotLocked()
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap)
}

func (p *Pipeline) markRemoteStopped(id ts.ClientID) {
	p.mu.Lock()
	delete(p.speakingLastAt, id)
	cb, snap := p.nextSpeakingSnapshotLocked()
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap)
}

func (p *Pipeline) setSelfSpeaking(speaking bool) {
	p.mu.Lock()
	if p.selfSpeaking == speaking {
		p.mu.Unlock()
		return
	}
	p.selfSpeaking = speaking
	cb, snap := p.nextSpeakingSnapshotLocked()
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap)
}

func (p *Pipeline) pruneSpeakers(now time.Time) {
	p.syncAppAudioLiveness()
	p.mu.Lock()
	for id, last := range p.speakingLastAt {
		if now.Sub(last) > speakerExpiryWindow {
			delete(p.speakingLastAt, id)
		}
	}
	cb, snap := p.nextSpeakingSnapshotLocked()
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap)
}

func (p *Pipeline) nextSpeakingSnapshotLocked() (func(map[ts.ClientID]bool), map[ts.ClientID]bool) {
	next := make(map[ts.ClientID]bool, len(p.speakingLastAt)+1)
	for id := range p.speakingLastAt {
		next[id] = true
	}
	if p.selfSpeaking && p.selfID != 0 {
		next[p.selfID] = true
	}
	if maps.Equal(next, p.publishedActive) {
		return nil, nil
	}
	p.publishedActive = next
	if p.onSpeaking == nil {
		return nil, nil
	}
	return p.onSpeaking, maps.Clone(next)
}

func (p *Pipeline) deliverSpeaking(cb func(map[ts.ClientID]bool), snap map[ts.ClientID]bool) {
	if cb == nil {
		return
	}
	p.speakingPubMu.Lock()
	defer p.speakingPubMu.Unlock()
	p.mu.Lock()
	current := maps.Equal(snap, p.publishedActive)
	p.mu.Unlock()
	if current {
		cb(snap)
	}
}
