package live

import (
	"context"
	"testing"
	"time"

	"github.com/go-macos/screencapture"
)

func TestSCKIdleWindow(t *testing.T) {
	c := sckCapture{windowID: 1}
	for _, tc := range []struct {
		status  sckWindowStatus
		reason  string
		wantErr error
	}{
		{sckWindowStatus{window: screencapture.Window{OnScreen: true}}, "", nil},
		{sckWindowStatus{window: screencapture.Window{Active: true}}, "", nil},
		{sckWindowStatus{err: context.DeadlineExceeded}, "", nil},
		{sckWindowStatus{}, "unavailable", nil},
		{sckWindowStatus{err: screencapture.ErrNotFound}, "", screencapture.ErrNotFound},
		{sckWindowStatus{err: screencapture.ErrPermissionDenied}, "", screencapture.ErrPermissionDenied},
	} {
		check := make(chan sckWindowStatus, 1)
		check <- tc.status
		c.check, c.checkAt = check, time.Now()
		frame, err := c.idleFrame()
		if frame.PauseReason != tc.reason || err != tc.wantErr || c.checkAt.IsZero() {
			t.Fatalf("idle window %+v: reason=%q err=%v next=%v", tc.status, frame.PauseReason, err, c.checkAt)
		}
	}
}

func TestSCKTargetSize(t *testing.T) {
	content := &screencapture.Content{
		Displays: []screencapture.Display{{
			ID: 1, Width: 1920, Height: 1080, PixelWidth: 3840, PixelHeight: 2160,
			Frame: screencapture.Rect{W: 1920, H: 1080},
		}},
		Windows: []screencapture.Window{{ID: 2, Frame: screencapture.Rect{W: 900, H: 600}}},
	}
	check := func(kind string, id uint32, w, h int) {
		t.Helper()
		gotW, gotH, err := sckTargetSize(content, kind, id, 720)
		if err != nil || gotW != w || gotH != h {
			t.Fatalf("%s: got %dx%d, %v; want %dx%d", kind, gotW, gotH, err, w, h)
		}
	}
	check("sck_display", 1, 1280, 720)
	check("sck_window", 2, 1080, 720)
	content.Windows[0].Frame = screencapture.Rect{W: 400, H: 300}
	check("sck_window", 2, 0, 0)
	content.Windows[0].Frame = screencapture.Rect{X: 1500, W: 900, H: 600}
	check("sck_window", 2, 0, 0)
}
