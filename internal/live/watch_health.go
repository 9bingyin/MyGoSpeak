package live

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

const (
	watchTimeout     = captureStartupTimeout
	watchPLIInterval = time.Second
)

// OnTrack may not run until the first RTP packet. Start the clock at the
// connection instead, then give assembly and decoding their own startup window.
type watchHealth struct {
	reconnecting bool // monitor goroutine only
	resync       atomic.Bool

	mu sync.Mutex
	// Each clock starts once its input is available and resets on progress.
	packetSince, frameSince, outputSince time.Time
	writeStarted, lastPLI                time.Time
	needPLI                              bool
}

func (h *watchHealth) observe(state webrtc.PeerConnectionState, notify func(bool)) {
	if state != webrtc.PeerConnectionStateDisconnected && state != webrtc.PeerConnectionStateConnected {
		return
	}
	reconnecting := state == webrtc.PeerConnectionStateDisconnected
	if reconnecting == h.reconnecting {
		return
	}
	h.reconnecting = reconnecting
	if reconnecting {
		h.resync.Store(true)
	}
	if notify != nil {
		notify(reconnecting)
	}
}

func (h *watchHealth) decoded(now time.Time) {
	h.mu.Lock()
	h.outputSince = now
	h.mu.Unlock()
}

func (h *watchHealth) packet(now time.Time, complete, needPLI bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.packetSince = now
	if h.frameSince.IsZero() || complete {
		h.frameSince = now
	}
	if complete && h.outputSince.IsZero() {
		h.outputSince = now
	}
	h.needPLI = h.needPLI || needPLI
}

func (h *watchHealth) check(now time.Time, connected, paused bool) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.writeStarted.IsZero() && now.Sub(h.writeStarted) >= 8*time.Second {
		return false, ErrDecoderStalled
	}
	if !connected {
		// Let Pion recover or report Failed. Don't charge downtime to the video.
		h.packetSince, h.frameSince, h.outputSince = time.Time{}, time.Time{}, time.Time{}
		h.needPLI = false
		return false, nil
	}
	if h.packetSince.IsZero() {
		h.packetSince = now
	}
	if now.Sub(h.packetSince) >= watchTimeout {
		return false, ErrVideoTimeout
	}
	if h.frameSince.IsZero() {
		return false, nil
	}
	if now.Sub(h.frameSince) >= watchTimeout {
		return false, ErrKeyframeTimeout
	}
	// Hidden packets are still decoded, but the worker omits display IPC.
	if paused {
		h.outputSince = time.Time{}
	}
	if !h.outputSince.IsZero() && now.Sub(h.outputSince) >= watchTimeout {
		return false, ErrDecoderStalled
	}
	if !h.packetSince.After(h.lastPLI) || now.Sub(h.packetSince) >= watchPLIInterval || now.Sub(h.lastPLI) < watchPLIInterval {
		return false, nil
	}
	missingFrame := now.Sub(h.frameSince) >= watchPLIInterval
	missingOutput := !h.outputSince.IsZero() && now.Sub(h.outputSince) >= watchPLIInterval
	if !h.needPLI && !missingFrame && !missingOutput {
		return false, nil
	}
	h.needPLI = false
	h.lastPLI = now
	return true, nil
}

func (d *Session) monitorWatch(ctx context.Context, pc *webrtc.PeerConnection, health *watchHealth, cancel context.CancelCauseFunc) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			state := pc.ConnectionState()
			health.observe(state, d.OnReconnecting)
			pli, err := health.check(time.Now(), state == webrtc.PeerConnectionStateConnected, d.Paused.Load())
			if err != nil {
				d.Debug.printf("watch video timeout: %v", err)
				cancel(err)
				return
			}
			if video := d.inbound.Load(); pli && video != nil {
				d.Debug.printf("request keyframe ssrc=%d", video.ssrc)
				d.Debug.failure("send PLI", pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(video.ssrc)}}))
			}
		}
	}
}
