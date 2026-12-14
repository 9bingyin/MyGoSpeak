package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/stream"

	"teamspeak-client/internal/live"
	"teamspeak-client/locales"
)

type videoState struct {
	settings   *ui.Signal[live.Settings]
	picker     *ui.Signal[*sourcePicker]
	current    *ui.Signal[*liveSession]
	expanded   *ui.Signal[bool]
	fullscreen *ui.Signal[bool]
	pending    *ui.Signal[*watchRequest]
}

func newVideoState() videoState {
	return videoState{
		settings:   ui.NewSignal(live.Settings{}.Normalize()),
		picker:     ui.NewSignal[*sourcePicker](nil),
		current:    ui.NewSignal[*liveSession](nil),
		expanded:   ui.NewSignal(false),
		fullscreen: ui.NewSignal(false),
		pending:    ui.NewSignal[*watchRequest](nil),
	}
}

type liveSession struct {
	display    live.Display
	cancel     context.CancelFunc
	publishing bool
	camera     bool
	title      string
	streamID   stream.ID
	viewers    map[ts.ClientID]string
	fps        int
	ready      *ui.Signal[bool]
}

type watchRequest struct {
	name     string
	response chan bool
}

func (s *liveSession) viewerChanged(fx *soundEffects, view tsclient.ServerView, id ts.ClientID, joined bool) {
	member, _ := view.Client(id)
	name := member.Nickname
	if joined {
		if s.viewers == nil {
			s.viewers = make(map[ts.ClientID]string)
		}
		s.viewers[id] = name
	} else {
		if name == "" {
			name = s.viewers[id]
		}
		delete(s.viewers, id)
	}
	fx.event(ternaryString(joined, "stream_user_joined", "stream_user_left"), name)
}

func (w *Window) stopLive() {
	if active := w.video.current.Peek(); active != nil {
		if active.publishing && active.ready.Peek() && !w.closed.Load() {
			w.sounds.notify(ternaryString(active.camera, "camera_off", "stream_ended"))
		}
		active.cancel()
		w.video.current.Set(nil)
		w.video.pending.Set(nil)
		w.video.fullscreen.Set(false)
		w.video.expanded.Set(false)
	}
}

func (w *Window) beginLive(config *live.Config, info stream.Info, release func()) {
	snap := w.snapshot.Peek()
	service, ok := w.service.(interface {
		Streams(uint64, uint64) (*stream.Streams, func(string), error)
	})
	if !ok {
		release()
		return
	}
	streams, debug, err := service.Streams(snap.SessionGen, snap.ConnectionID)
	if err != nil {
		release()
		w.notifyError(locales.StreamUnavailable(), err)
		return
	}
	w.stopLive()
	ctx, cancel := context.WithCancel(w.mediaCtx)
	session := &liveSession{cancel: cancel, ready: ui.NewSignal(false), publishing: config != nil, title: info.Name, streamID: info.ID}
	session.display.Debug = debug
	session.display.Volume.Store(100)
	if config != nil {
		session.title = config.Source.Name
		session.fps = config.FPS
		session.camera = config.Source.Kind == stream.SourceCamera
	} else if member, ok := snap.View.Client(info.ClientID); ok {
		session.title = member.Nickname + " · " + info.Name
	}
	w.video.current.Set(session)
	w.video.expanded.Set(config == nil)
	settings := w.video.settings.Peek()
	player, _ := w.audioService.(live.Playback)
	go func() {
		defer release()
		defer cancel()
		var err error
		if config != nil {
			err = session.display.Publish(ctx, streams, *config, live.Events{
				Approve: w.approveViewer,
				Started: func() {
					w.dispatch(func() {
						if w.video.current.Peek() == session {
							session.ready.Set(true)
							w.sounds.notify(ternaryString(session.camera, "camera_on", "stream_started"))
						}
					})
				},
				ViewerChanged: func(id ts.ClientID, joined bool) {
					w.dispatch(func() {
						if w.video.current.Peek() == session {
							session.viewerChanged(&w.sounds, w.snapshot.Peek().View, id, joined)
						}
					})
				},
			})
		} else {
			err = session.display.Watch(ctx, streams, info, settings, player)
		}
		w.dispatch(func() {
			if w.video.current.Peek() != session {
				return
			}
			w.stopLive()
			if err != nil && !errors.Is(err, context.Canceled) {
				w.notifyError(locales.StreamEnded(), err)
			}
		})
	}()
}

func (w *Window) approveViewer(ctx context.Context, v stream.Viewer) bool {
	req := &watchRequest{name: v.Nickname, response: make(chan bool, 1)}
	if req.name == "" {
		req.name = locales.UserNumber(int(v.ClientID))
	}
	w.dispatch(func() {
		if ctx.Err() != nil || w.video.pending.Peek() != nil {
			req.response <- false
			return
		}
		w.video.pending.Set(req)
	})
	defer w.dispatch(func() {
		if w.video.pending.Peek() == req {
			w.video.pending.Set(nil)
		}
	})
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Minute):
		return false
	case ok := <-req.response:
		return ok
	}
}

