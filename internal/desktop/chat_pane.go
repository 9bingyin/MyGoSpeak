package desktop

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

func (w *Window) renderMainWorkspace(c *ui.Context, p palette) {
	t := c.Theme()

	ui.Column(c).Fill().AlignItems(ui.Stretch).Background(p.contentBg).Children(func() {
		w.renderUnifiedToolbar(c, p, t)

		if w.snapshot.Status == ts.StatusDisconnected && !w.snapshot.Reconnecting {
			w.renderWelcomeState(c, p, t)
			return
		}
		if w.snapshot.Status == ts.StatusConnecting && !w.snapshot.Reconnecting {
			w.renderConnectingState(c, p, t)
			return
		}

		w.renderConnectionBanner(c, p, t)
		w.renderMessageList(c, p, t)
		w.renderComposer(c, p, t)
	})
}

func (w *Window) renderUnifiedToolbar(c *ui.Context, p palette, t *ui.Theme) {
	showChatTabs := w.snapshot.Status == ts.StatusConnected || w.snapshot.Reconnecting

	labels := []string{"频道", "服务器"}
	if w.privatePeerID != 0 {
		peerLabel := w.privatePeer
		if peerLabel == "" {
			peerLabel = "私聊"
		}
		if w.unreadPrivate > 0 && w.chatTab != 2 {
			peerLabel = fmt.Sprintf("@ %s (%d)", peerLabel, w.unreadPrivate)
		} else {
			peerLabel = "@ " + peerLabel
		}
		labels = append(labels, peerLabel)
	} else if w.chatTab >= 2 {
		w.chatTab = 0
	}

	ui.Toolbar(c, func() {
		sidebarTip := ternaryString(w.sidebarOpen, "隐藏侧边栏", "显示侧边栏")
		sidebarBtn := ui.Button(c.Key("toggle-sidebar"), "").
			Size(30, 30).
			Padding(0).
			Center().
			Label(sidebarTip).
			Tooltip(sidebarTip+" (Ctrl+B)").
			KeyShortcuts(ui.Cmd, ui.KeyB).
			Children(func() {
				ic := ui.Icon(c, iconSidebarLeft).FontSize(15)
				if w.sidebarOpen {
					ic.TextColor(t.TextMuted)
				}
			})
		if sidebarBtn.Clicked() {
			w.sidebarOpen = !w.sidebarOpen
		}

		heading := w.chatHeading()
		title := ui.Text(c, heading).
			FontSize(14).
			FontWeight(600).
			SingleLine().
			MaxWidth(200).
			Margin(0, 4, 0, 4)
		if title.Truncated() {
			title.Tooltip(heading)
		}

		ui.Spacer(c)

		if showChatTabs {
			seg := ui.Segmented(c.Key("chat-scope"), &w.chatTab, labels...)
			if seg.Changed() && w.chatTab == 2 {
				w.unreadPrivate = 0
			}
			ui.Spacer(c)
		}

		micIcon := iconMic
		micTip := "闭麦"
		if w.micMuted {
			micIcon = iconMicOff
			micTip = "取消闭麦"
		}
		micToggle := ui.Toggle(c.Key("toggle-mic"), &w.micMuted, "").
			Size(30, 30).
			Padding(0).
			Center().
			Label(micTip).
			Tooltip(micTip+" (Ctrl+M)").
			KeyShortcuts(ui.Cmd, ui.KeyM).
			Children(func() {
				ic := ui.Icon(c, micIcon).FontSize(15)
				if w.micMuted {
					ic.TextColor(t.Danger)
				}
			})
		if w.micMuted {
			micToggle.Background(p.dangerSurface)
		}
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
			Size(30, 30).
			Padding(0).
			Center().
			Label(speakerTip).
			Tooltip(speakerTip+" (Ctrl+Shift+D)").
			KeyShortcuts(ui.Cmd|ui.Shift, ui.KeyD).
			Children(func() {
				ic := ui.Icon(c, speakerIcon).FontSize(15)
				if w.speakerMuted {
					ic.TextColor(t.Danger)
				}
			})
		if w.speakerMuted {
			speakerToggle.Background(p.dangerSurface)
		}
		if speakerToggle.Changed() {
			w.setSpeakerMuted(w.speakerMuted)
		}

		shareActive := w.appAudio.activeID != ""
		shareTip := "共享应用音频"
		if shareActive {
			name := w.appAudio.activeName
			if name == "" {
				name = w.appAudio.activeID
			}
			if w.micMuted {
				shareTip = "正在共享：" + name + "（闭麦已静音）"
			} else {
				shareTip = "正在共享：" + name
			}
		}
		shareBtn := ui.Button(c.Key("share-app-audio"), "").
			Size(30, 30).
			Padding(0).
			Center().
			Label("共享应用音频").
			Tooltip(shareTip).
			Children(func() {
				ic := ui.Icon(c, iconMusic).FontSize(14).TextColor(t.TextMuted)
				if shareActive {
					if w.micMuted {
						ic.TextColor(t.Warning)
					} else {
						ic.TextColor(t.Accent)
					}
				}
			})
		if shareActive {
			if w.micMuted {
				shareBtn.Background(p.warningSurface)
			} else {
				shareBtn.Background(p.activeChannelFill)
			}
		}
		if shareBtn.Clicked() {
			w.toggleAppAudioPopover()
		}
		ui.Popover(c.Key("app-audio-popover"), shareBtn, &w.appAudio.open, func() {
			w.renderAppAudioPopover(c, p, t)
		})

		audioBtn := ui.Button(c.Key("audio-settings"), "").
			Size(30, 30).
			Padding(0).
			Center().
			Label("音频设置").
			Tooltip("音频设置 (Ctrl+,)").
			KeyShortcuts(ui.Cmd, ui.KeyComma).
			Children(func() {
				ui.Icon(c, iconSliders).FontSize(14).TextColor(t.TextMuted)
			})
		if audioBtn.Clicked() {
			w.openAudioSettings()
		}

		inspectorTip := ternaryString(w.inspectorOpen, "隐藏检查器", "显示检查器")
		inspectorToggle := ui.Toggle(c.Key("toggle-inspector"), &w.inspectorOpen, "").
			Size(30, 30).
			Padding(0).
			Center().
			Label(inspectorTip).
			Tooltip(inspectorTip+" (Ctrl+I)").
			KeyShortcuts(ui.Cmd, ui.KeyI).
			Children(func() {
				ic := ui.Icon(c, iconInspector).FontSize(15).TextColor(t.TextMuted)
				if w.inspectorOpen {
					ic.TextColor(t.Accent)
				}
			})
		if inspectorToggle.Changed() && w.inspectorOpen {
			w.syncInspectorWithSelection()
		}
	}).
		Label("主工具栏").
		FillWidth().
		Height(topBarHeight).
		Shrink(0).
		Padding(0, 12).
		Gap(4).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.hairline)
}

