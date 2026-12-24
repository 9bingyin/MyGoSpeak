package desktop

import (
	"bytes"
	"image"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/live"
)

func strokeFrame(w, h, left, right, start, end int) *ui.YUVImage {
	row := bytes.Repeat([]byte{24}, w)
	row[left], row[right] = 210, 210
	for x := start; x <= end; x++ {
		row[x] = 210
	}
	neutral := bytes.Repeat([]byte{128}, w*h/4)
	return &ui.YUVImage{
		Format: ui.I420, Matrix: ui.BT709, Width: w, Height: h,
		Planes:  [3][]byte{bytes.Repeat(row, h), neutral, neutral},
		Strides: [3]int{w, w / 2, w / 2},
	}
}

func renderLiveTestFrame(yuv *ui.YUVImage, w, h int, renderer livePictureRenderer) *image.RGBA {
	bm := ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 1, 1)))
	bm.UpdateYUV(yuv)
	return ui.NewTester(func() {
		ui.Box().Style(s.Width(float32(w)), s.Height(float32(h))).Draw(func(p *ui.Painter, box ui.Rect) {
			renderer.draw(p, box, livePicture{src: bm, width: yuv.Width, height: yuv.Height}, 1)
		})
	}, float32(w), float32(h)).Image()
}

func luma(im *image.RGBA, x, y int) int {
	c := im.RGBAAt(x, y)
	return (int(c.R)*2126 + int(c.G)*7152 + int(c.B)*722) / 10000
}

func TestLiveUpscaleShadersCompileAndSharpenEdgesWithoutHalos(t *testing.T) {
	sh := getLiveUpscaleShaders()
	if sh == nil || sh.easu == nil || sh.rcas == nil || getLiveDownscaleShader() == nil {
		t.Fatal("expected compiled EASU, RCAS, and downscale shaders")
	}
	const srcW, srcH = 40, 24
	const dstW, dstH = 80, 48
	yuv := strokeFrame(srcW, srcH, 10, 12, 22, 32)
	bilin := renderLiveTestFrame(yuv, dstW, dstH, livePictureRenderer{})
	upscaled := renderLiveTestFrame(yuv, dstW, dstH, livePictureRenderer{forceShader: true})
	// A skipped shader leaves the cleared intermediate canvas transparent.
	missing := renderLiveTestFrame(yuv, dstW, dstH, livePictureRenderer{
		forceShader: true, srcCanvas: ui.NewCanvas(srcW, srcH), srcGen: 1, easuCanvas: ui.NewCanvas(dstW, dstH),
	})
	if !bytes.Equal(missing.Pix, bilin.Pix) {
		t.Fatal("missing EASU output hid the direct YUV image")
	}

	// Measure stroke-to-gap contrast around x=20..26 (maps to source x=10..12) at mid-height y=24.
	measureGapContrast := func(im *image.RGBA) (peak, valley int) {
		valley = 255
		for x := 19; x <= 27; x++ {
			v := luma(im, x, 24)
			if x >= 22 && x <= 24 {
				valley = min(valley, v)
			} else if v > peak {
				peak = v
			}
		}
		return peak, valley
	}
	bPeak, bValley := measureGapContrast(bilin)
	uPeak, uValley := measureGapContrast(upscaled)
	if uPeak-uValley <= bPeak-bValley+20 {
		t.Fatalf("expected EASU+RCAS to improve thin-stroke separation: bilinear=%d-%d (%d), upscaled=%d-%d (%d)",
			bPeak, bValley, bPeak-bValley, uPeak, uValley, uPeak-uValley)
	}

	// Verify no dark halo in background and minimal (<3%) bright overshoot on the solid bar (x=36..72).
	bgLuma := luma(bilin, 4, 24)
	barLuma := luma(bilin, 54, 24)
	for x := 36; x <= 72; x++ {
		v := luma(upscaled, x, 24)
		if v < bgLuma-2 || v > barLuma+6 {
			t.Fatalf("halo overshoot at x=%d: got %d, expected within [%d, %d]", x, v, bgLuma-2, barLuma+6)
		}
	}
}

func TestLiveMildDownscaleShaderSharpens2KInWindowWithoutHalos(t *testing.T) {
	// Simulate 2K source shown at 0.80x in a maximized non-fullscreen window.
	const srcW, srcH = 80, 50
	const dstW, dstH = 64, 40
	yuv := strokeFrame(srcW, srcH, 20, 23, 44, 62)
	bilin := renderLiveTestFrame(yuv, dstW, dstH, livePictureRenderer{})
	sharp := renderLiveTestFrame(yuv, dstW, dstH, livePictureRenderer{forceShader: true})
	missing := renderLiveTestFrame(yuv, dstW, dstH, livePictureRenderer{
		forceShader: true, srcCanvas: ui.NewCanvas(srcW, srcH), srcGen: 1,
	})
	if !bytes.Equal(missing.Pix, bilin.Pix) {
		t.Fatal("missing src canvas hid the direct YUV image on mild downscale")
	}

	// Thin strokes at src x=20,23 map to dst x=16, 18.4 with valley at x=17.
	sep := func(im *image.RGBA) int {
		leftPeak := max(luma(im, 15, 20), luma(im, 16, 20))
		rightPeak := max(luma(im, 18, 20), luma(im, 19, 20))
		valley := luma(im, 17, 20)
		return min(leftPeak, rightPeak) - valley
	}
	if sc, bc := sep(sharp), sep(bilin); sc <= bc {
		t.Fatalf("expected mild downscale shader to improve stroke separation: shader=%d bilinear=%d", sc, bc)
	}

	bgLuma := luma(bilin, 4, 20)
	barLuma := luma(bilin, 42, 20)
	for x := 30; x <= 54; x++ {
		v := luma(sharp, x, 20)
		if v < bgLuma-8 || v > barLuma+9 {
			t.Fatalf("mild downscale halo at x=%d: got %d, expected within [%d, %d]", x, v, bgLuma-8, barLuma+9)
		}
	}
}

