//go:build !windows

package live

func recommendWindowAudio(src Source, apps []AudioApp) []AudioApp {
	for i := range apps {
		apps[i].Recommended = src.PID != 0 && apps[i].PID == src.PID
	}
	return apps
}
