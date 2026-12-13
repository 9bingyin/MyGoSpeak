package live

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/webrtc/v4"
	"golang.org/x/sync/errgroup"
)

func (c Config) video(ctx context.Context, log DebugLog) (*pipeline, error) {
	opts, err := Probe(c.Settings)
	if err != nil {
		return nil, err
	}
	i := slices.Index(Codecs, c.Codec)
	if i < 0 {
		return nil, errors.New("未知视频格式")
	}
	encoders := prefer(opts[i].Encoders, c.Backends[i].Encoder)
	p, err := c.startVideo(ctx, encoders, log)
	if err != nil && ctx.Err() == nil && c.Source.fallback != "" {
		c.Source.input, c.Source.fallback = c.Source.fallback, ""
		return c.startVideo(ctx, encoders, log)
	}
	return p, err
}

func (c Config) startVideo(ctx context.Context, encoders []string, log DebugLog) (*pipeline, error) {
	log.printf("capture source=%v input=%s", c.Source.Kind, c.Source.input)
	for _, name := range encoders {
		log.printf("encoder=%s codec=%s height=%d fps=%d kbps=%d", name, c.Codec, c.Height, c.FPS, c.Kbps)
		p, err := c.Source.start(ctx, c.FPS, c.spec(name))
		if err != nil {
			log.failure(name, err)
			continue
		}
		// Some drivers advertise an encoder but reject the device or preset on the first frame.
		for until := time.Now().Add(5 * time.Second); ctx.Err() == nil && time.Now().Before(until); {
			sample := gst.preroll(p.packets, uint64(100*time.Millisecond))
			if sample != 0 {
				gst.sampleUnref(sample)
				p.logCapture(log)
				return p, nil
			}
			if err = p.failure(); err != nil {
				break
			}
		}
		if err == nil && ctx.Err() == nil {
			// The preview branch is independent of the encoder. A silent capture
			// source won't start working by cycling through more encoders.
			p.logCapture(log)
			frame := gst.preroll(p.frames, 0)
			if frame == 0 {
				p.close()
				log.printf("capture timeout: no preview frame or encoded packet after 5s")
				return nil, errors.New("未收到采集画面，请确认共享来源可见且已授权")
			}
			gst.sampleUnref(frame)
			err = errors.New("no encoded packet after 5s despite receiving preview frames")
		}
		log.failure(name, err)
		if p.capture != nil && p.capture.Err() != nil {
			p.close()
			return nil, context.Cause(p.capture)
		}
		p.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("无法采集或编码 %s，请检查来源权限和视频设置", c.Codec)
}

type Events struct {
	Started func()
	Approve func(context.Context, stream.Viewer) bool
}

func (d *Display) Publish(ctx context.Context, s *stream.Streams, c Config, events Events) (result error) {
	defer func() { d.Debug.failure("publish", result) }()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	group, run := errgroup.WithContext(ctx)
	if c.Source.open != nil {
		input, release, err := c.Source.open(run)
		if err != nil {
			return err
		}
		defer release()
		c.Source.input = input
	}
	video, err := c.video(run, d.Debug)
	if err != nil {
		return err
	}
	defer video.close()
	audio, mix, err := c.Audio.open(c.AudioKbps)
	if err != nil {
		return err
	}
	if audio != nil {
		defer audio.close()
	}
	if mix != nil {
		defer mix.Close()
	}
	videoTrack, err := newVideoTrack(c.Settings)
	if err != nil {
		return err
	}
	// TS6 requires an audio m-line even when application sound is disabled.
	audioTrack, err := webrtc.NewTrackLocalStaticRTP(opus, "audio", mediaStreamID)
	if err != nil {
		return err
	}
	access := stream.AccessibilityPublic
	if c.Private {
		access = stream.AccessibilityPrivate
	}
	bitrate := c.Kbps * 1000
	d.Debug.printf("publish source=%v audio=%t access=%v", c.Source.Kind, audio != nil, access)
	pub, err := s.Publish(run, stream.PublishOptions{Name: c.Source.Name, Source: &c.Source.Kind, ViewerLimit: c.Limit, Accessibility: &access, Bitrate: &bitrate, Audio: audio != nil})
	if err != nil {
		return err
	}
	defer func() {
		timeout, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		d.Debug.failure("stop", pub.Stop(timeout, stream.StopOptions{}))
	}()
	d.Debug.printf("published stream=%s", pub.ID())
	pub.OnEnded(func(ev stream.EndedEvent) {
		d.Debug.printf("stream=%s ended: %+v", pub.ID(), ev)
		stop(context.Canceled)
	})
	slots := make(chan struct{}, max(1, c.Limit))
	pub.OnRequest(func(r *stream.JoinRequest) {
		go func() {
			log := d.Debug.peer(r.StreamID(), r.Viewer().ClientID)
			log.printf("watch requested")
			request, cancel := context.WithCancel(run)
			defer cancel()
			r.OnClosed(func(stream.RequestState) { cancel() })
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
			if err := log.serve(request, r, &peerVideo{videoTrack, request, cancel}, audioTrack); err != nil {
				log.failure("serve", err)
				if request.Err() == nil && r.State() == stream.RequestPending {
					deny("无法建立连接")
				}
			}
		}()
	})
	group.Go(func() error { return videoTrack.sendVideo(run, video, videoTrack.TrackLocalStaticRTP, d.Debug) })
	if videoTrack.h264 != nil {
		group.Go(func() error { return videoTrack.runFallback(run, video.raw, c.Settings, d.Debug) })
	}
	group.Go(func() error { return d.show(run, video, nil) })
	if audio != nil {
		group.Go(func() error {
			return audio.readPackets(run, d.Debug.rtpWriter(audioTrack))
		})
	}
	if mix != nil {
		group.Go(func() error {
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-run.Done():
					return run.Err()
				case <-tick.C:
					data, err := mix.ReadPCM()
					if err != nil {
						return err
					}
					if err := audio.send(data); err != nil {
						return err
					}
				}
			}
		})
	}
	events.Started()
	return group.Wait()
}
