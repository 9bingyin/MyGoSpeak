package desktop

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/live"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

func (w *Window) openStreamStats(session *liveSession, id ts.ClientID) {
	if !w.live.statsEnabled.Peek() || session == nil || w.live.current.Peek() != session {
		return
	}
	if !session.publishing {
		id = session.hostID
	}
	session.statsPeer.Set(id)
	session.statsOpen.Set(true)
	w.live.expanded.Set(true)
}

func rtcRate(bps float64) string {
	if bps >= 1e6 {
		return fmt.Sprintf("%.2f Mbps", bps/1e6)
	}
	return fmt.Sprintf("%.1f Kbps", bps/1e3)
}

func rtcLatency(t time.Duration) string {
	if t <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f ms", t.Seconds()*1000)
}

func rtcSummary(p live.RTCStats) string {
	if !p.Connected {
		if p.State != "" {
			return p.State
		}
		return locales.ConnectingStream()
	}
	return p.Codec + " · RTT " + rtcLatency(p.RTT) + " · " + locales.StreamLoss() + " " + formatPacketLoss(p.Loss)
}

func (w *Window) renderStreamStats(session *liveSession, stage ui.Reader[ui.Size]) {
	const inset, top = 12, 50
	offset := ui.NewSignal(ui.Point{})
	var bounds ui.Rect
	panel := ui.Column().Style(panelMotion, s.Position(s.Absolute), s.Top(top), s.Left(inset), s.Width(350), s.MaxWidth(func() float32 { return max(0, stage.Get().Width-2*inset) }), s.Padding(12), s.Gap(8), s.Radius(12), s.Background(colorElevatedBg.Alpha(.96)), s.BorderWidth(1), s.BorderColor(colorHairline), s.FontSize(12)).Draggable(offset, ui.DraggableOptions{Bounds: &bounds, Rigid: true})
	size := panel.Size()
	ui.WatchFunc(func() ui.Size {
		box, p := stage.Get(), size.Get()
		return ui.Size{Width: max(0, box.Width-p.Width-2*inset), Height: max(0, box.Height-p.Height-top-74)}
	}, func(room, _ ui.Size) {
		bounds.W, bounds.H = room.Width, room.Height
		p := offset.Peek()
		offset.Set(ui.Point{X: min(p.X, bounds.W), Y: min(p.Y, bounds.H)})
	}, nil)
	panel.Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			if session.publishing {
				ui.Show(func() bool { return session.statsPeer.Get() != 0 }, func() { viewerButton(locales.Back(), iconChevronLeft, func() { session.statsPeer.Set(0) }) })
			}
			ui.Icon(iconActivity).Style(s.FontSize(16), s.TextColor(colorOnlineGreen))
			ui.Text(func() string {
				if id := session.statsPeer.Get(); id != 0 {
					return w.viewerName(liveViewer{id: id}) + " · " + locales.StreamStats()
				}
				return locales.StreamStats()
			}).TooltipTruncated().Style(s.Grow(1), s.MinWidth(0), s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true))
			viewerButton(locales.StreamStatsClose(), iconClose, func() { session.statsOpen.Set(false) })
		})
		ui.DynamicOn(session.statsPeer.Get, func(id ts.ClientID) {
			var previous map[ts.ClientID]live.RTCStats
			sample := pollDiagnostics(time.Second, func() map[ts.ClientID]live.RTCStats {
				previous = session.display.SampleRTC(id, previous)
				return previous
			})
			ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(func() float32 { return max(0, stage.Get().Height-top-140) })).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(7), s.PaddingRight(4)).Children(func() {
					if session.publishing && id == 0 {
						w.renderStreamViewers(session, sample)
					} else {
						renderPeerStats(session, func() live.RTCStats { return sample()[id] })
					}
					ui.Divider()
					metricRow(locales.StreamServerInfo(), func() string {
						if session.publishing && !session.ready.Get() {
							return "—"
						}
						for _, info := range w.snapshot.Get().Streams {
							if info.ID == "" || info.ID != session.streamID {
								continue
							}
							var parts []string
							if info.Transport != nil {
								parts = append(parts, strings.ToUpper(info.Transport.String()))
							}
							if info.Bitrate != nil {
								parts = append(parts, rtcRate(float64(*info.Bitrate)))
							}
							if len(parts) > 0 {
								return strings.Join(parts, " · ")
							}
						}
						return "—"
					})
					if id != 0 {
						ui.DynamicOn(func() teamspeak.MemberTarget {
							snap := w.snapshot.Get()
							m, ok := snap.View.Client(id)
							if !ok || m.UID == nil {
								return teamspeak.MemberTarget{}
							}
							return teamspeak.MemberTarget{Generation: snap.SessionGen, Session: snap.ConnectionID, ID: id, UID: *m.UID}
						}, w.renderStreamServerLink)
					}
				})
			})
		})
	})
}

