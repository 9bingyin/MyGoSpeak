package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/live"
	"mygospeak/locales"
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
	panel.Label(locales.StreamSettings()).Style(s.Width(s.Percent(92)), s.MaxWidth(680), s.Height(s.Percent(92)), s.MaxHeight(820), s.Padding(20), s.Gap(14))
	ui.OnCleanup(func() {
		if p.release != nil {
			p.release()
		}
	})
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
		ui.Text(func() string {
			if p.configure.Get() {
				return locales.StreamSettings()
			}
			return locales.SelectSource()
		}).Style(s.FontWeight(s.Semibold), s.FontSize(18))
		ui.Spacer()
		ui.ButtonBase().Label(locales.CloseStreamSettings()).OnClick(func() { w.live.picker.Set(nil) }).Children(func() { ui.Icon(iconClose).Style(s.FontSize(18)) })
	})
	ui.Box().Style(s.AlignSelf(s.Center), s.Width(288), s.Height(162), s.Radius(10), s.Overflow(s.Clip), s.Background(s.Hex("#101116")), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
		ui.DynamicOn(p.selected.Get, func(src *live.Source) {
			if src == nil {
				ui.Text(locales.PreviewHint()).Style(s.FontSize(13), s.TextColor(s.Hex("#b8baca")))
				return
			}
			display := liveDisplay{Session: w.live.manager.NewSession()}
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
					preview := w.live.manager.NewPreviewer()
					defer preview.Close()
					err := preview.Show(ctx, *src, false, display.SetPreview)
					if err != nil && ctx.Err() == nil {
						w.dispatch(func() {
							if ctx.Err() == nil {
								w.notifyError(locales.PreviewFailed(), err)
							}
						})
					}
				}()
			})
			showLivePicture(&display, true, locales.Previewing())
		})
	})
	ui.Show(p.configure, func() { w.renderBroadcastSettings(p) }, func() {
		ui.Segmented(p.tab, locales.Applications(), locales.Screen(), locales.Camera()).OnChange(p.clear)
		ui.ScrollView().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			ui.DynamicOn(p.tab.Get, func(tab int) {
				w.renderSources(p, []stream.Source{stream.SourceWindow, stream.SourceScreen, stream.SourceCamera}[tab])
			})
		})
		ui.Row().Style(s.Align(s.Center), s.Width(s.Fill)).Children(func() {
			ui.Button(locales.Cancel()).OnClick(func() { w.live.picker.Set(nil) })
			ui.Spacer()
			ui.PrimaryButton(locales.Next()).Disabled(func() bool { return p.selected.Get() == nil }).OnClick(func() { p.configure.Set(true) })
		})
	})
}

func (w *Window) renderSources(p *sourcePicker, kind stream.Source) {
	ctx, cancel := context.WithCancel(w.mediaCtx)
	ui.OnCleanup(cancel)
	choosing := ui.NewSignal(false)
	loadLiveOptions(locales.FindingSources(), errorText, func(ctx context.Context) ([]live.Source, error) {
		return w.live.manager.Sources(ctx, kind)
	}, func(list []live.Source) {
		if len(list) == 0 {
			ui.Text(locales.NoSources()).Style(s.TextColor(s.Palette.TextMuted))
			return
		}
		thumbnails := w.live.manager.NewPreviewer()
		ui.OnCleanup(func() { go thumbnails.Close() })
		ui.Box().Style(s.Columns(s.Repeat(2, s.Fr(1))), s.Width(s.Fill), s.Gap(10)).Children(func() {
			for i := range list {
				src := &list[i]
				preview := ui.NewSignal[*ui.Bitmap](nil)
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
									w.notifyError(locales.SourceFailed(), err)
								}
								return
							}
							p.release = release
							p.selected.Set(&actual)
						})
					}()
				}
				card := ui.ButtonBase().Label(src.Name).Disabled(func() bool { return choosing.Get() || src.Minimized }).OnClick(choose).Style(s.Width(s.Fill), s.MinWidth(0), s.Height(148), s.Overflow(s.Clip), s.Radius(10), s.Background(colorRowSelectFill), s.Align(s.Center), s.Justify(s.Center), s.BorderWidth(2), s.BorderColor(colorHairline), s.Hover(s.Background(colorActiveChannelFill)), s.When(func() bool { return p.selected.Get() == src || src.Pick != nil && p.selected.Get() != nil }, s.BorderColor(s.Palette.Accent))).Children(func() {
					ui.Show(func() bool { return preview.Get() != nil }, func() { ui.Image(preview.Peek()).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill)) }, func() {
						if src.Minimized {
							ui.Text(locales.Minimized())
						} else if kind == stream.SourceCamera {
							ui.Icon(iconCamera).Style(s.FontSize(30))
						} else {
							ui.Icon(iconShareScreen).Style(s.FontSize(30))
						}
					})
					ui.Text(src.Name).Style(s.Position(s.Absolute), s.Left(8), s.Right(8), s.Bottom(7), s.Padding(5, 8), s.Radius(6), s.SingleLine(true), s.Background(s.RGBA(0, 0, 0, 0.75)), s.TextColor(s.Hex("#ffffff")), s.FontSize(12))
				})
				if kind != stream.SourceCamera && !src.Minimized && src.Pick == nil {
					w.loadThumbnail(ctx, thumbnails, card, src, preview)
				}
			}
		})
	})
}

