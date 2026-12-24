package desktop

import (
	"image"
	"runtime"

	"github.com/egoist/mygo/native"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/live"
)

type liveDisplay struct{ *live.Session }

type livePicture struct {
	src           ui.ImageSource
	shared        *native.SharedTexture
	width, height int
}

func (pic *livePicture) update(frame *live.Frame) {
	pic.width, pic.height = frame.Width, frame.Height
	if shared := frame.Shared; shared != nil {
		if shared != pic.shared {
			tex := native.NewTexture()
			// Keep the borrowed handle alive even if a canvas outlives the view.
			tex.PresentDXGI(shared, frame.Width, frame.Height, func([]byte) []byte {
				runtime.KeepAlive(shared)
				return nil
			})
			pic.src, pic.shared = tex, shared
		} else {
			// The worker updated the same surface in place. Invalidate only the
			// consumed image, not all PresentDXGI watchers (including canvases).
			pic.src.(*native.Texture).Frame(nil, func() {}).Changed()
		}
		return
	}
	pic.shared = nil
	bm, ok := pic.src.(*ui.Bitmap)
	if !ok {
		bm = ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 1, 1)))
		pic.src = bm
	}
	bm.UpdateYUV(yuvImage(frame))
}

func yuvImage(frame *live.Frame) *ui.YUVImage {
	format := ui.I420
	if frame.Format == "nv12" {
		format = ui.NV12
	}
	matrix := ui.BT709
	switch frame.Matrix {
	case "bt601":
		matrix = ui.BT601
	case "bt2020":
		matrix = ui.BT2020
	}
	return &ui.YUVImage{Format: format, Matrix: matrix, Width: frame.Width, Height: frame.Height, Planes: frame.Planes, Strides: frame.Strides, FullRange: frame.FullRange}
}
