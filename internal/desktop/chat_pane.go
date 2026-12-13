package desktop

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

type workspaceMode uint8

const (
	workspaceWelcome workspaceMode = iota
	workspaceConnecting
	workspaceConnected
)

type chatListItem struct {
	msg     teamspeak.ChatMessage
	compact bool
}

func (w *Window) workspaceMode() workspaceMode {
	snap := w.snapshot.Get()
	if !snap.Reconnecting {
		switch snap.Status {
		case ts.StatusDisconnected:
			return workspaceWelcome
		case ts.StatusConnecting:
			return workspaceConnecting
		}
	}
	return workspaceConnected
}

func (w *Window) renderMainWorkspace() ui.Element {
	return ui.Column().Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Align(s.Stretch),
		s.Background(colorContentBg),
	).Children(func() {
		ui.Show(func() bool { return !w.video.fullscreen.Get() }, w.renderUnifiedToolbar)

		ui.DynamicOn(w.workspaceMode, func(m workspaceMode) {
			switch m {
			case workspaceWelcome:
				w.renderWelcomeState()
			case workspaceConnecting:
				ui.DynamicOn(func() uint64 { return w.snapshot.Get().SessionGen }, func(uint64) { w.renderConnectingState() })
			default:
				ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
					w.renderConnectionBanner()
					w.renderMessageList()
					w.renderComposer()
					w.renderLiveStage()
				})
			}
		})
	})
}

func (w *Window) renderUnifiedToolbar() {
	toolbar := ui.Toolbar(func() {
		sidebarLabel := func() string {
			return ternaryString(w.sidebarOpen.Get(), "隐藏侧边栏", "显示侧边栏")
		}
		ui.Button("").
			Label(sidebarLabel).
			Tooltip(sidebarLabel).
			KeepFocus().
			OnClick(func() { w.sidebarOpen.Set(!w.sidebarOpen.Peek()) }).
			Style(
				s.Width(30),
				s.Height(30),
				s.Padding(0),
				s.Align(s.Center),
				s.Justify(s.Center),
			).
			Children(func() {
				ui.Icon(iconSidebarLeft).Style(
					s.FontSize(15),
					s.When(w.sidebarOpen, s.TextColor(s.Palette.TextMuted)),
				)
			})

		ui.Text(w.chatHeading).
			TooltipTruncated().
			Style(
				s.FontSize(14),
				s.FontWeight(s.Semibold),
				s.SingleLine(true),
				s.MaxWidth(220),
				s.Margin(0, 4, 0, 4),
			)

		ui.Spacer()

		ui.Show(func() bool { return !w.sidebarOpen.Get() }, func() {
			afkLabel := func() string {
				return ternaryString(w.away.Get(), "取消离开", "设为离开")
			}
			ui.Toggle(w.away, "").
				Label(afkLabel).
				Tooltip(afkLabel).
				OnChange(func() { w.setAway(w.away.Peek(), "") }).
				Style(
					s.Width(30),
					s.Height(30),
					s.Padding(0),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.When(w.away, s.Background(colorWarningSurface)),
				).
				Children(func() {
					ui.Icon(iconAFK).Style(
						s.FontSize(16),
						s.When(w.away, s.TextColor(s.Palette.Warning)),
					)
				})

			w.renderVoiceToggles()

			ui.Button("").
				Label("音频设置").
				Tooltip("音频设置").
				OnClick(w.openSettings).
				Style(
					s.Width(30),
					s.Height(30),
					s.Padding(0),
					s.Align(s.Center),
					s.Justify(s.Center),
				).
				Children(func() {
					ui.Icon(iconSettings).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted))
				})
		})
	}).
		Label("主工具栏").
		Style(
			s.Width(s.Fill),
			s.Height(TopBarHeight),
			s.NoShrink(true),
			s.Padding(0, 12),
			s.Gap(4),
			s.BorderWidth(0, 0, 1, 0),
			s.BorderColor(colorHairline),
		)
	if runtime.GOOS == "windows" {
		bar := ui.Current().TitleBar()
		toolbar.DragWindow().Style(s.Dynamic(func() s.Attr {
			return s.Padding(0, 12+bar.Get().Right, 0, 12)
		}))
	}
}

