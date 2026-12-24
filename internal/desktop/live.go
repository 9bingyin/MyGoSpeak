package desktop

import (
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/locales"
)

func (w *Window) renderLiveDialogs() {
	ui.DialogFor(w.live.picker, func(p *sourcePicker, panel ui.Element) { w.renderSourcePicker(p, panel) })
	ui.DialogFor(w.live.pending, func(req *watchRequest, panel ui.Element) {
		panel.Label(locales.WatchRequest()).MaterialFunc(w.panelGlass).Style(s.Width(350), s.Gap(18))
		ui.Text(locales.RequestFrom(req.name)).Style(s.SingleLine(true))
		yes := false
		ui.OnCleanup(func() {
			select {
			case req.response <- yes:
			default:
			}
		})
		ui.Row().Style(s.Gap(8)).Children(func() {
			ui.Spacer()
			ui.Button(locales.Deny()).OnClick(func() { w.live.pending.Set(nil) })
			ui.Button(locales.Allow()).OnClick(func() { yes = true; w.live.pending.Set(nil) })
		})
	})
}

func (w *Window) renderStreamButtons() {
	ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Padding(0, 10, 10, 10), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline)).Children(func() {
		button := func(camera bool, label string, idle, sharing *ui.SVG, rise, tilt float32) {
			active := func() bool {
				session := w.live.current.Get()
				return session != nil && session.publishing && (session.config.Get().Source.Kind == stream.SourceCamera) == camera
			}
			disabled := func() bool {
				snap := w.snapshot.Get()
				session := w.live.current.Get()
				return !snap.StreamP2P || snap.Reconnecting || snap.Status != ts.StatusConnected || snap.SelfChannelID == 0 || session != nil && !active()
			}
			tip := func() string {
				if !w.snapshot.Get().StreamP2P {
					return locales.NoP2P()
				}
				if active() {
					return locales.StopStream()
				}
				if disabled() {
					return locales.StopFirst()
				}
				return label
			}
			btn := ui.ButtonBase().Group().Label(label).Tooltip(tip).Disabled(disabled).OnClick(func() {
				if active() {
					w.stopLive()
					return
				}
				w.live.picker.Set(newSourcePicker(camera, w.live.settings.Peek()))
			}).Style(
				controlMotion, s.Grow(1), s.Height(32), s.Radius(7), s.Align(s.Center), s.Justify(s.Center),
				s.Background(colorRowSelectFill), s.Hover(s.Background(colorActiveChannelFill)),
				s.When(disabled, s.Opacity(0.45)), s.When(active, s.Background(colorOnlineGreen.Alpha(0.16))),
			)
			btn.Children(func() {
				ui.Icon(func() *ui.SVG {
					if active() {
						return sharing
					}
					return idle
				}).ContentTransition(ui.ContentTransition{Animation: quickMotion}).Style(
					s.TextColor(s.Palette.TextMuted), s.GroupHover(s.TextColor(s.Palette.Text)),
					s.When(active, s.TextColor(colorOnlineGreen), s.GroupHover(s.TextColor(colorOnlineGreen))),
					dockIconMotion(btn, rise, tilt),
				)
			})
			ui.Show(active, func() { w.renderStreamMenu(w.live.current.Peek(), nil) })
		}
		button(true, locales.StartCamera(), iconCameraOff, iconCamera, 1, 12)
		button(false, locales.ShareScreen(), iconShareScreen, iconScreenStop, 2, -3)
	})
}

