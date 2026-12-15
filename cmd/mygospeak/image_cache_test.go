package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestImageCacheReclaimsOnlyExitedInstances(t *testing.T) {
	root := t.TempDir()
	open := func() imageCache {
		t.Helper()
		c, err := openImageCache(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.dir, "img-1"), []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
		return c
	}
	active := open()
	defer active.close()
	exited := open()
	// Process death releases the OS lock without running directory cleanup.
	if err := exited.lock.Close(); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(root, imageCachePrefix+"unmarked")
	if err := os.Mkdir(unknown, 0o700); err != nil {
		t.Fatal(err)
	}
	next := open()
	next.close()
	for _, c := range []imageCache{exited, next} {
		for _, path := range []string{c.dir, c.lock.Name()} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("expected cleanup of %s, got %v", path, err)
			}
		}
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Error(err)
	}
	if data, err := os.ReadFile(filepath.Join(active.dir, "img-1")); err != nil || string(data) != "original" {
		t.Fatalf("live instance lost its cache: %q, %v", data, err)
	}
}
