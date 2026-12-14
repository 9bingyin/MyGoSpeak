package desktop

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/live"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
	"teamspeak-client/locales"
)

const (
	debugMetrics = iota
	debugLogs
	debugMemory
)

type debugSample struct {
	rtt                               tsclient.RoundTripEstimate
	hasRTT                            bool
	settings                          storage.AudioSettings
	stats                             audioengine.Stats
	audioError, mediaEngine           string
	resident, processDetail           uint64
	goMemory, heapAlloc, heapReleased uint64
	gcCount                           int64
	lastGC, lastCleanup               time.Time
	goroutines, pipelines             int
	peers                             int64
}

func (w *Window) renderDebugTab() {
	section := w.settings.debugSection
	hidden := ui.Current().WindowHidden()
	history := ui.NewSignalFunc([]teamspeak.LogEntry(nil), sameHistory[teamspeak.LogEntry])
	ui.Watch(func() bool { return section.Get() == debugLogs && !hidden.Get() }, func(visible, _ bool) {
		if !visible {
			history.Set(nil)
			return
		}
		var pending atomic.Bool
		active := true
		w.service.SetStreamLogCallback(func() {
			if pending.Swap(true) {
				return
			}
			w.dispatch(func() {
				pending.Store(false)
				if active {
					history.Set(w.service.ConnectionLogs())
				}
			})
		})
		ui.OnCleanup(func() {
			active = false
			w.service.SetStreamLogCallback(nil)
		})
		ui.WatchFunc(func() []teamspeak.LogEntry { return w.snapshot.Get().ConnectLogs }, func(_, _ []teamspeak.LogEntry) {
			history.Set(w.service.ConnectionLogs())
		}, sameHistory[teamspeak.LogEntry])
	})
	ui.Row().Style(s.Width(s.Fill), s.Padding(16, 24), s.Align(s.Center), s.NoShrink(true)).Children(func() {
		ui.Segmented(section, locales.Metrics(), locales.ConnectionLogs(), locales.Memory())
		ui.Spacer()
		ui.Show(func() bool { return section.Get() == debugLogs }, func() {
			ui.Button(locales.CopyLogs()).Disabled(func() bool { return len(history.Get()) == 0 }).OnClick(func() {
				var text strings.Builder
				for i, entry := range w.service.ConnectionLogs() {
					if i > 0 {
						text.WriteByte('\n')
					}
					text.WriteString(entry.Line)
				}
				ui.Current().WriteClipboard(text.String())
			})
		})
	})
	ui.DynamicOn(section.Get, func(index int) {
		if index == debugLogs {
			renderConnectionLogs(history)
			return
		}
		ui.Show(func() bool { return !hidden.Get() }, func() {
			render := w.renderMetrics
			if index == debugMemory {
				render = w.renderMemory
			}
			ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(0, 24, 24, 24), s.Gap(12)).Children(render)
			})
		})
	})
}

