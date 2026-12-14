package teamspeak

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/identity"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/honeybbq/teamspeak-go/versions"

	"teamspeak-client/internal/myteamspeak"
	"teamspeak-client/internal/storage"
	"teamspeak-client/locales"
)

var (
	ErrEmptyAddress    = locales.NewError(locales.AddressRequired)
	ErrEmptyNickname   = locales.NewError(locales.NicknameRequired)
	ErrNoPrivateTarget = locales.NewError(locales.TargetRequired)
	ErrStaleSession    = locales.NewError(locales.SessionChanged)
	ErrNoPreviousConn  = locales.NewError(locales.NoPreviousConnection)
)

// Session manages a single active teamspeak-go client and publishes immutable snapshots.
type Session struct {
	voice VoiceController

	// transitionMu serializes Connect and Disconnect lifecycle transitions without
	// blocking Snapshot reads or normal commands.
	transitionMu sync.Mutex
	voiceSyncMu  sync.Mutex
	clientSyncMu sync.Mutex

	mu                   sync.RWMutex
	generation           uint64
	clientSyncGen        uint64
	stateSeq             uint64
	syncedStateSeq       uint64
	awaySeq              uint64
	client               *tsclient.Client
	streams              *stream.Streams
	updateClientFn       func(ctx context.Context, opts ts.ClientUpdateOptions) error
	sessionCancel        context.CancelFunc
	connectCancel        context.CancelFunc
	syncedSession        uint64
	hasLastParams        bool
	lastParams           ConnectParams
	clientInfo           string
	account              *myteamspeak.Account
	shareAccount         bool
	bookmarkID           string
	serverUID            string
	address              string
	nickname             string
	connecting           bool
	reconnecting         bool
	detaching            bool
	microphoneMuted      bool
	speakerMuted         bool
	away                 bool
	awayMessage          string
	confirmedAway        bool
	confirmedAwayMessage string
	speaking             map[ts.ClientID]bool
	lastError            string
	connectLogs          []LogEntry
	nextLogID            uint64
	onStreamLog          func()
	connectLogLevel      slog.LevelVar
	nextMessageID        uint64
	messages             []ChatMessage
	nextListenerID       uint64
	listeners            map[uint64]func(ServerSnapshot)
}

// NewSession creates a Session with an optional VoiceController.
func NewSession(voice VoiceController) *Session {
	if voice == nil {
		voice = noopVoiceController{}
	}
	s := &Session{
		voice:     voice,
		listeners: make(map[uint64]func(ServerSnapshot)),
	}
	voice.SetCallbacks(
		func(active map[ts.ClientID]bool) {
			s.mu.Lock()
			s.speaking = maps.Clone(active)
			s.mu.Unlock()
			s.notify()
		},
		func(err error) {
			if err == nil {
				return
			}
			s.mu.Lock()
			s.appendSystemLocked(ts.TextMessageTargetServer, locales.VoiceError(err.Error()))
			s.mu.Unlock()
			s.notify()
		},
	)
	return s
}

// OnChange sends read-only snapshots and returns an unsubscribe function.
func (s *Session) OnChange(fn func(ServerSnapshot)) func() {
	s.mu.Lock()
	s.nextListenerID++
	id := s.nextListenerID
	s.listeners[id] = fn
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// Snapshot returns a copy of the current session state.
func (s *Session) Snapshot() ServerSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap := s.snapshotLocked()
	snap.Messages = slices.Clone(snap.Messages)
	snap.ConnectLogs = slices.Clone(snap.ConnectLogs)
	return snap
}

func (s *Session) RoundTrip() (tsclient.RoundTripEstimate, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.client == nil {
		return tsclient.RoundTripEstimate{}, false
	}
	return s.client.RoundTrip()
}

