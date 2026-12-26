package desktop

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

func (w *Window) renderSidebar() ui.Element {
	isHome := func() bool {
		snap := w.snapshot.Get()
		return snap.Status == ts.StatusDisconnected && !snap.Reconnecting
	}

	return ui.Column().Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Background(colorSidebarBg),
		s.When(w.glassEnabled, s.Background(s.Transparent)),
	).Children(func() {
		ui.Show(isHome, func() {
			w.renderBrandHeader()
			w.renderDisconnectedSidebarBody()
		}, func() {
			w.renderServerHeader()
			w.renderTreeBody()
		})

		w.renderUserDock()
	})
}

func wordmark(size float32) ui.Element {
	return ui.RichText(func() {
		ui.Text("MyGo").Style(s.FontWeight(s.Semibold))
		ui.Text("S").Style(s.TextColor(s.LightDark(s.Oklch(.66, .084, 231), s.Oklch(.76, .084, 231))))
		ui.Text("p").Style(s.TextColor(s.LightDark(s.Oklch(.69, .145, 12), s.Oklch(.76, .145, 12))))
		ui.Text("e").Style(s.TextColor(s.LightDark(s.Oklch(.65, .169, 144), s.Oklch(.81, .169, 144))))
		ui.Text("a").Style(s.TextColor(s.LightDark(s.Oklch(.67, .111, 88), s.Oklch(.91, .111, 88))))
		ui.Text("k").Style(s.TextColor(s.Oklch(.59, .078, 284)))
	}).Label(AppName).Style(s.FontSize(size), s.FontWeight(s.Bold), s.SingleLine(true))
}

func (w *Window) renderBrandHeader() {
	ui.Row().Style(
		s.Width(s.Fill),
		s.Height(TopBarHeight),
		s.NoShrink(true),
		s.Padding(0, 12, 0, 14),
		s.Align(s.Center),
		s.Gap(8),
	).Children(func() {
		wordmark(18).Style(s.Grow(1))
	})
}

func (w *Window) renderDisconnectedSidebarBody() {
	ui.Column().Style(
		s.Grow(1),
		s.Width(s.Fill),
		s.Padding(0, 10, 8, 10),
		s.Gap(12),
	).Children(func() {
		ui.SearchField(w.sidebarSearch).
			Placeholder(locales.SearchConnect()).
			OnSubmit(w.submitSidebarSearch).
			Label(locales.SearchBookmark()).
			Style(
				s.Width(s.Fill),
				s.NoShrink(true),
				s.Height(34),
				s.Radius(8),
				s.Background(colorElevatedBg),
				s.When(w.glassEnabled, s.Radius(17), s.Background(colorContentBg.Alpha(0.48))),
				s.BorderColor(colorHairline),
				s.FontSize(12.5),
			)

		ui.Column().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Gap(6)).Children(func() {
			var bookmarksCo *ui.CollapsibleParts
			ui.Row().Style(
				s.Width(s.Fill),
				s.NoShrink(true),
				s.Height(32),
				s.Padding(0, 6, 0, 8),
				s.Radius(8),
				s.Background(colorElevatedBg),
				s.When(w.glassEnabled, s.Background(s.Transparent)),
				s.Align(s.Center),
				s.Gap(4),
			).Children(func() {
				bookmarksCo = ui.CollapsibleBase(w.bookmarksExpanded)
				bookmarksCo.Trigger.
					Label(locales.Bookmarks()).
					Style(
						s.Grow(1),
						s.Height(28),
						s.Align(s.Center),
						s.Gap(7),
						s.Radius(6),
						s.Padding(0, 4),
					).
					Children(func() {
						ui.Icon(iconBookmark).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
						ui.Text(locales.Bookmarks()).Style(s.FontSize(12), s.FontWeight(s.Semibold))
						ui.Show(func() bool { return len(w.profile.Get().Bookmarks) > 0 }, func() {
							ui.Text(func() string {
								return fmt.Sprintf("%d", len(w.profile.Get().Bookmarks))
							}).Style(s.FontSize(11), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
						})
						ui.Spacer()
						ui.Icon(iconChevronDown).Style(
							s.FontSize(12),
							s.TextColor(s.Palette.TextMuted),
							s.NoShrink(true),
							chevronMotion,
							s.Rotate(func() float32 {
								if w.bookmarksExpanded.Get() {
									return 0
								}
								return -90
							}),
						)
					})

				ui.ButtonBase().
					Label(locales.AddBookmark()).
					Tooltip(locales.AddServerBookmark()).
					OnClick(func() { w.openConnectDialog(nil) }).
					Style(
						s.Width(22),
						s.Height(22),
						s.HitSlop(4),
						s.Radius(5),
						s.Align(s.Center),
						s.Justify(s.Center),
						s.NoShrink(true),
						s.Hover(s.Background(colorRowSelectFill)),
					).
					Children(func() {
						ui.Icon(iconPlus).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					})
			})

			bookmarksCo.Panel(func(panel ui.Element) {
				panel.Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill))
				ui.Show(func() bool { return len(w.filteredBookmarks()) == 0 }, func() {
					ui.Text(func() string {
						if strings.TrimSpace(w.sidebarSearch.Get()) != "" {
							return locales.NoMatchConnect()
						}
						return locales.NoBookmarks()
					}).Style(s.Padding(12, 10), s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
				}, func() {
					ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
						ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
							ui.For(w.filteredBookmarks, func(bm storage.Bookmark) string { return bm.ID }, func(bm storage.Bookmark) {
								w.renderSidebarBookmarkRow(bm)
							})
						})
					})
				})
			})
		})
	})
}

