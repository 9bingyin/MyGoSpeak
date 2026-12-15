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
	shm           atomic.Pointer[shmRing]
	pending       atomic.Pointer[displayFrame]
	spare         atomic.Pointer[displayFrame]
	shown         *displayFrame // UI thread only
}

type displayFrame struct {
	image   *Frame
	payload []byte
	shm     *shmRing // keeps mmap alive while UI bitmap borrows Planes
}

func (d *Session) attachShm(ring *shmRing) {
	d.shm.Store(ring)
}

func (d *Session) detachShm(ring *shmRing) {
	d.shm.CompareAndSwap(ring, nil)
}

func (d *Session) SetPreview(img *Frame) {
	d.pending.Store(&displayFrame{image: img})
}

func (d *Session) queueFrame(payload []byte) error {
	img, err := decodeYUVPayload(payload)
	if err != nil {
		return err
	}
	d.recycle(d.pending.Swap(&displayFrame{image: img, payload: payload}))
	return nil
}

func (d *Session) recycle(frame *displayFrame) {
	if frame != nil && frame.payload != nil {
		d.spare.Store(frame)
	}
}

// ConsumeFrame runs on the UI thread. The renderer may borrow the current planes until the next update.
func (d *Session) ConsumeFrame(show func(*Frame)) bool {
	frame := d.pending.Swap(nil)
	if ring := d.shm.Load(); ring != nil {
		// A large frame may arrive over the pipe after a newer mapped frame.
		if img, ok := ring.ReadLatest(); ok && (frame == nil || img.seq > frame.image.seq) {
			d.recycle(frame)
			frame = &displayFrame{image: img, shm: ring}
		}
		if frame != nil && frame.image.seq != 0 {
			if frame.image.seq <= ring.lastShown {
				d.recycle(frame)
				return false
			}
			ring.lastShown = frame.image.seq
		}
	}
	if frame == nil {
		return false
	}
	show(frame.image)
	d.recycle(d.shown)
	d.shown = frame
	return true
}

func (d *Session) ClearFrames() {
	if ring := d.shm.Load(); ring != nil {
		ring.lastShown = ring.sent.Load()
		ring.ready.And(^shmDirtyBit)
	}
	d.pending.Store(nil)
	d.spare.Store(nil)
	d.shown = nil
}

// FrameBytes counts the YUV planes retained by the display, on the UI thread.
func (d *Session) FrameBytes() int {
	var total int
	var countedShm *shmRing
	if ring := d.shm.Load(); ring != nil {
		total += ring.ActiveBytes()
		countedShm = ring
	}
	for _, frame := range []*displayFrame{d.shown, d.pending.Load(), d.spare.Load()} {
		if frame == nil {
			continue
		}
		if frame.shm != nil {
			if frame.shm != countedShm {
				total += frame.shm.ActiveBytes()
				countedShm = frame.shm
			}
			continue
		}
		for _, plane := range frame.image.Planes {
			total += len(plane)
		}
	}
	return total
}

func (m *Manager) NewSession() *Session { return &Session{manager: m} }