func (s *Session) snapshotLocked() ServerSnapshot {
	snap := ServerSnapshot{
		SessionGen:      s.generation,
		ServerUID:       s.serverUID,
		BookmarkID:      s.bookmarkID,
		Address:         s.address,
		Nickname:        s.nickname,
		HasLastConnect:  s.hasLastParams,
		Status:          ts.StatusDisconnected,
		Reconnecting:    s.reconnecting,
		MicrophoneMuted: s.microphoneMuted,
		SpeakerMuted:    s.speakerMuted,
		Away:            s.away,
		AwayMessage:     s.awayMessage,
		Speaking:        maps.Clone(s.speaking),
		// Both histories are append-only. Speaker updates can share their existing prefix.
		Messages:    slices.Clip(s.messages),
		ConnectLogs: slices.Clip(s.connectLogs),
		LastError:   s.lastError,
	}

	if s.client != nil {
		snap.Status = s.client.Status()
		snap.ShareAccount = s.shareAccount
		if s.connecting && snap.Status == ts.StatusDisconnected {
			snap.Status = ts.StatusConnecting
		}
		if s.streams != nil && snap.Status == ts.StatusConnected && !snap.Reconnecting && s.streams.Supported() {
			snap.StreamP2P = true
			snap.Streams = s.streams.List()
		}
		snap.ConnectionID = s.client.Session()
		snap.View = s.client.View()
		snap.SelfID = s.client.ClientID()
		snap.SelfChannelID = s.client.ChannelID()
	} else if s.connecting {
		snap.Status = ts.StatusConnecting
	}
	return snap
}

func (s *Session) notify() {
	s.mu.RLock()
	snap := s.snapshotLocked()
	listeners := make([]func(ServerSnapshot), 0, len(s.listeners))
	for _, fn := range s.listeners {
		listeners = append(listeners, fn)
	}
	s.mu.RUnlock()

	for _, fn := range listeners {
		fn(snap)
	}
}

// New credentials only take effect on the next handshake. Opting out also
// stops publishing and prevents a retry from reusing the old handshake options.
func (s *Session) SetAccount(user *myteamspeak.Account, bookmarks []storage.Bookmark) {
	s.mu.Lock()
	last := &s.lastParams
	if last.BookmarkID != "" {
		for _, bm := range bookmarks {
			if bm.ID == last.BookmarkID {
				last.DisableMyTeamSpeak = bm.DisableMyTeamSpeak
				break
			}
		}
	} else if storage.MyTeamSpeakDisabled(bookmarks, last.Address) {
		last.DisableMyTeamSpeak = true
	}
	revoked := s.shareAccount && (s.account != user || last.DisableMyTeamSpeak)
	s.account = user
	if !revoked {
		s.mu.Unlock()
		return
	}
	s.shareAccount = false
	if s.connectCancel != nil {
		s.connectCancel()
	}
	cli := s.client
	stopRetry := cli != nil && (s.reconnecting || cli.Status() != ts.StatusConnected)
	s.mu.Unlock()
	s.notify()
	if stopRetry {
		// The SDK caches ShouldRetry before waiting for backoff.
		go func() {
			s.transitionMu.Lock()
			defer s.transitionMu.Unlock()
			s.mu.RLock()
			active := s.client == cli
			s.mu.RUnlock()
			if !active {
				return
			}
			if err := s.disconnectLocked(context.Background(), false); err != nil {
				slog.Error("stopping myTeamSpeak reconnect", "error", err)
			}
		}()
	}
}

// SetClientInfo sets the application metadata for future connections.
// An empty value also hides the platform.
func (s *Session) SetClientInfo(info string) {
	s.mu.Lock()
	s.clientInfo = info
	s.mu.Unlock()
}

