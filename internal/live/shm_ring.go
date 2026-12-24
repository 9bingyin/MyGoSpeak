package live

import (
	"runtime"
	"sync/atomic"
	"unsafe"

	"mygospeak/internal/liveengine"
)

const (
	shmSlotCount  = 3
	shmHeaderSize = 64
	shmMetaSize   = 64
	shmSlotCap    = 16 << 20 // 16 MiB virtual capacity per slot (demand-paged by OS)
	shmTotalSize  = shmHeaderSize + shmSlotCount*shmSlotCap
	shmDirtyBit   = uint32(1 << 2)
)

// shmRing is a lock-free cross-process triple-buffered YUV frame ring.
// Memory layout:
//
//	[0..64):     ready slot + dirty bit, frame sequence at offset 8, texture opt-in at 16, offered texture ID at 24
//	[64..):      3 slots of shmSlotCap bytes each:
//	             [0..64):  frame metadata (YUV header)
//	             [64..):   tightly packed Y, U, V plane bytes
//
// Invariant: {writeSlot, readySlot, readSlot} is always a permutation of {0, 1, 2}.
// The writer exclusively owns writeSlot; the UI reader exclusively owns readSlot.
type shmRing struct {
	name      string
	mapping   *shmMapping
	ready     *atomic.Uint32
	writer    bool
	writeSlot uint32
	readSlot  uint32
	sent      *atomic.Uint64 // includes in-flight pipe frames
	textures  *atomic.Bool
	offered   *atomic.Uint64
	lastShown uint64 // UI thread only
	lastBytes atomic.Int64
}

func newShmRingFromMapping(name string, m *shmMapping, initHeader bool) *shmRing {
	ready := (*atomic.Uint32)(unsafe.Pointer(&m.data[0]))
	textures := (*atomic.Bool)(unsafe.Pointer(&m.data[16]))
	if initHeader {
		// Producer owns slot 0, shared ready holds slot 1, reader owns slot 2.
		ready.Store(1)
		textures.Store(runtime.GOOS == "windows")
	}
	return &shmRing{
		name:      name,
		mapping:   m,
		ready:     ready,
		sent:      (*atomic.Uint64)(unsafe.Pointer(&m.data[8])),
		textures:  textures,
		offered:   (*atomic.Uint64)(unsafe.Pointer(&m.data[24])),
		writer:    !initHeader,
		writeSlot: 0,
		readSlot:  2,
	}
}

func (r *shmRing) shareTexture() bool {
	if r == nil {
		return false
	}
	defer runtime.KeepAlive(r)
	return r.textures.Load()
}

func (r *shmRing) disableTextures() bool {
	if r == nil {
		return false
	}
	defer runtime.KeepAlive(r)
	return r.textures.Swap(false)
}

func (r *shmRing) Name() string {
	if r == nil {
		return ""
	}
	return r.name
}

func (r *shmRing) slotSlice(slot uint32) []byte {
	off := shmHeaderSize + int(slot)*shmSlotCap
	return r.mapping.data[off : off+shmSlotCap]
}

// WriteInfo writes a packed YUV frame stored in pixels into the writer's exclusive slot
// and atomically publishes it. On failure, send the same sequence over the pipe.
func (r *shmRing) WriteInfo(info liveengine.YUVFrameInfo, pixels []byte) bool {
	if r == nil || !r.writer || !info.HasFrame {
		return false
	}
	defer runtime.KeepAlive(r)
	seq := r.sent.Add(1)
	total := info.YLen + info.ULen + info.VLen
	if total <= 0 || total > len(pixels) || shmMetaSize+total > shmSlotCap {
		return false
	}
	slot := r.slotSlice(r.writeSlot)
	if !r.mapping.writePixels(r.writeSlot, pixels[:total]) {
		return false
	}
	encodeYUVHeader(slot[:yuvHeaderLen], info, seq)
	old := r.ready.Swap(shmDirtyBit | r.writeSlot)
	r.writeSlot = old & 3
	return true
}

// ReadLatest claims the latest published frame on the UI thread with zero copies.
// The returned Frame borrows the reader's exclusive slot until the next ReadLatest call.
func (r *shmRing) ReadLatest() (*Frame, bool) {
	if r == nil || r.writer || r.ready.Load()&shmDirtyBit == 0 {
		return nil, false
	}
	got := r.ready.Swap(r.readSlot)
	gotSlot := got & 3
	if gotSlot >= shmSlotCount {
		return nil, false
	}
	r.readSlot = gotSlot
	slot := r.slotSlice(r.readSlot)
	f, err := decodeYUV(slot[:yuvHeaderLen], slot[shmMetaSize:], false)
	if err != nil {
		return nil, false
	}
	r.lastBytes.Store(int64(len(f.Planes[0]) + len(f.Planes[1]) + len(f.Planes[2])))
	return f, true
}

func (r *shmRing) ActiveBytes() int {
	if r == nil {
		return 0
	}
	// Up to 3 demand-paged slots are populated at the current resolution.
	return int(r.lastBytes.Load()) * shmSlotCount
}
