package live

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func openLibrary(name string) (uintptr, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	root := filepath.Join(filepath.Dir(exe), "gstreamer")
	if _, err := os.Stat(root); err != nil {
		root = os.Getenv("GSTREAMER_1_0_ROOT_MSVC_X86_64")
		if root == "" {
			root = filepath.Join(os.Getenv("ProgramFiles"), "gstreamer", "1.0", "msvc_x86_64")
		}
	}
	bin := filepath.Join(root, "bin")
	if name == "glib-2.0" {
		os.Setenv("GST_PLUGIN_SYSTEM_PATH_1_0", filepath.Join(root, "lib", "gstreamer-1.0"))
		os.Setenv("GST_PLUGIN_SCANNER_1_0", filepath.Join(root, "libexec", "gstreamer-1.0", "gst-plugin-scanner.exe"))
		os.Setenv("PATH", bin+";"+os.Getenv("PATH"))
	}
	h, err := windows.LoadLibraryEx(filepath.Join(bin, name+"-0.dll"), 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	return uintptr(h), err
}

func findSymbol(lib uintptr, name string) (uintptr, error) {
	return windows.GetProcAddress(windows.Handle(lib), name)
}
