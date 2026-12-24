package desktop

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"

	"mygospeak/internal/live"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

const (
	// Leave time for MyGo's two-second idle trim between background samples.
	memorySampleInterval = 3 * time.Second

	memoryHistoryCap = 60
	mibBytes         = 1024 * 1024
)

var initialMemoryLimit = debug.SetMemoryLimit(-1)

var memoryLimitStops = []int{128, 192, 256, 384, 512, 768, 1024, 1536, 2048}

var memoryCeilingStepsMB = []float64{16, 32, 48, 64, 96, 128, 192, 256, 384, 512, 768, 1024, 1536, 2048}

// A missing counter is not a measured zero.
type processUsage struct {
	primary, resident, pss, detail, privateDirty, compressed, swap, peak, commit *uint64
}

type workerMemory struct {
	pid      int
	name     string
	resident *uint64
}

type memoryBreakdown struct {
	total       uint64
	appCache    uint64
	goHeapOther uint64
	goRuntime   uint64
	goFree      uint64
	rustAudio   uint64
	native      uint64
}

type memorySample struct {
	process processUsage
	workers []workerMemory
	audio   *uint64

	mapped, heap, heapLive, heapGoal, heapUnused, stacks, metadata, free, released uint64
	goroutines                                                                     int
	gcCount                                                                        int64
	lastGC                                                                         time.Time

	logs, messages, draft, frames   int
	thumbs, files, preview, artwork int

	breakdown memoryBreakdown
}

type memoryHistory struct {
	totalMB []float64
	heapMB  []float64
}

func newMemoryHistory(snap memorySample) memoryHistory {
	total := float64(snap.breakdown.total) / mibBytes
	heap := float64(snap.heap) / mibBytes
	totalMB := make([]float64, memoryHistoryCap)
	heapMB := make([]float64, memoryHistoryCap)
	for i := range memoryHistoryCap {
		totalMB[i] = total
		heapMB[i] = heap
	}
	return memoryHistory{totalMB: totalMB, heapMB: heapMB}
}

func (h memoryHistory) withSample(snap memorySample) memoryHistory {
	if len(h.totalMB) != memoryHistoryCap || len(h.heapMB) != memoryHistoryCap {
		return newMemoryHistory(snap)
	}
	return memoryHistory{
		totalMB: shiftFloatRing(h.totalMB, float64(snap.breakdown.total)/mibBytes),
		heapMB:  shiftFloatRing(h.heapMB, float64(snap.heap)/mibBytes),
	}
}

func shiftFloatRing(src []float64, v float64) []float64 {
	out := make([]float64, len(src))
	copy(out, src[1:])
	out[len(out)-1] = v
	return out
}

func memoryCeilingMB(peak, limit float64) float64 {
	need := math.Max(peak*1.15, 16)
	if limit > 0 && peak >= limit*0.5 {
		need = math.Max(need, limit*1.08)
	}
	for _, step := range memoryCeilingStepsMB {
		if step >= need {
			return step
		}
	}
	return math.Ceil(need/512) * 512
}

func memoryLimitStopIndex(mb int) int {
	i := 0
	for i+1 < len(memoryLimitStops) && memoryLimitStops[i+1] <= mb {
		i++
	}
	return i
}

func applyGoMemoryLimit(enabled bool, mb int) {
	if !enabled {
		debug.SetMemoryLimit(initialMemoryLimit)
		return
	}
	mb = max(storage.MinMemoryLimitMB, min(storage.MaxMemoryLimitMB, mb))
	debug.SetMemoryLimit(int64(mb) * mibBytes)
}

