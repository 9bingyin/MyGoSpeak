package desktop

import (
	"context"
	"errors"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/errutil"
	"mygospeak/internal/hotkey"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

type pttStatus struct {
	label     string
	configure chan struct{}
	err       error
}

type pttState struct {
	mode      *ui.Signal[string]
	binding   *ui.Signal[hotkey.Binding]
	delay     *ui.Signal[float64]
	recording *ui.Signal[bool]
	retry     *ui.Signal[int]
	status    *ui.Signal[pttStatus]
	cancel    func()
	done      chan struct{}
}

func newPTTState() pttState {
	defaults := storage.DefaultConfig().Transmission
	return pttState{
		mode:      ui.NewSignal(defaults.Mode),
		binding:   ui.NewSignal(hotkey.Binding{}),
		delay:     ui.NewSignal(float64(defaults.ReleaseMS)),
		recording: ui.NewSignal(false),
		retry:     ui.NewSignal(0),
		status:    ui.NewSignalFunc(pttStatus{}, nil),
	}
}

func (p *pttState) load(cfg storage.TransmissionConfig) {
	p.mode.Set(cfg.Mode)
	p.delay.Set(float64(cfg.ReleaseMS))
	if cfg.Platform == runtime.GOOS {
		p.binding.Set(hotkey.Binding{Code: cfg.KeyCode, Mods: cfg.Modifiers, Label: cfg.KeyName})
	}
}

func (p *pttState) config() storage.TransmissionConfig {
	v := storage.TransmissionConfig{Mode: p.mode.Get(), ReleaseMS: int(p.delay.Get())}
	if key := p.binding.Get(); key.Code != 0 {
		v.Platform, v.KeyCode, v.Modifiers, v.KeyName = runtime.GOOS, key.Code, key.Mods, key.Label
	}
	return v
}

func (p *pttState) stop() {
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
}

func (w *Window) watchPTT() {
	p := &w.ptt
	var tail atomic.Int64
	ui.Watch(p.delay.Get, func(ms, _ float64) { tail.Store(int64(ms) * int64(time.Millisecond)) })
	type intent struct {
		mode           string
		key            hotkey.Binding
		record, listen bool
		retry          int
	}
	portal := hotkey.Wayland()
	ui.Watch(func() intent {
		v := intent{mode: p.mode.Get(), retry: p.retry.Get()}
		if v.mode == storage.TransmitPTT {
			v.key, v.record = p.binding.Get(), p.recording.Get()
			v.listen = portal || v.record || (v.key.Code != 0 && w.snapshot.Get().Status == ts.StatusConnected)
		}
		return v
	}, func(v, _ intent) {
		p.status.Set(pttStatus{})
		svc := w.audio.service
		if svc == nil {
			return
		}
		svc.SetTransmission(v.mode)
		if !v.listen {
			return
		}
		w.startPTT(svc, v.key, v.record, &tail)
	})
}

func (w *Window) startPTT(svc AudioService, key hotkey.Binding, record bool, tail *atomic.Int64) {
	p := &w.ptt
	ctx, cancel := context.WithCancel(w.ctx)
	var mu sync.Mutex
	// Key releases must stop audio even while the UI thread is busy.
	set := func(down bool, delay time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() == nil {
			svc.SetPTT(down, delay)
		}
	}
	p.cancel = func() {
		mu.Lock()
		defer mu.Unlock()
		cancel()
		svc.SetPTT(false, 0)
	}
	ui.OnCleanup(p.stop)
	post := func(fn func()) {
		w.dispatch(func() {
			if ctx.Err() == nil {
				fn()
			}
		})
	}
	configure := make(chan struct{}, 1)
	listener := hotkey.Listener{
		Binding:     key,
		Configure:   configure,
		Description: locales.Ptt(),
		Press:       func() { set(true, 0) },
		Release:     func() { set(false, time.Duration(tail.Load())) },
		Reset:       func() { set(false, 0) },
		Ready: func(label string, configurable bool) {
			status := pttStatus{label: label}
			if configurable {
				status.configure = configure
			}
			post(func() { p.status.Set(status) })
		},
	}
	if record {
		listener.Record = func(key hotkey.Binding) {
			post(func() {
				if p.recording.Peek() && w.mounted != nil && w.mounted.WindowActive().Peek() {
					p.binding.Set(key)
				}
				p.recording.Set(false)
			})
		}
	}
	// Raw Input registration is process-wide. Finish removing the old
	// listener before installing another, without blocking the UI.
	previous, done := p.done, make(chan struct{})
	p.done = done
	go func() {
		defer close(done)
		if previous != nil {
			<-previous
		}
		if ctx.Err() != nil {
			return
		}
		err := listener.Run(ctx)
		if ctx.Err() != nil {
			if err := errutil.Without(err, context.Canceled); err != nil {
				log.Printf("stop push to talk: %v", err)
			}
			return
		}
		if err != nil {
			post(func() {
				p.status.Set(pttStatus{err: err})
				if cause := errutil.Without(err, hotkey.ErrUnsupported, hotkey.ErrCanceled, hotkey.ErrUnbound); cause != nil {
					w.showToast(ui.Toast{Title: errorText(cause), Type: "error"})
				}
			})
		}
	}()
}

func transmitLabel(mode string) string {
	switch mode {
	case storage.TransmitPTT:
		return locales.Ptt()
	case storage.TransmitContinuous:
		return locales.PttContinuous()
	case storage.TransmitVAD:
		return locales.PttVAD()
	default:
		return locales.PttPaused()
	}
}

func (w *Window) renderTransmission() {
	p := &w.ptt
	active := ui.Current().WindowActive()
	ui.Watch(active.Get, func(focused, _ bool) {
		if !focused {
			p.recording.Set(false)
		}
	})
	ui.OnCleanup(func() { p.recording.Set(false) })
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
		ui.Text(locales.PttMode()).Style(s.Grow(1), s.FontSize(14), s.FontWeight(s.Medium))
		ui.SelectNamed(p.mode, []string{storage.TransmitVAD, storage.TransmitPTT, storage.TransmitContinuous}, transmitLabel).
			Label(locales.PttMode()).OnChange(func() { p.recording.Set(false) }).Style(s.Width(240))
	})
	ui.Show(func() bool { return p.mode.Get() == storage.TransmitPTT }, func() {
		ui.Dynamic(p.renderBinding)
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			ui.Text(locales.PttDelay()).Style(s.FontSize(13))
			ui.StepSlider(p.delay, 0, 1000, 25).Label(locales.PttDelay()).Style(s.Grow(1), s.MinWidth(0))
			ui.Textf("%.0f ms", p.delay).Style(s.FontFeatures("tnum"), s.FontSize(13))
		})
	})
}

