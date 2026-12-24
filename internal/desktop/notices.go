package desktop

import (
	"context"
	"errors"
	"log"
	"strconv"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

var noticeStyle = s.Of(
	s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8), s.Padding(6, 6, 6, 12),
	s.MinHeight(42), s.MaxWidth(420), s.Radius(8), s.Background(s.Palette.Surface),
	s.BorderWidth(1), s.BorderColor(s.Palette.Border),
	s.Shadow(s.BoxShadow{Y: 4, Blur: 16, Color: s.RGBA(0, 0, 0, 0.16)}),
)

func (w *Window) renderToastViewport() {
	ui.ToastViewportBase(func(viewport ui.Element) {
		viewport.Style(s.Position(s.Absolute), s.Right(16), s.Top(TopBarHeight+12), s.Align(s.End), s.Gap(8))
	}, func(t ui.ToastParts) {
		t.Root.Style(noticeStyle)
		if src := w.toastAvatars[t.ID]; src != (avatarSource{}) {
			w.renderAvatar(28, func() avatarSource { return src })
		} else {
			icon, color := iconInfo, s.Palette.Accent
			switch t.Type {
			case "error", "warning":
				color = s.Palette.Danger
			case "poke":
				icon = iconPoke
			case "stream":
				icon = iconShareScreen
			case "recording":
				icon = iconActivity
			}
			ui.Icon(icon).Style(s.FontSize(18), s.TextColor(color), s.NoShrink(true))
		}
		ui.Column().Style(s.MinWidth(0), s.Gap(3)).Children(func() {
			ui.Text(t.Title).TooltipTruncated().Style(s.FontSize(13), s.FontWeight(s.Medium), s.MaxLines(2))
			if t.Description != "" {
				ui.Text(t.Description).TooltipTruncated().Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.MaxLines(3))
			}
		})
		if t.Action != "" {
			t.ActionButton().Style(s.NoShrink(true), s.Padding(4, 6), s.Radius(5), s.Hover(s.Background(colorRowSelectFill))).Children(func() {
				ui.Text(t.Action).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Accent))
			})
		}
		t.CloseButton().Label(locales.CloseNotice()).Style(
			s.NoShrink(true), s.Size(26), s.Align(s.Center), s.Justify(s.Center),
			s.Radius(5), s.Hover(s.Background(colorRowSelectFill)),
		).Children(func() { ui.Icon(iconClose).Style(s.FontSize(15), s.TextColor(s.Palette.TextMuted)) })
	})
}

func (w *Window) showPoke(snap teamspeak.ServerSnapshot, msg teamspeak.ChatMessage) {
	t := ui.Toast{
		ID: "poke-" + strconv.FormatUint(msg.ID, 10), Type: "poke",
		Title: locales.PokedBy(msg.SenderName), Description: msg.Body,
	}
	var src avatarSource
	if member, ok := snap.View.Client(msg.SenderID); ok && member.UID != nil && *member.UID == msg.SenderUID {
		src = memberAvatar(member)
	}
	if msg.SenderID != 0 && msg.SenderUID != "" && msg.SenderID != snap.SelfID {
		target := teamspeak.MemberTarget{Generation: snap.SessionGen, Session: snap.ConnectionID, ID: msg.SenderID, UID: msg.SenderUID}
		t.Action = locales.PokeBack()
		t.OnAction = func() {
			current := w.snapshot.Peek()
			if current.SessionGen != target.Generation || current.ConnectionID != target.Session || current.Status != ts.StatusConnected {
				return
			}
			w.closeDialogs()
			w.memberPrompt.Set(&memberPrompt{target, msg.SenderName, teamspeak.Poke})
		}
	}
	w.showMemberToast(t, src)
}

func (w *Window) showStreamToast(snap teamspeak.ServerSnapshot, e teamspeak.Notification, clientID ts.ClientID) {
	w.live.announced = e.StreamID
	gen, conn, channel := snap.SessionGen, snap.ConnectionID, snap.SelfChannelID
	member, _ := snap.View.Client(clientID)
	w.showMemberToast(ui.Toast{
		ID: "stream", Type: "stream",
		Title: soundFor(e.Kind).speech(e.Name), Action: locales.WatchStream(),
		OnAction: func() {
			current := w.snapshot.Peek()
			if current.SessionGen == gen && current.ConnectionID == conn && current.SelfChannelID == channel {
				w.watchStream(e.StreamID)
			}
		},
	}, memberAvatar(member))
}

func (w *Window) showMemberToast(t ui.Toast, src avatarSource) {
	if t.Action != "" {
		t.Timeout = 8 * time.Second
	}
	id := t.ID
	w.toastAvatars[id] = src
	t.OnClose = func() { delete(w.toastAvatars, id) }
	w.showToast(t)
	if w.sounds.desktopAlerts.Peek() {
		w.showDesktopNotice(t.Type, t.Title)
	}
}

func (w *Window) showDesktopNotice(kind, title string) {
	if w.mounted == nil || (w.mounted.WindowActive().Peek() && !w.mounted.WindowHidden().Peek()) {
		return
	}
	win := mygo.CurrentWindow()
	if win == nil || !mygo.NotificationsSupported() {
		return
	}
	// Keep the poke text inside the app, even on a locked desktop.
	n := mygo.NewNotification(mygo.NotificationOptions{ID: kind, Title: AppName, Body: title, Silent: true})
	n.OnClick(func() {
		n.Close()
		if win.IsMinimized() {
			win.Restore()
		}
		win.Show()
	})
	ctx := w.mediaCtx
	go func() {
		if err := n.ShowContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("desktop notification: %v", err)
		}
	}()
}
