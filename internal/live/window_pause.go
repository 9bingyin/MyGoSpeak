package live

import (
	"github.com/egoist/mygo/native"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/liveengine"
	"mygospeak/locales"
)

func pausedWindowFrame(eng liveengine.Engine, pool *yuvSlotPool, req captureRequest, reason string, width, height int) (*yuvSlot, error) {
	// A format change can restart capture while the window is already minimized.
	if height == 0 {
		height = req.MaxHeight
		if height <= 0 {
			height = 720
		}
		width = height * 16 / 9 &^ 1
	}
	msgs := locales.In(req.Locale)
	message := msgs.StreamPausedGeneric()
	switch reason {
	case "minimized":
		message = msgs.StreamPausedHint()
	case "camera":
		message = msgs.StreamCameraRecovering()
	}
	img := ui.RenderDraw(width, height, 1, func(p *ui.Painter, r ui.Rect) {
		p.Fill(r, s.RGB(0, 0, 0), 0)
		size := min(r.H/18, r.W/16)
		title := p.ShapeText(msgs.StreamPaused(), s.Of(s.FontSize(size), s.FontWeight(s.Semibold)), 0)
		hint := p.ShapeText(message, s.FontSize(size*0.65), 0)
		gap := size * 0.35
		y := (r.H - title.Height - gap - hint.Height) / 2
		p.Text(title, (r.W-title.Width)/2, y, s.RGB(255, 255, 255))
		p.Text(hint, (r.W-hint.Width)/2, y+title.Height+gap, s.RGB(180, 180, 180))
	})
	// Grayscale pixels have identical RGBA and BGRA representations.
	bgra := native.NewBuffer(len(img.Pix))
	copy(bgra.Bytes(), img.Pix)
	slot := pool.get(width * height * 3 / 2)
	info, err := eng.ConvertBGRAToI420(width, height, img.Stride, bgra, bgra.Len(), 0, slot.buf)
	if err != nil || !info.HasFrame {
		slot.release()
		if err == nil {
			err = ErrNoCapture
		}
		return nil, err
	}
	slot.info, slot.pauseReason = info, reason
	slot.sourceWidth, slot.sourceHeight = width, height
	slot.backend, slot.colorInfo = req.CapKind+"-paused", info.Matrix
	return slot, nil
}