func bufferSize[T int | uint64](n T) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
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
		{Name: "/gc/heap/live:bytes"},
		{Name: "/gc/heap/goal:bytes"},
		{Name: "/memory/classes/heap/unused:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/memory/classes/heap/stacks:bytes"},
		{Name: "/memory/classes/os-stacks:bytes"},
		{Name: "/memory/classes/metadata/mcache/inuse:bytes"},
		{Name: "/memory/classes/metadata/mcache/free:bytes"},
		{Name: "/memory/classes/metadata/mspan/inuse:bytes"},
		{Name: "/memory/classes/metadata/mspan/free:bytes"},
		{Name: "/memory/classes/metadata/other:bytes"},
		{Name: "/memory/classes/profiling/buckets:bytes"},
		{Name: "/memory/classes/other:bytes"},
	}
	metrics.Read(samples)
	u := func(i int) uint64 {
		if samples[i].Value.Kind() != metrics.KindUint64 {
			return 0
		}
		return samples[i].Value.Uint64()
	}
	m.mapped = u(0)
	m.released = u(1)
	m.heap = u(2)
	m.heapLive = u(3)
	m.heapGoal = u(4)
	m.heapUnused = u(5)
	m.free = u(6)
	m.stacks = u(7) + u(8)
	m.metadata = u(9) + u(10) + u(11) + u(12) + u(13) + u(14) + u(15)

	m.goroutines = runtime.NumGoroutine()
	var gc debug.GCStats
	debug.ReadGCStats(&gc)
	m.gcCount = gc.NumGC
	if gc.NumGC > 0 {
		m.lastGC = gc.LastGC
	}
}

func (m *memorySample) computeBreakdown() {
	appBytes := uint64(max(m.thumbs+m.files+m.preview+m.artwork+m.frames+m.messages+m.logs+m.draft, 0))
	appCache := min(appBytes, m.heap)
	goHeapOther := m.heap - appCache
	goRuntime := m.stacks + m.metadata + m.heapUnused
	goFree := m.free
	goResident := appCache + goHeapOther + goRuntime + goFree

	var rtResident uint64
	if m.mapped > m.released {
		rtResident = m.mapped - m.released
	}
	if rtResident > goResident {
		goRuntime += rtResident - goResident
		goResident = rtResident
	}

	var rustAudio uint64
	if m.audio != nil {
		rustAudio = *m.audio
	}

	var native uint64
	if m.process.primary != nil && *m.process.primary > 0 {
		primary := *m.process.primary
		if primary > goResident {
			rem := primary - goResident
			if rustAudio > rem {
				rustAudio = rem
			}
			native = rem - rustAudio
		} else {
			rustAudio = 0
		}
	}

	m.breakdown = memoryBreakdown{
		total:       goResident + rustAudio + native,
		appCache:    appCache,
		goHeapOther: goHeapOther,
		goRuntime:   goRuntime,
		goFree:      goFree,
		rustAudio:   rustAudio,
		native:      native,
	}
}

func (m *memorySample) mediaCacheBytes() uint64 {
	return uint64(max(m.thumbs+m.files+m.preview+m.artwork, 0))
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
	case live.WorkerListSources:
		return locales.SourceDiscovery()
	case live.WorkerProbe:
		return locales.DeviceProbe()
	default:
		return name
	}
}

type uiMemoryStats struct {
	thumbs, files, messages, draft, preview, artwork, frames int
}

func (w *Window) readUIMemoryStats() uiMemoryStats {
	var st uiMemoryStats
	for _, entry := range w.chatImages {
		if photo := entry.photo; photo != nil {
			width, height := photo.thumbnail.Size()
			st.thumbs += width * height * 4
			st.files += cap(photo.original)
		}
	}
	for _, msg := range w.snapshot.Peek().Messages {
		st.messages += len(msg.Body)
	}
	if draft := w.draftImage.Peek(); draft != nil {
		width, height := draft.preview.Size()
		st.draft = len(draft.upload.Data)
		st.preview = width * height * 4
	}
	for _, item := range w.artwork {
		if bitmap, ok := item.result.Peek().image.(*ui.Bitmap); ok {
			width, height := bitmap.Size()
			st.artwork += width * height * 4
		}
	}
	if session := w.live.current.Peek(); session != nil {
		st.frames = session.display.FrameBytes()
	}
	return st
}

