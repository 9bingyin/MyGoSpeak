package desktop

import (
	"fmt"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
)

type voiceQuality struct {
	label string
	bars  int
	color s.Color
}

func latencyQuality(oneWay time.Duration) voiceQuality {
	switch {
	case oneWay < 100*time.Millisecond:
		return voiceQuality{"极佳", 5, s.LightDark(s.Hex("#15803d"), s.Hex("#43c980"))}
	case oneWay < 150*time.Millisecond:
		return voiceQuality{"良好", 4, s.LightDark(s.Hex("#0f766e"), s.Hex("#2dd4bf"))}
	case oneWay < 300*time.Millisecond:
		return voiceQuality{"一般", 3, s.LightDark(s.Hex("#936100"), s.Hex("#facc15"))}
	case oneWay <= 400*time.Millisecond:
		return voiceQuality{"较差", 2, s.LightDark(s.Hex("#c2410c"), s.Hex("#fb923c"))}
	default:
		return voiceQuality{"极差", 1, colorMutedIcon}
	}
}

type voiceEncryption struct {
	label   string
	enabled bool
}

func voiceEncryptionPolicy(mode *ts.CodecEncryptionMode, unencrypted *bool) voiceEncryption {
	unknown := voiceEncryption{label: "未知"}
	if mode == nil {
		return unknown
	}
	switch *mode {
	case ts.CodecEncryptionModeForcedOn:
		return voiceEncryption{"服务器强制开启", true}
	case ts.CodecEncryptionModeForcedOff:
		return voiceEncryption{"服务器强制关闭", false}
	case ts.CodecEncryptionModePerChannel:
		if unencrypted != nil {
			return voiceEncryption{ternaryString(*unencrypted, "关闭", "开启"), !*unencrypted}
		}
	}
	return unknown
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
	ui.Watch(func() uint64 { return w.snapshot.Get().ConnectionID }, func(_, _ uint64) {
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
			return latencyQuality(sample.Mean / 2)
		}
		return voiceQuality{"等待采样", 0, s.Palette.TextMuted}
	})
	ms := func(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond)) }
	tip := func() string {
		if sample := rtt.Get(); sample != nil {
			return "单向估算 " + ms(sample.Mean/2) + " · " + quality.Get().label
		}
		return "等待延迟采样"
	}
	trigger := ui.ButtonBase().Label("语音详情").OnClick(func() {
		if !open.Peek() {
			refresh()
		}
		open.Set(!open.Peek())
	}).Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(8), s.Cursor(s.CursorPointer)).Children(func() {
		ui.Row().Tooltip(tip).Style(
			s.Width(32), s.Height(32), s.NoShrink(true), s.Radius(8), s.Gap(1.5),
			s.Align(s.End), s.Justify(s.Center), s.PaddingBottom(9), controlMotion,
			s.Background(func() s.Color { return quality.Get().color.Alpha(0.12) }),
		).Children(func() {
			for i := range 5 {
				ui.Box().Style(s.Width(2), s.Height(4+float32(i)*2.5), s.Radius(1), controlMotion, s.Background(func() s.Color {
					if i < quality.Get().bars {
						return quality.Get().color
					}
					return s.Palette.TextMuted.Alpha(0.28)
				}))
			}
		})
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
			ui.Box().OnHover(hovered.Set).Style(s.Width(78), s.Overflow(s.Clip), s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(colorOnlineGreen)).Children(func() {
				ui.Show(hovered, func() { ui.Text("语音详情").Style(dockNameMotion) }, func() { ui.Text("语音已连接").Style(dockStatusMotion) })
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
		panel.Style(panelMotion, s.Width(296), s.Padding(16), s.Gap(10), s.Radius(12), s.Background(colorUserDockBg),
			s.BorderWidth(1), s.BorderColor(colorUserDockBorder), s.Shadow(s.BoxShadow{Y: 8, Blur: 24, Color: s.RGBA(0, 0, 0, 0.24)}))
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			ui.Text("语音详情").Style(s.Grow(1), s.FontSize(14), s.FontWeight(s.Semibold))
			ui.Text(func() string { return quality.Get().label }).Style(s.FontSize(12), s.TextColor(func() s.Color { return quality.Get().color }))
		})
		ui.Show(func() bool { return rtt.Get() != nil }, func() {
			metricRow("单向网络延迟（估算）", func() string { return ms(rtt.Get().Mean / 2) })
			metricRow("平均往返延迟", func() string { return ms(rtt.Get().Mean) })
			metricRow("延迟标准差", func() string { return ms(rtt.Get().Deviation) })
		})
		w.renderVoiceEncryption()
	}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 12})
}

func (w *Window) renderVoiceEncryption() {
	policy := ui.NewMemo(func() voiceEncryption {
		snap := w.snapshot.Get()
		ch, _ := snap.View.Channel(snap.SelfChannelID)
		return voiceEncryptionPolicy(snap.View.Server.CodecEncryptionMode, ch.IsUnencrypted)
	})
	enabled := func() bool { return policy.Get().enabled }
	ui.Row().Style(
		s.Width(s.Fill), s.Padding(6, 8), s.Gap(6), s.Radius(6), s.Align(s.Center),
		s.FontSize(12), s.Background(colorRowSelectFill), s.TextColor(s.Palette.TextMuted),
		s.When(enabled, s.Background(colorOnlineGreen.Alpha(0.1)), s.TextColor(s.LightDark(s.Hex("#15803d"), s.Hex("#43c980")))),
	).Children(func() {
		ui.Show(enabled, func() { ui.Icon(iconLock) }, func() { ui.Icon(iconInfo) })
		ui.Text(func() string { return "频道加密策略：" + policy.Get().label })
	})
	ui.Text(ternaryString(w.audioService != nil, "语音上行已加密（客户端至服务器）", "语音引擎不可用")).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
}
