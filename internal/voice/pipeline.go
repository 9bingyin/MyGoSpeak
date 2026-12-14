package voice

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/locales"
)

const (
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
	owner       any
	cancel      context.CancelFunc
	done        chan struct{}
	unsubscribe func()
}

// Pipeline bridges compressed TeamSpeak Opus packets with the Rust audioengine,
// keeping all PCM DSP, RNNoise VAD, libopus coding, and mixing inside Rust.
type Pipeline struct {
	engine      audioengine.Engine
	store       *storage.AudioSettingsStore
	savedLevels []audioengine.SpeakerLevel

	micMuted     bool
	speakerMuted atomic.Bool

	// opMu serializes Attach, Detach, ApplySettings, Start/StopAppAudio, and Close transitions.
	opMu                            sync.Mutex
	monitor                         *activeRun
	closed                          bool
	sendMu                          sync.Mutex
	captureRunning, playbackRunning bool
	captureErrors, playbackErrors   uint64
	// speakingPubMu serializes speaking callback invocations so updates never reorder.
	speakingPubMu sync.Mutex

	mu               sync.Mutex
	settings         storage.AudioSettings
	run              *activeRun
	onSpeaking       func(map[ts.ClientID]bool)
	onError          func(error)
	onAppAudioChange func(string)
	gainSession      uint64
	memberGains      map[ts.ClientID]audioengine.SpeakerGain
	speakingLastAt   map[ts.ClientID]time.Time
	publishedActive  map[ts.ClientID]bool
	selfSpeaking     bool
	selfID           ts.ClientID
	appAudioID       string
}

// NewPipeline creates a voice Pipeline backed by a non-nil audioengine.Engine.
func NewPipeline(engine audioengine.Engine, store *storage.AudioSettingsStore) *Pipeline {
	if engine == nil {
		panic("voice.NewPipeline requires a non-nil audioengine.Engine")
	}
	p := &Pipeline{
		engine:          engine,
		store:           store,
		settings:        storage.DefaultAudioSettings(),
		speakingLastAt:  make(map[ts.ClientID]time.Time),
		publishedActive: make(map[ts.ClientID]bool),
	}
	if store != nil {
		levels, err := store.LoadSpeakerLevels()
		if err == nil && len(levels) > 0 {
			err = engine.RestoreSpeakerLevels(levels)
			if err == nil {
				p.savedLevels = levels
			}
		}
		if err != nil {
			log.Printf("load speaker levels: %v", err)
			p.store = nil
		}
	}
	return p
}

func (p *Pipeline) saveSpeakerLevels() {
	if p.store == nil {
		return
	}
	levels, err := p.engine.SpeakerLevels()
	if err != nil {
		log.Printf("read speaker levels: %v", err)
		return
	}
	slices.SortFunc(levels, func(a, b audioengine.SpeakerLevel) int { return cmp.Compare(a.LevelKey, b.LevelKey) })
	if slices.Equal(levels, p.savedLevels) {
		return
	}
	if err := p.store.SaveSpeakerLevels(levels); err != nil {
		log.Printf("save speaker levels: %v", err)
		return
	}
	p.savedLevels = levels
}

// Close detaches any active voice session and closes the underlying native audio engine.
func (p *Pipeline) Close() error {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.closed = true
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
	attached := p.run != nil || p.monitor != nil
	p.mu.Unlock()

	next = next.Normalized()
	applied := prev
	switchDevice := func(id *string, target string, running *bool, start func(string) error) error {
		if !attached {
			*id = target
			return nil
		}
		if *id == target && (*running || next != prev) {
			return nil
		}
		if err := start(target); err != nil {
			return err
		}
		*id, *running = target, true
		return nil
	}
	input := func(id string) error {
		return switchDevice(&applied.InputDeviceID, id, &p.captureRunning, p.engine.StartCapture)
	}
	output := func(id string) error {
		return switchDevice(&applied.OutputDeviceID, id, &p.playbackRunning, p.engine.StartPlayback)
	}
	err := input(next.InputDeviceID)
	if err == nil {
		err = output(next.OutputDeviceID)
	}
	if err == nil {
		err = p.applyDSP(&applied, next, false)
	}
	if err != nil && applied != prev {
		err = combineErrors(err, p.applyDSP(&applied, prev, false), input(prev.InputDeviceID), output(prev.OutputDeviceID))
	}
	p.mu.Lock()
	p.settings = applied
	p.mu.Unlock()
	return err
}

