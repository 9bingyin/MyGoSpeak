package live

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCameraTargetPinsDeviceInstance(t *testing.T) {
	dir := t.TempDir()
	dev := filepath.Join(dir, "video0")
	alias := filepath.Join(dir, "usb-camera-video-index0")
	if err := os.Symlink(dev, alias); err != nil {
		t.Fatal(err)
	}
	target := func(aliases ...string) string {
		t.Helper()
		got, err := cameraTarget(dev, aliases)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if err := os.WriteFile(dev, nil, 0600); err != nil {
		t.Fatal(err)
	}
	direct, stable := target(), target(alias)
	if !strings.HasSuffix(direct, ":"+dev) || !strings.HasSuffix(stable, ":"+alias) {
		t.Fatalf("unexpected camera paths: %q, %q", direct, stable)
	}
	if err := os.Rename(dev, dev+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dev, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if target() == direct || target(alias) == stable {
		t.Fatal("replacement camera reused the previous target")
	}
}