func (w *Window) renderSidebarBookmarkRow(bm storage.Bookmark) {
	name := bookmarkDisplayName(bm)
	row := ui.ButtonBase().
		Label(locales.ConnectTo(name)).
		Tooltip(bm.Address).
		OnClick(func() { w.connectBookmark(bm) }).
		Style(
			s.Width(s.Fill),
			s.Padding(6, 8),
			s.Radius(8),
			s.Align(s.Center),
			s.Gap(9),
			s.Hover(s.Background(colorRowSelectFill)),
			s.Focused(s.Background(colorRowSelectFill)),
			s.Pressed(s.Background(colorRowSelectFill)),
		)

	row.ContextMenu(func(m *ui.Menu) {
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

	row.Children(func() {
		w.renderBookmarkIcon(bm, 24)
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			ui.Text(name).Style(s.FontSize(13), s.FontWeight(s.Medium), s.SingleLine(true))
			if name != bm.Address {
				ui.Text(bm.Address).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
			}
		})
		ui.Icon(iconChevronRight).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
	})
}

func (w *Window) renderServerHeader() {
	title := func() string { return w.snapshot.Get().ServerTitle() }
	ui.Row().Style(
		s.Width(s.Fill), s.Height(TopBarHeight), s.NoShrink(true),
		s.Padding(0, 10), s.Align(s.Center), s.Gap(4),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline),
	).Children(func() {
		ui.ButtonBase().
			Label(title).
			AccessSelected(w.serverOpen).
			MaterialFunc(w.buttonGlass).
			Disabled(func() bool {
				snap := w.snapshot.Get()
				return snap.Status != ts.StatusConnected || snap.Reconnecting
			}).
			OnClick(func() {
				w.live.collapse()
				w.serverOpen.Set(true)
			}).
			ContextMenu(w.serverMenu).
			Style(
				s.Grow(1), s.MinWidth(0), s.Height(34), s.Padding(0, 8), s.Gap(8),
				s.Radius(8), s.When(w.glassEnabled, s.Radius(17)),
				s.Align(s.Center), controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
				s.Pressed(s.Background(colorRowSelectFill)),
				s.When(w.serverOpen, s.Background(colorActiveChannelFill), s.Hover(s.Background(colorActiveChannelFill))),
			).
			Children(func() {
				ui.DynamicOn(func() ts.IconID { return w.serverView.Get().Server.IconID }, func(id ts.IconID) {
					w.renderIcon(id, iconDefaultServer, locales.Server(), 20)
				})
				ui.Text(title).TooltipTruncated().Style(
					s.FontSize(13), s.FontWeight(s.Semibold), s.SingleLine(true), s.MinWidth(0), s.Grow(1),
				)
			})

		ui.ButtonBase().
			Label(locales.SwitchServer()).
			Tooltip(locales.SwitchServer()).
			MaterialFunc(w.buttonGlass).
			PopoverMenuButton(w.serverMenu, ui.PopoverMenuButtonOptions{
				Panel: s.Of(dropdownMotion, popoverSurface, s.Padding(5)),
			}).
			Style(
				s.Width(30), s.Height(30), s.NoShrink(true),
				s.Radius(7), s.When(w.glassEnabled, s.Radius(15)),
				s.Align(s.Center), s.Justify(s.Center), controlMotion,
				s.TextColor(s.Palette.TextMuted),
				s.Hover(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
				s.Pressed(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
			).
			Children(func() {
				ui.Icon(iconChevronsUpDown).Style(s.FontSize(14))
			})
	})
}

func (w *Window) serverMenu(m *ui.Menu) {
	m.MaxWidth(280)
	snap := w.snapshot.Peek()
	bookmarks := w.profile.Peek().Bookmarks
	curBM := w.findBookmark(bookmarks, snap.BookmarkID)
	connected := snap.Status == ts.StatusConnected
	connecting := snap.Status == ts.StatusConnecting || snap.Reconnecting
	hasTarget := snap.HasLastConnect || curBM != nil

	if len(bookmarks) > 0 {
		for i := range bookmarks {
			bm := bookmarks[i]
			active := snap.BookmarkID != "" && snap.BookmarkID == bm.ID
			m.Item(bookmarkDisplayName(bm)).
				ID("bm-" + bm.ID).
				Subtitle(bm.Address).
				Radio(active).
				OnClick(func() { w.connectBookmark(bm) })
		}
		m.Separator()
	}

	m.Item(locales.ConnectMenu()).OnClick(func() {
		w.openConnectDialog(nil)
	})
	if hasTarget && !connecting {
		m.Item(locales.Reconnect()).OnClick(func() {
			if bm := w.currentBookmark(); bm != nil {
				w.connectBookmark(*bm)
			} else {
				w.reconnect()
			}
		})
	}
	if connected || connecting {
		m.Item(locales.Disconnect()).Danger().OnClick(func() {
			w.disconnect()
		})
	}

	if curBM != nil {
		bmCopy := *curBM
		m.Separator()
		m.Item(locales.EditCurrent()).OnClick(func() {
			w.openConnectDialog(&bmCopy)
		})
		m.Item(locales.DeleteCurrent()).Danger().OnClick(func() {
			w.requestDeleteBookmark(bmCopy)
		})
	}
}

func (w *Window) renderTreeBody() {
	hasRoots := func() bool {
		return len(w.serverView.Get().Children(0)) > 0
	}

	ui.Show(hasRoots, func() {
		ui.Box().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Overflow(s.Clip)).Children(func() {
			tree := ui.TreeBase(
				w.channelRoots,
				func(item treeNodeKey) treeNodeKey { return item },
				w.treeChildren,
				func(item treeNodeKey, r ui.TreeRow) {
					switch item.kind {
					case treeNodeChannel:
						w.renderChannelRow(item.channelID, r)
					case treeNodeMember:
						w.renderMemberRow(item, r)
					}
				},
			).
				Expanded(w.treeExpanded).
				RowLabel(func(item treeNodeKey) string {
					view := w.snapshot.Peek().View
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
				}).
				OnActivate(func(item treeNodeKey) {
					if item.kind != treeNodeChannel {
						return
					}
					snap := w.snapshot.Peek()
					if item.channelID == snap.SelfChannelID {
						w.serverOpen.Set(false)
					} else if ch, ok := snap.View.Channel(item.channelID); ok {
						w.requestJoinChannel(ch)
					}
				}).
				Style(s.Height(s.Fill), s.Width(s.Fill), s.Padding(8, 12), s.Gap(treeRowGap))
			w.bindMemberDrag(tree)
			tree.SelectionColor(s.Transparent).
				Label(locales.Channels())
		})
	}, func() {
		ui.Column().Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(24),
			s.Gap(8),
		).Children(func() {
			ui.Show(func() bool { return w.snapshot.Get().Status == ts.StatusConnected }, func() {
				ui.Text(locales.NoChannels()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
	})
}

const (
	treeRowGap      = 4
	treeRowBorder   = 1
	memberRowHeight = 38
)

func treeContentRow(r ui.TreeRow) ui.Element {
	indent := float32(r.Depth()) * 10
	r.Element().HitTest(func(x, _ float32, bounds ui.Rect) bool { return x >= bounds.X+indent })
	return ui.Row().Style(
		s.MarginLeft(indent), s.Grow(1), s.MinWidth(0),
		s.Align(s.Center),
		s.BorderWidth(treeRowBorder), s.BorderColor(s.Transparent),
	)
}

func (w *Window) renderChannelRow(channelID ts.ChannelID, r ui.TreeRow) {
	isCurrent := func() bool {
		return w.snapshot.Get().SelfChannelID == channelID
	}
	channel := ui.NewMemoFunc(func() ts.Channel {
		ch, _ := w.serverView.Get().Channel(channelID)
		return ch
	}, nil)
	memberCount := ui.NewMemo(func() int { return len(w.serverView.Get().ClientsIn(channelID)) })

	r.Element().OnClick(func() {
		if w.snapshot.Peek().SelfChannelID == channelID {
			w.serverOpen.Set(false)
		}
	})
	row := treeContentRow(r).Style(
		s.Height(32), s.Padding(0, 4, 0, 9), s.Radius(8), s.Gap(9),
		s.Background(s.Palette.SurfaceHover),
		s.When(w.glassEnabled, s.Background(colorRowSelectFill), s.Radius(16)),
		s.When(func() bool { return isCurrent() && !w.serverOpen.Get() }, s.Background(colorActiveChannelFill)),
		s.When(func() bool { return isCurrent() && w.serverOpen.Get() }, s.TextColor(s.Palette.Accent)),
		s.When(r.Selected, s.BorderColor(s.Palette.BorderStrong)),
		s.Hover(s.Background(s.Palette.SurfacePressed)),
	)

	w.bindChannelDrop(row, channel.Peek)
	row.Children(func() {
		ui.DynamicOn(func() ts.IconID { return channel.Get().IconID }, func(id ts.IconID) { w.renderIcon(id, iconDefaultChannel, locales.Channel(), 20) })

		ui.Text(func() string { return channel.Get().Name }).
			TooltipTruncated().
			Style(
				s.FontSize(13),
				s.SingleLine(true),
				s.Grow(1),
				s.MinWidth(0),
				s.FontWeight(s.Semibold),
			)

		ui.Show(func() bool { return channel.Get().HasPassword }, func() {
			ui.Icon(iconLock).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		})

		ui.Show(func() bool { return memberCount.Get() > 0 }, func() {
			ui.Text(func() string { return fmt.Sprintf("%d", memberCount.Get()) }).Style(
				s.FontSize(11),
				s.FontFeatures("tnum"),
				s.TextColor(s.Palette.TextMuted),
				s.NoShrink(true),
			)
		})
		if r.HasChildren() {
			r.Arrow().Style(s.Width(24), s.Height(30), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
				ui.Icon(iconChevronRight).Style(s.FontSize(15), chevronMotion, s.Rotate(func() float32 {
					if r.Expanded() {
						return 90
					}
					return 0
				}))
			})
		}
	})

	row.ContextMenu(func(m *ui.Menu) {
		snap := w.snapshot.Peek()
		ch, ok := snap.View.Channel(channelID)
		if !ok {
			return
		}
		m.Item(locales.JoinChannel()).
			Disabled(ch.ID == snap.SelfChannelID || snap.Status != ts.StatusConnected).
			OnClick(func() { w.requestJoinChannel(ch) })
	})
}

var memberRowStyle = s.Of(
	s.Height(memberRowHeight), s.Padding(0, 9, 0, 5), s.Radius(memberRowHeight/2),
	s.Gap(7), s.Align(s.Center), s.BorderWidth(treeRowBorder), s.BorderColor(s.Transparent),
)

func (w *Window) renderMemberRow(item treeNodeKey, r ui.TreeRow) {
	r.Element().Group()
	ui.Row().Style(
		s.Grow(1), s.MinWidth(0), s.Overflow(s.Clip),
		s.When(func() bool { return r.Selected() && w.memberDrag.Get() != nil }, s.Opacity(0.42)),
	).Children(func() {
		row := treeContentRow(r).Style(
			memberRowStyle,
			s.GroupHover(s.Background(colorRowHoverSoft)),
			s.GroupPressed(s.Background(s.LightDark(s.Palette.Text.Alpha(0.10), s.Palette.Text.Alpha(0.13)))),
			s.When(r.Selected, s.GroupHover(), s.Background(colorRowSelectFill), s.BorderColor(s.Palette.Accent.Alpha(0.45))),
		)
		w.memberMenu(row, item.clientID)
		row.Children(func() {
			w.memberDragSource(row, item)
			w.renderMemberContent(item.clientID)
		})
	})
}

func (w *Window) renderMemberContent(clientID ts.ClientID) {
	isSelf := func() bool {
		return w.snapshot.Get().SelfID == clientID
	}
	isSpeaking := func() bool {
		return w.snapshot.Get().Speaking[clientID]
	}
	member := ui.NewMemoFunc(func() ts.ClientEntry {
		m, _ := w.serverView.Get().Client(clientID)
		return m
	}, nil)
	isAway := func() bool {
		away := member.Get().IsAway
		return away != nil && *away
	}
	awayMsg := func() string {
		if msg := member.Get().AwayMessage; msg != nil {
			return strings.TrimSpace(*msg)
		}
		return ""
	}
	nickname := func() string { return member.Get().Nickname }

	ui.Box().Style(
		s.Width(32), s.Height(32), s.Margin(-2), s.Radius(16), s.NoShrink(true),
		s.Align(s.Center), s.Justify(s.Center), s.When(isSpeaking, s.Background(colorOnlineGreen)),
	).Children(func() {
		w.renderAvatar(28, func() avatarSource { return memberAvatar(member.Get()) })
	})

	ui.Text(nickname).
		TooltipTruncated().
		Style(
			s.FontSize(13),
			s.SingleLine(true),
			s.Grow(1),
			s.MinWidth(s.Percent(25)),
			s.Dynamic(func() s.Attr {
				if isSelf() {
					return s.Of(s.TextColor(s.Palette.Accent), s.FontWeight(s.Medium))
				}
				if isAway() {
					return s.TextColor(s.Palette.TextMuted)
				}
				return s.Attr{}
			}),
		)

	ui.Show(isAway, func() {
		ui.Show(func() bool { return awayMsg() != "" }, func() {
			ui.Text(func() string { return "[" + awayMsg() + "]" }).
				Tooltip(func() string { return locales.AwayReason(awayMsg()) }).
				Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
					s.MaxWidth(110),
				)
		})
		ui.Icon(iconAFK).
			Tooltip(func() string {
				if msg := awayMsg(); msg != "" {
					return locales.AwayReason(msg)
				}
				return locales.AwayAFK()
			}).
			Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
	})

	ui.Show(func() bool { v := member.Get().IsInputMuted; return v != nil && *v }, func() {
		ui.Icon(iconMicOff).Tooltip(locales.MicMuted()).Style(s.FontSize(14), s.TextColor(colorMutedIcon), s.NoShrink(true))
	})
	mutedLabel := ui.NewMemo(func() string {
		m := member.Get()
		if m.UID != nil && w.memberVolumes.Get()[string(*m.UID)].Muted {
			return locales.LocallyMuted()
		}
		if m.IsOutputMuted != nil && *m.IsOutputMuted {
			return locales.Muted()
		}
		return ""
	})
	ui.Show(func() bool { return mutedLabel.Get() != "" }, func() {
		ui.Icon(iconHeadphonesOff).Tooltip(mutedLabel.Get).Style(s.FontSize(14), s.TextColor(colorMutedIcon), s.NoShrink(true))
	})
	w.renderLiveBadge(clientID)
	icons := ui.NewMemoFunc(func() []memberIcon { return memberIcons(w.serverView.Get(), member.Get()) }, slices.Equal[[]memberIcon])
	ui.DynamicOn(func() string { return memberBadges(member.Get()) }, func(value string) {
		w.renderMemberIcons(icons, displayedBadgeIDs(value))
	})
}

func (w *Window) channelRoots() []treeNodeKey {
	channels := w.serverView.Get().Children(0)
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
	view := w.serverView.Get()
	clients := view.ClientsIn(item.channelID)
	subChannels := view.Children(item.channelID)
	if len(clients) == 0 && len(subChannels) == 0 {
		return nil
	}

	out := make([]treeNodeKey, 0, len(clients)+len(subChannels))
	for _, m := range clients {
		key := treeNodeKey{kind: treeNodeMember, channelID: item.channelID, clientID: m.ID}
		if m.Type == ts.ClientTypeVoice && m.UID != nil {
			key.uid = *m.UID
		}
		out = append(out, key)
	}
	for _, sub := range subChannels {
		out = append(out, treeNodeKey{kind: treeNodeChannel, channelID: sub.ID})
	}
	return out
}

type memberIcon struct {
	id   ts.IconID
	name string
}

func memberIcons(view tsclient.ServerView, member ts.ClientEntry) []memberIcon {
	var icons []memberIcon
	if member.IconID != nil && *member.IconID != 0 {
		icons = append(icons, memberIcon{*member.IconID, locales.UserIcon()})
	}
	var groups []ts.ServerGroup
	for _, id := range member.ServerGroups {
		if g, ok := view.ServerGroup(id); ok && g.IconID != 0 {
			groups = append(groups, g)
		}
	}
	slices.SortStableFunc(groups, func(a, b ts.ServerGroup) int { return cmp.Compare(a.SortID, b.SortID) })
	for _, g := range groups {
		icons = append(icons, memberIcon{g.IconID, locales.ServerGroup(g.Name)})
	}
	if id := member.ChannelGroupID; id != nil {
		if g, ok := view.ChannelGroup(*id); ok && g.IconID != 0 {
			icons = append(icons, memberIcon{g.IconID, locales.ChannelGroup(g.Name)})
		}
	}
	return icons
}

// TeamSpeak reserves these IDs for icons bundled with the client.
var builtInGroups = map[ts.IconID]string{100: "C", 200: "O", 300: "S", 400: "@", 500: "S", 600: "V"}

func (w *Window) renderMemberIcon(group memberIcon) {
	letter, ok := builtInGroups[group.id]
	if !ok {
		w.renderIcon(group.id, iconGroup, group.name, 16)
		return
	}
	ui.Box().Tooltip(group.name).Style(s.Width(16), s.Height(16), s.NoShrink(true)).Children(func() {
		ui.Icon(iconDefaultAvatar).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted))
		ui.Text(letter).Style(s.Position(s.Absolute), s.Right(-1), s.Bottom(-2), s.FontSize(10), s.FontWeight(s.Bold), s.TextColor(colorMutedIcon))
	})
}