func (w *Window) renderStreamViewers(session *liveSession, sample func() map[ts.ClientID]live.RTCStats) {
	metricRow(locales.StreamViewers(), func() string { return strconv.Itoa(len(session.viewers.Get())) })
	metricRow(locales.StreamVideoTarget(), func() string { return rtcRate(float64(session.config.Get().Kbps) * 1000) })
	streamRateChart(locales.StreamUpload(), func() streamRate { return totalUpload(sample()) })
	ui.Show(func() bool { return len(session.viewers.Get()) == 0 }, func() { ui.Text(locales.StreamNoViewers()).Style(s.TextColor(s.Palette.TextMuted)) })
	ui.For(session.viewers, func(v liveViewer) ts.ClientID { return v.id }, func(v liveViewer) {
		name := func() string { return w.viewerName(v) }
		ui.ButtonBase().Label(name).OnClick(func() { session.statsPeer.Set(v.id) }).Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(6), s.Radius(7), s.Background(colorContentBg), s.Hover(s.Background(colorElevatedHover)), s.Focused(s.Background(colorElevatedHover))).Children(func() {
			w.renderAvatar(26, func() avatarSource { m, _ := w.serverView.Get().Client(v.id); return memberAvatar(m) })
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(name).TooltipTruncated().Style(s.SingleLine(true), s.FontWeight(s.Semibold))
				ui.Text(func() string { return rtcSummary(sample()[v.id]) }).TooltipTruncated().Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
			})
			ui.Text(func() string {
				p := sample()[v.id]
				if !p.HasRate {
					return "—"
				}
				return rtcRate(p.UpBPS)
			}).Style(s.FontFeatures("tnum"), s.NoShrink(true))
			ui.Icon(iconChevronRight).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		})
	})
}

func renderPeerStats(session *liveSession, read func() live.RTCStats) {
	metricRow(locales.StreamConnection(), func() string {
		p := read()
		if p.State == "" {
			return locales.ConnectingStream()
		}
		return p.State + " / " + p.ICE
	})
	ui.Show(func() bool { return read().Connected }, func() {
		metricRow(locales.StreamRoute(), func() string {
			if r := read().Route; r != "" {
				return r
			}
			return "—"
		})
		metricRow(locales.StreamVideoFps(), func() string {
			p := read()
			if p.Codec == "" {
				return "—"
			}
			text := p.Codec
			if width, height := session.display.FrameSize(); width > 0 {
				text += fmt.Sprintf(" · %d×%d", width, height)
			}
			if p.HasFPS {
				text += fmt.Sprintf(" · %.1f FPS", p.FPS)
			}
			return text
		})
		metricRow(locales.StreamRTT(), func() string { p := read(); return rtcLatency(p.RTT) + " / " + rtcLatency(p.AverageRTT) })
		metricRow(locales.StreamJitter(), func() string {
			p := read()
			if !p.HasVideo {
				return "—"
			}
			return fmt.Sprintf("%.1f ms", p.Jitter.Seconds()*1000)
		})
		metricRow(locales.StreamLoss(), func() string { return formatPacketLoss(read().Loss) })
		metricRow(locales.StreamLost(), func() string {
			p := read()
			if !p.HasVideo {
				return "—"
			}
			return strconv.FormatInt(p.Lost, 10)
		})
		if session.publishing {
			metricRow(locales.StreamFeedback(), func() string {
				p := read()
				if !p.HasVideo {
					return "—"
				}
				return fmt.Sprintf("%.1f s", p.ReportAge.Seconds())
			})
		}
		metricRow("NACK / PLI / FIR", func() string {
			p := read()
			if !p.HasFeedback {
				return "—"
			}
			return fmt.Sprintf("%d / %d / %d", p.NACK, p.PLI, p.FIR)
		})
		streamRateChart(ternaryString(session.publishing, locales.StreamUpload(), locales.StreamDownload()), func() streamRate {
			p := read()
			if session.publishing {
				return streamRate{bps: p.UpBPS, valid: p.HasRate}
			}
			return streamRate{bps: p.DownBPS, valid: p.HasRate}
		})
		metricRow(ternaryString(session.publishing, locales.StreamDownload(), locales.StreamUpload()), func() string {
			p := read()
			if !p.HasRate {
				return "—"
			}
			if session.publishing {
				return rtcRate(p.DownBPS)
			}
			return rtcRate(p.UpBPS)
		})
		metricRow(locales.StreamTraffic(), func() string { p := read(); return bufferSize(p.Sent) + " / " + bufferSize(p.Received) })
		metricRow("SRTP", func() string {
			if cipher := read().SRTP; cipher != "" {
				return cipher
			}
			return "—"
		})
	})
}