func TestLiveDownscaleMovingStripes(t *testing.T) {
	const w, h = 120, 80
	uv := bytes.Repeat([]byte{128}, w*h/2)
	for _, width := range []int{63, 72, 96, 102, 117} {
		height := width * 2 / 3
		render := func(phase int, enhanced bool) *image.RGBA {
			y := make([]byte, w*h)
			for i := range y {
				y[i] = 24 + byte((i+phase)%2)*186
			}
			frame := &ui.YUVImage{Format: ui.NV12, Matrix: ui.BT709, Width: w, Height: h,
				Planes: [3][]byte{y, uv}, Strides: [3]int{w, w}}
			return renderLiveTestFrame(frame, width, height, livePictureRenderer{forceShader: enhanced})
		}
		motion := func(enhanced bool) int {
			a, b := render(0, enhanced), render(1, enhanced)
			total := 0
			for x := 3; x < width-3; x++ {
				d := int(a.RGBAAt(x, height/2).R) - int(b.RGBAAt(x, height/2).R)
				total += max(d, -d)
			}
			return total / (width - 6)
		}
		if enhanced, direct := motion(true), motion(false); enhanced > direct+2 || width <= 72 && enhanced > direct/2 {
			t.Errorf("width=%d: one-pixel motion delta=%d, direct=%d", width, enhanced, direct)
		}
	}
}

func TestFitContainAndSharpnessRamp(t *testing.T) {
	box := ui.Rect{X: 0, Y: 0, W: 2195, H: 1392}
	got := fitContainRect(box, 1280, 720)
	if got.W != 2195 || got.H < 1234 || got.H > 1236 {
		t.Fatalf("unexpected contain rect for 720p in 2195x1392: %+v", got)
	}
	if got.X != 0 || got.Y <= 70 || got.Y >= 85 {
		t.Fatalf("expected vertically centered letterbox: %+v", got)
	}
	if s := liveRCASSharpness(1.0); s != 0 {
		t.Fatalf("expected 0 sharpness at 1.0x, got %v", s)
	}
	if s := liveRCASSharpness(1.715); s != 0.75 {
		t.Fatalf("expected 0.75 sharpness at 1.715x, got %v", s)
	}
}

func TestShowLivePictureLifecycleAndResize(t *testing.T) {
	mgr := &live.Manager{}
	sess := mgr.NewSession()
	display := &liveDisplay{Session: sess}

	pushFrame := func(w, h int, yVal byte) {
		y := make([]byte, w*h)
		for i := range y {
			y[i] = yVal
		}
		cw, ch := (w+1)/2, (h+1)/2
		u := make([]byte, cw*ch)
		v := make([]byte, cw*ch)
		for i := range u {
			u[i], v[i] = 128, 128
		}
		sess.SetPreview(&live.Frame{
			Format:  "i420",
			Matrix:  "bt709",
			Width:   w,
			Height:  h,
			Planes:  [3][]byte{y, u, v},
			Strides: [3]int{w, cw, cw},
		})
	}

	var shownHeight *ui.Signal[int]
	tester := ui.NewTester(func() {
		shownHeight = showLivePicture(display, false, "connecting")
	}, 320, 180)
	if shownHeight.Peek() != 0 {
		t.Fatalf("expected initial height 0, got %d", shownHeight.Peek())
	}

	pushFrame(160, 90, 180)
	tester.Advance(20 * time.Millisecond)
	_ = tester.Image()
	if shownHeight.Peek() != 90 {
		t.Fatalf("expected height 90 after first frame, got %d", shownHeight.Peek())
	}

	// Hide window -> clears frames and resets height, then show again with odd-padded frame.
	tester.SetWindowHidden(true)
	tester.Advance(20 * time.Millisecond)
	if shownHeight.Peek() != 0 {
		t.Fatalf("expected height 0 while hidden, got %d", shownHeight.Peek())
	}
	tester.SetWindowHidden(false)
	pushFrame(322, 180, 120)
	tester.Advance(20 * time.Millisecond)
	_ = tester.Image()
	if shownHeight.Peek() != 180 {
		t.Fatalf("expected height 180 after resume, got %d", shownHeight.Peek())
	}
}