func (w *Window) renderAppAudioPopover() {
	ui.Column().Style(
		s.Width(284),
		s.Padding(4),
		s.Gap(10),
		s.Align(s.Stretch),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text("共享应用音频").Style(s.FontSize(13), s.FontWeight(s.Semibold))
			ui.Spacer()
			ui.Button("刷新").
				Disabled(w.appAudio.loading).
				OnClick(w.refreshAppAudioList).
				Style(s.FontSize(12), s.Padding(4, 8))
		})

		ui.Dynamic(func() {
			loading := w.appAudio.loading.Get()
			loadErr := w.appAudio.loadError.Get()
			apps := w.appAudio.apps.Get()

			if loading && len(apps) == 0 {
				ui.Text("正在扫描音频应用…").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Padding(8, 2))
				return
			}
			if loadErr != "" {
				ui.Text("枚举失败："+loadErr).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.Padding(8, 2))
				return
			}
			if len(apps) == 0 {
				ui.Text("未发现可捕获的音频应用").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Padding(8, 2))
				return
			}

			ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(200)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(3), s.Align(s.Stretch)).Children(func() {
					ui.For(w.appAudio.apps, func(app audioengine.AudioApp) string { return app.ID }, func(app audioengine.AudioApp) {
						selected := func() bool { return w.appAudio.activeID.Get() == app.ID }
						disabled := func() bool {
							if w.appAudio.busy.Get() {
								return true
							}
							return w.snapshot.Get().Status != ts.StatusConnected && !selected()
						}

						ui.Button("").
							Label(app.Name).
							Disabled(disabled).
							OnClick(func() { w.selectAppAudio(app) }).
							Style(
								s.Width(s.Fill),
								s.Padding(6, 8),
								s.Radius(6),
								s.When(selected, s.Background(colorActiveChannelFill)),
							).
							Children(func() {
								ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
									ui.Box().Style(
										s.Width(6),
										s.Height(6),
										s.Radius(3),
										s.NoShrink(true),
										s.Background(func() s.Color {
											if selected() {
												return s.Palette.Accent
											}
											if app.Active {
												return colorOnlineGreen
											}
											return s.Palette.TextMuted.Alpha(0.35)
										}),
									)
									ui.Text(app.Name).Style(s.FontSize(13), s.SingleLine(true), s.Grow(1))
									ui.Show(selected, func() {
										ui.Text("共享中").Style(s.FontSize(11), s.TextColor(s.Palette.Accent), s.NoShrink(true))
									})
								})
							})
					})
				})
			})
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(4), s.Align(s.Stretch)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				ui.Text("应用音量").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				ui.Spacer()
				ui.Text(func() string {
					return fmt.Sprintf("%d%%", int(math.Round(w.appAudio.volume.Get()*100)))
				}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
			})
			ui.Slider(w.appAudio.volume, 0, 1).
				Label("应用音量").
				OnChange(w.applyAudioSettings).
				Style(s.Width(s.Fill))
		})

		ui.Show(func() bool { return w.snapshot.Get().Status != ts.StatusConnected }, func() {
			ui.Text("连接语音频道后可开始共享").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
		}, func() {
			ui.Show(func() bool { return w.outgoingMuted() && w.appAudio.activeID.Get() != "" }, func() {
				ui.Text("当前已闭麦或离开，应用音频同步静音").Style(s.FontSize(11), s.TextColor(s.Palette.Warning))
			})
		})

		ui.Show(func() bool { return w.appAudio.activeID.Get() != "" }, func() {
			ui.Button("停止共享").
				Disabled(w.appAudio.busy).
				OnClick(w.stopAppAudio).
				Style(s.Width(s.Fill))
		})
	})
}

