package live

import "sync/atomic"

// Session holds the latest preview or decoded frame and controls one broadcast.
type Session struct {
	manager        *Manager
	rtc            rtcConnections
	inbound        atomic.Pointer[inboundVideo]
	publishStatus  atomic.Pointer[publishStatus]
	Debug          DebugLog
	OnAudioLost    func(bool)
	OnReconnecting func(bool)
	resumed        atomic.Bool
	Paused         atomic.Bool
	Volume         atomic.Int32
	shm            atomic.Pointer[shmRing]
	listener       atomic.Pointer[frameListener]
	pending        atomic.Pointer[displayFrame]
	spare          atomic.Pointer[displayFrame]
	shown          *displayFrame // UI thread only
}

func (d *Session) SystemResumed() { d.resumed.Store(true) }

type frameListener struct {
	queued atomic.Bool
	wake   func()
}

// OnFrame schedules at most one UI update, including frames received before mounting.
// Register and unsubscribe on the UI thread.
func (d *Session) OnFrame(post func(func()), show func()) func() {
	l := &frameListener{}
	l.wake = func() {
		post(func() {
			l.queued.Store(false)
			if d.listener.Load() == l {
				show()
			}
		})
	}
	d.listener.Store(l)
	d.notifyFrame()
	return func() { d.listener.CompareAndSwap(l, nil) }
}

func (d *Session) notifyFrame() {
	if l := d.listener.Load(); l != nil && l.queued.CompareAndSwap(false, true) {
		l.wake()
	}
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
	d.recycle(d.pending.Swap(&displayFrame{image: img}))
	d.notifyFrame()
}

func (d *Session) receiveFrame(wp *workerProc, ring *shmRing, kind byte, payload []byte) error {
	if ring != d.shm.Load() {
		return nil
	}
	sharing := ring.shareTexture()
	if !sharing {
		wp.textures = textureReceiver{}
	}
	if d.Paused.Load() {
		return nil
	}
	switch kind {
	case msgYUVShmNotify:
		d.notifyFrame()
	case msgYUVFrame:
		return d.queueFrame(payload)
	case msgSharedTexture:
		if !sharing {
			return nil
		}
		frame, err := wp.textures.open(wp.cmd.Process, ring, payload)
		if err != nil {
			ring.disableTextures()
			wp.textures = textureReceiver{}
			d.Debug.failure("shared texture", err)
			return nil
		}
		if frame != nil && ring == d.shm.Load() && !d.Paused.Load() && ring.shareTexture() {
			d.SetPreview(frame)
		}
	}
	return nil
}

// DisableTextures asks the worker to send YUV for the rest of this stream.
func (d *Session) DisableTextures() {
	d.shm.Load().disableTextures()
}

func (d *Session) queueFrame(payload []byte) error {
	img, err := decodeYUVPayload(payload)
	if err != nil {
		return err
	}
	d.recycle(d.pending.Swap(&displayFrame{image: img, payload: payload}))
	d.notifyFrame()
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