func (w *Window) renderLiveDialogs() {
	ui.DialogFor(w.video.picker, func(p *sourcePicker, panel ui.Element) { w.renderSourcePicker(p, panel) })
	ui.DialogFor(w.video.pending, func(req *watchRequest, panel ui.Element) {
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
			ui.Button(locales.Deny()).OnClick(func() { w.video.pending.Set(nil) })
			ui.Button(locales.Allow()).OnClick(func() { yes = true; w.video.pending.Set(nil) })
		})
	})
}

func (w *Window) renderStreamButtons() {
	ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Padding(0, 10, 10, 10), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline)).Children(func() {
		button := func(camera bool, label string, idle, sharing *ui.SVG, rise, tilt float32) {
			active := func() bool {
				session := w.video.current.Get()
				return session != nil && session.publishing && session.camera == camera
			}
			disabled := func() bool {
				snap := w.snapshot.Get()
				session := w.video.current.Get()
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
				w.video.picker.Set(newSourcePicker(camera, w.video.settings.Peek()))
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
		}
		button(true, locales.StartCamera(), iconCameraOff, iconCamera, 1, 12)
		button(false, locales.ShareScreen(), iconShareScreen, iconScreenStop, 2, -3)
	})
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
			if current := w.video.current.Peek(); current != nil {
				if current.publishing && id != w.snapshot.Peek().SelfID {
					w.notifyError(locales.CannotWatch(), errors.New(locales.StopFirst()))
					return
				}
				if current.publishing {
					w.video.expanded.Set(true)
					return
				}
			}
			for _, info := range w.snapshot.Peek().Streams {
				if info.ClientID == id && id != w.snapshot.Peek().SelfID {
					if current := w.video.current.Peek(); current != nil && current.streamID == info.ID {
						w.video.expanded.Set(true)
						return
					}
					w.beginLive(nil, info, func() {})
					return
				}
			}
		}).Style(s.Radius(5), s.Background(colorMutedIcon), s.Padding(2, 5), s.NoShrink(true)).Children(func() {
			ui.Text(locales.Live()).Style(s.TextColor(s.Palette.Background), s.FontSize(10), s.FontWeight(s.Semibold))
		})
	})
}

// The UI reads only the newest YUV frame and uploads it directly to MyGo's GPU
// YUV shader (NV12/I420). An occluded window never queues frames on the main
// thread, and an inactive publisher pauses preview IPC in the media worker.
func showLivePicture(d *live.Display, local bool, empty string) *ui.Signal[int] {
	c := ui.Current()
	hidden, active := c.WindowHidden(), c.WindowActive()
	paused := func() bool { return hidden.Get() || local && !active.Get() }
	height := ui.NewSignal(0)
	interval := time.Second / 60
	if local {
		interval = time.Second / live.PreviewFPS
	}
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
	// The bitmap borrows the YUV planes until the next frame. Drop it on pause too.
	ui.Show(func() bool { return !paused() }, func() {
		bm := ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 1, 1)))
		var cancel func()
		var tick func()
		tick = func() {
			if d.UpdateBitmap(bm) {
				_, h := bm.Size()
				height.Set(h)
			}
			cancel = c.After(interval, tick)
		}
		cancel = c.After(0, tick)
		ui.OnCleanup(func() { cancel() })
		ui.Show(func() bool { return height.Get() > 0 }, func() {
			ui.Image(bm).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
		}, func() { ui.Text(empty).Style(s.TextColor(s.Palette.TextMuted), s.FontSize(13)) })
	})
	return height
}

func (w *Window) renderLiveStage() {
	ui.DynamicOn(w.video.current.Get, func(session *liveSession) {
		if session == nil {
			return
		}
		expanded := w.video.expanded
		fullscreen := w.video.fullscreen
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
		mic.device.menuOpen = ui.NewSignal(false)
		dragging := ui.NewSignal(false)
		visible := ui.NewSignal(true)
		activity := ui.NewSignal(0)
		wake := func() { activity.Set(activity.Peek() + 1) }
		ui.WatchFunc(func() bool {
			activity.Get()
			expanded.Get()
			fullscreen.Get()
			return mic.device.popoverOpen.Get() || dragging.Get()
		}, func(busy, _ bool) {
			visible.Set(true)
			if !busy {
				ui.OnCleanup(c.After(3*time.Second, func() { visible.Set(false) }))
			}
		}, nil)

		stage := ui.Themed(func() *ui.Theme { return darkThemes[w.darkTheme.Get()].theme(w.themeAccent.Get()) })
		stage.Label(locales.LiveStage()).OnPointerMove(func(_, _ float32) { wake() }).OnKey(func(ui.KeyEvent) bool {
			wake()
			return false
		}).Style(
			s.Position(s.Absolute), s.Right(16), s.Bottom(80), s.Width(320), s.Height(180),
			s.Overflow(s.Clip), s.Radius(12), s.Background(s.Hex("#101116")), s.Align(s.Center), s.Justify(s.Center),
			s.When(expanded, s.Right(0), s.Bottom(0), s.Width(s.Fill), s.Height(s.Fill), s.Radius(0)),
		).Children(func() {
			height := showLivePicture(&session.display, session.publishing, locales.ConnectingStream())
			ui.Show(func() bool { return !active.Get() && session.publishing && session.ready.Get() }, func() {
				ui.Column().Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill), s.Background(s.RGBA(0, 0, 0, 0.6)), s.Align(s.Center), s.Justify(s.Center), s.Gap(5)).Children(func() {
					ui.Text(locales.StillStreaming()).Style(s.FontWeight(s.Semibold), s.TextColor(s.Hex("#ffffff")))
					ui.Text(locales.PreviewPaused()).Style(s.FontSize(12), s.TextColor(s.Hex("#eeeeee")))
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
					w.renderLiveControls(session, large, mic, dragging)
				})
			})
		})
	})
}