type streamRate struct {
	bps            float64
	valid, partial bool
}

func totalUpload(stats map[ts.ClientID]live.RTCStats) streamRate {
	var total streamRate
	for _, p := range stats {
		if !p.HasRate {
			total.partial = true
			continue
		}
		total.valid = true
		total.bps += p.UpBPS
	}
	return total
}

func streamRateChart(label string, rate func() streamRate) {
	// Keep equal consecutive samples, but do not resample on viewer list changes.
	current := ui.NewMemoFunc(rate, nil)
	metricRow(label, func() string {
		v := current.Get()
		if !v.valid {
			return "—"
		}
		if v.partial {
			return "≥ " + rtcRate(v.bps)
		}
		return rtcRate(v.bps)
	})
	var history metricHistory
	chart := history.chart(16, 0.8)
	ui.Effect(func() {
		v := current.Get()
		if v.valid {
			history.add(v.bps)
		} else if !v.partial && history.count > 0 {
			history = metricHistory{}
		} else {
			return
		}
		chart.Repaint()
	})
}

func (w *Window) renderStreamServerLink(target teamspeak.MemberTarget) {
	if target.UID == "" {
		return
	}
	ui.Text(locales.StreamServerLink()).Style(s.FontWeight(s.Semibold))
	info := ui.NewAsync(nil, func(ctx context.Context, _ struct{}) (teamspeak.ConnectionInfo, error) {
		return w.service.MemberConnection(ctx, target)
	})
	ui.Errored(func(err error, retry func()) {
		ui.Text(errorText(err)).Style(s.TextColor(s.Palette.TextMuted))
		ui.Button(locales.Retry()).OnClick(retry)
	}, func() {
		ui.WatchFunc(info.Get, func(_, _ teamspeak.ConnectionInfo) {
			ui.OnCleanup(ui.Current().After(teamspeak.ConnectionInfoInterval, func() { ui.Refresh(info) }))
		}, nil)
		ui.Loading(func() {
			ui.Column().Role(ui.RoleStatus).Label(locales.LoadingConnection()).Style(s.Width(s.Fill), s.Gap(7)).Children(func() {
				for _, w := range []float32{64, 92, 92, 76, 88} {
					skeletonMetricRow(w, 58)
				}
			})
		}, func() {
			metricRow("Ping", func() string { return memberPing(info.Get()) })
			metricRow(locales.LossIn(), func() string { return formatPacketLoss(info.Get().IncomingLoss) })
			metricRow(locales.LossOut(), func() string { return formatPacketLoss(info.Get().OutgoingLoss) })
			metricRow(locales.ConnectedTime(), func() string { return memberTime(info.Get().ConnectedTime) })
			metricRow(locales.StreamTraffic(), func() string { v := info.Get(); return memberBytes(v.Sent) + " / " + memberBytes(v.Received) })
		})
	})
}
