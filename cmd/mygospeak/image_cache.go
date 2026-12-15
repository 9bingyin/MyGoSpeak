package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
)

const imageCachePrefix = "chat-images-v1-"

type imageCache struct {
	dir  string
	lock *os.File
}

func openImageCache(root string) (imageCache, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return imageCache{}, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), imageCachePrefix) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		f, err := os.OpenFile(dir+".lock", os.O_RDWR, 0)
		if err != nil {
			continue
		}
		if lockImageCache(f) != nil {
			_ = f.Close()
			continue
		}
		imageCache{dir, f}.close()
	}

	// Publish the directory only after acquiring its lock. A crashed process
	// leaves the marker behind, but the OS releases the lock.
	f, err := os.CreateTemp(root, imageCachePrefix+"*.lock")
	if err != nil {
		return imageCache{}, err
	}
	dir := strings.TrimSuffix(f.Name(), ".lock")
	if err = lockImageCache(f); err == nil {
		err = os.Mkdir(dir, 0o700)
	}
	if err != nil {
		if cleanupErr := errors.Join(f.Close(), os.Remove(f.Name())); cleanupErr != nil {
			return imageCache{}, errors.Join(err, cleanupErr)
		}
		return imageCache{}, err
	}
	return imageCache{dir, f}, nil
}

func (c imageCache) close() {
	if c.lock == nil {
		return
	}
	err := errors.Join(os.RemoveAll(c.dir), c.lock.Close())
	if err == nil {
		err = os.Remove(c.lock.Name())
	}
	if err != nil {
		log.Printf("chat image cleanup: %v", err)
	}
}
