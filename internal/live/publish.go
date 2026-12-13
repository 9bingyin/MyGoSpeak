package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/webrtc/v4"
)

type Events struct {
	Started       func()
	Approve       func(context.Context, stream.Viewer) bool
	ViewerChanged func(joined bool)
}

func (d *Display) Publish(ctx context.Context, s *stream.Streams, c Config, events Events) (result error) {
	defer func() {
		d.pending.Store(nil)
		d.publishStatus.Store(nil)
		d.Debug.failure("publish", result)
	}()
	c.Settings = c.Settings.Normalize()

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	opts, err := ProbeContext(ctx, c.Settings)
	if err != nil {
		return err
	}
	i := slices.Index(Codecs, c.Codec)
	if i < 0 {
		return errors.New("未知视频格式")
	}
	encoders := prefer(opts[i].Encoders, c.Backends[i].Encoder)
	if len(encoders) == 0 {
		return fmt.Errorf("未找到可用的 %s 视频编码器", c.Codec)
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
		defer fd.Close()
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
	defer preview.Close()
	wp, err := startWorker(extraFD, "publish-"+c.Codec, writer)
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
		if result != nil && !errors.Is(result, context.Canceled) {
			if detail := wp.stderrTail(); detail != "" {
				d.Debug.printf("publish stderr: %s", detail)
			}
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
		Audio:            c.Audio,
		ExcludePID:       uint32(os.Getpid()),
	}
	d.Debug.printf("capture source=%v kind=%s target=%s codec=%s height=%d fps=%d kbps=%d",
		c.Source.Kind, req.CapKind, req.Target, c.Codec, c.Height, c.FPS, c.Kbps)

	if err := wp.in.sendJSON(msgPublishStart, req); err != nil {
		return err
	}

	startup := time.AfterFunc(15*time.Second, func() { stop(errors.New("媒体进程启动超时，请检查采集设备")) })
	defer startup.Stop()
	var ready publishReadyResp
	for {
		kind, payload, err := wp.out.recv()
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return wp.exitError("媒体进程意外退出", err)
		}
		switch kind {
		case msgLog:
			d.Debug.printf("%s", string(payload))
		case msgError:
			return errors.New(string(payload))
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
			if kind == msgYUVFrame && !d.Paused.Load() {
				d.Debug.failure("preview frame", d.queueFrame(payload))
			}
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

	access := stream.AccessibilityPublic
	if c.Private {
		access = stream.AccessibilityPrivate
	}
	bitrate := c.Kbps * 1000
	hasAudio := c.Audio.Enabled()
	d.Debug.printf("publish source=%v audio=%t access=%v", c.Source.Kind, hasAudio, access)
	pub, err := s.Publish(ctx, stream.PublishOptions{
		Name:          c.Source.Name,
		Source:        &c.Source.Kind,
		ViewerLimit:   c.Limit,
		Accessibility: &access,
		Bitrate:       &bitrate,
		Audio:         hasAudio,
	})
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
				events.ViewerChanged(true)
			}
		})()
		defer s.OnViewerLeft(func(ev stream.ViewerEvent) {
			if ev.Info.ID == pub.ID() {
				events.ViewerChanged(false)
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
					deny("观众已满")
					return
				}
			}
			if c.Private && !events.Approve(request, r.Viewer()) {
				deny("未获批准")
				return
			}
			if err := log.serve(request, r, &peerVideo{videoTrack: videoTrack}, audioTrack); err != nil {
				log.failure("serve", err)
				if request.Err() == nil && r.State() == stream.RequestPending {
					deny("无法建立连接")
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
	watchdog := time.AfterFunc(stallTimeout, func() { stop(errors.New("媒体进程超时，未收到画面或采集状态")) })
	defer watchdog.Stop()

	for {
		kind, payload, err := wp.out.recv()
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return wp.exitError("媒体进程中断", err)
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
			return errors.New(string(payload))
		}
	}
}

func (d *Display) EncoderStatus() string {
	status := d.publishStatus.Load()
	if status == nil {
		return ""
	}
	var parts []string
	for i, name := range status.Encoders {
		if name != "" {
			parts = append(parts, fmt.Sprintf("%s · %d 人", name, status.Viewers[i]))
		}
	}
	if len(parts) == 0 {
		return "等待观众，编码器已停用"
	}
	return strings.Join(parts, " / ")
}
