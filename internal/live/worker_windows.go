//go:build windows

package live

import (
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	workerJobOnce sync.Once
	workerJob     windows.Handle
	workerJobErr  error
)

// getWorkerJob creates a single Windows Job Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
// Any media worker assigned to this job is guaranteed to be terminated by the Windows kernel
// the instant the parent UI process exits or crashes.
func getWorkerJob() windows.Handle {
	workerJobOnce.Do(func() {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			workerJobErr = err
			return
		}
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
		if _, err := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err != nil {
			workerJobErr = err
			_ = windows.CloseHandle(job)
			return
		}
		workerJob = job
	})
	return workerJob
}

func configureWorkerCmd(cmd *exec.Cmd, _ *os.File) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
	}
}

func inheritPreview(cmd *exec.Cmd, f *os.File) (uintptr, error) {
	h := syscall.Handle(f.Fd())
	if err := syscall.SetHandleInformation(h, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
		return 0, err
	}
	cmd.SysProcAttr.AdditionalInheritedHandles = []syscall.Handle{h}
	return uintptr(h), nil
}

func attachWorkerProcess(cmd *exec.Cmd) error {
	job := getWorkerJob()
	if job == 0 {
		return workerJobErr
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return windows.AssignProcessToJobObject(job, h)
}

var (
	kernel32DLL            = windows.NewLazySystemDLL("kernel32.dll")
	procSetErrorMode       = kernel32DLL.NewProc("SetErrorMode")
	procSetDpiAwarenessCtx = user32.NewProc("SetProcessDpiAwarenessContext")
	shcoreDLL              = windows.NewLazySystemDLL("shcore.dll")
	procSetProcessDpiAware = shcoreDLL.NewProc("SetProcessDpiAwareness")
)

// initMediaWorkerOS configures native Windows process settings for `--media-worker`:
// 1. Suppress modal OS error dialogs on DLL or driver faults.
// 2. Opt into Per-Monitor V2 DPI awareness so DXGI/WGC/Win32 capture real physical pixels.
func initMediaWorkerOS() {
	// Keep WinRT/MF initialization, calls and teardown on the same MTA thread.
	runtime.LockOSThread()
	const (
		semFailCriticalErrors     = 0x0001
		semNoGPFaultErrorBox      = 0x0002
		dpiAwarenessPerMonitorV2  = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
		processPerMonitorDpiAware = 2
	)
	_, _, _ = procSetErrorMode.Call(semFailCriticalErrors | semNoGPFaultErrorBox)
	if procSetDpiAwarenessCtx.Find() == nil {
		_, _, _ = procSetDpiAwarenessCtx.Call(dpiAwarenessPerMonitorV2)
	} else if procSetProcessDpiAware.Find() == nil {
		_, _, _ = procSetProcessDpiAware.Call(processPerMonitorDpiAware)
	}
}
