package desktop

import (
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/ebitengine/purego"

	"mygospeak/locales"
)

var processDetailLabel = locales.AnonymousMemory

func processMemory(pid int) processUsage {
	// smaps_rollup walks the mappings; /proc/PID/status uses approximate RSS counters.
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/smaps_rollup"); err == nil {
		if usage := parseSmapsRollup(string(data)); usage.primary != nil {
			return usage
		}
	}
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status"); err == nil {
		return parseProcStatus(string(data))
	}
	return processUsage{}
}

func parseSmapsRollup(data string) processUsage {
	var usage processUsage
	var swapPss *uint64
	for line := range strings.Lines(data) {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		bytes, ok := parseProcKB(value)
		if !ok {
			continue
		}
		switch key {
		case "Rss":
			usage.resident = new(bytes)
		case "Pss":
			usage.pss = new(bytes)
		case "Anonymous":
			usage.detail = new(bytes)
		case "Private_Dirty":
			usage.privateDirty = new(bytes)
		case "Swap":
			usage.swap = new(bytes)
		case "SwapPss":
			swapPss = new(bytes)
		}
	}
	if swapPss != nil && *swapPss > 0 {
		usage.swap = swapPss
	}
	switch {
	case usage.pss != nil && *usage.pss > 0:
		usage.primary = usage.pss
	case usage.resident != nil && *usage.resident > 0:
		usage.primary = usage.resident
	}
	return usage
}

func parseProcStatus(data string) processUsage {
	var usage processUsage
	for line := range strings.Lines(data) {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		bytes, ok := parseProcKB(value)
		if !ok {
			continue
		}
		switch key {
		case "VmRSS":
			usage.resident = new(bytes)
		case "VmSwap":
			usage.swap = new(bytes)
		}
	}
	if usage.resident != nil && *usage.resident > 0 {
		usage.primary = usage.resident
	}
	return usage
}

func parseProcKB(value string) (uint64, bool) {
	fields := strings.Fields(value)
	if len(fields) != 2 || fields[1] != "kB" {
		return 0, false
	}
	kb, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, false
	}
	return kb * 1024, true
}

var (
	mallocTrimOnce sync.Once
	mallocTrimSym  uintptr
)

func trimNativeHeap() bool {
	mallocTrimOnce.Do(func() {
		if sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "malloc_trim"); err == nil && sym != 0 {
			mallocTrimSym = sym
			return
		}
		if libc, err := purego.Dlopen("libc.so.6", purego.RTLD_NOW|purego.RTLD_LOCAL); err == nil {
			if sym, err := purego.Dlsym(libc, "malloc_trim"); err == nil && sym != 0 {
				mallocTrimSym = sym
			}
		}
	})
	if mallocTrimSym == 0 {
		return false
	}
	r, _, _ := purego.SyscallN(mallocTrimSym, 0)
	return int32(r) != 0
}
