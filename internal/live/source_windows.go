package live

import (
	"fmt"
	"os"
	"strconv"
	"strings"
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

func (req captureRequest) windowCheck() func() (bool, error) {
	if req.CapKind != "window" {
		return nil
	}
	handle, parseErr := strconv.ParseUint(req.Target, 10, strconv.IntSize)
	return func() (bool, error) {
		if parseErr != nil {
			return false, parseErr
		}
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(windows.HWND(handle), &pid); err != nil {
			return false, err
		}
		if pid != req.SourcePID {
			return false, windows.ERROR_INVALID_WINDOW_HANDLE
		}
		minimized, _, _ := isMinimized.Call(uintptr(handle))
		return minimized != 0, nil
	}
}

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

var getMonitorInfo = user32.NewProc("GetMonitorInfoW")
var enumDisplayDevices = user32.NewProc("EnumDisplayDevicesW")

// A recycled HMONITOR must not silently select another display. Match the
// active monitor interface paths in capture/windows/monitor.rs.
func monitorTarget(monitor uintptr) string {
	var info struct {
		size         uint32
		screen, work windows.Rect
		flags        uint32
		device       [32]uint16
	}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, _ := getMonitorInfo.Call(monitor, uintptr(unsafe.Pointer(&info))); ok == 0 {
		return ""
	}
	target := strconv.FormatUint(uint64(monitor), 10)
	const getDeviceInterfaceName = 1
	const displayDeviceActive = 1
	for i := uintptr(0); ; i++ {
		var device struct {
			size        uint32
			name        [32]uint16
			description [128]uint16
			flags       uint32
			id, key     [128]uint16
		}
		device.size = uint32(unsafe.Sizeof(device))
		ok, _, _ := enumDisplayDevices.Call(uintptr(unsafe.Pointer(&info.device[0])), i, uintptr(unsafe.Pointer(&device)), getDeviceInterfaceName)
		if ok == 0 {
			break
		}
		if device.flags&displayDeviceActive != 0 {
			id := windows.UTF16ToString(device.id[:])
			if id == "" {
				return ""
			}
			target += "|" + id
		}
	}
	if !strings.Contains(target, "|") {
		return ""
	}
	return target
}

var enumerateMonitor = windows.NewCallback(func(monitor, _, _, _ uintptr) uintptr {
	target := monitorTarget(monitor)
	if target == "" {
		return 1
	}
	name := locales.ScreenNumber(len(windowsFound) + 1)
	windowsFound = append(windowsFound, Source{
		Kind:    stream.SourceScreen,
		Name:    name,
		CapKind: "screen",
		Target:  target,
	})
	return 1
})

func platformSources(kind stream.Source) ([]Source, error) {
	enumMu.Lock()
	defer enumMu.Unlock()
	defer func() { windowsFound = nil }()
	if kind == stream.SourceWindow {
		if err := windows.EnumWindows(enumerateWindow, nil); err != nil {
			return nil, err
		}
	} else {
		if ok, _, err := user32.NewProc("EnumDisplayMonitors").Call(0, 0, enumerateMonitor, 0); ok == 0 {
			return nil, err
		}
		if len(windowsFound) == 0 {
			return nil, windows.ERROR_INVALID_MONITOR_HANDLE
		}
	}
	return windowsFound, nil
}

func recommendWindowAudio(src Source, apps []AudioApp) []AudioApp {
	self := uint32(os.Getpid())
	hwnd, err := strconv.ParseUint(src.Target, 10, strconv.IntSize)
	if err != nil || src.PID == 0 || src.PID == self {
		return apps
	}
	parents := make(map[uint32]uint32)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err == nil {
		defer func() { _ = windows.CloseHandle(snapshot) }()
		var entry windows.ProcessEntry32
		entry.Size = uint32(unsafe.Sizeof(entry))
		for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
			if entry.ParentProcessID != self {
				parents[entry.ProcessID] = entry.ParentProcessID
			}
		}
	}

	var pid uint32
	_, _ = windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid)
	if pid != src.PID {
		return apps
	}
	return windowAudioApps(src, apps, parents, processInfo)
}

func processInfo(pid uint32) (string, uint64) {
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return "", 0
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(proc, &created, &exited, &kernel, &user) != nil {
		return "", 0
	}
	started := uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime)
	var path [32768]uint16
	n := uint32(len(path))
	if windows.QueryFullProcessImageName(proc, 0, &path[0], &n) != nil {
		return "", started
	}
	return windows.UTF16ToString(path[:n]), started
}
