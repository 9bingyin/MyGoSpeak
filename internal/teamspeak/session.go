package teamspeak

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

var (
	ErrEmptyAddress    = errors.New("server address is required")
	ErrEmptyNickname   = errors.New("nickname is required")
	ErrNoPrivateTarget = errors.New("private message target is required")
	ErrStaleSession    = errors.New("session changed")
	ErrNoPreviousConn  = errors.New("no previous connection parameters")
)

// Session manages a single active teamspeak-go client and publishes immutable snapshots.
type Session struct {
	identities *storage.IdentityStore
	voice      VoiceController

	// transitionMu serializes Connect and Disconnect lifecycle transitions without
	// blocking Snapshot reads or normal commands.
	transitionMu sync.Mutex

	mu              sync.RWMutex
	generation      uint64
	client          *tsclient.Client
	sessionCancel   context.CancelFunc
	connectCancel   context.CancelFunc
	syncedSession   uint64
	hasLastParams   bool
	lastParams      ConnectParams
	bookmarkID      string
	address         string
	nickname        string
	connecting      bool
	reconnecting    bool
	microphoneMuted bool
	speakerMuted    bool
	speaking        map[ts.ClientID]bool
	speakerLevels   map[ts.ClientID]audioengine.SpeakerLevel
	lastError       string
	connectLogs     []string
	nextMessageID   uint64
	messages        []ChatMessage
	nextListenerID  uint64
	listeners       map[uint64]func(ServerSnapshot)
}

// NewSession creates a Session backed by the given IdentityStore and optional VoiceController.
func NewSession(identities *storage.IdentityStore, voice VoiceController) *Session {
	if voice == nil {
		voice = noopVoiceController{}
	}
	s := &Session{
		identities: identities,
		voice:      voice,
		listeners:  make(map[uint64]func(ServerSnapshot)),
	}
	voice.SetCallbacks(
		func(active map[ts.ClientID]bool, levels map[ts.ClientID]audioengine.SpeakerLevel) {
			s.mu.Lock()
			s.speaking = maps.Clone(active)
			s.speakerLevels = maps.Clone(levels)
			s.mu.Unlock()
			s.notify()
		},
		func(err error) {
			if err == nil {
				return
			}
			s.mu.Lock()
			s.lastError = err.Error()
			s.appendSystemLocked(ts.TextMessageTargetServer, fmt.Sprintf("语音设备提示：%v", err))
			s.mu.Unlock()
			s.notify()
		},
	)
	return s
}

// OnChange subscribes to session snapshot updates and returns an unsubscribe function.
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
	return s.snapshotLocked()
}

