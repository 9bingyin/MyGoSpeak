package voice

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/pion/opus"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

const (
	defaultVoiceBitrate  = 48000
	defaultVADThreshold  = -42.0 // dBFS
	vadHangoverFrames    = 15    // 15 * 20ms = 300ms tail
	speakerExpiryWindow  = 450 * time.Millisecond
	maxDecodedFrameCount = 5760 // max 120ms Opus frame at 48kHz
)

// Transport is the narrow subset of teamspeak-go's Client needed by Pipeline.
type Transport interface {
	ClientID() ts.ClientID
	NewVoiceReceiver(opts tsclient.VoiceReceiverOptions) (*tsclient.VoiceReceiver, error)
	SendVoice(data []byte, codec ts.Codec, opts tsclient.VoiceOptions) error
}

// Pipeline bridges teamspeak-go voice packets, pion/opus codec, and the Rust audioengine.
type Pipeline struct {
	engine audioengine.Engine

	micMuted     atomic.Bool
	speakerMuted atomic.Bool

	mu              sync.Mutex
	settings        storage.AudioSettings
	activeTransport Transport
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	onSpeaking      func(map[ts.ClientID]bool)
	onError         func(error)
	speakingLastAt  map[ts.ClientID]time.Time
	publishedActive map[ts.ClientID]bool
	selfSpeaking    bool
	selfID          ts.ClientID
}

// NewPipeline creates a voice Pipeline backed by engine.
func NewPipeline(engine audioengine.Engine) *Pipeline {
	p := &Pipeline{
		engine:          engine,
		settings:        storage.DefaultAudioSettings(),
		speakingLastAt:  make(map[ts.ClientID]time.Time),
		publishedActive: make(map[ts.ClientID]bool),
	}
	if engine != nil {
		_ = engine.SetNoiseSuppression(p.settings.NoiseSuppression)
		_ = engine.SetAutoLeveling(p.settings.AutoLeveling, p.settings.TargetLUFS)
	}
	return p
}

// Settings returns the currently configured audio settings.
func (p *Pipeline) Settings() storage.AudioSettings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// ApplySettings updates DSP flags immediately and switches audio devices if active.
func (p *Pipeline) ApplySettings(next storage.AudioSettings) error {
	if next.TargetLUFS == 0 {
		next.TargetLUFS = storage.DefaultTargetLUFS
	}

	p.mu.Lock()
	prev := p.settings
	p.settings = next
	attached := p.activeTransport != nil
	p.mu.Unlock()

	if p.engine == nil {
		return nil
	}

	if err := p.engine.SetNoiseSuppression(next.NoiseSuppression); err != nil {
		return fmt.Errorf("set noise suppression: %w", err)
	}
	if err := p.engine.SetAutoLeveling(next.AutoLeveling, next.TargetLUFS); err != nil {
		return fmt.Errorf("set auto leveling: %w", err)
	}

	if attached {
		if next.InputDeviceID != prev.InputDeviceID {
			if err := p.engine.StartCapture(next.InputDeviceID); err != nil {
				return fmt.Errorf("switch input device: %w", err)
			}
		}
		if next.OutputDeviceID != prev.OutputDeviceID {
			if err := p.engine.StartPlayback(next.OutputDeviceID); err != nil {
				return fmt.Errorf("switch output device: %w", err)
			}
		}
	}
	return nil
}

// SetCallbacks registers optional notifications for active speaker changes and audio errors.
func (p *Pipeline) SetCallbacks(onSpeaking func(map[ts.ClientID]bool), onError func(error)) {
	p.mu.Lock()
	p.onSpeaking = onSpeaking
	p.onError = onError
	p.mu.Unlock()
}

// InputDevices lists available microphone devices from the native audio engine.
func (p *Pipeline) InputDevices() ([]audioengine.Device, error) {
	if p.engine == nil {
		return nil, errors.New("audio engine unavailable")
	}
	return p.engine.InputDevices()
}

// OutputDevices lists available playback devices from the native audio engine.
func (p *Pipeline) OutputDevices() ([]audioengine.Device, error) {
	if p.engine == nil {
		return nil, errors.New("audio engine unavailable")
	}
	return p.engine.OutputDevices()
}

// SetMicrophoneMuted updates capture mute state immediately in Go and Rust.
func (p *Pipeline) SetMicrophoneMuted(muted bool) {
	p.micMuted.Store(muted)
	if p.engine != nil {
		_ = p.engine.SetInputMuted(muted)
	}
}

