package desktop

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"

	"mygospeak/locales"
)

var processDetailLabel = locales.PrivateMemory

var getProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

func processMemory(pid int) processUsage {
	process := windows.CurrentProcess()
	if pid != os.Getpid() {
		var err error
		process, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			return processUsage{}
		}
		defer func() { _ = windows.CloseHandle(process) }()
	}
	// PROCESS_MEMORY_COUNTERS_EX2 extends EX with private working set and shared commit.
	var counters struct {
		size, faults                         uint32
		peak, workingSet                     uintptr
		quota                                [4]uintptr
		pagefile, peakPagefile, privateUsage uintptr
		privateWorkingSet                    uintptr
		sharedCommit                         uint64
	}
	// Some older systems accept the larger buffer but fill only EX.
	const missing = ^uintptr(0)
	counters.privateWorkingSet = missing
	for _, size := range []uintptr{unsafe.Sizeof(counters), unsafe.Offsetof(counters.privateWorkingSet)} {
		counters.size = uint32(size)
		ok, _, _ := getProcessMemoryInfo.Call(uintptr(process), uintptr(unsafe.Pointer(&counters)), size)
		if ok != 0 {
			usage := processUsage{
				resident: new(uint64(counters.workingSet)),
				peak:     new(uint64(counters.peak)),
				commit:   new(uint64(counters.privateUsage)),
			}
			if size == unsafe.Sizeof(counters) && counters.privateWorkingSet != missing {
				usage.detail = new(uint64(counters.privateWorkingSet))
			}
			switch {
			case counters.privateUsage > 0:
				usage.primary = usage.commit
			case counters.workingSet > 0:
				usage.primary = usage.resident
			}
			return usage
		}
	}
	return processUsage{}
}

func trimNativeHeap() bool { return false }
