package desktop

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/live"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
	"teamspeak-client/locales"
)

const (
	debugConnection = iota
	debugVoice
	debugMemory
	debugLogs
)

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
		ui.Segmented(section, locales.Connection(), locales.VoiceStats(), locales.Memory(), locales.Logs())
		ui.Spacer()
		ui.Show(func() bool { return section.Get() == debugLogs && len(history.Get()) > 0 }, func() {
			ui.ButtonBase().Label(locales.CopyLogs()).Tooltip(locales.CopyLogs()).
				Style(s.Padding(7), s.Radius(6), s.Hover(s.Background(colorRowHoverSoft))).
				OnClick(func() {
					var text strings.Builder
					for i, entry := range w.service.ConnectionLogs() {
						if i > 0 {
							text.WriteByte('\n')
						}
						text.WriteString(entry.Line)
					}
					ui.Current().WriteClipboard(text.String())
				}).Children(func() { ui.Icon(iconCopy).Style(s.FontSize(16)) })
		})
	})
	ui.Show(func() bool { return !hidden.Get() }, func() {
		ui.DynamicOn(section.Get, func(index int) {
			if index == debugLogs {
				renderConnectionLogs(history)
				return
			}
			render := w.renderConnection
			switch index {
			case debugVoice:
				render = w.renderVoiceStats
			case debugMemory:
				render = w.renderMemory
			}
			ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(0, 24, 24, 24), s.Gap(12)).Children(render)
			})
		})
	})
}

// Refresh only after the previous read completes. Leaving the section disposes the timer and fetch.
func pollDiagnostics[T any](interval time.Duration, read func() T) func() T {
	reading := ui.NewAsync(nil, func(context.Context, struct{}) (T, error) {
		return read(), nil
	})
	ui.WatchFunc(reading.Get, func(_, _ T) {
		ui.OnCleanup(ui.Current().After(interval, func() { ui.Refresh(reading) }))
	}, nil)
	return reading.Get
}

func (w *Window) renderConnection() {
	connected := func() bool { return w.snapshot.Get().Status == ts.StatusConnected && !w.snapshot.Get().Reconnecting }
	settingsCard(locales.Server(), func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.Background(func() s.Color {
				if connected() {
					return colorOnlineGreen
				}
				return s.Palette.TextMuted
			}))
			ui.Text(func() string {
				snap := w.snapshot.Get()
				return statusLabel(snap.Status, snap.Reconnecting)
			}).Style(s.FontWeight(s.Semibold), s.FontSize(14), s.NoShrink(true))
			ui.Text(func() string { return w.snapshot.Get().Address }).TooltipTruncated().Style(s.SingleLine(true), s.MinWidth(0), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
		ui.Show(connected, func() {
			ui.DynamicOn(func() [2]uint64 {
				snap := w.snapshot.Get()
				return [2]uint64{snap.SessionGen, snap.ConnectionID}
			}, func(_ [2]uint64) {
				type latency struct{ mean, deviation string }
				rtt := pollDiagnostics(5*time.Second, func() latency {
					sample, ok := w.service.RoundTrip()
					if !ok {
						return latency{"—", "—"}
					}
					ms := func(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond)) }
					return latency{ms(sample.Mean), ms(sample.Deviation)}
				})
				ui.Box().Style(s.Width(s.Fill), s.Columns(s.Repeat(2, s.Fr(1))), s.Gap(12)).Children(func() {
					metricTile(locales.RoundTrip(), func() string { return rtt().mean })
					metricTile(locales.LatencyDeviation(), func() string { return rtt().deviation })
				})
				w.renderVoicePacketLoss()
				w.renderVoiceEncryption()
			})
		})
	})

	type mediaSample struct {
		workers  int
		peers    int64
		lastExit time.Time
	}
	media := pollDiagnostics(3*time.Second, func() mediaSample {
		workers, peers, lastExit := live.MediaStats()
		return mediaSample{workers, peers, lastExit}
	})
	settingsCard(locales.Live(), func() {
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
		metricRow(locales.Sessions(), func() string { return fmt.Sprint(media().peers) })
		metricRow(locales.Workers(), func() string { return fmt.Sprint(media().workers) })
		ui.Show(func() bool { return !media().lastExit.IsZero() }, func() {
			metricRow(locales.LastCleanup(), func() string { return metricTime(media().lastExit) })
		})
		ui.DynamicOn(func() string {
			media()
			if session := w.video.current.Get(); session != nil && session.publishing {
				return session.display.EncoderStatus()
			}
			return ""
		}, func(status string) {
			if status != "" {
				ui.Text(status).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			}
		})
	})
}

