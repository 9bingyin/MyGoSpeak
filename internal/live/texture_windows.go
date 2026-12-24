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

	"mygospeak/internal/liveengine"
)

// Retain a duplicate before the next native call can replace the texture.
// IDs increase and the pipe is ordered, so a later import also covers dropped frames.
type textureLeases map[uint64]windows.Handle

func (leases *textureLeases) retain(imported uint64, info *liveengine.YUVFrameInfo) bool {
	for id, h := range *leases {
		if id <= imported {
			_ = windows.CloseHandle(h)
			delete(*leases, id)
		}
	}
	if info.SharedID == imported {
		return true
	}
	h := (*leases)[info.SharedID]
	if h == 0 {
		// Bound outstanding generations during rapid resize or a stalled UI.
		if len(*leases) >= 4 {
			return false
		}
		self := windows.CurrentProcess()
		if err := windows.DuplicateHandle(self, windows.Handle(info.SharedHandle), self, &h, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return false
		}
		if *leases == nil {
			*leases = make(textureLeases)
		}
		(*leases)[info.SharedID] = h
	}
	info.SharedHandle = uint64(h)
	return true
}

func (leases textureLeases) close() {
	for _, h := range leases {
		_ = windows.CloseHandle(h)
	}
}

// Only the worker pipe reader touches the cache. NT handle values can be
// recycled on resize, so the producer assigns each texture a new ID.
type textureReceiver struct {
	id      uint64
	shared  *native.SharedTexture
	texture *native.Texture
}

func (r *textureReceiver) open(worker *os.Process, data []byte) (*Frame, error) {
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
		var local windows.Handle
		var dupErr error
		if err := worker.WithHandle(func(process uintptr) {
			dupErr = windows.DuplicateHandle(windows.Handle(process), handle, windows.CurrentProcess(), &local, 0, false, windows.DUPLICATE_SAME_ACCESS)
		}); err != nil {
			return nil, err
		}
		if dupErr != nil {
			return nil, dupErr
		}
		shared := native.ShareTexture(uintptr(local))
		runtime.AddCleanup(shared, func(h windows.Handle) { _ = windows.CloseHandle(h) }, local)
		if err := probeTexture(shared, w, h); err != nil {
			return nil, err
		}
		r.id, r.shared, r.texture = id, shared, native.NewTexture()
	}
	// MyGo borrows the handle. Keep its owner in the image's restore callback
	// even after a resize or worker shutdown, while a renderer may still draw it.
	shared := r.shared
	r.texture.PresentDXGI(shared, w, h, func([]byte) []byte {
		runtime.KeepAlive(shared)
		return nil
	})
	return &Frame{seq: seq, Texture: r.texture, Width: w, Height: h}, nil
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
