package hotkey

import "testing"

func TestCapsLockNeedsPhysicalHold(t *testing.T) {
	field, flags := eventField, eventFlags
	defer func() { eventField, eventFlags = field, flags }()
	eventField = func(uintptr, uint32) int64 { return 57 }
	eventFlags = func(event uintptr) uint64 { return uint64(event) }

	const locked = 1 << 16
	for _, mask := range []uintptr{0x80, 1 << 24} {
		key, down := darwinKey(flagsChanged, mask|locked)
		if !down || key.Name != "Caps Lock" {
			t.Fatalf("press: %+v, %v", key, down)
		}
		if released, down := darwinKey(flagsChanged, locked); down || released != key {
			t.Fatalf("release with lock enabled: %+v, %v", released, down)
		}
	}
}
