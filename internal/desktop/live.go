package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"

	"teamspeak-client/internal/live"
)

var (
	iconCamera      = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="5" width="14" height="14" rx="3"/><path d="m16 10 5-3v10l-5-3"/></svg>`))
	iconShareScreen = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="3" width="20" height="14" rx="3"/><path d="M12 17v4m-4 0h8M8 13c0-3 2-4.5 6-4.5h2m-3-3 3 3-3 3"/></svg>`))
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
	quality    string
	ready      *ui.Signal[bool]
}

type watchRequest struct {
	name     string
	response chan bool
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
		w.notifyError("直播不可用", err)
		return
	}
	w.stopLive()
	ctx, cancel := context.WithCancel(w.mediaCtx)
	session := &liveSession{cancel: cancel, ready: ui.NewSignal(false), publishing: config != nil, title: info.Name, streamID: info.ID}
	session.display.Debug = debug
	session.display.Volume.Store(100)
	if config != nil {
		session.title = config.Source.Name
		size := "源画质"
		if config.Height > 0 {
			size = fmt.Sprintf("%dp", config.Height)
		}
		session.quality = fmt.Sprintf("%s · %d FPS · %s", size, config.FPS, codecLabel(config.Codec))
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
				ViewerChanged: func(joined bool) {
					w.dispatch(func() {
						if w.video.current.Peek() == session {
							w.sounds.notify(ternaryString(joined, "stream_user_joined", "stream_user_left"))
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
				w.notifyError("直播结束", err)
			}
		})
	}()
}

func (w *Window) approveViewer(ctx context.Context, v stream.Viewer) bool {
	req := &watchRequest{name: v.Nickname, response: make(chan bool, 1)}
	if req.name == "" {
		req.name = fmt.Sprintf("用户 %d", v.ClientID)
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
		panel.Label("观看申请").Style(s.Width(350), s.Gap(18))
		ui.Text(req.name + " 申请观看直播").Style(s.SingleLine(true))
		yes := false
		ui.OnCleanup(func() {
			select {
			case req.response <- yes:
			default:
			}
		})
		ui.Row().Style(s.Gap(8)).Children(func() {
			ui.Spacer()
			ui.Button("拒绝").OnClick(func() { w.video.pending.Set(nil) })
			ui.Button("允许").OnClick(func() { yes = true; w.video.pending.Set(nil) })
		})
	})
}

func (w *Window) renderStreamButtons() {
	ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Padding(0, 10, 10, 10), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline)).Children(func() {
		button := func(camera bool, label string, icon *ui.SVG) {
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
					return "此服务器不支持 P2P 直播"
				}
				if active() {
					return "停止直播"
				}
				if disabled() {
					return "请先结束当前直播"
				}
				return label
			}
			ui.ButtonBase().Label(label).Tooltip(tip).Disabled(disabled).OnClick(func() {
				if active() {
					w.stopLive()
					return
				}
				w.video.picker.Set(newSourcePicker(camera, w.video.settings.Peek()))
			}).Style(controlMotion, s.Grow(1), s.Height(32), s.Radius(7), s.Align(s.Center), s.Justify(s.Center), s.Background(colorRowSelectFill), s.Hover(s.Background(colorActiveChannelFill)), s.When(disabled, s.Opacity(0.45)), s.When(active, s.Background(colorOnlineGreen.Alpha(0.16)))).Children(func() {
				ui.Icon(icon).Style(s.FontSize(18), s.TextColor(s.Palette.Text), s.When(active, s.TextColor(colorOnlineGreen)))
			})
		}
		button(true, "开启摄像头", iconCamera)
		button(false, "共享屏幕", iconShareScreen)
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
		ui.ButtonBase().Label("观看直播").Tooltip("观看直播").OnClick(func() {
			if current := w.video.current.Peek(); current != nil {
				if current.publishing && id != w.snapshot.Peek().SelfID {
					w.notifyError("无法观看", errors.New("请先结束当前直播"))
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
			ui.Text("直播").Style(s.TextColor(s.Hex("#ffffff")), s.FontSize(10), s.FontWeight(s.Semibold))
		})
	})
}

