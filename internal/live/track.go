package live

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

const mediaStreamID = "stream-p2p-av"

// Each negotiated codec has one shared encoder while at least one peer is bound.
type videoTrack struct {
	*webrtc.TrackLocalStaticRTP
	codecs     []string
	h264       *webrtc.TrackLocalStaticRTP
	primaryPkt *videoPacketizer
	h264Pkt    *videoPacketizer
	frames     [2]atomic.Uint64

	ctrlMu       sync.Mutex
	viewers      [2]int
	bound        map[*peerVideo]struct{}
	control      func(publishCtrlReq)
	lastKey      [2]time.Time
	lastWriteErr time.Time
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

func (t *videoTrack) requestKeyframe(trackIdx int) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if t.control == nil || t.viewers[trackIdx] == 0 || time.Since(t.lastKey[trackIdx]) < 300*time.Millisecond {
		return
	}
	t.lastKey[trackIdx] = time.Now()
	t.control(publishCtrlReq{ForceKeyframe: &trackIdx})
}

func (t *videoTrack) writeEncoded(trackIdx byte, data []byte, ptsUs int64, log DebugLog) {
	if int(trackIdx) >= len(t.codecs) {
		return
	}
	track, pktzr := t.TrackLocalStaticRTP, t.primaryPkt
	if trackIdx == 1 {
		track, pktzr = t.h264, t.h264Pkt
	}
	packets := pktzr.packetize(data, ptsUs)
	if len(packets) == 0 {
		return
	}
	t.frames[trackIdx].Add(1)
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
	disconnect     func()
	fallback       atomic.Bool
	ssrc           atomic.Uint32
	report         atomic.Pointer[videoReport]
	feedbackClosed atomic.Bool
	nack, pli, fir atomic.Uint32
}

func (v *peerVideo) Bind(peer webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	t := v.videoTrack
	codec, err := t.Bind(peer)
	fallback := err != nil && t.h264 != nil
	if fallback {
		codec, err = t.h264.Bind(peer)
	}
	if err == nil {
		v.fallback.Store(fallback)
		v.ssrc.Store(uint32(peer.SSRC()))
		t.ctrlMu.Lock()
		if t.bound == nil {
			t.bound = make(map[*peerVideo]struct{})
		}
		t.bound[v] = struct{}{}
		t.viewers[v.trackIndex()]++
		t.notifyViewers()
		t.ctrlMu.Unlock()
	}
	return codec, err
}

func (v *peerVideo) Unbind(peer webrtc.TrackLocalContext) error {
	idx := v.trackIndex()
	track := v.TrackLocalStaticRTP
	if idx == 1 {
		track = v.h264
	}
	if err := track.Unbind(peer); err != nil {
		return err
	}
	v.ctrlMu.Lock()
	defer v.ctrlMu.Unlock()
	if _, ok := v.bound[v]; ok {
		delete(v.bound, v)
		v.viewers[idx]--
		v.notifyViewers()
	}
	return nil
}

// Remove all bindings of a failed codec together. Late Unbind callbacks
// must not decrement a replacement viewer's count.
func (t *videoTrack) failTrack(idx int) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	for peer := range t.bound {
		if peer.trackIndex() == idx {
			delete(t.bound, peer)
			peer.disconnect()
		}
	}
	t.viewers[idx] = 0
	t.notifyViewers()
}

func (t *videoTrack) notifyViewers() {
	for idx, n := range t.viewers {
		if n == 0 {
			t.lastKey[idx] = time.Time{}
		}
	}
	if t.control != nil {
		counts := t.viewers
		t.control(publishCtrlReq{Viewers: &counts})
	}
}

func (v *peerVideo) trackIndex() int {
	if v.fallback.Load() {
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
