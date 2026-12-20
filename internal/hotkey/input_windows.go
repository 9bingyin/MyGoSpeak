package hotkey

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"

	"mygospeak/internal/errutil"
)

var (
	user32            = windows.NewLazySystemDLL("user32.dll")
	wtsapi            = windows.NewLazySystemDLL("wtsapi32.dll")
	registerClass     = user32.NewProc("RegisterClassW")
	unregisterClass   = user32.NewProc("UnregisterClassW")
	createWindow      = user32.NewProc("CreateWindowExW")
	destroyWindow     = user32.NewProc("DestroyWindow")
	registerSession   = wtsapi.NewProc("WTSRegisterSessionNotification")
	unregisterSession = wtsapi.NewProc("WTSUnRegisterSessionNotification")
	registerPower     = user32.NewProc("RegisterSuspendResumeNotification")
	unregisterPower   = user32.NewProc("UnregisterSuspendResumeNotification")
	setWinEventHook   = user32.NewProc("SetWinEventHook")
	unhookWinEvent    = user32.NewProc("UnhookWinEvent")
	registerRawInput  = user32.NewProc("RegisterRawInputDevices")
	getMessage        = user32.NewProc("GetMessageW")
	dispatch          = user32.NewProc("DispatchMessageW")
	getRawInputData   = user32.NewProc("GetRawInputData")
	getKeyNameText    = user32.NewProc("GetKeyNameTextW")
	defWindowProc     = user32.NewProc("DefWindowProcW")
	postMessage       = user32.NewProc("PostMessageW")
	windowProc        = windows.NewCallback(inputWindowProc)
	desktopProc       = windows.NewCallback(desktopChanged)
)

const (
	wmNull              = 0
	wmClose             = 0x0010
	wmCancelMode        = 0x001f
	wmInputDeviceChange = 0x00fe
	wmInput             = 0x00ff
	wmPowerBroadcast    = 0x0218
	wmWTSSessionChange  = 0x02b1
	wmApp               = 0x8000
	wmReset             = wmApp + 1

	gidcRemoval     = 2
	ridInput        = 0x10000003
	rimInput        = 0
	rimTypeMouse    = 0
	rimTypeKeyboard = 1
)

// Out-of-context WinEvents run on the registering thread. A secure desktop
// switch (e.g. UAC) can hide key releases without locking the session.
func desktopChanged(_, _, _, _, _, _, _ uintptr) uintptr {
	_, _, _ = postMessage.Call(0, wmReset, 0, 0)
	return 0
}

// Sent notifications can arrive inside GetMessage. Queue the reset so only
// the listener loop calls emit, without storing a Go pointer in the window.
func inputWindowProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmCancelMode, wmPowerBroadcast, wmWTSSessionChange:
		_, _, _ = postMessage.Call(hwnd, wmReset, 0, 0)
	case wmInputDeviceChange:
		if wParam == gidcRemoval {
			_, _, _ = postMessage.Call(hwnd, wmReset, 0, 0)
		}
	case wmClose:
		_, _, _ = postMessage.Call(hwnd, wmReset, 0, 0)
		return 0
	}
	r, _, _ := defWindowProc.Call(hwnd, msg, wParam, lParam)
	return r
}

// Some Win32 calls report failure without setting the thread's last error.
func winErr(proc *windows.LazyProc, err error) error {
	if err == nil || err == windows.ERROR_SUCCESS {
		return errors.New(proc.Name + " failed")
	}
	return err
}

