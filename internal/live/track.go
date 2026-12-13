package live

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"golang.org/x/sync/errgroup"
)

const mediaStreamID = "stream-p2p-av"

// Each peer negotiates one video codec. Peers that need H.264 share a
// second encoder, fed from the same capture only while they are watching.
type videoTrack struct {
	*webrtc.TrackLocalStaticRTP
	codecs     []string
	h264       *webrtc.TrackLocalStaticRTP
	encoders   []string
	keyframe   atomic.Uint64
	frames     atomic.Uint64
	h264Frames atomic.Uint64
	viewers    atomic.Int32
	wake       chan struct{}
	failed     chan struct{}
}

func newVideoTrack(s Settings) (*videoTrack, error) {
	primary, err := webrtc.NewTrackLocalStaticRTP(videoCodec(s.Codec), "video", mediaStreamID)
	if err != nil {
		return nil, err
	}
	t := &videoTrack{TrackLocalStaticRTP: primary, codecs: []string{s.Codec}}
	if s.Codec == H264 {
		return t, nil
	}
	opts, err := Probe(s)
	if err != nil {
		return nil, err
	}
	t.encoders = prefer(opts[0].Encoders, s.Backends[0].Encoder)
	if len(t.encoders) == 0 {
		return t, nil
	}
	t.h264, err = webrtc.NewTrackLocalStaticRTP(videoCodec(H264), "video", mediaStreamID)
	if err != nil {
		return nil, err
	}
	t.codecs = append(t.codecs, H264)
	t.wake = make(chan struct{}, 1)
	t.failed = make(chan struct{})
	return t, nil
}

// A failed secondary encoder only ends peers that negotiated H.264.
type peerVideo struct {
	*videoTrack
	ctx    context.Context
	cancel context.CancelFunc
}

func (v *peerVideo) Bind(peer webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	t := v.videoTrack
	codec, err := t.TrackLocalStaticRTP.Bind(peer)
	if err == nil || t.h264 == nil {
		return codec, err
	}
	codec, err = t.h264.Bind(peer)
	if err != nil {
		return codec, err
	}
	go func() {
		select {
		case <-v.ctx.Done():
		case <-t.failed:
			v.cancel()
		}
	}()
	if t.viewers.Add(1) == 1 {
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
	return codec, err
}

func (t *videoTrack) Unbind(peer webrtc.TrackLocalContext) error {
	err := t.TrackLocalStaticRTP.Unbind(peer)
	if err == nil || t.h264 == nil {
		return err
	}
	if err = t.h264.Unbind(peer); err == nil {
		t.viewers.Add(-1)
	}
	return err
}

// A departing viewer must not stop the shared encoder.
func (log DebugLog) rtpWriter(track *webrtc.TrackLocalStaticRTP) func([]byte) error {
	var lastError time.Time
	return func(packet []byte) error {
		if _, err := track.Write(packet); err != nil && time.Since(lastError) >= time.Second {
			log.failure("write "+track.Kind().String()+" RTP", err)
			lastError = time.Now()
		}
		return nil
	}
}

func (t *videoTrack) sendVideo(ctx context.Context, p *pipeline, track *webrtc.TrackLocalStaticRTP, log DebugLog) error {
	var served uint64
	var last time.Time
	write := log.rtpWriter(track)
	frames := &t.frames
	if track == t.h264 {
		frames = &t.h264Frames
	}
	return p.readPackets(ctx, func(packet []byte) error {
		// Only the pipeline owner touches GStreamer. Coalesce requests from all viewers.
		if requested := t.keyframe.Load(); requested != served && time.Since(last) >= 300*time.Millisecond {
			served, last = requested, time.Now()
			ok := p.forceKeyframe(track.Codec().MimeType != webrtc.MimeTypeH264)
			log.printf("force keyframe codec=%s accepted=%t", track.Codec().MimeType, ok)
		}
		if log != nil && len(packet) >= 12 && packet[1]&0x80 != 0 { // RTP marker ends a video frame.
			frames.Add(1)
		}
		return write(packet)
	})
}

func (t *videoTrack) runFallback(ctx context.Context, raw uintptr, s Settings, log DebugLog) error {
	s.Codec = H264
watch:
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.wake:
		}
		for _, name := range t.encoders {
			if ctx.Err() != nil || t.viewers.Load() == 0 {
				continue watch
			}
			p, err := startPipeline("appsrc name=input is-live=true format=time max-buffers=2 leaky-type=downstream" + s.encode(name))
			if err != nil {
				log.failure(name, err)
				continue
			}
			err = t.sendFallback(ctx, raw, p, log)
			p.close()
			log.failure(name, err)
			if errors.Is(err, context.Canceled) {
				continue watch
			}
		}
		close(t.failed)
		return nil
	}
}

func (t *videoTrack) sendFallback(ctx context.Context, raw uintptr, p *pipeline, log DebugLog) error {
	group, run := errgroup.WithContext(ctx)
	group.Go(func() error { return t.sendVideo(run, p, t.h264, log) })
	group.Go(func() error {
		for run.Err() == nil && t.viewers.Load() > 0 {
			sample := gst.pull(raw, uint64(100*time.Millisecond))
			if sample == 0 {
				continue
			}
			result := gst.pushSample(p.input, sample)
			gst.sampleUnref(sample)
			if result != 0 {
				return errors.New("H.264 编码已停止")
			}
		}
		return context.Canceled
	})
	return group.Wait()
}
