package voice

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/audioengine"
)

func writeTestFrame(t testing.TB, buf *native.Buffer, samples []float32) {
	t.Helper()
	if _, err := binary.Encode(buf.Bytes(), binary.LittleEndian, samples); err != nil {
		t.Fatal(err)
	}
}

func makeTestSpeechFrame(frameIdx int, amp float32) []float32 {
	out := make([]float32, audioengine.FrameSamples)
	base := frameIdx * audioengine.FrameSamples
	for i := range out {
		t := float64(base+i) / audioengine.SampleRate
		out[i] = amp*float32(math.Sin(2*math.Pi*240*t)) +
			amp*0.4*float32(math.Sin(2*math.Pi*620*t))
	}
	return out
}

func makePulseFrame(amp float32) []float32 {
	out := make([]float32, audioengine.FrameSamples)
	for i := range out {
		win := 0.5 * (1 - math.Cos(2*math.Pi*float64(i)/float64(len(out)-1)))
		t := float64(i) / audioengine.SampleRate
		out[i] = amp * float32(win*math.Sin(2*math.Pi*1000*t))
	}
	return out
}

func formatLatencyStats(name string, durs []time.Duration) string {
	sorted := slices.Clone(durs)
	slices.Sort(sorted)
	n := len(sorted)
	if n == 0 {
		return fmt.Sprintf("%-44s (no samples)", name)
	}
	p50 := sorted[n*50/100]
	p95 := sorted[n*95/100]
	p99 := sorted[min(n*99/100, n-1)]
	maxD := sorted[n-1]
	return fmt.Sprintf(
		"%-44s p50=%7.2fms  p95=%7.2fms  p99=%7.2fms  max=%7.2fms",
		name,
		float64(p50)/float64(time.Millisecond),
		float64(p95)/float64(time.Millisecond),
		float64(p99)/float64(time.Millisecond),
		float64(maxD)/float64(time.Millisecond),
	)
}

func BenchmarkWriteSpeakerPCMEnqueue(b *testing.B) {
	engine, err := audioengine.NewEngine()
	if err != nil {
		b.Skipf("native audioengine unavailable: %v", err)
	}
	defer func() { _ = engine.Close() }()
	shared := native.NewBuffer(audioengine.FrameBytes)
	writeTestFrame(b, shared, makeTestSpeechFrame(0, 0.25))

	for _, tc := range []struct {
		name     string
		leveling bool
	}{
		{name: "Raw", leveling: false},
		{name: "WithLeveling", leveling: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if err := engine.SetAutoLeveling(tc.leveling); err != nil {
				b.Fatalf("SetAutoLeveling: %v", err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := engine.WriteSpeakerPCM(1, shared, audioengine.FrameBytes); err != nil {
					b.Fatalf("WriteSpeakerPCM: %v", err)
				}
			}
		})
	}
}

func BenchmarkWriteSpeakerOpus(b *testing.B) {
	engine, err := audioengine.NewEngine()
	if err != nil {
		b.Skipf("native audioengine unavailable: %v", err)
	}
	defer func() { _ = engine.Close() }()
	shared := native.NewBuffer(audioengine.MaxRecvOpusBytes)
	n := copy(shared.Bytes(), []byte{0xf8, 0xff, 0xfe})
	gain := audioengine.SpeakerGain{Volume: 1.0, LevelKey: 42}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := engine.WriteSpeakerOpus(1, uint16(i), int64(i)*20_000, gain, shared, n); err != nil {
			b.Fatalf("WriteSpeakerOpus: %v", err)
		}
	}
}

