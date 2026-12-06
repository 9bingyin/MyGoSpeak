package desktop

import (
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/teamspeak"
)

func (w *Window) renderChannelColumn(c *ui.Context, p palette) {
	t := c.Theme()

	ui.Column(c).
		Fill().
		Background(p.sidebarBackground).
		BorderWidth(0, 1, 0, 0).
		BorderColor(p.subtleBorder).
		Children(func() {
			w.renderServerHeader(c, p, t)
			w.renderTreeBody(c, p, t)
			w.renderSelfBar(c, p, t)
		})
}

func (w *Window) renderServerHeader(c *ui.Context, p palette, t *ui.Theme) {
	ui.Row(c).
		FillWidth().
		Height(52).
		Shrink(0).
		Padding(0, 14).
		AlignItems(ui.Center).
		Gap(8).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.subtleBorder).
		Children(func() {
			ui.Box(c).
				Size(8, 8).
				Radius(4).
				Shrink(0).
				Background(statusDotColor(t, w.snapshot.Status, w.snapshot.Reconnecting))

			ui.Text(c, w.snapshot.ServerTitle()).
				Bold().
				FontSize(14).
				MaxLines(1).
				Grow(1)

			ui.PopoverMenuButton(c, "⋯", func(m *ui.Menu) {
				connected := w.snapshot.Status == ts.StatusConnected
				hasTarget := w.snapshot.Address != ""

				if m.Item("连接服务器…").Chosen() {
					w.openConnectDialog(nil)
				}
				if hasTarget && m.Item("重新连接").Chosen() {
					if bm := w.currentBookmark(); bm != nil {
						w.connectBookmark(*bm)
					} else {
						w.connectWithParams(w.reconnectParams())
					}
				}
				if (connected || w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting) && m.Item("断开连接").Chosen() {
					w.disconnect()
				}
				if bm := w.currentBookmark(); bm != nil {
					m.Separator()
					if m.Item("编辑当前书签").Chosen() {
						copyBM := *bm
						w.openConnectDialog(&copyBM)
					}
				}
				m.Separator()
				if m.Item("音频设置…").Chosen() {
					w.openAudioSettings()
				}
				if m.Item("服务器详情").Chosen() {
					w.openServerDetail()
				}
			}).Label("服务器操作").Tooltip("服务器操作")
		})
}

func (w *Window) renderTreeBody(c *ui.Context, p palette, t *ui.Theme) {
	view := w.snapshot.View
	roots := w.channelRoots()

	if len(roots) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Gap(10).Children(func() {
			if w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting {
				ui.Spinner(c)
				ui.Text(c, "正在连接…").TextColor(t.TextMuted).FontSize(13)
			} else {
				ui.Text(c, "暂无频道").TextColor(t.TextMuted).FontSize(13)
			}
		})
		return
	}

	outline := ui.Outline(c, &w.treeState, roots, w.treeChildren, func(item treeNodeKey) {
		switch item.kind {
		case treeNodeChannel:
			ch, ok := view.Channel(item.channelID)
			if !ok {
				return
			}
			w.renderChannelRow(c, ch, p, t)
		case treeNodeMember:
			member, ok := view.Client(item.clientID)
			if !ok {
				return
			}
			w.renderMemberRow(c, member, t)
		}
	}).Grow(1).FillWidth().Padding(8, 6).Gap(2)

	if outline.Submitted() && w.selectedTreeRow >= 0 && w.selectedTreeRow < w.treeState.Rows() {
		item := w.treeState.Item(w.selectedTreeRow)
		switch item.kind {
		case treeNodeChannel:
			if ch, ok := view.Channel(item.channelID); ok {
				w.requestJoinChannel(ch)
			}
		case treeNodeMember:
			if member, ok := view.Client(item.clientID); ok {
				w.openPrivateChat(member)
			}
		}
	}
}

func (w *Window) renderChannelRow(c *ui.Context, ch ts.Channel, p palette, t *ui.Theme) {
	isCurrent := ch.ID == w.snapshot.SelfChannelID

	row := ui.Row(c).
		FillWidth().
		Padding(6, 8).
		Radius(6).
		AlignItems(ui.Center).
		Gap(8)
	if isCurrent {
		row.Background(p.activeRowFill)
	}

	row.Children(func() {
		iconColor := t.TextMuted
		if isCurrent {
			iconColor = t.Accent
		}
		ui.Icon(c, iconHash).FontSize(14).TextColor(iconColor).Shrink(0)

		name := ui.Text(c, ch.Name).FontSize(13).MaxLines(1).Grow(1)
		if isCurrent {
			name.Bold()
		}

		if ch.HasPassword {
			ui.Icon(c, iconLock).FontSize(12).TextColor(t.TextMuted).Shrink(0)
		}
	})

	row.ContextMenu(func(m *ui.Menu) {
		if m.Item("加入频道").Disabled(isCurrent || w.snapshot.Status != ts.StatusConnected).Chosen() {
			w.requestJoinChannel(ch)
		}
		if m.Item("查看频道详情").Chosen() {
			w.openChannelDetail(ch.ID)
		}
	})
}

