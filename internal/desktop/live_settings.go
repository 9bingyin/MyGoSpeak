package desktop

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/live"
	"mygospeak/locales"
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
		return locales.Automatic()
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
		{"libdav1d", locales.Dav1d()},
		{"libsvtav1", locales.Svt()},
		{"libx264", locales.X264()},
		{"libx265", locales.X265()},
	} {
		if strings.Contains(name, entry.match) {
			return entry.label + " · " + name
		}
	}
	return locales.Ffmpeg(name)
}

func probeErrorText(err error) string {
	var messages []string
	var add func(error)
	add = func(err error) {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				add(cause)
			}
			return
		}
		var text string
		if errors.Is(err, context.DeadlineExceeded) {
			text = locales.DeviceProbeTimeout()
		} else if _, ok := errors.AsType[*exec.ExitError](err); ok {
			text = locales.DeviceProbeExited()
		} else {
			text = locales.ErrorDetail(locales.ActionFailed(locales.DeviceProbe()), errorText(err))
		}
		if !slices.Contains(messages, text) {
			messages = append(messages, text)
		}
	}
	add(err)
	return strings.Join(messages, "\n")
}

func loadLiveOptions[T any](pending string, formatError func(error) string, fetch func(context.Context) (T, error), show func(T)) func() {
	data := ui.NewAsync(nil, func(ctx context.Context, _ struct{}) (T, error) { return fetch(ctx) })
	message := func(text string) { ui.Text(text).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted)) }
	ui.Errored(func(err error, _ func()) { message(formatError(err)) }, func() {
		ui.Loading(func() { message(pending) }, func() {
			ui.Dynamic(func() { show(data.Get()) })
		})
	})
	return func() { ui.Refresh(data) }
}

func (w *Window) renderLiveSettings() {
	settings := w.live.settings
	hardware := ui.NewSignal(!settings.Peek().SoftwareOnly)
	ui.Text(locales.Acceleration()).Style(s.FontSize(18), s.FontWeight(s.Semibold))
	renderSettingsSwitchRow(locales.UseAcceleration(), locales.AccelerationHint(), hardware, locales.UseAcceleration(), func() {
		v := settings.Peek()
		v.SoftwareOnly = !hardware.Peek()
		settings.Set(v)
	})
	ui.Divider()
	ui.Text(locales.VideoCodecs()).Style(s.FontSize(16), s.FontWeight(s.Semibold))
	ui.DynamicOn(hardware.Get, func(enabled bool) {
		loadLiveOptions(locales.CheckingCodecs(), probeErrorText, func(ctx context.Context) (live.CodecOptions, error) {
			return w.live.manager.ProbeContext(ctx, !enabled)
		}, func(opts live.CodecOptions) {
			v := settings.Peek()
			for i, codec := range live.ReceiveCodecs {
				label := codecLabel(codec)
				ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					ui.Text(label).Style(s.FontSize(14), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Accent))
					backend := func(row string, names []string, selected string, encode bool, err error) {
						liveRow(row, func() {
							if len(names) == 0 {
								text := locales.Unavailable()
								if err != nil {
									text = probeErrorText(err)
								}
								ui.Text(text).Style(s.TextColor(s.Palette.TextMuted))
								return
							}
							if !slices.Contains(names, selected) {
								selected = ""
							}
							current := ui.NewSignal(selected)
							ui.SelectNamed(current, append([]string{""}, names...), backendName).Label(locales.BackendChoice(label, row)).Style(s.Width(280)).OnChange(func() {
								next := settings.Peek()
								if encode {
									next.Backends[i].Encoder = current.Peek()
								} else {
									next.Backends[i].Decoder = current.Peek()
								}
								settings.Set(next)
							})
						})
					}
					if i < len(live.PublishCodecs) {
						backend(locales.Encode(), opts[i].Encoders, v.Backends[i].Encoder, true, opts[i].EncoderErr)
					}
					backend(locales.Decode(), opts[i].Decoders, v.Backends[i].Decoder, false, opts[i].DecoderErr)
				})
			}
		})
	})
}