// The UI reads only the newest YUV frame and uploads it directly to MyGo's GPU
// YUV shader (NV12/I420). An occluded window never queues frames on the main
// thread, and an inactive publisher pauses preview IPC in the media worker.
func showLivePicture(d *live.Display, local bool, empty string) {
	c := ui.Current()
	hidden, active := c.WindowHidden(), c.WindowActive()
	paused := func() bool { return hidden.Get() || local && !active.Get() }
	bitmap := ui.NewSignal[*ui.Bitmap](nil)
	bm := ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 1, 1)))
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
			return
		}
		var cancel func()
		var tick func()
		tick = func() {
			if d.UpdateBitmap(bm) && bitmap.Peek() == nil {
				bitmap.Set(bm)
			}
			cancel = c.After(interval, tick)
		}
		cancel = c.After(0, tick)
		ui.OnCleanup(func() { cancel() })
	})
	ui.Show(func() bool { return bitmap.Get() != nil }, func() { ui.Image(bitmap.Peek()).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill)) }, func() { ui.Text(empty).Style(s.TextColor(s.Palette.TextMuted), s.FontSize(13)) })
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
		ui.Box().Label("直播画面").Style(s.Position(s.Absolute), s.Right(16), s.Bottom(80), s.Width(320), s.Height(180), s.Overflow(s.Clip), s.Radius(12), s.Background(s.Hex("#101116")), s.Align(s.Center), s.Justify(s.Center), s.When(expanded, s.Right(0), s.Bottom(0), s.Width(s.Fill), s.Height(s.Fill), s.Radius(0))).Children(func() {
			showLivePicture(&session.display, session.publishing, "正在连接直播…")
			ui.Show(func() bool { return !active.Get() && session.publishing && session.ready.Get() }, func() {
				ui.Column().Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill), s.Background(s.RGBA(0, 0, 0, 0.6)), s.Align(s.Center), s.Justify(s.Center), s.Gap(5)).Children(func() {
					ui.Text("直播仍在继续").Style(s.FontWeight(s.Semibold), s.TextColor(s.Hex("#ffffff")))
					ui.Text("已暂停本地预览").Style(s.FontSize(12), s.TextColor(s.Hex("#eeeeee")))
				})
			})
			ui.ButtonBase().Label("展开直播").OnClick(func() {
				if expanded.Peek() {
					collapse()
				} else {
					expanded.Set(true)
				}
			}).Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill))
			ui.Row().Style(s.Position(s.Absolute), s.Left(8), s.Top(8), s.MaxWidth(s.Percent(92)), s.When(expanded, s.MaxWidth(s.Percent(52))), s.Background(s.RGBA(0, 0, 0, 0.64)), s.Radius(6), s.Padding(4, 7), s.Gap(5), s.Align(s.Center)).Children(func() {
				ui.Text(func() string {
					if session.publishing && !session.ready.Get() {
						return "准备中"
					}
					return "直播"
				}).Style(s.TextColor(s.Hex("#ff626e")), s.FontSize(12), s.FontWeight(s.Semibold), s.NoShrink(true))
				ui.Text(session.title).Style(s.TextColor(s.Hex("#ffffff")), s.SingleLine(true), s.FontSize(12), s.MinWidth(0))
			})
			if session.quality != "" {
				ui.Show(expanded, func() {
					ui.Text(session.quality).Style(s.Position(s.Absolute), s.Top(8), s.Right(8), s.FontSize(12), s.TextColor(s.Hex("#ffffff")), s.Background(s.RGBA(0, 0, 0, 0.64)), s.Radius(6), s.Padding(4, 7))
				})
			}
			ui.Row().Style(s.Position(s.Absolute), s.Bottom(9), s.Width(s.Fill), s.Padding(0, 9), s.Justify(s.End), s.When(expanded, s.Justify(s.Center), s.Bottom(18))).Children(func() {
				ui.Row().Style(s.Radius(8), s.Padding(2), s.Align(s.Center), viewerControls, s.When(expanded, s.Gap(5), s.Padding(5, 8), s.Radius(12))).Children(func() {
					ui.Show(expanded, w.renderVoiceToggles)
					if !session.publishing {
						vol := ui.NewSignal(float64(100))
						ui.Slider(vol, 0, 150).Label("直播音量").Style(s.Width(96), s.Margin(0, 8)).OnChange(func() { session.display.Volume.Store(int32(vol.Peek())) })
					} else {
						viewerAction("视频设置", func() { w.showSettings(settingsTabVideo) }).Group().Children(func() {
							ui.Icon(iconSettings).Style(s.TextColor(s.Palette.Text), settingsGear)
						})
					}
					ui.DynamicOn(expanded.Get, func(full bool) {
						if full {
							viewerButton("返回聊天", iconContract, collapse)
							ui.DynamicOn(fullscreen.Get, func(on bool) {
								if on {
									viewerButton("退出全屏", iconContract, func() { fullscreen.Set(false) })
								} else {
									viewerButton("全屏", iconExpand, func() { fullscreen.Set(true) })
								}
							})
						} else {
							viewerButton("展开画面", iconExpand, func() { expanded.Set(true) })
						}
					})
					viewerButton(ternaryString(session.publishing, "停止直播", "退出观看"), iconClose, w.stopLive).Style(s.Background(colorMutedPillBg))
				})
			})
		})
	})
}