func (w *Window) sampleMemoryBackground(pid int, uiStats uiMemoryStats) memorySample {
	m := memorySample{
		process:  processMemory(pid),
		thumbs:   uiStats.thumbs,
		files:    uiStats.files,
		messages: uiStats.messages,
		draft:    uiStats.draft,
		preview:  uiStats.preview,
		artwork:  uiStats.artwork,
		frames:   uiStats.frames,
	}
	m.readRuntime()
	if audio := w.audio.service; audio != nil {
		if stats, err := audio.Stats(); err == nil {
			m.audio = new(stats.RustHeapBytes)
		}
	}
	for _, entry := range w.service.ConnectionLogs() {
		m.logs += len(entry.Line)
	}
	for id, name := range w.live.manager.WorkerProcesses() {
		m.workers = append(m.workers, workerMemory{id, name, processMemory(id).resident})
	}
	slices.SortFunc(m.workers, func(a, b workerMemory) int { return a.pid - b.pid })
	m.computeBreakdown()
	return m
}

var memoryReclaiming atomic.Bool

func reclaimProcessMemory() bool {
	if !memoryReclaiming.CompareAndSwap(false, true) {
		return false
	}
	defer memoryReclaiming.Store(false)
	debug.FreeOSMemory()
	trimNativeHeap()
	return true
}

