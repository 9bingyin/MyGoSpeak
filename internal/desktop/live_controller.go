package desktop

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/live"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type liveController struct {
	lastEnded, announced stream.ID
	showToast            func(ui.Toast)
	dispatch             func(func())
	notifyError          func(string, error)
	snapshot             func() teamspeak.ServerSnapshot
	streams              func(uint64, uint64) (*stream.Streams, func(string), error)
	sounds               *soundEffects
	manager              live.Manager
	settings             *ui.Signal[live.Settings]
	picker               *ui.Signal[*sourcePicker]
	current              *ui.Signal[*liveSession]
	expanded             *ui.Signal[bool]
	fullscreen           *ui.Signal[bool]
	statsEnabled         *ui.Signal[bool]
	pending              *ui.Signal[*watchRequest]
}

func newLiveController(w *Window) liveController {
	return liveController{
		showToast: w.showToast, dispatch: w.dispatch, notifyError: w.notifyError, snapshot: w.snapshot.Peek, streams: w.service.Streams, sounds: &w.sounds,
		settings:     ui.NewSignal(live.Settings{}.Normalized()),
		picker:       ui.NewSignal[*sourcePicker](nil),
		current:      ui.NewSignal[*liveSession](nil),
		expanded:     ui.NewSignal(false),
		fullscreen:   ui.NewSignal(false),
		statsEnabled: ui.NewSignal(false),
		pending:      ui.NewSignal[*watchRequest](nil),
	}
}

type liveSession struct {
	display                 liveDisplay
	cancel                  context.CancelFunc
	publishing              bool
	config                  *ui.Signal[*live.Config]
	change                  func(live.Config) error
	changing                *ui.Signal[bool]
	viewers                 *ui.Signal[[]liveViewer]
	title                   string
	streamID                stream.ID
	hostID                  ts.ClientID
	statsOpen               *ui.Signal[bool]
	statsPeer               *ui.Signal[ts.ClientID]
	ready                   *ui.Signal[bool]
	audioLost, reconnecting *ui.Signal[bool]
}

type watchRequest struct {
	name     string
	response chan bool
}

type liveViewer struct {
	id   ts.ClientID
	name string
}

func (l *liveController) newSession(cancel context.CancelFunc, config *live.Config) *liveSession {
	session := &liveSession{display: liveDisplay{Session: l.manager.NewSession()}, cancel: cancel, ready: ui.NewSignal(false), publishing: config != nil}
	session.display.Volume.Store(100)
	session.audioLost = ui.NewSignal(false)
	session.reconnecting = ui.NewSignal(false)
	update := func(state *ui.Signal[bool]) func(bool) {
		return func(value bool) {
			l.dispatch(func() {
				if l.current.Peek() == session {
					state.Set(value)
				}
			})
		}
	}
	session.display.OnAudioLost = update(session.audioLost)
	session.display.OnReconnecting = update(session.reconnecting)
	session.statsOpen = ui.NewSignal(false)
	session.statsPeer = ui.NewSignal(ts.ClientID(0))
	if config != nil {
		session.config = ui.NewSignal(config)
		session.changing = ui.NewSignal(false)
		session.viewers = ui.NewSignalFunc([]liveViewer(nil), nil)
	}
	return session
}

func (l *liveController) viewerChanged(session *liveSession, id ts.ClientID, joined bool) {
	if l.current.Peek() != session || !session.publishing || id == 0 {
		return
	}
	viewers := session.viewers.Peek()
	i := slices.IndexFunc(viewers, func(v liveViewer) bool { return v.id == id })
	if joined == (i >= 0) {
		return
	}
	member, _ := l.snapshot().View.Client(id)
	name := member.Nickname
	if joined {
		session.viewers.Set(append(slices.Clip(viewers), liveViewer{id, name}))
	} else {
		if name == "" {
			name = viewers[i].name
		}
		session.viewers.Set(slices.Delete(slices.Clone(viewers), i, i+1))
		if session.statsPeer.Peek() == id {
			session.statsPeer.Set(0)
		}
	}
	l.sounds.event(ternaryString(joined, "stream_user_joined", "stream_user_left"), name)
}

