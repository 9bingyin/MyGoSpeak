package storage

import (
	"os"
	"path/filepath"
)

// AppDirs holds the application's XDG Base Directory paths across all platforms.
type AppDirs struct {
	Config string
	Data   string
	State  string
	Cache  string
}

// ConfigPath returns the path to config.json, honoring an absolute MYGOSPEAK_CONFIG override.
func (d AppDirs) ConfigPath() string {
	return configPath(d.Config, os.Getenv)
}

func configPath(configDir string, getenv func(string) string) string {
	if v := getenv("MYGOSPEAK_CONFIG"); v != "" && filepath.IsAbs(v) {
		return filepath.Clean(v)
	}
	return filepath.Join(configDir, "config.json")
}

// ResolveAppDirs resolves XDG Base Directory paths for app on every platform
// (Linux, macOS, and Windows), falling back to ~/.config, ~/.local/share,
// ~/.local/state, and ~/.cache when the matching XDG_*_HOME variable is unset
// or not an absolute path.
func ResolveAppDirs(app string) (AppDirs, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return AppDirs{}, err
	}
	return resolveAppDirs(app, home, os.Getenv), nil
}

func resolveAppDirs(app, home string, getenv func(string) string) AppDirs {
	resolve := func(env string, fallback ...string) string {
		if v := getenv(env); v != "" && filepath.IsAbs(v) {
			return filepath.Join(filepath.Clean(v), app)
		}
		parts := make([]string, 0, len(fallback)+2)
		parts = append(parts, home)
		parts = append(parts, fallback...)
		parts = append(parts, app)
		return filepath.Join(parts...)
	}
	return AppDirs{
		Config: resolve("XDG_CONFIG_HOME", ".config"),
		Data:   resolve("XDG_DATA_HOME", ".local", "share"),
		State:  resolve("XDG_STATE_HOME", ".local", "state"),
		Cache:  resolve("XDG_CACHE_HOME", ".cache"),
	}
}
