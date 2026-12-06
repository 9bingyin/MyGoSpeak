package desktop

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
)

func (w *Window) renderSidebar(c *ui.Context, p palette) {
	t := c.Theme()

	ui.Column(c).
		Fill().
		Background(p.sidebarBg).
		Children(func() {
			w.renderServerSwitcherHeader(c, p, t)
			w.renderTreeBody(c, p, t)
			w.renderSidebarStatusBar(c, p, t)
		})
}

func (w *Window) renderServerSwitcherHeader(c *ui.Context, p palette, t *ui.Theme) {
	ui.Row(c).
		FillWidth().
		Height(topBarHeight).
		Shrink(0).
		Padding(0, 10).
		AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.hairline).
		Children(func() {
			title := w.snapshot.ServerTitle()
			if title == "" {
				title = "未连接服务器"
			}

			switcher := ui.ButtonBase(c.Key("server-switcher")).
				FillWidth().
				Height(34).
				Padding(0, 8).
				Radius(7).
				AlignItems(ui.Center).
				Gap(8).
				Label("切换服务器").
				Tooltip(title)
			if switcher.Hovered() || switcher.Pressed() {
				switcher.Background(p.rowSelectFill)
			}

			switcher.Children(func() {
				ui.Box(c).
					Size(8, 8).
					Radius(4).
					Shrink(0).
					Background(statusDotColor(t, w.snapshot.Status, w.snapshot.Reconnecting))

				label := ui.Text(c, title).
					FontSize(13).
					FontWeight(600).
					SingleLine().
					Grow(1)
				if label.Truncated() {
					label.Tooltip(title)
				}

				ui.Icon(c, iconChevronsUpDown).
					FontSize(13).
					TextColor(t.TextMuted).
					Shrink(0)
			})

			switcher.PopoverMenuButton(func(m *ui.Menu) {
				m.MaxWidth(280)
				connected := w.snapshot.Status == ts.StatusConnected
				connecting := w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting
				hasTarget := w.snapshot.HasLastConnect || w.currentBookmark() != nil

				if len(w.savedBookmarks) > 0 {
					for i := range w.savedBookmarks {
						bm := w.savedBookmarks[i]
						active := w.snapshot.BookmarkID != "" && w.snapshot.BookmarkID == bm.ID
						item := m.Item(bookmarkDisplayName(bm)).
							ID("bm-" + bm.ID).
							Subtitle(bm.Address).
							Radio(active)
						if item.Chosen() {
							w.connectBookmark(bm)
						}
					}
					m.Separator()
				}

				if m.Item("连接服务器…").Shortcut(ui.Cmd, ui.KeyN).Chosen() {
					w.openConnectDialog(nil)
				}
				if hasTarget && !connecting && m.Item("重新连接").Chosen() {
					if bm := w.currentBookmark(); bm != nil {
						w.connectBookmark(*bm)
					} else {
						w.reconnect()
					}
				}
				if (connected || connecting) && m.Item("断开连接").Danger().Chosen() {
					w.disconnect()
				}

				if bm := w.currentBookmark(); bm != nil {
					m.Separator()
					if m.Item("编辑当前书签…").Chosen() {
						copyBM := *bm
						w.openConnectDialog(&copyBM)
					}
					if m.Item("删除当前书签…").Danger().Chosen() {
						w.requestDeleteBookmark(*bm)
					}
				}

				m.Separator()
				if m.Item("服务器信息").Shortcut(ui.Cmd, ui.KeyI).Chosen() {
					w.openServerInspector()
				}
			})
		})
}

