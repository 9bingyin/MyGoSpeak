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

type logListItem struct {
	index int
	line  string
}

func (w *Window) renderMainWorkspace() {
	mode := func() workspaceMode {
		snap := w.snapshot.Get()
		if snap.Status == ts.StatusDisconnected && !snap.Reconnecting {
			return workspaceWelcome
		}
		if snap.Status == ts.StatusConnecting && !snap.Reconnecting {
			return workspaceConnecting
		}
		return workspaceConnected
	}

	ui.Column().Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Align(s.Stretch),
		s.Background(colorContentBg),
	).Children(func() {
		w.renderUnifiedToolbar()

		ui.DynamicOn(mode, func(m workspaceMode) {
			switch m {
			case workspaceWelcome:
				w.renderWelcomeState()
			case workspaceConnecting:
				w.renderConnectingState()
			default:
				w.renderConnectionBanner()
				w.renderMessageList()
				w.renderComposer()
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

		// When the sidebar (and its Discord dock) is collapsed, surface compact voice controls here.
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

			ui.Button("").
				Label("音频设置").
				Tooltip("音频设置").
				OnClick(w.openAudioSettings).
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
				OnChange(w.applyAudioModalSettings).
				Style(s.Width(s.Fill))
		})

		ui.Text(func() string {
			if w.snapshot.Get().Status != ts.StatusConnected {
				return "连接语音频道后可开始共享"
			}
			if w.outgoingMuted() && w.appAudio.activeID.Get() != "" {
				return "当前已闭麦或离开，应用音频同步静音"
			}
			return "绕过降噪与回声消除 · 闭麦或离开时同步静音"
		}).Style(
			s.FontSize(11),
			s.TextColor(func() s.Color {
				if w.snapshot.Get().Status == ts.StatusConnected && w.outgoingMuted() && w.appAudio.activeID.Get() != "" {
					return s.Palette.Warning
				}
				return s.Palette.TextMuted
			}),
		)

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

			ui.Show(func() bool { return len(w.snapshot.Get().ConnectLogs) > 0 }, func() {
				ui.Text(func() string {
					logs := w.snapshot.Get().ConnectLogs
					if len(logs) == 0 {
						return ""
					}
					return logs[len(logs)-1]
				}).Style(
					s.Font("monospace"),
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
					s.Grow(1),
				)
			}, func() {
				ui.Spacer()
			})

			ui.Button("取消").
				OnClick(w.disconnect).
				Style(s.FontSize(11), s.Padding(3, 8), s.NoShrink(true))
		})
	})
}

func (w *Window) renderConnectingState() {
	targetText := func() string {
		snap := w.snapshot.Get()
		target := snap.Address
		if bm := w.findBookmark(w.profile.Get().Bookmarks, snap.BookmarkID); bm != nil {
			name := bookmarkDisplayName(*bm)
			if name != bm.Address {
				target = name + " (" + bm.Address + ")"
			}
		}
		if target == "" {
			target = "服务器"
		}
		return "正在连接到 " + target
	}

	logItems := func() []logListItem {
		logs := w.snapshot.Get().ConnectLogs
		out := make([]logListItem, len(logs))
		for i, line := range logs {
			out[i] = logListItem{index: i, line: line}
		}
		return out
	}

	ui.Column().Style(
		s.Grow(1),
		s.Width(s.Fill),
		s.Align(s.Center),
		s.Padding(32, 24),
		s.Gap(16),
	).Children(func() {
		ui.Row().Style(
			s.Width(640),
			s.MaxWidth(640),
			s.NoShrink(true),
			s.Align(s.Center),
			s.Gap(10),
		).Children(func() {
			ui.Spinner()
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(targetText).Style(s.FontSize(15), s.FontWeight(s.Semibold), s.SingleLine(true))
				ui.Text("实时显示 TeamSpeak 连接调试日志").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			ui.Button("取消").OnClick(w.disconnect)
		})

		ui.Box().Style(
			s.Width(640),
			s.MaxWidth(640),
			s.Grow(1),
			s.Radius(10),
			s.Background(colorElevatedBg),
			s.BorderWidth(1),
			s.BorderColor(colorHairline),
		).Children(func() {
			ui.Show(func() bool { return len(w.snapshot.Get().ConnectLogs) == 0 }, func() {
				ui.Column().Style(
					s.Width(s.Fill),
					s.Height(s.Fill),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.Padding(20),
				).Children(func() {
					ui.Text("等待连接日志…").Style(s.Font("monospace"), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				})
			}, func() {
				ui.List(
					logItems,
					func(it logListItem) int { return it.index },
					func(it logListItem, _ ui.ListRow) {
						ui.Text(it.line).
							Selectable().
							Style(
								s.Font("monospace"),
								s.FontSize(11),
								s.FontFeatures("tnum"),
								s.LineHeight(1.4),
								s.TextColor(s.Palette.TextMuted),
							)
					},
				).
					FollowEnd().
					Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(12, 14), s.Gap(4))
			})
		})
	})
}

