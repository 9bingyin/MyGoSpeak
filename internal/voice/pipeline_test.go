package voice

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
)

type recordedOpusWrite struct {
	speakerKey uint64
	gain       audioengine.SpeakerGain
	seq        uint16
	arrivalUs  int64
	data       []byte
}

type fakeAudioEngine struct {
	mu               sync.Mutex
	captureQueue     chan []byte
	levels           []audioengine.SpeakerLevel
	opusWrites       []recordedOpusWrite
	opusWriteCh      chan recordedOpusWrite
	voiceLoss        []int32
	lossErr          error
	resetCount       int
	resetCh          chan struct{}
	noiseSuppression audioengine.NoiseMode
	echoCancellation bool
	autoLeveling     bool
	targetLUFS       float64
	inputMuted       bool
	outputMuted      bool
	inputDeviceID    string
	outputDeviceID   string
	startPlaybackErr error
	targetErr        error
	stopAppErr       error
	closeErr         error
	stats            audioengine.Stats
	closed           bool
	audioApps        []audioengine.AudioApp
	appAudioID       string
	appAudioActive   bool
	appAudioVolume   float64
	inputVolume      float64
	outputVolume     float64
	appAudioStopCnt  int
	startAppErr      error
}

func newFakeAudioEngine() *fakeAudioEngine {
	return &fakeAudioEngine{
		captureQueue: make(chan []byte, 16),
		opusWriteCh:  make(chan recordedOpusWrite, 16),
		resetCh:      make(chan struct{}, 8),
	}
}

func (f *fakeAudioEngine) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return f.closeErr
}

