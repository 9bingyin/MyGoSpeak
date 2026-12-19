package teamspeak

import (
	"errors"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/stream"
)

// Notification retains causes that cannot be reconstructed from two server views.
type Notification struct {
	ID         uint64
	Kind, Name string
	Channel    ts.ChannelID
	StreamID   stream.ID
}

func (s *Session) addNotificationLocked(n Notification) {
	s.nextNotificationID++
	n.ID = s.nextNotificationID
	s.notifications = appendHistory(s.notifications, n, 32)
}

func (s *Session) publishNotification(cli *tsclient.Client, gen uint64, n Notification) bool {
	if n.Kind == "" || n.Channel != 0 && n.Channel != cli.ChannelID() {
		return false
	}
	s.mu.Lock()
	if s.client != cli || s.generation != gen || s.syncedSession == 0 || s.syncedSession != cli.Session() {
		s.mu.Unlock()
		return false
	}
	s.addNotificationLocked(n)
	s.mu.Unlock()
	s.notify()
	return true
}

func (s *Session) streamNotification(cli *tsclient.Client, gen uint64, info stream.Info, started bool) bool {
	if info.ClientID == cli.ClientID() || info.ID == "" {
		return false
	}
	member, ok := cli.View().Client(info.ClientID)
	if !ok || member.ChannelID == 0 || member.ChannelID != cli.ChannelID() {
		return false
	}
	kind := "live_"
	if info.Source != nil && *info.Source == stream.SourceCamera {
		kind = "video_"
	}
	if started {
		kind += "start"
	} else {
		kind += "stop"
	}
	return s.publishNotification(cli, gen, Notification{Kind: kind, Name: member.Nickname, Channel: member.ChannelID, StreamID: info.ID})
}

func disconnectNotice(err error) string {
	if err == nil {
		return "disconnect"
	}
	if removed, ok := errors.AsType[*tsclient.RemovedError](err); ok {
		switch removed.Reason {
		case ts.ReasonKickServer:
			return "self_kick_server"
		case ts.ReasonKickServerBan:
			return "self_ban"
		}
	}
	return "lost"
}

func memberNotice(reason ts.Reason, entering, server bool) string {
	if entering {
		switch reason {
		case ts.ReasonMoved:
			return "moved_in"
		case ts.ReasonKickChannel:
			return "kicked_in"
		case ts.ReasonNone:
			if server {
				return "member_connected"
			}
			return "user_join"
		}
	} else {
		switch reason {
		case ts.ReasonMoved:
			return "moved_out"
		case ts.ReasonKickChannel:
			return "member_kick_channel"
		case ts.ReasonKickServer:
			return "member_kick_server"
		case ts.ReasonKickServerBan:
			return "member_ban"
		case ts.ReasonLostConnection:
			return "member_lost"
		case ts.ReasonDisconnect, ts.ReasonServerStop, ts.ReasonServerShutdown:
			return "member_disconnected"
		case ts.ReasonNone:
			if server {
				return "member_disconnected"
			}
			return "user_leave"
		}
	}
	return ""
}

func (s *Session) bindNotifications(cli *tsclient.Client, gen uint64) {
	emit := func(kind, name string, channel ts.ChannelID) {
		s.publishNotification(cli, gen, Notification{Kind: kind, Name: name, Channel: channel})
	}
	cli.OnClientEnter(func(e tsclient.ClientEnterEvent) {
		if e.ID == cli.ClientID() || e.Type != ts.ClientTypeVoice || e.Reason == nil || e.ChannelID == 0 {
			return
		}
		emit(memberNotice(*e.Reason, true, e.FromChannelID != nil && *e.FromChannelID == 0), e.Nickname, e.ChannelID)
	})
	cli.OnClientLeave(func(e tsclient.ClientLeaveEvent) {
		if e.ClientID == cli.ClientID() || e.Previous == nil || e.Previous.Type != ts.ClientTypeVoice || e.Previous.ChannelID == 0 {
			return
		}
		emit(memberNotice(e.Reason, false, e.TargetChannelID != nil && *e.TargetChannelID == 0), e.Previous.Nickname, e.Previous.ChannelID)
	})
	cli.OnClientMoved(func(e tsclient.ClientMovedEvent) {
		if e.ClientID == cli.ClientID() {
			switch e.Reason {
			case ts.ReasonMoved:
				ch, _ := cli.View().Channel(e.TargetChannelID)
				emit("self_moved", ch.Name, e.TargetChannelID)
			case ts.ReasonKickChannel:
				emit("self_kick_channel", "", e.TargetChannelID)
			case ts.ReasonNone:
				emit("user_moved", "", e.TargetChannelID)
			}
			return
		}
		ch := cli.ChannelID()
		if ch == 0 || e.TargetChannelID != ch && (e.FromChannelID == nil || *e.FromChannelID != ch) {
			return
		}
		if member, ok := cli.View().Client(e.ClientID); ok && member.Type == ts.ClientTypeVoice {
			emit(memberNotice(e.Reason, e.TargetChannelID == ch, false), member.Nickname, ch)
		}
	})
	cli.OnClientUpdated(func(e tsclient.ClientUpdatedEvent) {
		if e.ClientID == cli.ClientID() {
			if granted := e.Changes.IsTalker; granted != nil {
				if *granted {
					emit("talk_granted", "", 0)
				} else {
					emit("talk_revoked", "", 0)
				}
			}
		} else if at := e.Changes.TalkRequestedAt; at != nil && !at.IsZero() {
			if member, ok := cli.View().Client(e.ClientID); ok && member.ChannelID != 0 {
				emit("talk_requested", member.Nickname, member.ChannelID)
			}
		}
	})
	cli.OnClientServerGroupAdded(func(e tsclient.ClientServerGroupAddedEvent) {
		if e.ClientID == cli.ClientID() {
			emit("group_added", "", 0)
		}
	})
	cli.OnClientServerGroupRemoved(func(e tsclient.ClientServerGroupRemovedEvent) {
		if e.ClientID == cli.ClientID() {
			emit("group_removed", "", 0)
		}
	})
	cli.OnClientChannelGroupChanged(func(e tsclient.ClientChannelGroupChangedEvent) {
		if e.ClientID == cli.ClientID() {
			emit("channel_group", "", e.ChannelID)
		}
	})
	cli.OnChannelEdited(func(e tsclient.ChannelEditedEvent) { emit("channel_edited", "", e.ChannelID) })
}