// renderWelcomeState implements the TS6-inspired disconnected home screen
// with all community, discover, contacts, and group-chat chrome stripped out.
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
				// Direct quick-connect bar inspired by TS6's "IP / 域 / 服务器昵称 [▶]".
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

				// Connection failure + debug logs panel (when last connect failed).
				ui.Show(func() bool { return w.snapshot.Get().LastError != "" }, func() {
					ui.Column().Style(
						s.Width(s.Fill),
						s.MaxHeight(180),
						s.Padding(12, 14),
						s.Gap(6),
						s.Radius(12),
						s.Background(colorDangerSurface),
						s.BorderWidth(1),
						s.BorderColor(s.Palette.Danger.Alpha(0.35)),
					).Children(func() {
						ui.Text(func() string { return "连接失败：" + w.snapshot.Get().LastError }).
							Selectable().
							Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.Danger))

						ui.Show(func() bool { return len(w.snapshot.Get().ConnectLogs) > 0 }, func() {
							ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
								ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
									ui.For(func() []logListItem {
										logs := w.snapshot.Get().ConnectLogs
										out := make([]logListItem, len(logs))
										for i, line := range logs {
											out[i] = logListItem{index: i, line: line}
										}
										return out
									}, func(it logListItem) int { return it.index }, func(it logListItem) {
										ui.Text(it.line).
											Selectable().
											Style(
												s.Font("monospace"),
												s.FontSize(10.5),
												s.FontFeatures("tnum"),
												s.TextColor(s.Palette.TextMuted),
											)
									})
								})
							})
						})
					})
				})

				// Saved servers card grid (clean replacement for TS6's community discovery cards).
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

func (w *Window) renderMessageList() {
	msgItems := ui.NewMemoFunc(func() []chatListItem {
		msgs := w.filteredMessages()
		out := make([]chatListItem, len(msgs))
		for i, msg := range msgs {
			out[i] = chatListItem{
				msg:     msg,
				compact: i > 0 && sameMessageGroup(msgs[i-1], msg),
			}
		}
		return out
	}, nil)

	ui.Show(func() bool { return len(msgItems.Get()) == 0 }, func() {
		ui.Column().Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(24),
			s.Gap(4),
		).Children(func() {
			ui.Text("暂无消息").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			ui.Text("发送第一条消息开始聊天。").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
	}, func() {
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
								snap := w.snapshot.Get()
								member, ok := snap.View.Client(msg.SenderID)
								if !ok || msg.SenderUID != "" && (member.UID == nil || *member.UID != msg.SenderUID) {
									return avatarSource{}
								}
								return w.memberAvatar(member, msg.SenderID == snap.SelfID)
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

							ui.Text(msg.Body).
								Selectable().
								Style(s.FontSize(13), s.LineHeight(1.45))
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
	})
}

func (w *Window) renderComposer() {
	canSend := func() bool {
		return w.snapshot.Get().Status == ts.StatusConnected
	}
	hasText := func() bool {
		return strings.TrimSpace(w.composerText.Get()) != ""
	}
	placeholder := func() string {
		if w.snapshot.Get().Status != ts.StatusConnected {
			return "连接服务器后即可发送消息"
		}
		return "发送消息"
	}

	ui.Box().Style(
		s.Width(s.Fill),
		s.NoShrink(true),
		s.Padding(6, 12, 10, 12),
	).Children(func() {
		ui.Row().Style(
			s.Width(s.Fill),
			s.Height(46),
			s.Padding(0, 10, 0, 16),
			s.Radius(10),
			s.Background(colorComposerBg),
			s.BorderWidth(1),
			s.BorderColor(colorUserDockBorder),
			s.Shadow(s.BoxShadow{Y: 2, Blur: 10, Color: s.RGBA(0, 0, 0, 0.16)}),
			s.FocusWithin(s.BorderColor(s.Palette.Accent.Alpha(0.7))),
			s.Align(s.Center),
			s.Gap(8),
		).Children(func() {
			ui.TextInput(w.composerText).
				Placeholder(placeholder).
				OnSubmit(w.sendCurrentMessage).
				Disabled(func() bool { return !canSend() }).
				Label("发送消息").
				FocusRing(false).
				Style(
					s.Grow(1),
					s.Background(s.Transparent),
					s.BorderWidth(0),
					s.Padding(0),
					s.FontSize(13.5),
				)

			ui.ButtonBase().
				Label("发送").
				Tooltip("发送 (Enter)").
				Disabled(func() bool { return !canSend() || !hasText() }).
				OnClick(w.sendCurrentMessage).
				Style(
					s.Width(32),
					s.Height(32),
					s.Radius(7),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					s.Hover(s.Background(colorRowSelectFill)),
					s.Pressed(s.Background(colorRowSelectFill)),
				).
				Children(func() {
					ui.Icon(iconSend).Style(
						s.FontSize(18),
						s.TextColor(func() s.Color {
							if canSend() && hasText() {
								return s.Palette.Accent
							}
							return s.Palette.Accent.Alpha(0.45)
						}),
					)
				})
		})
	})
}

func (w *Window) chatHeading() string {
	snap := w.snapshot.Get()
	if snap.Status == ts.StatusDisconnected && !snap.Reconnecting {
		return "主页"
	}
	if snap.Status == ts.StatusConnecting && !snap.Reconnecting {
		return "正在连接"
	}
	if ch, ok := snap.View.Channel(snap.SelfChannelID); ok && ch.Name != "" {
		return "# " + ch.Name
	}
	return "当前频道"
}

func (w *Window) filteredMessages() []teamspeak.ChatMessage {
	snap := w.snapshot.Get()
	out := make([]teamspeak.ChatMessage, 0, len(snap.Messages))
	for _, m := range snap.Messages {
		if m.Target != ts.TextMessageTargetChannel {
			continue
		}
		if m.ChannelID != 0 && m.ChannelID != snap.SelfChannelID {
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
