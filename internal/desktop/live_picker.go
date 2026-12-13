package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/honeybbq/teamspeak-go/stream"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/live"
)

type sourcePicker struct {
	tab                 *ui.Signal[int]
	selected            *ui.Signal[*live.Source]
	configure, starting *ui.Signal[bool]
	settings            live.Settings
	release             func()
	previewDone         <-chan struct{}
}

func newSourcePicker(camera bool, settings live.Settings) *sourcePicker {
	tab := 0
	if camera {
		tab = 2
	}
	return &sourcePicker{tab: ui.NewSignal(tab), selected: ui.NewSignal[*live.Source](nil), configure: ui.NewSignal(false), starting: ui.NewSignal(false), settings: settings}
}

func (p *sourcePicker) clear() {
	if p.release != nil {
		p.release()
		p.release = nil
	}
	p.selected.Set(nil)
}

func (w *Window) renderSourcePicker(p *sourcePicker, panel ui.Element) {
	panel.Label("直播设置").Style(s.Width(s.Percent(92)), s.MaxWidth(680), s.Height(s.Percent(92)), s.MaxHeight(820), s.Padding(20), s.Gap(14))
	ui.OnCleanup(func() {
		if p.release != nil {
			p.release()
		}
	})
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
		ui.Text(func() string {
			if p.configure.Get() {
				return "直播设置"
			}
			return "选择直播来源"
		}).Style(s.FontWeight(s.Semibold), s.FontSize(18))
		ui.Spacer()
		ui.ButtonBase().Label("关闭直播设置").OnClick(func() { w.video.picker.Set(nil) }).Children(func() { ui.Icon(iconClose).Style(s.FontSize(18)) })
	})
	ui.Box().Style(s.AlignSelf(s.Center), s.Width(288), s.Height(162), s.Radius(10), s.Overflow(s.Clip), s.Background(s.Hex("#101116")), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
		ui.DynamicOn(p.selected.Get, func(src *live.Source) {
			if src == nil {
				ui.Text("选择来源后预览").Style(s.FontSize(13), s.TextColor(s.Hex("#b8baca")))
				return
			}
			var display live.Display
			active := ui.Current().WindowActive()
			hidden := ui.Current().WindowHidden()
			ui.Watch(func() bool { return active.Get() && !hidden.Get() && !p.starting.Get() }, func(on, _ bool) {
				if !on {
					return
				}
				ctx, cancel := context.WithCancel(w.mediaCtx)
				ui.OnCleanup(cancel)
				prev := p.previewDone
				done := make(chan struct{})
				p.previewDone = done
				go func() {
					defer close(done)
					if prev != nil {
						<-prev
					}
					if ctx.Err() != nil {
						return
					}
					err := src.Preview(ctx, false, display.Image.Store)
					if err != nil && ctx.Err() == nil {
						w.dispatch(func() {
							if ctx.Err() == nil {
								w.notifyError("无法预览", err)
							}
						})
					}
				}()
			})
			showLivePicture(&display, true, "正在预览…")
		})
	})
	ui.Show(p.configure, func() { w.renderBroadcastSettings(p) }, func() {
		ui.Segmented(p.tab, "应用程序", "屏幕", "摄像头").OnChange(p.clear)
		ui.ScrollView().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			ui.DynamicOn(p.tab.Get, func(tab int) {
				w.renderSources(p, []stream.Source{stream.SourceWindow, stream.SourceScreen, stream.SourceCamera}[tab])
			})
		})
		ui.Row().Style(s.Align(s.Center), s.Width(s.Fill)).Children(func() {
			ui.Button("取消").OnClick(func() { w.video.picker.Set(nil) })
			ui.Spacer()
			ui.PrimaryButton("下一步").Disabled(func() bool { return p.selected.Get() == nil }).OnClick(func() { p.configure.Set(true) })
		})
	})
}