func (w *Window) renderAppAudioPopover(c *ui.Context, p palette, t *ui.Theme) {
	ui.Column(c).Width(284).Padding(4).Gap(10).AlignItems(ui.Stretch).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "共享应用音频").FontSize(13).FontWeight(600)
			ui.Spacer(c)
			refreshBtn := ui.Button(c.Key("refresh-app-audio"), "刷新").
				FontSize(12).
				Padding(4, 8).
				Disabled(w.appAudio.loading)
			if refreshBtn.Clicked() {
				w.refreshAppAudioList()
			}
		})

		if w.appAudio.loading && len(w.appAudio.apps) == 0 {
			ui.Text(c, "正在扫描音频应用…").FontSize(12).TextColor(t.TextMuted).Padding(8, 2)
		} else if w.appAudio.loadError != "" {
			ui.Text(c, "枚举失败："+w.appAudio.loadError).FontSize(12).TextColor(t.Danger).Padding(8, 2)
		} else if len(w.appAudio.apps) == 0 {
			ui.Text(c, "未发现可捕获的音频应用").FontSize(12).TextColor(t.TextMuted).Padding(8, 2)
		} else {
			connected := w.snapshot.Status == ts.StatusConnected
			ui.Scroll(c).FillWidth().MaxHeight(200).Children(func() {
				ui.Column(c).FillWidth().Gap(3).AlignItems(ui.Stretch).Children(func() {
					for _, app := range w.appAudio.apps {
						selected := app.ID == w.appAudio.activeID
						dotColor := t.TextMuted.Alpha(0.35)
						if selected {
							dotColor = t.Accent
						} else if app.Active {
							dotColor = t.Success
						}

						row := ui.Button(c.Key(app.ID), "").
							FillWidth().
							Padding(6, 8).
							Radius(6).
							Label(app.Name).
							Disabled(w.appAudio.busy || (!connected && !selected)).
							Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
									ui.Box(c).Size(6, 6).Radius(3).Background(dotColor).Shrink(0)
									ui.Text(c, app.Name).FontSize(13).SingleLine().Grow(1)
									if selected {
										ui.Text(c, "共享中").FontSize(11).TextColor(t.Accent).Shrink(0)
									}
								})
							})
						if selected {
							row.Background(p.activeChannelFill)
						}
						if row.Clicked() {
							w.selectAppAudio(app)
						}
					}
				})
			})
		}

		ui.Column(c).FillWidth().Gap(4).AlignItems(ui.Stretch).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, "应用音量").FontSize(12).TextColor(t.TextMuted)
				ui.Spacer(c)
				ui.Text(c, fmt.Sprintf("%d%%", int(math.Round(w.appAudio.volume*100)))).
					FontSize(12).
					FontFeatures("tnum").
					TextColor(t.TextMuted)
			})
			slider := ui.Slider(c.Key("app-audio-volume"), &w.appAudio.volume, 0, 1).
				Label("应用音量").
				FillWidth()
			if slider.Changed() {
				w.setAppAudioVolume(w.appAudio.volume)
			}
		})

		if w.snapshot.Status != ts.StatusConnected {
			ui.Text(c, "连接语音频道后可开始共享").FontSize(11).TextColor(t.TextMuted)
		} else if w.micMuted && w.appAudio.activeID != "" {
			ui.Text(c, "当前已闭麦，应用音频同步静音").FontSize(11).TextColor(t.Warning)
		} else {
			ui.Text(c, "绕过降噪与回声消除 · 闭麦时同步静音").FontSize(11).TextColor(t.TextMuted)
		}

		if w.appAudio.activeID != "" {
			stopBtn := ui.Button(c.Key("stop-app-audio"), "停止共享").
				FillWidth().
				Disabled(w.appAudio.busy)
			if stopBtn.Clicked() {
				w.stopAppAudio()
			}
		}
	})
}