func (w *Window) renderStreamMenu(session *liveSession, open *ui.Signal[bool]) {
	ui.ButtonBase().Label(locales.StreamSettings()).Tooltip(locales.StreamSettings()).Style(
		s.Width(24), s.Height(30), s.Align(s.Center), s.Justify(s.Center), s.Radius(6),
		s.Background(colorOnlineGreen.Alpha(0.13)), s.Hover(s.Background(colorOnlineGreen.Alpha(0.25))),
	).Children(func() { ui.Icon(iconChevronDown).Style(s.Rotate(180), s.FontSize(15), s.TextColor(colorOnlineGreen)) }).PopoverMenuButton(func(m *ui.Menu) {
		m.Item(locales.StopStream()).Danger().OnClick(func() {
			if w.live.current.Peek() == session {
				w.stopLive()
			}
		})
		m.Item(locales.ChangeStream()).Disabled(!session.ready.Peek() || session.changing.Peek()).OnClick(func() {
			if w.live.current.Peek() != session || session.changing.Peek() {
				return
			}
			c := session.config.Peek()
			p := newSourcePicker(c.Source.Kind == stream.SourceCamera, c.Settings)
			if c.Source.Kind == stream.SourceScreen {
				p.tab.Set(1)
			}
			p.editing = session
			p.selected.Set(&c.Source)
			p.configure.Set(true)
			w.live.picker.Set(p)
		})
	}, ui.PopoverMenuButtonOptions{Open: open})
}

func (w *Window) watchStream(id stream.ID) {
	snap := w.snapshot.Peek()
	for _, info := range snap.Streams {
		if info.ID != id {
			continue
		}
		if current := w.live.current.Peek(); current != nil {
			if current.publishing && info.ClientID != snap.SelfID {
				w.notifyError(locales.CannotWatch(), errors.New(locales.StopFirst()))
				return
			}
			if current.publishing || current.streamID == info.ID {
				w.live.expanded.Set(true)
				return
			}
		}
		if info.ClientID != snap.SelfID {
			w.beginLive(nil, info)
		}
		return
	}
}

func (w *Window) renderLiveBadge(id ts.ClientID) {
	lookup := func() stream.ID {
		for _, info := range w.snapshot.Get().Streams {
			if info.ClientID == id {
				return info.ID
			}
		}
		return ""
	}
	ui.Show(func() bool { return lookup() != "" }, func() {
		ui.ButtonBase().Label(locales.WatchStream()).Tooltip(locales.WatchStream()).OnClick(func() {
			w.watchStream(lookup())
		}).Style(s.Radius(5), s.Background(colorMutedIcon), s.Padding(2, 5), s.NoShrink(true)).Children(func() {
			ui.Text(locales.Live()).Style(s.TextColor(s.Palette.Background), s.FontSize(10), s.FontWeight(s.Semibold))
		})
	})
}

// Only the newest frame reaches the UI. An inactive publisher pauses preview IPC.
func showLivePicture(d *liveDisplay, local bool, empty string) *ui.Signal[int] {
	c := ui.Current()
	hidden, active := c.WindowHidden(), c.WindowActive()
	paused := func() bool { return hidden.Get() || local && !active.Get() }
	height := ui.NewSignal(0)
	ui.OnCleanup(func() {
		d.Paused.Store(true)
		d.ClearFrames()
	})
	ui.Watch(paused, func(p, _ bool) {
		d.Paused.Store(p)
		if p {
			d.ClearFrames()
			height.Set(0)
		}
	})
	// Drop borrowed planes and shared textures when the view pauses.
	ui.Show(func() bool { return !paused() }, func() {
		var picture livePicture
		frameGen := ui.NewSignal(uint64(0))
		var renderer livePictureRenderer
		unsubscribe := d.OnFrame(c.Post, func() {
			if d.ConsumeFrame(picture.update) {
				height.Set(picture.height)
				frameGen.Set(frameGen.Peek() + 1)
			}
		})
		ui.OnCleanup(func() {
			unsubscribe()
			renderer.reset()
		})
		ui.Show(func() bool { return height.Get() > 0 }, func() {
			box := ui.Box().Role(ui.RoleImage).Style(s.Width(s.Fill), s.Height(s.Fill))
			ui.Effect(func() {
				frameGen.Get()
				box.Repaint()
			})
			box.Draw(func(p *ui.Painter, r ui.Rect) {
				if picture.shared != nil && !p.Accelerated() {
					d.DisableTextures()
					return
				}
				renderer.draw(p, r, picture, frameGen.Peek())
			})
		}, func() { ui.Text(empty).Style(s.TextColor(s.Palette.TextMuted), s.FontSize(13)) })
	})
	return height
}

