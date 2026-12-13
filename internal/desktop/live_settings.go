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
	for _, entry := range []struct{ match, label string }{
		{"_nvenc", "NVIDIA NVENC"},
		{"_amf", "AMD AMF"},
		{"_qsv", "Intel Quick Sync"},
		{"_mf", "Media Foundation"},
		{"_videotoolbox", "VideoToolbox"},
		{"_vaapi", "VA-API"},
		{"_d3d11va", "Direct3D 11"},
		{"_dxva2", "DXVA2"},
		{"libopenh264", "Cisco OpenH264"},
		{"libdav1d", "dav1d 软件"},
		{"libsvtav1", "SVT-AV1 软件"},
		{"libx264", "x264 软件"},
		{"libx265", "x265 软件"},
	} {
		if strings.Contains(name, entry.match) {
			return entry.label + " · " + name
		}
	}
	return "FFmpeg 软件 · " + name
}

func loadLiveOptions[T any](pending string, fetch func(context.Context) (T, error), show func(T)) {
	data := ui.NewAsync(nil, func(ctx context.Context, _ struct{}) (T, error) { return fetch(ctx) })
	message := func(text string) { ui.Text(text).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted)) }
	ui.Errored(func(err error, _ func()) { message(err.Error()) }, func() {
		ui.Loading(func() { message(pending) }, func() {
			ui.Dynamic(func() { show(data.Get()) })
		})
	})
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
		v := settings.Peek()
		loadLiveOptions("正在检测本机编解码器…", func(ctx context.Context) ([3]live.Options, error) {
			return live.ProbeContext(ctx, v)
		}, func(opts [3]live.Options) {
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
