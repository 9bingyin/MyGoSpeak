package voice

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

const (
	speakerExpiryWindow   = 450 * time.Millisecond
	speakerPollInterval   = 150 * time.Millisecond
	defaultAppAudioVolume = 0.5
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
	SendVoice(data []byte, codec ts.Codec, opts tsclient.VoiceOptions) error
}

type clientTransport struct {
	cli *tsclient.Client
}

func (c clientTransport) ClientID() ts.ClientID {
	return c.cli.ClientID()
}

func (c clientTransport) OpenVoiceReceiver(opts tsclient.VoiceReceiverOptions) (VoiceStream, error) {
	return c.cli.NewVoiceReceiver(opts)
}

func (c clientTransport) SendVoice(data []byte, codec ts.Codec, opts tsclient.VoiceOptions) error {
	return c.cli.SendVoice(data, codec, opts)
}

type activeRun struct {
	owner  any
	cancel context.CancelFunc
	done   chan struct{}
}

// Pipeline bridges compressed TeamSpeak Opus packets with the Rust audioengine,
// keeping all PCM DSP, RNNoise VAD, libopus coding, and mixing inside Rust.
type Pipeline struct {
	engine audioengine.Engine

	micMuted     atomic.Bool
	speakerMuted atomic.Bool

	// opMu serializes Attach, Detach, ApplySettings, Start/StopAppAudio, and Close transitions.
	opMu sync.Mutex
	// volMu serializes app audio volume updates without blocking behind device open/close.
	volMu sync.Mutex
	// speakingPubMu serializes speaking callback invocations so updates never reorder.
	speakingPubMu sync.Mutex

	mu               sync.Mutex
	settings         storage.AudioSettings
	run              *activeRun
	onSpeaking       func(map[ts.ClientID]bool, map[ts.ClientID]audioengine.SpeakerLevel)
	onError          func(error)
	onAppAudioChange func(string)
	speakingLastAt   map[ts.ClientID]time.Time
	publishedActive  map[ts.ClientID]bool
	publishedLevels  map[ts.ClientID]audioengine.SpeakerLevel
	selfSpeaking     bool
	selfID           ts.ClientID
	appAudioID       string
	appAudioVolume   float64
}

// NewPipeline creates a voice Pipeline backed by a non-nil audioengine.Engine.
func NewPipeline(engine audioengine.Engine) *Pipeline {
	if engine == nil {
		panic("voice.NewPipeline requires a non-nil audioengine.Engine")
	}
	p := &Pipeline{
		engine:          engine,
		settings:        storage.DefaultAudioSettings(),
		speakingLastAt:  make(map[ts.ClientID]time.Time),
		publishedActive: make(map[ts.ClientID]bool),
		publishedLevels: make(map[ts.ClientID]audioengine.SpeakerLevel),
		appAudioVolume:  defaultAppAudioVolume,
	}
	return p
}

// Close detaches any active voice session and closes the underlying native audio engine.
func (p *Pipeline) Close() error {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.detachLocked(nil)
	return p.engine.Close()
}

// Settings returns the currently applied audio settings.
func (p *Pipeline) Settings() storage.AudioSettings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// ApplySettings restores earlier changes if a later device or DSP update fails.
func (p *Pipeline) ApplySettings(next storage.AudioSettings) error {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	prev := p.settings
	attached := p.run != nil
	p.mu.Unlock()

	if math.IsNaN(next.InputVolume) || math.IsInf(next.InputVolume, 0) {
		next.InputVolume = 1.0
	}
	if math.IsNaN(next.OutputVolume) || math.IsInf(next.OutputVolume, 0) {
		next.OutputVolume = 1.0
	}
	next.InputVolume = max(0.0, min(2.0, next.InputVolume))
	next.OutputVolume = max(0.0, min(2.0, next.OutputVolume))

	applied := prev
	switchDevice := func(id *string, target string, start func(string) error) error {
		if !attached {
			*id = target
		}
		if *id == target {
			return nil
		}
		return setAudioValue(id, target, start)
	}
	err := switchDevice(&applied.InputDeviceID, next.InputDeviceID, p.engine.StartCapture)
	if err == nil {
		err = switchDevice(&applied.OutputDeviceID, next.OutputDeviceID, p.engine.StartPlayback)
	}
	if err == nil {
		if err = p.applyDSP(&applied, next); err != nil {
			err = errors.Join(err, p.applyDSP(&applied, prev))
		}
	}
	if err != nil {
		err = errors.Join(err,
			switchDevice(&applied.InputDeviceID, prev.InputDeviceID, p.engine.StartCapture),
			switchDevice(&applied.OutputDeviceID, prev.OutputDeviceID, p.engine.StartPlayback),
		)
	}
	p.mu.Lock()
	p.settings = applied
	p.mu.Unlock()
	return err
}