func (w *Window) renderVoiceStats() {
	audio := w.audioService
	if audio == nil {
		ui.Text(locales.AudioUnavailable())
		return
	}
	if err := audio.SetDiagnostics(true); err != nil {
		ui.Text(locales.ErrorDetail(locales.EnableDiagnosticsFailed(), err.Error()))
		return
	}
	ui.OnCleanup(func() { w.notifyError(locales.DisableDiagnosticsFailed(), audio.SetDiagnostics(false)) })
	type voiceSample struct {
		settings storage.AudioSettings
		stats    audioengine.Stats
		err      error
	}
	sample := pollDiagnostics(time.Second, func() voiceSample {
		stats, err := audio.Stats()
		return voiceSample{audio.Settings(), stats, err}
	})
	ui.DynamicOn(func() string {
		if err := sample().err; err != nil {
			return err.Error()
		}
		return ""
	}, func(message string) {
		if message != "" {
			ui.Text(message).Selectable()
			return
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Wrap(true), s.Align(s.Stretch)).Children(func() {
			metricPanel(locales.MicProcessing(), func() {
				metricRow(locales.NoiseSuppression(), func() string { return noiseLabel(sample().settings.NoiseSuppression) })
				ui.DynamicOn(func() string { return sample().settings.NoiseSuppression }, func(mode string) {
					switch mode {
					case storage.NoiseRNNoise:
						metricRow(locales.VoiceProbability()+" *", func() string {
							v := sample().stats.SpeechProbability
							if v == nil {
								return "—"
							}
							return fmt.Sprintf("%.0f%%", *v*100)
						})
					case storage.NoiseDeepFilterNet3:
						metricRow(locales.LocalSNR()+" *", func() string { return decibels(sample().stats.LocalSnrDB, "dB") })
					}
				})
				metricRow(locales.ProcessedLevel(), func() string { return decibels(sample().stats.MicLevelDBFS, "dBFS") })
				metricRow(locales.EchoCancellation(), func() string {
					return ternaryString(sample().settings.EchoCancellation, "AEC3", locales.Disabled())
				})
				metricRow(locales.EchoReduction()+" *", func() string { return decibels(sample().stats.EchoReductionDB, "dB") })
				metricRow(locales.EchoDelay()+" *", func() string {
					v := sample().stats.EchoDelayMs
					if v == nil {
						return "—"
					}
					return fmt.Sprintf("%d ms", *v)
				})
			})
			metricPanel(locales.PlaybackLeveling(), func() {
				metricRow(locales.Leveling(), func() string {
					return ternaryString(sample().settings.AutoLeveling, locales.Enabled(), locales.Disabled())
				})
				metricRow(locales.TargetLoudness(), func() string { return fmt.Sprintf("%.0f LUFS", sample().settings.TargetLUFS) })
				metricRow(locales.AverageGain(), func() string { return decibels(sample().stats.MeanGainDB, "dB") })
				metricRow(locales.OutputVolume(), func() string { return gainLabel(gainDB(sample().settings.OutputVolume)) })
			})
			metricPanel(locales.AudioPackets(), func() {
				metricRow(locales.JitterBuffer(), func() string {
					ms := sample().stats.JitterBufferMs
					if ms == 0 || w.snapshot.Get().Status != ts.StatusConnected || w.snapshot.Get().Reconnecting {
						return "—"
					}
					return fmt.Sprintf("%d ms", ms)
				})
				metricRow(locales.ReceivedPackets(), func() string { return fmt.Sprint(sample().stats.PacketsReceived) })
				metricRow(locales.LatePackets(), func() string { return fmt.Sprint(sample().stats.PacketsLate) })
				metricRow(locales.OutOfOrderPackets(), func() string { return fmt.Sprint(sample().stats.PacketsReordered) })
				metricRow(locales.DuplicatePackets(), func() string { return fmt.Sprint(sample().stats.PacketsDuplicate) })
				metricRow(locales.InvalidPackets(), func() string { return fmt.Sprint(sample().stats.PacketsInvalid) })
				metricRow(locales.Fec(), func() string { return locales.Frames(int(sample().stats.FramesFEC)) })
				metricRow(locales.Plc(), func() string { return locales.Frames(int(sample().stats.FramesPLC)) })
			})
			metricPanel(locales.AudioDeviceStats(), func() {
				metricRow(locales.CaptureDrops(), func() string { return fmt.Sprint(sample().stats.CaptureDrops) })
				metricRow(locales.PlaybackUnderruns(), func() string { return fmt.Sprint(sample().stats.PlaybackUnderruns) })
				metricRow(locales.CaptureErrors(), func() string { return fmt.Sprint(sample().stats.CaptureStreamErrors) })
				metricRow(locales.PlaybackErrors(), func() string { return fmt.Sprint(sample().stats.PlaybackStreamErrors) })
			})
		})
		ui.Text(locales.VoiceStatsHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
	})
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
	ui.Column().Style(s.Basis(290), s.Grow(1), s.Padding(16), s.Gap(10), s.Background(colorElevatedBg), s.Radius(10)).Children(func() {
		ui.Text(title).Style(s.FontSize(14), s.FontWeight(s.Semibold))
		children()
	})
}

func metricRow(label string, value func() string) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
		ui.Text(label).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Grow(1), s.MinWidth(0))
		ui.Text(value).Style(s.FontSize(12.5), s.FontFeatures("tnum"), s.FontWeight(s.Medium), s.NoShrink(true))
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
