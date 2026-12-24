package live

import (
	"bytes"
	"context"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/errutil"
	"mygospeak/internal/liveengine"
)

type workerPublisher struct {
	eng       liveengine.Engine
	req       publishStartReq
	log       func(string, ...any)
	out       *ipcWriter
	stop      <-chan struct{}
	stopAll   func()
	viewers   *atomic.Pointer[[2]int]
	start     time.Time
	pool      yuvSlotPool
	input     *publishInput
	encoders  publishEncoders
	audio     liveengine.LiveAudio
	stopAudio chan struct{}
	audioDone chan struct{}
}

type publishInput struct {
	frames     chan *yuvSlot
	stop, done chan struct{}
	err        error
}

func (p *workerPublisher) openInput(settings Settings) (*yuvSlot, error) {
	input := &publishInput{frames: make(chan *yuvSlot, 1), stop: make(chan struct{}), done: make(chan struct{})}
	p.input = input
	req := captureRequest{
		CapKind: p.req.CapKind, Target: p.req.Target, SourcePID: p.req.SourcePID, HasExtraFD: p.req.HasExtraFD,
		MaxHeight: settings.Height, FPS: settings.FPS, Locale: p.req.Locale,
	}
	go func() {
		defer close(input.done)
		input.err = input.captureFrames(p.eng, req, &p.pool, req.windowCheck(), p.log)
	}()
	return input.next(p.stop)
}

func (in *publishInput) next(stop <-chan struct{}) (*yuvSlot, error) {
	select {
	case <-stop:
		return nil, nil
	case <-in.done:
		return nil, in.err
	case slot := <-in.frames:
		return slot, nil
	}
}

func (in *publishInput) close() {
	close(in.stop)
	<-in.done
	select {
	case slot := <-in.frames:
		slot.release()
	default:
	}
}

func (p *workerPublisher) stopped() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

func (p *workerPublisher) close() {
	p.stopAll()
	p.closeAudio()
	p.input.close()
}

func (p *workerPublisher) openAudio(mix AudioMix, kbps int) (liveengine.LiveAudio, error) {
	if !mix.Enabled() {
		return nil, nil
	}
	cfg := liveengine.LiveAudioConfig{Apps: mix.IDs, Gains: mix.Gains, MasterGain: mix.Volume, BitrateKbps: kbps}
	if mix.Dynamic {
		cfg.DiscoverPID = p.req.ExcludePID
	}
	if mix.System {
		cfg.SystemExcludePID = p.req.ExcludePID
	}
	return p.eng.OpenLiveAudio(cfg)
}

func (p *workerPublisher) startAudio() {
	if p.audio == nil {
		return
	}
	p.stopAudio, p.audioDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(p.audioDone)
		buf := native.NewBuffer(audioRTPMTU)
		defer runtime.KeepAlive(buf)
		for {
			select {
			case <-p.stop:
				return
			case <-p.stopAudio:
				return
			default:
			}
			pkt, err := p.audio.NextPacket(100, buf)
			if err != nil {
				p.out.sendError(err)
				p.stopAll()
				return
			}
			if pkt.Size > 0 {
				if err := p.out.sendAudioPacket(pkt.Samples, buf.Bytes()[:pkt.Size]); err != nil {
					p.stopAll()
					return
				}
			}
		}
	}()
}

func (p *workerPublisher) closeAudio() {
	if p.audio == nil {
		return
	}
	if p.stopAudio != nil {
		close(p.stopAudio)
		<-p.audioDone
	}
	if err := p.audio.Close(); err != nil {
		p.log("close live audio: %v", err)
	}
	p.audio, p.stopAudio, p.audioDone = nil, nil, nil
}

type publishEncoders [2]publishEncoder

func (p *workerPublisher) newEncoders(settings Settings) publishEncoders {
	enc := publishEncoders{
		{engine: p.eng, settings: settings, candidates: p.req.Encoders, log: p.log},
		{engine: p.eng, settings: settings, candidates: p.req.FallbackEncoders, log: p.log},
	}
	enc[1].settings.Codec = H264
	return enc
}