// Keep the reported settings in sync with the engine even if a rollback fails.
func setAudioValue[T any](current *T, value T, set func(T) error) error {
	if err := set(value); err != nil {
		return err
	}
	*current = value
	return nil
}

func (p *Pipeline) applyDSP(current *storage.AudioSettings, next storage.AudioSettings) error {
	return errors.Join(
		setAudioValue(&current.NoiseSuppression, next.NoiseSuppression, p.engine.SetNoiseSuppression),
		setAudioValue(&current.EchoCancellation, next.EchoCancellation, p.engine.SetEchoCancellation),
		setAudioValue(&current.AutoLeveling, next.AutoLeveling, p.engine.SetAutoLeveling),
		setAudioValue(&current.InputVolume, next.InputVolume, p.engine.SetInputVolume),
		setAudioValue(&current.OutputVolume, next.OutputVolume, p.engine.SetOutputVolume),
	)
}

// SetCallbacks registers optional notifications for active speaker changes, per-speaker audio levels, and errors.
func (p *Pipeline) SetCallbacks(
	onSpeaking func(map[ts.ClientID]bool, map[ts.ClientID]audioengine.SpeakerLevel),
	onError func(error),
) {
	p.mu.Lock()
	p.onSpeaking = onSpeaking
	p.onError = onError
	p.mu.Unlock()
}

// InputDevices lists addressable microphone devices from the native audio engine.
func (p *Pipeline) InputDevices() ([]audioengine.Device, error) {
	return p.engine.InputDevices()
}

// OutputDevices lists addressable playback devices from the native audio engine.
func (p *Pipeline) OutputDevices() ([]audioengine.Device, error) {
	return p.engine.OutputDevices()
}

// Stats returns a snapshot of real-time stream, ring, jitter, FEC, and PLC counters.
func (p *Pipeline) Stats() (audioengine.Stats, error) {
	return p.engine.Stats()
}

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
		if active, stateErr := p.engine.AppAudioActive(); stateErr == nil && !active {
			p.mu.Lock()
			p.appAudioID = ""
			p.mu.Unlock()
		}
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
		return errors.New("invalid app audio volume")
	}
	volume = max(0.0, min(1.0, volume))

	p.volMu.Lock()
	defer p.volMu.Unlock()
	if err := p.engine.SetAppAudioVolume(volume); err != nil {
		return err
	}
	p.mu.Lock()
	p.appAudioVolume = volume
	p.mu.Unlock()
	return nil
}

// AppAudioState returns the currently shared application ID (empty if stopped) and mix volume.
func (p *Pipeline) AppAudioState() (string, float64) {
	p.mu.Lock()
	id := p.appAudioID
	vol := p.appAudioVolume
	p.mu.Unlock()

	if id != "" {
		if active, err := p.engine.AppAudioActive(); err == nil && !active {
			p.mu.Lock()
			if p.appAudioID == id {
				p.appAudioID = ""
			}
			id = p.appAudioID
			vol = p.appAudioVolume
			p.mu.Unlock()
		}
	}
	return id, vol
}

// SetMicrophoneMuted updates capture mute state immediately in Go and Rust.
func (p *Pipeline) SetMicrophoneMuted(muted bool) {
	p.micMuted.Store(muted)
	if err := p.engine.SetInputMuted(muted); err != nil {
		p.emitError(err)
	}
}

