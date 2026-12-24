package live

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/egoist/mygo/i18n"
)

const captureStartupTimeout = 15 * time.Second

type captureMessage struct {
	kind    byte
	payload []byte
	err     error
}

type publishCapture struct {
	fps             int
	wp              *workerProc
	preview         *os.File
	ring            *shmRing
	previewDone     chan struct{}
	messages        chan captureMessage
	done            chan struct{}
	first           [2][]captureMessage
	status          *publishStatus
	release         func()
	reusePermission bool
	closed          <-chan struct{}
	audioLost       bool
}

func (p *publishCapture) stopPreview() {
	_ = p.preview.Close()
	if p.previewDone != nil {
		<-p.previewDone
	}
}

func (p *publishCapture) close() {
	close(p.done)
	p.wp.close()
	p.stopPreview()
	p.ring.unlink()
	if p.release != nil {
		p.release()
	}
}

func (p *publishCapture) receive() captureMessage {
	kind, payload, err := p.wp.out.recv()
	if err != nil {
		err = p.wp.exitError(err)
	} else if kind == msgError {
		err = workerError(string(payload))
	}
	return captureMessage{kind, payload, err}
}

func (d *Session) prepareCapture(ctx context.Context, c Config, encoders, fallbackEncoders []string, viewers [2]int) (*publishCapture, error) {
	var extraFD *os.File
	target := c.Source.Target
	if c.Source.openFD != nil {
		fd, t, err := c.Source.openFD(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = fd.Close() }()
		extraFD = fd
		target = t
	}

	preview, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	wp, err := d.manager.startWorker(extraFD, "publish-"+c.Codec, writer, d.Debug)
	_ = writer.Close()
	if err != nil {
		_ = preview.Close()
		return nil, err
	}
	previewShm, shmErr := createShmRing()
	if shmErr != nil {
		d.Debug.printf("preview shm unavailable, falling back to pipe: %v", shmErr)
	}
	p := &publishCapture{closed: c.Source.closed, fps: c.FPS, wp: wp, preview: preview, ring: previewShm, done: make(chan struct{}), messages: make(chan captureMessage)}
	req := publishStartReq{
		Viewers:          viewers,
		Settings:         c.Settings,
		Encoders:         encoders,
		FallbackEncoders: fallbackEncoders,
		CapKind:          c.Source.CapKind,
		SourcePID:        c.Source.PID,
		Locale:           i18n.Locale(),
		Target:           target,
		HasExtraFD:       extraFD != nil,
		PreviewFD:        wp.previewFD,
		PreviewShm:       previewShm.Name(),
		Audio:            c.Audio,
		ExcludePID:       uint32(os.Getpid()),
	}
	d.Debug.printf("capture source=%v kind=%s codec=%s height=%d fps=%d kbps=%d",
		c.Source.Kind, req.CapKind, c.Codec, c.Height, c.FPS, c.Kbps)

	err = p.warm(ctx, viewers, d.Debug, func() error { return wp.in.sendJSON(msgPublishStart, req) })
	if err != nil {
		p.close()
		return nil, err
	}
	p.release = c.Release
	p.reusePermission = c.Source.openFD != nil && c.Release == nil
	return p, nil
}

func watchPermission(ctx context.Context, closed <-chan struct{}, cancel context.CancelCauseFunc) {
	if closed != nil {
		go func() {
			select {
			case <-closed:
				cancel(ErrPortalClosed)
			case <-ctx.Done():
			}
		}()
	}
}

func (p *publishCapture) warm(ctx context.Context, viewers [2]int, log DebugLog, send func() error) (err error) {
	ctx, timeout := context.WithTimeoutCause(ctx, captureStartupTimeout, ErrWorkerTimeout)
	defer timeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchPermission(ctx, p.closed, cancel)
	stop := context.AfterFunc(ctx, p.wp.close)
	defer func() {
		if !stop() {
			err = context.Cause(ctx)
		}
	}()
	if err := send(); err != nil {
		return err
	}
	return p.waitKeyframes(viewers, log)
}

func tracksReady[T any](viewers [2]int, packets [2][]T) bool {
	for i, n := range viewers {
		if n > 0 && len(packets[i]) == 0 {
			return false
		}
	}
	return true
}

func (p *publishCapture) discardIdleTracks(viewers [2]int) {
	for i, n := range viewers {
		if n == 0 {
			p.first[i] = nil
		}
	}
}

func (p *publishCapture) waitKeyframes(viewers [2]int, log DebugLog) error {
	p.discardIdleTracks(viewers)
	if p.status != nil {
		p.status = &publishStatus{Width: p.status.Width, Height: p.status.Height}
	}
	for {
		msg := p.receive()
		if msg.err != nil {
			return msg.err
		}
		switch msg.kind {
		case msgTrackError:
			_, err := decodeTrackError(msg.payload)
			return err
		case msgAudioStatus:
			p.audioLost = len(msg.payload) > 0
		case msgLog:
			log.printf("%s", string(msg.payload))
		case msgPublishReady:
			var ready publishReadyResp
			if err := json.Unmarshal(msg.payload, &ready); err != nil {
				return err
			}
			p.status = &publishStatus{Width: ready.Width, Height: ready.Height}
			log.printf("ready backend=%s color=%s %dx%d", ready.BackendInfo, ready.ColorInfo, ready.Width, ready.Height)
			if viewers == [2]int{} {
				return nil
			}
		case msgEncodedVideo:
			idx, key, _, _, err := decodeVideoPayload(msg.payload)
			if err != nil {
				return err
			}
			if int(idx) >= len(viewers) || viewers[idx] == 0 {
				continue
			}
			if key {
				p.first[idx] = nil
			}
			if key || len(p.first[idx]) > 0 {
				p.first[idx] = append(p.first[idx], msg)
			}
			if tracksReady(viewers, p.first) {
				return nil
			}
		case msgPublishStatus:
			var status publishStatus
			if err := json.Unmarshal(msg.payload, &status); err != nil {
				return err
			}
			p.status = &status
		}
	}
}

func (p *publishCapture) start(d *Session) {
	d.pending.Store(nil)
	d.publishStatus.Store(p.status)
	if d.OnAudioLost != nil {
		d.OnAudioLost(p.audioLost)
	}
	d.attachShm(p.ring)
	p.previewDone = make(chan struct{})
	go func() {
		defer close(p.previewDone)
		in := newIPCReader(p.preview)
		for {
			kind, payload, err := in.recvFor(d)
			if err != nil {
				return
			}
			d.Debug.failure("preview frame", d.receiveFrame(p.wp, p.ring, kind, payload))
		}
	}()
	go func() {
		for i, batch := range p.first {
			for _, msg := range batch {
				select {
				case p.messages <- msg:
				case <-p.done:
					return
				}
			}
			p.first[i] = nil
		}
		for {
			msg := p.receive()
			select {
			case p.messages <- msg:
			case <-p.done:
				return
			}
			if msg.err != nil {
				return
			}
		}
	}()
}
