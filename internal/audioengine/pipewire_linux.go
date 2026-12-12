package audioengine

import "github.com/ebitengine/purego"

func init() {
	// The capture backend initializes PipeWire on each load. Keep one reference
	// for the process so repeated discovery reuses its global state.
	_, _ = purego.Dlopen("libpipewire-0.3.so.0", purego.RTLD_LAZY|purego.RTLD_LOCAL)
}
