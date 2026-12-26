package desktop

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/live"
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
			ui.Row().Style(
				controlMotion, s.Grow(1), s.Height(32), s.Radius(8), s.Align(s.Center),
				s.Background(colorRowSelectFill),
				s.When(disabled, s.Opacity(0.45)),
				s.When(active, s.Background(colorOnlineGreen.Alpha(0.16))),
			).Children(func() {
				btn := ui.ButtonBase().Group().Label(label).Tooltip(tip).Disabled(disabled).OnClick(func() {
					if active() {
						w.stopLive()
						return
					}
					w.closeDialogs()
					w.live.picker.Set(newSourcePicker(camera, w.live.settings.Peek()))
				}).Style(
					controlMotion, s.Grow(1), s.Height(s.Fill), s.Radius(8), s.Align(s.Center), s.Justify(s.Center),
					s.Hover(s.Background(colorActiveChannelFill)),
					s.When(active, s.Radius(8, 0, 0, 8), s.Hover(s.Background(colorOnlineGreen.Alpha(0.24)))),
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
				ui.Show(active, func() {
					ui.Box().Style(s.Width(1), s.Height(16), s.Background(colorOnlineGreen.Alpha(0.3)))
					w.renderStreamMenu(w.live.current.Peek(), nil)
				})
			})
		}
		button(true, locales.StartCamera(), iconCameraOff, iconCamera, 1, 12)
		button(false, locales.ShareScreen(), iconShareScreen, iconScreenStop, 2, -3)
	})
}

func (w *Window) renderStreamMenu(session *liveSession, open *ui.Signal[bool]) {
	if open == nil {
		open = ui.NewSignal(false)
	}
	ui.ButtonBase().Label(locales.StreamSettings()).Tooltip(locales.StreamSettings()).Style(
		s.Width(20), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Radius(0, 8, 8, 0), controlMotion,
		s.Hover(s.Background(colorOnlineGreen.Alpha(0.24))),
		s.When(open, s.Background(colorOnlineGreen.Alpha(0.24))),
	).Children(func() {
		ui.Icon(iconChevronDown).Style(
			s.FontSize(11), s.TextColor(colorOnlineGreen), chevronMotion,
			s.When(open, s.Rotate(180)),
		)
	}).PopoverMenuButton(func(m *ui.Menu) {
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
			w.closeDialogs()
			w.live.picker.Set(p)
		})
	}, ui.PopoverMenuButtonOptions{
		Open:      open,
		Placement: ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8},
		Panel:     s.Of(panelMotion, popoverSurface, s.Padding(5)),
	})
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

const (
	livePreviewHeight = 180
	livePreviewInset  = 16
)

func (l *liveController) collapse() {
	if session := l.current.Peek(); session != nil {
		session.statsOpen.Set(false)
	}
	l.fullscreen.Set(false)
	l.expanded.Set(false)
}

func (w *Window) renderLiveStage() {
	ui.DynamicOn(w.live.current.Get, func(session *liveSession) {
		if session == nil {
			return
		}
		if session.publishing && runtime.GOOS == "windows" {
			ui.OnCleanup(mygo.Power.OnResume(session.display.SystemResumed))
		}
		expanded := w.live.expanded
		fullscreen := w.live.fullscreen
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
			if w.live.statsEnabled.Peek() && session.statsOpen.Peek() {
				session.statsOpen.Set(false)
			} else if fullscreen.Peek() {
				fullscreen.Set(false)
			} else {
				w.live.collapse()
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

		stage := ui.Box().Label(locales.LiveStage()).OnPointerMove(func(_, _ float32) { wake() }).OnKey(func(ui.KeyEvent) bool {
			wake()
			return false
		}).Style(
			s.Position(s.Absolute), s.Right(livePreviewInset), s.Bottom(w.chatOverlayBottom), s.Width(320), s.Height(livePreviewHeight),
			s.Overflow(s.Clip), s.Radius(12), s.Background(s.RGB(0, 0, 0)), s.Align(s.Center), s.Justify(s.Center),
			s.When(expanded, s.Right(0), s.Bottom(0), s.Width(s.Fill), s.Height(s.Fill), s.Radius(0)),
		)
		stage.Children(func() {
			var height *ui.Signal[int]
			ui.Themed(ui.DarkTheme()).Style(
				s.Background(s.Transparent), s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Gap(5),
			).Children(func() {
				height = showLivePicture(&session.display, session.publishing, locales.ConnectingStream())
				ui.Show(func() bool { return session.reconnecting.Get() || session.audioLost.Get() }, func() {
					ui.Text(func() string {
						return ternaryString(session.reconnecting.Get(), locales.Reconnecting(), locales.StreamAudioLost())
					}).Style(
						s.Position(s.Absolute), s.Top(44), s.Padding(4, 10), s.Radius(6),
						s.Background(s.RGBA(0, 0, 0, 0.8)), s.TextColor(s.RGB(255, 255, 255)), s.FontSize(12))
				})
				ui.Show(func() bool { return !active.Get() && session.publishing && session.ready.Get() }, func() {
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
					w.renderLiveHeader(session, large, height)
					w.renderLiveControls(session, large, mic, dragging, menuOpen)
				})
			})
			ui.Show(func() bool { return w.live.statsEnabled.Get() && expanded.Get() && session.statsOpen.Get() }, func() { w.renderStreamStats(session, stage.Size()) })
		})
	})
}

var liveHeaderShade = ui.GradientFill(ui.LinearGradient{From: s.RGBA(0, 0, 0, 0.75), To: s.Transparent, Start: 0.55, End: 1, Angle: 180})

const liveTitleGap = 8

var liveTitleStyle = s.Of(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true), s.MinWidth(0), s.Grow(1))

