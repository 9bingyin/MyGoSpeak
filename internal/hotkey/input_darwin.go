package hotkey

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/ebitengine/purego"

	"mygospeak/internal/errutil"
)

const (
	keyDown      = 10
	keyUp        = 11
	flagsChanged = 12
	otherDown    = 25
	otherUp      = 26
	tapTimeout   = 0xfffffffe
	tapUserInput = 0xffffffff
)

var (
	preflightAccess func() bool
	requestAccess   func() bool
	createTap       func(uint32, uint32, uint32, uint64, uintptr, uintptr) uintptr
	enableTap       func(uintptr, bool)
	tapEnabled      func(uintptr) bool
	eventField      func(uintptr, uint32) int64
	eventFlags      func(uintptr) uint64
	currentLoop     func() uintptr
	createMode      func(uintptr, string, uint32) uintptr
	createSource    func(uintptr, uintptr, int64) uintptr
	addSource       func(uintptr, uintptr, uintptr)
	removeSource    func(uintptr, uintptr, uintptr)
	runInMode       func(uintptr, float64, bool) int32
	stopLoop        func(uintptr)
	invalidate      func(uintptr)
	release         func(uintptr)

	tapHandlers sync.Map // CFRunLoopRef -> func(uint32, uintptr)
)

// purego callbacks cannot be freed. Share one trampoline across all listeners.
var tapCallback = sync.OnceValues(func() (uintptr, error) {
	const flags = purego.RTLD_NOW | purego.RTLD_LOCAL
	cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", flags)
	if err != nil {
		return 0, err
	}
	cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", flags)
	if err != nil {
		return 0, errutil.Join(err, purego.Dlclose(cg))
	}
	for name, fn := range map[string]any{
		"CGPreflightListenEventAccess":  &preflightAccess,
		"CGRequestListenEventAccess":    &requestAccess,
		"CGEventTapCreate":              &createTap,
		"CGEventTapEnable":              &enableTap,
		"CGEventTapIsEnabled":           &tapEnabled,
		"CGEventGetIntegerValueField":   &eventField,
		"CGEventGetFlags":               &eventFlags,
		"CFRunLoopGetCurrent":           &currentLoop,
		"CFStringCreateWithCString":     &createMode,
		"CFMachPortCreateRunLoopSource": &createSource,
		"CFRunLoopAddSource":            &addSource,
		"CFRunLoopRemoveSource":         &removeSource,
		"CFRunLoopRunInMode":            &runInMode,
		"CFRunLoopStop":                 &stopLoop,
		"CFMachPortInvalidate":          &invalidate,
		"CFRelease":                     &release,
	} {
		lib := cg
		if strings.HasPrefix(name, "CF") {
			lib = cf
		}
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return 0, errutil.Join(err, purego.Dlclose(cf), purego.Dlclose(cg))
		}
		purego.RegisterFunc(fn, sym)
	}
	return purego.NewCallback(func(_ uintptr, kind uint32, event, loop uintptr) uintptr {
		if handler, ok := tapHandlers.Load(loop); ok {
			handler.(func(uint32, uintptr))(kind, event)
		}
		return event
	}), nil
})

func tapError(reason string) error {
	if !preflightAccess() {
		return ErrPermission
	}
	return errors.New(reason)
}

func (l *Listener) listen(ctx context.Context, emit func(Key, bool), ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	callback, err := tapCallback()
	if err != nil {
		return err
	}
	allowed := preflightAccess() || requestAccess()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !allowed {
		return ErrPermission
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	loop := currentLoop()
	const session, head, listenOnly = 1, 0, 1
	const mask = 1<<keyDown | 1<<keyUp | 1<<flagsChanged | 1<<otherDown | 1<<otherUp
	tap := createTap(session, head, listenOnly, mask, callback, loop)
	if tap == 0 {
		return tapError("CGEventTapCreate returned nil")
	}
	defer release(tap)
	defer invalidate(tap)
	source := createSource(0, tap, 0)
	if source == 0 {
		return errors.New("CFMachPortCreateRunLoopSource returned nil")
	}
	defer release(source)
	mode := createMode(0, "MyGoSpeakPTT", 0) // kCFStringEncodingMacRoman
	if mode == 0 {
		return errors.New("CFStringCreateWithCString returned nil")
	}
	defer release(mode)

	var held bool
	tapHandlers.Store(loop, func(kind uint32, event uintptr) {
		if ctx.Err() != nil {
			return
		}
		if kind == tapTimeout || kind == tapUserInput {
			held = false
			emit(Key{}, false)
			enableTap(tap, true)
			return
		}
		if key, down := darwinKey(kind, event); key.Code != 0 {
			if key.Code == l.Binding.Code {
				held = down
			}
			emit(key, down)
		}
	})
	defer tapHandlers.Delete(loop)
	addSource(loop, source, mode)
	// Removing the only source also covers cancellation just before RunInMode:
	// CFRunLoopStop alone has no effect until the loop is running.
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		removeSource(loop, source, mode)
		stopLoop(loop)
		close(stopped)
	})
	defer func() {
		if stop() {
			removeSource(loop, source, mode)
		} else {
			<-stopped
		}
	}()
	enableTap(tap, true)
	defer enableTap(tap, false)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !tapEnabled(tap) {
		return tapError("CGEventTap is disabled")
	}
	ready()
	for {
		// Check for a disabled tap promptly while transmitting, not while idle.
		timeout := 3600.0
		if held {
			timeout = 0.05
		}
		const runFinished = 1
		result := runInMode(mode, timeout, true)
		if err := ctx.Err(); err != nil {
			return err
		}
		if result == runFinished {
			return tapError("CFRunLoop finished unexpectedly")
		}
		if !tapEnabled(tap) {
			return tapError("CGEventTap is disabled")
		}
	}
}