func (w *Window) renderMemory() {
	c := ui.Current()
	pid := os.Getpid()

	type request struct {
		stats uiMemoryStats
		free  bool
	}
	next := ui.NewSignalFunc(request{stats: w.readUIMemoryStats()}, nil)
	history := ui.NewSignalFunc(newMemoryHistory(memorySample{}), nil)
	freeing := ui.NewSignal(false)
	detailsOpen := ui.NewSignal(false)
	snap := ui.NewAsyncFunc(next.Get, func(ctx context.Context, req request) (memorySample, error) {
		if req.free {
			reclaimProcessMemory()
		}
		if err := ctx.Err(); err != nil {
			return memorySample{}, err
		}
		return w.sampleMemoryBackground(pid, req.stats), nil
	}, nil)
	refresh := func(free bool) {
		if freeing.Peek() {
			return
		}
		freeing.Set(free)
		next.Set(request{stats: w.readUIMemoryStats(), free: free})
	}
	first := true
	ui.WatchFunc(snap.Get, func(m, _ memorySample) {
		if first {
			history.Set(newMemoryHistory(m))
			first = false
		} else {
			history.Set(history.Peek().withSample(m))
		}
		if freeing.Peek() {
			freeing.Set(false)
			w.showToast(ui.Toast{Title: locales.MemoryFreed()})
		}
		ui.OnCleanup(c.After(memorySampleInterval, func() { refresh(false) }))
	}, nil)
	clearMemoryCache := func() {
		w.clearIdleArtwork()
		w.clearIdleChatImages()
		clear(w.toastAvatars)
		w.showToast(ui.Toast{Title: locales.MemoryCacheCleared()})
		refresh(false)
	}

	segments := []barSegment{
		{label: locales.MemorySegCache, bytes: func() uint64 { return snap.Get().breakdown.appCache }, color: colorSegmentAccent},
		{label: locales.MemorySegHeap, bytes: func() uint64 { return snap.Get().breakdown.goHeapOther }, color: colorSegmentMauve},
		{label: locales.MemorySegRuntime, bytes: func() uint64 { return snap.Get().breakdown.goRuntime }, color: colorSegmentTeal},
		{label: locales.MemorySegAudio, bytes: func() uint64 { return snap.Get().breakdown.rustAudio }, color: colorSegmentPeach},
		{label: locales.MemorySegFree, bytes: func() uint64 { return snap.Get().breakdown.goFree }, color: colorSegmentFree},
		{label: locales.MemorySegNative, bytes: func() uint64 { return snap.Get().breakdown.native }, color: colorSegmentMuted},
	}

	ui.Column().Style(settingsCardStyle).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Justify(s.SpaceBetween), s.Gap(12)).Children(func() {
			ui.Column().Style(s.MinWidth(0), s.Gap(3)).Children(func() {
				ui.Text(func() string {
					return bufferSize(snap.Get().breakdown.total)
				}).Style(s.FontSize(22), s.FontWeight(s.Semibold), s.FontFeatures("tnum"))
				ui.Text(func() string {
					m := snap.Get()
					return locales.MemoryOverviewSummary(bufferSize(m.heap), bufferSize(m.mediaCacheBytes()))
				}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
			})

			ui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
				ui.Button(locales.MemoryClearCache()).
					Disabled(freeing).
					OnClick(clearMemoryCache)
				ui.Button("").
					Label(locales.MemoryFree()).
					Disabled(freeing).
					OnClick(func() { refresh(true) }).
					Children(func() {
						ui.ZStack().Style(s.Align(s.Center), s.Justify(s.Center)).Children(func() {
							ui.Text(locales.MemoryFree()).Style(s.NoWrap(true), s.When(freeing, s.Opacity(0)))
							ui.Show(freeing, func() {
								ui.Spinner().Style(s.Width(13), s.Height(13))
							})
						})
					})
			})
		})

		renderSegmentedBar(locales.MemoryUsage, func() uint64 { return snap.Get().breakdown.total }, segments)

		ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.GapY(6), s.GapX(14)).Children(func() {
			for _, seg := range segments {
				ui.Show(func() bool { return seg.bytes() > 0 }, func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
						ui.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.NoShrink(true), s.Background(seg.color))
						ui.Text(seg.label()).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
						ui.Text(func() string { return bufferSize(seg.bytes()) }).Style(s.FontSize(11.5), s.FontWeight(s.Medium), s.FontFeatures("tnum"))
					})
				})
			}
		})

		w.renderMemoryTrendChart(history)

		ui.Divider()

		w.renderMemoryDetails(pid, snap, detailsOpen)
	})

	ui.Dynamic(func() {
		workers := snap.Get().workers
		if len(workers) == 0 {
			return
		}
		settingsCard(locales.MediaMemory(), func() {
			for _, worker := range workers {
				metricRow(locales.ProcessId(workerName(worker.name), worker.pid), func() string { return measuredSize(worker.resident) })
			}
		})
	})

	w.renderMemoryControls()

	ui.Text(locales.EstimateHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
}