func (w *Window) loadThumbnail(ctx context.Context, thumbnails *live.Previewer, card ui.Element, src *live.Source, preview *ui.Signal[*ui.Bitmap]) {
	visible := card.InView(ui.InViewOptions{})
	hidden := ui.Current().WindowHidden()
	ui.Watch(func() bool { return visible.Get() && !hidden.Get() }, func(on, _ bool) {
		if !on {
			preview.Set(nil)
			return
		}
		if preview.Peek() != nil {
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		ui.OnCleanup(cancel)
		go func() {
			_ = thumbnails.Show(ctx, *src, true, func(frame *live.Frame) {
				yuv := yuvImage(frame)
				w.dispatch(func() {
					if ctx.Err() == nil {
						bm := ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 1, 1)))
						bm.UpdateYUV(yuv)
						preview.Set(bm)
					}
				})
			})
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

func liveChoice(selected *ui.Signal[int], label string, labels [2]string, icons [2]*ui.SVG) {
	parts := ui.SegmentedBase(selected)
	parts.Group.Label(label).Style(
		s.Direction(s.Horizontal), s.Padding(3), s.Gap(2), s.Radius(10), s.Background(colorRowSelectFill),
	).Children(func() {
		for i, name := range labels {
			parts.Segment().Label(name).Style(
				s.Padding(6, 12), s.Radius(7), s.Gap(6), s.Align(s.Center), controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
				s.Checked(s.Background(colorActiveChannelFill), s.TextColor(s.Palette.Accent)),
			).Children(func() {
				ui.Icon(icons[i]).Style(s.FontSize(15))
				ui.Text(name).Style(s.FontSize(13), s.FontWeight(s.Medium))
			})
		}
	})
}

func streamLabels(values []int) []string {
	labels := make([]string, len(values))
	for i, value := range values {
		if value == -1 {
			labels[i] = locales.Source()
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
	codec := ui.NewSignal(slices.Index(live.PublishCodecs, settings.Codec))
	kbps := ui.NewSignal(float64(settings.Kbps))
	audio := ui.NewSignal(max(0, slices.Index(live.AudioBitrates, settings.AudioKbps)))
	limit := ui.NewSignal(float64(settings.Limit))
	advanced := ui.NewSignal(false)
	privacy := ui.NewSignal(0)
	preset := ui.NewSignal(-1)
	ui.Watch(func() int {
		for i, v := range live.Presets {
			if live.Heights[height.Get()] == v.Height && live.FrameRates[fps.Get()] == v.FPS && int(kbps.Get()) == v.Kbps {
				return i
			}
		}
		return -1
	}, func(index, _ int) { preset.Set(index) })
	var getAudio func() (live.AudioMix, error)
	ui.ScrollView().Style(s.Width(s.Fill), s.MinHeight(0), s.Grow(1)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.Padding(0, 12, 8, 0), panelMotion).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				ui.Text(locales.Quality()).Style(s.FontWeight(s.Semibold), s.FontSize(14))
				ui.Spacer()
				ui.Show(func() bool { return preset.Get() < 0 }, func() {
					ui.Text(func() string {
						return locales.CustomQuality(heightLabels[height.Get()], live.FrameRates[fps.Get()], int(kbps.Get()))
					}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				})
			})
			cards := ui.SegmentedBase(preset)
			cards.Group.Label(locales.QualityPreset()).Style(s.Width(s.Fill), s.Direction(s.Horizontal), s.Gap(10)).OnChange(func() {
				v := live.Presets[preset.Peek()]
				height.Set(slices.Index(live.Heights, v.Height))
				fps.Set(slices.Index(live.FrameRates, v.FPS))
				kbps.Set(float64(v.Kbps))
			}).Children(func() {
				for _, v := range live.Presets {
					name := fmt.Sprintf("%dp", v.Height)
					if v.Height == -1 {
						name = locales.Source()
					}
					cards.Segment().Label(fmt.Sprintf("%s · %d fps", name, v.FPS)).Style(
						s.Width(0), s.Grow(1), s.Height(64), s.Direction(s.Vertical), s.Align(s.Center), s.Justify(s.Center), s.Gap(4),
						s.Background(colorRowHoverSoft), s.Radius(10), s.BorderWidth(1), s.BorderColor(colorHairline), controlMotion,
						s.Hover(s.Y(-1), s.Background(colorRowSelectFill)), s.Pressed(s.Scale(0.98)),
						s.Checked(s.Background(colorActiveChannelFill), s.BorderColor(s.Palette.Accent), s.TextColor(s.Palette.Accent)),
					).Children(func() {
						ui.Text(name).Style(s.FontWeight(s.Semibold), s.FontSize(16))
						ui.Textf("%d fps · %g Mbps", v.FPS, float64(v.Kbps)/1000).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					})
				}
			})
			getAudio = renderLiveAudio(src.Kind, func(ctx context.Context) ([]live.AudioApp, error) {
				return w.live.manager.AudioApps(ctx, src)
			})
			liveRow(locales.Access(), func() {
				liveChoice(privacy, locales.Access(), [2]string{locales.Public(), locales.Approval()}, [2]*ui.SVG{iconGlobe, iconLock})
			})
			ui.Divider()
			details := ui.CollapsibleBase(advanced)
			details.Trigger.Label(locales.Advanced()).Style(
				s.Width(s.Fill), s.Height(34), s.Gap(8), s.Radius(8), s.Padding(0, 8), controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
			).Children(func() {
				ui.Icon(iconSettings).Style(s.FontSize(16))
				ui.Text(locales.Advanced()).Style(s.FontWeight(s.Medium), s.FontSize(13))
				ui.Spacer()
				ui.Icon(iconChevronDown).Style(s.FontSize(15), chevronMotion, s.When(advanced.Get, s.Rotate(180)))
			})
			details.Panel(func(panel ui.Element) {
				panel.Style(
					s.Width(s.Fill), s.Gap(10), s.Padding(12), s.Background(colorRowHoverSoft), s.Radius(10),
					ui.Animate(&ui.Transition{Animation: quickMotion}), s.Enter(s.Collapse(true)), s.Exit(s.Collapse(true)),
				)
				liveRow(locales.Codec(), func() { ui.Segmented(codec, "H.264", "HEVC", "AV1") })
				liveRow(locales.Resolution(), func() { ui.Segmented(height, heightLabels...) })
				liveRow(locales.FrameRate(), func() { ui.Segmented(fps, streamLabels(live.FrameRates)...) })
				liveRow(locales.VideoKbps(), func() {
					ui.NumberInput(kbps, 100, 100000, 100).Label(locales.VideoBitrate())
				})
				liveRow(locales.AudioKbps(), func() { ui.Segmented(audio, streamLabels(live.AudioBitrates)...) })
				liveRow(locales.ViewerLimit(), func() {
					ui.Show(func() bool { return limit.Get() == 0 }, func() { ui.Badge(locales.Unlimited()) })
					ui.NumberInput(limit, 0, 65535, 1).Label(locales.ViewerLimit()).Tooltip(locales.ZeroUnlimited())
				})
				liveRow(locales.ConnectionMode(), func() {
					ui.Row().Tooltip(locales.DirectHint()).Style(
						s.Background(colorRowSelectFill), s.Radius(8), s.Padding(6, 12), s.Align(s.Center), s.Gap(6),
					).Children(func() {
						ui.Icon(iconPeers).Style(s.FontSize(16))
						ui.Text(locales.DirectP2P()).Style(s.FontSize(13))
					})
				})
			})
		})
	})
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
		ui.Button(locales.Back()).Disabled(p.starting).OnClick(func() { p.configure.Set(false) })
		ui.Text(src.Name).Style(s.MinWidth(0), s.SingleLine(true), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		ui.Spacer()
		ui.PrimaryButton(locales.StartStream()).Disabled(p.starting).OnClick(func() {
			mix, err := getAudio()
			if err != nil {
				w.notifyError(locales.CannotShareAudio(), err)
				return
			}
			settings.Codec = live.PublishCodecs[codec.Peek()]
			settings.Height = live.Heights[height.Peek()]
			settings.FPS = live.FrameRates[fps.Peek()]
			settings.Kbps = int(kbps.Peek())
			settings.AudioKbps = live.AudioBitrates[audio.Peek()]
			settings.Limit = int(limit.Peek())
			config := live.Config{Settings: settings, Source: src, Private: privacy.Peek() == 1, Audio: mix}
			p.starting.Set(true)
			done := p.previewDone
			go func() {
				if done != nil {
					<-done
				}
				w.dispatch(func() {
					if w.live.picker.Peek() != p {
						return
					}
					release := p.release
					if release == nil {
						release = func() {}
					}
					p.release = nil
					w.live.settings.Set(settings)
					w.live.picker.Set(nil)
					w.beginLive(&config, stream.Info{}, release)
				})
			}()
		})
	})
}