// NX device flags distinguish the two sides even when both are held.
var darwinModifiers = map[uint32]struct {
	name string
	mod  uint8
	flag uint64
}{
	54: {"Right Super", ModSuper, 0x10},
	55: {"Left Super", ModSuper, 0x08},
	56: {"Left Shift", ModShift, 0x02},
	// Only stateless Caps Lock flags reflect a physical hold, not the lock LED.
	57: {"Caps Lock", 0, 0x80 | 0x01000000},
	58: {"Left Alt", ModAlt, 0x20},
	59: {"Left Ctrl", ModCtrl, 0x01},
	60: {"Right Shift", ModShift, 0x04},
	61: {"Right Alt", ModAlt, 0x40},
	62: {"Right Ctrl", ModCtrl, 0x2000},
	63: {"Fn", 0, 1 << 23},
}

var darwinNames = [...]string{
	0: "A", "S", "D", "F", "H", "G", "Z", "X", "C", "V", "ISO Section", "B", "Q", "W", "E", "R",
	16: "Y", "T", "1", "2", "3", "4", "6", "5", "=", "9", "7", "-", "8", "0", "]", "O",
	32: "U", "[", "I", "P", "Enter", "L", "J", "'", "K", ";", "\\", ",", "/", "N", "M", ".",
	48: "Tab", "Space", "`", "Backspace", 53: "Escape", 57: "Caps Lock",
	64: "F17", "Num .", 67: "Num *", 69: "Num +", 71: "Num Clear",
	72: "Volume Up", "Volume Down", "Mute", "Num /", "Num Enter", 78: "Num -", "F18",
	80: "F19", "Num =", "Num 0", "Num 1", "Num 2", "Num 3", "Num 4", "Num 5", "Num 6", "Num 7", "F20", "Num 8", "Num 9",
	96: "F5", "F6", "F7", "F3", "F8", "F9", 103: "F11", 105: "F13", "F16", "F14", 109: "F10", 111: "F12",
	113: "F15", "Help", "Home", "Page Up", "Delete", "F4", "End", "F2", "Page Down", "F1", "Left", "Right", "Down", "Up",
}

func darwinKey(kind uint32, event uintptr) (Key, bool) {
	const mouseButton, autoRepeat, keyCode = 3, 8, 9
	if kind == otherDown || kind == otherUp {
		button := eventField(event, mouseButton)
		if button < 2 || button > 31 {
			return Key{}, false
		}
		return Key{Code: 1<<16 + uint32(button) + 1, Name: "Mouse" + strconv.Itoa(int(button)+1)}, kind == otherDown
	}
	code := uint32(eventField(event, keyCode))
	if kind == flagsChanged {
		m, ok := darwinModifiers[code]
		if !ok {
			return Key{}, false
		}
		return Key{Code: code + 1, Name: m.name, Mod: m.mod}, eventFlags(event)&m.flag != 0
	}
	if kind != keyUp && (kind != keyDown || eventField(event, autoRepeat) != 0) {
		return Key{}, false
	}
	if code > 0xffff {
		return Key{}, false
	}
	var name string
	if code < uint32(len(darwinNames)) {
		name = darwinNames[code]
	}
	if name == "" {
		name = "Key" + strconv.Itoa(int(code))
	}
	return Key{Code: code + 1, Name: name}, kind == keyDown
}
