package live

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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

func Sources(kind stream.Source) ([]Source, error) {
	if kind == stream.SourceCamera {
		return nil, ErrMacCamera
	}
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
			Target:  fmt.Sprintf("%d,%d,%d", d.ID, d.PixelWidth, d.PixelHeight),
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
			// Points are a lower bound on the native pixel size, even on Retina.
			Target: fmt.Sprintf("%d,%d,%d", w.ID, int(w.Frame.W), int(w.Frame.H)),
		})
	}
	return sources, nil
}

func configureWorkerCmd(_ *exec.Cmd, _ *os.File) {}

type sckCapture struct {
	*screencapture.Stream
	start      time.Time
	engine     liveengine.Engine
	maxHeight  int
	bgraBuf    *native.Buffer
	pendingW   int
	pendingH   int
	pendingStr int
	pendingLen int
	pendingPTS int64
}

func platformCapture(eng liveengine.Engine, cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	var id uint32
	var width, height int
	_, err := fmt.Sscanf(cfg.Target, "%d,%d,%d", &id, &width, &height)
	if err != nil {
		return nil, err
	}
	opts := screencapture.Options{FPS: float64(cfg.FPS), ShowsCursor: true, ScalesToFit: true}
	// Downscale before copying the borrowed IOSurface into the encoder buffer.
	if width > 0 && width <= screencapture.MaxDimension && cfg.MaxHeight > 0 && height > cfg.MaxHeight {
		opts.Width = max(2, (width*cfg.MaxHeight/height+1)&^1)
		opts.Height = cfg.MaxHeight
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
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
	return &sckCapture{Stream: stream, start: time.Now(), engine: eng, maxHeight: cfg.MaxHeight}, nil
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
				return liveengine.CapturedFrameInfo{}, nil
			}
			if err != nil {
				return liveengine.CapturedFrameInfo{}, err
			}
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
