package desktop

import (
	"image"

	"github.com/egoist/mygo/ui"

	"mygospeak/internal/live"
)

type liveDisplay struct{ *live.Session }

type livePicture struct {
	src           ui.ImageSource
	width, height int
}

func (pic *livePicture) update(frame *live.Frame) {
	pic.width, pic.height = frame.Width, frame.Height
	if frame.Texture != nil {
		pic.src = frame.Texture
		return
	}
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
