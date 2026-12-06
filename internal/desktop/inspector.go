package desktop

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
)

func (w *Window) renderInspector(c *ui.Context, p palette) {
	t := c.Theme()

	ui.Column(c).
		Fill().
		Background(p.inspectorBg).
		Children(func() {
			w.renderInspectorHeader(c, p, t)

			ui.Scroll(c).Grow(1).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Padding(16).Gap(16).Children(func() {
					switch w.inspector.kind {
					case detailTargetChannel:
						w.renderInspectorChannel(c, p, t)
					case detailTargetMember:
						w.renderInspectorMember(c, p, t)
					default:
						w.renderInspectorServer(c, p, t)
					}
				})
			})
		})
}

func (w *Window) renderInspectorHeader(c *ui.Context, p palette, t *ui.Theme) {
	heading := "服务器信息"
	switch w.inspector.kind {
	case detailTargetChannel:
		heading = "频道信息"
	case detailTargetMember:
		heading = "成员信息"
	}

	ui.Row(c).
		FillWidth().
		Height(topBarHeight).
		Shrink(0).
		Padding(0, 12, 0, 16).
		AlignItems(ui.Center).
		Gap(8).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.hairline).
		Children(func() {
			ui.Text(c, heading).FontSize(13).FontWeight(600).Grow(1)

			if w.inspector.kind != detailTargetServer {
				srvBtn := ui.ButtonBase(c.Key("inspector-back-server")).
					Padding(4, 8).
					Radius(6).
					Label("查看服务器信息")
				if srvBtn.Hovered() {
					srvBtn.Background(p.rowSelectFill)
				}
				srvBtn.Children(func() {
					ui.Text(c, "服务器").FontSize(11).TextColor(t.TextMuted)
				})
				if srvBtn.Clicked() {
					w.inspectServer()
				}
			}

			closeBtn := ui.ButtonBase(c.Key("inspector-close")).
				Size(26, 26).
				Radius(6).
				Center().
				Label("关闭检查器").
				Tooltip("关闭检查器")
			if closeBtn.Hovered() {
				closeBtn.Background(p.rowSelectFill)
			}
			closeBtn.Children(func() {
				ui.Icon(c, iconClose).FontSize(13).TextColor(t.TextMuted)
			})
			if closeBtn.Clicked() {
				w.inspectorOpen = false
			}
		})
}

func (w *Window) renderInspectorServer(c *ui.Context, p palette, t *ui.Theme) {
	title := w.snapshot.ServerTitle()
	if title == "" {
		title = "未连接服务器"
	}

	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Box(c).Size(36, 36).Radius(9).Center().Background(p.activeChannelFill).Shrink(0).Children(func() {
				ui.Icon(c, iconServer).FontSize(18).TextColor(t.Accent)
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, title).FontSize(14).FontWeight(600).SingleLine()
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Box(c).Size(6, 6).Radius(3).Background(statusDotColor(t, w.snapshot.Status, w.snapshot.Reconnecting))
					ui.Text(c, statusLabel(w.snapshot.Status, w.snapshot.Reconnecting)).FontSize(12).TextColor(t.TextMuted)
				})
			})
		})

		connected := w.snapshot.Status == ts.StatusConnected
		connecting := w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting
		hasTarget := w.snapshot.HasLastConnect || w.currentBookmark() != nil

		ui.Row(c).FillWidth().Gap(8).Children(func() {
			if !connected && !connecting && hasTarget {
				if ui.PrimaryButton(c, "重新连接").FontSize(12).Grow(1).Clicked() {
					if bm := w.currentBookmark(); bm != nil {
						w.connectBookmark(*bm)
					} else {
						w.reconnect()
					}
				}
			} else if !connected && !connecting {
				if ui.PrimaryButton(c, "连接服务器…").FontSize(12).Grow(1).Clicked() {
					w.openConnectDialog(nil)
				}
			}
			if connected || connecting {
				if ui.Button(c, "断开连接").FontSize(12).Grow(1).Clicked() {
					w.disconnect()
				}
			}
		})
	})

	ui.Divider(c)

	ui.Column(c).FillWidth().Gap(12).Children(func() {
		addr := w.snapshot.Address
		if addr == "" {
			addr = "—"
		}
		renderInspectorField(c, t, "地址", addr, false)
		if nick := w.snapshot.SelfNickname(); nick != "" {
			renderInspectorField(c, t, "当前昵称", nick, false)
		}
		if w.snapshot.HasRoundTrip {
			renderInspectorField(c, t, "延迟 (RTT)", fmt.Sprintf("%d ms", w.snapshot.RoundTrip.Milliseconds()), true)
		}
		renderInspectorField(c, t, "频道数", fmt.Sprintf("%d", len(w.snapshot.View.Channels())), true)
		renderInspectorField(c, t, "在线成员", fmt.Sprintf("%d", len(w.snapshot.View.Clients())), true)
	})

	if w.snapshot.LastError != "" {
		ui.Divider(c)
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, "最近错误").FontSize(11).FontWeight(600).TextColor(t.Danger)
			ui.Text(c, w.snapshot.LastError).FontSize(12).TextColor(t.Danger).Selectable()
		})
	}
}