func (w *Window) renderConnectionBanner() {
	ui.Show(func() bool { return w.snapshot.Get().Reconnecting }, func() {
		ui.Row().Style(
			s.Width(s.Fill),
			s.NoShrink(true),
			s.Padding(8, 16),
			s.Align(s.Center),
			s.Gap(10),
			s.Background(colorWarningSurface),
			s.BorderWidth(0, 0, 1, 0),
			s.BorderColor(colorHairline),
		).Children(func() {
			ui.Spinner()
			ui.Text("连接已中断，正在自动重连…").Style(s.FontSize(12), s.NoShrink(true))

			ui.Spacer()
			ui.Button("连接日志").OnClick(w.openConnectionLogs).Style(s.FontSize(11), s.Padding(3, 8), s.NoShrink(true))
			ui.Button("取消").
				OnClick(w.disconnect).
				Style(s.FontSize(11), s.Padding(3, 8), s.NoShrink(true))
		})
	})
}

func (w *Window) renderConnectingState() {
	snap := w.snapshot.Peek()
	target := snap.Address
	bm := w.findBookmark(w.profile.Peek().Bookmarks, snap.BookmarkID)
	if bm != nil {
		target = bookmarkDisplayName(*bm)
	}
	if target == "" {
		target = "服务器"
	}
	ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(24)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.MaxWidth(400), s.Align(s.Center), s.Padding(28, 24), s.Radius(16), s.Background(colorElevatedBg), s.Gap(18)).Children(func() {
			if bm != nil {
				w.renderBookmarkIcon(*bm, 48)
			} else {
				ui.Image(iconDefaultServer).Style(s.Width(48), s.Height(48))
			}
			ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5)).Children(func() {
				ui.Text("正在连接到 "+target).TooltipTruncated().Style(s.MaxWidth(s.Percent(100)), s.SingleLine(true), s.FontSize(17), s.FontWeight(s.Semibold))
				if snap.Address != "" && target != snap.Address {
					ui.Text(snap.Address).TooltipTruncated().Style(s.MaxWidth(s.Percent(100)), s.SingleLine(true), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				}
			})
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Spinner()
				ui.Text(func() string {
					logs := w.snapshot.Get().ConnectLogs
					if len(logs) > 0 {
						last := logs[len(logs)-1].Line
						switch {
						case strings.Contains(last, "tsdns"), strings.Contains(last, "dns srv"):
							return "正在解析服务器地址"
						case strings.Contains(last, "clientinit"), strings.Contains(last, "crypto negotiation"), strings.Contains(last, "initivexpand2"):
							return "正在验证身份"
						}
					}
					return "正在建立连接"
				}).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})
			ui.Row().Style(s.Gap(10)).Children(func() {
				ui.Button("连接日志").OnClick(w.openConnectionLogs)
				ui.Button("取消").OnClick(w.disconnect)
			})
		})
	})
}