func (f *fakeAudioEngine) InputDevices() ([]audioengine.Device, error)  { return nil, nil }
func (f *fakeAudioEngine) OutputDevices() ([]audioengine.Device, error) { return nil, nil }
func (f *fakeAudioEngine) StartPlayback(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startPlaybackErr != nil {
		return f.startPlaybackErr
	}
	f.outputDeviceID = id
	return nil
}
func (f *fakeAudioEngine) StopPlayback() error { return nil }
func (f *fakeAudioEngine) StartCapture(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inputDeviceID = id
	return nil
}
func (f *fakeAudioEngine) StopCapture() error { return nil }
func (f *fakeAudioEngine) SetOutputMuted(muted bool) error {
	f.mu.Lock()
	f.outputMuted = muted
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetInputMuted(muted bool) error {
	f.mu.Lock()
	f.inputMuted = muted
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetVoicePacketLoss(percent int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.voiceLoss = append(f.voiceLoss, percent)
	return f.lossErr
}

func (f *fakeAudioEngine) SetNoiseSuppression(mode audioengine.NoiseMode) error {
	f.mu.Lock()
	f.noiseSuppression = mode
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetMicLeveling(bool) error { return nil }
func (f *fakeAudioEngine) SetEchoCancellation(enabled bool) error {
	f.mu.Lock()
	f.echoCancellation = enabled
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetAutoLeveling(enabled bool) error {
	f.mu.Lock()
	f.autoLeveling = enabled
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetTargetLUFS(target float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.targetErr != nil {
		return f.targetErr
	}
	f.targetLUFS = target
	return nil
}
func (f *fakeAudioEngine) RestoreSpeakerLevels(levels []audioengine.SpeakerLevel) error {
	f.levels = levels
	return nil
}
func (f *fakeAudioEngine) SpeakerLevels() ([]audioengine.SpeakerLevel, error) {
	return f.levels, nil
}
func (f *fakeAudioEngine) WriteSpeakerOpus(speakerKey uint64, seq uint16, arrivalUs int64, gain audioengine.SpeakerGain, buf *native.Buffer, byteLen int) error {
	var data []byte
	if buf != nil && byteLen > 0 {
		data = append([]byte(nil), buf.Bytes()[:byteLen]...)
	}
	rec := recordedOpusWrite{
		speakerKey: speakerKey,
		gain:       gain,
		seq:        seq,
		arrivalUs:  arrivalUs,
		data:       data,
	}
	f.mu.Lock()
	f.opusWrites = append(f.opusWrites, rec)
	f.mu.Unlock()
	select {
	case f.opusWriteCh <- rec:
	default:
	}
	return nil
}
func (f *fakeAudioEngine) WriteSpeakerPCM(uint64, *native.Buffer, int) error { return nil }
func (f *fakeAudioEngine) RemoveSpeaker(uint64) error                        { return nil }
func (f *fakeAudioEngine) ResetSpeakers() error {
	f.mu.Lock()
	f.resetCount++
	f.mu.Unlock()
	select {
	case f.resetCh <- struct{}{}:
	default:
	}
	return nil
}
func (f *fakeAudioEngine) SetMicMonitor(bool) error           { return nil }
func (f *fakeAudioEngine) SetMutedSpeechDetection(bool) error { return nil }
func (f *fakeAudioEngine) TakeMutedSpeech() (bool, error)     { return false, nil }
func (f *fakeAudioEngine) SetDiagnostics(bool) error          { return nil }
func (f *fakeAudioEngine) Stats() (audioengine.Stats, error)  { return f.stats, nil }
func (f *fakeAudioEngine) AudioApps() ([]audioengine.AudioApp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audioengine.AudioApp(nil), f.audioApps...), nil
}
func (f *fakeAudioEngine) StartAppAudio(appID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startAppErr != nil {
		return f.startAppErr
	}
	f.appAudioID = appID
	f.appAudioActive = true
	return nil
}
func (f *fakeAudioEngine) StopAppAudio() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appAudioID = ""
	f.appAudioActive = false
	f.appAudioStopCnt++
	return f.stopAppErr
}
func (f *fakeAudioEngine) AppAudioActive() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appAudioActive, nil
}
func (f *fakeAudioEngine) SetAppAudioVolume(volume float64) error {
	f.mu.Lock()
	f.appAudioVolume = volume
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetInputVolume(volume float64) error {
	f.mu.Lock()
	f.inputVolume = volume
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetOutputVolume(volume float64) error {
	f.mu.Lock()
	f.outputVolume = volume
	f.mu.Unlock()
	return nil
}

func (f *fakeAudioEngine) PollCaptureOpus(buf *native.Buffer, _ audioengine.MicGate) (int, error) {
	select {
	case <-time.After(20 * time.Millisecond):
		return -1, nil
	case pkt := <-f.captureQueue:
		copy(buf.Bytes(), pkt)
		return len(pkt), nil
	}
}

func (f *fakeAudioEngine) PollCapturePCM(*native.Buffer) (int, error) {
	return -1, nil
}

type fakeVoiceStream struct {
	ch chan tsclient.VoicePacket
}

func (s *fakeVoiceStream) Read(ctx context.Context, p *tsclient.VoicePacket) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case pkt := <-s.ch:
		*p = pkt
		return nil
	}
}

func (s *fakeVoiceStream) Close() error { return nil }

type fakeTransport struct {
	mu     sync.Mutex
	selfID ts.ClientID
	sentCh chan tsclient.VoicePacket
	rxCh   chan tsclient.VoicePacket
}

func newFakeTransport(selfID ts.ClientID) *fakeTransport {
	return &fakeTransport{
		selfID: selfID,
		sentCh: make(chan tsclient.VoicePacket, 16),
		rxCh:   make(chan tsclient.VoicePacket, 16),
	}
}

func (t *fakeTransport) ClientID() ts.ClientID {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.selfID
}

func (t *fakeTransport) OpenVoiceReceiver(tsclient.VoiceReceiverOptions) (VoiceStream, error) {
	return &fakeVoiceStream{ch: t.rxCh}, nil
}

func (t *fakeTransport) SendVoiceEncrypted(data []byte, codec ts.Codec) error {
	select {
	case t.sentCh <- tsclient.VoicePacket{Codec: codec, Data: append([]byte(nil), data...)}:
	default:
	}
	return nil
}

func TestVoiceLossTracksReportedSpeechOnlyAfterSending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		engine := newFakeAudioEngine()
		p := NewPipeline(engine, nil)
		var sent atomic.Bool
		var queries int
		var ratio *float64
		var queryErr error
		go p.runVoiceLoss(ctx, &sent, func(context.Context) (*float64, error) {
			queries++
			return ratio, queryErr
		}, true) // initial reset failed
		synctest.Wait()
		tick := func(active bool) {
			sent.Store(active)
			time.Sleep(teamspeak.ConnectionInfoInterval)
			synctest.Wait()
		}
		tick(false)
		if queries != 0 || !slices.Equal(engine.voiceLoss, []int32{0}) {
			t.Fatalf("idle reset: queries=%d writes=%v", queries, engine.voiceLoss)
		}
		ratio = new(0.126)
		engine.lossErr = errors.New("set failed")
		tick(true)
		engine.lossErr = nil
		tick(false)
		tick(true)
		ratio = nil
		tick(true)
		queryErr = context.DeadlineExceeded
		tick(true)
		ratio, queryErr = new(0.0), nil
		tick(true)
		queryErr = teamspeak.ErrStaleSession
		tick(true)
		tick(true)
		if queries != 6 || !slices.Equal(engine.voiceLoss, []int32{0, 13, 13, 0}) {
			t.Fatalf("queries=%d writes=%v", queries, engine.voiceLoss)
		}
	})
}

