//go:build !windows

package live

import (
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

type shmMapping struct {
	data      []byte
	file      *os.File
	populated [shmSlotCount]int
}

// A sparse file can be mapped even when the next page would cause SIGBUS.
// Populate new pages via WriteAt first, so ENOSPC falls back to the pipe.
func (m *shmMapping) writePixels(slot uint32, pixels []byte) bool {
	off := shmHeaderSize + int(slot)*shmSlotCap + shmMetaSize
	if m.file == nil {
		return false
	}
	if len(pixels) > m.populated[slot] {
		if _, err := m.file.WriteAt(pixels, int64(off)); err != nil {
			return false
		}
		m.populated[slot] = len(pixels)
	} else {
		copy(m.data[off:], pixels)
	}
	return true
}

func shmDir() string {
	if runtime.GOOS == "linux" {
		if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
			return "/dev/shm"
		}
	}
	return ""
}

func createShmRing() (*shmRing, error) {
	f, err := os.CreateTemp(shmDir(), "mygospeak-yuv-*")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	if _, err = f.Write(make([]byte, shmHeaderSize)); err == nil {
		err = f.Truncate(shmTotalSize)
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return nil, err
	}
	data, err := unix.Mmap(int(f.Fd()), 0, shmTotalSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	m := &shmMapping{data: data}
	runtime.AddCleanup(m, func(b []byte) { _ = unix.Munmap(b) }, data)
	return newShmRingFromMapping(name, m, true), nil
}

func openShmRing(name string) (*shmRing, error) {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	data, err := unix.Mmap(int(f.Fd()), 0, shmTotalSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	_ = os.Remove(name)
	m := &shmMapping{data: data, file: f}
	runtime.AddCleanup(m, func(b []byte) {
		_ = unix.Munmap(b)
		_ = f.Close()
	}, data)
	return newShmRingFromMapping(name, m, false), nil
}

func (r *shmRing) unlink() {
	if r != nil && r.name != "" {
		_ = os.Remove(r.name)
	}
}
