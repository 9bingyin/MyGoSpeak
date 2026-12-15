package desktop

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/live"
	"mygospeak/locales"
)

func TestRefreshSelectedWindowAudio(t *testing.T) {
	const id = "application:200:134408381239876543"
	var getMix func() (live.AudioMix, error)
	var calls atomic.Int32
	tester := ui.NewTester(func() {
		getMix = renderLiveAudio(stream.SourceWindow, func(context.Context) ([]live.AudioApp, error) {
			app := live.AudioApp{ID: id, PID: 200, Name: "Rex", Recommended: true}
			if calls.Add(1) > 1 {
				app.Name, app.Active = "rex.exe", true
			}
			return []live.AudioApp{app}, nil
		})
	}, 640, 420)
	defer tester.Close()
	waitForUI(t, tester.Frame, "silent window", func() bool { _, ok := tester.Find("Rex"); return ok })
	if err := tester.Click(locales.AppGain("Rex")); err != nil {
		t.Fatal(err)
	}
	before, err := getMix()
	if err != nil || !slices.Equal(before.IDs, []string{id}) || before.Gains[0] == 1 {
		t.Fatalf("expected selected window with adjusted gain, got %+v, err=%v", before, err)
	}
	if err := tester.Click(locales.Refresh()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, tester.Frame, "active window", func() bool { _, ok := tester.Find("rex.exe"); return ok })
	after, err := getMix()
	if err != nil || !slices.Equal(after.IDs, before.IDs) || !slices.Equal(after.Gains, before.Gains) {
		t.Fatalf("refresh changed mix: %+v => %+v, err=%v", before, after, err)
	}
}

func TestRefreshWindowAudioSelection(t *testing.T) {
	for _, tt := range []struct {
		name   string
		manual bool
		want   string
	}{
		{"select audio discovered on refresh", false, "window"},
		{"keep manual selection during refresh", true, "manual"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var getMix func() (live.AudioMix, error)
			var calls atomic.Int32
			ready := make(chan struct{})
			tester := ui.NewTester(func() {
				getMix = renderLiveAudio(stream.SourceWindow, func(ctx context.Context) ([]live.AudioApp, error) {
					apps := []live.AudioApp{{ID: "manual", Name: "Other audio"}}
					if calls.Add(1) == 1 {
						return apps, nil
					}
					select {
					case <-ready:
						return append(apps, live.AudioApp{ID: "window", Name: "Window audio", Recommended: true}), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
			}, 640, 420)
			defer tester.Close()
			refresh := locales.Refresh()
			waitForUI(t, tester.Frame, "audio refresh button", func() bool { _, ok := tester.Find(refresh); return ok })
			if mix, err := getMix(); err == nil || mix.Enabled() {
				t.Fatalf("unmatched window unexpectedly shares audio: %+v, err=%v", mix, err)
			}
			if err := tester.Click(refresh); err != nil {
				t.Fatal(err)
			}
			if tt.manual {
				if err := tester.Click("Other audio"); err != nil {
					t.Fatal(err)
				}
			}
			close(ready)
			waitForUI(t, tester.Frame, "refreshed audio list", func() bool { _, ok := tester.Find("Window audio"); return ok })
			if mix, err := getMix(); err != nil || !slices.Equal(mix.IDs, []string{tt.want}) {
				t.Fatalf("selected audio = %v, err=%v; want only %s", mix.IDs, err, tt.want)
			}
		})
	}
}