func (w *Window) renderWelcomeState() {
	ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(28, 28, 36, 28),
		).Children(func() {
			ui.Column().Style(
				s.Width(s.Fill),
				s.MaxWidth(760),
				s.Gap(22),
			).Children(func() {
				ui.Column().Style(
					s.Width(s.Fill),
					s.Padding(20, 22),
					s.Gap(14),
					s.Radius(14),
					s.Background(colorElevatedBg),
					s.BorderWidth(1),
					s.BorderColor(colorHairline),
				).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
						ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
							ui.Text("快速连接").Style(s.FontSize(16), s.FontWeight(s.Semibold))
							ui.Text("输入 TeamSpeak 3 或 6 服务器地址直接加入，或配置密码与默认频道。").
								Style(s.FontSize(12.5), s.TextColor(s.Palette.TextMuted))
						})
						ui.Button("连接服务器").
							Tooltip("打开完整连接与书签弹窗").
							OnClick(func() { w.openConnectDialog(nil) }).
							Style(s.NoShrink(true), s.FontSize(12.5))
					})

					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.TextInput(w.quickAddress).
							Placeholder("IP / 域名 / 端口（例如 ts.example.com:9987）").
							OnSubmit(w.submitQuickConnect).
							Label("服务器地址").
							Style(s.Grow(1))

						ui.TextInput(w.quickNickname).
							Placeholder("昵称").
							OnSubmit(w.submitQuickConnect).
							Label("昵称").
							Style(s.Width(156), s.NoShrink(true))

						ui.PrimaryButton("").
							Label("快速连接").
							Tooltip("立即连接 (Enter)").
							Disabled(func() bool { return strings.TrimSpace(w.quickAddress.Get()) == "" }).
							OnClick(w.submitQuickConnect).
							Style(
								s.Height(34),
								s.Padding(0, 14),
								s.Radius(8),
								s.NoShrink(true),
							).
							Children(func() {
								ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
									ui.Text("连接").Style(s.FontSize(13), s.FontWeight(s.Medium), s.TextColor(s.Palette.AccentText))
									ui.Icon(iconArrowRight).Style(s.FontSize(14), s.TextColor(s.Palette.AccentText))
								})
							})
					})
				})

				ui.Show(func() bool { return w.snapshot.Get().LastError != "" }, func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(12, 14), s.Gap(12), s.Radius(10), s.Background(colorDangerSurface)).Children(func() {
						ui.Text(func() string { return "连接失败：" + w.snapshot.Get().LastError }).Selectable().Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.TextColor(s.Palette.Danger))
						ui.Show(func() bool { return len(w.snapshot.Get().ConnectLogs) > 0 }, func() { ui.Button("连接日志").OnClick(w.openConnectionLogs).Style(s.NoShrink(true)) })
					})
				})

				ui.Column().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text("已保存的服务器").Style(s.FontSize(14), s.FontWeight(s.Semibold))
						ui.Show(func() bool { return len(w.profile.Get().Bookmarks) > 0 }, func() {
							ui.Badge(func() string {
								return fmt.Sprintf("%d", len(w.profile.Get().Bookmarks))
							}).Style(s.FontFeatures("tnum"))
						})
						ui.Spacer()
						ui.Button("新建书签").
							OnClick(func() { w.openConnectDialog(nil) }).
							Style(s.FontSize(12), s.Padding(4, 10))
					})

					ui.Show(func() bool { return len(w.profile.Get().Bookmarks) == 0 }, func() {
						ui.Column().Style(
							s.Width(s.Fill),
							s.Padding(32, 24),
							s.Gap(10),
							s.Radius(14),
							s.Background(colorElevatedBg),
							s.BorderWidth(1),
							s.BorderColor(colorHairline),
							s.Align(s.Center),
						).Children(func() {
							ui.Box().Style(
								s.Width(42),
								s.Height(42),
								s.Radius(10),
								s.Align(s.Center),
								s.Justify(s.Center),
								s.Background(colorActiveChannelFill),
							).Children(func() {
								ui.Icon(iconServer).Style(s.FontSize(20), s.TextColor(s.Palette.Accent))
							})
							ui.Text("还没有保存的服务器书签").Style(s.FontSize(14), s.FontWeight(s.Medium))
							ui.Text("保存常用服务器后可在这里或左侧书签栏一键直连。").
								Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
						})
					}, func() {
						ui.Box().Style(
							s.Width(s.Fill),
							s.Columns(s.Repeat(2, s.Fr(1))),
							s.Gap(12),
						).Children(func() {
							ui.For(func() []storage.Bookmark { return w.profile.Get().Bookmarks }, func(bm storage.Bookmark) string { return bm.ID }, func(bm storage.Bookmark) {
								w.renderWelcomeBookmarkCard(bm)
							})
						})
					})
				})
			})
		})
	})
}