// Keep the reported settings in sync with the engine even if a rollback fails.
func setAudioValue[T comparable](current *T, value T, set func(T) error, force bool) error {
	if !force && *current == value {
		return nil
	}
	if err := set(value); err != nil {
		return err
	}
	*current = value
	return nil
}

func combineErrors(errs ...error) error {
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

func (p *Pipeline) applyDSP(current *storage.AudioSettings, next storage.AudioSettings, force bool) error {
	return combineErrors(
		setAudioValue(&current.NoiseSuppression, next.NoiseSuppression, p.engine.SetNoiseSuppression, force),
		setAudioValue(&current.MicLeveling, next.MicLeveling, p.engine.SetMicLeveling, force),
		setAudioValue(&current.EchoCancellation, next.EchoCancellation, p.engine.SetEchoCancellation, force),
		setAudioValue(&current.AutoLeveling, next.AutoLeveling, p.engine.SetAutoLeveling, force),
		setAudioValue(&current.InputVolume, next.InputVolume, p.engine.SetInputVolume, force),
		setAudioValue(&current.OutputVolume, next.OutputVolume, p.engine.SetOutputVolume, force),
		setAudioValue(&current.TargetLUFS, next.TargetLUFS, p.engine.SetTargetLUFS, force),
		setAudioValue(&current.AppAudioVolume, next.AppAudioVolume, p.engine.SetAppAudioVolume, force),
	)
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

// InputDevices lists addressable microphone devices from the native audio engine.
func (p *Pipeline) InputDevices() ([]audioengine.Device, error) {
	return p.engine.InputDevices()
}

// OutputDevices lists addressable playback devices from the native audio engine.
func (p *Pipeline) OutputDevices() ([]audioengine.Device, error) {
	return p.engine.OutputDevices()
}

// MonitorMicrophone keeps one capture reader, including when testing before joining a server.
func (p *Pipeline) MonitorMicrophone(ctx context.Context, level func(float64)) error {
	p.opMu.Lock()
	if p.closed || ctx.Err() != nil {
		p.opMu.Unlock()
		return context.Canceled
	}
	p.stopMonitorLocked()
	offline := p.run == nil
	if err := p.startMonitorLocked(offline); err != nil {
		p.opMu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	test := &activeRun{cancel: cancel, done: make(chan struct{})}
	p.monitor = test
	p.opMu.Unlock()
	defer func() {
		close(test.done)
		p.opMu.Lock()
		if p.monitor == test {
			p.stopMonitorLocked()
		}
		p.opMu.Unlock()
	}()

	var buf *native.Buffer
	if offline {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		buf = native.NewBuffer(audioengine.MaxOpusFrameBytes)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if offline {
			if _, err := p.engine.PollCaptureOpus(buf); err != nil {
				return err
			}
			select {
			case <-ticker.C:
			default:
				continue
			}
		} else {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
		stats, err := p.engine.Stats()
		if err != nil {
			return err
		}
		if stats.MicLevelDBFS == nil {
			level(math.Inf(-1))
		} else {
			level(*stats.MicLevelDBFS)
		}
	}
	return nil
}

func (p *Pipeline) startMonitorLocked(offline bool) error {
	if offline {
		s := p.Settings()
		if err := p.engine.StartPlayback(s.OutputDeviceID); err != nil {
			return err
		}
		if err := p.engine.StartCapture(s.InputDeviceID); err != nil {
			return combineErrors(err, p.engine.StopPlayback())
		}
		p.captureRunning, p.playbackRunning = true, true
	} else if !p.captureRunning || !p.playbackRunning {
		return errors.New(locales.NoAudioDevice())
	}
	if err := p.engine.SetMicMonitor(true); err != nil {
		if offline {
			p.stopDevicesLocked()
		}
		return err
	}
	return nil
}

func (p *Pipeline) stopDevicesLocked() {
	p.emitError(p.engine.StopCapture())
	p.emitError(p.engine.StopPlayback())
	p.captureRunning, p.playbackRunning = false, false
}

func (p *Pipeline) stopMonitorLocked() {
	if p.monitor == nil {
		return
	}
	p.monitor.cancel()
	<-p.monitor.done
	p.monitor = nil
	p.emitError(p.engine.SetMicMonitor(false))
	if p.run == nil {
		p.stopDevicesLocked()
	}
}

func (p *Pipeline) SetDiagnostics(enabled bool) error { return p.engine.SetDiagnostics(enabled) }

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
		p.stopInactiveAppAudioLocked()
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
		return errors.New(locales.InvalidVolume())
	}
	volume = max(0.0, min(1.0, volume))

	p.opMu.Lock()
	defer p.opMu.Unlock()
	if err := p.engine.SetAppAudioVolume(volume); err != nil {
		return err
	}
	p.mu.Lock()
	p.settings.AppAudioVolume = volume
	p.mu.Unlock()
	return nil
}

// AppAudioState returns the currently shared application ID (empty if stopped) and mix volume.
func (p *Pipeline) AppAudioState() (string, float64) {
	p.syncAppAudioLiveness()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.appAudioID, p.settings.AppAudioVolume
}

// SetMicrophoneMuted updates capture mute state immediately in Go and Rust.
func (p *Pipeline) SetMicrophoneMuted(muted bool) {
	p.sendMu.Lock()
	p.micMuted = muted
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
func (p *Pipeline) AttachClient(cli *tsclient.Client) {
	if cli == nil {
		p.Detach()
		return
	}
	p.attachWithOwner(cli, clientTransport{cli})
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
	settings := p.settings
	p.mu.Unlock()

	p.sendMu.Lock()
	muteErr := combineErrors(p.engine.SetInputMuted(p.micMuted), p.engine.SetOutputMuted(p.speakerMuted.Load()))
	p.sendMu.Unlock()
	p.emitError(muteErr)
	p.emitError(p.applyDSP(&settings, settings, true))
	if cli, ok := owner.(*tsclient.Client); ok {
		run.unsubscribe = cli.OnClientLeave(func(ev tsclient.ClientLeaveEvent) {
			p.opMu.Lock()
			defer p.opMu.Unlock()
			if p.run == run {
				p.mu.Lock()
				delete(p.memberGains, ev.ClientID)
				p.mu.Unlock()
				p.emitError(p.engine.RemoveSpeaker(speakerTrackKey(ev.ClientID, false)))
				p.emitError(p.engine.RemoveSpeaker(speakerTrackKey(ev.ClientID, true)))
				p.markRemoteStopped(ev.ClientID)
			}
		})
	}

	var wg sync.WaitGroup
	stats, _ := p.engine.Stats()
	p.captureErrors, p.playbackErrors = stats.CaptureStreamErrors, stats.PlaybackStreamErrors
	p.captureRunning, p.playbackRunning = false, false
	p.startMissingDevicesLocked(settings, true)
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
	run := p.run
	if expectedOwner != nil && (run == nil || run.owner != expectedOwner) {
		return
	}
	p.stopMonitorLocked()
	if run == nil {
		return
	}
	p.mu.Lock()
	p.run = nil
	p.memberGains = nil
	p.mu.Unlock()

	if run.unsubscribe != nil {
		run.unsubscribe()
	}
	run.cancel()
	<-run.done

	p.emitError(p.engine.StopAppAudio())
	p.stopDevicesLocked()
	p.saveSpeakerLevels()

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

func (p *Pipeline) SetMemberGains(session uint64, gains map[ts.ClientID]audioengine.SpeakerGain) {
	p.mu.Lock()
	p.gainSession, p.memberGains = session, gains
	p.mu.Unlock()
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
	var writeFailed bool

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

		if len(pkt.Data) != 0 && pkt.Codec != ts.CodecOpusVoice && pkt.Codec != ts.CodecOpusMusic {
			continue
		}
		if len(pkt.Data) == 0 || !p.speakerMuted.Load() {
			p.mu.Lock()
			gain, ok := p.memberGains[pkt.ClientID]
			if !ok || p.gainSession != pkt.Session {
				gain = audioengine.SpeakerGain{Volume: 1}
			}
			p.mu.Unlock()
			err := p.engine.WriteSpeakerOpus(trackKey, pkt.Seq, arrivalUs, gain, pkt.Data)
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

func (p *Pipeline) runCapture(ctx context.Context, transport Transport) {
	// RNNoise caches FFT plans per thread. Keep synchronous native reads on one thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	sharedBuf := native.NewBuffer(audioengine.MaxOpusFrameBytes)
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

	for {
		nBytes, err := readCapture(ctx, p.engine.PollCaptureOpus, sharedBuf)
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
		if nBytes > audioengine.MaxOpusFrameBytes {
			p.emitError(fmt.Errorf("encoded opus frame exceeds payload limit: %d > %d", nBytes, audioengine.MaxOpusFrameBytes))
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
		if p.micMuted || ctx.Err() != nil {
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
		sendFailed = false
		if !speaking {
			speaking = true
			p.setSelfSpeaking(true)
		}
	}
}

func (p *Pipeline) startMissingDevicesLocked(s storage.AudioSettings, report bool) {
	if !p.playbackRunning {
		err := p.engine.StartPlayback(s.OutputDeviceID)
		p.playbackRunning = err == nil
		if report {
			p.emitError(err)
		}
	}
	if !p.captureRunning {
		err := p.engine.StartCapture(s.InputDeviceID)
		p.captureRunning = err == nil
		if report {
			p.emitError(err)
		}
	}
}

func (p *Pipeline) recoverDevices() {
	// Detach waits for this worker while holding opMu.
	if !p.opMu.TryLock() {
		return
	}
	defer p.opMu.Unlock()
	stats, err := p.engine.Stats()
	if err != nil {
		return
	}
	captureFailed := stats.CaptureStreamErrors != p.captureErrors
	playbackFailed := stats.PlaybackStreamErrors != p.playbackErrors
	p.captureErrors, p.playbackErrors = stats.CaptureStreamErrors, stats.PlaybackStreamErrors
	p.captureRunning = p.captureRunning && !captureFailed
	if playbackFailed {
		p.playbackRunning = false
		p.emitError(p.engine.StopPlayback())
	}
	p.startMissingDevicesLocked(p.Settings(), captureFailed || playbackFailed)
}

func (p *Pipeline) runSpeakerExpiry(ctx context.Context) {
	ticker := time.NewTicker(speakerPollInterval)
	defer ticker.Stop()
	retry := time.NewTicker(deviceRetryInterval)
	defer retry.Stop()
	save := time.NewTicker(time.Minute)
	defer save.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-save.C:
			p.saveSpeakerLevels()
		case <-retry.C:
			p.recoverDevices()
		case now := <-ticker.C:
			p.pruneSpeakers(now)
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

func (p *Pipeline) syncAppAudioLiveness() {
	// Detach waits for the speaker expiry loop while holding opMu.
	if !p.opMu.TryLock() {
		return
	}
	cb := p.stopInactiveAppAudioLocked()
	p.opMu.Unlock()
	if cb != nil {
		cb("")
	}
}

func (p *Pipeline) stopInactiveAppAudioLocked() func(string) {
	if p.appAudioID == "" {
		return nil
	}
	active, err := p.engine.AppAudioActive()
	if err != nil || active {
		return nil
	}
	p.emitError(p.engine.StopAppAudio())
	p.mu.Lock()
	defer p.mu.Unlock()
	p.appAudioID = ""
	return p.onAppAudioChange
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

// Stream tracks use keys above the TeamSpeak client ID range. Playback shares
// the output mixer and echo reference, never the microphone encoder.
func (p *Pipeline) PlayStream(id uint64, seq uint16, arrival int64, gain float64, data []byte) error {
	return p.engine.WriteSpeakerOpus(id, seq, arrival, audioengine.SpeakerGain{Volume: gain}, data)
}

func (p *Pipeline) EndStream(id uint64) { _ = p.engine.RemoveSpeaker(id) }