func (p *pttState) renderBinding() {
	status := p.status.Get()
	unsupported := errors.Is(status.err, hotkey.ErrUnsupported)
	key, recording := p.binding.Get(), p.recording.Get()
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
			ui.Text(locales.PttBinding()).Style(s.FontSize(14), s.FontWeight(s.Medium))
			if unsupported {
				ui.Text(locales.PttUnavailable()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			}
		})
		if unsupported {
			return
		}
		if hotkey.Wayland() {
			if status.label != "" {
				ui.Text(status.label)
			} else if status.err == nil {
				ui.Text(locales.PttUnbound())
			}
			if status.configure != nil {
				ui.Button(locales.PttSystem()).OnClick(func() {
					select {
					case status.configure <- struct{}{}:
					default:
					}
				})
			}
		} else if recording {
			if status.err == nil {
				ui.Text(locales.PttRecord())
			}
			ui.Button(locales.Cancel()).OnClick(func() { p.recording.Set(false) })
		} else {
			label := key.Label
			if label == "" {
				label = locales.PttAssign()
			}
			ui.Button(label).Label(locales.PttAssign()).OnClick(func() { p.recording.Set(true) })
			if key.Code != 0 {
				ui.Button(locales.Clear()).OnClick(func() { p.binding.Set(hotkey.Binding{}) })
			}
		}
		if status.err != nil {
			ui.Button(locales.Retry()).Tooltip(errorText(status.err)).OnClick(func() { p.retry.Set(p.retry.Peek() + 1) })
		}
	})
}
