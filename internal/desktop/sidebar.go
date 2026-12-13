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

	"teamspeak-client/internal/myteamspeak"
	"teamspeak-client/internal/storage"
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
	).Children(func() {
		ui.Show(isHome, func() {
			w.renderBrandHeader()
			w.renderDisconnectedSidebarBody()
		}, func() {
			w.renderServerSwitcherHeader()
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

		ui.ButtonBase().
			Label("新建连接").
			Tooltip("连接服务器 / 添加书签").
			OnClick(func() { w.openConnectDialog(nil) }).
			Style(
				s.Width(28),
				s.Height(28),
				s.Radius(7),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.NoShrink(true),
				s.Hover(s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(iconPlus).Style(s.FontSize(15), s.TextColor(s.Palette.TextMuted))
			})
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
			Placeholder("搜索/连接").
			OnSubmit(w.submitSidebarSearch).
			Label("搜索书签或连接服务器").
			Style(
				s.Width(s.Fill),
				s.NoShrink(true),
				s.Height(34),
				s.Radius(8),
				s.Background(colorElevatedBg),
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
				s.Align(s.Center),
				s.Gap(4),
			).Children(func() {
				bookmarksCo = ui.CollapsibleBase(w.bookmarksExpanded)
				bookmarksCo.Trigger.
					Label("书签").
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
						ui.Text("书签").Style(s.FontSize(12), s.FontWeight(s.Semibold))
						ui.Show(func() bool { return len(w.profile.Get().Bookmarks) > 0 }, func() {
							ui.Badge(func() string {
								return fmt.Sprintf("%d", len(w.profile.Get().Bookmarks))
							}).Style(s.FontSize(10.5), s.FontFeatures("tnum"))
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
					Label("添加书签").
					Tooltip("添加服务器书签").
					OnClick(func() { w.openConnectDialog(nil) }).
					Style(
						s.Width(22),
						s.Height(22),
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
					ui.Column().Style(
						s.Width(s.Fill),
						s.Padding(12, 10),
						s.Gap(4),
					).Children(func() {
						ui.Text(func() string {
							if strings.TrimSpace(w.sidebarSearch.Get()) != "" {
								return "未找到匹配的书签，按 Enter 可直接连接该地址"
							}
							return "暂无书签，点击 + 添加常用服务器"
						}).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
					})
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
		Label("连接 "+name).
		Tooltip(bm.Address).
		OnClick(func() { w.connectBookmark(bm) }).
		Style(
			s.Width(s.Fill),
			s.Padding(6, 8),
			s.Radius(8),
			s.Align(s.Center),
			s.Gap(9),
			s.Hover(s.Background(colorRowSelectFill)),
			s.Pressed(s.Background(colorRowSelectFill)),
		)

	row.ContextMenu(func(m *ui.Menu) {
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

	row.Children(func() {
		w.renderBookmarkIcon(bm, 24)
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			ui.Text(name).Style(s.FontSize(13), s.FontWeight(s.Medium), s.SingleLine(true))
			if name != bm.Address {
				ui.Text(bm.Address).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
			}
		})
	})
}

func (w *Window) renderServerSwitcherHeader() {
	serverTitle := func() string {
		if title := w.snapshot.Get().ServerTitle(); title != "" {
			return title
		}
		return "未连接服务器"
	}

	ui.Row().Style(
		s.Width(s.Fill),
		s.Height(TopBarHeight),
		s.NoShrink(true),
		s.Padding(0, 10),
		s.Align(s.Center),
		s.BorderWidth(0, 0, 1, 0),
		s.BorderColor(colorHairline),
	).Children(func() {
		switcher := ui.ButtonBase().
			Label("切换服务器").
			Tooltip(serverTitle).
			Style(
				s.Width(s.Fill),
				s.Height(34),
				s.Padding(0, 8),
				s.Radius(7),
				s.Align(s.Center),
				s.Gap(8),
				s.Hover(s.Background(colorRowSelectFill)),
				s.Pressed(s.Background(colorRowSelectFill)),
			)

		switcher.Children(func() {
			ui.DynamicOn(func() ts.IconID { return w.serverView.Get().Server.IconID }, func(id ts.IconID) { w.renderIcon(id, iconDefaultServer, "服务器", 19) })
			ui.Text(serverTitle).
				TooltipTruncated().
				Style(
					s.FontSize(13),
					s.FontWeight(s.Semibold),
					s.SingleLine(true),
					s.Grow(1),
				)

			ui.Icon(iconChevronsUpDown).Style(
				s.FontSize(13),
				s.TextColor(s.Palette.TextMuted),
				s.NoShrink(true),
			)
		})

		switcher.PopoverMenuButton(func(m *ui.Menu) {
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

			m.Item("连接服务器…").OnClick(func() {
				w.openConnectDialog(nil)
			})
			if hasTarget && !connecting {
				m.Item("重新连接").OnClick(func() {
					if bm := w.currentBookmark(); bm != nil {
						w.connectBookmark(*bm)
					} else {
						w.reconnect()
					}
				})
			}
			if connected || connecting {
				m.Item("断开连接").Danger().OnClick(func() {
					w.disconnect()
				})
			}

			if curBM != nil {
				bmCopy := *curBM
				m.Separator()
				m.Item("编辑当前书签…").OnClick(func() {
					w.openConnectDialog(&bmCopy)
				})
				m.Item("删除当前书签…").Danger().OnClick(func() {
					w.requestDeleteBookmark(bmCopy)
				})
			}
		})
	})
}

func (w *Window) renderTreeBody() {
	hasRoots := func() bool {
		return len(w.serverView.Get().Children(0)) > 0
	}

	ui.Show(hasRoots, func() {
		ui.Box().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Overflow(s.Clip)).Children(func() {
			ui.TreeBase(
				w.channelRoots,
				func(item treeNodeKey) treeNodeKey { return item },
				w.treeChildren,
				func(item treeNodeKey, r ui.TreeRow) {
					switch item.kind {
					case treeNodeChannel:
						w.renderChannelRow(item.channelID, r)
					case treeNodeMember:
						w.renderMemberRow(item.clientID, r)
					}
				},
			).
				Select(w.selectedTreeKey).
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
					if ch, ok := w.snapshot.Peek().View.Channel(item.channelID); ok {
						w.requestJoinChannel(ch)
					}
				}).
				SelectionColor(s.Transparent).
				Label("频道列表").
				Style(s.Height(s.Fill), s.Width(s.Fill), s.Padding(8, 12), s.Gap(4))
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
				ui.Text("暂无频道").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
	})
}

func treeContentRow(r ui.TreeRow) ui.Element {
	return ui.Row().Style(
		s.MarginLeft(float32(r.Depth())*10), s.Grow(1), s.MinWidth(0),
		s.Align(s.Center),
		s.BorderWidth(1), s.BorderColor(s.Transparent),
		s.When(r.Selected, s.BorderColor(s.LightDark(s.Hex("#899bb6"), s.Hex("#7186a5")))),
	)
}

func (w *Window) renderChannelRow(channelID ts.ChannelID, r ui.TreeRow) {
	isCurrent := func() bool {
		return w.snapshot.Get().SelfChannelID == channelID
	}
	channelName := func() string {
		if ch, ok := w.serverView.Get().Channel(channelID); ok {
			return ch.Name
		}
		return ""
	}
	memberCount := ui.NewMemo(func() int { return len(w.serverView.Get().ClientsIn(channelID)) })

	row := treeContentRow(r).Style(
		s.Height(32), s.Padding(0, 4, 0, 9), s.Radius(8), s.Gap(9),
		s.Background(s.LightDark(s.Hex("#e6ebf3"), s.Hex("#1c2538"))),
		s.When(isCurrent, s.Background(colorActiveChannelFill)),
		s.Hover(s.Background(s.LightDark(s.Hex("#dce4ef"), s.Hex("#243047")))),
	)

	row.Children(func() {
		ui.DynamicOn(func() ts.IconID { ch, _ := w.serverView.Get().Channel(channelID); return ch.IconID }, func(id ts.IconID) { w.renderIcon(id, iconDefaultChannel, "频道", 20) })

		ui.Text(channelName).
			TooltipTruncated().
			Style(
				s.FontSize(13),
				s.SingleLine(true),
				s.Grow(1),
				s.MinWidth(0),
				s.FontWeight(s.Semibold),
			)

		ui.Show(func() bool {
			ch, ok := w.serverView.Get().Channel(channelID)
			return ok && ch.HasPassword
		}, func() {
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
		m.Item("加入频道").
			Disabled(ch.ID == snap.SelfChannelID || snap.Status != ts.StatusConnected).
			OnClick(func() { w.requestJoinChannel(ch) })
	})
}

func (w *Window) renderMemberRow(clientID ts.ClientID, r ui.TreeRow) {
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

	row := treeContentRow(r).Style(
		s.Height(38), s.Padding(0, 9, 0, 5), s.Radius(19), s.Gap(7),
		s.Hover(s.Background(colorRowHoverSoft)),
	)
	w.memberMenu(row, clientID)
	row.Children(func() {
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
					Tooltip(func() string { return "离开：" + awayMsg() }).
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
						return "离开：" + msg
					}
					return "离开 (AFK)"
				}).
				Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
		})

		ui.Show(func() bool { v := member.Get().IsInputMuted; return v != nil && *v }, func() {
			ui.Icon(iconMicOff).Tooltip("已闭麦").Style(s.FontSize(14), s.TextColor(colorMutedIcon), s.NoShrink(true))
		})
		mutedLabel := ui.NewMemo(func() string {
			m := member.Get()
			if m.UID != nil && w.memberVolumes.Get()[string(*m.UID)].Muted {
				return "已在本机静音"
			}
			if m.IsOutputMuted != nil && *m.IsOutputMuted {
				return "已静音"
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
		out = append(out, treeNodeKey{kind: treeNodeMember, channelID: item.channelID, clientID: m.ID})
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
		icons = append(icons, memberIcon{*member.IconID, "用户图标"})
	}
	var groups []ts.ServerGroup
	for _, id := range member.ServerGroups {
		if g, ok := view.ServerGroup(id); ok && g.IconID != 0 {
			groups = append(groups, g)
		}
	}
	slices.SortStableFunc(groups, func(a, b ts.ServerGroup) int { return cmp.Compare(a.SortID, b.SortID) })
	for _, g := range groups {
		icons = append(icons, memberIcon{g.IconID, "服务器组：" + g.Name})
	}
	if id := member.ChannelGroupID; id != nil {
		if g, ok := view.ChannelGroup(*id); ok && g.IconID != 0 {
			icons = append(icons, memberIcon{g.IconID, "频道组：" + g.Name})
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
		ui.Row().Style(s.Gap(4), s.Height(22), s.Padding(3, 5), s.Radius(6), s.MinWidth(26), s.MaxWidth(s.Percent(55)), s.Overflow(s.Clip), s.Align(s.Center), s.Background(s.LightDark(s.Hex("#dfe5ef"), s.Hex("#202839")))).Children(func() {
			for _, icon := range groups {
				w.renderMemberIcon(icon)
			}
			if len(groups) > 0 && len(badges) > 0 {
				ui.Box().Style(s.Width(1), s.Height(12), s.Background(s.Palette.TextMuted.Alpha(.4)), s.NoShrink(true))
			}
			for _, badge := range badges {
				netimage.Image(badge.URL).Tooltip(badge.Name).Style(s.Width(16), s.Height(16), s.NoShrink(true))
			}
		})
	})
}
