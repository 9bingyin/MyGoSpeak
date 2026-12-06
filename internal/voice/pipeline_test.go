package voice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

type fakeAudioEngine struct {
	mu               sync.Mutex
	opusCh           chan []byte
	writtenOpus      map[uint64][][]byte
	inputMuted       bool
	outputMuted      bool
	noiseSuppression bool
	autoLeveling     bool
	targetLUFS       float64
	captureOpen      bool
	playbackOpen     bool
}

func newFakeAudioEngine() *fakeAudioEngine {
	return &fakeAudioEngine{
		opusCh:      make(chan []byte, 32),
		writtenOpus: make(map[uint64][][]byte),
	}
}

func (f *fakeAudioEngine) InputDevices() ([]audioengine.Device, error)  { return nil, nil }
func (f *fakeAudioEngine) OutputDevices() ([]audioengine.Device, error) { return nil, nil }
func (f *fakeAudioEngine) StartPlayback(string) error {
	f.mu.Lock()
	f.playbackOpen = true
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) StopPlayback() error {
	f.mu.Lock()
	f.playbackOpen = false
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) StartCapture(string) error {
	f.mu.Lock()
	f.captureOpen = true
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) StopCapture() error {
	f.mu.Lock()
	f.captureOpen = false
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetOutputMuted(m bool) error {
	f.mu.Lock()
	f.outputMuted = m
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetInputMuted(m bool) error {
	f.mu.Lock()
	f.inputMuted = m
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetNoiseSuppression(enabled bool) error {
	f.mu.Lock()
	f.noiseSuppression = enabled
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) SetAutoLeveling(enabled bool, targetLUFS float64) error {
	f.mu.Lock()
	f.autoLeveling = enabled
	f.targetLUFS = targetLUFS
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) WriteSpeakerOpus(id uint64, _ uint16, opusPacket []byte) error {
	f.mu.Lock()
	cp := make([]byte, len(opusPacket))
	copy(cp, opusPacket)
	f.writtenOpus[id] = append(f.writtenOpus[id], cp)
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) WriteSpeakerPCM(uint64, *native.Buffer, int) error { return nil }
func (f *fakeAudioEngine) RemoveSpeaker(id uint64) error {
	f.mu.Lock()
	delete(f.writtenOpus, id)
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) ReadCaptureOpus(ctx context.Context, buf *native.Buffer) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case pkt := <-f.opusCh:
		copy(buf.Bytes(), pkt)
		return len(pkt), nil
	}
}
func (f *fakeAudioEngine) ReadCapturePCM(ctx context.Context, _ *native.Buffer) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}
func (f *fakeAudioEngine) Stats() (audioengine.Stats, error) {
	return audioengine.Stats{}, nil
}

type fakeTransport struct {
	mu     sync.Mutex
	sent   [][]byte
	sentCh chan []byte
	selfID ts.ClientID
}

func (f *fakeTransport) ClientID() ts.ClientID { return f.selfID }

func (f *fakeTransport) NewVoiceReceiver(tsclient.VoiceReceiverOptions) (*tsclient.VoiceReceiver, error) {
	return nil, context.Canceled
}

func (f *fakeTransport) SendVoice(data []byte, _ ts.Codec, _ tsclient.VoiceOptions) error {
	var cp []byte
	if data != nil {
		cp = make([]byte, len(data))
		copy(cp, data)
	}
	f.mu.Lock()
	f.sent = append(f.sent, cp)
	f.mu.Unlock()
	select {
	case f.sentCh <- cp:
	default:
	}
	return nil
}

func TestPipelineForwardsOpusPacketsAndEndOfSpeechMarker(t *testing.T) {
	eng := newFakeAudioEngine()
	tr := &fakeTransport{selfID: 42, sentCh: make(chan []byte, 16)}

	p := NewPipeline(eng)
	p.Attach(tr)
	defer p.Detach()

	sampleOpus := []byte{0x78, 0x01, 0x02, 0x03, 0x04}
	eng.opusCh <- sampleOpus

	select {
	case pkt := <-tr.sentCh:
		if len(pkt) != len(sampleOpus) {
			t.Fatalf("expected %d-byte Opus packet, got %d", len(sampleOpus), len(pkt))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for forwarded voice packet")
	}

	// Empty packet from Rust signals end-of-speech and triggers TeamSpeak's empty frame.
	eng.opusCh <- nil

	select {
	case endPkt := <-tr.sentCh:
		if len(endPkt) != 0 {
			t.Fatalf("expected empty end-of-speech packet, got %d bytes", len(endPkt))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for end-of-speech packet")
	}
}

func TestPipelineApplySettingsUpdatesEngineDSP(t *testing.T) {
	eng := newFakeAudioEngine()
	p := NewPipeline(eng)

	next := storage.AudioSettings{
		NoiseSuppression: false,
		AutoLeveling:     true,
		TargetLUFS:       -16.0,
	}
	if err := p.ApplySettings(next); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}

	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.noiseSuppression {
		t.Fatalf("expected noiseSuppression=false")
	}
	if !eng.autoLeveling || eng.targetLUFS != -16.0 {
		t.Fatalf("unexpected leveling state: enabled=%v target=%.1f", eng.autoLeveling, eng.targetLUFS)
	}
}
