package teamspeak

import (
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/identity"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/locales"
)

// ConnectParams holds the inputs needed to open a TeamSpeak voice session.
type ConnectParams struct {
	Identity           *identity.Identity
	ChannelPassword    string
	BookmarkID         string
	Address            string
	Nickname           string
	ServerPassword     string
	DefaultChannel     string
	DisableMyTeamSpeak bool
}

// ChatMessage represents a single rendered chat line in a channel, server, or private thread.
type ChatMessage struct {
	ID         uint64
	Target     ts.TextMessageTarget
	ChannelID  ts.ChannelID
	SenderID   ts.ClientID
	SenderUID  ts.UID
	SenderName string
	Body       string
	SentAt     time.Time
	System     bool
	Poke       bool
}

type LogEntry struct {
	ID   uint64
	Line string
}

// ServerSnapshot is an immutable view of the active TeamSpeak session for the desktop UI.
type ServerSnapshot struct {
	Revision        uint64
	SessionGen      uint64
	StreamP2P       bool
	Streams         []stream.Info
	ConnectionID    uint64
	ServerUID       string
	ShareAccount    bool
	BookmarkID      string
	Address         string
	Nickname        string
	HasLastConnect  bool
	Status          ts.Status
	ConnectPhase    tsclient.ConnectPhase
	Reconnecting    bool
	View            tsclient.ServerView
	SelfID          ts.ClientID
	SelfChannelID   ts.ChannelID
	MicrophoneMuted bool // Manual mute; SpeakerMuted also silences input.
	ChannelMuted    bool // Safety mute after landing outside the previous channel.
	SpeakerMuted    bool
	Away            bool
	AwayMessage     string
	Speaking        map[ts.ClientID]bool
	Messages        []ChatMessage
	Notifications   []Notification
	ConnectLogs     []LogEntry
	LastError       string
}

// ServerTitle returns the live virtual server name when available, falling back to address.
func (s ServerSnapshot) ServerTitle() string {
	if name := s.View.Server.Name; name != "" {
		return name
	}
	if s.Address != "" {
		return s.Address
	}
	return locales.Disconnected()
}

// SelfNickname returns the active nickname from ServerView or the configured fallback.
func (s ServerSnapshot) SelfNickname() string {
	if s.View.Self != nil && s.View.Self.Nickname != "" {
		return s.View.Self.Nickname
	}
	return s.Nickname
}
