//go:build linux || darwin

package live

import (
	"runtime"

	"github.com/ebitengine/purego"
)

func openLibrary(name string) (uintptr, error) {
	file := "lib" + name + ".so.0"
	if runtime.GOOS == "darwin" {
		file = "lib" + name + ".0.dylib"
		if handle, err := purego.Dlopen("/Library/Frameworks/GStreamer.framework/Versions/1.0/lib/"+file, purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
			return handle, nil
		}
	}
	return purego.Dlopen(file, purego.RTLD_NOW|purego.RTLD_GLOBAL)
}

func findSymbol(lib uintptr, name string) (uintptr, error) { return purego.Dlsym(lib, name) }