func (s *Session) cancelInFlightConnect() {
	s.mu.Lock()
	cancel := s.connectCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Connect establishes a TeamSpeak session, canceling any in-flight attempt and disconnecting any previous client first.
func (s *Session) Connect(ctx context.Context, params ConnectParams) error {
	address := strings.TrimSpace(params.Address)
	nickname := strings.TrimSpace(params.Nickname)
	if address == "" {
		return ErrEmptyAddress
	}
	if nickname == "" {
		return ErrEmptyNickname
	}
	params.Address = address
	params.Nickname = nickname

	s.cancelInFlightConnect()
	s.transitionMu.Lock()
	defer s.transitionMu.Unlock()

	if err := s.disconnectLocked(ctx, false); err != nil {
		return err
	}

	connectCtx, connectCancel := context.WithCancel(ctx)
	defer connectCancel()

	s.mu.Lock()
	switchingServer := s.hasLastParams && !strings.EqualFold(strings.TrimSpace(s.lastParams.Address), address)
	s.generation++
	gen := s.generation
	s.resetClientSyncLocked()
	s.connectCancel = connectCancel
	s.syncedSession = 0
	s.hasLastParams = true
	s.lastParams = params
	info := s.clientInfo
	user := s.account
	shareAccount := !params.DisableMyTeamSpeak && user != nil && user.HasVoiceIdentity()
	s.shareAccount = shareAccount
	s.bookmarkID = params.BookmarkID
	s.address = address
	s.nickname = nickname
	s.connectLogLevel.Set(slog.LevelDebug)
	s.connecting = true
	s.reconnecting = false
	if switchingServer {
		s.away = false
		s.awayMessage = ""
	}
	s.speaking = nil
	s.lastError = ""
	s.messages = nil
	s.connectLogs = nil
	s.mu.Unlock()
	if switchingServer {
		s.syncVoiceMuteState()
	}
	s.notify()

	id := params.Identity
	if id == nil {
		err := errors.New(locales.IdentityMissing())
		s.failConnectSetup(gen, err)
		return err
	}

	// TeamSpeak signs platform and version together. Only metadata can carry our own version.
	version := versions.Windows_3_X_X_5680278000
	var reconnect tsclient.ReconnectOptions
	if info != "" {
		switch runtime.GOOS {
		case "linux":
			version = versions.Linux_3_X_X_5680278000
		case "darwin":
			version = versions.OSX_3_X_X_5680278000
		}
	}
	if info != "" || shareAccount {
		// Retries reuse the original client options; never retry with revoked credentials.
		reconnect.ShouldRetry = func(err error, attempt int) bool {
			s.mu.RLock()
			shared := s.generation == gen && (info == "" || s.clientInfo == info) && (!shareAccount || s.shareAccount)
			s.mu.RUnlock()
			return shared && tsclient.DefaultShouldRetry(err, attempt)
		}
	}
	logger := s.newConnectLogger(gen)
	opts := []tsclient.Option{
		tsclient.WithLogger(logger),
		tsclient.WithTrace(s.serverTrace(gen)),
		tsclient.WithVersion(version),
		tsclient.WithMetaData(info),
		tsclient.WithReconnect(reconnect),
	}
	if shareAccount {
		opt, err := user.VoiceOption()
		if err != nil {
			s.failConnectSetup(gen, err)
			return err
		}
		opts = append(opts, opt)
	}
	if params.ServerPassword != "" {
		opts = append(opts, tsclient.WithServerPassword(params.ServerPassword))
	}
	if channel := strings.TrimSpace(params.DefaultChannel); channel != "" {
		opts = append(opts, tsclient.WithDefaultChannel(channel))
	}

	if params.ChannelPassword != "" {
		opts = append(opts, tsclient.WithDefaultChannelPassword(params.ChannelPassword))
	}
	cli, err := tsclient.New(id, address, nickname, opts...)
	if err != nil {
		s.failConnectSetup(gen, err)
		return err
	}

	sessionCtx, sessionCancel := context.WithCancel(context.Background())

	s.mu.Lock()
	if s.generation != gen {
		s.mu.Unlock()
		sessionCancel()
		return context.Canceled
	}
	s.client = cli
	streams := stream.New(cli, stream.Options{})
	s.streams = streams
	streams.OnError(func(err error) { s.appendStreamLog(gen, cli.Session(), fmt.Sprintf("SDK %T: %v", err, err)) })
	streams.OnWarning(func(w stream.WarningEvent) { s.appendStreamLog(gen, cli.Session(), fmt.Sprintf("SDK warning: %+v", w)) })
	streams.OnStarted(func(stream.Info) { s.notify() })
	streams.OnUpdated(func(stream.Info) { s.notify() })
	streams.OnStopped(func(stream.StoppedEvent) { s.notify() })
	s.sessionCancel = sessionCancel
	s.mu.Unlock()

	s.bindClientEvents(cli, gen, sessionCtx)
	s.notify()

	err = cli.Connect(connectCtx)

	s.mu.Lock()
	if s.connectCancel != nil {
		s.connectCancel = nil
	}
	stillActive := s.generation == gen && s.client == cli
	if stillActive {
		s.finishConnectingLocked()
	}
	if err != nil {
		if stillActive {
			s.client = nil
			s.streams = nil
			s.sessionCancel = nil
			s.reconnecting = false
			if errors.Is(err, context.Canceled) {
				s.bookmarkID = ""
				s.address = ""
				s.lastError = ""
				s.connectLogs = nil
			} else {
				s.lastError = err.Error()
			}
		}
		s.mu.Unlock()
		sessionCancel()
		_ = streams.Close(context.Background())
		s.notify()
		return err
	}
	s.mu.Unlock()

	if !stillActive {
		sessionCancel()
		_ = cli.Disconnect(context.Background())
		return context.Canceled
	}

	s.syncInitialClientStateOnce(sessionCtx, cli, gen)
	s.voice.AttachClient(cli)
	s.notify()
	return nil
}

// Reconnect reopens the most recent connection parameters (preserving password and default channel).
func (s *Session) Reconnect(ctx context.Context) error {
	s.mu.RLock()
	ok := s.hasLastParams
	params := s.lastParams
	s.mu.RUnlock()
	if !ok {
		return ErrNoPreviousConn
	}
	return s.Connect(ctx, params)
}

// Disconnect closes the active TeamSpeak connection, if any.
func (s *Session) Disconnect(ctx context.Context) error {
	s.cancelInFlightConnect()
	s.transitionMu.Lock()
	defer s.transitionMu.Unlock()
	return s.disconnectLocked(ctx, true)
}

func (s *Session) disconnectLocked(ctx context.Context, explicit bool) error {
	s.mu.Lock()
	cli := s.client
	streams := s.streams
	s.streams = nil
	sessionCancel := s.sessionCancel
	wasActive := cli != nil || s.connecting || s.reconnecting || s.address != "" || len(s.messages) > 0
	stateChanged := wasActive || (explicit && s.away)
	if explicit || wasActive {
		s.generation++
		s.resetClientSyncLocked()
		s.away = false
		s.awayMessage = ""
	}
	s.detaching = stateChanged
	s.client = nil
	s.shareAccount = false
	s.serverUID = ""
	s.sessionCancel = nil
	s.connectCancel = nil
	s.finishConnectingLocked()
	s.reconnecting = false
	s.bookmarkID = ""
	s.address = ""
	s.speaking = nil
	s.messages = nil
	s.connectLogs = nil
	s.lastError = ""
	s.mu.Unlock()

	if streams != nil {
		_ = streams.Close(ctx)
	}
	if sessionCancel != nil {
		sessionCancel()
	}
	s.voice.DetachClient(cli)
	if stateChanged {
		s.mu.Lock()
		s.detaching = false
		s.mu.Unlock()
		s.syncVoiceMuteState()
	}

	var err error
	if cli != nil {
		err = cli.Disconnect(ctx)
	}
	if stateChanged || explicit {
		s.notify()
	}
	return err
}

// MoveToChannel moves the local client into channelID for sessionGen.
func (s *Session) MoveToChannel(ctx context.Context, sessionGen uint64, channelID ts.ChannelID, password string) error {
	cli, err := s.activeConnectedClient(sessionGen)
	if err != nil {
		return err
	}
	if err := cli.MoveClient(ctx, cli.ClientID(), channelID, ts.ClientMoveOptions{Password: password}); err != nil {
		return err
	}
	s.notify()
	return nil
}

// SendMessage sends a text message to the current channel, virtual server, or a peer client for sessionGen.
func (s *Session) SendMessage(ctx context.Context, sessionGen uint64, target ts.TextMessageTarget, peerID ts.ClientID, message string) error {
	body := strings.TrimSpace(message)
	if body == "" {
		return nil
	}

	cli, err := s.activeConnectedClient(sessionGen)
	if err != nil {
		return err
	}

	switch target {
	case ts.TextMessageTargetChannel:
		return cli.SendChannelMessage(ctx, body)
	case ts.TextMessageTargetServer:
		return cli.SendServerMessage(ctx, body)
	case ts.TextMessageTargetClient:
		if peerID == 0 {
			return ErrNoPrivateTarget
		}
		return cli.SendPrivateMessage(ctx, peerID, body)
	default:
		return fmt.Errorf("unsupported text target %d", target)
	}
}

func (s *Session) inputMutedLocked() bool {
	return s.microphoneMuted || s.speakerMuted
}

func (s *Session) syncVoiceMuteState() {
	s.voiceSyncMu.Lock()
	defer s.voiceSyncMu.Unlock()

	s.mu.RLock()
	effectiveMicMuted := s.inputMutedLocked() || s.away || s.detaching
	speakerMuted := s.speakerMuted
	s.mu.RUnlock()

	s.voice.SetMicrophoneMuted(effectiveMicMuted)
	s.voice.SetSpeakerMuted(speakerMuted)
}

// The SDK reuses the client across reconnects and delivers disconnect events asynchronously.
type clientSyncVersion struct {
	generation uint64
	session    uint64
}

func (s *Session) clientSyncVersionLocked() clientSyncVersion {
	v := clientSyncVersion{generation: s.clientSyncGen}
	if s.client != nil {
		v.session = s.client.Session()
	}
	return v
}

func (s *Session) canSyncLocked(v clientSyncVersion) bool {
	if s.clientSyncGen != v.generation {
		return false
	}
	if s.client == nil {
		return s.updateClientFn != nil
	}
	return s.client.Status() == ts.StatusConnected && s.client.Session() == v.session
}

func (s *Session) resetClientSyncLocked() {
	s.clientSyncGen++
	s.syncedStateSeq = 0
	s.confirmedAway = false
	s.confirmedAwayMessage = ""
}

func (s *Session) syncClientState(ctx context.Context, version clientSyncVersion, requestSeq uint64) error {
	s.clientSyncMu.Lock()
	s.mu.RLock()
	initial := requestSeq == 0
	alreadySynced := !initial && s.syncedStateSeq >= requestSeq
	defaultState := !s.inputMutedLocked() && !s.away
	if alreadySynced || (initial && defaultState) || !s.canSyncLocked(version) {
		s.mu.RUnlock()
		s.clientSyncMu.Unlock()
		return nil
	}
	update := s.updateClientFn
	if update == nil {
		update = s.client.UpdateClient
	}
	seq := s.stateSeq
	mic, speaker := s.inputMutedLocked(), s.speakerMuted
	away, message := s.away, s.awayMessage
	s.mu.RUnlock()

	err := update(ctx, ts.ClientUpdateOptions{
		IsInputMuted:  &mic,
		IsOutputMuted: &speaker,
		IsAway:        &away,
		AwayMessage:   &message,
	})

	s.mu.Lock()
	current := s.canSyncLocked(version)
	rollback := current && err != nil && !initial && s.awaySeq == requestSeq
	if current && err == nil {
		s.syncedStateSeq = seq
		s.confirmedAway = away
		s.confirmedAwayMessage = message
	}
	if rollback {
		s.away = s.confirmedAway
		s.awayMessage = s.confirmedAwayMessage
		s.stateSeq++
	}
	s.mu.Unlock()
	s.clientSyncMu.Unlock()

	if rollback {
		s.syncVoiceMuteState()
		s.notify()
	}
	return err
}

func (s *Session) updateClientState(ctx context.Context, change func()) error {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.stateSeq++
	change()
	version, seq := s.clientSyncVersionLocked(), s.stateSeq
	s.mu.Unlock()

	s.syncVoiceMuteState()
	s.notify()
	return s.syncClientState(ctx, version, seq)
}

// SetMuteState applies both controls together, preserving the manual mic preference.
func (s *Session) SetMuteState(ctx context.Context, manualMic, speaker bool) error {
	return s.updateClientState(ctx, func() {
		s.microphoneMuted = manualMic
		s.speakerMuted = speaker
	})
}

// SetAway mutes local voice transmission while away and syncs the optional message.
func (s *Session) SetAway(ctx context.Context, away bool, message string) error {
	if !away {
		message = ""
	}
	return s.updateClientState(ctx, func() {
		s.away = away
		s.awayMessage = strings.TrimSpace(message)
		s.awaySeq = s.stateSeq
	})
}

func (s *Session) activeConnectedClient(expectedGen uint64) (*tsclient.Client, error) {
	s.mu.RLock()
	cli := s.client
	gen := s.generation
	s.mu.RUnlock()

	if expectedGen != 0 && gen != expectedGen {
		return nil, ErrStaleSession
	}
	if cli == nil || cli.Status() != ts.StatusConnected {
		return nil, ts.ErrNotConnected
	}
	return cli, nil
}

func (s *Session) serverTrace(gen uint64) *tsclient.Trace {
	var publicKey string
	return &tsclient.Trace{
		AttemptFailed: func(info tsclient.AttemptFailedInfo) {
			s.appendConnectLog(gen, fmt.Sprintf("time=%s level=DEBUG connect target=%s phase=%v waiting=%s duration=%s %T: %v", time.Now().Format("15:04:05.000"), info.Target, info.Phase, info.WaitingFor, info.Duration, info.Err, info.Err))
		},
		HandshakeDone: func(info tsclient.HandshakeDoneInfo) {
			publicKey = info.ServerPublicKey
		},
		SessionStart: func(info tsclient.SessionStartInfo) {
			// Some servers omit virtualserver_unique_identifier from initserver.
			uid := info.Capabilities.ServerUID
			if uid == "" && publicKey != "" {
				uid = string(identity.UID(publicKey, info.Capabilities.UIDAlgorithm))
			}
			s.mu.Lock()
			if s.generation == gen {
				s.serverUID = uid
			}
			s.mu.Unlock()
		},
	}
}

func (s *Session) bindClientEvents(cli *tsclient.Client, gen uint64, sessionCtx context.Context) {
	cli.OnConnected(func(tsclient.ConnectedEvent) {
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}
		s.finishConnectingLocked()
		s.reconnecting = false
		s.lastError = ""
		s.appendSystemLocked(ts.TextMessageTargetServer, locales.ConnectedServer())
		s.mu.Unlock()
		s.notify()
	})

	cli.OnViewReady(func(tsclient.ViewReadyEvent) {
		s.mu.RLock()
		active := s.generation == gen && s.client == cli
		s.mu.RUnlock()
		if !active {
			return
		}
		s.syncInitialClientStateOnce(sessionCtx, cli, gen)
		s.notify()
	})

	cli.OnViewChanged(func(tsclient.ViewChangedEvent) {
		s.mu.RLock()
		active := s.generation == gen && s.client == cli
		s.mu.RUnlock()
		if !active {
			return
		}
		s.notify()
	})

	cli.OnDisconnected(func(ev tsclient.DisconnectedEvent) {
		s.handleDisconnected(cli, gen, ev)
	})

	cli.OnKicked(func(ev tsclient.KickedEvent) {
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}
		msg := locales.KickedBy(ev.InvokerName)
		if ev.ReasonMessage != "" {
			msg = locales.ErrorDetail(msg, ev.ReasonMessage)
		}
		s.appendSystemLocked(ts.TextMessageTargetServer, msg)
		s.mu.Unlock()
		s.notify()
	})

	cli.OnPoked(func(ev tsclient.PokeEvent) {
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}
		body := locales.PokedBy(ev.InvokerName)
		if ev.Message != "" {
			body = locales.ErrorDetail(body, ev.Message)
		}
		s.appendSystemLocked(ts.TextMessageTargetServer, body)
		s.messages[len(s.messages)-1].Poke = true
		s.mu.Unlock()
		s.notify()
	})

	cli.OnTextMessage(func(ev tsclient.TextMessageEvent) {
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}

		var channelID ts.ChannelID
		if ev.TargetMode == ts.TextMessageTargetChannel {
			channelID = cli.ChannelID()
		}

		s.appendMessageLocked(ChatMessage{
			Target:     ev.TargetMode,
			ChannelID:  channelID,
			SenderID:   ev.InvokerID,
			SenderUID:  ev.InvokerUID,
			SenderName: ev.InvokerName,
			Body:       ev.Message,
		})
		s.mu.Unlock()
		s.notify()
	})
}

