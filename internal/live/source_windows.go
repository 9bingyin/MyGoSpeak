package live

import (
	"fmt"
	"os"
	"sync"
	"unsafe"

	"github.com/honeybbq/teamspeak-go/stream"
	"golang.org/x/sys/windows"

	"mygospeak/locales"
)

// Win32 retains callback trampolines for the life of the process. Register
// these once, and serialize the synchronous enumeration calls.
var enumMu sync.Mutex
var windowsFound []Source
var user32 = windows.NewLazySystemDLL("user32.dll")
var getTitle = user32.NewProc("GetWindowTextW")
var isMinimized = user32.NewProc("IsIconic")

var enumerateWindow = windows.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
	if !windows.IsWindowVisible(hwnd) {
		return 1
	}
	var cloaked uint32
	_ = windows.DwmGetWindowAttribute(hwnd, windows.DWMWA_CLOAKED, unsafe.Pointer(&cloaked), uint32(unsafe.Sizeof(cloaked)))
	if cloaked != 0 {
		return 1
	}
	var pid uint32
	_, _ = windows.GetWindowThreadProcessId(hwnd, &pid)
	if pid == 0 || pid == uint32(os.Getpid()) {
		return 1
	}
	var title [512]uint16
	n, _, _ := getTitle.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)))
	if n == 0 {
		return 1
	}
	minimized, _, _ := isMinimized.Call(uintptr(hwnd))
	windowsFound = append(windowsFound, Source{
		Kind:      stream.SourceWindow,
		Name:      windows.UTF16ToString(title[:n]),
		PID:       pid,
		CapKind:   "window",
		Target:    fmt.Sprintf("%d", uintptr(hwnd)),
		Minimized: minimized != 0,
	})
	return 1
})

var enumerateMonitor = windows.NewCallback(func(monitor, _, _, _ uintptr) uintptr {
	name := locales.ScreenNumber(len(windowsFound) + 1)
	windowsFound = append(windowsFound, Source{
		Kind:    stream.SourceScreen,
		Name:    name,
		CapKind: "screen",
		Target:  fmt.Sprintf("%d", monitor),
	})
	return 1
})

func Sources(kind stream.Source) ([]Source, error) {
	if kind == stream.SourceCamera {
		return []Source{{Kind: kind, Name: locales.DefaultCamera(), CapKind: "camera", Target: "default"}}, nil
	}
	enumMu.Lock()
	defer enumMu.Unlock()
	defer func() { windowsFound = nil }()
	if kind == stream.SourceWindow {
		if err := windows.EnumWindows(enumerateWindow, nil); err != nil {
			return nil, err
		}
	} else {
		_, _, _ = user32.NewProc("EnumDisplayMonitors").Call(0, 0, enumerateMonitor, 0)
	}
	return windowsFound, nil
}