func (w *Window) renderSources(p *sourcePicker, kind stream.Source) {
	ctx, cancel := context.WithCancel(w.mediaCtx)
	ui.OnCleanup(cancel)
	message := ui.NewSignal("正在查找来源…")
	sources := ui.NewSignalFunc([]live.Source(nil), nil)
	choosing := ui.NewSignal(false)
	go func() {
		list, err := live.Sources(kind)
		w.dispatch(func() {
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil:
				message.Set(err.Error())
			case len(list) == 0:
				message.Set("未找到可用来源")
			default:
				message.Set("")
				sources.Set(list)
			}
		})
	}()
	ui.Show(func() bool { return message.Get() != "" }, func() { ui.Text(message).Style(s.TextColor(s.Palette.TextMuted)) })
	ui.Dynamic(func() {
		list := sources.Get()
		if len(list) == 0 {
			return
		}
		previews := make([]*ui.Signal[*ui.Bitmap], len(list))
		ui.Box().Style(s.Columns(s.Repeat(2, s.Fr(1))), s.Width(s.Fill), s.Gap(10)).Children(func() {
			for i := range list {
				src := &list[i]
				preview := ui.NewSignal[*ui.Bitmap](nil)
				previews[i] = preview
				choose := func() {
					p.clear()
					if src.Pick == nil {
						p.selected.Set(src)
						return
					}
					choosing.Set(true)
					go func() {
						actual, release, err := src.Pick(ctx, *src)
						w.dispatch(func() {
							if ctx.Err() != nil {
								if release != nil {
									release()
								}
								return
							}
							choosing.Set(false)
							if err != nil {
								if !errors.Is(err, context.Canceled) {
									w.notifyError("无法选择来源", err)
								}
								return
							}
							p.release = release
							p.selected.Set(&actual)
						})
					}()
				}
				ui.ButtonBase().Label(src.Name).Disabled(func() bool { return choosing.Get() || src.Minimized }).OnClick(choose).Style(s.Width(s.Fill), s.MinWidth(0), s.Height(148), s.Overflow(s.Clip), s.Radius(10), s.Background(colorRowSelectFill), s.Align(s.Center), s.Justify(s.Center), s.BorderWidth(2), s.BorderColor(colorHairline), s.Hover(s.Background(colorActiveChannelFill)), s.When(func() bool { return p.selected.Get() == src || src.Pick != nil && p.selected.Get() != nil }, s.BorderColor(s.Palette.Accent))).Children(func() {
					ui.Show(func() bool { return preview.Get() != nil }, func() { ui.Image(preview.Peek()).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill)) }, func() {
						if src.Minimized {
							ui.Text("已最小化")
						} else if kind == stream.SourceCamera {
							ui.Icon(iconCamera).Style(s.FontSize(30))
						} else {
							ui.Icon(iconShareScreen).Style(s.FontSize(30))
						}
					})
					ui.Text(src.Name).Style(s.Position(s.Absolute), s.Left(8), s.Right(8), s.Bottom(7), s.Padding(5, 8), s.Radius(6), s.SingleLine(true), s.Background(s.RGBA(0, 0, 0, 0.75)), s.TextColor(s.Hex("#ffffff")), s.FontSize(12))
				})
			}
		})
		if kind == stream.SourceCamera {
			return
		}
		go func() {
			for i, src := range list {
				if ctx.Err() != nil {
					return
				}
				if src.Minimized || src.Pick != nil {
					continue
				}
				once, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
				_ = src.Preview(once, true, func(img *image.RGBA) {
					w.dispatch(func() {
						if ctx.Err() == nil {
							previews[i].Set(ui.NewBitmap(img))
						}
					})
				})
				stop()
			}
		}()
	})
}

func liveRow(label string, controls func()) {
	ui.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Center), s.MinHeight(32)).Children(func() {
		ui.Text(label).Style(s.FontSize(13), s.FontWeight(s.Medium), s.SingleLine(true))
		ui.Spacer()
		controls()
	})
}

func streamStepper(value *ui.Signal[int], minValue, maxValue, step int, unit string) {
	ui.Button("−").Label("减少" + unit).Disabled(func() bool { return value.Get() <= minValue }).OnClick(func() { value.Set(max(minValue, value.Peek()-step)) })
	ui.Text(func() string {
		n := value.Get()
		if n == 0 {
			return "不限"
		}
		return fmt.Sprintf("%d %s", n, unit)
	}).Style(s.FontSize(13), s.FontFeatures("tnum"))
	ui.Button("+").Label("增加" + unit).Disabled(func() bool { return value.Get() >= maxValue }).OnClick(func() { value.Set(min(maxValue, value.Peek()+step)) })
}

