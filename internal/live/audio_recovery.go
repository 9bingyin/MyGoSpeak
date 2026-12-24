package live

import (
	"errors"
	"runtime"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

func (p *workerPublisher) audioConfig(mix AudioMix, kbps int) liveengine.LiveAudioConfig {
	cfg := liveengine.LiveAudioConfig{Apps: mix.IDs, Gains: mix.Gains, MasterGain: mix.Volume, BitrateKbps: kbps}
	if mix.Dynamic {
		cfg.DiscoverPID = p.req.ExcludePID
	}
	if mix.System {
		cfg.SystemExcludePID = p.req.ExcludePID
	}
	return cfg
}

func (p *workerPublisher) audioStatus(reason string) {
	wasFailed := p.audioFailed.Swap(reason != "")
	if reason == "" && !wasFailed {
		return
	}
	if err := p.out.send(msgAudioStatus, []byte(reason)); err != nil {
		p.stopAll()
	}
}

func (p *workerPublisher) startAudio() {
	if !p.req.Audio.Enabled() {
		p.audioStatus("")
		return
	}
	cfg := p.audioConfig(p.req.Audio, p.req.Settings.AudioKbps)
	p.stopAudio, p.audioDone = make(chan struct{}), make(chan struct{})
	go p.runAudio(cfg)
}

func (p *workerPublisher) runAudio(cfg liveengine.LiveAudioConfig) {
	defer close(p.audioDone)
	buf := native.NewBuffer(audioRTPMTU)
	defer runtime.KeepAlive(buf)
	var err error
	retrying := false
	firstPacket := true
	for {
		select {
		case <-p.stop:
			return
		case <-p.stopAudio:
			return
		default:
		}
		if p.audio == nil && err == nil {
			p.audio, err = p.eng.OpenLiveAudio(cfg)
		}
		if err != nil {
			p.releaseAudio()
			p.audioStatus(err.Error())
			// Retry automatic sources once per interruption. An explicit
			// selection can only be reopened by a settings update.
			if retrying || (cfg.SystemExcludePID == 0 && cfg.DiscoverPID == 0) {
				return
			}
			select {
			case <-p.stop:
				return
			case <-p.stopAudio:
				return
			case <-time.After(2 * time.Second):
			}
			err = nil
			retrying = true
			firstPacket = true
			continue
		}
		var pkt liveengine.OpusPacketInfo
		pkt, err = p.audio.NextPacket(100, buf)
		if err != nil || pkt.Size == 0 {
			continue
		}
		if pkt.Size < 0 || pkt.Size > buf.Len() {
			err = errors.New("invalid live audio packet size")
			continue
		}
		if pkt.SourceError != "" {
			p.audioStatus(pkt.SourceError)
			firstPacket = false
		}
		if err := p.out.sendAudioPacket(pkt.Samples, buf.Bytes()[:pkt.Size]); err != nil {
			p.stopAll()
			return
		}
		if firstPacket {
			firstPacket = false
			p.audioStatus("")
			retrying = false
		}
	}
}

func (p *workerPublisher) releaseAudio() {
	if p.audio != nil {
		if err := p.audio.Close(); err != nil {
			p.log("close live audio: %v", err)
		}
		p.audio = nil
	}
}

func (p *workerPublisher) closeAudio() {
	if p.stopAudio != nil {
		close(p.stopAudio)
		<-p.audioDone
		p.stopAudio, p.audioDone = nil, nil
	}
	p.releaseAudio()
}
