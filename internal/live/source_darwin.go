package live

import (
	"cmp"
	"context"
	"errors"
	"log"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/native"
	"github.com/go-macos/screencapture"
	"github.com/honeybbq/teamspeak-go/stream"
	"golang.org/x/sys/unix"

	"mygospeak/internal/liveengine"
	"mygospeak/locales"
)

func platformSources(kind stream.Source) ([]Source, error) {
	version, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return nil, err
	}
	major, _, _ := strings.Cut(version, ".")
	if n, _ := strconv.Atoi(major); n < 14 {
		return nil, ErrMacVersion
	}
	if kind == stream.SourceWindow {
		return windowSources()
	}
	return displaySources()
}

func displaySources() ([]Source, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	displays, err := screencapture.Displays(ctx)
	if errors.Is(err, screencapture.ErrPermissionDenied) {
		return nil, ErrMacPermission
	}
	if err != nil {
		return nil, err
	}
	var sources []Source
	for i, d := range displays {
		name := locales.MainScreen()
		if i > 0 {
			name = locales.ScreenNumber(i + 1)
		}
		sources = append(sources, Source{
			Kind:    stream.SourceScreen,
			Name:    name,
			CapKind: "sck_display",
			Target:  strconv.FormatUint(uint64(d.ID), 10),
		})
	}
	return sources, nil
}

func windowSources() ([]Source, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	windows, err := screencapture.Windows(ctx)
	if errors.Is(err, screencapture.ErrPermissionDenied) {
		return nil, ErrMacPermission
	}
	if err != nil {
		return nil, err
	}
	var sources []Source
	for _, w := range windows {
		if w.Layer != 0 || !w.OnScreen || w.Frame.Empty() || int(w.PID) == os.Getpid() {
			continue
		}
		sources = append(sources, Source{
			Kind:    stream.SourceWindow,
			Name:    cmp.Or(w.Title, w.AppName),
			PID:     uint32(w.PID),
			CapKind: "sck_window",
			Target:  strconv.FormatUint(uint64(w.ID), 10),
		})
	}
	return sources, nil
}

func configureWorkerCmd(_ *exec.Cmd, _ *os.File) {}

type sckWindowStatus struct {
	window screencapture.Window
	err    error
}

type sckCapture struct {
	*screencapture.Stream
	start       time.Time
	engine      liveengine.Engine
	maxHeight   int
	windowID    uint32
	checkAt     time.Time
	check       <-chan sckWindowStatus
	checkFailed bool
	bgraBuf     *native.Buffer
	pendingW    int
	pendingH    int
	pendingStr  int
	pendingLen  int
	pendingPTS  int64
}

func sckTargetSize(content *screencapture.Content, kind string, id uint32, maxHeight int) (int, int, error) {
	var width, height float64
	switch kind {
	case "sck_display":
		d, err := content.Display(id)
		if err != nil {
			return 0, 0, err
		}
		width, height = float64(d.PixelWidth), float64(d.PixelHeight)
	case "sck_window":
		w, err := content.Window(id)
		if err != nil {
			return 0, 0, err
		}
		r := w.Frame
		// Only use a display's backing scale for a window wholly on that display.
		// Otherwise let ScreenCaptureKit resolve the native pixels and scale in FFmpeg.
		for _, d := range content.Displays {
			b := d.Frame
			if r.X >= b.X && r.Y >= b.Y && r.X+r.W <= b.X+b.W && r.Y+r.H <= b.Y+b.H {
				width, height = r.W*d.Scale(), r.H*d.Scale()
				break
			}
		}
	default:
		return 0, 0, ErrMacCapture
	}
	if width <= 0 || height <= float64(maxHeight) {
		return 0, 0, nil
	}
	outWidth := 2 * int(math.Round(width*float64(maxHeight)/height/2))
	return max(2, outWidth), maxHeight, nil
}