func streamLabels(values []int) []string {
	labels := make([]string, len(values))
	for i, value := range values {
		if value == -1 {
			labels[i] = "源"
		} else {
			labels[i] = fmt.Sprint(value)
		}
	}
	return labels
}

func (w *Window) renderBroadcastSettings(p *sourcePicker) {
	src := *p.selected.Peek()
	settings := p.settings
	heightLabels := streamLabels(live.Heights)
	height := ui.NewSignal(max(0, slices.Index(live.Heights, settings.Height)))
	fps := ui.NewSignal(slices.Index(live.FrameRates, settings.FPS))
	codec := ui.NewSignal(slices.Index(live.Codecs, settings.Codec))
	kbps := ui.NewSignal(settings.Kbps)
	audio := ui.NewSignal(max(0, slices.Index(live.AudioBitrates, settings.AudioKbps)))
	limit := ui.NewSignal(settings.Limit)
	advanced := ui.NewSignal(false)
	privacy := ui.NewSignal(0)
	preset := ui.NewSignal(height.Peek())
	var getAudio func() (live.AudioMix, error)
	ui.ScrollView().Style(s.Width(s.Fill), s.MinHeight(0), s.Grow(1)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(0, 14, 8, 0)).Children(func() {
			liveRow("预设", func() {
				ui.Segmented(preset, append(heightLabels, "演示")...).OnChange(func() {
					i := preset.Peek()
					height.Set(min(i, len(live.Heights)-1))
					fps.Set(1)
					kbps.Set([]int{800, 1500, 6000, 8500, 12000, 16000, 2500}[i])
					if i == len(live.Heights) {
						fps.Set(0)
					}
				})
			})
			liveRow("视频编码", func() { ui.Segmented(codec, "H.264", "HEVC", "AV1") })
			getAudio = w.renderLiveAudio(src)
			liveRow("观看权限", func() { ui.Segmented(privacy, "公开", "需要批准") })
			ui.Divider()
			ui.ButtonBase().Style(s.Width(s.Fill), s.Height(32)).OnClick(func() { advanced.Set(!advanced.Peek()) }).Children(func() {
				ui.Text(func() string { return ternaryString(advanced.Get(), "收起高级设置", "高级设置") }).Style(s.FontWeight(s.Medium), s.TextColor(s.Palette.Accent))
			})
			ui.Show(advanced, func() {
				liveRow("分辨率", func() { ui.Segmented(height, heightLabels...) })
				liveRow("帧率", func() { ui.Segmented(fps, streamLabels(live.FrameRates)...) })
				liveRow("视频码率", func() { streamStepper(kbps, 100, 100000, 100, "Kbps") })
				liveRow("音频码率 (Kbps)", func() { ui.Segmented(audio, streamLabels(live.AudioBitrates)...) })
				liveRow("观众上限", func() { streamStepper(limit, 0, 65535, 1, "人") })
				liveRow("连接模式", func() { ui.Text("P2P") })
			})
		})
	})
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
		ui.Button("返回").Disabled(p.starting).OnClick(func() { p.configure.Set(false) })
		ui.Text(src.Name).Style(s.MinWidth(0), s.SingleLine(true), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		ui.Spacer()
		ui.PrimaryButton("开始直播").Disabled(p.starting).OnClick(func() {
			mix, err := getAudio()
			if err != nil {
				w.notifyError("无法共享音频", err)
				return
			}
			settings.Codec = live.Codecs[codec.Peek()]
			settings.Height = live.Heights[height.Peek()]
			settings.FPS = live.FrameRates[fps.Peek()]
			settings.Kbps = kbps.Peek()
			settings.AudioKbps = live.AudioBitrates[audio.Peek()]
			settings.Limit = limit.Peek()
			config := live.Config{Settings: settings, Source: src, Private: privacy.Peek() == 1, Audio: mix}
			p.starting.Set(true)
			done := p.previewDone
			go func() {
				if done != nil {
					<-done
				}
				w.dispatch(func() {
					if w.video.picker.Peek() != p {
						return
					}
					release := p.release
					if release == nil {
						release = func() {}
					}
					p.release = nil
					w.video.settings.Set(settings)
					w.video.picker.Set(nil)
					w.beginLive(&config, stream.Info{}, release)
				})
			}()
		})
	})
}