func (w *Window) renderConnectionBanner(c *ui.Context, p palette, t *ui.Theme) {
	if !w.snapshot.Reconnecting {
		return
	}
	latestLog := ""
	if n := len(w.snapshot.ConnectLogs); n > 0 {
		latestLog = w.snapshot.ConnectLogs[n-1]
	}

	ui.Row(c).
		FillWidth().
		Shrink(0).
		Padding(7, 16).
		AlignItems(ui.Center).
		Gap(8).
		Background(p.warningSurface).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.hairline).
		Children(func() {
			ui.Spinner(c)
			ui.Text(c, "正在重新连接…").FontSize(12).Shrink(0)
			if latestLog != "" {
				ui.Text(c, latestLog).
					Font("monospace").
					FontSize(11).
					TextColor(t.TextMuted).
					SingleLine().
					Grow(1)
			} else {
				ui.Spacer(c)
			}
			if ui.Button(c, "取消").FontSize(11).Padding(3, 8).Shrink(0).Clicked() {
				w.disconnect()
			}
		})
}

func (w *Window) renderConnectingState(c *ui.Context, p palette, t *ui.Theme) {
	target := w.snapshot.Address
	if bm := w.currentBookmark(); bm != nil {
		name := bookmarkDisplayName(*bm)
		if name != bm.Address {
			target = name + " (" + bm.Address + ")"
		}
	}
	if target == "" {
		target = "服务器"
	}

	logs := w.snapshot.ConnectLogs

	ui.Column(c).
		Grow(1).
		FillWidth().
		AlignItems(ui.Center).
		Padding(32, 24).
		Gap(16).
		Children(func() {
			ui.Row(c).
				Width(640).
				MaxWidth(640).
				Shrink(0).
				AlignItems(ui.Center).
				Gap(10).
				Children(func() {
					ui.Spinner(c)
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, "正在连接到 "+target).FontSize(15).FontWeight(600).SingleLine()
						ui.Text(c, "实时显示 TeamSpeak 连接调试日志").FontSize(12).TextColor(t.TextMuted)
					})
					if ui.Button(c, "取消").Clicked() {
						w.disconnect()
					}
				})

			ui.Box(c).
				Width(640).
				MaxWidth(640).
				Grow(1).
				Radius(10).
				Background(p.elevatedBg).
				Border(1, p.hairline).
				Children(func() {
					if len(logs) == 0 {
						ui.Column(c).Fill().Center().Padding(20).Children(func() {
							ui.Text(c, "等待连接日志…").Font("monospace").FontSize(12).TextColor(t.TextMuted)
						})
						return
					}
					ui.List(c, &w.connectLogList, len(logs)).
						ItemKey(func(i int) any { return i }).
						Fill().
						Padding(12, 14).
						Gap(4).
						Rows(func(r ui.ListRow) {
							ui.Text(c, logs[r.Index]).
								Font("monospace").
								FontSize(11).
								FontFeatures("tnum").
								LineHeight(1.4).
								TextColor(t.TextMuted).
								Selectable()
						})
				})
		})
}

