package voice

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/errutil"
	"mygospeak/internal/storage"
)

const (
	maxPTTHoldDuration  = 2 * time.Minute
	maxOpusFrameBytes   = tsclient.MaxVoiceFrameSize
	speakerExpiryWindow = 450 * time.Millisecond
	speakerPollInterval = 150 * time.Millisecond
	deviceRetryInterval = 2 * time.Second
)

// VoiceStream is the minimal receive interface implemented by *tsclient.VoiceReceiver.
type VoiceStream interface {
	Read(ctx context.Context, p *tsclient.VoicePacket) error
	Close() error
}

// Transport is the narrow subset of teamspeak-go's Client needed by Pipeline.
type Transport interface {
	ClientID() ts.ClientID
	OpenVoiceReceiver(opts tsclient.VoiceReceiverOptions) (VoiceStream, error)
	SendVoiceEncrypted(data []byte, codec ts.Codec) error
}

type clientTransport struct{ *tsclient.Client }

func (c clientTransport) OpenVoiceReceiver(opts tsclient.VoiceReceiverOptions) (VoiceStream, error) {
	return c.NewVoiceReceiver(opts)
}

type activeRun struct {
	gen         uint64
	session     uint64
	owner       any
	cancel      context.CancelFunc
	done        chan struct{}
	unsubscribe func()
	pttUntil    time.Time
}

// SpeakerLevelStore persists learned per-speaker loudness calibration.
type SpeakerLevelStore interface {
	LoadSpeakerLevels() ([]storage.SpeakerLevel, error)
	SaveSpeakerLevels([]storage.SpeakerLevel) error
}

// Pipeline bridges compressed TeamSpeak Opus packets with the Rust audioengine,
// keeping all PCM DSP, RNNoise VAD, libopus coding, and mixing inside Rust.
type Pipeline struct {
	engine      audioengine.Engine
	store       SpeakerLevelStore
	savedLevels []audioengine.SpeakerLevel

	micMuted     atomic.Bool
	speakerMuted atomic.Bool

	// opMu serializes Attach, Detach, ApplySettings, Start/StopAppAudio, and Close transitions.
	opMu                            sync.Mutex
	monitor                         *activeRun
	closed                          bool
	sendMu                          sync.Mutex
	streamOpusMu                    sync.Mutex
	streamOpusBuf                   *native.Buffer
	captureRunning, playbackRunning bool
	captureErrors, playbackErrors   uint64
	lastDecoderError                string
	// speakingPubMu serializes speaking callback invocations so updates never reorder.
	speakingPubMu sync.Mutex

	mu               sync.Mutex
	transmission     string
	settings         storage.AudioConfig
	run              *activeRun
	onSpeaking       func(map[ts.ClientID]bool)
	onNotice         func(uint64, uint64, string)
	detectMuted      atomic.Bool
	onError          func(error)
	onAppAudioChange func(string)
	gainGen          uint64
	gainSession      uint64
	memberGains      map[ts.ClientID]audioengine.SpeakerGain
	speakingLastAt   map[ts.ClientID]time.Time
	publishedActive  map[ts.ClientID]bool
	selfSpeaking     bool
	selfID           ts.ClientID
	appAudioID       string
}

// NewPipeline creates a voice Pipeline backed by a non-nil audioengine.Engine.
func NewPipeline(engine audioengine.Engine, store SpeakerLevelStore) *Pipeline {
	if engine == nil {
		panic("voice.NewPipeline requires a non-nil audioengine.Engine")
	}
	p := &Pipeline{
		engine:          engine,
		store:           store,
		settings:        storage.DefaultAudioConfig(),
		transmission:    storage.TransmitVAD,
		speakingLastAt:  make(map[ts.ClientID]time.Time),
		publishedActive: make(map[ts.ClientID]bool),
	}
	if store != nil {
		levels, err := store.LoadSpeakerLevels()
		if err == nil && len(levels) > 0 {
			nativeLevels := make([]audioengine.SpeakerLevel, len(levels))
			for i, level := range levels {
				nativeLevels[i] = audioengine.SpeakerLevel(level)
			}
			err = engine.RestoreSpeakerLevels(nativeLevels)
			if err == nil {
				p.savedLevels = nativeLevels
			}
		}
		if err != nil {
			log.Printf("load speaker levels: %v", err)
			p.store = nil
		}
	}
	return p
}