type audioSource struct {
	app      live.AudioApp
	selected *ui.Signal[bool]
	db       *ui.Signal[float64]
}

func liveGain(label string, db *ui.Signal[float64]) {
	ui.Text(func() string { return gainLabel(db.Get()) }).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
	ui.StepSlider(db, muteDB, 12, 1).Label(label).Style(s.Width(130))
}

func renderLiveAudio(kind stream.Source, fetch func(context.Context) ([]live.AudioApp, error)) func() (live.AudioMix, error) {
	enabled := ui.NewSignal(true)
	initialMode := 0
	if kind == stream.SourceScreen {
		initialMode = 1
	}
	mode := ui.NewSignal(initialMode)
	master := ui.NewSignal(0.0)
	var apps []audioSource
	liveRow(locales.ApplicationAudio(), func() {
		ui.Show(enabled, func() {
			liveChoice(mode, locales.AudioSource(), [2]string{locales.SelectedApps(), locales.AllApps()}, [2]*ui.SVG{iconMusic, iconVolume})
		})
		ui.Switch(enabled, "").Label(locales.ShareAppAudio())
	})
	ui.Column().Style(
		s.Width(s.Fill), s.Background(colorRowHoverSoft), s.Radius(10), s.Padding(8, 12), s.Gap(5),
		ui.Animate(&ui.Transition{Animation: quickMotion}), s.Collapse(func() bool { return !enabled.Get() }),
	).Children(func() {
		ui.Box().Style(s.Width(s.Fill), s.Padding(0, 10, 0, 0)).Children(func() {
			liveRow(locales.MasterGain(), func() { liveGain(locales.StreamMaster(), master) })
		})
		var refresh func()
		var previous map[string]audioSource
		var revision uint64
		edited := false
		refresh = loadLiveOptions(locales.FindingApps(), errorText, fetch, func(list []live.AudioApp) {
			revision++
			current := revision
			ui.OnCleanup(func() {
				if revision == current {
					apps = nil
				}
			})
			rows := make([]audioSource, 0, len(list))
			byID := make(map[string]audioSource, len(list))
			for _, app := range list {
				row, found := previous[app.ID]
				row.app = app
				if !found {
					row.db = ui.NewSignal(0.0)
				}
				if !found || !edited {
					row.selected = ui.NewSignal(app.Recommended && !edited)
				}
				byID[app.ID] = row
				rows = append(rows, row)
			}
			apps, previous = rows, byID
			ui.Show(func() bool { return mode.Get() == 0 }, func() {
				ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.Show(func() bool {
						return !slices.ContainsFunc(rows, func(a audioSource) bool { return a.selected.Get() })
					}, func() {
						ui.Text(locales.ChooseApps()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					})
					ui.Spacer()
					ui.Button(locales.Refresh()).OnClick(refresh)
				})
			})
			ui.Show(func() bool { return mode.Get() == 0 || runtime.GOOS != "windows" }, func() {
				if len(rows) == 0 {
					return
				}
				ui.Divider()
				ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(128)).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.Padding(0, 10, 0, 0)).Children(func() {
						for _, row := range rows {
							ui.Row().Style(
								s.Width(s.Fill), s.Gap(10), s.Align(s.Center), s.Height(32), s.Radius(6),
								s.Hover(s.Background(colorRowSelectFill)),
							).Children(func() {
								ui.Show(func() bool { return mode.Get() == 0 }, func() {
									ui.Checkbox(row.selected, row.app.Name).OnChange(func() { edited = true }).Style(s.FontSize(13), s.Width(0), s.Grow(1), s.Overflow(s.Clip))
								}, func() {
									ui.Text(row.app.Name).Style(s.SingleLine(true), s.MinWidth(0), s.Grow(1), s.FontSize(13))
								})
								liveGain(locales.AppGain(row.app.Name), row.db)
							})
						}
					})
				})
			})
		})
	})
	return func() (live.AudioMix, error) {
		if !enabled.Peek() {
			return live.AudioMix{}, nil
		}
		all := mode.Peek() == 1
		mix := live.AudioMix{Volume: linearGain(master.Peek()), System: all && runtime.GOOS == "windows"}
		if mix.System {
			return mix, nil
		}
		mix.Dynamic = all
		for _, row := range apps {
			if all || row.selected.Peek() {
				mix.IDs = append(mix.IDs, row.app.ID)
				mix.Gains = append(mix.Gains, linearGain(row.db.Peek()))
			}
		}
		if !mix.Enabled() {
			return mix, errors.New(locales.SelectAudioApps())
		}
		return mix, nil
	}
}