func TestPipelineForwardsOpusPacketsAndEndOfSpeechMarker(t *testing.T) {
	eng := newFakeAudioEngine()
	tr := newFakeTransport(42)

	p := NewPipeline(eng, nil)
	p.Attach(tr)
	defer p.Detach()

	for _, want := range []tsclient.VoicePacket{
		{Data: []byte{0xAA, 0xBB, 0xCC}, Codec: ts.CodecOpusVoice},
		{Data: []byte{0xFC, 0xFF, 0xFE}, Codec: ts.CodecOpusMusic},
		{Codec: ts.CodecOpusMusic},
	} {
		eng.captureQueue <- want.Data
		select {
		case got := <-tr.sentCh:
			if got.Codec != want.Codec || !bytes.Equal(got.Data, want.Data) {
				t.Fatalf("got %v %x, want %v %x", got.Codec, got.Data, want.Codec, want.Data)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for forwarded packet")
		}
	}
}

func TestMicTransmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPipeline(newFakeAudioEngine(), nil)
		p.run = &activeRun{}
		want := func(gate audioengine.MicGate) {
			t.Helper()
			if got := p.micGate(); got != gate {
				t.Fatalf("got %s, want %s", got, gate)
			}
		}
		want(audioengine.MicVAD)
		p.SetTransmission("")
		want(audioengine.MicClosed)
		p.SetTransmission(storage.TransmitVAD)
		want(audioengine.MicVAD)
		p.SetTransmission(storage.TransmitPTT)
		want(audioengine.MicClosed)
		p.SetPTT(true, 0)
		p.SetPTT(false, 200*time.Millisecond)
		time.Sleep(190 * time.Millisecond)
		want(audioengine.MicOpen)
		p.SetPTT(true, 0)
		time.Sleep(time.Second)
		want(audioengine.MicOpen)
		p.SetMicrophoneMuted(true)
		p.SetMicrophoneMuted(false)
		want(audioengine.MicClosed)
		p.SetMicrophoneMuted(true)
		p.SetPTT(true, 0)
		p.SetMicrophoneMuted(false)
		want(audioengine.MicClosed)
		p.SetPTT(true, 0)
		time.Sleep(2 * time.Minute)
		want(audioengine.MicClosed)
		p.SetPTT(true, 0)
		p.run = &activeRun{}
		want(audioengine.MicClosed)
		p.SetTransmission(storage.TransmitContinuous)
		want(audioengine.MicOpen)
		p.SetTransmission(storage.TransmitPTT)
		p.SetPTT(true, 0)
		p.SetPTT(false, 100*time.Millisecond)
		time.Sleep(100 * time.Millisecond)
		want(audioengine.MicClosed)
	})
}

func TestPTTReleaseDropsInFlightMixWithoutEndingShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := newFakeAudioEngine()
		eng.captureQueue = make(chan []byte)
		tr := newFakeTransport(42)
		p := NewPipeline(eng, nil)
		p.run = &activeRun{}
		p.SetTransmission(storage.TransmitPTT)
		p.SetPTT(true, 0)
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() { p.runCapture(ctx, tr, new(atomic.Bool)) })
		defer wg.Wait()
		defer cancel()

		eng.captureQueue <- []byte{0x04, 1}
		if got := <-tr.sentCh; !bytes.Equal(got.Data, []byte{0x04, 1}) {
			t.Fatalf("first mixed frame: %x", got.Data)
		}
		// Pause at ClientID after encoding, before the send-side gate check.
		tr.mu.Lock()
		eng.captureQueue <- []byte{0x04, 2}
		p.SetPTT(false, 0)
		tr.mu.Unlock()
		eng.captureQueue <- []byte{0x04, 3}
		if got := <-tr.sentCh; !bytes.Equal(got.Data, []byte{0x04, 3}) {
			t.Fatalf("expected app audio without a stale mix or end marker, got %x", got.Data)
		}
	})
}

