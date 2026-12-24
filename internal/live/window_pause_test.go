//go:build !darwin

package live

import (
	"bytes"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

type stillSource struct {
	liveengine.Engine
	opens, closes int
	fresh         bool
	next          func() (liveengine.CapturedFrameInfo, error)
}

func (s *stillSource) OpenCapture(liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	if s.opens != s.closes {
		return nil, os.ErrExist
	}
	s.opens++
	s.fresh = s.opens <= 2 // No frames on the second restore.
	return s, nil
}

func (s *stillSource) Close() error                 { s.closes++; return nil }
func (s *stillSource) BackendInfo() (string, error) { return "still", nil }
func (s *stillSource) NextFrame(int, *native.Buffer) (liveengine.CapturedFrameInfo, error) {
	if s.next != nil {
		return s.next()
	}
	if !s.fresh {
		return liveengine.CapturedFrameInfo{}, nil
	}
	s.fresh = false
	return liveengine.CapturedFrameInfo{Image: liveengine.YUVFrameInfo{HasFrame: true, Width: 640, Height: 360, PTSUs: int64(s.opens)}}, nil
}

func TestStalledCameraReopensOnce(t *testing.T) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	synctest.Test(t, func(t *testing.T) {
		src := &stillSource{Engine: eng}
		in := &publishInput{frames: make(chan *yuvSlot, 1)}
		req := captureRequest{CapKind: "camera", Target: "selected", FPS: 30}
		err := in.captureFrames(src, req, new(yuvSlotPool), nil, t.Logf)
		last := <-in.frames
		defer last.release()
		if err != ErrCameraTimeout || src.opens != 2 || src.closes != 2 || last.info.PTSUs != 2 {
			t.Fatalf("camera recovery: %v opens=%d closes=%d last=%d", err, src.opens, src.closes, last.info.PTSUs)
		}
	})
}

func TestWindowPauseAndRestore(t *testing.T) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	t.Run("preview pause reason changes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			req := captureRequest{CapKind: "x11_window", Locale: "en", FPS: 15, MaxHeight: 360}
			reasons := []string{"unavailable", "unavailable", "", "minimized"}
			src := &stillSource{Engine: eng, next: func() (liveengine.CapturedFrameInfo, error) {
				if len(reasons) == 0 {
					return liveengine.CapturedFrameInfo{}, os.ErrClosed
				}
				reason := reasons[0]
				reasons = reasons[1:]
				return liveengine.CapturedFrameInfo{PauseReason: reason}, nil
			}}
			var output bytes.Buffer
			if err := renderPreview(src, req, newIPCWriter(&output), nil); err != os.ErrClosed {
				t.Fatal(err)
			}
			in := newIPCReader(&output)
			var first []byte
			for range 2 {
				kind, body, err := in.recv()
				if err != nil || kind != msgYUVFrame {
					t.Fatalf("preview: kind=%d err=%v", kind, err)
				}
				frame, err := decodeYUVPayload(body)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Equal(first, frame.Planes[0]) {
					t.Fatal("unchanged pause notice after reason change")
				}
				first = bytes.Clone(frame.Planes[0])
			}
			req.One = true
			reasons = []string{"minimized"}
			if err := renderPreview(src, req, newIPCWriter(&output), nil); err != ErrNoPreview {
				t.Fatalf("thumbnail: %v", err)
			}
		})
	})
	t.Run("keep native session until fresh frame", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			in := &publishInput{frames: make(chan *yuvSlot, 1)}
			req := captureRequest{CapKind: "pipewire", FPS: 30, MaxHeight: 360}
			src := &stillSource{Engine: eng}
			start := time.Now()
			resumed := false
			src.next = func() (liveengine.CapturedFrameInfo, error) {
				if time.Now().Equal(start) {
					return liveengine.CapturedFrameInfo{PauseReason: "unavailable"}, nil
				}
				if time.Since(start) < time.Second {
					return liveengine.CapturedFrameInfo{PauseReason: "minimized"}, nil
				}
				if time.Since(start) < 6*time.Second {
					return liveengine.CapturedFrameInfo{}, nil
				}
				last := <-in.frames
				defer last.release()
				if !resumed && last.pauseReason != "minimized" || resumed && last.pauseReason != "" {
					t.Fatalf("reason=%q after resumed=%v", last.pauseReason, resumed)
				}
				if resumed {
					return liveengine.CapturedFrameInfo{}, os.ErrClosed
				}
				resumed = true
				return liveengine.CapturedFrameInfo{Image: liveengine.YUVFrameInfo{HasFrame: true, Width: 640, Height: 360}}, nil
			}
			err := in.captureFrames(src, req, new(yuvSlotPool), nil, t.Logf)
			if err != os.ErrClosed || src.opens != 1 || src.closes != 1 {
				t.Fatalf("paused source: %v, opens=%d closes=%d", err, src.opens, src.closes)
			}
		})
	})
	t.Run("closed while minimized", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			in := &publishInput{frames: make(chan *yuvSlot, 1)}
			req := captureRequest{CapKind: "window", MaxHeight: 360}
			check := func() (bool, error) {
				if len(in.frames) == 0 {
					return true, nil
				}
				return false, os.ErrClosed
			}
			err := in.captureFrames(eng, req, new(yuvSlotPool), check, t.Logf)
			if err != os.ErrClosed {
				t.Fatal(err)
			}
			(<-in.frames).release()
		})
	})
	synctest.Test(t, func(t *testing.T) {
		src := &stillSource{Engine: eng}
		req := captureRequest{CapKind: "window", Locale: "en", FPS: 60, MaxHeight: 360}
		in := &publishInput{frames: make(chan *yuvSlot, 1), stop: make(chan struct{}), done: make(chan struct{})}
		var minimized atomic.Bool
		go func() {
			defer close(in.done)
			in.err = in.captureFrames(src, req, new(yuvSlotPool), func() (bool, error) { return minimized.Load(), nil }, t.Logf)
		}()
		defer in.close()
		advance := func(d time.Duration) *yuvSlot {
			t.Helper()
			synctest.Wait()
			time.Sleep(d)
			synctest.Wait()
			slot, err := in.next(nil)
			if err != nil {
				t.Fatal(err)
			}
			return slot
		}
		still := advance(6 * time.Second)
		if still.pauseReason != "" || still.info.PTSUs != 1 {
			t.Fatal("static window was paused or reopened")
		}
		still.release()
		minimized.Store(true)
		pause := advance(time.Second)
		if pause.pauseReason != "minimized" || src.closes != 1 || pause.info.Width != 640 || pause.info.Height != 360 || slices.Max(pause.buf.Bytes()[:pause.info.YLen]) < 200 {
			t.Fatalf("missing pause notice: %+v", pause.info)
		}
		late := advance(10 * time.Second)
		if late != pause || src.opens != 1 {
			t.Fatal("did not reuse pause frame for late viewers")
		}
		late.release()
		pause.release()
		minimized.Store(false)
		resumed := advance(time.Second)
		if resumed.pauseReason != "" || resumed.info.PTSUs != 2 {
			t.Fatal("did not resume with a new frame")
		}
		resumed.release()
		minimized.Store(true)
		advance(time.Second).release()
		minimized.Store(false)
		<-in.done
		if in.err != ErrNoCapture || src.closes != 3 {
			t.Fatalf("stalled restore: %v, closes=%d", in.err, src.closes)
		}
	})
}
