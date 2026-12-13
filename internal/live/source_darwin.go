package live

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-macos/screencapture"
	"github.com/honeybbq/teamspeak-go/stream"
	"golang.org/x/sys/unix"
)

func Sources(kind stream.Source) ([]Source, error) {
	if err := load(); err != nil {
		return nil, err
	}
	if kind == stream.SourceCamera {
		return []Source{{Kind: kind, Name: "默认摄像头", input: "avfvideosrc"}}, nil
	}
	if kind == stream.SourceWindow {
		return windowSources()
	}
	return []Source{{Kind: kind, Name: "主屏幕", input: "avfvideosrc capture-screen=true capture-screen-cursor=true"}}, nil
}

func windowSources() ([]Source, error) {
	// CaptureWindow uses SCContentFilter.contentRect and pointPixelScale.
	version, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return nil, err
	}
	major, _, _ := strings.Cut(version, ".")
	if n, _ := strconv.Atoi(major); n < 14 {
		return nil, errors.New("窗口共享需要 macOS 14 或更高版本")
	}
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
		name := w.Title
		if name == "" {
			name = w.AppName
		}
		sources = append(sources, Source{
			Kind: stream.SourceWindow, Name: name, PID: uint32(w.PID),
			input: "appsrc name=input is-live=true format=time do-timestamp=true max-buffers=1 leaky-type=downstream",
			feed: func(ctx context.Context, p *pipeline, fps int) error {
				return feedWindow(ctx, p, fps, w)
			},
		})
	}
	return sources, nil
}

func feedWindow(ctx context.Context, p *pipeline, fps int, w screencapture.Window) error {
	capture, err := screencapture.CaptureWindow(ctx, w, screencapture.Options{FPS: float64(fps), ShowsCursor: true, ScalesToFit: true})
	if err != nil {
		return err
	}
	defer capture.Close()
	frame, err := capture.WaitFrame(ctx)
	if err != nil {
		return err
	}
	gst.set(p.input, "caps", fmt.Sprintf("video/x-raw,format=BGRA,colorimetry=sRGB,width=%d,height=%d,framerate=%d/1", frame.Width, frame.Height, fps))
	// ScreenCaptureKit only delivers changes. Repeat the latest frame for new viewers.
	tick := time.NewTicker(time.Second / time.Duration(fps))
	defer tick.Stop()
	var tight []byte
	fresh := true
	for {
		pixels := frame.Pix
		if frame.Stride != frame.Width*4 {
			if tight == nil {
				tight = make([]byte, frame.Width*frame.Height*4)
			}
			if fresh {
				if _, err := frame.CopyTight(tight); err != nil {
					return err
				}
			}
			pixels = tight
		}
		if err := p.send(pixels); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if err := capture.Err(); err != nil {
				return err
			}
			frame, fresh = capture.Frame()
		}
	}
}