// TestSoftwarePipelineLatencyReport measures Go->Rust asynchronous PCM enqueue
// latency both idle and under background Go GC allocation pressure.
func TestSoftwarePipelineLatencyReport(t *testing.T) {
	if os.Getenv("VOICE_LATENCY_REPORT") != "1" {
		t.Skip("set VOICE_LATENCY_REPORT=1 to run latency report")
	}

	engine, err := audioengine.NewEngine()
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = engine.Close() }()

	shared := native.NewBuffer(audioengine.FrameBytes)

	runPass := func(label string, leveling bool, gcPressure bool) {
		if err := engine.SetAutoLeveling(leveling); err != nil {
			t.Fatalf("SetAutoLeveling: %v", err)
		}

		var stopGC atomic.Bool
		gcDone := make(chan struct{})
		if gcPressure {
			go func() {
				defer close(gcDone)
				ring := make([][]byte, 64)
				for idx := 0; !stopGC.Load(); idx++ {
					ring[idx%len(ring)] = make([]byte, 256*1024)
					if idx%32 == 0 {
						runtime.GC()
					}
				}
			}()
			defer func() {
				stopGC.Store(true)
				<-gcDone
			}()
		}

		const warmup = 25
		const frames = 400
		durs := make([]time.Duration, 0, frames)

		for i := range warmup + frames {
			writeTestFrame(t, shared, makeTestSpeechFrame(i, 0.25))
			t0 := time.Now()
			if err := engine.WriteSpeakerPCM(1, shared, audioengine.FrameBytes); err != nil {
				t.Fatalf("WriteSpeakerPCM: %v", err)
			}
			dt := time.Since(t0)
			if i >= warmup {
				durs = append(durs, dt)
			}
		}

		t.Log(formatLatencyStats(label, durs))
	}

	runPass("Idle Heap | PCM enqueue (raw)", false, false)
	runPass("Idle Heap | PCM enqueue (leveling enabled)", true, false)
	runPass("GC Stress | PCM enqueue (leveling enabled)", true, true)
}