func (w *Window) renderMemberRow(c *ui.Context, member ts.ClientEntry, t *ui.Theme) {
	isSelf := member.ID == w.snapshot.SelfID
	isSpeaking := w.snapshot.Speaking[member.ID]
	inputMuted := member.IsInputMuted != nil && *member.IsInputMuted
	outputMuted := member.IsOutputMuted != nil && *member.IsOutputMuted

	row := ui.Row(c).
		FillWidth().
		Padding(4, 8).
		Radius(6).
		AlignItems(ui.Center).
		Gap(8).
		Children(func() {
			avatar := ui.Avatar(c, member.Nickname, nil).FontSize(10).Shrink(0)
			if isSpeaking {
				avatar.Border(2, t.Success)
			}

			name := ui.Text(c, member.Nickname).FontSize(13).MaxLines(1).Grow(1)
			if isSelf {
				name.TextColor(t.Accent).Bold()
			} else if isSpeaking {
				name.Bold()
			}

			if isSpeaking {
				ui.Box(c).Size(7, 7).Radius(4).Background(t.Success).Shrink(0)
			}
			if outputMuted {
				ui.Icon(c, iconHeadphonesOff).FontSize(13).TextColor(t.Danger).Shrink(0)
			} else if inputMuted {
				ui.Icon(c, iconMicOff).FontSize(13).TextColor(t.TextMuted).Shrink(0)
			}
		})

	row.ContextMenu(func(m *ui.Menu) {
		if !isSelf {
			if m.Item("发起私聊").Chosen() {
				w.openPrivateChat(member)
			}
		}
		if m.Item("查看成员详情").Chosen() {
			w.openMemberDetail(member.ID)
		}
	})
}

func (w *Window) renderSelfBar(c *ui.Context, p palette, t *ui.Theme) {
	nick := w.snapshot.SelfNickname()
	if nick == "" {
		nick = "未登录"
	}

	ui.Row(c).
		FillWidth().
		Height(56).
		Shrink(0).
		Padding(0, 12).
		AlignItems(ui.Center).
		Gap(8).
		BorderWidth(1, 0, 0, 0).
		BorderColor(p.subtleBorder).
		Children(func() {
			ui.Avatar(c, nick, nil).FontSize(12).Shrink(0)

			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, nick).FontSize(13).Bold().MaxLines(1)
				ui.Text(c, statusLabel(w.snapshot.Status, w.snapshot.Reconnecting)).
					FontSize(11).
					TextColor(t.TextMuted).
					MaxLines(1)
			})

			micIcon := iconMic
			micTip := "闭麦"
			if w.micMuted {
				micIcon = iconMicOff
				micTip = "取消闭麦"
			}
			micToggle := ui.Toggle(c.Key("toggle-mic"), &w.micMuted, "").
				Size(32, 32).
				Padding(0).
				Center().
				Label(micTip).
				Tooltip(micTip).
				Children(func() {
					ic := ui.Icon(c, micIcon).FontSize(15)
					if w.micMuted {
						ic.TextColor(t.Danger)
					}
				})
			if micToggle.Changed() {
				w.setMicrophoneMuted(w.micMuted)
			}

			speakerIcon := iconHeadphones
			speakerTip := "静音"
			if w.speakerMuted {
				speakerIcon = iconHeadphonesOff
				speakerTip = "取消静音"
			}
			speakerToggle := ui.Toggle(c.Key("toggle-speaker"), &w.speakerMuted, "").
				Size(32, 32).
				Padding(0).
				Center().
				Label(speakerTip).
				Tooltip(speakerTip).
				Children(func() {
					ic := ui.Icon(c, speakerIcon).FontSize(15)
					if w.speakerMuted {
						ic.TextColor(t.Danger)
					}
				})
			if speakerToggle.Changed() {
				w.setSpeakerMuted(w.speakerMuted)
			}

			audioBtn := ui.Button(c.Key("audio-settings"), "").
				Size(32, 32).
				Padding(0).
				Center().
				Label("音频设置").
				Tooltip("音频设置").
				Children(func() {
					ui.Icon(c, iconSliders).FontSize(14).TextColor(t.TextMuted)
				})
			if audioBtn.Clicked() {
				w.openAudioSettings()
			}
		})
}

func (w *Window) channelRoots() []treeNodeKey {
	channels := w.snapshot.View.Children(0)
	if len(channels) == 0 {
		return nil
	}
	roots := make([]treeNodeKey, 0, len(channels))
	for _, ch := range channels {
		roots = append(roots, treeNodeKey{kind: treeNodeChannel, channelID: ch.ID})
	}
	return roots
}

func (w *Window) treeChildren(item treeNodeKey) []treeNodeKey {
	if item.kind != treeNodeChannel {
		return nil
	}
	clients := w.snapshot.View.ClientsIn(item.channelID)
	subChannels := w.snapshot.View.Children(item.channelID)
	if len(clients) == 0 && len(subChannels) == 0 {
		return nil
	}

	out := make([]treeNodeKey, 0, len(clients)+len(subChannels))
	for _, m := range clients {
		out = append(out, treeNodeKey{kind: treeNodeMember, channelID: item.channelID, clientID: m.ID})
	}
	for _, sub := range subChannels {
		out = append(out, treeNodeKey{kind: treeNodeChannel, channelID: sub.ID})
	}
	return out
}

func (w *Window) reconnectParams() teamspeak.ConnectParams {
	return teamspeak.ConnectParams{
		BookmarkID: w.snapshot.BookmarkID,
		Address:    w.snapshot.Address,
		Nickname:   w.snapshot.SelfNickname(),
	}
}