func (l *Listener) listen(ctx context.Context, emit func(Key, bool), ready func()) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	name, err := windows.UTF16PtrFromString("MyGoSpeak.RawInput")
	if err != nil {
		return err
	}
	class := struct { // WNDCLASSW
		style                   uint32
		proc                    uintptr
		classExtra, windowExtra int32
		instance                windows.Handle
		icon, cursor, brush     uintptr
		menu, name              *uint16
	}{proc: windowProc, name: name}
	if err := windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &class.instance); err != nil {
		return err
	}
	atom, _, err := registerClass.Call(uintptr(unsafe.Pointer(&class)))
	if atom == 0 {
		return winErr(registerClass, err)
	}
	cleanup := func(proc *windows.LazyProc, args ...uintptr) {
		if ok, _, err := proc.Call(args...); ok == 0 {
			result = errutil.Join(result, winErr(proc, err))
		}
	}
	defer cleanup(unregisterClass, atom, uintptr(class.instance))
	const hwndMessage = ^uintptr(2)
	hwnd, _, err := createWindow.Call(0, atom, 0, 0, 0, 0, 0, 0, hwndMessage, 0, uintptr(class.instance), 0)
	if hwnd == 0 {
		return winErr(createWindow, err)
	}
	defer cleanup(destroyWindow, hwnd)

	const notifyForThisSession = 0
	if ok, _, err := registerSession.Call(hwnd, notifyForThisSession); ok == 0 {
		return winErr(registerSession, err)
	}
	defer cleanup(unregisterSession, hwnd)

	const deviceNotifyWindowHandle = 0
	power, _, err := registerPower.Call(hwnd, deviceNotifyWindowHandle)
	if power == 0 {
		return winErr(registerPower, err)
	}
	defer cleanup(unregisterPower, power)

	const eventSystemDesktopSwitch = 0x0020
	const winEventOutOfContext = 0
	hook, _, err := setWinEventHook.Call(eventSystemDesktopSwitch, eventSystemDesktopSwitch, 0, desktopProc, 0, 0, winEventOutOfContext)
	if hook == 0 {
		return winErr(setWinEventHook, err)
	}
	defer cleanup(unhookWinEvent, hook)

	if err := setRawInputTarget(hwnd); err != nil {
		return err
	}
	defer func() { result = errutil.Join(result, setRawInputTarget(0)) }()

	return inputLoop(ctx, hwnd, emit, ready, l.Record != nil)
}

func setRawInputTarget(hwnd uintptr) error {
	const (
		hidPageGeneric   = 1
		hidUsageMouse    = 2
		hidUsageKeyboard = 6
		ridevRemove      = 0x0001
		ridevInputSink   = 0x0100
		ridevDevNotify   = 0x2000
	)
	flags := uint32(ridevInputSink | ridevDevNotify)
	if hwnd == 0 {
		flags = ridevRemove
	}
	devices := [...]struct {
		page, usage uint16
		flags       uint32
		target      uintptr
	}{
		{hidPageGeneric, hidUsageKeyboard, flags, hwnd},
		{hidPageGeneric, hidUsageMouse, flags, hwnd},
	}
	if ok, _, err := registerRawInput.Call(uintptr(unsafe.Pointer(&devices[0])), uintptr(len(devices)), unsafe.Sizeof(devices[0])); ok == 0 {
		return winErr(registerRawInput, err)
	}
	return nil
}