func (w *Window) renderLiveStage() {
	ui.DynamicOn(w.live.current.Get, func(session *liveSession) {
		if session == nil {
			return
		}
		expanded := w.live.expanded
		fullscreen := w.live.fullscreen
		collapse := func() { fullscreen.Set(false); expanded.Set(false) }
		ui.Watch(fullscreen.Get, func(full, _ bool) {
			if !full {
				return
			}
			win := mygo.FocusedWindow()
			if win == nil || win.IsFullScreen() {
				return
			}
			off := win.OnLeaveFullScreen(func() { w.dispatch(func() { fullscreen.Set(false) }) })
			win.SetFullScreen(true)
			ui.OnCleanup(func() { off(); win.SetFullScreen(false) })
		})
		ui.Shortcut(0, ui.KeyEscape, func() {
			if fullscreen.Peek() {
				fullscreen.Set(false)
			} else {
				collapse()
			}
		})
		c := ui.Current()
		active := c.WindowActive()
		mic := w.microphoneControl()
		// The dock and the stage share devices, not popover anchors.
		mic.device.popoverOpen = ui.NewSignal(false)
		dragging := ui.NewSignal(false)
		menuOpen := ui.NewSignal(false)
		visible := ui.NewSignal(true)
		activity := ui.NewSignal(0)
		wake := func() { activity.Set(activity.Peek() + 1) }
		ui.WatchFunc(func() bool {
			activity.Get()
			expanded.Get()
			fullscreen.Get()
			return mic.device.popoverOpen.Get() || menuOpen.Get() || dragging.Get()
		}, func(busy, _ bool) {
			visible.Set(true)
			if !busy {
				ui.OnCleanup(c.After(3*time.Second, func() { visible.Set(false) }))
			}
		}, nil)

		ui.Box().Label(locales.LiveStage()).OnPointerMove(func(_, _ float32) { wake() }).OnKey(func(ui.KeyEvent) bool {
			wake()
			return false
		}).Style(
			s.Position(s.Absolute), s.Right(16), s.Bottom(80), s.Width(320), s.Height(180),
			s.Overflow(s.Clip), s.Radius(12), s.Background(colorContentBg), s.Align(s.Center), s.Justify(s.Center),
			s.When(expanded, s.Right(0), s.Bottom(0), s.Width(s.Fill), s.Height(s.Fill), s.Radius(0)),
		).Children(func() {
			height := showLivePicture(&session.display, session.publishing, locales.ConnectingStream())
			ui.Show(func() bool { return !active.Get() && session.publishing && session.ready.Get() }, func() {
				ui.Column().Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill), s.Background(colorContentBg), s.Align(s.Center), s.Justify(s.Center), s.Gap(5)).Children(func() {
					ui.Text(locales.StillStreaming()).Style(s.FontWeight(s.Semibold))
					ui.Text(locales.PreviewPaused()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				})
			})
			ui.ButtonBase().Label(func() string { return ternaryString(expanded.Get(), locales.ShowControls(), locales.ExpandStream()) }).
				OnFocus(func(focused bool) {
					if focused {
						wake()
					}
				}).
				OnClick(func() {
					expanded.Set(true)
					wake()
				}).Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill))
			ui.Show(visible, func() {
				ui.DynamicOn(expanded.Get, func(large bool) {
					session.renderLiveHeader(large, height, collapse)
					w.renderLiveControls(session, large, mic, dragging, menuOpen)
				})
			})
		})
	})
}

var liveHeaderShade = ui.GradientFill(ui.LinearGradient{From: colorContentBg.Alpha(0.94), To: colorContentBg.Alpha(0), Start: 0.55, End: 1, Angle: 180})

