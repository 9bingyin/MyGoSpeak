package desktop

import (
	"context"
	"errors"
	"time"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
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
	pending              *ui.Signal[*watchRequest]
}

func newLiveController(w *Window) liveController {
	return liveController{
		showToast: w.showToast, dispatch: w.dispatch, notifyError: w.notifyError, snapshot: w.snapshot.Peek, streams: w.service.Streams, sounds: &w.sounds,
		settings:   ui.NewSignal(live.Settings{}.Normalized()),
		picker:     ui.NewSignal[*sourcePicker](nil),
		current:    ui.NewSignal[*liveSession](nil),
		expanded:   ui.NewSignal(false),
		fullscreen: ui.NewSignal(false),
		pending:    ui.NewSignal[*watchRequest](nil),
	}
}

type liveSession struct {
	display    liveDisplay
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

func (l *liveController) stop(playSound bool) {
	if active := l.current.Peek(); active != nil {
		if active.publishing && active.ready.Peek() && playSound {
			l.sounds.notify(ternaryString(active.camera, "camera_off", "stream_ended"))
		}
		active.cancel()
		l.current.Set(nil)
		l.pending.Set(nil)
		l.fullscreen.Set(false)
		l.expanded.Set(false)
	}
}

func (l *liveController) begin(ctx context.Context, player live.Playback, config *live.Config, info stream.Info, release func()) {
	snap := l.snapshot()
	streams, debug, err := l.streams(snap.SessionGen, snap.ConnectionID)
	if err != nil {
		release()
		l.notifyError(locales.StreamUnavailable(), err)
		return
	}
	l.stop(true)
	ctx, cancel := context.WithCancel(ctx)
	session := &liveSession{cancel: cancel, ready: ui.NewSignal(false), publishing: config != nil, title: info.Name, streamID: info.ID}
	session.display.Session = l.manager.NewSession()
	session.display.Debug = debug
	session.display.Volume.Store(100)
	if config != nil {
		session.title = config.Source.Name
		session.fps = config.FPS
		session.camera = config.Source.Kind == stream.SourceCamera
	} else if member, ok := snap.View.Client(info.ClientID); ok {
		session.title = member.Nickname + " · " + info.Name
	}
	l.current.Set(session)
	l.lastEnded = ""
	l.expanded.Set(config == nil)
	settings := l.settings.Peek()
	go func() {
		defer release()
		defer cancel()
		var err error
		if config != nil {
			err = session.display.Publish(ctx, streams, *config, live.Events{
				Approve: l.approveViewer,
				Started: func() {
					l.dispatch(func() {
						if l.current.Peek() == session {
							session.ready.Set(true)
							l.sounds.notify(ternaryString(session.camera, "camera_on", "stream_started"))
						}
					})
				},
				ViewerChanged: func(id ts.ClientID, joined bool) {
					l.dispatch(func() {
						if l.current.Peek() == session {
							session.viewerChanged(l.sounds, l.snapshot().View, id, joined)
						}
					})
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

func (w *Window) beginLive(config *live.Config, info stream.Info, release func()) {
	w.live.begin(w.mediaCtx, w.audio.service, config, info, release)
}
func (w *Window) stopLive() { w.live.stop(!w.closed.Load()) }
