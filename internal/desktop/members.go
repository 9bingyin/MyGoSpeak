package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type memberPrompt struct {
	target teamspeak.MemberTarget
	name   string
	action teamspeak.MemberAction
}

func memberLevelKey(serverUID, uid string) uint64 {
	if serverUID == "" || uid == "" {
		return 0
	}
	digest := sha256.Sum256([]byte(serverUID + "\x00" + uid))
	return binary.BigEndian.Uint64(digest[:8])
}

func (w *Window) watchMemberGains() {
	server := ui.NewMemo(func() string { return w.snapshot.Get().ServerUID })
	connection := ui.NewMemo(func() [2]uint64 {
		snap := w.snapshot.Get()
		return [2]uint64{snap.SessionGen, snap.ConnectionID}
	})
	members := ui.NewMemoFunc(func() map[ts.ClientID]string {
		byID := make(map[ts.ClientID]string)
		for _, member := range w.serverView.Get().Clients() {
			if member.UID != nil && *member.UID != "" {
				byID[member.ID] = string(*member.UID)
			}
		}
		return byID
	}, maps.Equal)
	type speaker struct {
		uid      string
		levelKey uint64
	}
	speakers := ui.NewMemoFunc(func() map[ts.ClientID]speaker {
		byID, serverUID := members.Get(), server.Get()
		result := make(map[ts.ClientID]speaker, len(byID))
		for id, uid := range byID {
			result[id] = speaker{uid, memberLevelKey(serverUID, uid)}
		}
		return result
	}, maps.Equal)
	ui.Effect(func() {
		volumes, conn := w.memberVolumes.Get(), connection.Get()
		if w.audio.service == nil {
			return
		}
		byID := speakers.Get()
		gains := make(map[ts.ClientID]audioengine.SpeakerGain, len(byID))
		for id, speaker := range byID {
			v := volumes[speaker.uid]
			gain := audioengine.SpeakerGain{LevelKey: speaker.levelKey}
			if !v.Muted {
				gain.Volume = linearGain(min(v.DB, storage.MaxGainDB))
			}
			gains[id] = gain
		}
		w.audio.service.SetMemberGains(conn[0], conn[1], gains)
	})
}

func memberItem(m *ui.MenuParts, icon *ui.SVG, label string, click func(), danger, more bool) ui.Element {
	color := s.Palette.Text
	if danger {
		color = s.Palette.Danger
	}
	item := m.Item().Label(label).OnClick(click).Style(s.Width(s.Fill), s.Height(32), s.Direction(s.Horizontal), s.Align(s.Center), s.Padding(0, 10), s.Gap(10), s.Radius(6), s.Focused(s.Background(colorElevatedHover)), s.Hover(s.Background(colorElevatedHover)))
	item.Children(func() {
		ui.Icon(icon).Style(s.FontSize(16), s.TextColor(color))
		ui.Text(label).Style(s.FontSize(13), s.FontWeight(s.Medium), s.TextColor(color), s.Grow(1))
		if more {
			ui.Icon(iconChevronRight).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted))
		}
	})
	return item
}

