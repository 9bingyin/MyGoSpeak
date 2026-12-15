package live

import (
	"fmt"
	"strings"
)

// Windows loopback includes descendants, so a sibling audio process requires
// the common application root even before either process has an audio session.
func windowAudioApps(src Source, apps []AudioApp, parents map[uint32]uint32, process func(uint32) (string, uint64)) []AudioApp {
	pid := src.PID
	image, started := process(pid)
	if started == 0 {
		return apps
	}
	for parent := parents[pid]; parent != 0 && image != ""; parent = parents[pid] {
		delete(parents, pid)
		path, created := process(parent)
		if created == 0 || created > started || !strings.EqualFold(path, image) {
			break
		}
		pid, started = parent, created
	}

	id := fmt.Sprintf("application:%d:%d", pid, started)
	for i := range apps {
		if apps[i].ID == id {
			apps[i].Recommended = true
			return apps
		}
	}
	return append(apps, AudioApp{PID: pid, ID: id, Name: src.Name, Recommended: true})
}