func (l *liveController) stop(playSound bool) {
	if active := l.current.Peek(); active != nil {
		if active.publishing && active.ready.Peek() && playSound {
			l.sounds.notify(ternaryString(active.config.Peek().Source.Kind == stream.SourceCamera, "camera_off", "stream_ended"))
		}
		if p := l.picker.Peek(); p != nil && p.editing == active {
			l.picker.Set(nil)
		}
		active.cancel()
		l.current.Set(nil)
		l.pending.Set(nil)
		l.fullscreen.Set(false)
		l.expanded.Set(false)
	}
}

func (l *liveController) begin(ctx context.Context, player live.Playback, config *live.Config, info stream.Info) {
	snap := l.snapshot()
	streams, debug, err := l.streams(snap.SessionGen, snap.ConnectionID)
	if err != nil {
		if config != nil && config.Release != nil {
			config.Release()
		}
		l.notifyError(locales.StreamUnavailable(), err)
		return
	}
	l.stop(true)
	ctx, cancel := context.WithCancel(ctx)
	session := l.newSession(cancel, config)
	session.display.Debug = debug
	if config == nil {
		session.streamID, session.title, session.hostID = info.ID, info.Name, info.ClientID
		if member, ok := snap.View.Client(info.ClientID); ok {
			session.title = member.Nickname + " · " + info.Name
		}
	}
	l.current.Set(session)
	l.lastEnded = ""
	l.expanded.Set(config == nil)
	settings := l.settings.Peek()
	go func() {
		defer cancel()
		var err error
		if config != nil {
			err = session.display.Publish(ctx, streams, *config, live.Events{
				Approve: l.approveViewer,
				Started: func(id stream.ID, change func(live.Config) error) {
					l.dispatch(func() {
						if l.current.Peek() == session {
							session.streamID = id
							session.change = change
							session.ready.Set(true)
							l.sounds.notify(ternaryString(config.Source.Kind == stream.SourceCamera, "camera_on", "stream_started"))
						}
					})
				},
				ViewerChanged: func(id ts.ClientID, joined bool) {
					l.dispatch(func() { l.viewerChanged(session, id, joined) })
				},
			})
		} else {
			err = session.display.Watch(ctx, streams, info, settings, player)
		}
		l.dispatch(func() {
			if l.current.Peek() != session {
				return
			}
			if !session.publishing && err == nil {
				l.lastEnded = session.streamID
				l.sounds.notify("watch_end")
				if l.sounds.streamAlerts.Peek() {
					l.showToast(ui.Toast{ID: "watch-end", Type: "stream", Title: locales.SayWatchEnd()})
				}
			}
			l.stop(true)
			if err != nil && !errors.Is(err, context.Canceled) {
				l.notifyError(locales.StreamEnded(), err)
			}
		})
	}()
}

func (l *liveController) approveViewer(ctx context.Context, v stream.Viewer) bool {
	req := &watchRequest{name: v.Nickname, response: make(chan bool, 1)}
	if req.name == "" {
		req.name = locales.UserNumber(int(v.ClientID))
	}
	l.dispatch(func() {
		if ctx.Err() != nil || l.pending.Peek() != nil {
			req.response <- false
			return
		}
		l.pending.Set(req)
	})
	defer l.dispatch(func() {
		if l.pending.Peek() == req {
			l.pending.Set(nil)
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

func (w *Window) beginLive(config *live.Config, info stream.Info) {
	w.live.begin(w.mediaCtx, w.audio.service, config, info)
}

func (l *liveController) changeStream(session *liveSession, config live.Config) {
	session.changing.Set(true)
	go func() {
		err := session.change(config)
		l.dispatch(func() {
			if l.current.Peek() != session {
				return
			}
			session.changing.Set(false)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					l.notifyError(locales.ChangeStreamFailed(), err)
				}
				return
			}
			session.config.Set(&config)
			settings := l.settings.Peek()
			settings.Height, settings.FPS = config.Height, config.FPS
			settings.Kbps, settings.AudioKbps = config.Kbps, config.AudioKbps
			l.settings.Set(settings)
		})
	}()
}

func (w *Window) stopLive() { w.live.stop(!w.closed.Load()) }
