package live

import (
	"fmt"
	"os"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/honeybbq/teamspeak-go/stream"
	"golang.org/x/sys/windows"
)

// Win32 retains callback trampolines for the life of the process. Register
// these once, and serialize the synchronous enumeration calls.
var enumMu sync.Mutex
var windowsFound []Source
var user32 = windows.NewLazySystemDLL("user32.dll")
var getTitle func(uintptr, []uint16, int32) int32
var getPID func(uintptr, *uint32) uint32
var isVisible = user32.NewProc("IsWindowVisible")
var isMinimized = user32.NewProc("IsIconic")
var initWindowAPI = sync.OnceFunc(func() {
	purego.RegisterFunc(&getTitle, user32.NewProc("GetWindowTextW").Addr())
	purego.RegisterFunc(&getPID, user32.NewProc("GetWindowThreadProcessId").Addr())
})
var enumerateWindow = purego.NewCallback(func(hwnd, _ uintptr) uintptr {
	visible, _, _ := isVisible.Call(hwnd)
	if visible == 0 {
		return 1
	}
	var pid uint32
	getPID(hwnd, &pid)
	if pid == 0 || pid == uint32(os.Getpid()) {
		return 1
	}
	title := make([]uint16, 512)
	if getTitle(hwnd, title, int32(len(title))) == 0 {
		return 1
	}
	minimized, _, _ := isMinimized.Call(hwnd)
	windowsFound = append(windowsFound, Source{Kind: stream.SourceWindow, Name: windows.UTF16ToString(title), PID: pid, Minimized: minimized != 0, input: fmt.Sprintf("d3d11screencapturesrc capture-api=wgc window-handle=%d ! d3d11download", hwnd)})
	return 1
})
var enumerateMonitor = purego.NewCallback(func(monitor, _, _, _ uintptr) uintptr {
	windowsFound = append(windowsFound, Source{Kind: stream.SourceScreen, Name: fmt.Sprintf("屏幕 %d", len(windowsFound)+1), input: fmt.Sprintf("d3d11screencapturesrc monitor-handle=%d ! d3d11download", monitor)})
	return 1
})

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
		initWindowAPI()
		user32.NewProc("EnumWindows").Call(enumerateWindow, 0)
	} else {
		user32.NewProc("EnumDisplayMonitors").Call(0, 0, enumerateMonitor, 0)
	}
	return windowsFound, nil
}
