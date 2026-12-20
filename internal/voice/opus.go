package voice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/teamspeak"
)

func speakerTrackKey(id ts.ClientID, whisper bool) uint64 {
	key := uint64(id) << 1
	if whisper {
		key |= 1
	}
	return key
}

func (p *Pipeline) SetMemberGains(gen, session uint64, gains map[ts.ClientID]audioengine.SpeakerGain) {
	p.mu.Lock()
	p.gainGen, p.gainSession, p.memberGains = gen, session, gains
	p.mu.Unlock()
}

func (p *Pipeline) runPlayback(ctx context.Context, runGen uint64, transport Transport) {
	rx, err := transport.OpenVoiceReceiver(tsclient.VoiceReceiverOptions{})
	if err != nil {
		p.emitError(err)
		return
	}
	defer func() { _ = rx.Close() }()

	rxStart := time.Now()
	var lastSession uint64
	var hasSession bool
	var pkt tsclient.VoicePacket
	var writeFailed bool
	var lastWhisper time.Time
	opusBuf := native.NewBuffer(audioengine.MaxRecvOpusBytes)

	for {
		if err := rx.Read(ctx, &pkt); err != nil {
			if ctx.Err() == nil {
				p.emitError(err)
			}
			return
		}

		if hasSession && pkt.Session != lastSession {
			p.emitError(p.engine.ResetSpeakers())
			p.mu.Lock()
			clear(p.speakingLastAt)
			p.selfID = transport.ClientID()
			cb, active := p.nextSpeakingSnapshotLocked()
			p.mu.Unlock()
			p.deliverSpeaking(cb, active)
		}
		lastSession = pkt.Session
		hasSession = true

		arrivalUs := time.Since(rxStart).Microseconds()
		if !pkt.ReceivedAt.IsZero() {
			arrivalUs = pkt.ReceivedAt.Sub(rxStart).Microseconds()
		}
		trackKey := speakerTrackKey(pkt.ClientID, pkt.Whisper)

		if len(pkt.Data) > opusBuf.Len() || len(pkt.Data) != 0 && pkt.Codec != ts.CodecOpusVoice && pkt.Codec != ts.CodecOpusMusic {
			continue
		}
		if pkt.Whisper && len(pkt.Data) > 0 {
			now := time.Now()
			if now.Sub(lastWhisper) > 2*time.Second {
				p.voiceNotification(runGen, pkt.Session, "whisper")
			}
			lastWhisper = now
		}
		if len(pkt.Data) == 0 || !p.speakerMuted.Load() {
			p.mu.Lock()
			gain, ok := p.memberGains[pkt.ClientID]
			if !ok || p.gainGen != runGen || p.gainSession != pkt.Session {
				gain = audioengine.SpeakerGain{Volume: 1}
			}
			p.mu.Unlock()
			n := copy(opusBuf.Bytes(), pkt.Data)
			err := p.engine.WriteSpeakerOpus(trackKey, pkt.Seq, arrivalUs, gain, opusBuf, n)
			if err != nil && !writeFailed {
				p.emitError(err)
			}
			writeFailed = err != nil
		}
		if len(pkt.Data) == 0 {
			p.markRemoteStopped(pkt.ClientID)
		} else {
			p.markRemoteSpeaking(pkt.ClientID)
		}
	}
}

func readCapture(ctx context.Context, poll func(*native.Buffer) (int, error), buf *native.Buffer) (int, error) {
	for ctx.Err() == nil {
		n, err := poll(buf)
		if n >= 0 || err != nil {
			return n, err
		}
	}
	return 0, ctx.Err()
}