func (w *Window) renderWelcomeState(c *ui.Context, p palette, t *ui.Theme) {
	ui.Column(c).
		Grow(1).
		FillWidth().
		Center().
		Padding(32).
		Gap(18).
		Children(func() {
			ui.Column(c).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Box(c).
					Size(48, 48).
					Radius(12).
					Center().
					Background(p.activeChannelFill).
					Children(func() {
						ui.Icon(c, iconServer).FontSize(22).TextColor(t.Accent)
					})
				ui.Text(c, "TeamSpeak").FontSize(22).FontWeight(600)
				ui.Text(c, "连接服务器以加入语音频道或收发消息。").
					FontSize(13).
					TextColor(t.TextMuted)
			})

			ui.Row(c).Gap(10).Children(func() {
				if ui.PrimaryButton(c, "连接服务器").Clicked() {
					w.openConnectDialog(nil)
				}
				if ui.Button(c, "音频设置").Clicked() {
					w.openAudioSettings()
				}
			})

			if w.snapshot.LastError != "" {
				ui.Column(c).
					Width(440).
					MaxHeight(160).
					Padding(10, 12).
					Gap(6).
					Radius(10).
					Background(p.dangerSurface).
					Border(1, t.Danger.Alpha(0.35)).
					Children(func() {
						ui.Text(c, "连接失败："+w.snapshot.LastError).
							FontSize(12).
							FontWeight(500).
							TextColor(t.Danger).
							Selectable()
						if len(w.snapshot.ConnectLogs) > 0 {
							ui.Scroll(c).Grow(1).FillWidth().Children(func() {
								ui.Column(c).FillWidth().Gap(2).Children(func() {
									for _, line := range w.snapshot.ConnectLogs {
										ui.Text(c, line).
											Font("monospace").
											FontSize(10.5).
											FontFeatures("tnum").
											TextColor(t.TextMuted).
											Selectable()
									}
								})
							})
						}
					})
			}

			if len(w.savedBookmarks) > 0 {
				ui.Column(c).
					Width(380).
					MaxHeight(260).
					Gap(6).
					Margin(8, 0, 0, 0).
					Children(func() {
						ui.Text(c, "已保存的服务器").
							FontSize(11).
							FontWeight(600).
							TextColor(t.TextMuted).
							Padding(0, 4)

						ui.Scroll(c).Grow(1).FillWidth().Children(func() {
							ui.Column(c).
								FillWidth().
								Radius(10).
								Background(p.elevatedBg).
								Border(1, p.hairline).
								Padding(4).
								Gap(2).
								Children(func() {
									for i := range w.savedBookmarks {
										bm := w.savedBookmarks[i]
										w.renderWelcomeBookmarkRow(c, bm, p, t)
									}
								})
						})
					})
			}
		})
}

func (w *Window) renderWelcomeBookmarkRow(c *ui.Context, bm storage.Bookmark, p palette, t *ui.Theme) {
	name := bookmarkDisplayName(bm)
	row := ui.ButtonBase(c.Key("welcome-bm-"+bm.ID)).
		FillWidth().
		Padding(8, 10).
		Radius(7).
		AlignItems(ui.Center).
		Gap(10).
		Label("连接 " + name)
	if row.Hovered() || row.Pressed() {
		row.Background(p.rowSelectFill)
	}
	if row.Clicked() {
		w.connectBookmark(bm)
	}
	row.ContextMenu(func(m *ui.Menu) {
		if m.Item("连接").Chosen() {
			w.connectBookmark(bm)
		}
		if m.Item("编辑书签…").Chosen() {
			copyBM := bm
			w.openConnectDialog(&copyBM)
		}
		m.Separator()
		if m.Item("删除书签…").Danger().Chosen() {
			w.requestDeleteBookmark(bm)
		}
	})

	row.Children(func() {
		ui.Avatar(c, name, nil).Size(28, 28).FontSize(11).Shrink(0)
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			ui.Text(c, name).FontSize(13).FontWeight(500).SingleLine()
			ui.Text(c, bm.Address).FontSize(11).TextColor(t.TextMuted).SingleLine()
		})
		ui.Icon(c, iconChevronRight).FontSize(13).TextColor(t.TextMuted).Shrink(0)
	})
}