func (w *Window) renderInspectorChannel(c *ui.Context, p palette, t *ui.Theme) {
	ch, ok := w.snapshot.View.Channel(w.inspector.channelID)
	if cached, found := w.inspector.channelCache[w.inspector.channelID]; found {
		ch = cached
		ok = true
	}
	if !ok {
		ui.Text(c, "频道信息不可用").FontSize(13).TextColor(t.TextMuted)
		return
	}

	isCurrent := ch.ID == w.snapshot.SelfChannelID
	members := w.snapshot.View.ClientsIn(ch.ID)

	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			icon := iconHash
			if isCurrent {
				icon = iconVolume
			}
			ui.Box(c).Size(36, 36).Radius(9).Center().Background(p.activeChannelFill).Shrink(0).Children(func() {
				ui.Icon(c, icon).FontSize(17).TextColor(t.Accent)
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, ch.Name).FontSize(14).FontWeight(600).SingleLine()
				sub := fmt.Sprintf("%d 位成员", len(members))
				if isCurrent {
					sub = "当前所在频道 · " + sub
				}
				ui.Text(c, sub).FontSize(12).TextColor(t.TextMuted).FontFeatures("tnum")
			})
		})

		if !isCurrent && w.snapshot.Status == ts.StatusConnected {
			if ui.PrimaryButton(c, "加入频道").FontSize(12).FillWidth().Clicked() {
				w.requestJoinChannel(ch)
			}
		}
	})

	ui.Divider(c)

	ui.Column(c).FillWidth().Gap(12).Children(func() {
		if ch.Topic != "" {
			renderInspectorField(c, t, "主题", ch.Topic, false)
		}
		if ch.HasPassword {
			renderInspectorField(c, t, "访问控制", "需要密码", false)
		}
		if ch.MaxClients >= 0 {
			renderInspectorField(c, t, "人数上限", fmt.Sprintf("%d", ch.MaxClients), true)
		}
		if w.inspector.loadingChannel == ch.ID {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Spinner(c)
				ui.Text(c, "正在加载频道描述…").FontSize(12).TextColor(t.TextMuted)
			})
		} else if w.inspector.loadError != "" {
			ui.Text(c, "加载描述失败："+w.inspector.loadError).FontSize(12).TextColor(t.Danger)
		} else if ch.Description != nil && *ch.Description != "" {
			renderInspectorField(c, t, "描述", *ch.Description, false)
		}
	})
}

func (w *Window) renderInspectorMember(c *ui.Context, _ palette, t *ui.Theme) {
	member, ok := w.snapshot.View.Client(w.inspector.clientID)
	if !ok {
		ui.Text(c, "成员信息不可用").FontSize(13).TextColor(t.TextMuted)
		return
	}

	isSelf := member.ID == w.snapshot.SelfID
	isSpeaking := w.snapshot.Speaking[member.ID]

	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			avatar := ui.Avatar(c, member.Nickname, nil).Size(36, 36).FontSize(13).Shrink(0)
			if isSpeaking {
				avatar.Border(2, t.Success)
			}
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, member.Nickname).FontSize(14).FontWeight(600).SingleLine()
				role := "成员"
				if isSelf {
					role = "当前用户"
				} else if isSpeaking {
					role = "正在发言"
				}
				ui.Text(c, role).FontSize(12).TextColor(t.TextMuted)
			})
		})

		if !isSelf {
			if ui.PrimaryButton(c, "发起私聊").FontSize(12).FillWidth().Clicked() {
				w.openPrivateChat(member)
			}
		}
	})

	ui.Divider(c)

	ui.Column(c).FillWidth().Gap(12).Children(func() {
		if ch, ok := w.snapshot.View.Channel(member.ChannelID); ok {
			renderInspectorField(c, t, "所在频道", ch.Name, false)
		}
		if member.UID != nil && *member.UID != "" {
			renderInspectorField(c, t, "UID", string(*member.UID), false)
		}
		if member.Platform != nil && *member.Platform != "" {
			renderInspectorField(c, t, "平台", *member.Platform, false)
		}
		if member.Version != nil && *member.Version != "" {
			renderInspectorField(c, t, "客户端版本", *member.Version, false)
		}

		var states []string
		if member.IsInputMuted != nil && *member.IsInputMuted {
			states = append(states, "已闭麦")
		}
		if member.IsOutputMuted != nil && *member.IsOutputMuted {
			states = append(states, "已静音")
		}
		if member.IsAway != nil && *member.IsAway {
			states = append(states, "离开")
		}
		if len(states) == 0 {
			states = append(states, "正常")
		}
		renderInspectorField(c, t, "语音状态", strings.Join(states, " · "), false)
		if lv, ok := w.snapshot.SpeakerLevels[member.ID]; ok {
			renderInspectorField(c, t, "响度平衡 (DEBUG)", formatSpeakerLevelTooltip(lv), true)
		}
	})
}

func renderInspectorField(c *ui.Context, t *ui.Theme, label, value string, tabular bool) {
	ui.Column(c).FillWidth().Gap(2).Children(func() {
		ui.Text(c, label).FontSize(11).FontWeight(500).TextColor(t.TextMuted)
		val := ui.Text(c, value).FontSize(13).Selectable()
		if tabular {
			val.FontFeatures("tnum")
		}
	})
}
