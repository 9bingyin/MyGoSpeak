package live

import (
	"fmt"
	"os"
	"sync"
	"unsafe"

	"github.com/honeybbq/teamspeak-go/stream"
	"golang.org/x/sys/windows"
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
	windows.DwmGetWindowAttribute(hwnd, windows.DWMWA_CLOAKED, unsafe.Pointer(&cloaked), uint32(unsafe.Sizeof(cloaked)))
	if cloaked != 0 {
		return 1
	}
	var pid uint32
	windows.GetWindowThreadProcessId(hwnd, &pid)
	if pid == 0 || pid == uint32(os.Getpid()) {
		return 1
	}
	var title [512]uint16
	n, _, _ := getTitle.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)))
	if n == 0 {
		return 1
	}
	minimized, _, _ := isMinimized.Call(uintptr(hwnd))
	src := desktopSource(stream.SourceWindow, windows.UTF16ToString(title[:n]), fmt.Sprintf("capture-api=wgc window-handle=%d", hwnd))
	src.PID, src.Minimized = pid, minimized != 0
	windowsFound = append(windowsFound, src)
	return 1
})
var enumerateMonitor = windows.NewCallback(func(monitor, _, _, _ uintptr) uintptr {
	name := fmt.Sprintf("屏幕 %d", len(windowsFound)+1)
	windowsFound = append(windowsFound, desktopSource(stream.SourceScreen, name, fmt.Sprintf("monitor-handle=%d", monitor)))
	return 1
})

// D3D12 retains the latest WGC frame while a window is idle and handles HDR desktops.
func desktopSource(kind stream.Source, name, target string) Source {
	src := Source{Kind: kind, Name: name, input: "d3d12screencapturesrc " + target + " ! video/x-raw"}
	if kind == stream.SourceWindow {
		// The 1.26 D3D11 backend only updates both dimensions in client mode.
		target += " window-capture-mode=client"
	}
	src.fallback = "d3d11screencapturesrc " + target + " ! d3d11download"
	return src
}

func Sources(kind stream.Source) ([]Source, error) {
	if err := load(); err != nil {
		return nil, err
	}
	if kind == stream.SourceCamera {
		return []Source{{Kind: kind, Name: "默认摄像头", input: "mfvideosrc"}}, nil
	}
	enumMu.Lock()
	defer enumMu.Unlock()
	windowsFound = nil
	if kind == stream.SourceWindow {
		if err := windows.EnumWindows(enumerateWindow, nil); err != nil {
			return nil, err
		}
	} else {
		user32.NewProc("EnumDisplayMonitors").Call(0, 0, enumerateMonitor, 0)
	}
	return windowsFound, nil
}