func (w *Window) renderMessageList(c *ui.Context, p palette, t *ui.Theme) {
	msgs := w.filteredMessages()
	if len(msgs) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Gap(4).Children(func() {
			ui.Text(c, "暂无消息").FontSize(13).TextColor(t.TextMuted)
			if w.chatTab == 0 {
				ui.Text(c, "发送第一条消息开始聊天。").FontSize(12).TextColor(t.TextMuted)
			}
		})
		return
	}

	ui.Box(c).Grow(1).FillWidth().Children(func() {
		ui.List(c, &w.chatList, len(msgs)).
			ItemKey(func(i int) any { return msgs[i].ID }).
			Fill().
			Padding(14, 20).
			Gap(2).
			Justify(ui.End).
			Rows(func(r ui.ListRow) {
				msg := msgs[r.Index]
				if msg.System {
					ui.Row(c).FillWidth().Padding(8, 0).Justify(ui.Center).Children(func() {
						ui.Text(c, msg.Body).
							FontSize(11).
							TextColor(t.TextMuted).
							Padding(3, 10).
							Radius(999).
							Background(p.rowSelectFill)
					})
					return
				}

				compact := r.Index > 0 && sameMessageGroup(msgs[r.Index-1], msg)
				topPad := float32(10)
				if compact {
					topPad = 1
				}

				msgRow := ui.Row(c).
					FillWidth().
					Padding(topPad, 6, 2, 6).
					Radius(6).
					AlignItems(ui.Start).
					Gap(10)
				if r.Hovered() {
					msgRow.Background(p.rowSelectFill.Alpha(0.5))
				}

				msgRow.Children(func() {
					if !compact {
						ui.Avatar(c, msg.SenderName, nil).Size(26, 26).FontSize(10).Margin(2, 0, 0, 0).Shrink(0)
					} else {
						ui.Box(c).Width(26).Shrink(0)
					}

					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						if !compact {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
								sender := ui.Text(c, msg.SenderName).FontSize(13).FontWeight(600)
								if msg.SenderID == w.snapshot.SelfID {
									sender.TextColor(t.Accent)
								}
								ui.Text(c, msg.SentAt.Format("15:04")).
									FontSize(11).
									FontFeatures("tnum").
									TextColor(t.TextMuted)
							})
						}

						body := ui.Text(c, msg.Body).FontSize(13).LineHeight(1.45).Selectable()
						body.ContextMenu(func(m *ui.Menu) {
							m.EditItems()
							if msg.SenderID != 0 && msg.SenderID != w.snapshot.SelfID {
								if member, ok := w.snapshot.View.Client(msg.SenderID); ok {
									m.Separator()
									if m.Item("与 " + member.Nickname + " 私聊").Chosen() {
										w.openPrivateChat(member)
									}
									if m.Item("查看成员信息").Chosen() {
										w.openMemberInspector(member.ID)
									}
								}
							}
						})
					})
				})
			})

		if !w.chatList.AtEnd() {
			scrollBtn := ui.Button(c.Key("scroll-to-end"), "").
				Absolute().
				Bottom(12).
				Right(20).
				Padding(6, 12).
				Radius(999).
				Background(p.elevatedBg).
				Border(1, p.hairline).
				Shadow(0, 4, 14, 0, ui.RGBA(0, 0, 0, 0.14)).
				Label("回到最新消息").
				Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
						ui.Icon(c, iconArrowDown).FontSize(12)
						ui.Text(c, "最新消息").FontSize(12)
					})
				})
			if scrollBtn.Clicked() {
				w.chatList.ScrollToEnd()
			}
		}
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
		placeholder = "请先在左侧选择成员发起私聊"
	}

	borderColor := p.hairline
	if w.composerHandle.Focused(c) {
		borderColor = t.Accent.Alpha(0.75)
	}

	ui.Row(c).
		Shrink(0).
		Margin(10, 18, 14, 18).
		Padding(5, 6, 5, 12).
		Radius(10).
		Background(p.composerBg).
		Border(1, borderColor).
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
				Size(28, 28).
				Radius(999).
				Padding(0).
				Center().
				Disabled(!canSend || strings.TrimSpace(w.composerText) == "").
				Label("发送").
				Tooltip("发送 (Enter)").
				Children(func() {
					ui.Icon(c, iconSend).FontSize(14)
				})
			if sendBtn.Clicked() {
				w.sendCurrentMessage()
			}
		})
}

func (w *Window) chatHeading() string {
	if w.snapshot.Status == ts.StatusDisconnected && !w.snapshot.Reconnecting {
		return "TeamSpeak"
	}
	if w.snapshot.Status == ts.StatusConnecting && !w.snapshot.Reconnecting {
		return "正在连接"
	}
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
