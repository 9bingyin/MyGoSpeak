package desktop

import (
	"context"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/live"
)

func codecLabel(name string) string {
	switch name {
	case live.H264:
		return "H.264"
	case live.HEVC:
		return "HEVC"
	}
	return name
}

func backendName(name string) string {
	if name == "" {
		return "自动选择"
	}
	for _, entry := range []struct{ prefix, label string }{
		{"nvd3d11", "NVIDIA D3D11"},
		{"nv", "NVIDIA"},
		{"qsv", "Intel Quick Sync"},
		{"amf", "AMD AMF"},
		{"va", "VA-API"},
		{"mf", "Media Foundation"},
		{"vt", "VideoToolbox"},
		{"d3d11", "Direct3D 11"},
		{"openh264", "Cisco OpenH264"},
		{"avdec", "FFmpeg"},
	} {
		if strings.HasPrefix(name, entry.prefix) {
			return entry.label + " · " + name
		}
	}
	return name + " · 软件"
}

func (w *Window) renderVideoSettings() {
	settings := w.video.settings
	hardware := ui.NewSignal(!settings.Peek().SoftwareOnly)
	openH264 := ui.NewSignal(!settings.Peek().DisableOpenH264)
	apply := func() {
		v := settings.Peek()
		v.SoftwareOnly = !hardware.Peek()
		v.DisableOpenH264 = !openH264.Peek()
		settings.Set(v)
	}
	ui.Text("硬件加速").Style(s.FontSize(18), s.FontWeight(s.Semibold))
	renderSettingsSwitchRow("使用硬件加速", "直播时优先使用显卡编码和解码，自动选择时可回退到软件。", hardware, "使用硬件加速", apply)
	renderSettingsSwitchRow("使用 Cisco OpenH264", "允许使用 OpenH264 进行 H.264 软件编解码。", openH264, "使用 Cisco OpenH264", apply)
	ui.Divider()
	ui.Text("视频编解码器").Style(s.FontSize(16), s.FontWeight(s.Semibold))
	ui.DynamicOn(func() [2]bool { return [2]bool{hardware.Get(), openH264.Get()} }, func(_ [2]bool) {
		ctx, cancel := context.WithCancel(w.ctx)
		ui.OnCleanup(cancel)
		message := ui.NewSignal("正在检测本机编解码器…")
		options := ui.NewSignal[*[3]live.Options](nil)
		v := settings.Peek()
		go func() {
			opts, err := live.Probe(v)
			w.dispatch(func() {
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					message.Set(err.Error())
					return
				}
				options.Set(&opts)
			})
		}()
		ui.DynamicOn(options.Get, func(opts *[3]live.Options) {
			if opts == nil {
				ui.Text(message).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
				return
			}
			for i, codec := range live.Codecs {
				label := codecLabel(codec)
				ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					ui.Text(label).Style(s.FontSize(14), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Accent))
					backend := func(row string, names []string, selected string) {
						liveRow(row, func() {
							if len(names) == 0 {
								ui.Text("本机不可用").Style(s.TextColor(s.Palette.TextMuted))
								return
							}
							if !slices.Contains(names, selected) {
								selected = ""
							}
							current := ui.NewSignal(selected)
							ui.SelectNamed(current, append([]string{""}, names...), backendName).Label(label + row).Style(s.Width(280)).OnChange(func() {
								next := settings.Peek()
								if row == "编码" {
									next.Backends[i].Encoder = current.Peek()
								} else {
									next.Backends[i].Decoder = current.Peek()
								}
								settings.Set(next)
							})
						})
					}
					backend("编码", opts[i].Encoders, v.Backends[i].Encoder)
					backend("解码", opts[i].Decoders, v.Backends[i].Decoder)
				})
			}
		})
	})
}
