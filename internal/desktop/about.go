package desktop

import (
	_ "embed"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/locales"
)

type openSourceCredit struct {
	name string
	url  string
}

var openSourceCredits = []openSourceCredit{
	{name: "MyGo", url: "https://github.com/egoist/mygo"},
	{name: "teamspeak-go", url: "https://github.com/honeybbq/teamspeak-go"},
	{name: "Pion WebRTC", url: "https://github.com/pion/webrtc"},
	{name: "purego", url: "https://github.com/ebitengine/purego"},
	{name: "godbus/dbus", url: "https://github.com/godbus/dbus"},
	{name: "jezek/xgb", url: "https://github.com/jezek/xgb"},
	{name: "go-macos/screencapture", url: "https://github.com/go-macos/screencapture"},
	{name: "Protobuf Go", url: "https://github.com/protocolbuffers/protobuf-go"},
	{name: "cpal", url: "https://github.com/RustAudio/cpal"},
	{name: "opusic-sys", url: "https://github.com/DoumanAsh/opusic-sys"},
	{name: "dfn3_rs", url: "https://github.com/TanixLu/dfn3_rs"},
	{name: "nnnoiseless", url: "https://github.com/jneem/nnnoiseless"},
	{name: "sonora", url: "https://github.com/dignifiedquire/sonora"},
	{name: "rubato", url: "https://github.com/HEnquist/rubato"},
	{name: "ringbuf", url: "https://github.com/agerasev/ringbuf"},
	{name: "ssip-client-async", url: "https://github.com/odilia-app/ssip-client-async"},
	{name: "oxilangtag", url: "https://github.com/oxigraph/oxilangtag"},
	{name: "objc2", url: "https://github.com/madsmtm/objc2"},
	{name: "capture-system-or-process-audio", url: "https://github.com/s0d3s/capture-system-or-process-audio"},
	{name: "windows-rs", url: "https://github.com/microsoft/windows-rs"},
	{name: "Catppuccin", url: "https://github.com/catppuccin/palette"},
}

var (
	mygoVersionOnce sync.Once
	mygoVersionText string
)

func mygoModuleVersion() string {
	mygoVersionOnce.Do(func() {
		info, ok := debug.ReadBuildInfo()
		if !ok {
			return
		}
		for _, dep := range info.Deps {
			if dep.Path == "github.com/egoist/mygo" {
				if dep.Replace != nil && dep.Replace.Version != "" {
					mygoVersionText = dep.Replace.Version
				} else {
					mygoVersionText = dep.Version
				}
				return
			}
		}
	})
	return mygoVersionText
}

func platformSummary() string {
	osName := runtime.GOOS
	switch osName {
	case "darwin":
		osName = "macOS"
	case "windows":
		osName = "Windows"
	case "linux":
		osName = "Linux"
	}
	return osName + " / " + runtime.GOARCH
}

func runtimeSummary() string {
	goVer := strings.TrimPrefix(runtime.Version(), "go")
	if mygoVer := mygoModuleVersion(); mygoVer != "" {
		return fmt.Sprintf("Go %s · MyGo %s", goVer, mygoVer)
	}
	return "Go " + goVer
}

func (w *Window) clientInfoText() string {
	version := formatVersion(mygo.App.Version())
	return fmt.Sprintf(
		"%s %s\nPlatform: %s\nRuntime: %s",
		AppName,
		version,
		platformSummary(),
		runtimeSummary(),
	)
}

func (w *Window) copyClientInfo() {
	c := ui.Current()
	c.WriteClipboard(w.clientInfoText())
	c.AddToast(ui.Toast{Title: locales.AboutCopied()})
}

func (w *Window) openLogsFolder() {
	go func() {
		dir, err := mygo.App.Path(mygo.PathLogs)
		if err != nil {
			w.notifyError(locales.AboutOpenLogsFailed(), err)
			return
		}
		if err := mygo.Shell.OpenPath(dir); err != nil {
			w.notifyError(locales.AboutOpenLogsFailed(), err)
		}
	}()
}

func (w *Window) renderAboutTab() {
	section := ui.NewSignal(0)
	ui.Row().Style(s.Padding(16, 24, 0, 24), s.NoShrink(true)).Children(func() {
		ui.Segmented(section, locales.AboutOverview(), locales.AboutLicenses())
	})
	ui.DynamicOn(section.Get, func(index int) {
		if index == 0 {
			settingsPage(w.renderAboutOverview)
		} else {
			settingsPage(renderLicenses)
		}
	})
}