// Close detaches any active voice session and closes the underlying native audio engine.
func (p *Pipeline) Close() error {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.closed = true
	return errutil.Join(p.detachLocked(nil), p.engine.Close())
}

// SetCallbacks registers optional notifications for active speaker changes and errors.
func (p *Pipeline) SetCallbacks(
	onSpeaking func(map[ts.ClientID]bool),
	onError func(error),
) {
	p.mu.Lock()
	p.onSpeaking = onSpeaking
	p.onError = onError
	p.mu.Unlock()
}

func (p *Pipeline) SetDiagnostics(enabled bool) error { return p.engine.SetDiagnostics(enabled) }

// Stats returns a snapshot of real-time stream, ring, jitter, FEC, and PLC counters.
func (p *Pipeline) Stats() (audioengine.Stats, error) {
	return p.engine.Stats()
}

func (p *Pipeline) SetVoiceNotifications(detectMuted bool, fn func(uint64, uint64, string)) {
	p.mu.Lock()
	p.onNotice = fn
	p.mu.Unlock()
	p.detectMuted.Store(detectMuted)
}

func (p *Pipeline) voiceNotification(gen, session uint64, kind string) {
	p.mu.Lock()
	fn := p.onNotice
	p.mu.Unlock()
	if fn != nil {
		fn(gen, session, kind)
	}
}

// SetTransmission resets any held key without changing the server mute state.
func (p *Pipeline) SetTransmission(mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.transmission = mode
	if p.run != nil {
		p.run.pttUntil = time.Time{}
	}
}

func (p *Pipeline) SetPTT(down bool, tail time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.transmission != storage.TransmitPTT || p.run == nil {
		return
	}
	now := time.Now()
	if down && !p.micMuted.Load() {
		p.run.pttUntil = now.Add(maxPTTHoldDuration)
	} else if end := now.Add(tail); end.Before(p.run.pttUntil) {
		p.run.pttUntil = end
	}
}

func (p *Pipeline) micGate() audioengine.MicGate {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.transmission {
	case storage.TransmitPTT:
		if p.run == nil || !time.Now().Before(p.run.pttUntil) {
			return audioengine.MicClosed
		}
		return audioengine.MicOpen
	case storage.TransmitContinuous:
		return audioengine.MicOpen
	case storage.TransmitVAD:
		return audioengine.MicVAD
	default:
		return audioengine.MicClosed
	}
}

// SetMicrophoneMuted updates capture mute state immediately in Go and Rust.
func (p *Pipeline) SetMicrophoneMuted(muted bool) {
	p.sendMu.Lock()
	p.micMuted.Store(muted)
	if muted {
		p.SetPTT(false, 0)
	}
	err := p.engine.SetInputMuted(muted)
	p.sendMu.Unlock()
	p.emitError(err)
}

// SetSpeakerMuted updates playback mute state immediately in Go and Rust.
func (p *Pipeline) SetSpeakerMuted(muted bool) {
	p.sendMu.Lock()
	p.speakerMuted.Store(muted)
	err := p.engine.SetOutputMuted(muted)
	p.sendMu.Unlock()
	p.emitError(err)
}

// AttachClient implements teamspeak.VoiceController for a live teamspeak-go client.
func (p *Pipeline) AttachClient(gen, session uint64, cli *tsclient.Client, speechLoss func(context.Context) (*float64, error)) {
	if cli == nil {
		p.Detach()
		return
	}
	p.attachWithOwner(gen, session, cli, clientTransport{cli}, speechLoss)
}

// DetachClient implements teamspeak.VoiceController. It detaches only if cli is still active (or cli == nil).
func (p *Pipeline) DetachClient(cli *tsclient.Client) {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	if cli == nil {
		p.emitError(p.detachLocked(nil))
		return
	}
	p.emitError(p.detachLocked(cli))
}

// Attach starts real-time voice playback and capture loops for a connected transport.
func (p *Pipeline) Attach(transport Transport) {
	if transport == nil {
		p.Detach()
		return
	}
	p.attachWithOwner(0, 0, transport, transport, nil)
}

