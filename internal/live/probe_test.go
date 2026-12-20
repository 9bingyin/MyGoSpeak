package live

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"mygospeak/internal/liveengine"
)

func TestHardwareProbePreservesSoftwareFallback(t *testing.T) {
	var m Manager
	all, err := m.ProbeContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	software, err := m.ProbeContext(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("verified backends: %+v", all)
	hasSuffix := func(names, suffix []string) bool {
		return len(names) >= len(suffix) && slices.Equal(names[len(names)-len(suffix):], suffix)
	}
	for i, opts := range all {
		if !hasSuffix(opts.Encoders, software[i].Encoders) || !hasSuffix(opts.Decoders, software[i].Decoders) {
			t.Fatalf("%s lost software fallback: %+v, want suffix %+v", ReceiveCodecs[i], opts, software[i])
		}
	}
}

func TestHardwareProbeIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache probeCache
		var calls atomic.Int32
		release := make(chan struct{})
		run := func(ctx context.Context, group string, ready func()) (probeResp, error) {
			calls.Add(1)
			var resp probeResp
			switch group {
			case "":
				resp.Groups = []liveengine.HardwareGroup{{Name: "slow"}, {Name: "stuck", Encoders: []string{H264, HEVC}}, {Name: "unsupported"}, {Name: "fast"}}
				resp.Options[0].Encoders = []string{"libx264"}
			case "stuck":
				ready()
				<-ctx.Done()
				<-release
				resp.Options[0].Encoders = []string{"late"}
			case "unsupported":
				return probeResp{}, nil
			default:
				if group == "slow" {
					time.Sleep(time.Second)
				}
				resp.Options[0].Encoders = []string{group}
			}
			return resp, nil
		}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := cache.probe(ctx, false, run)
			result <- err
		}()
		synctest.Wait()
		if calls.Load() != 5 {
			t.Fatalf("groups did not start in parallel: %d calls", calls.Load())
		}
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter: %v", err)
		}
		base, err := cache.probe(t.Context(), true, run)
		if err != nil || !slices.Equal(base[0].Encoders, []string{"libx264"}) || time.Since(start) != 0 {
			t.Fatalf("software probe blocked or changed: %v, %v", base, err)
		}
		for i := range 2 {
			if i == 1 {
				close(release)
				synctest.Wait()
			}
			opts, err := cache.probe(t.Context(), false, run)
			if err != nil || !slices.Equal(opts[0].Encoders, []string{"slow", "fast", "libx264"}) {
				t.Fatalf("hardware priority or fallback lost: %v, %v", opts, err)
			}
			if opts[0].EncoderErr != nil || !errors.Is(opts[1].EncoderErr, context.DeadlineExceeded) {
				t.Fatalf("driver timeout attributed to the wrong codec: %+v", opts)
			}
		}
		if calls.Load() != 5 || time.Since(start) != 4*time.Second {
			t.Fatalf("expected one shared timeout: %d calls in %v", calls.Load(), time.Since(start))
		}
	})
}

func TestTruncatedProbeCrash(t *testing.T) {
	t.Setenv("MYGOSPEAK_TEST_PROBE_CRASH", "1")
	var m Manager
	call := m.probes.start("vaapi", m.runProbe)
	_, err := call.wait(t.Context())
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 23 {
		t.Fatalf("lost worker exit status: %v", err)
	}
	if m.probes.start("vaapi", m.runProbe) != call {
		t.Fatal("retried crashed driver after truncated IPC frame")
	}
}

func TestProbeReportsIndependentFailures(t *testing.T) {
	var cache probeCache
	crash := &exec.ExitError{}
	startErr := errors.New("worker unavailable")
	var attempts atomic.Int32
	run := func(_ context.Context, group string, ready func()) (probeResp, error) {
		switch group {
		case "":
			return probeResp{Groups: []liveengine.HardwareGroup{
				{Name: "nvenc", Encoders: []string{H264}},
				{Name: "vaapi", Encoders: []string{H264}, Decoders: []string{VP9}},
			}}, nil
		case "nvenc":
			attempts.Add(1)
			ready()
			return probeResp{}, fmt.Errorf("worker: %w", crash)
		default:
			return probeResp{}, startErr
		}
	}
	for range 2 {
		opts, err := cache.probe(t.Context(), false, run)
		for _, cause := range []error{crash, startErr} {
			if !errors.Is(err, cause) || !errors.Is(opts[0].EncoderErr, cause) {
				t.Fatal("missing probe failure")
			}
		}
		if opts[4].DecoderErr != startErr || attempts.Load() != 1 {
			t.Fatalf("unrelated failure or repeated crash: %+v, attempts=%d", opts[4], attempts.Load())
		}
	}
}

func TestProbeRetriesWorkerErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache probeCache
		var attempts atomic.Int32
		startErr := errors.New("could not start worker")
		run := func(ctx context.Context, group string, ready func()) (probeResp, error) {
			if group == "" {
				return probeResp{
					Groups:  []liveengine.HardwareGroup{{Name: "videotoolbox", Encoders: []string{H264}, Decoders: []string{H264}}},
					Options: CodecOptions{{Decoders: []string{"h264"}}},
				}, nil
			}
			switch attempts.Add(1) {
			case 1:
				return probeResp{}, startErr
			case 2:
				<-ctx.Done()
				ready() // A late ready message must not turn a startup timeout into a driver failure.
				return probeResp{}, ctx.Err()
			}
			ready()
			return probeResp{Options: CodecOptions{{Encoders: []string{"h264_videotoolbox"}}}}, nil
		}
		for i, want := range []error{startErr, context.DeadlineExceeded, nil} {
			opts, err := cache.probe(t.Context(), false, run)
			if err != nil || opts[0].EncoderErr != want || opts[0].DecoderErr != nil || opts[1].EncoderErr != nil {
				t.Fatalf("attempt %d: %+v, %v", i+1, opts, err)
			}
			if (len(opts[0].Encoders) > 0) != (want == nil) || !slices.Equal(opts[0].Decoders, []string{"h264"}) {
				t.Fatalf("attempt %d: %+v", i+1, opts[0])
			}
		}
	})
}
