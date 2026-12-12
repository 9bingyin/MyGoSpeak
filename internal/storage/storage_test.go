package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/honeybbq/teamspeak-go/identity"
)

func TestProfileStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir, nil)

	empty, err := store.Load()
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if len(empty.Bookmarks) != 0 {
		t.Fatalf("expected 0 bookmarks, got %d", len(empty.Bookmarks))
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
	empty.Bookmarks = want
	if err := store.Save(empty); err != nil {
		t.Fatalf("Save: %v", err)
	}

	profile, err := store.Load()
	got := profile.Bookmarks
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
	if len(entries) != 1 || entries[0].Name() != "local.dat" {
		t.Fatalf("unexpected files after Save: %+v", entries)
	}
}

func TestConcurrentProfileLoadReturnsSameIdentity(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir, nil)

	const workers = 4
	uids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			p, err := store.Load()
			if err != nil {
				errs[idx] = err
				return
			}
			id, err := p.Identities[0].Parse()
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
	if got.NoiseSuppression != NoiseRNNoise || !got.AutoLeveling || got.TargetLUFS != -18 || got.AppAudioVolume != 0.5 {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	want := AudioSettings{
		InputDeviceID:    "mic-1",
		OutputDeviceID:   "spk-1",
		NoiseSuppression: NoiseOff,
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

type testSecrets map[string][]byte

func (s testSecrets) Get(key string) ([]byte, error)    { return s[key], nil }
func (s testSecrets) Set(key string, data []byte) error { s[key] = data; return nil }

func TestEncryptedProfileAndIdentityExport(t *testing.T) {
	dir := t.TempDir()
	secrets := testSecrets{}
	store := NewProfileStore(dir, secrets)
	p, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	id := p.Identities[0]
	p.Bookmarks = []Bookmark{{ID: NewID(), IdentityID: id.ID, ServerPassword: "private password"}}
	if err := store.Save(p); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(id.Key)) || bytes.Contains(raw, []byte(p.Bookmarks[0].ServerPassword)) {
		t.Fatal("plaintext profile data")
	}
	locked := NewProfileStore(dir, testSecrets{})
	if _, err := locked.Load(); err == nil || locked.Save(Profile{}) == nil {
		t.Fatal("missing key did not protect existing profile")
	}
	got, err := NewProfileStore(dir, secrets).Load()
	if err != nil || !got.Equal(p) {
		t.Fatalf("encrypted profile round trip: %v", err)
	}
	path := filepath.Join(dir, "identity.ini")
	if err := id.Export(path); err != nil {
		t.Fatal(err)
	}
	imported, err := ImportIdentity(path)
	if err != nil || imported.Key != id.Key || imported.Name != id.Name || imported.Nickname != id.Nickname {
		t.Fatalf("identity round trip: %v", err)
	}
}
