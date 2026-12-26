package desktop

import (
	"context"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/live"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

func TestChangeStreamKeepsSession(t *testing.T) {
	snap := teamspeak.ServerSnapshot{StreamP2P: true, Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7}
	w, tt, flush := newTestHarness(t, newFakeSessionService(snap), nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := &live.Config{Settings: live.Settings{Limit: 4, Codec: live.AV1}.Normalized(), Source: live.Source{Kind: stream.SourceScreen, Name: "Screen A"}, Private: true}
	session := w.live.newSession(cancel, cfg)
	session.ready.Set(true)
	session.change = func(live.Config) error { return nil }
	w.live.current.Set(session)
	flush()
	for _, label := range []string{locales.StreamSettings(), locales.ChangeStream(), "720p · 30 fps", locales.Apply()} {
		if err := tt.Click(label); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
	}
	waitForUI(t, flush, "updated capture", func() bool { return session.config.Peek() != cfg })
	got := session.config.Peek()
	if ctx.Err() != nil || w.live.current.Peek() != session || got.Height != 720 || got.Source.Name != cfg.Source.Name || got.Codec != cfg.Codec || got.Limit != 4 || !got.Private || got.Audio.Enabled() {
		t.Fatalf("unexpected broadcast after edit: %+v", got)
	}
}

func TestSourcePickerClearsOnBlankClick(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the Wayland system picker card")
	}
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	p := newSourcePicker(false, live.Settings{}.Normalized())
	cfg := &live.Config{Source: live.Source{Kind: stream.SourceWindow, Name: "Window"}}
	p.editing = &liveSession{config: ui.NewSignal(cfg)}
	p.selected.Set(&cfg.Source)
	w.live.picker.Set(p)
	waitForUI(t, flush, "source card", func() bool { _, ok := tt.Find(locales.SystemPicker()); return ok })
	card, _ := tt.Find(locales.SystemPicker())
	tt.ClickAt(ui.Point{X: card.Center().X + card.W, Y: card.Center().Y})
	if p.selected.Peek() != nil || !tt.HasExactText(locales.PreviewHint()) {
		t.Fatal("clicking the empty grid cell kept the source preview")
	}
}

func TestChangeStreamPreservesAudioMix(t *testing.T) {
	initial := live.AudioMix{IDs: []string{"selected"}, Gains: []float64{linearGain(-7)}, Volume: linearGain(-3)}
	var getMix func() (live.AudioMix, error)
	tt := ui.NewTester(func() {
		draft := newAudioDraft(stream.SourceScreen, &initial)
		getMix = draft.mix
		draft.render(func(context.Context) ([]live.AudioApp, error) {
			return []live.AudioApp{{ID: "other", Name: "Other", Recommended: true}, {ID: "selected", Name: "Selected"}}, nil
		})
	}, 640, 420)
	defer tt.Close()
	waitForUI(t, tt.Frame, "audio settings", func() bool { _, ok := tt.Find("Selected"); return ok })
	got, err := getMix()
	if err != nil || got.System || got.Dynamic || got.Volume != initial.Volume || !slices.Equal(got.IDs, initial.IDs) || !slices.Equal(got.Gains, initial.Gains) {
		t.Fatalf("changed audio mix: %+v, %v", got, err)
	}
}

func TestStreamDraftSurvivesSourceChange(t *testing.T) {
	p := newSourcePicker(false, live.Settings{}.Normalized())
	p.editing = &liveSession{config: ui.NewSignal(&live.Config{Settings: p.settings})}
	p.selected.Set(&live.Source{Name: "First", Kind: stream.SourceWindow})
	p.configure.Set(true)
	w := new(Window)
	tt := ui.NewTester(func() {
		ui.Show(p.configure, func() { w.renderBroadcastSettings(p) })
	}, 680, 700)
	defer tt.Close()
	for _, label := range []string{"720p · 30 fps", locales.ChangeSource()} {
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	p.selected.Set(&live.Source{Name: "Second", Kind: stream.SourceScreen})
	p.configure.Set(true)
	tt.Frame()
	if !tt.Checked("720p · 30 fps") || tt.Checked(locales.ShareAppAudio()) || !tt.HasExactText("Second") {
		t.Fatal("source change reset the draft")
	}
}

func TestDynamicAudioKeepsMissingAppGain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses system loopback")
	}
	initial := live.AudioMix{Dynamic: true, Volume: 1, IDs: []string{"z", "a"}, Gains: []float64{0, linearGain(-4)}}
	var draft *audioDraft
	tt := ui.NewTester(func() {
		draft = newAudioDraft(stream.SourceScreen, &initial)
		draft.render(func(context.Context) ([]live.AudioApp, error) {
			return []live.AudioApp{{ID: "a", Name: "Visible"}}, nil
		})
	}, 640, 420)
	defer tt.Close()
	waitForUI(t, tt.Frame, "updated applications", func() bool { return tt.HasExactText("Visible") })
	mix, err := draft.mix()
	if err != nil || !slices.Equal(mix.IDs, []string{"a", "z"}) || !slices.Equal(mix.Gains, []float64{linearGain(-4), 0}) || !mix.Equal(initial) {
		t.Fatalf("changed mix after enumeration: %+v %v", mix, err)
	}
}

func TestRefreshSelectedWindowAudio(t *testing.T) {
	const id = "application:200:134408381239876543"
	var getMix func() (live.AudioMix, error)
	var calls atomic.Int32
	tester := ui.NewTester(func() {
		draft := newAudioDraft(stream.SourceWindow, nil)
		getMix = draft.mix
		draft.render(func(context.Context) ([]live.AudioApp, error) {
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
				draft := newAudioDraft(stream.SourceWindow, nil)
				getMix = draft.mix
				draft.render(func(ctx context.Context) ([]live.AudioApp, error) {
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
