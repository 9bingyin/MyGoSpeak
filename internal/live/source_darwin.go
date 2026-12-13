package live

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/go-macos/screencapture"
	"github.com/honeybbq/teamspeak-go/stream"
	"golang.org/x/sys/unix"

	"teamspeak-client/internal/liveengine"
)

func Sources(kind stream.Source) ([]Source, error) {
	if kind == stream.SourceCamera {
		return nil, errors.New("macOS 摄像头采集暂未启用")
	}
	version, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return nil, err
	}
	major, _, _ := strings.Cut(version, ".")
	if n, _ := strconv.Atoi(major); n < 14 {
		return nil, errors.New("屏幕与窗口共享需要 macOS 14 或更高版本")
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
		return nil, errors.New("请在系统设置的隐私与安全性中允许录制屏幕，然后重新启动客户端")
	}
	if err != nil {
		return nil, err
	}
	var sources []Source
	for i, d := range displays {
		name := "主屏幕"
		if i > 0 {
			name = "屏幕 " + strconv.Itoa(i+1)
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
		return nil, errors.New("请在系统设置的隐私与安全性中允许录制屏幕，然后重新启动客户端")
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

type sckCapture struct {
	*screencapture.Stream
	start     time.Time
	engine    liveengine.Engine
	maxHeight int
}

func platformCapture(eng liveengine.Engine, cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	id, err := strconv.ParseUint(cfg.Target, 10, 32)
	if err != nil {
		return nil, err
	}
	opts := screencapture.Options{FPS: float64(cfg.FPS), ShowsCursor: true, ScalesToFit: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stream *screencapture.Stream
	switch cfg.Kind {
	case "sck_display":
		stream, err = screencapture.CaptureDisplay(ctx, screencapture.Display{ID: uint32(id)}, opts)
	case "sck_window":
		stream, err = screencapture.CaptureWindow(ctx, screencapture.Window{ID: uint32(id)}, opts)
	default:
		return nil, errors.New("不支持的 macOS 采集类型")
	}
	if err != nil {
		return nil, err
	}
	return &sckCapture{stream, time.Now(), eng, cfg.MaxHeight}, nil
}
func (c *sckCapture) BackendInfo() (string, error) { return "ScreenCaptureKit", nil }
func (c *sckCapture) NextFrame(timeoutMs int) (*liveengine.CapturedFrame, error) {
	if err := c.Err(); err != nil {
		return nil, err
	}
	f, fresh := c.Frame()
	if !fresh {
		time.Sleep(time.Duration(timeoutMs) * time.Millisecond)
		return nil, nil
	}
	// The surface stays borrowed until the next Frame or Close on this worker.
	image, err := c.engine.ConvertBGRAToI420(f.Width, f.Height, f.Stride, f.Pix, c.maxHeight)
	if err != nil {
		return nil, err
	}
	image.PTSUs = time.Since(c.start).Microseconds()
	return &liveengine.CapturedFrame{Image: image, SourceWidth: f.Width, SourceHeight: f.Height, ColorInfo: "sck-bgra-srgb"}, nil
}
