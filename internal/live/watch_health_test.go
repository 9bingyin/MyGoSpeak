package live

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestWatchHealthTimeout(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name              string
		packets, complete bool
		want              error
	}{
		{"no track", false, false, ErrVideoTimeout},
		{"no complete frame", true, false, ErrKeyframeTimeout},
		{"no decoder output", true, true, ErrDecoderStalled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h watchHealth
			for elapsed := time.Duration(0); elapsed <= watchTimeout; elapsed += time.Second {
				now := start.Add(elapsed)
				if tc.packets {
					h.packet(now, tc.complete, false)
				}
				pli, err := h.check(now, true, false)
				if elapsed == watchTimeout {
					if !errors.Is(err, tc.want) || pli {
						t.Fatalf("at timeout: pli=%v err=%v, want %v", pli, err, tc.want)
					}
				} else if err != nil || pli != (tc.packets && elapsed >= watchPLIInterval) {
					t.Fatalf("at %v: pli=%v err=%v", elapsed, pli, err)
				}
			}
		})
	}
}

func TestWatchHealthLossAndSilence(t *testing.T) {
	var h watchHealth
	now := time.Now()
	h.packet(now, true, false)
	h.decoded(now)
	for i := range 4 {
		now = now.Add(watchPLIInterval / 2)
		h.packet(now, false, true)
		if pli, err := h.check(now, true, false); err != nil || pli != (i%2 == 0) {
			t.Fatalf("loss %d: pli=%v err=%v", i, pli, err)
		}
	}
	now = now.Add(time.Second)
	h.packet(now, true, false)
	h.decoded(now)
	if pli, err := h.check(now.Add(2*time.Second), true, false); pli || err != nil {
		t.Fatalf("quiet stream: pli=%v err=%v", pli, err)
	}
	if pli, err := h.check(now.Add(watchTimeout), true, false); pli || !errors.Is(err, ErrVideoTimeout) {
		t.Fatalf("stopped stream: pli=%v err=%v", pli, err)
	}
}

func TestWatchHealthPauseAndReconnect(t *testing.T) {
	var h watchHealth
	now := time.Now()
	h.packet(now, true, false)
	now = now.Add(watchTimeout)
	h.packet(now, true, false)
	if pli, err := h.check(now, true, true); pli || err != nil {
		t.Fatalf("hidden preview: pli=%v err=%v", pli, err)
	}
	now = now.Add(time.Second)
	h.packet(now, true, false)
	if pli, err := h.check(now, true, false); pli || err != nil {
		t.Fatalf("resumed preview: pli=%v err=%v", pli, err)
	}
	now = now.Add(watchTimeout)
	if pli, err := h.check(now, false, false); pli || err != nil {
		t.Fatalf("disconnected: pli=%v err=%v", pli, err)
	}
	now = now.Add(watchTimeout)
	if pli, err := h.check(now, true, false); pli || err != nil {
		t.Fatalf("reconnected: pli=%v err=%v", pli, err)
	}
	if _, err := h.check(now.Add(watchTimeout), true, false); !errors.Is(err, ErrVideoTimeout) {
		t.Fatalf("no packets after recovery: %v", err)
	}
}

func TestWatchHealthReconnectNotifications(t *testing.T) {
	var h watchHealth
	var got []bool
	notify := func(v bool) { got = append(got, v) }
	h.observe(webrtc.PeerConnectionStateConnected, notify)
	h.observe(webrtc.PeerConnectionStateDisconnected, notify)
	h.observe(webrtc.PeerConnectionStateDisconnected, notify)
	h.observe(webrtc.PeerConnectionStateConnecting, notify)
	h.observe(webrtc.PeerConnectionStateConnected, notify)
	if len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("reconnecting notifications: %v", got)
	}
	h.observe(webrtc.PeerConnectionStateDisconnected, nil)
}

func TestWatchLogOmitsSignalingData(t *testing.T) {
	var got string
	log := DebugLog(func(s string) { got = s })
	log.peer(1).failure("watch", errors.New("candidate: 192.0.2.1 private-token"))
	if !strings.Contains(got, "watch") || strings.Contains(got, "private") || strings.Contains(got, "192.0.2.1") {
		t.Fatalf("unexpected diagnostic: %q", got)
	}
}