func (session *liveSession) renderLiveHeader(large bool, height *ui.Signal[int], collapse func()) {
	header := ui.Row().Style(
		s.Position(s.Absolute), s.Top(0), s.Left(0), s.Width(s.Fill), s.Padding(8, 12, 24),
		s.Align(s.Center), s.Gap(8), liveHeaderShade, dockTextMotion(-4),
	)
	if large && runtime.GOOS == "windows" {
		bar := ui.Current().TitleBar()
		header.DragWindow().Style(s.PaddingRight(func() float32 { return 12 + bar.Get().Right }))
	}
	header.Children(func() {
		if large {
			viewerButton(locales.BackToChat(), iconChevronLeft, collapse)
		}
		ui.Text(func() string {
			if session.publishing {
				return session.config.Get().Source.Name
			}
			return session.title
		}).TooltipTruncated().Style(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true), s.MinWidth(0), s.Grow(1))
		ui.Row().Style(s.NoShrink(true), s.Radius(5), s.Overflow(s.Clip), s.FontWeight(s.Semibold), s.FontSize(12)).Children(func() {
			ui.Show(func() bool { return height.Get() > 0 }, func() {
				ui.Text(func() string {
					if session.publishing {
						return fmt.Sprintf("%dp %d FPS", height.Get(), session.config.Get().FPS)
					}
					return fmt.Sprintf("%dp", height.Get())
				}).Style(s.Background(colorElevatedBg.Alpha(0.94)), s.Padding(2, 6))
			})
			ui.Text(func() string {
				if session.publishing && !session.ready.Get() {
					return locales.Preparing()
				}
				return locales.Live()
			}).Style(s.Background(colorMutedIcon), s.TextColor(colorContentBg), s.Padding(2, 6))
		})
	})
}

var liveControlGroup = s.Of(
	s.Background(colorElevatedBg.Alpha(0.93)), s.Radius(12), s.Padding(5), s.Align(s.Center),
	s.BorderWidth(1), s.BorderColor(colorHairline),
)

func (w *Window) renderLiveControls(session *liveSession, large bool, mic dockAudioControlConfig, dragging, menuOpen *ui.Signal[bool]) {
	controls := func() ui.Material {
		return w.glassMaterial(glass.Glass{Style: glass.Clear, Tint: colorElevatedBg.Alpha(0.86)})
	}
	ui.Row().Style(
		s.Position(s.Absolute), s.Bottom(8), s.When(w.live.expanded, s.Bottom(18)),
		s.Width(s.Fill), s.Justify(s.Center), s.Gap(10), liveControlsMotion,
	).Children(func() {
		if large {
			ui.Row().MaterialFunc(controls).Style(liveControlGroup).Children(func() { w.renderDockAudioControl(mic) })
		}
		ui.Row().MaterialFunc(controls).Style(liveControlGroup, s.Gap(4)).Children(func() {
			if session.publishing {
				viewerAction(locales.StopStream(), w.stopLive).Style(
					s.Width(38), s.Radius(8), s.Background(colorOnlineGreen.Alpha(0.13)), s.Hover(s.Background(colorOnlineGreen.Alpha(0.25))),
				).Children(func() {
					ui.Icon(func() *ui.SVG {
						if session.config.Get().Source.Kind == stream.SourceCamera {
							return iconCameraOff
						}
						return iconScreenStop
					}).Style(s.FontSize(20), s.TextColor(colorOnlineGreen))
				})
				w.renderStreamMenu(session, menuOpen)
			} else {
				vol := ui.NewSignal(float64(session.display.Volume.Load()))
				ui.Icon(iconVolume).Style(s.FontSize(16), s.MarginLeft(6))
				ui.Slider(vol, 0, 150).Label(locales.StreamVolume()).Style(s.Width(84), s.Margin(0, 6)).OnPress(dragging.Set).
					OnChange(func() { session.display.Volume.Store(int32(vol.Peek())) })
				viewerButton(locales.StopWatching(), iconClose, w.stopLive)
			}
			if large {
				ui.DynamicOn(w.live.fullscreen.Get, func(on bool) {
					if on {
						viewerButton(locales.ExitFullscreen(), iconContract, func() { w.live.fullscreen.Set(false) })
					} else {
						viewerButton(locales.Fullscreen(), iconExpand, func() { w.live.fullscreen.Set(true) })
					}
				})
			} else {
				viewerButton(locales.ExpandVideo(), iconExpand, func() { w.live.expanded.Set(true) })
			}
		})
	})
}
