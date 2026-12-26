package desktop

import (
	"context"
	"fmt"
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type voiceQuality struct {
	label string
	bars  int
	color s.Color
}

func latencyQuality(ping time.Duration) voiceQuality {
	switch {
	case ping < 100*time.Millisecond:
		return voiceQuality{locales.Excellent(), 5, s.Palette.Success}
	case ping < 150*time.Millisecond:
		return voiceQuality{locales.Good(), 4, s.LightDark(s.Hex("#0f766e"), s.Hex("#2dd4bf"))}
	case ping < 300*time.Millisecond:
		return voiceQuality{locales.Fair(), 3, s.LightDark(s.Hex("#936100"), s.Hex("#facc15"))}
	case ping <= 400*time.Millisecond:
		return voiceQuality{locales.Poor(), 2, s.LightDark(s.Hex("#c2410c"), s.Hex("#fb923c"))}
	default:
		return voiceQuality{locales.Bad(), 1, colorMutedIcon}
	}
}

type voiceEncryption struct {
	label   string
	enabled bool
}

func voiceEncryptionPolicy(mode *ts.CodecEncryptionMode, unencrypted *bool) voiceEncryption {
	if mode == nil {
		return voiceEncryption{}
	}
	var enabled bool
	switch *mode {
	case ts.CodecEncryptionModeForcedOn:
		enabled = true
	case ts.CodecEncryptionModeForcedOff:
		enabled = false
	case ts.CodecEncryptionModePerChannel:
		if unencrypted == nil {
			return voiceEncryption{}
		}
		enabled = !*unencrypted
	default:
		return voiceEncryption{}
	}
	return voiceEncryption{ternaryString(enabled, locales.Secure(), locales.Insecure()), enabled}
}

func (w *Window) renderVoiceConnection() {
	open, hovered := ui.NewSignal(false), ui.NewSignal(false)
	rtt := ui.NewSignal[*tsclient.RoundTripEstimate](nil)
	refresh := func() {
		if sample, ok := w.service.RoundTrip(); ok {
			rtt.Set(&sample)
		} else {
			rtt.Set(nil)
		}
	}
	ui.Watch(func() [2]uint64 {
		snap := w.snapshot.Get()
		return [2]uint64{snap.SessionGen, snap.ConnectionID}
	}, func(_, _ [2]uint64) {
		open.Set(false)
		var cancel, tick func()
		tick = func() {
			refresh()
			cancel = ui.Current().After(5*time.Second, tick)
		}
		tick()
		ui.OnCleanup(func() { cancel() })
	})
	quality := ui.NewMemo(func() voiceQuality {
		if sample := rtt.Get(); sample != nil {
			return latencyQuality(sample.Mean)
		}
		return voiceQuality{locales.WaitingSample(), 0, s.Palette.TextMuted}
	})
	ms := func(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond)) }
	tip := func() string {
		if sample := rtt.Get(); sample != nil {
			return "Ping " + ms(sample.Mean) + " · " + quality.Get().label
		}
		return locales.WaitingPing()
	}
	trigger := ui.ButtonBase().Label(locales.VoiceDetails()).OnClick(func() {
		if !open.Peek() {
			refresh()
		}
		open.Set(!open.Peek())
	}).Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(8), s.Cursor(s.CursorPointer)).Children(func() {
		signal := ui.Box().Tooltip(tip).Style(
			s.Width(32), s.Height(32), s.NoShrink(true), s.Radius(8), controlMotion,
			s.Background(func() s.Color { return quality.Get().color.Alpha(0.12) }),
		).Draw(func(p *ui.Painter, r ui.Rect) {
			// Align the whole icon on the device grid before placing individual bars.
			scale := p.Scale()
			snap := func(v float32) float32 { return float32(math.Round(float64(v*scale))) / scale }
			width, gap := snap(2.25), snap(1.4)
			x := snap(r.X + (r.W-5*width-4*gap)/2)
			bottom := r.Y + (r.H+15)/2
			q := quality.Peek()
			for i := range 5 {
				color := s.Palette.TextMuted.Alpha(0.28)
				if i < q.bars {
					color = q.color
				}
				h := 5 + float32(i)*2.5
				p.Fill(ui.Rect{X: x, Y: bottom - h, W: width, H: h}, color, width/2)
				x += width + gap
			}
		})
		ui.Effect(func() { quality.Get(); signal.Repaint() })
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
			ui.Box().OnHover(hovered.Set).Style(s.Width(s.Fill), s.Height(17), s.SingleLine(true), s.Overflow(s.Clip), s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(colorOnlineGreen)).Children(func() {
				ui.Show(hovered, func() { ui.Text(locales.VoiceDetails()).Style(dockNameMotion) }, func() { ui.Text(locales.VoiceConnected()).Style(dockStatusMotion) })
			})
			ui.Text(func() string {
				snap := w.snapshot.Get()
				if ch, ok := snap.View.Channel(snap.SelfChannelID); ok && ch.Name != "" {
					return "# " + ch.Name + " / " + snap.ServerTitle()
				}
				return snap.ServerTitle()
			}).TooltipTruncated().Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.SingleLine(true), s.Width(s.Fill), s.Hover(s.Underline(true)))
		})
	})
	ui.PopoverBase(trigger, open, func(panel ui.Element) {
		panel.MaterialFunc(w.panelGlass).Style(panelMotion, popoverSurface, s.Width(296), s.Padding(16), s.Gap(10), s.Radius(12))
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			ui.Text(locales.VoiceDetails()).Style(s.Grow(1), s.FontSize(14), s.FontWeight(s.Semibold))
			ui.Text(func() string { return quality.Get().label }).Style(s.FontSize(12), s.TextColor(func() s.Color { return quality.Get().color }))
		})
		ui.Show(func() bool { return rtt.Get() != nil }, func() {
			metricRow("Ping", func() string { return ms(rtt.Get().Mean) })
			metricRow(locales.LatencyDeviation(), func() string { return ms(rtt.Get().Deviation) })
		})
		w.renderVoicePacketLoss()
		w.renderVoiceEncryption()
	}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 12})
}

