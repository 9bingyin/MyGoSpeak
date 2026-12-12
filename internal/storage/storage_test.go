package storage

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/honeybbq/teamspeak-go/identity"
)

func TestBookmarkStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := NewBookmarkStore(dir)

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

	// Ensure no temporary files remain in dir after atomic save.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "bookmarks.json" {
		t.Fatalf("unexpected files after Save: %+v", entries)
	}
}

func TestIdentityStoreConcurrentLoadOrCreateReturnsSameIdentity(t *testing.T) {
	dir := t.TempDir()
	store := NewIdentityStore(dir)
	ctx := context.Background()

	const workers = 4
	uids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			id, err := store.LoadOrCreate(ctx)
			if err != nil {
				errs[idx] = err
				return
			}
			uids[idx] = string(id.UID(identity.UIDSHA1))
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d LoadOrCreate: %v", i, err)
		}
	}
	for i := 1; i < workers; i++ {
		if uids[i] != uids[0] {
			t.Fatalf("expected identical UID across concurrent creators, got %q vs %q", uids[0], uids[i])
		}
	}

	matches, err := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("expected temp files cleaned up, found %v", matches)
	}
}

func TestAudioSettingsStoreDefaultsAndRoundTrip(t *testing.T) {
	store := NewAudioSettingsStore(t.TempDir())

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if !got.NoiseSuppression || !got.AutoLeveling || got.TargetLUFS != -18 || got.AppAudioVolume != 0.5 {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	want := AudioSettings{
		InputDeviceID:    "mic-1",
		OutputDeviceID:   "spk-1",
		NoiseSuppression: false,
		AutoLeveling:     true,
		TargetLUFS:       -23,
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