// SetSpeakerMuted updates playback mute state immediately in Go and Rust.
func (p *Pipeline) SetSpeakerMuted(muted bool) {
	p.speakerMuted.Store(muted)
	if err := p.engine.SetOutputMuted(muted); err != nil {
		p.emitError(err)
	}
}

// AttachClient implements teamspeak.VoiceController for a live teamspeak-go client.
func (p *Pipeline) AttachClient(cli *tsclient.Client) {
	if cli == nil {
		p.Detach()
		return
	}
	p.attachWithOwner(cli, clientTransport{cli: cli})
}

// DetachClient implements teamspeak.VoiceController. It detaches only if cli is still active (or cli == nil).
func (p *Pipeline) DetachClient(cli *tsclient.Client) {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	if cli == nil {
		p.detachLocked(nil)
		return
	}
	p.detachLocked(cli)
}

// Attach starts real-time voice playback and capture loops for a connected transport.
func (p *Pipeline) Attach(transport Transport) {
	if transport == nil {
		p.Detach()
		return
	}
	p.attachWithOwner(transport, transport)
}

func (p *Pipeline) attachWithOwner(owner any, transport Transport) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.detachLocked(nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	run := &activeRun{
		owner:  owner,
		cancel: cancel,
		done:   done,
	}

	p.mu.Lock()
	p.run = run
	p.selfID = transport.ClientID()
	p.selfSpeaking = false
	clear(p.speakingLastAt)
	clear(p.publishedActive)
	clear(p.publishedLevels)
	settings := p.settings
	p.mu.Unlock()

	if err := p.engine.SetInputMuted(p.micMuted.Load()); err != nil {
		p.emitError(err)
	}
	if err := p.engine.SetOutputMuted(p.speakerMuted.Load()); err != nil {
		p.emitError(err)
	}
	p.emitError(p.applyDSP(&settings, settings))
	p.volMu.Lock()
	p.mu.Lock()
	appVol := p.appAudioVolume
	p.mu.Unlock()
	if err := p.engine.SetAppAudioVolume(appVol); err != nil {
		p.emitError(err)
	}
	p.volMu.Unlock()

	var wg sync.WaitGroup
	p.emitError(p.engine.StartPlayback(settings.OutputDeviceID))
	p.emitError(p.engine.StartCapture(settings.InputDeviceID))
	wg.Go(func() { p.runPlayback(ctx, transport) })
	wg.Go(func() { p.runCapture(ctx, transport) })
	wg.Go(func() { p.runSpeakerExpiry(ctx) })
	go func() {
		wg.Wait()
		close(done)
	}()
}

// Detach stops active voice loops and closes OS audio streams cleanly.
func (p *Pipeline) Detach() {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.detachLocked(nil)
}