var liveHeaderShade = ui.GradientFill(ui.LinearGradient{From: s.RGBA(0, 0, 0, 0.8), To: s.Transparent, Angle: 180})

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
		ui.Text(session.title).TooltipTruncated().Style(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true), s.MinWidth(0), s.Grow(1))
		ui.Row().Style(s.NoShrink(true), s.Radius(5), s.Overflow(s.Clip), s.FontWeight(s.Semibold), s.FontSize(12)).Children(func() {
			ui.Show(func() bool { return height.Get() > 0 }, func() {
				ui.Text(func() string {
					if session.fps > 0 {
						return fmt.Sprintf("%dp %d FPS", height.Get(), session.fps)
					}
					return fmt.Sprintf("%dp", height.Get())
				}).Style(s.Background(s.RGBA(65, 66, 74, 0.92)), s.Padding(2, 6))
			})
			ui.Text(func() string {
				if session.publishing && !session.ready.Get() {
					return locales.Preparing()
				}
				return locales.Live()
			}).Style(s.Background(s.Hex("#da373c")), s.TextColor(s.Hex("#ffffff")), s.Padding(2, 6))
		})
	})
}

var liveControlGroup = s.Of(
	s.Background(s.RGBA(12, 13, 16, 0.93)), s.Radius(12), s.Padding(5), s.Align(s.Center),
	s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.13)),
)

func (w *Window) renderLiveControls(session *liveSession, large bool, mic dockAudioControlConfig, dragging *ui.Signal[bool]) {
	controls := func() ui.Material {
		return w.glassMaterial(glass.Glass{Style: glass.Clear, Tint: s.RGBA(12, 13, 16, 0.86)})
	}
	ui.Row().Style(
		s.Position(s.Absolute), s.Bottom(8), s.When(w.video.expanded, s.Bottom(18)),
		s.Width(s.Fill), s.Justify(s.Center), s.Gap(10), liveControlsMotion,
	).Children(func() {
		if large {
			ui.Row().MaterialFunc(controls).Style(liveControlGroup).Children(func() { w.renderDockAudioControl(mic) })
		}
		ui.Row().MaterialFunc(controls).Style(liveControlGroup, s.Gap(4)).Children(func() {
			if session.publishing {
				icon := iconScreenStop
				if session.camera {
					icon = iconCameraOff
				}
				viewerAction(locales.StopStream(), w.stopLive).Style(
					s.Width(38), s.Radius(8), s.Background(colorOnlineGreen.Alpha(0.13)), s.Hover(s.Background(colorOnlineGreen.Alpha(0.25))),
				).Children(func() {
					ui.Icon(icon).Style(s.FontSize(20), s.TextColor(colorOnlineGreen))
				})
			} else {
				vol := ui.NewSignal(float64(session.display.Volume.Load()))
				ui.Icon(iconVolume).Style(s.FontSize(16), s.MarginLeft(6))
				ui.Slider(vol, 0, 150).Label(locales.StreamVolume()).Style(s.Width(84), s.Margin(0, 6)).OnPress(dragging.Set).
					OnChange(func() { session.display.Volume.Store(int32(vol.Peek())) })
				viewerButton(locales.StopWatching(), iconClose, w.stopLive)
			}
			if large {
				ui.DynamicOn(w.video.fullscreen.Get, func(on bool) {
					if on {
						viewerButton(locales.ExitFullscreen(), iconContract, func() { w.video.fullscreen.Set(false) })
					} else {
						viewerButton(locales.Fullscreen(), iconExpand, func() { w.video.fullscreen.Set(true) })
					}
				})
			} else {
				viewerButton(locales.ExpandVideo(), iconExpand, func() { w.video.expanded.Set(true) })
			}
		})
	})
}
