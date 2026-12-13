package desktop

import (
	"context"
	"fmt"
	"os"
	"runtime/metrics"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/live"
)

type memorySample struct {
	resident, detail, heap, audio          uint64
	publish, watch, preview, probe         uint64
	logs, messages, draft, artwork, frames int
	thumbs, files                          int
}

func bufferSize[T int | uint64](n T) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
}

func (w *Window) renderMemory() {
	audio := w.audioService
	reading := ui.NewAsync(nil, func(context.Context, struct{}) (*memorySample, error) {
		m := &memorySample{}
		m.resident, m.detail = processMemory(os.Getpid())
		heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		metrics.Read(heap)
		m.heap = heap[0].Value.Uint64()
		if audio != nil {
			if stats, err := audio.Stats(); err == nil {
				m.audio = stats.RustHeapBytes
			}
		}
		for _, entry := range w.service.ConnectionLogs() {
			m.logs += len(entry.Line)
		}
		for pid, name := range live.WorkerProcesses() {
			rss, _ := processMemory(pid)
			switch {
			case strings.HasPrefix(name, "publish-"):
				m.publish += rss
			case strings.HasPrefix(name, "watch-"):
				m.watch += rss
			case name == "preview":
				m.preview += rss
			default:
				m.probe += rss
			}
		}
		return m, nil
	})
	ui.Watch(reading.Get, func(_, _ *memorySample) {
		ui.OnCleanup(ui.Current().After(time.Second, func() { ui.Refresh(reading) }))
	})
	sample := ui.NewMemo(func() memorySample {
		m := *reading.Get()
		m.thumbs, m.files = w.chatThumbBytes, w.chatFileBytes
		for _, msg := range w.snapshot.Peek().Messages {
			m.messages += len(msg.Body)
		}
		if draft := w.draftImage.Peek(); draft != nil {
			width, height := draft.preview.Size()
			m.draft = cap(draft.upload.Data) + width*height*4
		}
		for _, item := range w.artwork {
			if bitmap, ok := item.result.Peek().image.(*ui.Bitmap); ok {
				width, height := bitmap.Size()
				m.artwork += width * height * 4
			}
		}
		if session := w.video.current.Peek(); session != nil {
			m.frames = session.display.FrameBytes()
		}
		return m
	})
	ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Align(s.Stretch), s.Wrap(true)).Children(func() {
		metricPanel("主进程", func() {
			metricRow("进程常驻", func() string { return processSize(sample.Get().resident) })
			metricRow(processDetailLabel, func() string { return processSize(sample.Get().detail) })
			metricRow("Go 堆已用", func() string { return processSize(sample.Get().heap) })
			metricRow("语音引擎 Rust 堆", func() string { return processSize(sample.Get().audio) })
		})
		metricPanel("媒体子进程常驻", func() {
			metricRow("开播", func() string { return bufferSize(sample.Get().publish) })
			metricRow("观看", func() string { return bufferSize(sample.Get().watch) })
			metricRow("来源预览", func() string { return bufferSize(sample.Get().preview) })
			metricRow("设备与编码器探测", func() string { return bufferSize(sample.Get().probe) })
		})
		metricPanel("图片缓存", func() {
			metricRow("聊天缩略图像素", func() string { return bufferSize(sample.Get().thumbs) })
			metricRow("聊天原图文件", func() string { return bufferSize(sample.Get().files) })
			metricRow("待发送图片", func() string { return bufferSize(sample.Get().draft) })
			metricRow("服务器头像与图标像素", func() string { return bufferSize(sample.Get().artwork) })
		})
		metricPanel("内容与缓冲区", func() {
			metricRow("聊天正文", func() string { return bufferSize(sample.Get().messages) })
			metricRow("连接日志文本", func() string { return bufferSize(sample.Get().logs) })
			metricRow("直播画面 YUV", func() string { return bufferSize(sample.Get().frames) })
		})
	})
	ui.Text("图片和缓冲区已计入 Go 堆。位图按每像素 4 字节估算，不含 GPU 纹理。语音引擎仅统计 Rust 分配。").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
}