func (w *Window) renderWelcomeBookmarkCard(bm storage.Bookmark) {
	name := bookmarkDisplayName(bm)
	card := ui.ButtonBase().
		Label("连接 "+name).
		OnClick(func() { w.connectBookmark(bm) }).
		Style(
			s.Width(s.Fill),
			s.Padding(14, 16),
			s.Radius(12),
			s.Direction(s.Vertical),
			s.Align(s.Stretch),
			s.Gap(10),
			s.Background(colorElevatedBg),
			s.BorderWidth(1),
			s.BorderColor(colorHairline),
			s.Hover(s.Background(colorElevatedHover), s.BorderColor(s.Palette.Accent.Alpha(0.45))),
			s.Pressed(s.Background(colorElevatedHover)),
		)

	card.ContextMenu(func(m *ui.Menu) {
		m.Item("连接").OnClick(func() { w.connectBookmark(bm) })
		m.Item("编辑书签…").OnClick(func() {
			copyBM := bm
			w.openConnectDialog(&copyBM)
		})
		m.Separator()
		m.Item("删除书签…").Danger().OnClick(func() {
			w.requestDeleteBookmark(bm)
		})
	})

	card.Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			w.renderBookmarkIcon(bm, 36)
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(name).Style(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true))
				ui.Text(bm.Address).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
			})
			ui.Icon(iconChevronRight).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		})

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			nick := bm.Nickname
			if nick == "" {
				nick = "TeamSpeakUser"
			}
			ui.Text("昵称："+nick).Style(
				s.FontSize(11),
				s.TextColor(s.Palette.TextMuted),
				s.SingleLine(true),
			)
			if bm.DefaultChannel != "" {
				ui.Text("·").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
				ui.Text("# "+bm.DefaultChannel).Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
				)
			}
		})
	})
}

// Speaking updates reuse the same immutable message and log histories.
func sameHistory[T any](a, b []T) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func (w *Window) renderMessageList() {
	history := ui.NewMemoFunc(func() []teamspeak.ChatMessage { return w.snapshot.Get().Messages }, sameHistory[teamspeak.ChatMessage])
	channel := ui.NewMemo(func() ts.ChannelID { return w.snapshot.Get().SelfChannelID })
	msgItems := func() []chatListItem {
		messages, current := history.Get(), channel.Get()
		out := make([]chatListItem, 0, len(messages))
		for _, msg := range messages {
			if msg.Target != ts.TextMessageTargetChannel || (msg.ChannelID != 0 && msg.ChannelID != current) {
				continue
			}
			compact := len(out) > 0 && sameMessageGroup(out[len(out)-1].msg, msg)
			out = append(out, chatListItem{msg: msg, compact: compact})
		}
		return out
	}
	ui.Box().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
		list := ui.List(
			msgItems,
			func(it chatListItem) uint64 { return it.msg.ID },
			func(it chatListItem, _ ui.ListRow) {
				msg := it.msg
				if msg.System {
					ui.Row().Style(
						s.Width(s.Fill),
						s.Padding(8, 0),
						s.Justify(s.Center),
					).Children(func() {
						ui.Text(msg.Body).Style(
							s.FontSize(11),
							s.TextColor(s.Palette.TextMuted),
							s.Padding(3, 10),
							s.Radius(999),
							s.Background(colorRowSelectFill),
						)
					})
					return
				}

				topPad := float32(10)
				if it.compact {
					topPad = 1
				}

				ui.Row().Style(
					s.Width(s.Fill),
					s.Padding(topPad, 6, 2, 6),
					s.Radius(6),
					s.Align(s.Start),
					s.Gap(10),
					s.Hover(s.Background(colorRowHoverSoft)),
				).Children(func() {
					if !it.compact {
						w.renderAvatar(26, func() avatarSource {
							member, ok := w.serverView.Get().Client(msg.SenderID)
							if !ok || msg.SenderUID != "" && (member.UID == nil || *member.UID != msg.SenderUID) {
								return avatarSource{}
							}
							return memberAvatar(member)
						}, s.Margin(2, 0, 0, 0))
					} else {
						ui.Box().Style(s.Width(26), s.NoShrink(true))
					}

					ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
						if !it.compact {
							ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
								ui.Text(msg.SenderName).Style(
									s.FontSize(13),
									s.FontWeight(s.Semibold),
									s.When(func() bool { return msg.SenderID == w.snapshot.Get().SelfID },
										s.TextColor(s.Palette.Accent)),
								)
								ui.Text(msg.SentAt.Format("15:04")).Style(
									s.FontSize(11),
									s.FontFeatures("tnum"),
									s.TextColor(s.Palette.TextMuted),
								)
							})
						}

						w.renderChatBody(msg.Body, w.snapshot.Peek().SelfChannelID)
					})
				})
			},
		).
			FollowEnd().
			FollowAnimation(ui.Smooth).
			Style(
				s.Width(s.Fill),
				s.Height(s.Fill),
				s.Padding(14, 20),
				s.Gap(2),
				s.Justify(s.End),
			)

		ui.Show(func() bool { return !list.AtEnd() }, func() {
			ui.Button("").
				Label("回到最新消息").
				OnClick(list.ScrollToEnd).
				Style(
					s.Position(s.Absolute),
					s.Bottom(12),
					s.Right(20),
					s.Padding(6, 12),
					s.Radius(999),
					s.Background(colorElevatedBg),
					s.BorderWidth(1),
					s.BorderColor(colorHairline),
					s.Shadow(s.BoxShadow{Y: 4, Blur: 14, Color: s.RGBA(0, 0, 0, 0.14)}),
				).
				Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
						ui.Icon(iconArrowDown).Style(s.FontSize(12))
						ui.Text("最新消息").Style(s.FontSize(12))
					})
				})
		})
	})
}

