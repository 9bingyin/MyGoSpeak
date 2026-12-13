package desktop

import (
	"context"
	"fmt"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

const (
	debugMetrics = iota
	debugLogs
)

type debugSample struct {
	rtt        tsclient.RoundTripEstimate
	hasRTT     bool
	settings   storage.AudioSettings
	stats      audioengine.Stats
	audioError string
}

func (w *Window) renderDebugTab() {
	section := w.settings.debugSection
	ui.Row().Style(s.Width(s.Fill), s.Padding(16, 24), s.Align(s.Center), s.NoShrink(true)).Children(func() {
		ui.Segmented(section, "实时指标", "连接日志")
		ui.Spacer()
		ui.Show(func() bool { return section.Get() == debugLogs }, func() {
			ui.Button("复制日志").Disabled(func() bool { return len(w.snapshot.Get().ConnectLogs) == 0 }).OnClick(func() {
				ui.Current().WriteClipboard(strings.Join(w.snapshot.Peek().ConnectLogs, "\n"))
			})
		})
	})
	ui.DynamicOn(section.Get, func(index int) {
		if index == debugLogs {
			w.renderConnectionLogs()
			return
		}
		ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(0, 24, 24, 24), s.Gap(12)).Children(w.renderMetrics)
		})
	})
}

func (w *Window) pollMetrics() *ui.Signal[debugSample] {
	ctx, cancel := context.WithCancel(w.ctx)
	ui.OnCleanup(cancel)
	sample := ui.NewSignal(debugSample{audioError: "正在读取音频指标…"})
	audio := w.audioService
	if audio != nil {
		w.notifyError("开启音频诊断失败", audio.SetDiagnostics(true))
		ui.OnCleanup(func() { _ = audio.SetDiagnostics(false) })
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			var next debugSample
			next.rtt, next.hasRTT = w.service.RoundTrip()
			if audio == nil {
				next.audioError = "音频引擎不可用"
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
			metricTile("往返延迟", func() string { return latency(sample.Get().rtt.Mean) })
			metricTile("延迟标准差", func() string { return latency(sample.Get().rtt.Deviation) })
			metricTile("抖动缓冲", func() string {
				ms := sample.Get().stats.JitterBufferMs
				if !connected() || ms == 0 {
					return "—"
				}
				return fmt.Sprintf("%d ms", ms)
			})
		})
	})
	ui.DynamicOn(func() string { return sample.Get().audioError }, func(message string) {
		if message != "" {
			ui.Text(message).Style(s.TextColor(s.Palette.TextMuted))
			return
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Wrap(true)).Children(func() {
			metricPanel("麦克风处理", func() {
				metricRow("噪音抑制", func() string { return noiseLabel(sample.Get().settings.NoiseSuppression) })
				ui.DynamicOn(func() string { return sample.Get().settings.NoiseSuppression }, func(mode string) {
					switch mode {
					case storage.NoiseRNNoise:
						metricRow("语音概率", func() string {
							v := sample.Get().stats.SpeechProbability
							if v == nil {
								return "—"
							}
							return fmt.Sprintf("%.0f%%", *v*100)
						})
					case storage.NoiseDeepFilterNet3:
						metricRow("局部信噪比", func() string { return decibels(sample.Get().stats.LocalSnrDB, "dB") })
					}
				})
				metricRow("处理后电平", func() string { return decibels(sample.Get().stats.MicLevelDBFS, "dBFS") })
				metricRow("回声抵消", func() string { return ternaryString(sample.Get().settings.EchoCancellation, "AEC3", "已关闭") })
				metricRow("回声衰减 (ERLE)", func() string { return decibels(sample.Get().stats.EchoReductionDB, "dB") })
				metricRow("回声延迟", func() string {
					v := sample.Get().stats.EchoDelayMs
					if v == nil {
						return "—"
					}
					return fmt.Sprintf("%d ms", *v)
				})
			})
			metricPanel("播放与平衡", func() {
				metricRow("自动平衡", func() string { return ternaryString(sample.Get().settings.AutoLeveling, "已开启", "已关闭") })
				metricRow("目标响度", func() string { return fmt.Sprintf("%.0f LUFS", sample.Get().settings.TargetLUFS) })
				metricRow("语音平均增益", func() string { return decibels(sample.Get().stats.MeanGainDB, "dB") })
				metricRow("输出音量", func() string { return gainLabel(gainDB(sample.Get().settings.OutputVolume)) })
				metricRow("累计纠错 (FEC)", func() string { return fmt.Sprintf("%d 帧", sample.Get().stats.FramesFEC) })
				metricRow("累计丢包隐藏 (PLC)", func() string { return fmt.Sprintf("%d 帧", sample.Get().stats.FramesPLC) })
			})
		})
		settingsCard("引擎累计", func() {
			ui.Box().Style(s.Width(s.Fill), s.Columns(s.Repeat(3, s.Fr(1))), s.Gap(14)).Children(func() {
				metricTile("接收包", func() string { return fmt.Sprint(sample.Get().stats.PacketsReceived) })
				metricTile("迟到包", func() string { return fmt.Sprint(sample.Get().stats.PacketsLate) })
				metricTile("乱序包", func() string { return fmt.Sprint(sample.Get().stats.PacketsReordered) })
				metricTile("重复包", func() string { return fmt.Sprint(sample.Get().stats.PacketsDuplicate) })
				metricTile("无效包", func() string { return fmt.Sprint(sample.Get().stats.PacketsInvalid) })
				metricTile("采集丢帧", func() string { return fmt.Sprint(sample.Get().stats.CaptureDrops) })
				metricTile("播放欠载", func() string { return fmt.Sprint(sample.Get().stats.PlaybackUnderruns) })
				metricTile("采集流错误", func() string { return fmt.Sprint(sample.Get().stats.CaptureStreamErrors) })
				metricTile("播放流错误", func() string { return fmt.Sprint(sample.Get().stats.PlaybackStreamErrors) })
			})
		})
	})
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

func (w *Window) renderConnectionLogs() {
	history := ui.NewMemoFunc(func() []string { return w.snapshot.Get().ConnectLogs }, sameHistory[string])
	type entry struct {
		index int
		line  string
	}
	ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.Padding(0, 24, 24, 24)).Children(func() {
		ui.Show(func() bool { return len(history.Get()) > 0 }, func() {
			ui.List(func() []entry {
				logs := history.Get()
				out := make([]entry, len(logs))
				for i, line := range logs {
					out[i] = entry{i, line}
				}
				return out
			}, func(e entry) entry { return e }, func(e entry, _ ui.ListRow) {
				renderLogLine(e.line)
			}).FollowEnd().Style(s.Width(s.Fill), s.Grow(1), s.Radius(10), s.Background(colorElevatedBg))
		}, func() { ui.Text("暂无连接日志").Style(s.TextColor(s.Palette.TextMuted), s.FontSize(13)) })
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
