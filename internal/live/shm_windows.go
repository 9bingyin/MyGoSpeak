//go:build windows

package live

import (
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	shmSeq              atomic.Uint64
	procOpenFileMapping = kernel32DLL.NewProc("OpenFileMappingW")
)

func openFileMapping(access uint32, inherit bool, name *uint16) (windows.Handle, error) {
	var inheritArg uintptr
	if inherit {
		inheritArg = 1
	}
	r1, _, err := procOpenFileMapping.Call(uintptr(access), inheritArg, uintptr(unsafe.Pointer(name)))
	if r1 == 0 {
		return 0, err
	}
	return windows.Handle(r1), nil
}

type shmMapping struct {
	data []byte
}

func (m *shmMapping) writePixels(slot uint32, pixels []byte) bool {
	off := shmHeaderSize + int(slot)*shmSlotCap + shmMetaSize
	copy(m.data[off:], pixels)
	return true
}

type winShmCleanup struct {
	addr   uintptr
	handle windows.Handle
}

func cleanupWinShm(c winShmCleanup) {
	if c.addr != 0 {
		_ = windows.UnmapViewOfFile(c.addr)
	}
	if c.handle != 0 {
		_ = windows.CloseHandle(c.handle)
	}
}

func createShmRing() (*shmRing, error) {
	name := fmt.Sprintf("Local\\mygospeak-yuv-%d-%d", os.Getpid(), shmSeq.Add(1))
	utf16Name, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	hi := uint32(uint64(shmTotalSize) >> 32)
	lo := uint32(shmTotalSize)
	h, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, hi, lo, utf16Name)
	if err != nil {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
		return nil, err
	}
	return mapShmRing(h, name, true)
}

func openShmRing(name string) (*shmRing, error) {
	utf16Name, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := openFileMapping(windows.FILE_MAP_WRITE|windows.FILE_MAP_READ, false, utf16Name)
	if err != nil {
		return nil, err
	}
	return mapShmRing(h, name, false)
}

func mapShmRing(h windows.Handle, name string, initHeader bool) (*shmRing, error) {
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_WRITE|windows.FILE_MAP_READ, 0, 0, shmTotalSize)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	data := unsafe.Slice(*(**byte)(unsafe.Pointer(&addr)), shmTotalSize)
	m := &shmMapping{data: data}
	runtime.AddCleanup(m, cleanupWinShm, winShmCleanup{addr: addr, handle: h})
	return newShmRingFromMapping(name, m, initHeader), nil
}

func (r *shmRing) unlink() {}
