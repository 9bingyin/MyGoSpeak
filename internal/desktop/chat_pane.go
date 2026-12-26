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
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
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

func (w *Window) chatOverlayBottom() float32 {
	if w.workspaceMode() == workspaceConnected && !w.serverOpen.Get() {
		return max(72, w.composerHeight.Get()+8)
	}
	return livePreviewInset
}

func (w *Window) renderMainWorkspace() ui.Element {
	return ui.Column().Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Align(s.Stretch),
	).Children(func() {
		ui.Show(func() bool { return !w.live.expanded.Get() }, w.renderUnifiedToolbar)

		ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Background(colorContentBg)).Children(func() {
			ui.DynamicOn(w.workspaceMode, func(m workspaceMode) {
				switch m {
				case workspaceWelcome:
					w.renderWelcomeState()
				case workspaceConnecting:
					ui.DynamicOn(func() uint64 { return w.snapshot.Get().SessionGen }, func(uint64) { w.renderConnectingState() })
				default:
					w.renderConnectionBanner()
					ui.Show(w.serverOpen, w.renderServerPage, func() {
						w.renderMessageList()
						w.renderComposer()
					})
					w.renderLiveStage()
				}
			})
		})
	})
}

func (w *Window) renderUnifiedToolbar() {
	toolbar := ui.Toolbar(func() {
		ui.Show(w.serverOpen, func() {
			ui.ButtonBase().
				Label(locales.BackToChat()).
				Tooltip(locales.BackToChat()).
				OnClick(func() { w.serverOpen.Set(false) }).
				Style(
					s.Width(30), s.Height(30), s.Radius(7), s.NoShrink(true),
					s.Align(s.Center), s.Justify(s.Center), s.MarginRight(4), controlMotion,
					s.TextColor(s.Palette.TextMuted),
					s.Hover(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
					s.Pressed(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
				).
				Children(func() {
					ui.Icon(iconChevronLeft).Style(s.FontSize(16))
				})
			ui.Text(locales.ServerInfo()).Style(
				s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true), s.MinWidth(0),
			)
			ui.Spacer()
		}, func() {
			ui.Text(w.chatHeading).TooltipTruncated().Style(
				s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true), s.MinWidth(0),
			)
			ui.Spacer()
		})
	}).
		Label(locales.Toolbar()).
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
		s.Width(s.Fill),
		s.Gap(12),
		s.Align(s.Stretch),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(locales.ShareAppAudio()).Style(s.FontSize(13), s.FontWeight(s.Semibold))
			ui.Spacer()
			ui.Button(locales.Refresh()).
				Disabled(w.audio.appAudio.loading).
				OnClick(w.audio.refreshAppAudioList).
				Style(s.FontSize(12), s.Padding(4, 8))
		})

		ui.Dynamic(func() {
			loading := w.audio.appAudio.loading.Get()
			loadErr := w.audio.appAudio.loadError.Get()
			apps := w.audio.appAudio.apps.Get()

			if loading && len(apps) == 0 {
				ui.Column().Role(ui.RoleStatus).Label(locales.FindingApps()).Style(s.Width(s.Fill), s.Gap(3), s.Align(s.Stretch)).Children(func() {
					for _, w := range []float32{136, 108, 152} {
						ui.Row().Style(s.Width(s.Fill), s.Height(34), s.Padding(6, 8), s.Align(s.Center), s.Gap(8)).Children(func() {
							skeleton(s.Width(6), s.Height(6), s.Radius(3), s.NoShrink(true))
							skeleton(s.Width(w), s.Height(13))
						})
					}
				})
				return
			}
			if loadErr != "" {
				ui.Text(locales.AppsFailed(loadErr)).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.Padding(8, 2))
				return
			}
			if len(apps) == 0 {
				ui.Text(locales.NoApps()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Padding(8, 2))
				return
			}

			ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(200)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(3), s.Align(s.Stretch)).Children(func() {
					ui.For(w.audio.appAudio.apps, func(app audioengine.AudioApp) string { return app.ID }, func(app audioengine.AudioApp) {
						selected := func() bool { return w.audio.appAudio.activeID.Get() == app.ID }
						disabled := func() bool {
							if w.audio.appAudio.busy.Get() {
								return true
							}
							return w.snapshot.Get().Status != ts.StatusConnected && !selected()
						}

						ui.ButtonBase().
							Label(app.Name).
							Disabled(disabled).
							OnClick(func() { w.audio.selectAppAudio(app) }).
							Style(
								s.Width(s.Fill),
								s.MinHeight(34),
								s.Padding(6, 8),
								s.Radius(6),
								s.Align(s.Center),
								s.Hover(s.Background(colorRowSelectFill)),
								s.Focused(s.Background(colorRowSelectFill)),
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
										ui.Text(locales.Sharing()).Style(s.FontSize(11), s.TextColor(s.Palette.Accent), s.NoShrink(true))
									})
								})
							})
					})
				})
			})
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(4), s.Align(s.Stretch)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				ui.Text(locales.AppVolume()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				ui.Spacer()
				ui.Text(func() string {
					return fmt.Sprintf("%d%%", int(math.Round(w.audio.appAudio.volume.Get())))
				}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
			})
			ui.Slider(w.audio.appAudio.volume, 0, 100).
				Label(locales.AppVolume()).
				OnChange(w.audio.applyAudioSettings).
				Style(s.Width(s.Fill))
		})

		ui.Show(func() bool { return w.snapshot.Get().Status != ts.StatusConnected }, func() {
			ui.Text(locales.ConnectToShare()).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
		}, func() {
			ui.Show(func() bool { return w.outgoingMuted() && w.audio.appAudio.activeID.Get() != "" }, func() {
				ui.Text(locales.ShareMuteHint()).Style(s.FontSize(11), s.TextColor(s.Palette.Warning))
			})
		})

		ui.Show(func() bool { return w.audio.appAudio.activeID.Get() != "" }, func() {
			ui.Button(locales.StopSharing()).
				Disabled(w.audio.appAudio.busy).
				OnClick(w.audio.stopAppAudio).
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
			ui.Text(locales.Reconnecting()).Style(s.FontSize(12), s.NoShrink(true))

			ui.Spacer()
			ui.Button(locales.ConnectionLogs()).OnClick(w.openConnectionLogs).Style(s.FontSize(11), s.Padding(3, 8), s.NoShrink(true))
			ui.Button(locales.Cancel()).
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
		target = locales.Server()
	}
	ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(24)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.MaxWidth(400), s.Align(s.Center), s.Padding(28, 24), s.Radius(16), s.Background(colorElevatedBg), s.Gap(18)).Children(func() {
			if bm != nil {
				w.renderBookmarkIcon(*bm, 48)
			} else {
				ui.Image(iconDefaultServer).Style(s.Width(48), s.Height(48))
			}
			ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5)).Children(func() {
				ui.Text(locales.ConnectingTo(target)).TooltipTruncated().Style(s.MaxWidth(s.Percent(100)), s.SingleLine(true), s.FontSize(17), s.FontWeight(s.Semibold))
				if snap.Address != "" && target != snap.Address {
					ui.Text(snap.Address).TooltipTruncated().Style(s.MaxWidth(s.Percent(100)), s.SingleLine(true), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				}
			})
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Spinner()
				ui.Text(func() string {
					snap := w.snapshot.Get()
					switch {
					case snap.ConnectionID != 0 && snap.View.Status == tsclient.ViewLoading:
						return locales.SyncingChannels()
					case snap.ConnectPhase == tsclient.ConnectPhaseOpen:
						return locales.Resolving()
					case snap.ConnectPhase == tsclient.ConnectPhaseJoin:
						return locales.Authenticating()
					}
					return locales.Establishing()
				}).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})
			ui.Row().Style(s.Gap(10)).Children(func() {
				ui.Button(locales.ConnectionLogs()).OnClick(w.openConnectionLogs)
				ui.Button(locales.Cancel()).OnClick(w.disconnect)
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
				ui.Column().MaterialFunc(w.barGlass).Style(
					s.Width(s.Fill),
					s.Padding(20, 22),
					s.Gap(14),
					s.Radius(14),
					s.Background(colorElevatedBg),
					s.BorderWidth(1),
					s.BorderColor(colorHairline),
				).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
						ui.Text(locales.QuickConnect()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(16), s.FontWeight(s.Semibold))
						ui.Button(locales.ConnectServer()).
							Tooltip(locales.SetPassword()).
							OnClick(func() { w.openConnectDialog(nil) }).
							Style(s.NoShrink(true), s.FontSize(12.5))
					})

					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
						ui.TextInput(w.quickAddress).
							Placeholder(locales.AddressWithPort()).
							OnSubmit(w.submitQuickConnect).
							Label(locales.ServerAddress()).
							Style(s.Basis(200), s.Grow(1))

						ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Width(260), s.MaxWidth(s.Fill)).Children(func() {
							ui.TextInput(w.quickNickname).
								Placeholder(locales.Nickname()).
								OnSubmit(w.submitQuickConnect).
								Label(locales.Nickname()).
								Style(s.Grow(1), s.MinWidth(0))

							ui.PrimaryButton("").
								Label(locales.QuickConnect()).
								Tooltip(locales.ConnectEnter()).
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
										ui.Text(locales.Connect()).Style(s.FontSize(13), s.FontWeight(s.Medium), s.TextColor(s.Palette.AccentText))
										ui.Icon(iconArrowRight).Style(s.FontSize(14), s.TextColor(s.Palette.AccentText))
									})
								})
						})
					})
				})

				ui.Show(func() bool { return w.snapshot.Get().LastError != "" }, func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(12, 14), s.Gap(12), s.Radius(10), s.Background(colorDangerSurface)).Children(func() {
						ui.Text(func() string { return locales.ConnectionError(w.snapshot.Get().LastError) }).Selectable().Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.TextColor(s.Palette.Danger))
						ui.Show(func() bool { return len(w.snapshot.Get().ConnectLogs) > 0 }, func() { ui.Button(locales.ConnectionLogs()).OnClick(w.openConnectionLogs).Style(s.NoShrink(true)) })
					})
				})

				ui.Column().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(locales.SavedServers()).Style(s.FontSize(14), s.FontWeight(s.Semibold))
						ui.Show(func() bool { return len(w.profile.Get().Bookmarks) > 0 }, func() {
							ui.Text(func() string {
								return fmt.Sprintf("%d", len(w.profile.Get().Bookmarks))
							}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
						})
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
							ui.Text(locales.NoServers()).Style(s.FontSize(14), s.FontWeight(s.Medium))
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
		Label(locales.ConnectTo(name)).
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
			s.Focused(s.Background(colorElevatedHover), s.BorderColor(s.Palette.Accent.Alpha(0.45))),
			s.Pressed(s.Background(colorElevatedHover)),
		)

	card.ContextMenu(func(m *ui.Menu) {
		m.Item(locales.Connect()).OnClick(func() { w.connectBookmark(bm) })
		m.Item(locales.EditBookmarkMenu()).OnClick(func() {
			copyBM := bm
			w.openConnectDialog(&copyBM)
		})
		m.Separator()
		m.Item(locales.DeleteBookmarkMenu()).Danger().OnClick(func() {
			w.requestDeleteBookmark(bm)
		})
	})

	card.Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			w.renderBookmarkIcon(bm, 36)
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(name).Style(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true))
				if name != bm.Address {
					ui.Text(bm.Address).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
				}
			})
			ui.Icon(iconChevronRight).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		})

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			nick := bm.Nickname
			if nick == "" {
				nick = "TeamSpeakUser"
			}
			ui.Text(locales.NicknameLabel(nick)).Style(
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

		w.renderJumpToLatest(list.AtEnd, list.ScrollToEnd)
	})
}

func (w *Window) renderJumpToLatest(atEnd func() bool, scroll func()) {
	ui.Show(func() bool { return !atEnd() }, func() {
		ui.Button("").
			Label(locales.JumpToLatest()).
			MaterialFunc(w.buttonGlass).
			OnClick(scroll).
			Style(
				s.Position(s.Absolute),
				s.Bottom(12),
				s.When(w.showUpdateNotice, s.Bottom(60)),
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
					ui.Text(locales.Latest()).Style(s.FontSize(12))
				})
			})
	})
}

func (w *Window) chatHeading() string {
	switch w.workspaceMode() {
	case workspaceWelcome:
		return locales.Home()
	case workspaceConnecting:
		return locales.Connecting()
	}
	snap := w.snapshot.Get()
	if ch, ok := snap.View.Channel(snap.SelfChannelID); ok && ch.Name != "" {
		return "# " + ch.Name
	}
	return locales.CurrentChannel()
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
