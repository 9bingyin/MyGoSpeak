package voice

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/pion/opus"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

func TestOpusFloat32RoundTripWithinMaxVoiceFrame(t *testing.T) {
	enc, err := opus.NewEncoder(
		opus.WithSampleRate(audioengine.SampleRate),
		opus.WithChannels(1),
		opus.WithApplication(opus.ApplicationVoIP),
		opus.WithBitrate(defaultVoiceBitrate),
		opus.WithConstrainedVBR(true),
	)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}

	dec, err := opus.NewDecoderWithOutput(audioengine.SampleRate, 1)
	if err != nil {
		t.Fatalf("NewDecoderWithOutput: %v", err)
	}

	in := make([]float32, audioengine.FrameSamples)
	for i := range in {
		in[i] = 0.4 * float32(math.Sin(2*math.Pi*440*float64(i)/audioengine.SampleRate))
	}

	packet := make([]byte, tsclient.MaxVoiceFrameSize)
	n, err := enc.EncodeFloat32(in, packet)
	if err != nil {
		t.Fatalf("EncodeFloat32: %v", err)
	}
	if n <= 0 || n > tsclient.MaxVoiceFrameSize {
		t.Fatalf("encoded size %d out of range (1..%d)", n, tsclient.MaxVoiceFrameSize)
	}

	out := make([]float32, maxDecodedFrameCount)
	decoded, err := dec.DecodeToFloat32(packet[:n], out)
	if err != nil {
		t.Fatalf("DecodeToFloat32: %v", err)
	}
	if decoded != audioengine.FrameSamples {
		t.Fatalf("decoded %d samples, want %d", decoded, audioengine.FrameSamples)
	}
	if rmsDBFS(out[:decoded]) < -30 {
		t.Fatalf("expected audible decoded tone, got %.2f dBFS", rmsDBFS(out[:decoded]))
	}
}

type fakeAudioEngine struct {
	mu               sync.Mutex
	captureCh        chan []float32
	written          map[uint64][][]byte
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
		captureCh: make(chan []float32, 32),
		written:   make(map[uint64][][]byte),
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
func (f *fakeAudioEngine) WriteSpeakerFrame(id uint64, pcm []byte) error {
	f.mu.Lock()
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	f.written[id] = append(f.written[id], cp)
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) RemoveSpeaker(id uint64) error {
	f.mu.Lock()
	delete(f.written, id)
	f.mu.Unlock()
	return nil
}
func (f *fakeAudioEngine) ReadCaptureFrame(ctx context.Context, buf *native.Buffer) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case frame := <-f.captureCh:
		encoded := float32SliceToLEBytes(frame, nil)
		copy(buf.Bytes(), encoded)
		return len(encoded), nil
	}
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

func TestPipelineCaptureEncodesSpeechAndSendsEndFrameOnMute(t *testing.T) {
	eng := newFakeAudioEngine()
	tr := &fakeTransport{selfID: 42, sentCh: make(chan []byte, 16)}

	p := NewPipeline(eng)
	p.Attach(tr)
	defer p.Detach()

	tone := make([]float32, audioengine.FrameSamples)
	for i := range tone {
		tone[i] = 0.5 * float32(math.Sin(2*math.Pi*440*float64(i)/audioengine.SampleRate))
	}
	eng.captureCh <- tone

	select {
	case pkt := <-tr.sentCh:
		if len(pkt) == 0 {
			t.Fatalf("expected non-empty Opus packet for audible frame")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for encoded voice packet")
	}

	// Muting should trigger an empty end-of-speech marker on the next frame.
	p.SetMicrophoneMuted(true)
	eng.captureCh <- tone

	select {
	case endPkt := <-tr.sentCh:
		if len(endPkt) != 0 {
			t.Fatalf("expected empty end-of-speech packet after mute, got %d bytes", len(endPkt))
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