func (w *Window) renderMemoryTrendChart(history *ui.Signal[memoryHistory]) {
	xs := make([]float32, memoryHistoryCap)
	for i := range xs {
		xs[i] = float32(i) / float32(memoryHistoryCap-1)
	}

	limitMB := ui.NewMemo(func() float64 {
		if w.memoryLimitEnabled.Get() {
			return float64(w.memoryLimitMB.Get())
		}
		if initialMemoryLimit < math.MaxInt64 {
			return float64(initialMemoryLimit) / mibBytes
		}
		return 0
	})
	yCeiling := ui.NewMemo(func() float64 {
		h := history.Get()
		return memoryCeilingMB(max(slices.Max(h.totalMB), slices.Max(h.heapMB)), limitMB.Get())
	})
	limitVisible := func() bool {
		lim := limitMB.Get()
		return lim > 0 && lim <= yCeiling.Get()
	}

	sel := ui.NewSignal(-1)
	describe := func(i int) string {
		h := history.Peek()
		if i < 0 || i >= len(h.totalMB) {
			return ""
		}
		total := bufferSize(uint64(math.Max(0, h.totalMB[i]) * mibBytes))
		heap := bufferSize(uint64(math.Max(0, h.heapMB[i]) * mibBytes))
		return locales.MemoryTrendPoint(total, heap)
	}

	swatch := func(color s.Color, label func() string) {
		ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
			ui.Box().Style(s.Width(10), s.Height(2.5), s.Radius(1), s.Background(color))
			ui.Text(label).Style(s.FontSize(11), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
		})
	}

	var totalPath, heapPath, limitPath ui.Path

	ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.SpaceBetween), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Wrap(true), s.GapY(4), s.GapX(12)).Children(func() {
				swatch(s.Palette.Accent, locales.MemoryTrendProcess)
				swatch(colorSegmentMauve, locales.MemoryTrendHeap)
				ui.Show(limitVisible, func() {
					swatch(s.Palette.Warning, func() string {
						lim := limitMB.Get()
						if lim <= 0 {
							return ""
						}
						return locales.MemoryTrendLimit(bufferSize(uint64(lim * mibBytes)))
					})
				})
			})
			ui.Text(func() string {
				return bufferSize(uint64(math.Ceil(yCeiling.Get())) * mibBytes)
			}).Style(s.FontSize(11), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		})

		chart.Plot(chart.Axes{}, func(area ui.Element) {
			area.Draw(func(p *ui.Painter, r ui.Rect) {
				if r.W <= 0 || r.H <= 0 {
					return
				}
				t := p.Theme()
				h := history.Peek()
				lim := limitMB.Peek()
				ceil := yCeiling.Peek()
				yScale := chart.NewLinear(0, ceil)

				gridColor := t.Border.Alpha(0.55)
				p.Line(r.X, chart.Y(r, 0), r.X+r.W, chart.Y(r, 0), 1, gridColor)
				p.Line(r.X, chart.Y(r, 0.5), r.X+r.W, chart.Y(r, 0.5), 1, gridColor)

				n := min(len(xs), len(h.totalMB), len(h.heapMB))
				if n < 2 {
					return
				}
				totalYs := make([]float32, n)
				heapYs := make([]float32, n)
				for i := range n {
					totalYs[i] = yScale.At(h.totalMB[i])
					heapYs[i] = yScale.At(h.heapMB[i])
				}

				areaPath := chart.Area(r, xs[:n], nil, totalYs, chart.CurveLinear)
				p.FillPathGradient(areaPath, ui.LinearGradient{
					From:  t.Accent.Alpha(0.18),
					To:    t.Accent.Alpha(0),
					Angle: 180,
				})
				p.StrokePath(chart.LineInto(&totalPath, r, xs[:n], totalYs, chart.CurveLinear), 1.75, t.Accent)
				p.StrokePath(chart.LineInto(&heapPath, r, xs[:n], heapYs, chart.CurveLinear), 1.25, colorSegmentMauve)

				if lim > 0 && lim <= ceil {
					ly := chart.Y(r, yScale.At(lim))
					limitPath.Reset()
					limitPath.MoveTo(r.X, ly)
					limitPath.LineTo(r.X+r.W, ly)
					limitPath.Dash(0, 4, 3)
					p.StrokePath(&limitPath, 1, t.Warning)
				}
			})

			ui.Effect(func() {
				history.Get()
				limitMB.Get()
				area.Repaint()
			})

			chart.Select(area, chart.Selection{
				Index:    sel,
				Xs:       func() []float32 { return xs },
				Label:    locales.MemoryTrend(),
				Describe: describe,
			})

			ui.Dynamic(func() {
				i := sel.Get()
				h := history.Get()
				if i < 0 || i >= len(h.totalMB) {
					return
				}
				yScale := chart.NewLinear(0, yCeiling.Get())
				fy := yScale.At(h.totalMB[i])
				chart.RuleX(xs[i], 1).Style(s.Background(s.Palette.BorderStrong))
				chart.Point(xs[i], fy, 8, 8).Style(
					s.Radius(4),
					s.Background(s.Palette.Accent),
					s.BorderWidth(2),
					s.BorderColor(colorElevatedBg),
				)
				alignH := s.Start
				if xs[i] > 0.55 {
					alignH = s.End
				}
				chart.Anchor(xs[i], 1, alignH, s.Start, func() {
					ui.Text(describe(i)).Style(
						s.NoWrap(true),
						s.FontSize(11),
						s.FontFeatures("tnum"),
						s.Padding(3, 7),
						s.Radius(5),
						s.Background(colorContentBg),
						s.BorderWidth(1),
						s.BorderColor(colorHairline),
					)
				})
			})
		}).Style(s.Width(s.Fill), s.Height(76))
	})
}