func (w *Window) pollMetrics() *ui.Signal[debugSample] {
	ctx, cancel := context.WithCancel(w.ctx)
	ui.OnCleanup(cancel)
	sample := ui.NewSignal(debugSample{audioError: locales.ReadingAudio()})
	audio := w.audioService
	if audio != nil {
		w.notifyError(locales.EnableDiagnosticsFailed(), audio.SetDiagnostics(true))
		ui.OnCleanup(func() { _ = audio.SetDiagnostics(false) })
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var gc debug.GCStats
		for ctx.Err() == nil {
			var next debugSample
			next.resident, next.processDetail = processMemory(os.Getpid())
			next.pipelines, next.peers, next.lastCleanup = live.MediaStats()
			next.mediaEngine = live.EngineStatus()
			next.goroutines = runtime.NumGoroutine()
			next.goMemory, next.heapAlloc, next.heapReleased = goMemoryUsage()
			debug.ReadGCStats(&gc)
			next.gcCount = gc.NumGC
			if gc.NumGC > 0 {
				next.lastGC = gc.LastGC
			}
			next.rtt, next.hasRTT = w.service.RoundTrip()
			if audio == nil {
				next.audioError = locales.AudioUnavailable()
			} else {
				next.settings = audio.Settings()
				var err error
				next.stats, err = audio.Stats()
				if err != nil {
					next.audioError = err.Error()
				}
			}
			w.dispatch(func() {
				if ctx.Err() == nil {
					if session := w.video.current.Peek(); session != nil && session.publishing {
						if status := session.display.EncoderStatus(); status != "" {
							next.mediaEngine = status
						}
					}
					sample.Set(next)
				}
			})
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return sample
}

func (w *Window) renderMetrics() {
	sample := w.pollMetrics()
	connected := func() bool { return w.snapshot.Get().Status == ts.StatusConnected && !w.snapshot.Get().Reconnecting }
	latency := func(d time.Duration) string {
		if !connected() || !sample.Get().hasRTT {
			return "—"
		}
		return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond))
	}
	ui.Column().Style(s.Width(s.Fill), s.Padding(16), s.Gap(14), s.Background(colorElevatedBg), s.Radius(10)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.Background(func() s.Color {
				if connected() {
					return colorOnlineGreen
				}
				return s.Palette.TextMuted
			}))
			ui.Text(func() string { snap := w.snapshot.Get(); return statusLabel(snap.Status, snap.Reconnecting) }).Style(s.FontWeight(s.Semibold), s.FontSize(14), s.NoShrink(true))
			ui.Text(func() string { return w.snapshot.Get().Address }).TooltipTruncated().Style(s.SingleLine(true), s.MinWidth(0), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
		ui.Box().Style(s.Width(s.Fill), s.Columns(s.Repeat(3, s.Fr(1))), s.Gap(12)).Children(func() {
			metricTile(locales.RoundTrip(), func() string { return latency(sample.Get().rtt.Mean) })
			metricTile(locales.LatencyDeviation(), func() string { return latency(sample.Get().rtt.Deviation) })
			metricTile(locales.JitterBuffer(), func() string {
				ms := sample.Get().stats.JitterBufferMs
				if !connected() || ms == 0 {
					return "—"
				}
				return fmt.Sprintf("%d ms", ms)
			})
		})
	})
	ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Wrap(true)).Children(func() {
		metricPanel(locales.ProcessStreaming(), func() {
			metricRow(locales.Resident(), func() string { return processSize(sample.Get().resident) })
			metricRow(processDetailLabel(), func() string { return processSize(sample.Get().processDetail) })
			metricRow(locales.StreamStatus(), func() string {
				session := w.video.current.Get()
				switch {
				case session == nil:
					return locales.Idle()
				case !session.publishing:
					return locales.Watching()
				case !session.ready.Get():
					return locales.StartingStream()
				default:
					return locales.Streaming()
				}
			})
			metricRow(locales.Sessions(), func() string { return fmt.Sprint(sample.Get().peers) })
			metricRow(locales.Workers(), func() string { return fmt.Sprint(sample.Get().pipelines) })
			metricRow(locales.LastCleanup(), func() string { return metricTime(sample.Get().lastCleanup) })
		})
		metricPanel(locales.GoRuntime(), func() {
			metricRow(locales.GoMemory(), func() string { return processSize(sample.Get().goMemory) })
			metricRow(locales.GoHeap(), func() string { return processSize(sample.Get().heapAlloc) })
			metricRow(locales.Released(), func() string { return fmt.Sprintf("%.1f MiB", float64(sample.Get().heapReleased)/(1<<20)) })
			metricRow(locales.GcCount(), func() string { return fmt.Sprint(sample.Get().gcCount) })
			metricRow(locales.LastGC(), func() string { return metricTime(sample.Get().lastGC) })
			metricRow("Goroutine", func() string { return fmt.Sprint(sample.Get().goroutines) })
		})
	})
	settingsCard(locales.MediaEngine(), func() {
		ui.Text(func() string {
			if status := sample.Get().mediaEngine; status != "" {
				return status
			}
			return locales.Idle()
		}).Style(s.Width(s.Fill), s.FontSize(13), s.TextColor(s.Palette.TextMuted))
	})
	ui.DynamicOn(func() string { return sample.Get().audioError }, func(message string) {
		if message != "" {
			ui.Text(message).Style(s.TextColor(s.Palette.TextMuted))
			return
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Wrap(true)).Children(func() {
			metricPanel(locales.MicProcessing(), func() {
				metricRow(locales.NoiseSuppression(), func() string { return noiseLabel(sample.Get().settings.NoiseSuppression) })
				ui.DynamicOn(func() string { return sample.Get().settings.NoiseSuppression }, func(mode string) {
					switch mode {
					case storage.NoiseRNNoise:
						metricRow(locales.VoiceProbability(), func() string {
							v := sample.Get().stats.SpeechProbability
							if v == nil {
								return "—"
							}
							return fmt.Sprintf("%.0f%%", *v*100)
						})
					case storage.NoiseDeepFilterNet3:
						metricRow(locales.LocalSNR(), func() string { return decibels(sample.Get().stats.LocalSnrDB, "dB") })
					}
				})
				metricRow(locales.ProcessedLevel(), func() string { return decibels(sample.Get().stats.MicLevelDBFS, "dBFS") })
				metricRow(locales.EchoCancellation(), func() string {
					return ternaryString(sample.Get().settings.EchoCancellation, "AEC3", locales.Disabled())
				})
				metricRow(locales.EchoReduction(), func() string { return decibels(sample.Get().stats.EchoReductionDB, "dB") })
				metricRow(locales.EchoDelay(), func() string {
					v := sample.Get().stats.EchoDelayMs
					if v == nil {
						return "—"
					}
					return fmt.Sprintf("%d ms", *v)
				})
			})
			metricPanel(locales.PlaybackLeveling(), func() {
				metricRow(locales.Leveling(), func() string {
					return ternaryString(sample.Get().settings.AutoLeveling, locales.Enabled(), locales.Disabled())
				})
				metricRow(locales.TargetLoudness(), func() string { return fmt.Sprintf("%.0f LUFS", sample.Get().settings.TargetLUFS) })
				metricRow(locales.AverageGain(), func() string { return decibels(sample.Get().stats.MeanGainDB, "dB") })
				metricRow(locales.OutputVolume(), func() string { return gainLabel(gainDB(sample.Get().settings.OutputVolume)) })
				metricRow(locales.Fec(), func() string { return locales.Frames(int(sample.Get().stats.FramesFEC)) })
				metricRow(locales.Plc(), func() string { return locales.Frames(int(sample.Get().stats.FramesPLC)) })
			})
		})
		settingsCard(locales.EngineTotals(), func() {
			ui.Box().Style(s.Width(s.Fill), s.Columns(s.Repeat(3, s.Fr(1))), s.Gap(14)).Children(func() {
				metricTile(locales.ReceivedPackets(), func() string { return fmt.Sprint(sample.Get().stats.PacketsReceived) })
				metricTile(locales.LatePackets(), func() string { return fmt.Sprint(sample.Get().stats.PacketsLate) })
				metricTile(locales.OutOfOrderPackets(), func() string { return fmt.Sprint(sample.Get().stats.PacketsReordered) })
				metricTile(locales.DuplicatePackets(), func() string { return fmt.Sprint(sample.Get().stats.PacketsDuplicate) })
				metricTile(locales.InvalidPackets(), func() string { return fmt.Sprint(sample.Get().stats.PacketsInvalid) })
				metricTile(locales.CaptureDrops(), func() string { return fmt.Sprint(sample.Get().stats.CaptureDrops) })
				metricTile(locales.PlaybackUnderruns(), func() string { return fmt.Sprint(sample.Get().stats.PlaybackUnderruns) })
				metricTile(locales.CaptureErrors(), func() string { return fmt.Sprint(sample.Get().stats.CaptureStreamErrors) })
				metricTile(locales.PlaybackErrors(), func() string { return fmt.Sprint(sample.Get().stats.PlaybackStreamErrors) })
			})
		})
	})
}

