package desktop

import (
	"os"
	"strconv"
	"strings"

	"teamspeak-client/locales"
)

var processDetailLabel = locales.AnonymousMemory

func processMemory(pid int) (resident, anonymous uint64) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, 0
	}
	status := string(data)
	read := func(key string) uint64 {
		_, rest, _ := strings.Cut(status, "\n"+key+":")
		value, _, _ := strings.Cut(rest, " kB")
		kb, _ := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		return kb * 1024
	}
	return read("VmRSS"), read("RssAnon")
}