func platformCapture(eng liveengine.Engine, cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	if cfg.Kind == "camera" {
		return eng.OpenCapture(cfg)
	}
	target, err := strconv.ParseUint(cfg.Target, 10, 32)
	if err != nil {
		return nil, err
	}
	id := uint32(target)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := screencapture.Options{FPS: float64(cfg.FPS), ShowsCursor: true, ScalesToFit: true}
	if cfg.MaxHeight > 0 {
		content, err := screencapture.Shareable(ctx)
		if err != nil {
			return nil, err
		}
		opts.Width, opts.Height, err = sckTargetSize(content, cfg.Kind, id, cfg.MaxHeight)
		if err != nil {
			return nil, err
		}
	}
	var stream *screencapture.Stream
	switch cfg.Kind {
	case "sck_display":
		stream, err = screencapture.CaptureDisplay(ctx, screencapture.Display{ID: id}, opts)
	case "sck_window":
		stream, err = screencapture.CaptureWindow(ctx, screencapture.Window{ID: id}, opts)
	default:
		return nil, ErrMacCapture
	}
	if err != nil {
		return nil, err
	}
	c := &sckCapture{Stream: stream, start: time.Now(), engine: eng, maxHeight: cfg.MaxHeight}
	if cfg.Kind == "sck_window" {
		c.windowID = id
		c.checkAt = c.start.Add(time.Second)
	}
	return c, nil
}

// A still window also stops producing frames. Query its state only while idle,
// off the capture thread, and discard the result if a new frame arrives first.
func (c *sckCapture) idleFrame() (liveengine.CapturedFrameInfo, error) {
	if c.checkAt.IsZero() || time.Now().Before(c.checkAt) {
		return liveengine.CapturedFrameInfo{}, nil
	}
	if c.check == nil {
		result := make(chan sckWindowStatus, 1)
		c.check = result
		go func(id uint32) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			content, err := screencapture.Shareable(ctx)
			var w screencapture.Window
			if err == nil {
				w, err = content.Window(id)
			}
			result <- sckWindowStatus{window: w, err: err}
		}(c.windowID)
	}
	select {
	case status := <-c.check:
		c.check = nil
		c.checkAt = time.Now().Add(time.Second)
		if err := status.err; err != nil {
			if errors.Is(err, screencapture.ErrPermissionDenied) || errors.Is(err, screencapture.ErrNotFound) {
				return liveengine.CapturedFrameInfo{}, err
			}
			if !c.checkFailed {
				log.Printf("ScreenCaptureKit window status: %v", err)
				c.checkFailed = true
			}
			return liveengine.CapturedFrameInfo{}, nil
		}
		c.checkFailed = false
		if !status.window.OnScreen && !status.window.Active {
			return liveengine.CapturedFrameInfo{PauseReason: "unavailable"}, nil
		}
	default:
	}
	return liveengine.CapturedFrameInfo{}, nil
}

func (c *sckCapture) BackendInfo() (string, error) { return "ScreenCaptureKit", nil }
func (c *sckCapture) NextFrame(timeoutMs int, dst *native.Buffer) (liveengine.CapturedFrameInfo, error) {
	if err := c.Err(); err != nil {
		return liveengine.CapturedFrameInfo{}, err
	}
	w, h, stride, n, pts := c.pendingW, c.pendingH, c.pendingStr, c.pendingLen, c.pendingPTS
	if n == 0 {
		f, fresh := c.Frame()
		if !fresh {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
			defer cancel()
			var err error
			f, err = c.WaitFrame(ctx)
			if errors.Is(err, screencapture.ErrNoFrame) {
				return c.idleFrame()
			}
			if err != nil {
				return liveengine.CapturedFrameInfo{}, err
			}
		}
		if c.windowID != 0 {
			c.check = nil
			c.checkFailed = false
			c.checkAt = time.Now().Add(time.Second)
		}
		c.bgraBuf = growBuffer(c.bgraBuf, len(f.Pix))
		copy(c.bgraBuf.Bytes(), f.Pix)
		w, h, stride, n = f.Width, f.Height, f.Stride, len(f.Pix)
		pts = time.Since(c.start).Microseconds()
	}
	image, err := c.engine.ConvertBGRAToI420(w, h, stride, c.bgraBuf, n, c.maxHeight, dst)
	if err != nil {
		c.pendingLen = 0
		return liveengine.CapturedFrameInfo{}, err
	}
	image.PTSUs = pts
	if !image.HasFrame && image.RequiredBytes > 0 {
		c.pendingW, c.pendingH, c.pendingStr, c.pendingLen, c.pendingPTS = w, h, stride, n, pts
	} else {
		c.pendingLen = 0
	}
	return liveengine.CapturedFrameInfo{Image: image, SourceWidth: w, SourceHeight: h, ColorInfo: "sck-bgra-srgb"}, nil
}