func (s *Session) handleDisconnected(cli *tsclient.Client, gen uint64, ev tsclient.DisconnectedEvent) {
	s.mu.Lock()
	if s.generation != gen || s.client != cli {
		s.mu.Unlock()
		return
	}
	s.reconnecting = ev.WillReconnect
	if ev.WillReconnect {
		s.connectLogs = nil
		s.connectLogLevel.Set(slog.LevelDebug)
	}
	s.resetClientSyncLocked()
	if !ev.WillReconnect {
		s.speaking = nil
	}
	if ev.Err != nil {
		s.lastError = ev.Err.Error()
		if ev.WillReconnect {
			s.appendSystemLocked(ts.TextMessageTargetServer, locales.Interrupted(fmt.Sprint(ev.Err)))
		} else {
			s.appendSystemLocked(ts.TextMessageTargetServer, locales.LostConnection(fmt.Sprint(ev.Err)))
		}
	} else {
		s.appendSystemLocked(ts.TextMessageTargetServer, locales.LeftServer())
	}
	s.mu.Unlock()
	if !ev.WillReconnect {
		s.voice.DetachClient(cli)
	}
	s.notify()
}

func (s *Session) syncInitialClientStateOnce(ctx context.Context, cli *tsclient.Client, gen uint64) {
	s.mu.Lock()
	if s.generation != gen || s.client != cli {
		s.mu.Unlock()
		return
	}
	version := s.clientSyncVersionLocked()
	if version.session != 0 && s.syncedSession == version.session {
		s.mu.Unlock()
		return
	}
	s.syncedSession = version.session
	s.mu.Unlock()

	go func() {
		if err := cli.SubscribeAllChannels(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.recordBackgroundError(version, err)
		}

		if err := s.syncClientState(ctx, version, 0); err != nil && !errors.Is(err, context.Canceled) {
			s.recordBackgroundError(version, err)
		}
	}()
}