func (s *Session) snapshotLocked() ServerSnapshot {
	snap := ServerSnapshot{
		SessionGen:      s.generation,
		BookmarkID:      s.bookmarkID,
		Address:         s.address,
		Nickname:        s.nickname,
		HasLastConnect:  s.hasLastParams,
		Status:          ts.StatusDisconnected,
		Reconnecting:    s.reconnecting,
		MicrophoneMuted: s.microphoneMuted,
		SpeakerMuted:    s.speakerMuted,
		Speaking:        maps.Clone(s.speaking),
		SpeakerLevels:   maps.Clone(s.speakerLevels),
		Messages:        slices.Clone(s.messages),
		ConnectLogs:     slices.Clone(s.connectLogs),
		LastError:       s.lastError,
	}

	if s.client != nil {
		snap.Status = s.client.Status()
		if s.connecting && snap.Status == ts.StatusDisconnected {
			snap.Status = ts.StatusConnecting
		}
		snap.View = s.client.View()
		snap.SelfID = s.client.ClientID()
		snap.SelfChannelID = s.client.ChannelID()
		if rtt, ok := s.client.RoundTrip(); ok {
			snap.RoundTrip = rtt.Mean
			snap.HasRoundTrip = true
		}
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

	if err := s.disconnectLocked(ctx); err != nil {
		return err
	}

	connectCtx, connectCancel := context.WithCancel(ctx)
	defer connectCancel()

	s.mu.Lock()
	s.generation++
	gen := s.generation
	s.connectCancel = connectCancel
	s.syncedSession = 0
	s.hasLastParams = true
	s.lastParams = params
	s.bookmarkID = params.BookmarkID
	s.address = address
	s.nickname = nickname
	s.connecting = true
	s.reconnecting = false
	s.speaking = nil
	s.speakerLevels = nil
	s.lastError = ""
	s.messages = nil
	s.connectLogs = nil
	s.mu.Unlock()
	s.notify()

	id, err := s.identities.LoadOrCreate(connectCtx)
	if err != nil {
		s.failConnectSetup(gen, err)
		return err
	}

	logger := s.newConnectLogger(gen)
	opts := []tsclient.Option{
		tsclient.WithLogger(logger),
		tsclient.WithReconnect(tsclient.ReconnectOptions{}),
	}
	if params.ServerPassword != "" {
		opts = append(opts, tsclient.WithServerPassword(params.ServerPassword))
	}
	if channel := strings.TrimSpace(params.DefaultChannel); channel != "" {
		opts = append(opts, tsclient.WithDefaultChannel(channel))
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
		s.connecting = false
	}
	if err != nil {
		if stillActive {
			s.client = nil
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
	return s.disconnectLocked(ctx)
}

func (s *Session) disconnectLocked(ctx context.Context) error {
	s.mu.Lock()
	cli := s.client
	sessionCancel := s.sessionCancel
	wasActive := cli != nil || s.connecting || s.reconnecting || s.address != "" || len(s.messages) > 0
	s.client = nil
	s.sessionCancel = nil
	s.connectCancel = nil
	s.connecting = false
	s.reconnecting = false
	s.bookmarkID = ""
	s.address = ""
	s.speaking = nil
	s.speakerLevels = nil
	s.messages = nil
	s.connectLogs = nil
	s.lastError = ""
	s.mu.Unlock()

	if sessionCancel != nil {
		sessionCancel()
	}
	s.voice.DetachClient(cli)

	var err error
	if cli != nil {
		err = cli.Disconnect(ctx)
	}
	if wasActive {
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

// SetMicrophoneMuted updates the local microphone mute state and syncs it to the server.
func (s *Session) SetMicrophoneMuted(ctx context.Context, muted bool) error {
	s.mu.Lock()
	s.microphoneMuted = muted
	cli := s.client
	s.mu.Unlock()

	s.voice.SetMicrophoneMuted(muted)
	s.notify()

	if cli == nil || cli.Status() != ts.StatusConnected {
		return nil
	}
	return cli.UpdateClient(ctx, ts.ClientUpdateOptions{IsInputMuted: &muted})
}

// SetSpeakerMuted updates the local speaker mute (deafen) state and syncs it to the server.
func (s *Session) SetSpeakerMuted(ctx context.Context, muted bool) error {
	s.mu.Lock()
	s.speakerMuted = muted
	cli := s.client
	s.mu.Unlock()

	s.voice.SetSpeakerMuted(muted)
	s.notify()

	if cli == nil || cli.Status() != ts.StatusConnected {
		return nil
	}
	return cli.UpdateClient(ctx, ts.ClientUpdateOptions{IsOutputMuted: &muted})
}

// ChannelDetails fetches the full channel record including its description on demand.
func (s *Session) ChannelDetails(ctx context.Context, sessionGen uint64, channelID ts.ChannelID) (ts.Channel, error) {
	cli, err := s.activeConnectedClient(sessionGen)
	if err != nil {
		return ts.Channel{}, err
	}
	return cli.GetChannelInfo(ctx, channelID)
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

func (s *Session) bindClientEvents(cli *tsclient.Client, gen uint64, sessionCtx context.Context) {
	cli.OnConnected(func(tsclient.ConnectedEvent) {
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}
		s.connecting = false
		s.reconnecting = false
		s.lastError = ""
		s.appendSystemLocked(ts.TextMessageTargetServer, "已连接到服务器")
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
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}
		s.reconnecting = ev.WillReconnect
		if !ev.WillReconnect {
			s.speaking = nil
			s.speakerLevels = nil
		}
		if ev.Err != nil {
			s.lastError = ev.Err.Error()
			if ev.WillReconnect {
				s.appendSystemLocked(ts.TextMessageTargetServer, fmt.Sprintf("连接中断，正在重连：%v", ev.Err))
			} else {
				s.appendSystemLocked(ts.TextMessageTargetServer, fmt.Sprintf("连接已断开：%v", ev.Err))
			}
		} else {
			s.appendSystemLocked(ts.TextMessageTargetServer, "已断开连接")
		}
		s.mu.Unlock()
		if !ev.WillReconnect {
			s.voice.DetachClient(cli)
		}
		s.notify()
	})

	cli.OnKicked(func(ev tsclient.KickedEvent) {
		s.mu.Lock()
		if s.generation != gen || s.client != cli {
			s.mu.Unlock()
			return
		}
		msg := fmt.Sprintf("被 %s 移出", ev.InvokerName)
		if ev.ReasonMessage != "" {
			msg += "：" + ev.ReasonMessage
		}
		s.appendSystemLocked(ts.TextMessageTargetServer, msg)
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

		peerID := ts.ClientID(0)
		peerName := ""
		if ev.TargetMode == ts.TextMessageTargetClient {
			if ev.InvokerID == cli.ClientID() {
				peerID = ev.TargetID
				if peer, ok := cli.View().Client(peerID); ok {
					peerName = peer.Nickname
				}
			} else {
				peerID = ev.InvokerID
				peerName = ev.InvokerName
			}
		}

		s.nextMessageID++
		s.messages = append(s.messages, ChatMessage{
			ID:         s.nextMessageID,
			Target:     ev.TargetMode,
			ChannelID:  channelID,
			PeerID:     peerID,
			PeerName:   peerName,
			SenderID:   ev.InvokerID,
			SenderName: ev.InvokerName,
			Body:       ev.Message,
			SentAt:     time.Now(),
		})
		s.mu.Unlock()
		s.notify()
	})
}

func (s *Session) syncInitialClientStateOnce(ctx context.Context, cli *tsclient.Client, gen uint64) {
	sessNum := cli.Session()
	s.mu.Lock()
	if s.generation != gen || s.client != cli || (sessNum != 0 && s.syncedSession == sessNum) {
		s.mu.Unlock()
		return
	}
	if sessNum != 0 {
		s.syncedSession = sessNum
	}
	micMuted := s.microphoneMuted
	speakerMuted := s.speakerMuted
	s.mu.Unlock()

	go func() {
		if err := cli.SubscribeAllChannels(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.recordBackgroundError(cli, gen, err)
		}

		s.mu.RLock()
		active := s.generation == gen && s.client == cli
		s.mu.RUnlock()
		if !active || (!micMuted && !speakerMuted) {
			return
		}

		opts := ts.ClientUpdateOptions{}
		if micMuted {
			opts.IsInputMuted = &micMuted
		}
		if speakerMuted {
			opts.IsOutputMuted = &speakerMuted
		}
		if err := cli.UpdateClient(ctx, opts); err != nil && !errors.Is(err, context.Canceled) {
			s.recordBackgroundError(cli, gen, err)
		}
	}()
}

func (s *Session) recordBackgroundError(cli *tsclient.Client, gen uint64, err error) {
	s.mu.Lock()
	if s.generation != gen || s.client != cli {
		s.mu.Unlock()
		return
	}
	s.lastError = err.Error()
	s.mu.Unlock()
	s.notify()
}

func (s *Session) appendSystemLocked(target ts.TextMessageTarget, body string) {
	s.nextMessageID++
	s.messages = append(s.messages, ChatMessage{
		ID:     s.nextMessageID,
		Target: target,
		Body:   body,
		SentAt: time.Now(),
		System: true,
	})
}

func (s *Session) failConnectSetup(gen uint64, err error) {
	s.mu.Lock()
	if s.generation == gen {
		s.connecting = false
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

func (s *Session) newConnectLogger(gen uint64) *slog.Logger {
	handler := slog.NewTextHandler(logLineWriter{
		emit: func(line string) {
			s.appendConnectLog(gen, line)
		},
	}, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				return slog.String(slog.TimeKey, a.Value.Time().Format("15:04:05.000"))
			}
			return a
		},
	})
	return slog.New(handler)
}

func (s *Session) appendConnectLog(gen uint64, line string) {
	s.mu.Lock()
	if s.generation != gen || (!s.connecting && !s.reconnecting) {
		s.mu.Unlock()
		return
	}
	s.connectLogs = append(s.connectLogs, line)
	s.mu.Unlock()
	s.notify()
}