func (w *Window) renderTreeBody(c *ui.Context, p palette, t *ui.Theme) {
	view := w.snapshot.View
	roots := w.channelRoots()

	if len(roots) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Gap(8).Children(func() {
			if w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting {
				ui.Spinner(c)
				ui.Text(c, statusLabel(w.snapshot.Status, w.snapshot.Reconnecting)).TextColor(t.TextMuted).FontSize(12)
				return
			}
			ui.Text(c, "暂无频道").TextColor(t.TextMuted).FontSize(12)
		})
		return
	}

	w.treeState.List.SelectionColor = p.rowSelectFill
	w.treeState.List.Label = func(row int) string {
		if row < 0 || row >= w.treeState.Rows() {
			return ""
		}
		item := w.treeState.Item(row)
		switch item.kind {
		case treeNodeChannel:
			if ch, ok := view.Channel(item.channelID); ok {
				return ch.Name
			}
		case treeNodeMember:
			if m, ok := view.Client(item.clientID); ok {
				return m.Nickname
			}
		}
		return ""
	}
	w.treeState.Prefix = func(r ui.OutlineRow) {
		ui.Box(c).Width(6 + 14*float32(r.Depth)).Shrink(0)
		arrow := r.Arrow().Size(18, 26).Center().Shrink(0)
		if r.Branch {
			arrow.Children(func() {
				ic := ui.Icon(c, iconChevronRight).FontSize(11).TextColor(t.TextMuted)
				if r.Open {
					ic.Rotate(90)
				}
			})
		}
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
	}).Grow(1).FillWidth().Padding(8, 6).Gap(1)

	if outline.Changed() && w.inspectorOpen {
		w.syncInspectorWithSelection()
	}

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
	memberCount := len(w.snapshot.View.ClientsIn(ch.ID))

	row := ui.Row(c).
		FillWidth().
		Height(28).
		Padding(0, 8, 0, 4).
		Radius(6).
		AlignItems(ui.Center).
		Gap(7)
	if isCurrent {
		row.Background(p.activeChannelFill)
	}

	row.Children(func() {
		icon := iconHash
		iconColor := t.TextMuted
		if isCurrent {
			icon = iconVolume
			iconColor = t.Accent
		}
		ui.Icon(c, icon).FontSize(13).TextColor(iconColor).Shrink(0)

		name := ui.Text(c, ch.Name).FontSize(13).SingleLine().Grow(1)
		if isCurrent {
			name.FontWeight(600)
		}
		if name.Truncated() {
			name.Tooltip(ch.Name)
		}

		if ch.HasPassword {
			ui.Icon(c, iconLock).FontSize(11).TextColor(t.TextMuted).Shrink(0)
		}
		if memberCount > 0 {
			ui.Text(c, fmt.Sprintf("%d", memberCount)).
				FontSize(11).
				FontFeatures("tnum").
				TextColor(t.TextMuted).
				Shrink(0)
		}
	})

	row.ContextMenu(func(m *ui.Menu) {
		if m.Item("加入频道").Disabled(isCurrent || w.snapshot.Status != ts.StatusConnected).Chosen() {
			w.requestJoinChannel(ch)
		}
		if m.Item("在检查器中查看").Chosen() {
			w.openChannelInspector(ch.ID)
		}
	})
}

func (w *Window) renderMemberRow(c *ui.Context, member ts.ClientEntry, t *ui.Theme) {
	isSelf := member.ID == w.snapshot.SelfID
	isSpeaking := w.snapshot.Speaking[member.ID]
	inputMuted := member.IsInputMuted != nil && *member.IsInputMuted
	outputMuted := member.IsOutputMuted != nil && *member.IsOutputMuted
	lv, hasLevel := w.snapshot.SpeakerLevels[member.ID]

	row := ui.Row(c).
		FillWidth().
		Height(26).
		Padding(0, 8, 0, 4).
		Radius(6).
		AlignItems(ui.Center).
		Gap(7).
		Children(func() {
			avatar := ui.Avatar(c, member.Nickname, nil).Size(18, 18).FontSize(9).Shrink(0)
			if isSpeaking {
				avatar.Border(1.5, t.Success)
			}

			name := ui.Text(c, member.Nickname).FontSize(13).SingleLine().Grow(1)
			if isSelf {
				name.TextColor(t.Accent).FontWeight(500)
			} else if isSpeaking {
				name.FontWeight(600)
			}
			if name.Truncated() {
				name.Tooltip(member.Nickname)
			}

			if !isSelf && hasLevel {
				badgeText := formatSpeakerLevelCompact(lv)
				badgeColor := t.TextMuted
				if !isSpeaking {
					badgeColor = t.TextMuted.Alpha(0.6)
				}
				if lv.LimitReason == "noise" || lv.LimitReason == "peak" || lv.LimitReason == "max" {
					badgeColor = t.Warning
					if !isSpeaking {
						badgeColor = t.Warning.Alpha(0.7)
					}
				}
				ui.Text(c, badgeText).
					Font("monospace").
					FontSize(10).
					FontFeatures("tnum").
					TextColor(badgeColor).
					Tooltip(formatSpeakerLevelTooltip(lv)).
					Shrink(0)
			}

			if isSpeaking {
				ui.Box(c).Size(6, 6).Radius(3).Background(t.Success).Shrink(0)
			}
			if outputMuted {
				ui.Icon(c, iconHeadphonesOff).FontSize(12).TextColor(t.Danger).Shrink(0)
			} else if inputMuted {
				ui.Icon(c, iconMicOff).FontSize(12).TextColor(t.TextMuted).Shrink(0)
			}
		})

	row.ContextMenu(func(m *ui.Menu) {
		if !isSelf {
			if m.Item("发起私聊").Chosen() {
				w.openPrivateChat(member)
			}
		}
		if m.Item("在检查器中查看").Chosen() {
			w.openMemberInspector(member.ID)
		}
	})
}

