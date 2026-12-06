package teamspeak

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/storage"
)

const (
	maxChatMessages = 500
	commandTimeout  = 10 * time.Second
)

// Session manages a single active teamspeak-go client and publishes immutable snapshots.
type Session struct {
	identities *storage.IdentityStore
	voice      VoiceController

	mu              sync.RWMutex
	client          *tsclient.Client
	bookmarkID      string
	address         string
	nickname        string
	reconnecting    bool
	microphoneMuted bool
	speakerMuted    bool
	speaking        map[ts.ClientID]bool
	lastError       string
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
		BookmarkID:      s.bookmarkID,
		Address:         s.address,
		Nickname:        s.nickname,
		Status:          ts.StatusDisconnected,
		Reconnecting:    s.reconnecting,
		MicrophoneMuted: s.microphoneMuted,
		SpeakerMuted:    s.speakerMuted,
		Speaking:        maps.Clone(s.speaking),
		Messages:        slices.Clone(s.messages),
		LastError:       s.lastError,
	}

	if s.client != nil {
		snap.Status = s.client.Status()
		snap.View = s.client.View()
		snap.SelfID = s.client.ClientID()
		snap.SelfChannelID = s.client.ChannelID()
		if rtt, ok := s.client.RoundTrip(); ok {
			snap.RoundTrip = rtt.Mean
			snap.HasRoundTrip = true
		}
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

// Connect establishes a TeamSpeak session, disconnecting any previous active connection first.
func (s *Session) Connect(ctx context.Context, params ConnectParams) error {
	address := strings.TrimSpace(params.Address)
	nickname := strings.TrimSpace(params.Nickname)
	if address == "" {
		return errors.New("服务器地址不能为空")
	}
	if nickname == "" {
		return errors.New("昵称不能为空")
	}

	if err := s.Disconnect(ctx); err != nil {
		return fmt.Errorf("disconnect previous session: %w", err)
	}

	id, err := s.identities.LoadOrCreate(ctx)
	if err != nil {
		return fmt.Errorf("load identity: %w", err)
	}

	opts := []tsclient.Option{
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
		return fmt.Errorf("create teamspeak client: %w", err)
	}

	s.bindClientEvents(cli)

	s.mu.Lock()
	s.client = cli
	s.bookmarkID = params.BookmarkID
	s.address = address
	s.nickname = nickname
	s.reconnecting = false
	s.lastError = ""
	s.messages = nil
	s.appendSystemLocked(ts.TextMessageTargetServer, fmt.Sprintf("正在连接到 %s…", address))
	s.mu.Unlock()
	s.notify()

	if err := cli.Connect(ctx); err != nil {
		s.mu.Lock()
		if s.client == cli {
			s.lastError = err.Error()
			s.reconnecting = false
			s.appendSystemLocked(ts.TextMessageTargetServer, fmt.Sprintf("连接失败：%v", err))
		}
		s.mu.Unlock()
		s.notify()
		return fmt.Errorf("connect to %s: %w", address, err)
	}

	s.syncInitialClientState(cli)
	s.voice.AttachClient(cli)
	s.notify()
	return nil
}

// Disconnect closes the active TeamSpeak connection, if any.
func (s *Session) Disconnect(ctx context.Context) error {
	s.voice.DetachClient()

	s.mu.Lock()
	cli := s.client
	s.client = nil
	s.reconnecting = false
	s.speaking = nil
	s.lastError = ""
	s.mu.Unlock()

	if cli == nil {
		return nil
	}

	disconnectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := cli.Disconnect(disconnectCtx)
	s.notify()
	if err != nil {
		return fmt.Errorf("disconnect teamspeak client: %w", err)
	}
	return nil
}

// MoveToChannel moves the local client into channelID.
func (s *Session) MoveToChannel(ctx context.Context, channelID ts.ChannelID, password string) error {
	cli, err := s.activeConnectedClient()
	if err != nil {
		return err
	}

	if err := cli.MoveClient(ctx, cli.ClientID(), channelID, ts.ClientMoveOptions{Password: password}); err != nil {
		return fmt.Errorf("move to channel %d: %w", channelID, err)
	}
	s.notify()
	return nil
}

// SendMessage sends a text message to the current channel, the virtual server, or a peer client.
func (s *Session) SendMessage(ctx context.Context, target ts.TextMessageTarget, peerID ts.ClientID, message string) error {
	body := strings.TrimSpace(message)
	if body == "" {
		return nil
	}

	cli, err := s.activeConnectedClient()
	if err != nil {
		return err
	}

	switch target {
	case ts.TextMessageTargetChannel:
		if err := cli.SendChannelMessage(ctx, body); err != nil {
			return fmt.Errorf("send channel message: %w", err)
		}
	case ts.TextMessageTargetServer:
		if err := cli.SendServerMessage(ctx, body); err != nil {
			return fmt.Errorf("send server message: %w", err)
		}
	case ts.TextMessageTargetClient:
		if peerID == 0 {
			return errors.New("未选择私聊对象")
		}
		if err := cli.SendPrivateMessage(ctx, peerID, body); err != nil {
			return fmt.Errorf("send private message to %d: %w", peerID, err)
		}
	default:
		return fmt.Errorf("unsupported text target %d", target)
	}
	return nil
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
	if err := cli.UpdateClient(ctx, ts.ClientUpdateOptions{IsInputMuted: &muted}); err != nil {
		return fmt.Errorf("update input mute state: %w", err)
	}
	return nil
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
	if err := cli.UpdateClient(ctx, ts.ClientUpdateOptions{IsOutputMuted: &muted}); err != nil {
		return fmt.Errorf("update output mute state: %w", err)
	}
	return nil
}

// ChannelDetails fetches the full channel record including its description on demand.
func (s *Session) ChannelDetails(ctx context.Context, channelID ts.ChannelID) (ts.Channel, error) {
	cli, err := s.activeConnectedClient()
	if err != nil {
		return ts.Channel{}, err
	}
	ch, err := cli.GetChannelInfo(ctx, channelID)
	if err != nil {
		return ts.Channel{}, fmt.Errorf("get channel info %d: %w", channelID, err)
	}
	return ch, nil
}

func (s *Session) activeConnectedClient() (*tsclient.Client, error) {
	s.mu.RLock()
	cli := s.client
	s.mu.RUnlock()

	if cli == nil || cli.Status() != ts.StatusConnected {
		return nil, errors.New("当前未连接到服务器")
	}
	return cli, nil
}

func (s *Session) bindClientEvents(cli *tsclient.Client) {
	cli.OnConnected(func(tsclient.ConnectedEvent) {
		s.mu.Lock()
		if s.client != cli {
			s.mu.Unlock()
			return
		}
		s.reconnecting = false
		s.lastError = ""
		s.appendSystemLocked(ts.TextMessageTargetServer, "已连接到服务器")
		s.mu.Unlock()
		s.notify()
	})

	cli.OnViewReady(func(tsclient.ViewReadyEvent) {
		s.mu.RLock()
		active := s.client == cli
		s.mu.RUnlock()
		if !active {
			return
		}
		s.syncInitialClientState(cli)
		s.notify()
	})

	cli.OnViewChanged(func(tsclient.ViewChangedEvent) {
		s.mu.RLock()
		active := s.client == cli
		s.mu.RUnlock()
		if !active {
			return
		}
		s.notify()
	})

	cli.OnDisconnected(func(ev tsclient.DisconnectedEvent) {
		s.mu.Lock()
		if s.client != cli {
			s.mu.Unlock()
			return
		}
		s.reconnecting = ev.WillReconnect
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
			s.voice.DetachClient()
		}
		s.notify()
	})

	cli.OnKicked(func(ev tsclient.KickedEvent) {
		s.mu.Lock()
		if s.client != cli {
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
		if s.client != cli {
			s.mu.Unlock()
			return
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
			PeerID:     peerID,
			PeerName:   peerName,
			SenderID:   ev.InvokerID,
			SenderName: ev.InvokerName,
			Body:       ev.Message,
			SentAt:     time.Now(),
		})
		if len(s.messages) > maxChatMessages {
			s.messages = slices.Clone(s.messages[len(s.messages)-maxChatMessages:])
		}
		s.mu.Unlock()
		s.notify()
	})
}

func (s *Session) syncInitialClientState(cli *tsclient.Client) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		defer cancel()

		_ = cli.SubscribeAllChannels(ctx)

		s.mu.RLock()
		micMuted := s.microphoneMuted
		speakerMuted := s.speakerMuted
		active := s.client == cli
		s.mu.RUnlock()

		if !active {
			return
		}
		if micMuted || speakerMuted {
			opts := ts.ClientUpdateOptions{}
			if micMuted {
				opts.IsInputMuted = &micMuted
			}
			if speakerMuted {
				opts.IsOutputMuted = &speakerMuted
			}
			_ = cli.UpdateClient(ctx, opts)
		}
	}()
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
	if len(s.messages) > maxChatMessages {
		s.messages = slices.Clone(s.messages[len(s.messages)-maxChatMessages:])
	}
}
