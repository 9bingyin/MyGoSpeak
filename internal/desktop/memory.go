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
	"teamspeak-client/locales"
)

type memorySample struct {
	resident, detail, managed, heap, audio uint64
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

func goMemoryUsage() (managed, heap, released uint64) {
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples)
	released = samples[2].Value.Uint64()
	return samples[0].Value.Uint64() - released, samples[1].Value.Uint64(), released
}

func (w *Window) renderMemory() {
	audio := w.audioService
	reading := ui.NewAsync(nil, func(context.Context, struct{}) (*memorySample, error) {
		m := &memorySample{}
		m.resident, m.detail = processMemory(os.Getpid())
		m.managed, m.heap, _ = goMemoryUsage()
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
		// Leave MyGo's two-second idle trim time to release unused render buffers.
		ui.OnCleanup(ui.Current().After(3*time.Second, func() { ui.Refresh(reading) }))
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
		metricPanel(locales.MainProcess(), func() {
			metricRow(locales.Resident(), func() string { return processSize(sample.Get().resident) })
			metricRow(processDetailLabel(), func() string { return processSize(sample.Get().detail) })
			metricRow(locales.GoMemory(), func() string { return processSize(sample.Get().managed) })
			metricRow(locales.GoHeap(), func() string { return processSize(sample.Get().heap) })
			metricRow(locales.RustHeap(), func() string { return processSize(sample.Get().audio) })
		})
		metricPanel(locales.MediaMemory(), func() {
			metricRow(locales.Publishing(), func() string { return bufferSize(sample.Get().publish) })
			metricRow(locales.Viewing(), func() string { return bufferSize(sample.Get().watch) })
			metricRow(locales.SourcePreview(), func() string { return bufferSize(sample.Get().preview) })
			metricRow(locales.DeviceProbe(), func() string { return bufferSize(sample.Get().probe) })
		})
		metricPanel(locales.ImageCache(), func() {
			metricRow(locales.Thumbnails(), func() string { return bufferSize(sample.Get().thumbs) })
			metricRow(locales.ChatFiles(), func() string { return bufferSize(sample.Get().files) })
			metricRow(locales.DraftImage(), func() string { return bufferSize(sample.Get().draft) })
			metricRow(locales.Artwork(), func() string { return bufferSize(sample.Get().artwork) })
		})
		metricPanel(locales.Buffers(), func() {
			metricRow(locales.ChatText(), func() string { return bufferSize(sample.Get().messages) })
			metricRow(locales.LogText(), func() string { return bufferSize(sample.Get().logs) })
			metricRow(locales.Yuv(), func() string { return bufferSize(sample.Get().frames) })
		})
	})
	ui.Text(locales.MemoryHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
}