func (s *Session) recordBackgroundError(version clientSyncVersion, err error) {
	s.mu.Lock()
	if !s.canSyncLocked(version) {
		s.mu.Unlock()
		return
	}
	s.appendSystemLocked(ts.TextMessageTargetServer, err.Error())
	s.mu.Unlock()
	s.notify()
}

func (s *Session) appendMessageLocked(msg ChatMessage) {
	s.nextMessageID++
	msg.ID = s.nextMessageID
	msg.SentAt = time.Now()
	s.messages = appendHistory(s.messages, msg, 1000)
}

// Snapshots share the backing array. Drop old entries in batches without overwriting published data.
func appendHistory[T any](history []T, value T, limit int) []T {
	if len(history) >= limit {
		keep := limit * 3 / 4
		trimmed := make([]T, keep, limit)
		copy(trimmed, history[len(history)-keep:])
		history = trimmed
	}
	return append(history, value)
}

func (s *Session) appendSystemLocked(target ts.TextMessageTarget, body string) {
	s.appendMessageLocked(ChatMessage{
		Target: target,
		Body:   body,
		System: true,
	})
}

func (s *Session) failConnectSetup(gen uint64, err error) {
	s.mu.Lock()
	if s.generation == gen {
		s.finishConnectingLocked()
		s.reconnecting = false
		if errors.Is(err, context.Canceled) {
			s.bookmarkID = ""
			s.address = ""
			s.lastError = ""
			s.connectLogs = nil
		} else {
			s.lastError = err.Error()
		}
	}
	s.mu.Unlock()
	s.notify()
}

