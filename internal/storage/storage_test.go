package storage

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

func TestConfigStoreDefaultsPartialMergeAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	store := NewConfigStore(path)

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if got.Language != LanguageSystem ||
		got.Appearance.Mode != ThemeModeSystem ||
		got.Audio.NoiseSuppression != NoiseRNNoise ||
		!got.Audio.EchoCancellation ||
		!got.Audio.AutoLeveling ||
		got.Audio.TargetLUFS != DefaultTargetLUFS ||
		got.Audio.AppAudioVolume != 50 ||
		got.Sounds.Volume != 100 ||
		got.Live.Codec != CodecH264 {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	// Partial JSON must inherit non-zero defaults (e.g. echo_cancellation=true, sounds.volume=100).
	partial := []byte(`{"language":"zh-Hans","appearance":{"mode":"DARK","dark_theme":"Mocha"},"audio":{"noise_suppression":"off","target_lufs":-23}}`)
	if err := os.WriteFile(path, partial, 0o600); err != nil {
		t.Fatal(err)
	}
	merged, err := store.Load()
	if err != nil {
		t.Fatalf("Load partial: %v", err)
	}
	if merged.Language != "zh-Hans" ||
		merged.Appearance.Mode != ThemeModeDark ||
		merged.Appearance.DarkTheme != "mocha" ||
		merged.Audio.NoiseSuppression != NoiseOff ||
		merged.Audio.TargetLUFS != -23 ||
		merged.Transmission.Mode != TransmitVAD || merged.Transmission.ReleaseMS != 200 ||
		!merged.Audio.EchoCancellation ||
		!merged.Audio.AutoLeveling ||
		merged.Sounds.Volume != 100 ||
		merged.Live.Codec != CodecH264 {
		t.Fatalf("unexpected partial merge: %+v", merged)
	}

	merged.Privacy.ShareClientInfo = true
	merged.Audio.InputDevice = "mic-1"
	merged.Audio.OutputDevice = "spk-1"
	merged.Audio.InputGainDB = -6
	merged.Audio.OutputGainDB = 3
	merged.Transmission = TransmissionConfig{Mode: TransmitPTT, Platform: "linux", KeyCode: 42, KeyName: "Shift", ReleaseMS: 0}
	merged.Sounds.Disabled = []string{"join", "leave", "join"}
	merged.Live.Codec = CodecH265
	merged.Live.Backends.H265.Encoder = "libx265"
	if err := store.Save(merged); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded, err := NewConfigStore(path).Load()
	if err != nil {
		t.Fatalf("Load saved: %v", err)
	}
	if reloaded.Audio != merged.Audio || reloaded.Transmission != merged.Transmission ||
		reloaded.Privacy != merged.Privacy ||
		reloaded.Appearance != merged.Appearance ||
		reloaded.Live != merged.Live ||
		!slices.Equal(reloaded.Sounds.Disabled, []string{"join", "leave"}) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", reloaded, merged)
	}
}

func TestConfigStoreReadOnlySymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nix-store-config.json")
	raw := []byte("{\"language\":\"en\",\"appearance\":{\"mode\":\"dark\"}}\n")
	if err := os.WriteFile(target, raw, 0o444); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	store := NewConfigStore(link)
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load symlink config: %v", err)
	}
	if !store.ReadOnly() {
		t.Fatal("expected symlink config to be marked read-only")
	}
	if cfg.Language != "en" || cfg.Appearance.Mode != ThemeModeDark {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}

	cfg.Language = "zh-Hans"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save on read-only symlink must be a silent no-op, got: %v", err)
	}
	linfo, err := os.Lstat(link)
	if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was clobbered: info=%v err=%v", linfo, err)
	}
	after, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("symlink target modified: %q, err=%v", after, err)
	}
}

func TestConfigStoreReadFailureDoesNotOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	raw := []byte("{invalid json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewConfigStore(path)
	if _, err := store.Load(); err == nil {
		t.Fatal("expected Load error on invalid JSON")
	}
	if err := store.Save(DefaultConfig()); !errors.Is(err, ErrConfigNotLoaded) {
		t.Fatalf("expected ErrConfigNotLoaded, got %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("invalid config was changed: %q, %v", got, err)
	}
}

func TestUpdatePreferences(t *testing.T) {
	dir := t.TempDir()
	store := NewStateStore(dir)
	path := filepath.Join(dir, "updater.json")
	if err := os.WriteFile(path, []byte(`{"automaticDownloads":true,"skippedVersion":"1.2.3","lastCheck":"2026-02-03T00:00:00Z"}`), 0600); err != nil {
		t.Fatal(err)
	}
	prefs, err := store.LoadUpdates()
	if err != nil || !prefs.AutomaticChecks || !prefs.AutomaticDownloads || prefs.SkippedVersion != "1.2.3" || prefs.LastCheck.IsZero() {
		t.Fatalf("load MyGo preferences: %+v, %v", prefs, err)
	}
	prefs.AutomaticChecks = false
	if err := store.SaveUpdates(prefs); err != nil {
		t.Fatal(err)
	}
	if got, err := NewStateStore(dir).LoadUpdates(); err != nil || got != prefs {
		t.Fatalf("reload preferences: %+v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadUpdates(); err == nil {
		t.Fatal("accepted invalid preferences")
	}
	if err := store.SaveUpdates(prefs); !errors.Is(err, ErrStateNotLoaded) {
		t.Fatalf("save after failed read: %v", err)
	}
}

func TestStateStoreRoundTripAndReadFailure(t *testing.T) {
	dir := t.TempDir()
	store := NewStateStore(dir)

	st, err := store.Load()
	if err != nil {
		t.Fatalf("Load empty state: %v", err)
	}
	if st.MicrophoneMuted || st.SpeakerMuted || st.BookmarksCollapsed || len(st.MemberVolumes) != 0 {
		t.Fatalf("unexpected default state: %+v", st)
	}

	want := State{
		SidebarWidth:       412,
		BookmarksCollapsed: true,
		MicrophoneMuted:    true,
		SpeakerMuted:       true,
		MemberVolumes:      map[string]MemberVolume{"uid-1": {DB: -6, Muted: false}},
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save state: %v", err)
	}
	reloaded, err := NewStateStore(dir).Load()
	if err != nil {
		t.Fatalf("Load saved state: %v", err)
	}
	if reloaded.SidebarWidth != want.SidebarWidth ||
		reloaded.BookmarksCollapsed != want.BookmarksCollapsed ||
		reloaded.MicrophoneMuted != want.MicrophoneMuted ||
		reloaded.SpeakerMuted != want.SpeakerMuted ||
		!maps.Equal(reloaded.MemberVolumes, want.MemberVolumes) {
		t.Fatalf("state round-trip mismatch: got %+v, want %+v", reloaded, want)
	}

	badDir := t.TempDir()
	badStore := NewStateStore(badDir)
	raw := []byte("{broken")
	if err := os.WriteFile(filepath.Join(badDir, "state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := badStore.Load(); err == nil {
		t.Fatal("expected error loading invalid state.json")
	}
	if err := badStore.Save(want); !errors.Is(err, ErrStateNotLoaded) {
		t.Fatalf("expected ErrStateNotLoaded, got %v", err)
	}
	after, err := os.ReadFile(filepath.Join(badDir, "state.json"))
	if err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("invalid state.json was modified: %q, %v", after, err)
	}
}

func TestProfileReadFailureDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	store := NewProfileStore(dir, nil)
	raw := []byte("invalid header")
	if err := os.WriteFile(store.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrBadProfile) {
		t.Fatalf("Load: %v", err)
	}
	if err := store.Save(Profile{}); !errors.Is(err, ErrProfileNotLoaded) {
		t.Fatalf("Save: %v", err)
	}
	got, err := os.ReadFile(store.path)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("invalid profile was changed: %q, %v", got, err)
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
	imported, err := ImportIdentity(path, "Imported identity")
	if err != nil || imported.Key != id.Key || imported.Name != id.Name || imported.Nickname != id.Nickname {
		t.Fatalf("identity round trip: %v", err)
	}
}

func TestResolveAppDirsXDG(t *testing.T) {
	home := t.TempDir()

	defaults := resolveAppDirs("mygospeak", home, func(string) string { return "" })
	if defaults.Config != filepath.Join(home, ".config", "mygospeak") ||
		defaults.Data != filepath.Join(home, ".local", "share", "mygospeak") ||
		defaults.State != filepath.Join(home, ".local", "state", "mygospeak") ||
		defaults.Cache != filepath.Join(home, ".cache", "mygospeak") {
		t.Fatalf("unexpected default XDG dirs: %+v", defaults)
	}

	custom := t.TempDir()
	env := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(custom, "cfg"),
		"XDG_DATA_HOME":   filepath.Join(custom, "data"),
		"XDG_STATE_HOME":  "relative/state", // Must be ignored per XDG spec.
		"XDG_CACHE_HOME":  filepath.Join(custom, "cache"),
	}
	got := resolveAppDirs("mygospeak-dev", home, func(k string) string { return env[k] })
	if got.Config != filepath.Join(custom, "cfg", "mygospeak-dev") ||
		got.Data != filepath.Join(custom, "data", "mygospeak-dev") ||
		got.State != filepath.Join(home, ".local", "state", "mygospeak-dev") ||
		got.Cache != filepath.Join(custom, "cache", "mygospeak-dev") {
		t.Fatalf("unexpected overridden XDG dirs: %+v", got)
	}

	t.Setenv("MYGOSPEAK_CONFIG", "")
	if want := filepath.Join(got.Config, "config.json"); got.ConfigPath() != want {
		t.Fatalf("default ConfigPath = %q, want %q", got.ConfigPath(), want)
	}
	t.Setenv("MYGOSPEAK_CONFIG", "relative/config.json")
	if want := filepath.Join(got.Config, "config.json"); got.ConfigPath() != want {
		t.Fatalf("relative MYGOSPEAK_CONFIG must be ignored: got %q", got.ConfigPath())
	}
	override := filepath.Join(custom, "override.json")
	t.Setenv("MYGOSPEAK_CONFIG", override)
	if got.ConfigPath() != override {
		t.Fatalf("override ConfigPath = %q, want %q", got.ConfigPath(), override)
	}
	t.Setenv("MYGOSPEAK_CONFIG", "")

	profiles := NewProfileStoreWithDirs(got, nil)
	if _, err := profiles.Load(); err != nil {
		t.Fatalf("Load profile in XDG dirs: %v", err)
	}
	if err := profiles.SavePending("owner", []byte("p")); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if err := profiles.SaveCache("owner", []byte("c")); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}

	cfgStore := NewConfigStore(got.ConfigPath())
	if _, err := cfgStore.Load(); err != nil {
		t.Fatalf("Load config: %v", err)
	}
	if err := cfgStore.Save(DefaultConfig()); err != nil {
		t.Fatalf("Save config: %v", err)
	}

	stateStore := NewStateStore(got.State)
	if _, err := stateStore.Load(); err != nil {
		t.Fatalf("Load state: %v", err)
	}
	if err := stateStore.Save(State{SidebarWidth: 380}); err != nil {
		t.Fatalf("Save state: %v", err)
	}
	if err := stateStore.SaveSpeakerLevels([]SpeakerLevel{{LevelKey: 1, SpeechLUFS: -24}}); err != nil {
		t.Fatalf("SaveSpeakerLevels: %v", err)
	}

	for _, file := range []string{
		filepath.Join(got.Config, "config.json"),
		filepath.Join(got.Data, "local.dat"),
		filepath.Join(got.State, "state.json"),
		filepath.Join(got.State, "speaker_levels.json"),
	} {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("expected file %s: %v", file, err)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(got.Data, "pending-*.dat")); len(matches) != 1 {
		t.Fatalf("expected pending file in XDG data dir, got %v", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(got.Cache, "cloud-*.dat")); len(matches) != 1 {
		t.Fatalf("expected cache file in XDG cache dir, got %v", matches)
	}
}