func inputLoop(ctx context.Context, hwnd uintptr, emit func(Key, bool), ready func(), record bool) error {
	// Finish any in-flight wakeup before the caller destroys hwnd.
	woken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_, _, _ = postMessage.Call(hwnd, wmNull, 0, 0)
		close(woken)
	})
	defer func() {
		if !stop() {
			<-woken
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	ready()

	var msg struct { // MSG
		hwnd           uintptr
		id             uint32
		wParam, lParam uintptr
		time           uint32
		x, y           int32
		private        uint32
	}
	pressed := make(map[uint32]Key)
	var input rawInput
	var size uint32
	for ctx.Err() == nil {
		r, _, err := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if ctx.Err() != nil {
			break
		}
		if int32(r) == -1 {
			emit(Key{}, false)
			return winErr(getMessage, err)
		}
		if r == 0 { // WM_QUIT
			emit(Key{}, false)
			return windows.ERROR_CANCELLED
		}
		if msg.hwnd != hwnd && msg.hwnd != 0 {
			_, _, _ = dispatch.Call(uintptr(unsafe.Pointer(&msg)))
			continue
		}
		switch msg.id {
		case wmInput:
			size = uint32(unsafe.Sizeof(input))
			n, _, _ := getRawInputData.Call(msg.lParam, ridInput, uintptr(unsafe.Pointer(&input)), uintptr(unsafe.Pointer(&size)), unsafe.Offsetof(input.data))
			if msg.wParam == rimInput { // Foreground input requires DefWindowProc.
				_, _, _ = defWindowProc.Call(hwnd, wmInput, msg.wParam, msg.lParam)
			}
			if n >= unsafe.Offsetof(input.data)+8 && n <= unsafe.Sizeof(input) && input.send(pressed, emit, record) {
				continue
			}
		case wmReset:
		default:
			_, _, _ = dispatch.Call(uintptr(unsafe.Pointer(&msg)))
			continue
		}
		clear(pressed)
		emit(Key{}, false)
	}
	return ctx.Err()
}

type rawInput struct {
	kind, size    uint32
	device, param uintptr
	data          [12]uint16 // RAWMOUSE or RAWKEYBOARD
}

func (in *rawInput) send(pressed map[uint32]Key, emit func(Key, bool), record bool) bool {
	switch in.kind {
	case rimTypeMouse:
		flags := (in.data[2] >> 4) & 0x3f // Middle, XBUTTON1 and XBUTTON2.
		if flags == 0 {
			return true
		}
		for i, name := range [...]string{"Mouse3", "Mouse4", "Mouse5"} {
			if flags&3 != 0 {
				key := Key{Code: 0x20000 + uint32(i+3), Name: name}
				if flags&1 != 0 {
					emit(key, true)
				}
				if flags&2 != 0 {
					emit(key, false)
				}
			}
			flags >>= 2
		}
	case rimTypeKeyboard:
		const (
			keyboardOverrunMakeCode = 0xff
			riKeyBreak              = 1
			riKeyE0                 = 2
			riKeyE1                 = 4
		)
		scan, flags, vk := in.data[0], in.data[1], in.data[3]
		if scan == keyboardOverrunMakeCode {
			return false
		}
		if vk >= 0xff { // Synthetic part of a multi-scan key.
			return true
		}
		code := uint32(scan&0xff) | uint32(flags&(riKeyE0|riKeyE1))<<7
		if scan&0xff == 0 {
			code = 0x10000 | uint32(vk)
		}
		key, held := pressed[code]
		down := flags&riKeyBreak == 0
		if down == held {
			return true
		}
		if down {
			key = keyboardKey(code, vk, record)
			pressed[code] = key
		} else {
			delete(pressed, code)
		}
		emit(key, down)
	}
	return true
}

func keyboardKey(code uint32, vk uint16, record bool) Key {
	switch code {
	case 0x1d:
		return Key{code, "Left Ctrl", ModCtrl}
	case 0x11d:
		return Key{code, "Right Ctrl", ModCtrl}
	case 0x38:
		return Key{code, "Left Alt", ModAlt}
	case 0x138:
		return Key{code, "Right Alt", ModAlt}
	case 0x2a:
		return Key{code, "Left Shift", ModShift}
	case 0x36:
		return Key{code, "Right Shift", ModShift}
	case 0x15b:
		return Key{code, "Left Win", ModSuper}
	case 0x15c:
		return Key{code, "Right Win", ModSuper}
	}
	if !record {
		return Key{Code: code}
	}
	var name [64]uint16
	if n, _, _ := getKeyNameText.Call(uintptr(code&0x1ff)<<16, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name))); int32(n) > 0 {
		return Key{Code: code, Name: windows.UTF16ToString(name[:])}
	}
	return Key{Code: code, Name: "VK " + strconv.Itoa(int(vk))}
}