type logLineWriter struct {
	emit func(string)
}

func (w logLineWriter) Write(p []byte) (int, error) {
	for line := range strings.SplitSeq(strings.TrimRight(string(p), "\r\n"), "\n") {
		if line != "" {
			w.emit(line)
		}
	}
	return len(p), nil
}

func (s *Session) finishConnectingLocked() {
	s.connecting = false
	s.connectLogLevel.Set(slog.LevelError + 1)
}

func (s *Session) newConnectLogger(gen uint64) *slog.Logger {
	handler := slog.NewTextHandler(logLineWriter{
		emit: func(line string) {
			s.appendConnectLog(gen, line)
		},
	}, &slog.HandlerOptions{
		Level: &s.connectLogLevel,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				return slog.String(slog.TimeKey, a.Value.Time().Format("15:04:05.000"))
			}
			return a
		},
	})
	return slog.New(handler)
}

func (s *Session) appendLogLocked(line string) {
	s.nextLogID++
	s.connectLogs = appendHistory(s.connectLogs, LogEntry{ID: s.nextLogID, Line: line}, 500)
}

// ConnectionLogs returns the current read-only history without building a server snapshot.
func (s *Session) ConnectionLogs() []LogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clip(s.connectLogs)
}

func (s *Session) SetStreamLogCallback(fn func()) {
	s.mu.Lock()
	s.onStreamLog = fn
	s.mu.Unlock()
}