func (w *Window) memberMenu(row ui.Element, id ts.ClientID) {
	open := ui.NewSignal(false)
	menu := ui.ContextMenuBase(row, open)
	menu.Popup(func(panel ui.Element) {
		snap := w.snapshot.Peek()
		member, ok := snap.View.Client(id)
		if !ok || member.UID == nil || *member.UID == "" {
			return
		}
		target := teamspeak.MemberTarget{Generation: snap.SessionGen, Session: snap.ConnectionID, ID: id, UID: *member.UID}
		self := id == snap.SelfID
		page := ui.NewSignal("")
		panel.MaterialFunc(w.panelGlass).Style(dropdownMotion, popoverSurface, s.Padding(5))
		ui.Watch(func() bool {
			cur := w.snapshot.Get()
			entry, ok := w.serverView.Get().Client(id)
			return cur.SessionGen != target.Generation || cur.ConnectionID != target.Session || !ok || entry.UID == nil || *entry.UID != target.UID
		}, func(stale, _ bool) {
			if stale {
				open.Set(false)
			}
		})
		ui.DynamicOn(page.Get, func(current string) {
			width := float32(196)
			if current == "connection" {
				width = 272
			}
			ui.Column().Style(s.Width(width), s.Gap(2)).Children(func() {
				if current != "" {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
						memberItem(menu, iconChevronLeft, locales.Back(), func() { page.Set("") }, false, false).KeepOpen().Style(s.Grow(1), s.Width(s.Auto))
						if current == "connection" {
							menu.Item().Label(locales.CloseConnectionInfo()).OnClick(func() { open.Set(false) }).Style(s.Padding(8), s.Radius(6), s.Hover(s.Background(colorElevatedHover))).Children(func() { ui.Icon(iconClose).Style(s.FontSize(14)) })
						}
					})
					if current == "volume" {
						w.renderMemberVolume(menu, string(target.UID))
					} else {
						w.renderMemberConnection(target)
					}
					return
				}
				ui.Row().Style(s.Width(s.Fill), s.Padding(4, 10), s.Gap(9), s.Align(s.Center)).Children(func() {
					w.renderAvatar(22, func() avatarSource { return memberAvatar(member) })
					ui.Text(member.Nickname).TooltipTruncated().Style(s.SingleLine(true), s.Grow(1), s.MinWidth(0), s.TextColor(s.Palette.TextMuted), s.FontSize(13))
				})
				action := func(icon *ui.SVG, kind teamspeak.MemberAction) {
					memberItem(menu, icon, memberActionLabel(kind), func() {
						w.closeDialogs()
						w.memberPrompt.Set(&memberPrompt{target, member.Nickname, kind})
					}, kind != teamspeak.Poke, false)
				}
				if !self {
					action(iconPoke, teamspeak.Poke)
					memberItem(menu, iconVolume, locales.ChangeVolume(), func() { page.Set("volume") }, false, true).KeepOpen().Disabled(w.audio.service == nil)
				}
				memberItem(menu, iconActivity, locales.ConnectionInfo(), func() { page.Set("connection") }, false, true).KeepOpen()
				if !self {
					ui.Divider().Style(s.Margin(4, 8))
					action(iconKick, teamspeak.KickChannel)
					action(iconKick, teamspeak.KickServer)
					action(iconBan, teamspeak.BanServer)
				}
			})
		})
	})
}