func TestPipelineMuteDropsInFlightCapturedFrame(t *testing.T) {
	eng := newFakeAudioEngine()
	eng.captureQueue = make(chan []byte)
	tr := newFakeTransport(42)
	p := NewPipeline(eng, nil)
	p.Attach(tr)
	defer p.Detach()

	// Block ClientID between reading the captured frame and the final send.
	tr.mu.Lock()
	eng.captureQueue <- []byte{0x01, 0x02, 0x03}
	p.SetMicrophoneMuted(true)
	tr.mu.Unlock()
	eng.captureQueue <- nil
	select {
	case got := <-tr.sentCh:
		t.Fatalf("expected muted capture frame to be suppressed, got %x", got.Data)
	default:
	}
}

func TestSpeakerLevelsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	eng := newFakeAudioEngine()
	p := NewPipeline(eng, storage.NewStateStore(dir))
	p.Attach(newFakeTransport(42))
	want := audioengine.SpeakerLevel{LevelKey: 1<<63 + 7, SpeechLUFS: -24.25, LearnedAt: time.Now().UTC()}
	eng.levels = []audioengine.SpeakerLevel{want}
	p.Detach()
	restarted := newFakeAudioEngine()
	NewPipeline(restarted, storage.NewStateStore(dir))
	if len(restarted.levels) != 1 || restarted.levels[0] != want {
		t.Fatalf("restored levels: %+v", restarted.levels)
	}
}

func TestPlayStreamDropsOversizeWithoutTruncating(t *testing.T) {
	eng := newFakeAudioEngine()
	p := NewPipeline(eng, nil)
	for i, size := range []int{audioengine.MaxRecvOpusBytes + 1, audioengine.MaxRecvOpusBytes, 0} {
		if err := p.PlayStream(1, uint16(i), 0, 1, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
	}
	if len(eng.opusWrites) != 2 || eng.opusWrites[0].seq != 1 || len(eng.opusWrites[0].data) != audioengine.MaxRecvOpusBytes || len(eng.opusWrites[1].data) != 0 {
		t.Fatal("expected only the intact packet and end marker")
	}
}

func TestPipelineReceiveSeparatesWhisperAndResetsOnSessionChange(t *testing.T) {
	eng := newFakeAudioEngine()
	tr := newFakeTransport(42)

	p := NewPipeline(eng, nil)
	notices := make(chan string, 4)
	p.SetVoiceNotifications(false, func(_, session uint64, kind string) {
		if session == 1 {
			notices <- kind
		}
	})
	speaking := make(chan map[ts.ClientID]bool, 8)
	p.SetCallbacks(func(active map[ts.ClientID]bool) {
		speaking <- active
	}, nil)
	waitForSpeaker := func(id ts.ClientID) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case active := <-speaking:
				if active[id] && len(active) == 1 {
					return
				}
			case <-deadline:
				t.Fatalf("expected only client %d to be speaking", id)
			}
		}
	}
	p.Attach(tr)
	defer p.Detach()

	gain := audioengine.SpeakerGain{Volume: 0.5, LevelKey: 123}
	p.SetMemberGains(0, 1, map[ts.ClientID]audioengine.SpeakerGain{7: gain, 8: gain})
	t0 := time.Now()
	tr.rxCh <- tsclient.VoicePacket{
		Session:    1,
		ClientID:   7,
		Seq:        10,
		Codec:      ts.CodecOpusVoice,
		Whisper:    false,
		ReceivedAt: t0,
		Data:       []byte{0x78, 0x01},
	}
	tr.rxCh <- tsclient.VoicePacket{
		Session:    1,
		ClientID:   7,
		Seq:        1,
		Codec:      ts.CodecOpusVoice,
		Whisper:    true,
		ReceivedAt: t0.Add(20 * time.Millisecond),
		Data:       []byte{0x78, 0x02},
	}

	var first, second recordedOpusWrite
	select {
	case first = <-eng.opusWriteCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for first opus write")
	}
	select {
	case second = <-eng.opusWriteCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for second opus write")
	}

	if len(notices) != 1 || <-notices != "whisper" {
		t.Fatal("expected one whisper alert and no normal voice alert")
	}
	if first.gain != gain || second.gain != gain {
		t.Fatalf("member gain lost: normal=%+v whisper=%+v", first.gain, second.gain)
	}
	if first.speakerKey == second.speakerKey {
		t.Fatalf("expected distinct track keys for normal vs whisper speech, both got %d", first.speakerKey)
	}
	if delta := second.arrivalUs - first.arrivalUs; delta < 15_000 || delta > 25_000 {
		t.Fatalf("expected ~20000us arrival delta from ReceivedAt, got %dus", delta)
	}

	waitForSpeaker(7)
	tr.rxCh <- tsclient.VoicePacket{
		Session:    2,
		ClientID:   8,
		Seq:        0,
		Codec:      ts.CodecOpusVoice,
		ReceivedAt: t0.Add(40 * time.Millisecond),
		Data:       []byte{0x78, 0x03},
	}
	select {
	case <-eng.resetCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected ResetSpeakers on VoicePacket.Session change")
	}
	select {
	case got := <-eng.opusWriteCh:
		if got.gain != (audioengine.SpeakerGain{Volume: 1}) {
			t.Fatalf("reused previous session gain: %+v", got.gain)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first packet after reconnect was not delivered")
	}
	waitForSpeaker(8)
}

