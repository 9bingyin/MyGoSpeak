package live

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/webrtc/v4"

	"mygospeak/locales"
)

type Events struct {
	Started       func(id stream.ID, change func(Config) error)
	Approve       func(context.Context, stream.Viewer) bool
	ViewerChanged func(id ts.ClientID, joined bool)
}

func (c Config) publishOptions() stream.PublishOptions {
	access := stream.AccessibilityPublic
	if c.Private {
		access = stream.AccessibilityPrivate
	}
	name := c.Source.Name
	if c.Source.Kind == stream.SourceCamera {
		// A Continuity Camera name may include the device owner's name.
		name = locales.Camera()
	}
	return stream.PublishOptions{
		Name:          name,
		Source:        new(c.Source.Kind),
		ViewerLimit:   c.Limit,
		Accessibility: &access,
		Bitrate:       new(c.Kbps * 1000),
		Audio:         c.Audio.Enabled(),
	}
}

func (d *Session) Publish(ctx context.Context, s *stream.Streams, c Config, events Events) (result error) {
	defer func() {
		if c.Release != nil {
			c.Release()
		}
		d.pending.Store(nil)
		d.publishStatus.Store(nil)
		d.Debug.failure("publish", result)
	}()
	c.Settings = c.Normalized()

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	opts, err := d.manager.ProbeContext(ctx, c.SoftwareOnly)
	if err != nil {
		return err
	}
	i := slices.Index(PublishCodecs, c.Codec)
	if i < 0 {
		return ErrUnknownFormat
	}
	encoders := prefer(opts[i].Encoders, c.Backends[i].Encoder)
	if len(encoders) == 0 {
		if opts[i].EncoderErr != nil {
			return opts[i].EncoderErr
		}
		return &CodecError{Codec: c.Codec, Decoder: false}
	}
	var fallbackEncoders []string
	if c.Codec != H264 {
		fallbackEncoders = prefer(opts[0].Encoders, c.Backends[0].Encoder)
	}

	videoTrack, err := newVideoTrack(c.Settings, fallbackEncoders)
	if err != nil {
		return err
	}
	// TS6 requires an audio m-line even when application sound is disabled.
	audioTrack, err := webrtc.NewTrackLocalStaticRTP(opus, "audio", mediaStreamID)
	if err != nil {
		return err
	}

	active, err := d.prepareCapture(ctx, c, encoders, fallbackEncoders, [2]int{})
	if err != nil {
		return err
	}
	c.Release = nil

	publish := c.publishOptions()
	d.Debug.printf("publish source=%v audio=%t access=%v", c.Source.Kind, publish.Audio, *publish.Accessibility)
	pub, err := s.Publish(ctx, publish)
	if err != nil {
		active.close()
		return err
	}
	d.Debug.printf("published")
	offEnded := pub.OnEnded(func(ev stream.EndedEvent) {
		d.Debug.printf("stream ended: cause=%s reason=%d", ev.Cause, ev.Reason)
		stop(context.Canceled)
	})
	var viewerMu sync.Mutex
	refreshViewer := func(peer *rtcPeer) {
		viewerMu.Lock()
		defer viewerMu.Unlock()
		// Ending a publication closes all its peers before OnEnded is delivered.
		joined := !peer.Closed()
		if joined {
			d.rtc.add(peer)
		} else if !d.rtc.remove(peer) {
			return
		}
		if events.ViewerChanged != nil && !pub.Ended() && ctx.Err() == nil {
			events.ViewerChanged(peer.ClientID(), joined)
		}
	}
	slots := make(chan struct{}, max(1, c.Limit))
	offRequest := pub.OnRequest(func(r *stream.JoinRequest) {
		go func() {
			log := d.Debug.peer(r.Viewer().ClientID)
			log.printf("watch requested")
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			defer r.OnClosed(func(stream.RequestState) { cancel() })()
			deny := func(reason string) { log.failure("deny", r.Deny(request, stream.DenyOptions{Reason: reason})) }
			if c.Limit > 0 {
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				default:
					deny(locales.StreamFull())
					return
				}
			}
			if c.Private && !events.Approve(request, r.Viewer()) {
				deny(locales.NotApproved())
				return
			}
			if err := d.manager.serve(log, request, r, &peerVideo{videoTrack: videoTrack, disconnect: cancel}, audioTrack, refreshViewer); err != nil {
				log.failure("serve", err)
				if request.Err() == nil && r.State() == stream.RequestPending {
					deny(locales.CannotConnect())
				}
			}
		}()
	})
	defer func() {
		stop(nil)
		timeout, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		d.Debug.failure("stop", pub.Stop(timeout, stream.StopOptions{}))
		offRequest()
		offEnded()
	}()

	next := make(chan captureChange)
	if events.Started != nil {
		current := c
		var changeMu sync.Mutex
		events.Started(pub.ID(), func(config Config) error {
			changeMu.Lock()
			defer changeMu.Unlock()
			if ctx.Err() != nil {
				if config.Release != nil {
					config.Release()
				}
				return context.Cause(ctx)
			}
			config.Settings = config.Normalized()
			change := captureChange{result: make(chan captureResult, 1)}
			if current.canUpdate(config) {
				change.update = &publishUpdate{Settings: config.Settings, Audio: config.Audio}
			} else {
				videoTrack.ctrlMu.Lock()
				viewers := videoTrack.viewers
				videoTrack.ctrlMu.Unlock()
				capture, err := d.prepareCapture(ctx, config, encoders, fallbackEncoders, viewers)
				if err != nil {
					if config.Release != nil {
						config.Release()
					}
					return err
				}
				change.capture = capture
			}
			if err := change.apply(ctx, next, d.Debug); err != nil {
				if change.capture != nil {
					change.capture.close()
				}
				return err
			}
			current = config
			return nil
		})
	}

	return d.forwardCapture(ctx, active, videoTrack, audioTrack, next)
}