func (w *Window) renderMemberVolume(menu *ui.MenuParts, uid string) {
	v := w.memberVolumes.Peek()[uid]
	db := ui.NewSignal(max(float64(muteDB), min(v.DB, storage.MaxGainDB)))
	muted := ui.NewSignal(v.Muted || db.Peek() == muteDB)
	save := func() {
		volumes := maps.Clone(w.memberVolumes.Peek())
		if volumes == nil {
			volumes = make(map[string]storage.MemberVolume)
		}
		next := storage.MemberVolume{DB: db.Peek(), Muted: muted.Peek()}
		if next == (storage.MemberVolume{}) {
			delete(volumes, uid)
		} else {
			volumes[uid] = next
		}
		w.memberVolumes.Set(volumes)
	}
	ui.Column().Style(s.Width(s.Fill), s.Padding(4, 10, 8, 10), s.Gap(7)).Children(func() {
		held := ui.NewSignal(false)
		ui.Row().Style(s.Width(s.Fill), s.Height(21), s.Align(s.Center)).Children(func() {
			ui.Text(locales.ChangeVolume()).Style(s.When(held, s.Opacity(0)), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.Spacer()
			ui.Show(func() bool { return !held.Get() }, func() {
				ui.Text(func() string { return gainLabel(db.Get()) }).Style(s.FontSize(12), s.FontFeatures("tnum"))
			})
		})
		slider := ui.StepSlider(db, muteDB, storage.MaxGainDB, 1).Label(locales.MemberVolume()).Style(s.Width(s.Fill)).OnPress(held.Set).OnChange(func() { muted.Set(db.Peek() == muteDB); save() })
		size := slider.Size()
		ui.Show(held, func() {
			ui.Text(func() string { return gainLabel(db.Get()) }).Style(s.Position(s.Absolute), s.Top(3), s.Left(func() float32 {
				width := size.Get().Width
				pos := 10 + (width-20)*float32((db.Get()-muteDB)/(storage.MaxGainDB-muteDB))
				return 10 + max(0, min(width-62, pos-31))
			}), s.Width(62), s.Padding(3, 7), s.FontSize(12), s.FontFeatures("tnum"), s.Background(colorElevatedHover), s.Radius(5))
		})
	})
	ui.DynamicOn(muted.Get, func(on bool) {
		memberItem(menu, iconHeadphonesOff, ternaryString(on, locales.Unmute(), locales.Mute()), func() {
			if on && db.Peek() == muteDB {
				db.Set(0)
			}
			muted.Set(!on)
			save()
		}, false, false).KeepOpen()
	})
	memberItem(menu, iconReset, locales.Reset(), func() { db.Set(0); muted.Set(false); save() }, true, false).KeepOpen()
}

func memberActionLabel(action teamspeak.MemberAction) string {
	switch action {
	case teamspeak.Poke:
		return locales.Poke()
	case teamspeak.KickChannel:
		return locales.KickChannel()
	case teamspeak.KickServer:
		return locales.KickServer()
	case teamspeak.BanServer:
		return locales.BanServer()
	}
	return ""
}

func (w *Window) renderMemberPrompt() {
	ui.DialogFor(w.memberPrompt, func(p *memberPrompt, panel ui.Element) {
		title := memberActionLabel(p.action)
		panel.Label(title).MaterialFunc(w.panelGlass).Style(s.Width(356), s.Padding(20), s.Gap(14))
		ui.Text(title+" · "+p.name).Style(s.FontSize(16), s.FontWeight(s.Semibold), s.SingleLine(true))
		text := ui.NewSignal("")
		banTime := ui.NewSignal("1h")
		submit := func() {
			duration, err := time.ParseDuration(banTime.Peek())
			if err != nil {
				return
			}
			message := strings.TrimSpace(text.Peek())
			w.memberPrompt.Set(nil)
			ctx := w.mediaCtx
			go func() {
				w.notifyError(locales.ActionFailed(title), w.service.ActOnMember(ctx, p.target, p.action, message, duration))
			}()
		}
		input := ui.TextInput(text)
		input.AutoFocus().Style(s.Width(s.Fill))
		if p.action == teamspeak.Poke {
			input.Placeholder(locales.MessageOptional()).OnSubmit(submit)
		} else {
			input.Placeholder(locales.ReasonOptional())
		}
		if p.action == teamspeak.BanServer {
			names := map[string]func() string{"10m": locales.TenMinutes, "1h": locales.OneHour, "24h": locales.OneDay, "168h": locales.OneWeek, "0": locales.Permanent}
			ui.SelectNamed(banTime, []string{"10m", "1h", "24h", "168h", "0"}, func(value string) string {
				return names[value]()
			}).Label(locales.BanDuration()).Style(s.Width(s.Fill))
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
			ui.Spacer()
			ui.Button(locales.Cancel()).OnClick(func() { w.memberPrompt.Set(nil) })
			if p.action == teamspeak.Poke {
				ui.PrimaryButton(locales.Send()).OnClick(submit)
			} else {
				ui.Button(title).Style(s.TextColor(s.Palette.Danger)).OnClick(submit)
			}
		})
	})
}