func TestRetrySelectedDeviceAfterFailedAttach(t *testing.T) {
	eng := newFakeAudioEngine()
	p := NewPipeline(eng, nil)
	s := p.Settings()
	s.InputDevice = "mic"
	s.OutputDevice = "headset"
	s.TargetLUFS = -23
	if err := p.ApplySettings(s); err != nil {
		t.Fatal(err)
	}
	eng.startPlaybackErr = errors.New("unplugged")
	p.Attach(newFakeTransport(42))
	defer p.Detach()
	eng.mu.Lock()
	input := eng.inputDeviceID
	eng.startPlaybackErr = nil
	eng.mu.Unlock()
	if input != s.InputDevice {
		t.Fatal("output failure prevented microphone capture")
	}
	if err := p.ApplySettings(s); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.outputDeviceID != s.OutputDevice || eng.targetLUFS != s.TargetLUFS {
		t.Fatalf("active output %q, target %v", eng.outputDeviceID, eng.targetLUFS)
	}
}

func TestPipelineApplySettingsFailurePreservesPreviousSettingsForRetry(t *testing.T) {
	eng := newFakeAudioEngine()
	tr := newFakeTransport(42)

	p := NewPipeline(eng, nil)
	p.Attach(tr)
	defer p.Detach()

	eng.mu.Lock()
	busy := errors.New("device busy")
	eng.startPlaybackErr = busy
	eng.mu.Unlock()

	want := storage.AudioConfig{
		InputDevice:      "usb-mic",
		OutputDevice:     "headset",
		NoiseSuppression: storage.NoiseOff,
		AutoLeveling:     true,
	}
	if err := p.ApplySettings(want); err != busy {
		t.Fatalf("expected original playback failure, got %v", err)
	}
	if got := p.Settings(); got.InputDevice == "usb-mic" {
		t.Fatalf("expected failed ApplySettings not to commit InputDevice, got %+v", got)
	}

	// Retry after error clears must actually attempt StartCapture("usb-mic").
	eng.mu.Lock()
	if eng.inputDeviceID != "" || eng.inputVolume != 1 || eng.noiseSuppression != audioengine.NoiseRNNoise {
		t.Errorf("failed update left input %q, volume %v, denoise %s", eng.inputDeviceID, eng.inputVolume, eng.noiseSuppression)
	}
	eng.startPlaybackErr = nil
	eng.targetErr = busy
	eng.mu.Unlock()

	want.TargetLUFS = storage.DefaultTargetLUFS - 1
	if err := p.ApplySettings(want); err != busy {
		t.Fatalf("expected original DSP failure, got %T: %v", err, err)
	}
	eng.mu.Lock()
	eng.targetErr = nil
	eng.mu.Unlock()
	if err := p.ApplySettings(want); err != nil {
		t.Fatalf("retry ApplySettings: %v", err)
	}
	eng.mu.Lock()
	gotID := eng.inputDeviceID
	eng.mu.Unlock()
	if gotID != "usb-mic" {
		t.Fatalf("expected StartCapture(\"usb-mic\") on retry, got %q", gotID)
	}
}