func (w *Window) renderAboutOverview() {
	version := formatVersion(mygo.App.Version())

	// Brand hero card
	ui.Column().Style(
		s.Width(s.Fill),
		s.Background(colorElevatedBg),
		s.Radius(12),
		s.Padding(20),
		s.Gap(14),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
					wordmark(26)
					ui.Badge(version).Style(
						s.Padding(2, 8),
						s.FontWeight(s.Medium),
						s.FontFeatures("tnum"),
					)
				})
				ui.Text(locales.AboutTagline()).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})

			ui.Button("").
				Label(locales.AboutCopyInfo()).
				Tooltip(locales.AboutCopyHint()).
				OnClick(w.copyClientInfo).
				Style(s.NoShrink(true), s.Gap(6)).
				Children(func() {
					ui.Icon(iconCopy).Style(s.FontSize(14))
					ui.Text(locales.AboutCopyInfo()).Style(s.NoWrap(true))
				})
		})

		ui.Show(w.hasUpdateAttention, func() {
			ui.Row().Style(
				s.Width(s.Fill),
				s.Align(s.Center),
				s.Gap(10),
				s.Padding(10, 12),
				s.Radius(8),
				s.Dynamic(func() s.Attr {
					if w.updates.installed.Get() {
						return s.Background(colorOnlineGreen.Alpha(0.14))
					}
					return s.Background(colorActiveChannelFill)
				}),
			).Children(func() {
				ui.Icon(iconArrowDown).Style(
					s.FontSize(15),
					s.NoShrink(true),
					s.Dynamic(func() s.Attr {
						if w.updates.installed.Get() {
							return s.TextColor(colorOnlineGreen)
						}
						return s.TextColor(s.Palette.Accent)
					}),
				)
				ui.Text(func() string {
					avail := w.updates.availableVersion.Get()
					if w.updates.installed.Get() {
						if avail != "" {
							return locales.UpdatesReady(formatVersion(avail))
						}
						return locales.UpdatesRestartNow()
					}
					return locales.UpdatesAvailable(formatVersion(avail))
				}).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.FontWeight(s.Medium))
				ui.Link(locales.UpdatesViewUpdate(), "").
					OnClick(func() { w.settings.activeTab.Set(settingsTabUpdates) }).
					Style(s.FontSize(12.5), s.NoShrink(true))
			})
		})
	})

	// Client & environment info card (Discord-inspired)
	settingsCard(locales.AboutClientInfo(), func() {
		aboutInfoRow(locales.AboutVersion(), func() string { return version })
		aboutInfoRow(locales.AboutPlatform(), platformSummary)
		aboutInfoRow(locales.AboutRuntime(), runtimeSummary)

		ui.Divider()

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			ui.Button(locales.AboutOpenLogs()).OnClick(w.openLogsFolder)
		})
	})

	settingsCard(locales.AboutLinks(), func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(18)).Children(func() {
			ui.Link(locales.AboutRepository(), repoURL).Style(s.FontSize(13))
			ui.Link(locales.AboutReportIssue(), repoIssuesURL).Style(s.FontSize(13))
		})
	})
}

var (
	//go:embed licenses/SOURCES
	mediaSources string
	//go:embed licenses/DeepFilterNet-LICENSE.txt
	deepFilterLicense string
	//go:embed licenses/Opus-LICENSE.txt
	opusLicense string
	//go:embed licenses/dav1d-LICENSE.txt
	dav1dLicense string
	//go:embed licenses/SVT-AV1-LICENSE.txt
	svtAV1License string
	//go:embed licenses/COPYING.GPLv3
	gpl3 string
	//go:embed licenses/COPYING.LGPLv2.1
	lgpl21 string
)

func renderLicenses() {
	settingsCard(locales.AboutThirdParty(), func() {
		ui.Accordion(func() {
			ui.AccordionItem(locales.AboutSources(), ui.NewSignal(false), func() {
				for line := range strings.Lines(mediaSources) {
					name, url, _ := strings.Cut(strings.TrimSpace(line), " ")
					ui.Link(name, url).Style(s.FontSize(13))
				}
			})
			licenseItem("DeepFilterNet · MIT", "https://github.com/Rikorose/DeepFilterNet", deepFilterLicense)
			licenseItem("Opus · BSD-3-Clause", "https://opus-codec.org", opusLicense)
			if runtime.GOOS == "darwin" {
				licenseItem("FFmpeg · LGPLv2.1", "https://ffmpeg.org", lgpl21)
				return
			}
			licenseItem("FFmpeg · GPLv3", "https://ffmpeg.org", gpl3)
			licenseItem("x264 · GPLv3", "https://www.videolan.org/developers/x264.html", "Copyright (C) 2003-2025 x264 project\n\n"+gpl3)
			licenseItem("dav1d · BSD-2-Clause", "https://code.videolan.org/videolan/dav1d", dav1dLicense)
			if runtime.GOOS == "linux" {
				licenseItem("x265 · GPLv3", "https://www.videolan.org/developers/x265.html", "Copyright (C) 2013-2020 MulticoreWare, Inc\n\n"+gpl3)
				licenseItem("SVT-AV1 · BSD-3-Clause-Clear / AOM", "https://gitlab.com/AOMediaCodec/SVT-AV1", svtAV1License)
			}
		}).Style(s.Width(s.Fill))
	})
	settingsCard(locales.AboutCredits(), func() {
		ui.Box().Style(s.Width(s.Fill), s.Columns(s.Repeat(2, s.Fr(1))), s.Gap(10)).Children(func() {
			for _, credit := range openSourceCredits {
				ui.Link(credit.name, credit.url).Style(s.FontSize(13), s.FontWeight(s.Medium))
			}
		})
	})
}

func licenseItem(title, url, text string) {
	ui.AccordionItem(title, ui.NewSignal(false), func() {
		ui.Link(url, url).Style(s.FontSize(13))
		ui.Text(text).Selectable().Style(s.Width(s.Fill), s.FontSize(13), s.LineHeight(1.45))
	})
}

func aboutInfoRow(label string, value func() string) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
		ui.Text(label).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.Grow(1), s.MinWidth(0))
		ui.Text(value).Selectable().Style(s.FontSize(13), s.FontWeight(s.Medium), s.FontFeatures("tnum"), s.NoShrink(true))
	})
}
