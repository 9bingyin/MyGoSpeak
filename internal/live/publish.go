package live

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/webrtc/v4"

	"mygospeak/locales"
)

type Events struct {
	Started       func()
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

	var extraFD *os.File
	target := c.Source.Target
	if c.Source.openFD != nil {
		fd, t, err := c.Source.openFD(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = fd.Close() }()
		extraFD = fd
		target = t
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

	preview, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = preview.Close() }()
	previewShm, shmErr := createShmRing()
	if shmErr != nil {
		d.Debug.printf("preview shm unavailable, falling back to pipe: %v", shmErr)
	} else {
		d.attachShm(previewShm)
		defer func() {
			d.detachShm(previewShm)
			previewShm.unlink()
		}()
	}
	wp, err := d.manager.startWorker(extraFD, "publish-"+c.Codec, writer, d.Debug)
	_ = writer.Close()
	if err != nil {
		return err
	}
	var previewDone chan struct{}
	defer func() {
		wp.close()
		if previewDone != nil {
			<-previewDone
		}
	}()

	stopWorker := context.AfterFunc(ctx, wp.close)
	defer stopWorker()

	req := publishStartReq{
		Settings:         c.Settings,
		Encoders:         encoders,
		FallbackEncoders: fallbackEncoders,
		CapKind:          c.Source.CapKind,
		Target:           target,
		HasExtraFD:       extraFD != nil,
		PreviewFD:        wp.previewFD,
		PreviewShm:       previewShm.Name(),
		Audio:            c.Audio,
		ExcludePID:       uint32(os.Getpid()),
	}
	d.Debug.printf("capture source=%v kind=%s codec=%s height=%d fps=%d kbps=%d",
		c.Source.Kind, req.CapKind, c.Codec, c.Height, c.FPS, c.Kbps)

	if err := wp.in.sendJSON(msgPublishStart, req); err != nil {
		return err
	}

	startup := time.AfterFunc(15*time.Second, func() { stop(ErrWorkerTimeout) })
	defer startup.Stop()
	var ready publishReadyResp
	for {
		kind, payload, err := wp.out.recv()
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return wp.exitError(err)
		}
		switch kind {
		case msgLog:
			d.Debug.printf("%s", string(payload))
		case msgError:
			return workerError(string(payload))
		case msgPublishReady:
			if err := json.Unmarshal(payload, &ready); err != nil {
				return err
			}
			goto published
		}
	}

published:
	if !startup.Stop() {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	previewDone = make(chan struct{})
	go func() {
		defer close(previewDone)
		in := newIPCReader(preview)
		for {
			kind, payload, err := in.recvFor(d)
			if err != nil {
				return
			}
			d.Debug.failure("preview frame", d.receiveFrame(wp, previewShm, kind, payload))
		}
	}()
	d.Debug.printf("ready backend=%s color=%s %dx%d",
		ready.BackendInfo, ready.ColorInfo, ready.Width, ready.Height)

	videoTrack.control = func(ctrl publishCtrlReq) {
		if ctrl.ForceKeyframe != nil {
			d.Debug.printf("force keyframe track=%d", *ctrl.ForceKeyframe)
		}
		if err := wp.in.sendJSON(msgPublishCtrl, ctrl); err != nil {
			stop(err)
		}
	}

	publish := c.publishOptions()
	d.Debug.printf("publish source=%v audio=%t access=%v", c.Source.Kind, publish.Audio, *publish.Accessibility)
	pub, err := s.Publish(ctx, publish)
	if err != nil {
		return err
	}
	d.Debug.printf("published stream=%s", pub.ID())
	offEnded := pub.OnEnded(func(ev stream.EndedEvent) {
		d.Debug.printf("stream=%s ended: %+v", pub.ID(), ev)
		stop(context.Canceled)
	})
	if events.ViewerChanged != nil {
		defer s.OnViewerJoined(func(ev stream.ViewerEvent) {
			if ev.Info.ID == pub.ID() {
				events.ViewerChanged(ev.ClientID, true)
			}
		})()
		defer s.OnViewerLeft(func(ev stream.ViewerEvent) {
			if ev.Info.ID == pub.ID() {
				events.ViewerChanged(ev.ClientID, false)
			}
		})()
	}
	slots := make(chan struct{}, max(1, c.Limit))
	offRequest := pub.OnRequest(func(r *stream.JoinRequest) {
		go func() {
			log := d.Debug.peer(r.StreamID(), r.Viewer().ClientID)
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
			if err := d.manager.serve(log, request, r, &peerVideo{videoTrack: videoTrack}, audioTrack); err != nil {
				log.failure("serve", err)
				if request.Err() == nil && r.State() == stream.RequestPending {
					deny(locales.CannotConnect())
				}
			}
		}()
	})
	defer func() {
		timeout, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		d.Debug.failure("stop", pub.Stop(timeout, stream.StopOptions{}))
		offRequest()
		offEnded()
	}()

	pauseDone := make(chan struct{})
	defer close(pauseDone)
	go func() {
		lastPaused := d.Paused.Load()
		_ = wp.in.sendJSON(msgPublishCtrl, publishCtrlReq{PreviewPaused: &lastPaused})
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pauseDone:
				return
			case <-tick.C:
				if p := d.Paused.Load(); p != lastPaused {
					lastPaused = p
					_ = wp.in.sendJSON(msgPublishCtrl, publishCtrlReq{PreviewPaused: &lastPaused})
				}
			}
		}
	}()

	if events.Started != nil {
		events.Started()
	}

	opusPkt := newOpusPacketizer()
	writeAudio := d.Debug.rtpPacketWriter(audioTrack)
	const stallTimeout = 8 * time.Second
	watchdog := time.AfterFunc(stallTimeout, func() { stop(ErrNoCaptureStatus) })
	defer watchdog.Stop()

	for {
		kind, payload, err := wp.out.recv()
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return wp.exitError(err)
		}
		switch kind {
		case msgPublishStatus:
			var status publishStatus
			if err := json.Unmarshal(payload, &status); err != nil {
				return err
			}
			d.publishStatus.Store(&status)
			watchdog.Reset(stallTimeout)
		case msgEncodedVideo:
			trackIdx, _, ptsUs, data, err := decodeVideoPayload(payload)
			if err != nil {
				return err
			}
			watchdog.Reset(stallTimeout)
			videoTrack.writeEncoded(trackIdx, data, ptsUs, d.Debug)
		case msgEncodedAudio:
			samples, opusData, err := decodeAudioPayload(payload)
			if err != nil {
				return err
			}
			writeAudio(opusPkt.packetize(opusData, samples))
		case msgLog:
			d.Debug.printf("%s", string(payload))
		case msgError:
			return workerError(string(payload))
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