type audioSource struct {
	app      audioengine.AudioApp
	selected *ui.Signal[bool]
	db       *ui.Signal[float64]
}

func liveGain(label string, db *ui.Signal[float64]) {
	ui.Text(func() string { return gainLabel(db.Get()) }).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
	ui.StepSlider(db, muteDB, 12, 1).Label(label).Style(s.Width(130))
}

func (w *Window) renderLiveAudio(src live.Source) func() (live.AudioMix, error) {
	enabled := ui.NewSignal(false)
	mode := ui.NewSignal(0)
	master := ui.NewSignal(0.0)
	apps := ui.NewSignalFunc([]audioSource(nil), nil)
	message := ui.NewSignal("正在查找应用…")
	svc := w.audioService
	provider, _ := svc.(live.AudioProvider)
	ui.Watch(enabled.Get, func(on, _ bool) {
		if !on || svc == nil {
			return
		}
		message.Set("正在查找应用…")
		apps.Set(nil)
		ctx, cancel := context.WithCancel(w.mediaCtx)
		ui.OnCleanup(cancel)
		go func() {
			list, err := svc.AudioApps()
			w.dispatch(func() {
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					message.Set(err.Error())
					return
				}
				var rows []audioSource
				for _, app := range list {
					match := src.PID != 0 && src.PID == app.PID
					rows = append(rows, audioSource{app, ui.NewSignal(match), ui.NewSignal(0.0)})
				}
				apps.Set(rows)
				message.Set("未找到可共享音频的应用")
			})
		}()
	})
	liveRow("应用程序音频", func() {
		ui.Show(enabled, func() { ui.Segmented(mode, "所选应用", "排除所选", "全部应用") })
		ui.Switch(enabled, "").Label("共享应用音频").Disabled(provider == nil && runtime.GOOS != "windows")
	})
	ui.Show(enabled, func() {
		ui.Column().Style(s.Width(s.Fill), s.Background(colorRowSelectFill), s.Radius(9), s.Padding(9, 12), s.Gap(5)).Children(func() {
			liveRow("主音量", func() { liveGain("直播主音量", master) })
			ui.Show(func() bool { return mode.Get() != 2 || runtime.GOOS != "windows" }, func() {
				ui.Dynamic(func() {
					list := apps.Get()
					if len(list) == 0 {
						ui.Text(message).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
						return
					}
					for _, row := range list {
						ui.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Center), s.MinHeight(30)).Children(func() {
							ui.Show(func() bool { return mode.Get() != 2 }, func() { ui.Checkbox(row.selected, "").Label(row.app.Name) })
							ui.Text(row.app.Name).Style(s.SingleLine(true), s.MinWidth(0), s.Grow(1), s.FontSize(13))
							liveGain(row.app.Name+" 音量", row.db)
						})
					}
				})
			})
		})
	})
	return func() (live.AudioMix, error) {
		if !enabled.Peek() {
			return live.AudioMix{}, nil
		}
		mix := live.AudioMix{Provider: provider, Volume: linearGain(master.Peek()), System: mode.Peek() == 2 && runtime.GOOS == "windows"}
		if mix.System {
			return mix, nil
		}
		for _, row := range apps.Peek() {
			if mode.Peek() == 2 || row.selected.Peek() == (mode.Peek() == 0) {
				mix.IDs = append(mix.IDs, row.app.ID)
				mix.Gains = append(mix.Gains, linearGain(row.db.Peek()))
			}
		}
		if len(mix.IDs) == 0 {
			return mix, errors.New("请选择要共享音频的应用")
		}
		return mix, nil
	}
}
