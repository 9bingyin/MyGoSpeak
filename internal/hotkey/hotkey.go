// Package hotkey delivers push-to-talk transitions without routing keystrokes through the UI.
package hotkey

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
)

const (
	ModCtrl uint8 = 1 << iota
	ModAlt
	ModShift
	ModSuper
)

var (
	ErrPermission    = errors.New("input monitoring permission required")
	ErrUnsupported   = errors.New("desktop does not support global shortcuts")
	ErrCanceled      = errors.New("shortcut setup canceled")
	ErrSessionClosed = errors.New("global shortcut session closed")
	ErrUnbound       = errors.New("no shortcut assigned")
)

func Wayland() bool {
	return runtime.GOOS == "linux" && (os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland")
}

type Key struct {
	Code uint32
	Name string
	Mod  uint8
}

type Binding struct {
	Code  uint32
	Mods  uint8
	Label string
}

type Listener struct {
	Binding     Binding
	Record      func(Binding)
	Description string
	Configure   <-chan struct{}
	Ready       func(label string, configurable bool)
	Press       func()
	Release     func()
	Reset       func()
}

// Run blocks until the listener stops. Reset never applies the release delay.
func (l *Listener) Run(ctx context.Context) error {
	defer l.Reset()
	return l.run(ctx)
}

func (l *Listener) physical(ctx context.Context, start func(context.Context, func(Key, bool), func()) error) error {
	m := matcher{listener: l}
	return start(ctx, m.input, func() { l.Ready(l.Binding.Label, false) })
}

type matcher struct {
	listener               *Listener
	modifiers              map[uint32]uint8
	pending                Binding
	held, active, recorded bool
}

func (m *matcher) input(k Key, down bool) {
	l := m.listener
	if k.Code == 0 {
		*m = matcher{listener: l}
		l.Reset()
		return
	}
	if k.Mod != 0 {
		if down {
			if m.modifiers == nil {
				m.modifiers = make(map[uint32]uint8)
			}
			if m.modifiers[k.Code] != 0 {
				return
			}
			m.modifiers[k.Code] = k.Mod
		} else {
			delete(m.modifiers, k.Code)
		}
	}
	var mods uint8
	for _, mod := range m.modifiers {
		mods |= mod
	}
	if l.Record != nil {
		if m.recorded {
			return
		}
		if down && (m.pending.Code == 0 || m.modifiers[m.pending.Code] != 0) {
			m.pending = binding(k, mods&^k.Mod)
		}
		if !down && k.Code == m.pending.Code {
			m.recorded = true
			l.Record(m.pending)
		}
		return
	}
	b := l.Binding
	if k.Code == b.Code && m.held != down {
		m.held = down
		if down && mods&b.Mods == b.Mods {
			m.active = true
			l.Press()
		}
	}
	if m.active && (!m.held || mods&b.Mods != b.Mods) {
		m.active = false
		l.Release()
	}
}

func binding(k Key, mods uint8) Binding {
	var label strings.Builder
	for i, name := range [...]string{"Ctrl", "Alt", "Shift", "Super"} {
		if mods&(1<<i) != 0 {
			label.WriteString(name + "+")
		}
	}
	label.WriteString(k.Name)
	return Binding{Code: k.Code, Mods: mods, Label: label.String()}
}