func (p *Pipeline) runVoiceLoss(ctx context.Context, sent *atomic.Bool, query func(context.Context) (*float64, error), retry bool) {
	var applied, desired int32
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(teamspeak.ConnectionInfoInterval):
		}
		if sent.Swap(false) {
			ratio, err := query(ctx)
			if ctx.Err() != nil || errors.Is(err, teamspeak.ErrStaleSession) {
				return
			}
			if err != nil && !failed {
				log.Printf("voice packet loss: %v", err)
			}
			failed = err != nil
			if err == nil && ratio != nil {
				desired = int32(math.Round(*ratio * 100))
			}
		}
		err := setAudioValue(&applied, desired, p.engine.SetVoicePacketLoss, retry)
		if err != nil && !retry {
			p.emitError(err)
		}
		retry = err != nil
	}
}

func (p *Pipeline) runCapture(ctx context.Context, transport Transport, sent *atomic.Bool) {
	// RNNoise caches FFT plans per thread. Keep synchronous native reads on one thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	sharedBuf := native.NewBuffer(maxOpusFrameBytes)
	var speaking, sendFailed bool
	codec := ts.CodecOpusVoice

	stopSpeech := func() {
		if !speaking {
			return
		}
		speaking = false
		err := transport.SendVoiceEncrypted(nil, codec)
		p.setSelfSpeaking(false)
		if !sendFailed && !errors.Is(err, ts.ErrNotConnected) {
			p.emitError(err)
		}
	}
	defer stopSpeech()

	var gate audioengine.MicGate
	poll := func(buf *native.Buffer) (int, error) {
		gate = p.micGate()
		return p.engine.PollCaptureOpus(buf, gate)
	}
	for {
		nBytes, err := readCapture(ctx, poll, sharedBuf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			p.emitError(err)
			return
		}

		if nBytes <= 0 {
			stopSpeech()
			continue
		}
		if nBytes > maxOpusFrameBytes {
			p.emitError(fmt.Errorf("encoded opus frame exceeds payload limit: %d > %d", nBytes, maxOpusFrameBytes))
			continue
		}

		p.refreshSelfID(transport.ClientID())
		frame := sharedBuf.Bytes()[:nBytes]
		// The Opus TOC stereo bit describes this exact frame, including share transitions.
		codec = ts.CodecOpusVoice
		if frame[0]&0x04 != 0 {
			codec = ts.CodecOpusMusic
		}
		p.sendMu.Lock()
		// A key release or mode change can race the native 20 ms read.
		if gate != audioengine.MicClosed && gate != p.micGate() {
			// Discard stale microphone audio. Let the next poll decide whether
			// to end speech, since a shared application may still be playing.
			p.sendMu.Unlock()
			continue
		}
		if p.micMuted.Load() || ctx.Err() != nil {
			p.sendMu.Unlock()
			stopSpeech()
			continue
		}
		err = transport.SendVoiceEncrypted(frame, codec)
		p.sendMu.Unlock()
		if err != nil {
			if !sendFailed && !errors.Is(err, ts.ErrNotConnected) {
				p.emitError(err)
			}
			sendFailed = true
			stopSpeech()
			continue
		}
		sent.Store(true)
		sendFailed = false
		if !speaking {
			speaking = true
			p.setSelfSpeaking(true)
		}
	}
}

// Stream tracks use keys above the TeamSpeak client ID range. Playback shares
// the output mixer and echo reference, never the microphone encoder.
func (p *Pipeline) PlayStream(id uint64, seq uint16, arrival int64, gain float64, data []byte) error {
	if len(data) > audioengine.MaxRecvOpusBytes {
		// Drop a malformed RTP packet without ending the whole stream.
		return nil
	}
	p.streamOpusMu.Lock()
	defer p.streamOpusMu.Unlock()
	if p.streamOpusBuf == nil {
		p.streamOpusBuf = native.NewBuffer(audioengine.MaxRecvOpusBytes)
	}
	n := copy(p.streamOpusBuf.Bytes(), data)
	return p.engine.WriteSpeakerOpus(id, seq, arrival, audioengine.SpeakerGain{Volume: gain}, p.streamOpusBuf, n)
}

func (p *Pipeline) EndStream(id uint64) { _ = p.engine.RemoveSpeaker(id) }