func (p *Pipeline) detachLocked(expectedOwner any) {
	p.mu.Lock()
	run := p.run
	if run == nil || (expectedOwner != nil && run.owner != expectedOwner) {
		p.mu.Unlock()
		return
	}
	p.run = nil
	p.mu.Unlock()

	run.cancel()
	<-run.done

	_ = p.engine.StopAppAudio()
	_ = p.engine.StopCapture()
	_ = p.engine.StopPlayback()

	p.mu.Lock()
	hadApp := p.appAudioID != ""
	p.appAudioID = ""
	appCb := p.onAppAudioChange
	p.selfSpeaking = false
	clear(p.speakingLastAt)
	changed := len(p.publishedActive) > 0 || len(p.publishedLevels) > 0
	clear(p.publishedActive)
	clear(p.publishedLevels)
	cb := p.onSpeaking
	p.mu.Unlock()

	if hadApp && appCb != nil {
		appCb("")
	}
	if changed && cb != nil {
		p.speakingPubMu.Lock()
		cb(nil, nil)
		p.speakingPubMu.Unlock()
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

func speakerTrackKey(id ts.ClientID, whisper bool) uint64 {
	key := uint64(id) << 1
	if whisper {
		key |= 1
	}
	return key
}

func speakerIDFromTrackKey(key uint64) ts.ClientID {
	return ts.ClientID(key >> 1)
}

func (p *Pipeline) runPlayback(ctx context.Context, transport Transport) {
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

	for {
		if err := rx.Read(ctx, &pkt); err != nil {
			if ctx.Err() == nil {
				p.emitError(err)
			}
			return
		}

		if hasSession && pkt.Session != lastSession {
			_ = p.engine.ResetSpeakers()
			p.refreshSelfID(transport.ClientID())
		}
		lastSession = pkt.Session
		hasSession = true

		arrivalUs := time.Since(rxStart).Microseconds()
		if !pkt.ReceivedAt.IsZero() {
			arrivalUs = pkt.ReceivedAt.Sub(rxStart).Microseconds()
		}
		trackKey := speakerTrackKey(pkt.ClientID, pkt.Whisper)

		if len(pkt.Data) == 0 {
			p.markRemoteStopped(pkt.ClientID)
			_ = p.engine.WriteSpeakerOpus(trackKey, pkt.Seq, arrivalUs, nil)
			continue
		}
		if pkt.Codec != ts.CodecOpusVoice && pkt.Codec != ts.CodecOpusMusic {
			continue
		}

		p.markRemoteSpeaking(pkt.ClientID)
		if p.speakerMuted.Load() {
			continue
		}
		_ = p.engine.WriteSpeakerOpus(trackKey, pkt.Seq, arrivalUs, pkt.Data)
	}
}

func (p *Pipeline) runCapture(ctx context.Context, transport Transport) {
	sharedBuf := native.NewBuffer(audioengine.MaxOpusFrameBytes)
	var speaking bool
	codec := ts.CodecOpusVoice

	stopSpeech := func() {
		if !speaking {
			return
		}
		speaking = false
		p.setSelfSpeaking(false)
		_ = transport.SendVoice(nil, codec, tsclient.VoiceOptions{})
	}
	defer stopSpeech()

	for {
		nBytes, err := p.engine.ReadCaptureOpus(ctx, sharedBuf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			p.emitError(err)
			return
		}

		if nBytes <= 0 || p.micMuted.Load() {
			stopSpeech()
			continue
		}
		if nBytes > audioengine.MaxOpusFrameBytes {
			p.emitError(fmt.Errorf("encoded opus frame exceeds payload limit: %d > %d", nBytes, audioengine.MaxOpusFrameBytes))
			continue
		}

		p.refreshSelfID(transport.ClientID())
		if !speaking {
			speaking = true
			p.setSelfSpeaking(true)
		}

		frame := sharedBuf.Bytes()[:nBytes]
		// The Opus TOC stereo bit describes this exact frame, including share transitions.
		codec = ts.CodecOpusVoice
		if frame[0]&0x04 != 0 {
			codec = ts.CodecOpusMusic
		}
		if err := transport.SendVoice(frame, codec, tsclient.VoiceOptions{}); err != nil {
			if errors.Is(err, ts.ErrNotConnected) {
				stopSpeech()
			}
		}
	}
}

func (p *Pipeline) runSpeakerExpiry(ctx context.Context) {
	ticker := time.NewTicker(speakerPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			p.pruneAndRefreshSpeakers(now)
		}
	}
}

func (p *Pipeline) collectSpeakerLevels() map[ts.ClientID]audioengine.SpeakerLevel {
	raw, err := p.engine.SpeakerLevels()
	if err != nil || len(raw) == 0 {
		return nil
	}
	out := make(map[ts.ClientID]audioengine.SpeakerLevel, len(raw))
	for _, lv := range raw {
		cid := speakerIDFromTrackKey(lv.SpeakerKey)
		if cid == 0 {
			continue
		}
		if prev, exists := out[cid]; !exists || lv.SpeechProb >= prev.SpeechProb {
			out[cid] = lv
		}
	}
	return out
}

func speakerLevelsEqual(a, b map[ts.ClientID]audioengine.SpeakerLevel) bool {
	if len(a) != len(b) {
		return false
	}
	for id, va := range a {
		vb, ok := b[id]
		if !ok {
			return false
		}
		if va.LimitReason != vb.LimitReason ||
			math.Abs(va.InputLUFS-vb.InputLUFS) >= 0.2 ||
			math.Abs(va.OutputLUFS-vb.OutputLUFS) >= 0.2 ||
			math.Abs(va.GainDB-vb.GainDB) >= 0.2 ||
			math.Abs(va.NoiseDBFS-vb.NoiseDBFS) >= 0.5 ||
			math.Abs(va.SpeechProb-vb.SpeechProb) >= 0.05 {
			return false
		}
	}
	return true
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
	p.speakingLastAt[id] = time.Now()
	cb, snap, levels := p.nextSpeakingSnapshotLocked(p.publishedLevels)
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap, levels)
}

