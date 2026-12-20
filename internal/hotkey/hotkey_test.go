package hotkey

import (
	"slices"
	"testing"
)

func TestRecordAndHold(t *testing.T) {
	ctrl := Key{1, "Left Ctrl", ModCtrl}
	side := Key{2, "Mouse4", 0}
	other := Key{3, "W", 0}
	var keys []Binding
	record := matcher{listener: &Listener{Record: func(key Binding) { keys = append(keys, key) }}}
	record.input(ctrl, true)
	record.input(side, true)
	record.input(ctrl, false)
	record.input(side, false)
	record.input(other, true)
	record.input(other, false)
	if !slices.Equal(keys, []Binding{{side.Code, ModCtrl, "Ctrl+Mouse4"}}) {
		t.Fatalf("recorded %v", keys)
	}
	var events []string
	m := matcher{listener: &Listener{
		Binding: keys[0],
		Press:   func() { events = append(events, "down") },
		Release: func() { events = append(events, "up") },
		Reset:   func() { events = append(events, "reset") },
	}}
	m.input(side, true)
	m.input(side, false)
	m.input(ctrl, true)
	m.input(side, true)
	m.input(side, true)
	m.input(other, true)
	m.input(other, false)
	if !slices.Equal(events, []string{"down"}) {
		t.Fatal(events)
	}
	m.input(ctrl, false)
	if !slices.Equal(events, []string{"down", "up"}) {
		t.Fatalf("release Ctrl while holding Mouse4: %v", events)
	}
	m.input(ctrl, true)
	m.input(side, false)
	m.input(side, true)
	m.input(Key{}, false)
	m.input(side, false)
	if !slices.Equal(events, []string{"down", "up", "down", "reset"}) {
		t.Fatal(events)
	}
}

func TestRecordModifierAlone(t *testing.T) {
	shift := Key{1, "Right Shift", ModShift}
	var got Binding
	m := matcher{listener: &Listener{Record: func(key Binding) { got = key }}}
	m.input(shift, true)
	m.input(shift, false)
	if got != (Binding{shift.Code, 0, shift.Name}) {
		t.Fatal(got)
	}
}