// SetSpeakerMuted updates playback mute state immediately in Go and Rust.
func (p *Pipeline) SetSpeakerMuted(muted bool) {
	p.speakerMuted.Store(muted)
	if p.engine != nil {
		_ = p.engine.SetOutputMuted(muted)
	}
}

// AttachClient implements teamspeak.VoiceController for a live teamspeak-go client.
func (p *Pipeline) AttachClient(cli *tsclient.Client) {
	if cli == nil {
		p.Detach()
		return
	}
	p.Attach(cli)
}

// DetachClient implements teamspeak.VoiceController.
func (p *Pipeline) DetachClient() {
	p.Detach()
}

// Attach starts real-time voice playback and capture loops for a connected client.
func (p *Pipeline) Attach(transport Transport) {
	p.Detach()
	if p.engine == nil || transport == nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())

	p.mu.Lock()
	p.cancel = cancel
	p.activeTransport = transport
	p.selfID = transport.ClientID()
	p.selfSpeaking = false
	clear(p.speakingLastAt)
	clear(p.publishedActive)
	settings := p.settings
	p.mu.Unlock()

	_ = p.engine.SetInputMuted(p.micMuted.Load())
	_ = p.engine.SetOutputMuted(p.speakerMuted.Load())
	_ = p.engine.SetNoiseSuppression(settings.NoiseSuppression)
	_ = p.engine.SetAutoLeveling(settings.AutoLeveling, settings.TargetLUFS)

	p.wg.Add(3)
	go func() {
		defer p.wg.Done()
		p.runPlayback(ctx, transport, settings.OutputDeviceID)
	}()
	go func() {
		defer p.wg.Done()
		p.runCapture(ctx, transport, settings.InputDeviceID)
	}()
	go func() {
		defer p.wg.Done()
		p.runSpeakerExpiry(ctx)
	}()
}

// Detach stops active voice loops and closes OS audio streams cleanly.
func (p *Pipeline) Detach() {
	p.mu.Lock()
	cancel := p.cancel
	p.cancel = nil
	p.activeTransport = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
		p.wg.Wait()
	}

	if p.engine != nil {
		_ = p.engine.StopCapture()
		_ = p.engine.StopPlayback()
	}

	p.mu.Lock()
	p.selfSpeaking = false
	clear(p.speakingLastAt)
	changed := len(p.publishedActive) > 0
	clear(p.publishedActive)
	cb := p.onSpeaking
	p.mu.Unlock()

	if changed && cb != nil {
		cb(nil)
	}
}

func (p *Pipeline) emitError(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	p.mu.Lock()
	cb := p.onError
	p.mu.Unlock()
	if cb != nil {
		cb(err)
	}
}

func (p *Pipeline) runPlayback(ctx context.Context, transport Transport, outputDeviceID string) {
	rx, err := transport.NewVoiceReceiver(tsclient.VoiceReceiverOptions{})
	if err != nil {
		p.emitError(fmt.Errorf("open voice receiver: %w", err))
		return
	}
	defer rx.Close()

	if err := p.engine.StartPlayback(outputDeviceID); err != nil {
		p.emitError(fmt.Errorf("start audio playback: %w", err))
		return
	}
	defer func() {
		_ = p.engine.StopPlayback()
	}()

	decoders := make(map[ts.ClientID]*opus.Decoder)
	pcmOut := make([]float32, maxDecodedFrameCount)
	var pcmBytes []byte
	var pkt tsclient.VoicePacket

	for {
		if err := rx.Read(ctx, &pkt); err != nil {
			return
		}

		if len(pkt.Data) == 0 {
			p.markRemoteStopped(pkt.ClientID)
			continue
		}
		if pkt.Codec != ts.CodecOpusVoice && pkt.Codec != ts.CodecOpusMusic {
			continue
		}

		dec, ok := decoders[pkt.ClientID]
		if !ok {
			d, err := opus.NewDecoderWithOutput(audioengine.SampleRate, 1)
			if err != nil {
				p.emitError(fmt.Errorf("init opus decoder: %w", err))
				continue
			}
			dec = &d
			decoders[pkt.ClientID] = dec
		}

		n, err := dec.DecodeToFloat32(pkt.Data, pcmOut)
		if err != nil || n <= 0 {
			continue
		}

		p.markRemoteSpeaking(pkt.ClientID)
		if p.speakerMuted.Load() {
			continue
		}

		pcmBytes = float32SliceToLEBytes(pcmOut[:n], pcmBytes)
		_ = p.engine.WriteSpeakerFrame(uint64(pkt.ClientID), pcmBytes)
	}
}