// TestHardwareLoopbackLatencyReport measures real wall-clock OS audio I/O loopback latency
// using the host's PulseAudio/PipeWire monitor input device.
func TestHardwareLoopbackLatencyReport(t *testing.T) {
	if os.Getenv("VOICE_HW_LATENCY") != "1" {
		t.Skip("set VOICE_HW_LATENCY=1 to run real audio I/O loopback latency test")
	}

	engine, err := audioengine.NewEngine()
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = engine.Close() }()

	if err := engine.SetDiagnostics(true); err != nil {
		t.Fatal(err)
	}
	inputs, err := engine.InputDevices()
	if err != nil {
		t.Fatalf("InputDevices: %v", err)
	}
	outputs, err := engine.OutputDevices()
	if err != nil {
		t.Fatalf("OutputDevices: %v", err)
	}

	var monitorID, monitorName string
	for _, dev := range inputs {
		if strings.Contains(strings.ToLower(dev.ID), ".monitor") || strings.Contains(strings.ToLower(dev.Name), "monitor") {
			monitorID = dev.ID
			monitorName = dev.Name
			break
		}
	}
	if monitorID == "" {
		t.Skip("no PulseAudio/PipeWire .monitor loopback input device found")
	}

	var outputID, outputName string
	for _, dev := range outputs {
		if dev.IsDefault {
			outputID = dev.ID
			outputName = dev.Name
			break
		}
	}
	t.Logf("Output device:  %s (%s)", outputName, outputID)
	t.Logf("Monitor device: %s (%s)", monitorName, monitorID)

	if err := engine.StartPlayback(outputID); err != nil {
		t.Fatalf("StartPlayback: %v", err)
	}
	defer func() { _ = engine.StopPlayback() }()

	if err := engine.StartCapture(monitorID); err != nil {
		t.Fatalf("StartCapture(monitor): %v", err)
	}
	defer func() { _ = engine.StopCapture() }()

	_ = engine.SetInputMuted(false)
	_ = engine.SetOutputMuted(false)

	measurePCM := func(name string, denoise audioengine.NoiseMode, leveling bool) {
		_ = engine.SetEchoCancellation(false)
		_ = engine.SetNoiseSuppression(denoise)
		_ = engine.SetAutoLeveling(leveling)

		playBuf := native.NewBuffer(audioengine.FrameBytes)
		capBuf := native.NewBuffer(audioengine.FrameBytes)
		pcm := make([]float32, audioengine.FrameSamples)
		writeTestFrame(t, playBuf, makePulseFrame(0.25))

		drain := func(timeout time.Duration) {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			for {
				if _, err := readCapture(ctx, engine.PollCapturePCM, capBuf); err != nil {
					return
				}
			}
		}
		drain(200 * time.Millisecond)

		const trials = 5
		results := make([]time.Duration, 0, trials)

		for trial := range trials {
			time.Sleep(180 * time.Millisecond)
			drain(60 * time.Millisecond)

			tStart := time.Now()
			if err := engine.WriteSpeakerPCM(99, playBuf, audioengine.FrameBytes); err != nil {
				t.Fatalf("WriteSpeakerPCM: %v", err)
			}

			waitCtx, waitCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
			detected := false
			for {
				nBytes, err := readCapture(waitCtx, engine.PollCapturePCM, capBuf)
				if err != nil {
					break
				}
				if nBytes < audioengine.FrameBytes {
					continue
				}
				if _, err := binary.Decode(capBuf.Bytes(), binary.LittleEndian, pcm); err != nil {
					t.Fatal(err)
				}
				var peak float32
				for _, s := range pcm {
					if a := float32(math.Abs(float64(s))); a > peak {
						peak = a
					}
				}
				if peak > 0.002 {
					results = append(results, time.Since(tStart))
					detected = true
					break
				}
			}
			waitCancel()
			if !detected {
				t.Logf("  [%s] trial %d: pulse not detected", name, trial+1)
			}
		}

		if len(results) == 0 {
			t.Fatalf("[%s] no loopback pulses detected across %d trials", name, trials)
		}
		t.Log(formatLatencyStats(name, results))
	}

	measureOpusLoopback := func(name string) {
		poll := func(buf *native.Buffer) (int, error) { return engine.PollCaptureOpus(buf, audioengine.MicVAD) }
		_ = engine.SetEchoCancellation(false)
		_ = engine.SetNoiseSuppression(audioengine.NoiseRNNoise)
		_ = engine.SetAutoLeveling(true)

		playBuf := native.NewBuffer(audioengine.FrameBytes)
		opusBuf := native.NewBuffer(maxOpusFrameBytes)
		writeTestFrame(t, playBuf, makeTestSpeechFrame(0, 0.3))

		const trials = 5
		results := make([]time.Duration, 0, trials)
		for trial := range trials {
			// Wait until any previous trial's hangover tail finishes (nBytes == 0 or quiet).
			drainCtx, drainCancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
			for {
				n, err := readCapture(drainCtx, poll, opusBuf)
				if err != nil || n == 0 {
					break
				}
			}
			drainCancel()

			tStart := time.Now()
			// Feed two 20ms speech-like frames so RNNoise neural VAD activates cleanly.
			for range 2 {
				if err := engine.WriteSpeakerPCM(99, playBuf, audioengine.FrameBytes); err != nil {
					t.Fatalf("WriteSpeakerPCM: %v", err)
				}
			}

			waitCtx, waitCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
			detected := false
			for {
				nBytes, err := readCapture(waitCtx, poll, opusBuf)
				if err != nil {
					break
				}
				if nBytes > 0 {
					results = append(results, time.Since(tStart))
					detected = true
					break
				}
			}
			waitCancel()
			if !detected {
				t.Logf("  [%s] trial %d: opus voice frame not triggered", name, trial+1)
			}
		}
		if len(results) == 0 {
			t.Fatalf("[%s] no opus voice frames detected across %d trials", name, trials)
		}
		t.Log(formatLatencyStats(name, results))
	}

	measurePCM("HW Loopback: Raw OS I/O (10ms + ringbuf)", audioengine.NoiseOff, false)
	measurePCM("HW Loopback: + RNNoise + Leveling", audioengine.NoiseRNNoise, true)
	measureOpusLoopback("HW Loopback: Full Rust (RNNoise+VAD+libopus)")

	if stats, err := engine.Stats(); err == nil {
		t.Logf("Engine stats: %+v", stats)
	}
}
