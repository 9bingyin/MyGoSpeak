package desktop

import (
	"unsafe"

	"github.com/ebitengine/purego"

	"teamspeak-client/locales"
)

var processDetailLabel = locales.PhysicalMemory

func processMemory(pid int) (resident, footprint uint64) {
	addr, err := purego.Dlsym(purego.RTLD_DEFAULT, "proc_pid_rusage")
	if err != nil {
		return 0, 0
	}
	// rusage_info_v0, including the UUID and six counters before ri_resident_size.
	var info struct {
		uuid                [16]byte
		counters            [6]uint64
		resident, footprint uint64
		startTime, exitTime uint64
	}
	result, _, _ := purego.SyscallN(addr, uintptr(pid), 0, uintptr(unsafe.Pointer(&info)))
	if int32(result) != 0 {
		return 0, 0
	}
	return info.resident, info.footprint
}
