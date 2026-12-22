package desktop

import (
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"mygospeak/locales"
)

var processDetailLabel = locales.PhysicalMemory

const (
	taskVMInfoFlavor    = 22 // TASK_VM_INFO in <mach/task_info.h>
	taskVMInfoRev1Count = 38 // TASK_VM_INFO_REV1_COUNT (152 / sizeof(uint32))
)

type taskVMInfoRev1 struct {
	VirtualSize               uint64
	RegionCount               int32
	PageSize                  int32
	ResidentSize              uint64
	ResidentSizePeak          uint64
	Device                    uint64
	DevicePeak                uint64
	Internal                  uint64
	InternalPeak              uint64
	External                  uint64
	ExternalPeak              uint64
	Reusable                  uint64
	ReusablePeak              uint64
	PurgeableVolatilePmap     uint64
	PurgeableVolatileResident uint64
	PurgeableVolatileVirtual  uint64
	Compressed                uint64
	CompressedPeak            uint64
	CompressedLifetime        uint64
	PhysFootprint             uint64
}

var (
	darwinMachOnce   sync.Once
	darwinTaskSelfFn func() uint32
	darwinTaskInfoFn func(targetTask uint32, flavor uint32, info unsafe.Pointer, count *uint32) int32
)

func initDarwinMach() {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return
	}
	selfSym, err := purego.Dlsym(lib, "task_self_trap")
	if err != nil || selfSym == 0 {
		return
	}
	infoSym, err := purego.Dlsym(lib, "task_info")
	if err != nil || infoSym == 0 {
		return
	}
	purego.RegisterFunc(&darwinTaskSelfFn, selfSym)
	purego.RegisterFunc(&darwinTaskInfoFn, infoSym)
}

func selfProcessMemory() processUsage {
	darwinMachOnce.Do(initDarwinMach)
	if darwinTaskSelfFn == nil || darwinTaskInfoFn == nil {
		return processUsage{}
	}
	var info taskVMInfoRev1
	count := uint32(unsafe.Sizeof(info) / 4)
	if count != taskVMInfoRev1Count {
		return processUsage{}
	}
	if kr := darwinTaskInfoFn(darwinTaskSelfFn(), taskVMInfoFlavor, unsafe.Pointer(&info), &count); kr != 0 {
		return processUsage{}
	}
	usage := processUsage{
		resident: new(info.ResidentSize),
		detail:   new(info.PhysFootprint),
	}
	if info.Compressed > 0 {
		usage.compressed = new(info.Compressed)
	}
	switch {
	case info.PhysFootprint > 0:
		usage.primary = usage.detail
	case info.ResidentSize > 0:
		usage.primary = usage.resident
	}
	return usage
}

func processMemory(pid int) processUsage {
	if pid == os.Getpid() {
		if usage := selfProcessMemory(); usage.primary != nil {
			return usage
		}
	}
	addr, err := purego.Dlsym(purego.RTLD_DEFAULT, "proc_pid_rusage")
	if err != nil {
		return processUsage{}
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
		return processUsage{}
	}
	usage := processUsage{resident: new(info.resident), detail: new(info.footprint)}
	switch {
	case info.footprint > 0:
		usage.primary = usage.detail
	case info.resident > 0:
		usage.primary = usage.resident
	}
	return usage
}

func trimNativeHeap() bool { return false }