func (w *Window) chatHeading() string {
	switch w.workspaceMode() {
	case workspaceWelcome:
		return "主页"
	case workspaceConnecting:
		return "正在连接"
	}
	snap := w.snapshot.Get()
	if ch, ok := snap.View.Channel(snap.SelfChannelID); ok && ch.Name != "" {
		return "# " + ch.Name
	}
	return "当前频道"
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

func (w *Window) renderVoiceToggles() {
	micLabel := func() string {
		return ternaryString(w.micMuted.Get(), "取消闭麦", "闭麦")
	}
	ui.Toggle(w.micMuted, "").
		Label(micLabel).
		Tooltip(micLabel).
		OnChange(func() { w.setMicrophoneMuted(w.micMuted.Peek()) }).
		Style(
			s.Width(30),
			s.Height(30),
			s.Padding(0),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.When(w.micMuted, s.Background(colorMutedPillBg)),
		).
		Children(func() {
			ui.Icon(func() *ui.SVG {
				if w.micMuted.Get() {
					return iconMicOff
				}
				return iconMic
			}).Style(
				s.FontSize(15),
				s.When(w.micMuted, s.TextColor(colorMutedIcon)),
			)
		})

	speakerLabel := func() string {
		return ternaryString(w.speakerMuted.Get(), "取消静音", "静音")
	}
	ui.Toggle(w.speakerMuted, "").
		Label(speakerLabel).
		Tooltip(speakerLabel).
		OnChange(func() { w.setSpeakerMuted(w.speakerMuted.Peek()) }).
		Style(
			s.Width(30),
			s.Height(30),
			s.Padding(0),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.When(w.speakerMuted, s.Background(colorMutedPillBg)),
		).
		Children(func() {
			ui.Icon(func() *ui.SVG {
				if w.speakerMuted.Get() {
					return iconHeadphonesOff
				}
				return iconHeadphones
			}).Style(
				s.FontSize(15),
				s.When(w.speakerMuted, s.TextColor(colorMutedIcon)),
			)
		})
}
