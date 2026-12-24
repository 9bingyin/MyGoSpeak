package live

import (
	"bytes"
	"testing"

	"golang.org/x/sys/windows"

	"mygospeak/internal/liveengine"
)

func TestTextureLeaseSupersededOrClaimed(t *testing.T) {
	ring, err := createShmRing()
	if err != nil {
		t.Fatal(err)
	}
	defer ring.unlink()
	event, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(event) }()

	var lease textureLease
	defer func() { _ = lease.release(ring) }()
	var wire bytes.Buffer
	for id := uint64(1); id <= 8; id++ {
		info := liveengine.YUVFrameInfo{SharedHandle: uint64(event), SharedID: id, Width: 2, Height: 2}
		if err := lease.retain(ring, &info); err != nil {
			t.Fatal(err)
		}
		if id == 1 {
			if err := newIPCWriter(&wire).sendTexture(info, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, stale, err := newIPCReader(&wire).recv()
	if err != nil {
		t.Fatal(err)
	}
	var receiver textureReceiver
	if frame, err := receiver.open(nil, ring, stale); err != nil || frame != nil {
		t.Fatalf("superseded generation: frame=%v err=%v", frame, err)
	}
	if !ring.offered.CompareAndSwap(8, 0) {
		t.Fatal("stale message consumed the current offer")
	}
	claimed := lease.h
	defer func() { _ = windows.CloseHandle(claimed) }()
	if err := lease.release(ring); err != nil {
		t.Fatal(err)
	}
	if err := windows.SetEvent(claimed); err != nil {
		t.Fatalf("worker closed a handle claimed by the reader: %v", err)
	}
}