func TestCloseRetainsBothFailuresAndReleasesEngine(t *testing.T) {
	eng := newFakeAudioEngine()
	eng.stopAppErr, eng.closeErr = errors.New("stop failed"), errors.New("close failed")
	p := NewPipeline(eng, nil)
	p.Attach(newFakeTransport(42))
	err := p.Close()
	if !errors.Is(err, eng.stopAppErr) || !errors.Is(err, eng.closeErr) || !eng.closed || p.run != nil {
		t.Fatalf("close: err=%v closed=%t run=%v", err, eng.closed, p.run)
	}
}

func TestPipelineCancellationKeepsCleanupFailure(t *testing.T) {
	p := NewPipeline(newFakeAudioEngine(), nil)
	var reported []error
	p.SetCallbacks(nil, func(err error) { reported = append(reported, err) })
	cleanup := errors.New("playback stop failed")
	p.emitError(context.Canceled)
	p.emitError(errors.Join(context.Canceled, cleanup))
	if len(reported) != 1 || reported[0] != cleanup {
		t.Fatalf("reported: %v", reported)
	}
}

func TestDecoderErrorReportedOnce(t *testing.T) {
	eng := newFakeAudioEngine()
	eng.stats.LastDecoderError = "Opus: invalid state"
	p := NewPipeline(eng, nil)
	var reported []string
	p.SetCallbacks(nil, func(err error) { reported = append(reported, err.Error()) })
	p.recoverDevices()
	p.recoverDevices()
	if !slices.Equal(reported, []string{eng.stats.LastDecoderError}) {
		t.Fatalf("reported: %v", reported)
	}
}

func TestPipelineAppAudioLifecycleAndDetachCleanup(t *testing.T) {
	eng := newFakeAudioEngine()
	eng.audioApps = []audioengine.AudioApp{{ID: "app:music", Name: "NetEase Music", Active: true}}
	tr := newFakeTransport(42)

	p := NewPipeline(eng, nil)
	p.Attach(tr)

	apps, err := p.AudioApps()
	if err != nil || len(apps) != 1 || apps[0].ID != "app:music" {
		t.Fatalf("unexpected AudioApps: %+v, err=%v", apps, err)
	}
	if err := p.SetAppAudioVolume(0.75); err != nil {
		t.Fatalf("SetAppAudioVolume: %v", err)
	}
	if err := p.StartAppAudio("app:music"); err != nil {
		t.Fatalf("StartAppAudio: %v", err)
	}

	activeID, vol := p.AppAudioState()
	if activeID != "app:music" || vol != 0.75 {
		t.Fatalf("expected state (app:music, 0.75), got (%q, %v)", activeID, vol)
	}

	failure := errors.New("capture failed")
	eng.mu.Lock()
	eng.stopAppErr = failure
	eng.mu.Unlock()
	var reported error
	p.SetCallbacks(nil, func(err error) { reported = err })
	p.Detach()
	if reported != failure {
		t.Errorf("detach reported %v, want original capture failure", reported)
	}
	activeID, _ = p.AppAudioState()
	if activeID != "" {
		t.Fatalf("expected Detach to clear active app audio, got %q", activeID)
	}
	eng.mu.Lock()
	stopCnt := eng.appAudioStopCnt
	eng.mu.Unlock()
	if stopCnt == 0 {
		t.Fatalf("expected Detach to call StopAppAudio on engine")
	}

	// Detached pipeline must reject StartAppAudio instead of opening an orphan capture.
	if err := p.StartAppAudio("app:music"); !errors.Is(err, ts.ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected when detached, got %v", err)
	}
	// NaN volume must be rejected while 0.0 is accepted.
	if err := p.SetAppAudioVolume(math.NaN()); err == nil {
		t.Fatalf("expected NaN volume to be rejected")
	}
	if err := p.SetAppAudioVolume(0.0); err != nil {
		t.Fatalf("expected 0.0 volume to succeed, got %v", err)
	}
	if _, gotVol := p.AppAudioState(); gotVol != 0.0 {
		t.Fatalf("expected stored volume 0.0, got %v", gotVol)
	}
}