func (w *Window) renderMemoryDetails(pid int, snap *ui.Async[memorySample], open *ui.Signal[bool]) {
	co := ui.CollapsibleBase(open)
	co.Trigger.
		Label(locales.Details()).
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.SpaceBetween),
			s.Padding(6, 4),
			s.Radius(6),
			s.Hover(s.Background(colorRowHoverSoft)),
		).
		Children(func() {
			ui.Text(locales.Details()).Style(s.FontSize(13), s.FontWeight(s.Medium))
			ui.Icon(iconChevronRight).Style(
				s.FontSize(14),
				s.TextColor(s.Palette.TextMuted),
				chevronMotion,
				s.When(open, s.Rotate(90)),
			)
		})

	detailSection := func(title string, body func()) {
		ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
			ui.Text(title).Style(s.FontSize(11.5), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
			body()
		})
	}
	optionalMetric := func(show func() bool, label string, value func() string) {
		ui.Show(show, func() {
			metricRow(label, value)
		})
	}

	co.Panel(func(panel ui.Element) {
		panel.Style(s.Width(s.Fill), s.Gap(14), s.Padding(8, 4, 2, 4))

		detailSection(locales.ProcessId(locales.MainProcess(), pid), func() {
			optionalMetric(func() bool { return snap.Get().process.pss != nil && *snap.Get().process.pss > 0 },
				locales.MemoryMetricPSS(), func() string { return measuredSize(snap.Get().process.pss) })
			optionalMetric(func() bool { return snap.Get().process.commit != nil && *snap.Get().process.commit > 0 },
				locales.PrivateCommit(), func() string { return measuredSize(snap.Get().process.commit) })
			metricRow(locales.Resident(), func() string { return measuredSize(snap.Get().process.resident) })
			optionalMetric(func() bool { return snap.Get().process.detail != nil && *snap.Get().process.detail > 0 },
				processDetailLabel(), func() string { return measuredSize(snap.Get().process.detail) })
			optionalMetric(func() bool { return snap.Get().process.privateDirty != nil && *snap.Get().process.privateDirty > 0 },
				locales.MemoryMetricPrivateDirty(), func() string { return measuredSize(snap.Get().process.privateDirty) })
			optionalMetric(func() bool { return snap.Get().process.peak != nil && *snap.Get().process.peak > 0 },
				locales.PeakResident(), func() string { return measuredSize(snap.Get().process.peak) })
			optionalMetric(func() bool { return snap.Get().process.compressed != nil && *snap.Get().process.compressed > 0 },
				locales.MemoryMetricCompressed(), func() string { return measuredSize(snap.Get().process.compressed) })
			optionalMetric(func() bool { return snap.Get().process.swap != nil && *snap.Get().process.swap > 0 },
				locales.MemoryMetricSwap(), func() string { return measuredSize(snap.Get().process.swap) })
		})

		ui.Divider()

		detailSection(locales.GoRuntime(), func() {
			metricRow(locales.GoMapped(), func() string { return bufferSize(snap.Get().mapped) })
			metricRow(locales.GoMemory()+" *", func() string {
				m := snap.Get()
				if m.mapped <= m.released {
					return bufferSize(uint64(0))
				}
				return bufferSize(m.mapped - m.released)
			})
			metricRow(locales.GoHeap(), func() string { return bufferSize(snap.Get().heap) })
			metricRow(locales.MemoryMetricHeapLive(), func() string { return bufferSize(snap.Get().heapLive) })
			metricRow(locales.MemoryMetricHeapGoal(), func() string { return bufferSize(snap.Get().heapGoal) })
			metricRow(locales.MemoryMetricHeapUnused(), func() string { return bufferSize(snap.Get().heapUnused) })
			metricRow(locales.HeapFree(), func() string { return bufferSize(snap.Get().free) })
			metricRow(locales.Released(), func() string { return bufferSize(snap.Get().released) })
			metricRow(locales.MemoryMetricStacksRuntime(), func() string {
				m := snap.Get()
				return bufferSize(m.stacks + m.metadata)
			})
			metricRow(locales.Goroutines(), func() string { return fmt.Sprint(snap.Get().goroutines) })
			metricRow(locales.GcCount(), func() string { return fmt.Sprint(snap.Get().gcCount) })
			metricRow(locales.LastGC(), func() string { return metricTime(snap.Get().lastGC) })
		})

		ui.Divider()

		detailSection(locales.MemorySectionApp(), func() {
			metricRow(locales.RustHeap(), func() string { return measuredSize(snap.Get().audio) })
			metricRow(locales.ChatFiles(), func() string { return bufferSize(snap.Get().files) })
			metricRow(locales.Thumbnails()+" *", func() string { return bufferSize(snap.Get().thumbs) })
			metricRow(locales.DraftPreview()+" *", func() string { return bufferSize(snap.Get().preview) })
			metricRow(locales.Artwork()+" *", func() string { return bufferSize(snap.Get().artwork) })
			metricRow(locales.ChatText(), func() string { return bufferSize(snap.Get().messages) })
			metricRow(locales.LogText(), func() string { return bufferSize(snap.Get().logs) })
			metricRow(locales.DraftImage(), func() string { return bufferSize(snap.Get().draft) })
			metricRow(locales.Yuv(), func() string { return bufferSize(snap.Get().frames) })
		})
	})
}

