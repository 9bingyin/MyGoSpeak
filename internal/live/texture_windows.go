package live

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"

	"github.com/egoist/mygo/native"
	"github.com/egoist/mygo/plugins/render"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"golang.org/x/sys/windows"

	"mygospeak/internal/errutil"
	"mygospeak/internal/liveengine"
)

// The worker keeps one duplicate until the reader claims it or a newer
// generation replaces it. Only the winner of the CAS closes the duplicate.
type textureLease struct {
	id uint64
	h  windows.Handle
}

func (l *textureLease) release(ring *shmRing) error {
	if l.id == 0 {
		return nil
	}
	defer runtime.KeepAlive(ring)
	id, h := l.id, l.h
	*l = textureLease{}
	if ring.offered.CompareAndSwap(id, 0) {
		return windows.CloseHandle(h)
	}
	return nil
}

func (l *textureLease) retain(ring *shmRing, info *liveengine.YUVFrameInfo) error {
	if l.id != info.SharedID {
		if err := l.release(ring); err != nil {
			return err
		}
		self := windows.CurrentProcess()
		if err := windows.DuplicateHandle(self, windows.Handle(info.SharedHandle), self, &l.h, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return err
		}
		l.id = info.SharedID
		ring.offered.Store(l.id)
		runtime.KeepAlive(ring)
	}
	info.SharedHandle = uint64(l.h)
	return nil
}

// Only the worker pipe reader touches the cache. NT handle values can be
// recycled on resize, so the producer assigns each texture a new ID.
type textureReceiver struct {
	id     uint64
	shared *native.SharedTexture
}

func (r *textureReceiver) open(worker *os.Process, ring *shmRing, data []byte) (*Frame, error) {
	if len(data) != 32 {
		return nil, io.ErrUnexpectedEOF
	}
	seq := binary.LittleEndian.Uint64(data)
	id := binary.LittleEndian.Uint64(data[8:])
	handle := windows.Handle(binary.LittleEndian.Uint64(data[16:]))
	w, h := int(binary.LittleEndian.Uint32(data[24:])), int(binary.LittleEndian.Uint32(data[28:]))
	if seq == 0 || id == 0 || handle == 0 || w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return nil, errors.New("invalid shared texture")
	}
	if id != r.id {
		defer runtime.KeepAlive(ring)
		if !ring.offered.CompareAndSwap(id, 0) {
			return nil, nil // Superseded before import; never touch the recycled handle.
		}
		var local windows.Handle
		var dupErr error
		if err := worker.WithHandle(func(process uintptr) {
			dupErr = windows.DuplicateHandle(windows.Handle(process), handle, windows.CurrentProcess(), &local, 0, false, windows.DUPLICATE_SAME_ACCESS|windows.DUPLICATE_CLOSE_SOURCE)
		}); err != nil {
			return nil, err
		}
		if dupErr != nil {
			return nil, dupErr
		}
		shared := native.ShareTexture(uintptr(local))
		if err := probeTexture(shared, w, h); err != nil {
			return nil, errutil.Join(err, windows.CloseHandle(local))
		}
		runtime.AddCleanup(shared, func(h windows.Handle) { _ = windows.CloseHandle(h) }, local)
		r.id, r.shared = id, shared
	}
	return &Frame{seq: seq, Shared: r.shared, Width: w, Height: h}, nil
}

// PresentDXGI cannot report import failure (e.g. a different adapter). Test
// the opaque video surface once off the UI thread before switching from YUV.
func probeTexture(shared *native.SharedTexture, w, h int) error {
	tex := native.NewTexture()
	tex.PresentDXGI(shared, w, h, nil)
	img, err := render.Still(render.Composition{
		Width: 2, Height: 2, Frames: 1, Transparent: true,
		View: func(render.Frame) {
			ui.Image(tex).Fit(ui.FillBox).Style(s.Width(2), s.Height(2))
		},
	}, 0, render.Options{Renderer: render.GPU})
	runtime.KeepAlive(shared)
	if err != nil {
		return err
	}
	if img.RGBAAt(0, 0).A == 0 {
		return errors.New("D3D11 shared texture unavailable")
	}
	return nil
}
