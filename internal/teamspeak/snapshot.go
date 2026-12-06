package teamspeak

import (
	"context"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
)

// ConnectParams holds the inputs needed to open a TeamSpeak voice session.
type ConnectParams struct {
	BookmarkID     string
	Address        string
	Nickname       string
	ServerPassword string
	DefaultChannel string
}

// ChatMessage represents a single rendered chat line in a channel, server, or private thread.
type ChatMessage struct {
	ID         uint64
	Target     ts.TextMessageTarget
	PeerID     ts.ClientID
	PeerName   string
	SenderID   ts.ClientID
	SenderName string
	Body       string
	SentAt     time.Time
	System     bool
}

// ServerSnapshot is an immutable view of the active TeamSpeak session for the desktop UI.
type ServerSnapshot struct {
	BookmarkID      string
	Address         string
	Nickname        string
	Status          ts.Status
	Reconnecting    bool
	View            tsclient.ServerView
	SelfID          ts.ClientID
	SelfChannelID   ts.ChannelID
	RoundTrip       time.Duration
	HasRoundTrip    bool
	MicrophoneMuted bool
	SpeakerMuted    bool
	Speaking        map[ts.ClientID]bool
	Messages        []ChatMessage
	LastError       string
}

// ServerTitle returns the live virtual server name when available, falling back to address.
func (s ServerSnapshot) ServerTitle() string {
	if name := s.View.ServerName(); name != "" {
		return name
	}
	if s.Address != "" {
		return s.Address
	}
	return "未连接"
}

// SelfNickname returns the active nickname from ServerView or the configured fallback.
func (s ServerSnapshot) SelfNickname() string {
	if s.View.Self != nil && s.View.Self.Nickname != "" {
		return s.View.Self.Nickname
	}
	return s.Nickname
}

// Service defines the TeamSpeak session operations used by the desktop UI.
type Service interface {
	Snapshot() ServerSnapshot
	Connect(ctx context.Context, params ConnectParams) error
	Disconnect(ctx context.Context) error
	MoveToChannel(ctx context.Context, channelID ts.ChannelID, password string) error
	SendMessage(ctx context.Context, target ts.TextMessageTarget, peerID ts.ClientID, message string) error
	SetMicrophoneMuted(ctx context.Context, muted bool) error
	SetSpeakerMuted(ctx context.Context, muted bool) error
	ChannelDetails(ctx context.Context, channelID ts.ChannelID) (ts.Channel, error)
	OnChange(fn func(ServerSnapshot)) func()
}
