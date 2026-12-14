package live

import (
	"sync/atomic"
)

// Session holds the latest preview or decoded frame and controls one broadcast.
type Session struct {
	manager       *Manager
	publishStatus atomic.Pointer[publishStatus]
	Debug         DebugLog
	Paused        atomic.Bool
	Volume        atomic.Int32
	pending       atomic.Pointer[displayFrame]
	spare         atomic.Pointer[displayFrame]
	shown         *displayFrame // UI thread only
}

type displayFrame struct {
	image   *Frame
	payload []byte
}

func (d *Session) SetPreview(img *Frame) {
	d.pending.Store(&displayFrame{image: img})
}

func (d *Session) queueFrame(payload []byte) error {
	img, err := decodeYUVPayload(payload)
	if err != nil {
		return err
	}
	if old := d.pending.Swap(&displayFrame{image: img, payload: payload}); old != nil {
		d.spare.Store(old)
	}
	return nil
}

// ConsumeFrame runs on the UI thread. The renderer may borrow the current planes until the next update.
func (d *Session) ConsumeFrame(show func(*Frame)) bool {
	frame := d.pending.Swap(nil)
	if frame == nil {
		return false
	}
	show(frame.image)
	if d.shown != nil && d.shown.payload != nil {
		d.spare.Store(d.shown)
	}
	d.shown = frame
	return true
}

func (d *Session) ClearFrames() {
	d.pending.Store(nil)
	d.spare.Store(nil)
	d.shown = nil
}

// FrameBytes counts the YUV planes retained by the display, on the UI thread.
func (d *Session) FrameBytes() int {
	var total int
	for _, frame := range []*displayFrame{d.shown, d.pending.Load(), d.spare.Load()} {
		if frame != nil {
			for _, plane := range frame.image.Planes {
				total += len(plane)
			}
		}
	}
	return total
}

func (m *Manager) NewSession() *Session { return &Session{manager: m} }
