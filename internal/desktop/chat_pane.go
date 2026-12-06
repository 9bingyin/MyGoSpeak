package desktop

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/teamspeak"
)

func (w *Window) renderChatPane(c *ui.Context, p palette) {
	t := c.Theme()

	if w.snapshot.Status == ts.StatusDisconnected && !w.snapshot.Reconnecting && len(w.snapshot.Messages) == 0 {
		w.renderEmptyState(c, p, t)
		return
	}

	ui.Column(c).Fill().Background(p.chatBackground).Children(func() {
		w.renderChatHeader(c, p, t)
		w.renderMessageList(c, t)
		w.renderComposer(c, p, t)
	})
}

func (w *Window) renderEmptyState(c *ui.Context, p palette, t *ui.Theme) {
	ui.Column(c).
		Fill().
		Background(p.chatBackground).
		Center().
		Padding(32).
		Gap(12).
		Children(func() {
			ui.Text(c, "TeamSpeak Client").FontSize(22).Bold()
			ui.Text(c, "选择左侧书签，或连接一个新的服务器开始沟通。").
				FontSize(13).
				TextColor(t.TextMuted)
			ui.Box(c).Height(6)
			if ui.PrimaryButton(c, "连接服务器").Clicked() {
				w.openConnectDialog(nil)
			}
		})
}

func (w *Window) renderChatHeader(c *ui.Context, p palette, t *ui.Theme) {
	labels := []string{"频道", "服务器"}
	if w.privatePeerID != 0 {
		peerLabel := w.privatePeer
		if peerLabel == "" {
			peerLabel = "私聊"
		}
		labels = append(labels, "@ "+peerLabel)
	} else if w.chatTab >= 2 {
		w.chatTab = 0
	}

	ui.Row(c).
		FillWidth().
		Height(52).
		Shrink(0).
		Padding(0, 18).
		AlignItems(ui.Center).
		Gap(12).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.subtleBorder).
		Children(func() {
			ui.Text(c, w.chatHeading()).FontSize(14).Bold().MaxLines(1).Grow(1)

			ui.Segmented(c, &w.chatTab, labels...).Shrink(0)

			infoBtn := ui.Button(c.Key("open-detail"), "").
				Size(32, 32).
				Padding(0).
				Center().
				Label("查看详情").
				Tooltip("查看详情").
				Children(func() {
					ui.Icon(c, iconInfo).FontSize(15).TextColor(t.TextMuted)
				})
			if infoBtn.Clicked() {
				w.openDetailForSelection()
			}
		})
}

func (w *Window) renderMessageList(c *ui.Context, t *ui.Theme) {
	msgs := w.filteredMessages()
	if len(msgs) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Children(func() {
			ui.Text(c, "还没有消息").FontSize(13).TextColor(t.TextMuted)
		})
		return
	}

	ui.List(c, &w.chatList, len(msgs)).
		ItemKey(func(i int) any { return msgs[i].ID }).
		Grow(1).
		FillWidth().
		Padding(14, 20).
		Gap(4).
		Rows(func(r ui.ListRow) {
			msg := msgs[r.Index]
			if msg.System {
				ui.Row(c).FillWidth().Padding(6, 0).Children(func() {
					ui.Text(c, msg.Body).FontSize(12).TextColor(t.TextMuted)
				})
				return
			}

			compact := r.Index > 0 && sameMessageGroup(msgs[r.Index-1], msg)
			topPad := float32(10)
			if compact {
				topPad = 2
			}

			ui.Column(c).FillWidth().Padding(topPad, 0, 2, 0).Gap(4).Children(func() {
				if !compact {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, msg.SenderName).FontSize(13).Bold()
						ui.Text(c, msg.SentAt.Format("15:04")).FontSize(11).TextColor(t.TextMuted)
					})
				}
				ui.Text(c, msg.Body).FontSize(14).Selectable()
			})
		})
}

func (w *Window) renderComposer(c *ui.Context, p palette, t *ui.Theme) {
	connected := w.snapshot.Status == ts.StatusConnected
	_, _, targetValid := w.activeChatTarget()
	canSend := connected && targetValid
	placeholder := fmt.Sprintf("给 %s 发消息…", w.chatHeading())
	if !connected {
		placeholder = "连接服务器后即可发送消息"
	} else if !targetValid {
		placeholder = "请先选择私聊成员"
	}

	ui.Row(c).
		FillWidth().
		Shrink(0).
		Padding(12, 18, 16, 18).
		Children(func() {
			ui.Row(c).
				FillWidth().
				Padding(6, 8, 6, 12).
				Radius(10).
				Background(p.composerFill).
				Border(1, p.subtleBorder).
				AlignItems(ui.Center).
				Gap(8).
				Children(func() {
					input := ui.TextInput(c, &w.composerText).
						Bind(&w.composerHandle).
						Placeholder(placeholder).
						Disabled(!canSend).
						Grow(1)
					if input.Submitted() {
						w.sendCurrentMessage()
					}

					sendBtn := ui.PrimaryButton(c.Key("send-message"), "").
						Size(32, 32).
						Padding(0).
						Center().
						Disabled(!canSend || w.composerText == "").
						Label("发送").
						Tooltip("发送 (Enter)").
						Children(func() {
							ui.Icon(c, iconSend).FontSize(14)
						})
					if sendBtn.Clicked() {
						w.sendCurrentMessage()
					}
				})
		})
}

func (w *Window) chatHeading() string {
	switch w.chatTab {
	case 1:
		return "服务器消息"
	case 2:
		if w.privatePeer != "" {
			return "@ " + w.privatePeer
		}
		return "私聊"
	default:
		if ch, ok := w.snapshot.View.Channel(w.snapshot.SelfChannelID); ok && ch.Name != "" {
			return "# " + ch.Name
		}
		return "当前频道"
	}
}

func (w *Window) filteredMessages() []teamspeak.ChatMessage {
	target, peerID, ok := w.activeChatTarget()
	if !ok {
		return nil
	}
	out := make([]teamspeak.ChatMessage, 0, len(w.snapshot.Messages))
	for _, m := range w.snapshot.Messages {
		if m.Target != target {
			continue
		}
		if target == ts.TextMessageTargetChannel && m.ChannelID != 0 && m.ChannelID != w.snapshot.SelfChannelID {
			continue
		}
		if target == ts.TextMessageTargetClient && m.PeerID != peerID {
			continue
		}
		out = append(out, m)
	}
	return out
}

func sameMessageGroup(prev, cur teamspeak.ChatMessage) bool {
	if prev.System || cur.System {
		return false
	}
	if prev.SenderID != cur.SenderID || prev.SenderName != cur.SenderName {
		return false
	}
	return cur.SentAt.Sub(prev.SentAt) <= 3*time.Minute
}