func (w *Window) viewerName(v liveViewer) string {
	if m, ok := w.serverView.Get().Client(v.id); ok && m.Nickname != "" {
		return m.Nickname
	}
	if v.name != "" {
		return v.name
	}
	return fmt.Sprintf("#%d", v.id)
}

func (w *Window) renderPublishTitle(session *liveSession, available ui.Reader[ui.Size]) {
	c := ui.Current()
	title := func() string { return session.config.Get().Source.Name }
	ui.Text(title).TooltipTruncated().Style(liveTitleStyle)

	viewers := session.viewers
	const diameter, step, padding = 24, 17, 5
	badgeStyle := s.Of(s.FontSize(11), s.FontWeight(s.Semibold), s.SingleLine(true))
	badge := func(n int) string { return "+" + strconv.Itoa(n) }
	badgeWidth := func(n int) float32 { return max(diameter, c.ShapeText(badge(n), badgeStyle, 0).Width+2*padding) }
	titleWidth := ui.NewMemo(func() float32 { return c.ShapeText(title(), liveTitleStyle, 0).Width })
	visible := ui.NewMemo(func() int {
		n := len(viewers.Get())
		width := available.Get().Width - liveTitleGap
		if n == 0 || width < diameter {
			return 0
		}
		// Keep an overlapping pair and the overflow count visible even for long titles.
		minimum := float32(diameter + min(n-1, 1)*step)
		if n > 2 {
			minimum = 2*step + badgeWidth(n-2)
		}
		space := min(width, max(minimum, width-titleWidth.Get()))
		if diameter+float32(n-1)*step <= space {
			return n
		}
		count := max(0, int((space-diameter)/step))
		for count > 0 && float32(count)*step+badgeWidth(n-count) > space {
			count--
		}
		return count
	})
	ui.Show(func() bool {
		n := len(viewers.Get())
		return visible.Get() > 0 || n > 0 && badgeWidth(n)+liveTitleGap <= available.Get().Width
	}, func() {
		chip := s.Of(
			s.MinWidth(diameter), s.Height(diameter), s.MarginLeft(step-diameter), s.Radius(diameter/2),
			s.Background(colorElevatedBg), s.Align(s.Center), s.Justify(s.Center),
		)
		ui.DynamicOn(w.live.statsEnabled.Get, func(enabled bool) {
			viewerChip := func(id ts.ClientID) ui.Element {
				if !enabled {
					return ui.Box().Role(ui.RoleImage).Style(chip)
				}
				return ui.ButtonBase().OnClick(func() { w.openStreamStats(session, id) }).Style(chip)
			}
			ui.Row().Style(s.Align(s.Center), s.NoShrink(true), s.PaddingLeft(diameter-step)).Children(func() {
				ui.For(func() []liveViewer { return viewers.Get()[:visible.Get()] }, func(v liveViewer) ts.ClientID { return v.id }, func(v liveViewer) {
					nickname := func() string { return w.viewerName(v) }
					avatar := viewerChip(v.id).Label(nickname).Children(func() {
						w.renderAvatar(diameter-4, func() avatarSource {
							member, _ := w.serverView.Get().Client(v.id)
							return memberAvatar(member)
						})
					})
					ui.TooltipBase(avatar, nickname, func(tip ui.Element) {
						tip.Style(s.Padding(8, 10), s.Radius(8), s.Gap(4), s.Background(colorElevatedBg), s.TextColor(s.Palette.Text), s.FontSize(12))
						ui.Text(nickname).Style(s.FontWeight(s.Semibold))
						if enabled {
							sample := pollDiagnostics(time.Second, func() live.RTCStats { return session.display.SampleRTC(v.id, nil)[v.id] })
							ui.Text(func() string { return rtcSummary(sample()) }).Style(s.TextColor(s.Palette.TextMuted))
						}
					})
				})
				ui.Show(func() bool { return visible.Get() < len(viewers.Get()) }, func() {
					viewerChip(0).Label(locales.StreamViewers()).Style(s.Padding(0, padding)).Tooltip(func() string {
						var names []string
						for _, v := range viewers.Get()[visible.Get():] {
							names = append(names, w.viewerName(v))
						}
						return strings.Join(names, ", ")
					}).Children(func() {
						ui.Text(func() string { return badge(len(viewers.Get()) - visible.Get()) }).Style(badgeStyle)
					})
				})
			})
		})
	})
}