func (p *Pipeline) runCapture(ctx context.Context, transport Transport, inputDeviceID string) {
	if err := p.engine.StartCapture(inputDeviceID); err != nil {
		p.emitError(fmt.Errorf("start microphone capture: %w", err))
		return
	}
	defer func() {
		_ = p.engine.StopCapture()
	}()

	enc, err := opus.NewEncoder(
		opus.WithSampleRate(audioengine.SampleRate),
		opus.WithChannels(1),
		opus.WithApplication(opus.ApplicationVoIP),
		opus.WithBitrate(defaultVoiceBitrate),
		opus.WithConstrainedVBR(true),
	)
	if err != nil {
		p.emitError(fmt.Errorf("init opus encoder: %w", err))
		return
	}

	sharedBuf := native.NewBuffer(audioengine.FrameBytes)

	pcm := make([]float32, audioengine.FrameSamples)
	encoded := make([]byte, tsclient.MaxVoiceFrameSize)

	var speaking bool
	var hangover int

	stopSpeech := func() {
		if !speaking {
			return
		}
		speaking = false
		hangover = 0
		p.setSelfSpeaking(false)
		_ = transport.SendVoice(nil, ts.CodecOpusVoice, tsclient.VoiceOptions{})
	}
	defer stopSpeech()

	for {
		nBytes, err := p.engine.ReadCaptureFrame(ctx, sharedBuf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			p.emitError(fmt.Errorf("read microphone frame: %w", err))
			return
		}
		if nBytes < audioengine.FrameBytes {
			continue
		}

		if p.micMuted.Load() {
			stopSpeech()
			continue
		}

		pcm = leBytesToFloat32Slice(sharedBuf.Bytes()[:audioengine.FrameBytes], pcm)
		level := rmsDBFS(pcm)
		if level >= defaultVADThreshold {
			hangover = vadHangoverFrames
		} else if hangover > 0 {
			hangover--
		}

		if hangover == 0 {
			stopSpeech()
			continue
		}

		if !speaking {
			speaking = true
			p.setSelfSpeaking(true)
		}

		n, err := enc.EncodeFloat32(pcm, encoded)
		if err != nil || n <= 0 || n > tsclient.MaxVoiceFrameSize {
			continue
		}
		if err := transport.SendVoice(encoded[:n], ts.CodecOpusVoice, tsclient.VoiceOptions{}); err != nil {
			if errors.Is(err, ts.ErrNotConnected) {
				stopSpeech()
			}
		}
	}
}

func (p *Pipeline) runSpeakerExpiry(ctx context.Context) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			p.pruneExpiredSpeakers(now)
		}
	}
}

func (p *Pipeline) markRemoteSpeaking(id ts.ClientID) {
	p.mu.Lock()
	p.speakingLastAt[id] = time.Now()
	p.publishSpeakingLocked()
	p.mu.Unlock()
}

func (p *Pipeline) markRemoteStopped(id ts.ClientID) {
	p.mu.Lock()
	delete(p.speakingLastAt, id)
	p.publishSpeakingLocked()
	p.mu.Unlock()
}

func (p *Pipeline) setSelfSpeaking(speaking bool) {
	p.mu.Lock()
	if p.selfSpeaking == speaking {
		p.mu.Unlock()
		return
	}
	p.selfSpeaking = speaking
	p.publishSpeakingLocked()
	p.mu.Unlock()
}

func (p *Pipeline) pruneExpiredSpeakers(now time.Time) {
	p.mu.Lock()
	for id, last := range p.speakingLastAt {
		if now.Sub(last) > speakerExpiryWindow {
			delete(p.speakingLastAt, id)
		}
	}
	p.publishSpeakingLocked()
	p.mu.Unlock()
}

func (p *Pipeline) publishSpeakingLocked() {
	next := make(map[ts.ClientID]bool, len(p.speakingLastAt)+1)
	for id := range p.speakingLastAt {
		next[id] = true
	}
	if p.selfSpeaking && p.selfID != 0 {
		next[p.selfID] = true
	}
	if maps.Equal(next, p.publishedActive) {
		return
	}
	p.publishedActive = next
	cb := p.onSpeaking
	if cb == nil {
		return
	}
	snapshot := maps.Clone(next)
	go cb(snapshot)
}