func (enc *publishEncoders) close() {
	for i := range enc {
		enc[i].close()
	}
}

// Do not send any new GOP until all watched tracks have a decodable keyframe.
func (p *workerPublisher) prime(enc *publishEncoders, slot *yuvSlot) ([2][]encodedPacket, error) {
	var packets [2][]encodedPacket
	for slot != nil {
		if p.stopped() {
			slot.release()
			break
		}
		viewers := *p.viewers.Load()
		pts := time.Since(p.start).Microseconds()
		for i, n := range viewers {
			if n == 0 {
				enc[i].close()
				packets[i] = nil
				continue
			}
			batch, err := enc[i].encode(slot, pts, false)
			if err != nil {
				slot.release()
				return packets, err
			}
			for _, pkt := range batch {
				if pkt.Keyframe {
					packets[i] = nil
				} else if len(packets[i]) == 0 {
					continue
				}
				pkt.Data = bytes.Clone(pkt.Data)
				packets[i] = append(packets[i], pkt)
			}
		}
		slot.release()
		if tracksReady(*p.viewers.Load(), packets) {
			return packets, nil
		}
		var err error
		slot, err = p.input.next(p.stop)
		if err != nil {
			return packets, err
		}
	}
	return [2][]encodedPacket{}, context.Canceled
}

func (p *workerPublisher) update(u publishUpdate) (result error) {
	if p.stopped() {
		return nil
	}
	old := p.req.Settings
	audioChanged := !p.req.Audio.Equal(u.Audio) || old.AudioKbps != u.Settings.AudioKbps
	var audio liveengine.LiveAudio
	if audioChanged {
		var err error
		audio, err = p.openAudio(u.Audio, u.Settings.AudioKbps)
		if err != nil {
			return p.out.send(msgPublishUpdated, []byte(err.Error()))
		}
	}
	defer func() {
		if audio != nil {
			result = errutil.Join(result, audio.Close())
		}
	}()
	formatChanged := old.Height != u.Settings.Height || old.FPS != u.Settings.FPS
	if formatChanged || old.Kbps != u.Settings.Kbps {
		var slot *yuvSlot
		var err error
		if formatChanged {
			// Exclusive cameras must release the old handle before setting a new format.
			p.input.close()
			slot, err = p.openInput(u.Settings)
		} else {
			slot, err = p.input.next(p.stop)
		}
		enc := p.newEncoders(u.Settings)
		var packets [2][]encodedPacket
		if err == nil {
			packets, err = p.prime(&enc, slot)
		}
		if p.stopped() {
			enc.close()
			return nil
		}
		if err != nil {
			enc.close()
			if audio != nil {
				err = errutil.Join(err, audio.Close())
				audio = nil
			}
			if formatChanged {
				p.input.close()
				first, restoreErr := p.openInput(old)
				first.release()
				if p.stopped() && restoreErr == nil {
					return nil
				}
				if restoreErr != nil {
					return errutil.Join(err, restoreErr)
				}
			}
			return p.out.send(msgPublishUpdated, []byte(err.Error()))
		}
		p.encoders.close()
		p.encoders = enc
		for i, batch := range packets {
			for _, pkt := range batch {
				if err := p.out.sendVideoPacket(byte(i), pkt.Keyframe, pkt.PTSUs, pkt.Data); err != nil {
					return err
				}
			}
		}
	}
	if audioChanged {
		if p.stopped() {
			return nil
		}
		p.closeAudio()
		if p.stopped() {
			return nil
		}
		p.audio, audio = audio, nil
		p.startAudio()
	}
	if p.stopped() {
		return nil
	}
	p.req.Settings, p.req.Audio = u.Settings, u.Audio
	return p.out.send(msgPublishUpdated)
}