func (c Config) canUpdate(next Config) bool {
	same := c.Source.SameDevice(next.Source) || c.Source.openFD != nil && next.Source.openFD != nil && next.Release == nil
	return same && (isCamera(c.Source.CapKind) || c.Height == next.Height && c.FPS == next.FPS)
}

type captureChange struct {
	capture *publishCapture
	update  *publishUpdate
	result  chan captureResult
}

type captureResult struct {
	retry [2]int
	err   error
}

func (c captureChange) apply(ctx context.Context, next chan<- captureChange, log DebugLog) error {
	for {
		select {
		case next <- c:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		result := <-c.result
		if result.retry == [2]int{} {
			return result.err
		}
		if err := c.capture.warm(ctx, result.retry, log, func() error {
			return c.capture.wp.in.sendJSON(msgPublishCtrl, publishCtrlReq{Viewers: &result.retry})
		}); err != nil {
			return err
		}
	}
}

func (d *Session) forwardCapture(ctx context.Context, active *publishCapture, videoTrack *videoTrack, audioTrack *webrtc.TrackLocalStaticRTP, next <-chan captureChange) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var retiring sync.WaitGroup
	defer retiring.Wait()
	defer func() {
		d.detachShm(active.ring)
		active.close()
	}()
	active.start(d)
	paused := d.Paused.Load()
	bind := func(p *publishCapture) captureResult {
		videoTrack.ctrlMu.Lock()
		defer videoTrack.ctrlMu.Unlock()
		if p != active {
			p.discardIdleTracks(videoTrack.viewers)
			if !tracksReady(videoTrack.viewers, p.first) {
				return captureResult{retry: videoTrack.viewers}
			}
		}
		ctrl := publishCtrlReq{Viewers: &videoTrack.viewers, PreviewPaused: &paused}
		if err := p.wp.in.sendJSON(msgPublishCtrl, ctrl); err != nil {
			return captureResult{err: err}
		}
		videoTrack.lastKey = [2]time.Time{}
		videoTrack.control = func(ctrl publishCtrlReq) {
			if ctrl.ForceKeyframe != nil {
				d.Debug.printf("force keyframe track=%d", *ctrl.ForceKeyframe)
			}
			if err := p.wp.in.sendJSON(msgPublishCtrl, ctrl); err != nil {
				stop(err)
			}
		}
		return captureResult{}
	}
	if result := bind(active); result.err != nil {
		return result.err
	}
	defer func() {
		videoTrack.ctrlMu.Lock()
		videoTrack.control = nil
		videoTrack.ctrlMu.Unlock()
	}()

	opusPkt := newOpusPacketizer()
	writeAudio := d.Debug.rtpPacketWriter(audioTrack)
	const stallTimeout = 8 * time.Second
	watchdog := time.NewTimer(stallTimeout)
	defer watchdog.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	changes := next
	var updating chan captureResult
	defer func() {
		if updating != nil {
			updating <- captureResult{err: context.Canceled}
		}
	}()
	var lastPTS, offset int64
	for {
		var msg captureMessage
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-watchdog.C:
			return ErrNoCaptureStatus
		case <-tick.C:
			resume := d.resumed.Swap(false)
			if value := d.Paused.Load(); value != paused || resume {
				paused = value
				if err := active.wp.in.sendJSON(msgPublishCtrl, publishCtrlReq{PreviewPaused: &paused, Resume: resume}); err != nil {
					return err
				}
			}
			continue
		case change := <-changes:
			if change.update != nil {
				updating = change.result
				changes = nil
				if err := active.wp.in.sendJSON(msgPublishCtrl, publishCtrlReq{Update: change.update}); err != nil {
					return err
				}
				// In-flight frames from the old settings must not shorten this deadline.
				watchdog.Reset(captureStartupTimeout)
				continue
			}
			p := change.capture
			if result := bind(p); result.err != nil || result.retry != [2]int{} {
				change.result <- result
				continue
			}
			if p.reusePermission {
				p.release, active.release = active.release, nil
			}
			active.stopPreview()
			retiring.Go(active.close)
			active = p
			active.start(d)
			// Each worker starts PTS at zero. Keep both negotiated RTP clocks moving forward.
			offset = lastPTS + 1_000_000/int64(p.fps)
			change.result <- captureResult{}
			watchdog.Reset(stallTimeout)
			continue
		case <-active.closed:
			return ErrPortalClosed
		case msg = <-active.messages:
			select {
			case <-active.closed:
				return ErrPortalClosed
			default:
			}
		}
		if msg.err != nil {
			return msg.err
		}
		kind, payload := msg.kind, msg.payload
		switch kind {
		case msgPublishUpdated:
			if updating == nil {
				continue
			}
			var err error
			if len(payload) > 0 {
				err = workerError(string(payload))
			}
			updating <- captureResult{err: err}
			updating = nil
			changes = next
			watchdog.Reset(stallTimeout)
		case msgPublishStatus:
			var status publishStatus
			if err := json.Unmarshal(payload, &status); err != nil {
				return err
			}
			d.publishStatus.Store(&status)
			if updating == nil {
				watchdog.Reset(stallTimeout)
			}
		case msgEncodedVideo:
			trackIdx, _, ptsUs, data, err := decodeVideoPayload(payload)
			if err != nil {
				return err
			}
			if updating == nil {
				watchdog.Reset(stallTimeout)
			}
			ptsUs += offset
			lastPTS = max(lastPTS, ptsUs)
			videoTrack.writeEncoded(trackIdx, data, ptsUs, d.Debug)
		case msgTrackError:
			idx, cause := decodeTrackError(payload)
			if idx < 0 {
				return cause
			}
			d.Debug.printf("encoder track=%d unavailable: %v", idx, cause)
			videoTrack.failTrack(idx)
		case msgAudioStatus:
			if len(payload) > 0 {
				d.Debug.printf("live audio interrupted: %s", payload)
			}
			if d.OnAudioLost != nil {
				d.OnAudioLost(len(payload) > 0)
			}
		case msgEncodedAudio:
			samples, opusData, err := decodeAudioPayload(payload)
			if err != nil {
				return err
			}
			writeAudio(opusPkt.packetize(opusData, samples))
		case msgLog:
			d.Debug.printf("%s", string(payload))
		}
	}
}

func (d *Session) EncoderStatus() string {
	status := d.publishStatus.Load()
	if status == nil {
		return ""
	}
	var parts []string
	for i, name := range status.Encoders {
		if name != "" {
			parts = append(parts, locales.ViewerCount(name, status.Viewers[i]))
		}
	}
	if len(parts) == 0 {
		return locales.WaitingViewers()
	}
	return strings.Join(parts, " / ")
}