// renderSidebarStatusBar follows Apple HIG by keeping only non-critical window/session status
// in the bottom bar; critical voice controls live in the top unified toolbar.
func (w *Window) renderSidebarStatusBar(c *ui.Context, p palette, t *ui.Theme) {
	leftText := w.snapshot.SelfNickname()
	rightText := ""
	switch {
	case w.snapshot.Status == ts.StatusConnected:
		if leftText == "" {
			leftText = "已连接"
		}
		if w.snapshot.HasRoundTrip {
			rightText = fmt.Sprintf("%d ms", w.snapshot.RoundTrip.Milliseconds())
		}
	case w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting:
		if leftText == "" {
			leftText = w.snapshot.Address
		}
		rightText = statusLabel(w.snapshot.Status, w.snapshot.Reconnecting)
	default:
		leftText = "未连接"
	}

	bar := ui.ButtonBase(c.Key("sidebar-status")).
		FillWidth().
		Height(36).
		Shrink(0).
		Padding(0, 12).
		AlignItems(ui.Center).
		Gap(8).
		BorderWidth(1, 0, 0, 0).
		BorderColor(p.hairline).
		Label("查看服务器状态").
		Tooltip("点击查看服务器信息")
	if bar.Hovered() {
		bar.Background(p.rowSelectFill)
	}
	if bar.Clicked() {
		w.openServerInspector()
	}

	bar.Children(func() {
		ui.Box(c).
			Size(6, 6).
			Radius(3).
			Shrink(0).
			Background(statusDotColor(t, w.snapshot.Status, w.snapshot.Reconnecting))

		ui.Text(c, leftText).
			FontSize(12).
			TextColor(t.TextMuted).
			SingleLine().
			Grow(1)

		if rightText != "" {
			ui.Text(c, rightText).
				FontSize(11).
				FontFeatures("tnum").
				TextColor(t.TextMuted).
				Shrink(0)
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

func formatSpeakerLevelCompact(lv audioengine.SpeakerLevel) string {
	if lv.InputLUFS <= -89.0 {
		return fmt.Sprintf("vad %.2f", lv.SpeechProb)
	}
	base := fmt.Sprintf("%.0f %+.0fdB", lv.InputLUFS, lv.GainDB)
	if lv.LimitReason != "" {
		return base + "[" + lv.LimitReason + "]"
	}
	return base
}

func formatSpeakerLevelTooltip(lv audioengine.SpeakerLevel) string {
	limit := lv.LimitReason
	if limit == "" {
		limit = "none"
	}
	noise := "n/a"
	if lv.NoiseDBFS > -89.0 {
		noise = fmt.Sprintf("%.1f dBFS", lv.NoiseDBFS)
	}
	if lv.InputLUFS <= -89.0 {
		return fmt.Sprintf("等待有效语音 · 噪声底 %s · VAD %.2f · 限制 %s", noise, lv.SpeechProb, limit)
	}
	return fmt.Sprintf(
		"输入 %.1f LUFS → 输出 %.1f LUFS · 增益 %+.1f dB · 噪声底 %s · VAD %.2f · 限制 %s",
		lv.InputLUFS, lv.OutputLUFS, lv.GainDB, noise, lv.SpeechProb, limit,
	)
}