func TestPipelineDetectsTargetAppExitAndNotifiesCallback(t *testing.T) {
	eng := newFakeAudioEngine()
	tr := newFakeTransport(42)

	p := NewPipeline(eng, nil)
	changedCh := make(chan string, 4)
	p.SetAppAudioCallback(func(activeID string) {
		changedCh <- activeID
	})
	p.Attach(tr)
	defer p.Detach()

	if err := p.StartAppAudio("app:music"); err != nil {
		t.Fatalf("StartAppAudio: %v", err)
	}

	// Simulate target app closing inside Rust without explicit StopAppAudio.
	eng.mu.Lock()
	eng.appAudioActive = false
	eng.mu.Unlock()

	p.syncAppAudioLiveness()
	select {
	case got := <-changedCh:
		if got != "" {
			t.Fatalf("expected empty activeID on natural exit, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for app audio exit callback")
	}
	if activeID, _ := p.AppAudioState(); activeID != "" {
		t.Fatalf("expected activeID cleared after natural exit, got %q", activeID)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.appAudioStopCnt != 1 || eng.appAudioID != "" {
		t.Fatalf("capture still held after target exit: id=%q stops=%d", eng.appAudioID, eng.appAudioStopCnt)
	}
}

func TestMemberGainsIsolatedAcrossReusedSessionIDs(t *testing.T) {
	eng := newFakeAudioEngine()
	p := NewPipeline(eng, nil)

	waitWrite := func() audioengine.SpeakerGain {
		t.Helper()
		select {
		case rec := <-eng.opusWriteCh:
			return rec.gain
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for opus write")
			return audioengine.SpeakerGain{}
		}
	}

	pkt := func(session uint64, seq uint16) tsclient.VoicePacket {
		return tsclient.VoicePacket{
			Session:  session,
			ClientID: 7,
			Seq:      seq,
			Codec:    ts.CodecOpusVoice,
			Data:     []byte{0xf8, 0xff, 0xfe},
		}
	}

	// Same generation, next session published before old run detaches must not be wiped.
	tr1 := newFakeTransport(42)
	p.attachWithOwner(1, 1, tr1, tr1, nil)
	p.SetMemberGains(1, 1, map[ts.ClientID]audioengine.SpeakerGain{
		7: {Volume: 0, LevelKey: 123},
	})
	reconnectedGain := audioengine.SpeakerGain{Volume: 0.5, LevelKey: 321}
	p.SetMemberGains(1, 2, map[ts.ClientID]audioengine.SpeakerGain{7: reconnectedGain})
	p.Detach()

	p.attachWithOwner(1, 2, tr1, tr1, nil)
	tr1.rxCh <- pkt(2, 1)
	if got := waitWrite(); got != reconnectedGain {
		t.Fatalf("expected same-gen next-session gain %+v, got %+v", reconnectedGain, got)
	}

	// Next generation's gains published before the old connection detaches must not be wiped.
	nextGain := audioengine.SpeakerGain{Volume: 0.75, LevelKey: 456}
	p.SetMemberGains(2, 1, map[ts.ClientID]audioengine.SpeakerGain{7: nextGain})
	p.Detach()

	tr2 := newFakeTransport(42)
	p.attachWithOwner(2, 1, tr2, tr2, nil)
	tr2.rxCh <- pkt(1, 2)
	if got := waitWrite(); got != nextGain {
		t.Fatalf("expected gen=2 gain %+v, got %+v", nextGain, got)
	}

	// Switching directly to a new connection reusing Session=1 must never inherit gen=2 gains.
	tr3 := newFakeTransport(42)
	p.attachWithOwner(3, 1, tr3, tr3, nil)
	tr3.rxCh <- pkt(1, 3)
	if got, want := waitWrite(), (audioengine.SpeakerGain{Volume: 1}); got != want {
		t.Fatalf("new connection inherited stale gain %+v, want %+v", got, want)
	}
	p.Detach()

	// Two Attach() owners reusing Session=1 must also stay isolated after Detach.
	tr4 := newFakeTransport(42)
	p.Attach(tr4)
	p.SetMemberGains(0, 1, map[ts.ClientID]audioengine.SpeakerGain{
		7: {Volume: 0, LevelKey: 789},
	})
	p.Detach()

	tr5 := newFakeTransport(42)
	p.Attach(tr5)
	tr5.rxCh <- pkt(1, 4)
	if got, want := waitWrite(), (audioengine.SpeakerGain{Volume: 1}); got != want {
		t.Fatalf("new Attach owner inherited stale gain %+v, want %+v", got, want)
	}
	p.Detach()
}
