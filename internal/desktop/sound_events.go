package desktop

import (
	"slices"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/teamspeak"
)

func historyDelta[T any](before, after []T, id func(T) uint64) []T {
	var last uint64
	if n := len(before); n > 0 {
		last = id(before[n-1])
	}
	start := len(after)
	for start > 0 && id(after[start-1]) > last {
		start--
	}
	return after[start:]
}

func (w *Window) incomingMessages(messages []teamspeak.ChatMessage, snap teamspeak.ServerSnapshot) {
	var poke, private, server, channel bool
	for _, msg := range messages {
		if msg.Poke {
			if w.sounds.pokeAlerts.Peek() {
				w.showPoke(snap, msg)
			}
			poke = true
			continue
		}
		if msg.System || msg.SenderID == snap.SelfID {
			continue
		}
		switch msg.Target {
		case ts.TextMessageTargetClient:
			private = true
		case ts.TextMessageTargetServer:
			server = true
		default:
			channel = true
		}
	}
	for _, item := range []struct {
		id       string
		incoming bool
	}{{"mention1", poke}, {"private_message", private}, {"server_message", server}, {"message1", channel}} {
		if item.incoming && w.sounds.allowed(item.id) {
			w.sounds.notify(item.id)
			return
		}
	}
}

func (w *Window) soundChanges(prev, next teamspeak.ServerSnapshot, newConnection bool) {
	fx := &w.sounds
	was := prev.Status == ts.StatusConnected && !prev.Reconnecting
	connected := next.Status == ts.StatusConnected && !next.Reconnecting
	changed := newConnection || prev.SelfChannelID != next.SelfChannelID || was != connected
	if changed {
		fx.stopSpeech()
		clear(fx.last)
		w.mounted.CloseToast("recording")
		w.mounted.CloseToast("stream")
		w.live.announced, w.live.lastEnded = "", ""
	}
	if prev.SpeakerMuted != next.SpeakerMuted {
		fx.notify(ternaryString(next.SpeakerMuted, "deafen", "undeafen"))
	} else if prev.MicrophoneMuted != next.MicrophoneMuted {
		fx.notify(ternaryString(next.MicrophoneMuted, "mute", "unmute"))
	}
	if connected && !was {
		id := "reconnect"
		if prev.Reconnecting && prev.SessionGen == next.SessionGen {
			id = "reconnected"
		}
		fx.event(id, next.View.Server.Name)
	} else if was && prev.SessionGen != next.SessionGen {
		fx.notify("disconnect")
	}
	if was && connected && !newConnection && prev.Away != next.Away {
		fx.notify(ternaryString(next.Away, "away_on", "away_off"))
	}
	if prev.SessionGen == next.SessionGen {
		events := historyDelta(prev.Notifications, next.Notifications, func(n teamspeak.Notification) uint64 { return n.ID })
		w.deliverNotifications(next, events)
	}
	if !connected || next.View.Status != tsclient.ViewLive || next.SelfChannelID == 0 {
		return
	}
	joining := changed || prev.View.Status != tsclient.ViewLive
	var before []ts.ClientEntry
	if !joining {
		if prev.View.Revision == next.View.Revision {
			return
		}
		before = prev.View.ClientsIn(prev.SelfChannelID)
	}
	w.recordingChanges(before, next.View.ClientsIn(next.SelfChannelID), next.SelfID, joining)
}

func (w *Window) deliverNotifications(snap teamspeak.ServerSnapshot, events []teamspeak.Notification) {
	for _, e := range events {
		if e.Channel != 0 && (e.Channel != snap.SelfChannelID || snap.Reconnecting || snap.Status != ts.StatusConnected) {
			continue
		}
		switch e.Kind {
		case "live_start", "video_start":
			i := slices.IndexFunc(snap.Streams, func(info stream.Info) bool { return info.ID == e.StreamID })
			if i < 0 {
				continue
			}
			if w.sounds.streamAlerts.Peek() {
				w.showStreamToast(snap, e, snap.Streams[i].ClientID)
			}
		case "live_stop", "video_stop":
			if w.live.announced == e.StreamID {
				w.mounted.CloseToast("stream")
				w.live.announced = ""
			}
			if active := w.live.current.Peek(); active != nil && !active.publishing && active.streamID == e.StreamID {
				continue
			}
			if e.StreamID == w.live.lastEnded {
				continue
			}
		}
		w.sounds.event(e.Kind, e.Name)
	}
}

func (w *Window) recordingChanges(before, after []ts.ClientEntry, self ts.ClientID, joining bool) {
	for _, member := range after {
		if member.ID == self || member.IsRecording == nil || member.Type != ts.ClientTypeVoice {
			continue
		}
		active := *member.IsRecording
		kind := "record_active"
		if joining {
			if !active {
				continue
			}
		} else {
			// ClientsIn returns both lists in client ID order.
			for len(before) > 0 && before[0].ID < member.ID {
				before = before[1:]
			}
			was := false
			if len(before) > 0 && before[0].ID == member.ID {
				was = before[0].IsRecording != nil && *before[0].IsRecording
			}
			if was == active {
				continue
			}
			kind = ternaryString(active, "record_start", "record_stop")
		}
		w.sounds.event(kind, member.Nickname)
		if w.sounds.recordAlerts.Peek() {
			w.showMemberToast(ui.Toast{
				ID: "recording", Type: "recording", Title: soundFor(kind).speech(member.Nickname),
			}, memberAvatar(member))
		}
		if joining {
			return
		}
	}
}
