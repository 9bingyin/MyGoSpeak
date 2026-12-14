package desktop

import (
	"os"
	"strconv"
	"strings"

	"teamspeak-client/locales"
)

var processDetailLabel = locales.AnonymousMemory

func processMemory(pid int) processUsage {
	// smaps_rollup walks the mappings; /proc/PID/status uses approximate RSS counters.
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/smaps_rollup")
	if err != nil {
		return processUsage{}
	}
	var usage processUsage
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(line, ":")
		if key != "Rss" && key != "Anonymous" {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) != 2 || fields[1] != "kB" {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		bytes := kb * 1024
		if key == "Rss" {
			usage.resident = &bytes
		} else {
			usage.detail = &bytes
		}
	}
	return usage
}