func processSize(bytes uint64) string {
	if bytes == 0 {
		return "—"
	}
	return bufferSize(bytes)
}

func metricTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Format("15:04:05")
}

func decibels(value *float64, unit string) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f %s", *value, unit)
}

func metricPanel(title string, children func()) {
	ui.Column().Style(s.Width(250), s.Grow(1), s.Padding(16), s.Gap(10), s.Background(colorElevatedBg), s.Radius(10)).Children(func() {
		ui.Text(title).Style(s.FontSize(14), s.FontWeight(s.Semibold))
		children()
	})
}

func metricRow(label string, value func() string) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
		ui.Text(label).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Grow(1))
		ui.Text(value).Style(s.FontSize(12.5), s.FontFeatures("tnum"), s.FontWeight(s.Medium))
	})
}

func metricTile(label string, value func() string) {
	ui.Column().Style(s.Gap(4)).Children(func() {
		ui.Text(label).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		ui.Text(value).Style(s.FontSize(17), s.FontFeatures("tnum"), s.FontWeight(s.Semibold))
	})
}

func renderConnectionLogs(history *ui.Signal[[]teamspeak.LogEntry]) {
	ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.Padding(0, 24, 24, 24)).Children(func() {
		ui.Show(func() bool { return len(history.Get()) > 0 }, func() {
			ui.List(history, func(e teamspeak.LogEntry) uint64 { return e.ID }, func(e teamspeak.LogEntry, _ ui.ListRow) {
				renderLogLine(e.Line)
			}).FollowEnd().Style(s.Width(s.Fill), s.Grow(1), s.Radius(10), s.Background(colorElevatedBg))
		}, func() { ui.Text(locales.NoLogs()).Style(s.TextColor(s.Palette.TextMuted), s.FontSize(13)) })
	})
}

func renderLogLine(line string) {
	ui.RichText(func() {
		stamp, rest, ok := strings.Cut(line, " ")
		level, message, hasMessage := strings.Cut(rest, " ")
		if !ok || !hasMessage || !strings.HasPrefix(stamp, "time=") || !strings.HasPrefix(level, "level=") {
			ui.Text(line)
			return
		}
		color := s.Palette.Accent
		switch level {
		case "level=ERROR":
			color = s.Palette.Danger
		case "level=WARN":
			color = s.Palette.Warning
		}
		ui.Text(stamp + " ").Style(s.TextColor(s.Palette.TextMuted))
		ui.Text(level+" ").Style(s.TextColor(color), s.FontWeight(s.Semibold))
		ui.Text(message)
	}).Selectable().Style(s.Width(s.Fill), s.Padding(9, 12), s.Font("monospace"), s.FontSize(11.5), s.LineHeight(1.45), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline))
}
