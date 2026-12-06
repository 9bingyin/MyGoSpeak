package storage

import (
	"context"
	"testing"

	"github.com/honeybbq/teamspeak-go/identity"
)

func TestBookmarkStoreRoundTrip(t *testing.T) {
	store := NewBookmarkStore(t.TempDir())

	empty, err := store.Load()
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 bookmarks, got %d", len(empty))
	}

	want := []Bookmark{
		{
			ID:             "local",
			Name:           "Local TS",
			Address:        "127.0.0.1:9987",
			Nickname:       "Alice",
			DefaultChannel: "Lobby",
		},
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load saved: %v", err)
	}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestIdentityStorePersistsSameIdentity(t *testing.T) {
	store := NewIdentityStore(t.TempDir())
	ctx := context.Background()

	first, err := store.LoadOrCreate(ctx)
	if err != nil {
		t.Fatalf("first LoadOrCreate: %v", err)
	}
	second, err := store.LoadOrCreate(ctx)
	if err != nil {
		t.Fatalf("second LoadOrCreate: %v", err)
	}

	if first.UID(identity.UIDSHA1) != second.UID(identity.UIDSHA1) {
		t.Fatalf("expected stable UID, got %s vs %s", first.UID(identity.UIDSHA1), second.UID(identity.UIDSHA1))
	}
}

func TestAudioSettingsStoreDefaultsAndRoundTrip(t *testing.T) {
	store := NewAudioSettingsStore(t.TempDir())

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if !got.NoiseSuppression || !got.AutoLeveling || got.TargetLUFS != DefaultTargetLUFS {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	want := AudioSettings{
		InputDeviceID:    "mic-1",
		OutputDeviceID:   "spk-1",
		NoiseSuppression: false,
		AutoLeveling:     true,
		TargetLUFS:       -16.0,
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load saved: %v", err)
	}
	if reloaded != want {
		t.Fatalf("got %+v, want %+v", reloaded, want)
	}
}