func (w *Window) renderLiveHeader(session *liveSession, large bool, height *ui.Signal[int]) {
	header := ui.Themed(ui.DarkTheme()).Style(
		s.Direction(s.Horizontal), s.Background(s.Transparent),
		s.Position(s.Absolute), s.Top(0), s.Left(0), s.Width(s.Fill), s.Padding(8, 12, 24),
		s.Align(s.Center), s.Gap(8), liveHeaderShade, dockTextMotion(-4),
	)
	if !large {
		header.OnClick(func() { w.live.expanded.Set(true) })
	} else if runtime.GOOS == "windows" {
		bar := ui.Current().TitleBar()
		header.DragWindow().Style(s.PaddingRight(func() float32 { return 12 + bar.Get().Right }))
	}
	header.Children(func() {
		if large {
			viewerButton(ternaryString(w.serverOpen.Peek(), locales.Back(), locales.BackToChat()), iconChevronLeft, w.live.collapse)
		}
		if session.publishing {
			main := ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Basis(0), s.Align(s.Center), s.Gap(liveTitleGap))
			main.Children(func() { w.renderPublishTitle(session, main.Size()) })
		} else {
			ui.Text(session.title).TooltipTruncated().Style(liveTitleStyle)
		}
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
				ui.Row().Style(
					s.Height(30), s.Radius(8), s.Align(s.Center), s.NoShrink(true), controlMotion,
					s.Background(colorOnlineGreen.Alpha(0.16)),
				).Children(func() {
					viewerAction(locales.StopStream(), w.stopLive).Style(
						s.Width(34), s.Height(30), s.Radius(8, 0, 0, 8), controlMotion,
						s.Hover(s.Background(colorOnlineGreen.Alpha(0.24))),
					).Children(func() {
						ui.Icon(func() *ui.SVG {
							if session.config.Get().Source.Kind == stream.SourceCamera {
								return iconCameraOff
							}
							return iconScreenStop
						}).Style(s.FontSize(18), s.TextColor(colorOnlineGreen))
					})
					ui.Box().Style(s.Width(1), s.Height(16), s.Background(colorOnlineGreen.Alpha(0.3)))
					w.renderStreamMenu(session, menuOpen)
				})
			} else {
				vol := ui.NewSignal(float64(session.display.Volume.Load()))
				ui.Icon(iconVolume).Style(s.FontSize(16), s.MarginLeft(6))
				ui.Slider(vol, 0, 150).Label(locales.StreamVolume()).Style(s.Width(84), s.Margin(0, 6)).OnPress(dragging.Set).
					OnChange(func() { session.display.Volume.Store(int32(vol.Peek())) })
				viewerButton(locales.StopWatching(), iconClose, w.stopLive)
			}
			ui.Show(w.live.statsEnabled, func() {
				viewerAction(locales.StreamStats(), func() {
					if session.statsOpen.Peek() {
						session.statsOpen.Set(false)
					} else {
						w.openStreamStats(session, 0)
					}
				}).Style(s.When(session.statsOpen, s.Background(colorActiveChannelFill))).Children(func() {
					ui.Icon(iconActivity).Style(s.FontSize(16), s.TextColor(s.Palette.Text), s.When(session.statsOpen, s.TextColor(s.Palette.Accent)))
				})
			})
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
