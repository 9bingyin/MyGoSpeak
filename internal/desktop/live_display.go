package desktop

import (
	"teamspeak-client/internal/live"

	"github.com/egoist/mygo/ui"
)

type liveDisplay struct{ *live.Session }

func (d *liveDisplay) UpdateBitmap(bitmap *ui.Bitmap) bool {
	return d.ConsumeFrame(func(frame *live.Frame) { bitmap.UpdateYUV(yuvImage(frame)) })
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
