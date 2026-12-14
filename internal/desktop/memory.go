package desktop

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/live"
	"teamspeak-client/locales"
)

// A missing counter is not a measured zero.
type processUsage struct {
	resident, detail, peak, commit *uint64
}

type workerMemory struct {
	pid      int
	name     string
	resident *uint64
}

type memorySample struct {
	process                              processUsage
	workers                              []workerMemory
	audio                                *uint64
	mapped, heap, stacks, free, released uint64
	goroutines                           int
	gcCount                              int64
	lastGC                               time.Time

	logs, messages, draft, frames   int
	thumbs, files, preview, artwork int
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

func measuredSize(bytes *uint64) string {
	if bytes == nil {
		return "—"
	}
	return bufferSize(*bytes)
}

func (m *memorySample) readRuntime() {
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/stacks:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
	}
	metrics.Read(samples)
	m.mapped = samples[0].Value.Uint64()
	m.released = samples[1].Value.Uint64()
	m.heap = samples[2].Value.Uint64()
	m.stacks = samples[3].Value.Uint64()
	m.free = samples[4].Value.Uint64()
	m.goroutines = runtime.NumGoroutine()
	var gc debug.GCStats
	debug.ReadGCStats(&gc)
	m.gcCount = gc.NumGC
	if gc.NumGC > 0 {
		m.lastGC = gc.LastGC
	}
}

func workerName(name string) string {
	if codec, ok := strings.CutPrefix(name, "publish-"); ok {
		return locales.Publishing() + " · " + codec
	}
	if codec, ok := strings.CutPrefix(name, "watch-"); ok {
		return locales.Viewing() + " · " + codec
	}
	switch name {
	case "preview":
		return locales.SourcePreview()
	case "audio-apps":
		return locales.AudioAppProbe()
	case "probe":
		return locales.DeviceProbe()
	default:
		return name
	}
}

func (w *Window) renderMemory() {
	audio := w.audioService
	pid := os.Getpid()
	// Leave time for MyGo's two-second idle trim between samples.
	reading := pollDiagnostics(3*time.Second, func() memorySample {
		m := memorySample{process: processMemory(pid)}
		m.readRuntime()
		if audio != nil {
			if stats, err := audio.Stats(); err == nil {
				m.audio = &stats.RustHeapBytes
			}
		}
		for _, entry := range w.service.ConnectionLogs() {
			m.logs += len(entry.Line)
		}
		for id, name := range live.WorkerProcesses() {
			m.workers = append(m.workers, workerMemory{id, name, processMemory(id).resident})
		}
		slices.SortFunc(m.workers, func(a, b workerMemory) int { return a.pid - b.pid })
		return m
	})
	sample := ui.NewMemo(func() *memorySample {
		m := reading()
		m.thumbs, m.files = w.chatThumbBytes, w.chatFileBytes
		for _, msg := range w.snapshot.Peek().Messages {
			m.messages += len(msg.Body)
		}
		if draft := w.draftImage.Peek(); draft != nil {
			width, height := draft.preview.Size()
			m.draft = len(draft.upload.Data)
			m.preview = width * height * 4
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
		return &m
	})
	settingsCard(locales.ProcessId(locales.MainProcess(), pid), func() {
		pair := []s.Attr{s.Basis(300), s.Grow(1), s.Columns(s.Repeat(2, s.Fr(1))), s.Gap(14)}
		ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(14)).Children(func() {
			ui.Box().Style(pair...).Children(func() {
				metricTile(locales.Resident(), func() string { return measuredSize(sample.Get().process.resident) })
				metricTile(processDetailLabel(), func() string { return measuredSize(sample.Get().process.detail) })
			})
			if runtime.GOOS == "windows" {
				ui.Box().Style(pair...).Children(func() {
					metricTile(locales.PeakResident(), func() string { return measuredSize(sample.Get().process.peak) })
					metricTile(locales.PrivateCommit(), func() string { return measuredSize(sample.Get().process.commit) })
				})
			}
		})
	})
	ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Align(s.Stretch), s.Wrap(true)).Children(func() {
		metricPanel(locales.MemoryAllocation(), func() {
			metricRow(locales.GoMapped(), func() string { return bufferSize(sample.Get().mapped) })
			metricRow(locales.GoMemory()+" *", func() string {
				m := sample.Get()
				return bufferSize(m.mapped - m.released)
			})
			metricRow(locales.GoHeap(), func() string { return bufferSize(sample.Get().heap) })
			metricRow(locales.GoStacks(), func() string { return bufferSize(sample.Get().stacks) })
			metricRow(locales.RustHeap(), func() string { return measuredSize(sample.Get().audio) })
		})
		metricPanel(locales.GoRuntime(), func() {
			metricRow(locales.HeapFree(), func() string { return bufferSize(sample.Get().free) })
			metricRow(locales.Released(), func() string { return bufferSize(sample.Get().released) })
			metricRow(locales.Goroutines(), func() string { return fmt.Sprint(sample.Get().goroutines) })
			metricRow(locales.GcCount(), func() string { return fmt.Sprint(sample.Get().gcCount) })
			metricRow(locales.LastGC(), func() string { return metricTime(sample.Get().lastGC) })
		})
		metricPanel(locales.ImageCache(), func() {
			metricRow(locales.ChatFiles(), func() string { return bufferSize(sample.Get().files) })
			metricRow(locales.Thumbnails()+" *", func() string { return bufferSize(sample.Get().thumbs) })
			metricRow(locales.DraftPreview()+" *", func() string { return bufferSize(sample.Get().preview) })
			metricRow(locales.Artwork()+" *", func() string { return bufferSize(sample.Get().artwork) })
		})
		metricPanel(locales.Buffers(), func() {
			metricRow(locales.ChatText(), func() string { return bufferSize(sample.Get().messages) })
			metricRow(locales.LogText(), func() string { return bufferSize(sample.Get().logs) })
			metricRow(locales.DraftImage(), func() string { return bufferSize(sample.Get().draft) })
			metricRow(locales.Yuv(), func() string { return bufferSize(sample.Get().frames) })
		})
	})
	ui.Dynamic(func() {
		workers := sample.Get().workers
		if len(workers) == 0 {
			return
		}
		settingsCard(locales.MediaMemory(), func() {
			for _, worker := range workers {
				metricRow(locales.ProcessId(workerName(worker.name), worker.pid), func() string { return measuredSize(worker.resident) })
			}
		})
	})
	ui.Text(locales.EstimateHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
}