func formatPacketLoss(ratio *float64) string {
	if ratio == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *ratio*100)
}

func pollConnection[T any](media context.Context, interval time.Duration, fetch func(context.Context) (T, error)) *ui.Async[T] {
	sample := ui.NewAsync(nil, func(owner context.Context, _ struct{}) (T, error) {
		ctx, cancel := context.WithCancel(media)
		defer cancel()
		stop := context.AfterFunc(owner, cancel)
		defer stop()
		return fetch(ctx)
	})
	refreshVisible(media, sample, interval)
	return sample
}

func refreshVisible[T any](media context.Context, sample *ui.Async[T], interval time.Duration) {
	if interval <= 0 {
		return
	}
	hidden := ui.Current().WindowHidden()
	ui.Effect(func() {
		if hidden.Get() || sample.Err() != nil {
			return
		}
		sample.Get()
		ui.OnCleanup(ui.Current().After(interval, func() {
			if media.Err() == nil {
				ui.Refresh(sample)
			}
		}))
	})
}

func (w *Window) renderVoicePacketLoss() {
	snap := w.snapshot.Peek()
	gen, connection := snap.SessionGen, snap.ConnectionID
	type loss struct{ in, out *float64 }
	rows := func(status string, read func() loss) {
		ui.Column().Tooltip(status).Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
			metricRow(locales.LossIn(), func() string { return formatPacketLoss(read().in) })
			metricRow(locales.LossOut(), func() string { return formatPacketLoss(read().out) })
		})
	}
	empty := func() loss { return loss{} }
	ui.Errored(func(err error, _ func()) {
		rows(errorText(err), empty)
	}, func() {
		sample := pollConnection(w.mediaCtx, teamspeak.ConnectionInfoInterval, func(ctx context.Context) (loss, error) {
			in, out, err := w.service.PacketLoss(ctx, gen, connection)
			return loss{in, out}, err
		})
		ui.Loading(func() { rows("", empty) }, func() { rows("", sample.Get) })
	})
}

func (w *Window) renderVoiceEncryption() {
	ui.DynamicOn(func() voiceEncryption {
		snap := w.snapshot.Get()
		ch, _ := snap.View.Channel(snap.SelfChannelID)
		return voiceEncryptionPolicy(snap.View.Server.CodecEncryptionMode, ch.IsUnencrypted)
	}, func(status voiceEncryption) {
		if status.label == "" {
			return
		}
		icon, bg, fg := iconInfo, colorWarningSurface, s.Palette.Warning
		if status.enabled {
			icon, bg, fg = iconLock, s.Transparent, s.Palette.TextMuted
		}
		ui.Row().Style(
			s.Width(s.Fill), s.Padding(6, 8), s.Gap(6), s.Radius(6), s.Align(s.Center),
			s.FontSize(12), s.Background(bg), s.TextColor(fg),
			s.When(status.enabled, s.Padding(2, 0)),
		).Children(func() {
			ui.Icon(icon)
			ui.Text(status.label)
		})
	})
}