func (p *Pipeline) attachWithOwner(gen, session uint64, owner any, transport Transport, speechLoss func(context.Context) (*float64, error)) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.emitError(p.detachLocked(nil))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	run := &activeRun{
		gen:     gen,
		session: session,
		owner:   owner,
		cancel:  cancel,
		done:    done,
	}

	p.mu.Lock()
	p.run = run
	p.selfID = transport.ClientID()
	p.selfSpeaking = false
	clear(p.speakingLastAt)
	clear(p.publishedActive)
	settings := p.settings
	p.mu.Unlock()

	p.sendMu.Lock()
	muteErr := errutil.Join(p.engine.SetInputMuted(p.micMuted.Load()), p.engine.SetOutputMuted(p.speakerMuted.Load()))
	p.sendMu.Unlock()
	p.emitError(muteErr)
	p.emitError(p.applyDSP(&settings, settings, true))
	// OPUS_RESET_STATE preserves settings, including the previous session's loss estimate.
	resetErr := p.engine.SetVoicePacketLoss(0)
	p.emitError(resetErr)
	var wg sync.WaitGroup
	var sent atomic.Bool
	if speechLoss != nil {
		wg.Go(func() { p.runVoiceLoss(ctx, &sent, speechLoss, resetErr != nil) })
	}
	if cli, ok := owner.(*tsclient.Client); ok {
		run.unsubscribe = cli.OnClientLeave(func(ev tsclient.ClientLeaveEvent) {
			p.opMu.Lock()
			defer p.opMu.Unlock()
			if p.run == run {
				p.mu.Lock()
				if p.matchesGainRunLocked(run) {
					delete(p.memberGains, ev.ClientID)
				}
				p.mu.Unlock()
				p.emitError(p.engine.RemoveSpeaker(speakerTrackKey(ev.ClientID, false)))
				p.emitError(p.engine.RemoveSpeaker(speakerTrackKey(ev.ClientID, true)))
				p.markRemoteStopped(ev.ClientID)
			}
		})
	}

	stats, err := p.engine.Stats()
	p.emitError(err)
	p.lastDecoderError = stats.LastDecoderError
	p.captureErrors, p.playbackErrors = stats.CaptureStreamErrors, stats.PlaybackStreamErrors
	p.captureRunning, p.playbackRunning = false, false
	p.startMissingDevicesLocked(settings, true)
	wg.Go(func() { p.runPlayback(ctx, gen, transport) })
	wg.Go(func() { p.runCapture(ctx, transport, &sent) })
	wg.Go(func() { p.runSpeakerExpiry(ctx, gen, session) })
	go func() {
		wg.Wait()
		close(done)
	}()
}

// Detach stops active voice loops and closes OS audio streams cleanly.
func (p *Pipeline) Detach() {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.emitError(p.detachLocked(nil))
}

func (p *Pipeline) detachLocked(expectedOwner any) error {
	run := p.run
	if expectedOwner != nil && (run == nil || run.owner != expectedOwner) {
		return nil
	}
	err := p.stopMonitorLocked()
	if run == nil {
		return err
	}
	p.mu.Lock()
	p.run = nil
	if p.matchesGainRunLocked(run) {
		p.memberGains = nil
	}
	p.mu.Unlock()

	if run.unsubscribe != nil {
		run.unsubscribe()
	}
	run.cancel()
	<-run.done

	err = errutil.Join(err, p.engine.StopAppAudio(), p.stopDevicesLocked(), p.saveSpeakerLevels())

	p.mu.Lock()
	hadApp := p.appAudioID != ""
	p.appAudioID = ""
	appCb := p.onAppAudioChange
	p.selfSpeaking = false
	clear(p.speakingLastAt)
	changed := len(p.publishedActive) > 0
	clear(p.publishedActive)
	cb := p.onSpeaking
	p.mu.Unlock()

	if hadApp && appCb != nil {
		appCb("")
	}
	if changed && cb != nil {
		p.speakingPubMu.Lock()
		cb(nil)
		p.speakingPubMu.Unlock()
	}
	return err
}

func (p *Pipeline) matchesGainRunLocked(run *activeRun) bool {
	return p.gainGen == run.gen && (run.session == 0 || p.gainSession == run.session)
}

func (p *Pipeline) emitError(err error) {
	err = errutil.Without(err, context.Canceled)
	if err == nil {
		return
	}
	p.mu.Lock()
	cb := p.onError
	p.mu.Unlock()
	if cb != nil {
		cb(err)
	}
}