func (w *Window) renderMemberConnection(target teamspeak.MemberTarget) {
	ctx, cancel := context.WithCancel(w.mediaCtx)
	ui.OnCleanup(cancel)
	sample := ui.NewSignal[*teamspeak.ConnectionInfo](nil)
	var series [3]metricHistory
	loadErr := ui.NewSignal("")
	go func() {
		for ctx.Err() == nil {
			info, err := w.service.MemberConnection(ctx, target)
			w.dispatch(func() {
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					loadErr.Set(errorText(err))
					sample.Set(nil)
					return
				}

				if info.IncomingLoss != nil {
					series[0].add(*info.IncomingLoss)
				}
				if info.OutgoingLoss != nil {
					series[1].add(*info.OutgoingLoss)
				}
				if info.Ping > 0 {
					series[2].add(info.Ping.Seconds())
				}
				loadErr.Set("")
				sample.Set(&info)
			})
			if err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	ui.Column().Style(s.Width(s.Fill), s.Padding(8, 10), s.Gap(10)).Children(func() {
		ui.Show(func() bool { return sample.Get() != nil }, func() {
			metric := func(index int, label string, value func() string) {
				ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
					metricRow(label, value)
					graph := series[index].chart(12, 1)
					ui.Effect(func() { sample.Get(); graph.Repaint() })
				})
			}
			metric(0, locales.PacketLossIn(), func() string { return formatPacketLoss(sample.Get().IncomingLoss) })
			metric(1, locales.PacketLossOut(), func() string { return formatPacketLoss(sample.Get().OutgoingLoss) })
			metric(2, "Ping", func() string { return memberPing(*sample.Get()) })
			ui.Divider()
			metricRow(locales.IdleTime(), func() string { return memberTime(sample.Get().IdleTime) })
			metricRow(locales.ConnectedTime(), func() string { return memberTime(sample.Get().ConnectedTime) })
			metricRow(locales.Received(), func() string { return memberBytes(sample.Get().Received) })
			metricRow(locales.Sent(), func() string { return memberBytes(sample.Get().Sent) })
			ui.DynamicOn(func() string {
				if ip := sample.Get().IP; ip != nil {
					return *ip
				}
				return ""
			}, func(ip string) {
				if ip == "" {
					return
				}
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					ui.Text(locales.IpAddress()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					ui.Text(ip).Selectable().TooltipTruncated().Style(s.Grow(1), s.MinWidth(0), s.SingleLine(true), s.FontSize(12))
					ui.ButtonBase().Label(locales.CopyIP()).OnClick(func() { ui.Current().WriteClipboard(ip) }).Children(func() { ui.Icon(iconCopy).Style(s.FontSize(15), s.TextColor(s.Palette.Accent)) })
				})
			})
		}, func() {
			ui.Show(func() bool { return loadErr.Get() != "" }, func() {
				ui.Text(loadErr).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			}, func() {
				ui.Column().Role(ui.RoleStatus).Label(locales.LoadingConnection()).Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
					for _, w := range []float32{96, 96, 44} {
						ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
							skeletonMetricRow(w, 48)
							skeleton(s.Width(s.Fill), s.Height(12), s.Radius(3))
						})
					}
					ui.Divider()
					for _, w := range []float32{64, 68, 52, 52} {
						skeletonMetricRow(w, 58)
					}
				})
			})
		})
	})
}

type metricHistory struct {
	bars  [30]float32
	count int
}

func (h *metricHistory) add(v float64) {
	copy(h.bars[:], h.bars[1:])
	h.bars[len(h.bars)-1] = float32(v)
	h.count = min(h.count+1, len(h.bars))
}

func (h *metricHistory) chart(height, peakRatio float32) ui.Element {
	return ui.Box().Style(s.Width(s.Fill), s.Height(height)).Draw(func(p *ui.Painter, r ui.Rect) {
		peak := slices.Max(h.bars[:])
		step := r.W / float32(len(h.bars))
		for i := len(h.bars) - h.count; i < len(h.bars); i++ {
			bar := float32(2)
			if peak > 0 {
				bar += h.bars[i] / peak * (r.H*peakRatio - bar)
			}
			p.Fill(ui.Rect{X: r.X + float32(i)*step, Y: r.Y + r.H - bar, W: step - 2, H: bar}, colorOnlineGreen, 1)
		}
	})
}

func memberPing(v teamspeak.ConnectionInfo) string {
	if v.Ping == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f ± %.1f ms", v.Ping.Seconds()*1000, v.PingDeviation.Seconds()*1000)
}

func memberBytes(traffic ts.ConnectionTrafficByClass) string {
	bytes := traffic.Control.Bytes + traffic.Speech.Bytes + traffic.Keepalive.Bytes
	if bytes == 0 {
		return "—"
	}
	return bufferSize(bytes)
}

func memberTime(d time.Duration) string {
	seconds := int64(d / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}