func (p *Pipeline) markRemoteStopped(id ts.ClientID) {
	levels := p.collectSpeakerLevels()
	p.mu.Lock()
	delete(p.speakingLastAt, id)
	cb, snap, outLevels := p.nextSpeakingSnapshotLocked(levels)
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap, outLevels)
}

func (p *Pipeline) setSelfSpeaking(speaking bool) {
	p.mu.Lock()
	if p.selfSpeaking == speaking {
		p.mu.Unlock()
		return
	}
	p.selfSpeaking = speaking
	cb, snap, levels := p.nextSpeakingSnapshotLocked(p.publishedLevels)
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap, levels)
}

func (p *Pipeline) pruneAndRefreshSpeakers(now time.Time) {
	p.syncAppAudioLiveness()
	levels := p.collectSpeakerLevels()
	p.mu.Lock()
	for id, last := range p.speakingLastAt {
		if now.Sub(last) > speakerExpiryWindow {
			delete(p.speakingLastAt, id)
		}
	}
	cb, snap, outLevels := p.nextSpeakingSnapshotLocked(levels)
	p.mu.Unlock()
	p.deliverSpeaking(cb, snap, outLevels)
}

func (p *Pipeline) syncAppAudioLiveness() {
	p.mu.Lock()
	id := p.appAudioID
	p.mu.Unlock()
	if id == "" {
		return
	}
	active, err := p.engine.AppAudioActive()
	if err != nil || active {
		return
	}

	p.mu.Lock()
	var cb func(string)
	if p.appAudioID == id {
		p.appAudioID = ""
		cb = p.onAppAudioChange
	}
	p.mu.Unlock()
	if cb != nil {
		cb("")
	}
}

func (p *Pipeline) nextSpeakingSnapshotLocked(
	levels map[ts.ClientID]audioengine.SpeakerLevel,
) (
	func(map[ts.ClientID]bool, map[ts.ClientID]audioengine.SpeakerLevel),
	map[ts.ClientID]bool,
	map[ts.ClientID]audioengine.SpeakerLevel,
) {
	next := make(map[ts.ClientID]bool, len(p.speakingLastAt)+1)
	for id := range p.speakingLastAt {
		next[id] = true
	}
	if p.selfSpeaking && p.selfID != 0 {
		next[p.selfID] = true
	}
	activeChanged := !maps.Equal(next, p.publishedActive)
	levelsChanged := !speakerLevelsEqual(levels, p.publishedLevels)
	if !activeChanged && !levelsChanged {
		return nil, nil, nil
	}
	p.publishedActive = next
	p.publishedLevels = maps.Clone(levels)
	if p.onSpeaking == nil {
		return nil, nil, nil
	}
	return p.onSpeaking, maps.Clone(next), maps.Clone(levels)
}

func (p *Pipeline) deliverSpeaking(
	cb func(map[ts.ClientID]bool, map[ts.ClientID]audioengine.SpeakerLevel),
	snap map[ts.ClientID]bool,
	levels map[ts.ClientID]audioengine.SpeakerLevel,
) {
	if cb == nil {
		return
	}
	p.speakingPubMu.Lock()
	defer p.speakingPubMu.Unlock()
	cb(snap, levels)
}