func memberBadges(m ts.ClientEntry) string {
	if m.SignedBadges != nil && *m.SignedBadges != "" {
		return *m.SignedBadges
	}
	if m.Badges != nil {
		return *m.Badges
	}
	return ""
}

func displayedBadgeIDs(value string) []string {
	var ids []string
	for token := range strings.SplitSeq(strings.ToLower(value), ":") {
		name, list, ok := strings.Cut(strings.TrimSpace(token), "=")
		if !ok {
			list = name
		} else if name != "badges" {
			continue
		}
		for v := range strings.SplitSeq(list, ",") {
			if id := strings.TrimSpace(v); id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (w *Window) renderMemberIcons(icons *ui.Memo[[]memberIcon], ids []string) {
	var catalog *ui.Signal[map[string]myteamspeak.Badge]
	if len(ids) > 0 {
		catalog = w.badgeCatalog()
	}
	ui.Dynamic(func() {
		groups := icons.Get()
		var badges []myteamspeak.Badge
		for _, id := range ids {
			if badge, ok := catalog.Get()[id]; ok {
				badges = append(badges, badge)
			}
		}
		if len(groups)+len(badges) == 0 {
			return
		}
		ui.Row().Style(s.Gap(4), s.Height(22), s.Padding(3, 5), s.Radius(6), s.MinWidth(26), s.MaxWidth(s.Percent(55)), s.Overflow(s.Clip), s.Align(s.Center), s.Background(s.Palette.SurfaceHover)).Children(func() {
			for _, icon := range groups {
				w.renderMemberIcon(icon)
			}
			if len(groups) > 0 && len(badges) > 0 {
				ui.Box().Style(s.Width(1), s.Height(12), s.Background(s.Palette.TextMuted.Alpha(.4)), s.NoShrink(true))
			}
			for _, badge := range badges {
				netimage.Image(badge.URL, badgeImageOptions).Tooltip(badge.Name).Style(s.Width(16), s.Height(16), s.NoShrink(true))
			}
		})
	})
}
