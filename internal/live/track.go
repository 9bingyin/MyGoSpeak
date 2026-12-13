package live

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

const mediaStreamID = "stream-p2p-av"

// Each peer negotiates one video codec. Peers that need H.264 share a
// second encoder inside the publish worker, enabled only while they are watching.
type videoTrack struct {
	*webrtc.TrackLocalStaticRTP
	codecs     []string
	h264       *webrtc.TrackLocalStaticRTP
	primaryPkt *videoPacketizer
	h264Pkt    *videoPacketizer
	frames     atomic.Uint64
	h264Frames atomic.Uint64
	viewers    atomic.Int32

	ctrlMu          sync.Mutex
	onFallback      func(active bool)
	onKeyframe      func(trackIdx int)
	lastKeyPrimary  time.Time
	lastKeyFallback time.Time
	lastWriteErr    time.Time
}

func newVideoTrack(s Settings, h264Encoders []string) (*videoTrack, error) {
	primary, err := webrtc.NewTrackLocalStaticRTP(videoCodec(s.Codec), "video", mediaStreamID)
	if err != nil {
		return nil, err
	}
	t := &videoTrack{
		TrackLocalStaticRTP: primary,
		codecs:              []string{s.Codec},
		primaryPkt:          newVideoPacketizer(s.Codec),
	}
	if s.Codec == H264 || len(h264Encoders) == 0 {
		return t, nil
	}
	t.h264, err = webrtc.NewTrackLocalStaticRTP(videoCodec(H264), "video", mediaStreamID)
	if err != nil {
		return nil, err
	}
	t.h264Pkt = newVideoPacketizer(H264)
	t.codecs = append(t.codecs, H264)
	return t, nil
}

func (t *videoTrack) setCallbacks(onFallback func(bool), onKeyframe func(int)) {
	t.ctrlMu.Lock()
	t.onFallback = onFallback
	t.onKeyframe = onKeyframe
	t.ctrlMu.Unlock()
}

func (t *videoTrack) requestKeyframe(trackIdx int) {
	now := time.Now()
	t.ctrlMu.Lock()
	cb := t.onKeyframe
	if cb == nil {
		t.ctrlMu.Unlock()
		return
	}
	switch trackIdx {
	case 0:
		if now.Sub(t.lastKeyPrimary) < 300*time.Millisecond {
			t.ctrlMu.Unlock()
			return
		}
		t.lastKeyPrimary = now
	case 1:
		if now.Sub(t.lastKeyFallback) < 300*time.Millisecond {
			t.ctrlMu.Unlock()
			return
		}
		t.lastKeyFallback = now
	default:
		if now.Sub(t.lastKeyPrimary) < 300*time.Millisecond && now.Sub(t.lastKeyFallback) < 300*time.Millisecond {
			t.ctrlMu.Unlock()
			return
		}
		t.lastKeyPrimary = now
		t.lastKeyFallback = now
	}
	t.ctrlMu.Unlock()
	cb(trackIdx)
}

func (t *videoTrack) writeEncoded(trackIdx byte, data []byte, ptsUs int64, log DebugLog) {
	var (
		track *webrtc.TrackLocalStaticRTP
		pktzr *videoPacketizer
		count *atomic.Uint64
	)
	if trackIdx == 1 {
		if t.h264 == nil || t.h264Pkt == nil {
			return
		}
		track = t.h264
		pktzr = t.h264Pkt
		count = &t.h264Frames
	} else {
		track = t.TrackLocalStaticRTP
		pktzr = t.primaryPkt
		count = &t.frames
	}
	packets := pktzr.packetize(data, ptsUs)
	if len(packets) == 0 {
		return
	}
	count.Add(1)
	for _, p := range packets {
		if err := track.WriteRTP(p); err != nil {
			t.ctrlMu.Lock()
			shouldLog := time.Since(t.lastWriteErr) >= time.Second
			if shouldLog {
				t.lastWriteErr = time.Now()
			}
			t.ctrlMu.Unlock()
			if shouldLog {
				log.failure("write video RTP", err)
			}
		}
	}
}

// peerVideo wraps the shared videoTrack so we remember whether this specific peer
// bound to the primary codec or the H.264 fallback track.
type peerVideo struct {
	*videoTrack
	usesH264 atomic.Bool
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
	v.usesH264.Store(true)
	t.changeFallbackViewers(1)
	return codec, err
}

func (v *peerVideo) Unbind(peer webrtc.TrackLocalContext) error {
	t := v.videoTrack
	if !v.usesH264.Load() {
		return t.TrackLocalStaticRTP.Unbind(peer)
	}
	err := t.h264.Unbind(peer)
	if err == nil {
		t.changeFallbackViewers(-1)
	}
	return err
}

func (t *videoTrack) changeFallbackViewers(delta int32) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	n := t.viewers.Add(delta)
	if (n == 0 || n == 1 && delta > 0) && t.onFallback != nil {
		t.onFallback(n > 0)
	}
}

func (v *peerVideo) keyframeTrackIndex() int {
	if v.usesH264.Load() {
		return 1
	}
	return 0
}

// A departing viewer must not stop the shared audio sender.
func (log DebugLog) rtpPacketWriter(track *webrtc.TrackLocalStaticRTP) func(*rtp.Packet) {
	var lastError time.Time
	return func(pkt *rtp.Packet) {
		if pkt == nil {
			return
		}
		if err := track.WriteRTP(pkt); err != nil && time.Since(lastError) >= time.Second {
			log.failure("write "+track.Kind().String()+" RTP", err)
			lastError = time.Now()
		}
	}
}