func (s *Session) appendConnectLog(gen uint64, line string) {
	s.mu.Lock()
	if s.generation != gen || (!s.connecting && !s.reconnecting) {
		s.mu.Unlock()
		return
	}
	s.appendLogLocked(line)
	s.mu.Unlock()
	s.notify()
}

// ForgetConnection drops the last account's reconnect parameters on sign-out.
func (s *Session) ForgetConnection(ctx context.Context) error {
	s.cancelInFlightConnect()
	s.transitionMu.Lock()
	defer s.transitionMu.Unlock()
	s.mu.Lock()
	s.hasLastParams = false
	s.lastParams = ConnectParams{}
	s.nickname = ""
	s.mu.Unlock()
	return s.disconnectLocked(ctx, true)
}

func (s *Session) appendStreamLog(gen, connection uint64, message string) {
	line := "time=" + time.Now().Format("15:04:05.000") + " level=DEBUG [live] " + message
	s.mu.Lock()
	if s.generation != gen || s.client == nil || s.client.Session() != connection || s.streams == nil || s.reconnecting {
		s.mu.Unlock()
		return
	}
	s.appendLogLocked(line)
	changed := s.onStreamLog
	s.mu.Unlock()
	if changed != nil {
		changed()
	}
}

func (s *Session) Streams(gen, connection uint64) (*stream.Streams, func(string), error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if gen != s.generation || s.client == nil || s.client.Session() != connection || s.streams == nil || !s.streams.Supported() || s.reconnecting {
		return nil, nil, ErrStaleSession
	}
	return s.streams, func(message string) { s.appendStreamLog(gen, connection, message) }, nil
}