func (w *Window) renderMemoryControls() {
	stopIndex := ui.NewSignal(float64(memoryLimitStopIndex(w.memoryLimitMB.Peek())))
	ui.Watch(w.memoryLimitMB.Get, func(mb, _ int) { stopIndex.Set(float64(memoryLimitStopIndex(mb))) })

	settingsCard(locales.MemoryControlTitle(), func() {
		renderSettingsSwitchRow(
			locales.MemoryLimitEnable(),
			locales.MemoryLimitHint(),
			w.memoryLimitEnabled,
			locales.MemoryLimitEnable(),
			func() {
				applyGoMemoryLimit(w.memoryLimitEnabled.Peek(), w.memoryLimitMB.Peek())
			},
		)

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			ui.Text(locales.MemoryLimitValue()).Style(s.FontSize(13), s.NoShrink(true))
			ui.StepSlider(stopIndex, 0, float64(len(memoryLimitStops)-1), 1).
				Label(locales.MemoryLimitValue()).
				Disabled(func() bool { return !w.memoryLimitEnabled.Get() }).
				OnChange(func() {
					mb := memoryLimitStops[int(stopIndex.Peek())]
					w.memoryLimitMB.Set(mb)
					applyGoMemoryLimit(w.memoryLimitEnabled.Peek(), mb)
				}).
				Style(s.Grow(1), s.MinWidth(0))
			ui.Text(func() string {
				idx := int(stopIndex.Get())
				return bufferSize(uint64(memoryLimitStops[idx]) * mibBytes)
			}).Style(s.FontSize(12.5), s.FontFeatures("tnum"), s.FontWeight(s.Medium), s.NoShrink(true))
		})
	})
}
