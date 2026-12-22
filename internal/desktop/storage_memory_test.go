package desktop

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/netproxy"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type memorySecretStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemorySecretStore() *memorySecretStore {
	return &memorySecretStore{data: map[string][]byte{}}
}

func (s *memorySecretStore) Get(key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	if !ok {
		return nil, mygo.ErrSecretNotFound
	}
	return append([]byte(nil), v...), nil
}

func (s *memorySecretStore) Set(key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = append([]byte(nil), value...)
	return nil
}

func (s *memorySecretStore) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

func TestMemoryBreakdownAndCeiling(t *testing.T) {
	var m memorySample
	m.process.primary = new(uint64(100 << 20))
	m.mapped = 50 << 20
	m.released = 10 << 20
	m.heap = 20 << 20
	m.stacks = 4 << 20
	m.metadata = 2 << 20
	m.heapUnused = 4 << 20
	m.free = 10 << 20
	m.thumbs = 5 << 20
	m.audio = new(uint64(12 << 20))
	m.computeBreakdown()

	b := m.breakdown
	if b.total != 100<<20 {
		t.Fatalf("total = %d, want %d", b.total, 100<<20)
	}
	if sum := b.appCache + b.goHeapOther + b.goRuntime + b.goFree + b.rustAudio + b.native; sum != b.total {
		t.Fatalf("segments sum = %d, want total %d", sum, b.total)
	}
	if b.appCache != 5<<20 || b.goHeapOther != 15<<20 || b.rustAudio != 12<<20 || b.native != 48<<20 {
		t.Fatalf("unexpected breakdown: %+v", b)
	}

	if got := memoryCeilingMB(10, 0); got != 16 {
		t.Fatalf("ceiling(10, 0) = %v, want 16", got)
	}
	if got := memoryCeilingMB(100, 128); got != 192 {
		t.Fatalf("ceiling(100, 128) = %v, want 192", got)
	}
	if got := memoryCeilingMB(40, 512); got != 48 {
		t.Fatalf("ceiling(40, 512) = %v, want 48", got)
	}
}

func TestStorageAndNetworkPageClearsCachesAndSavesProxy(t *testing.T) {
	t.Cleanup(func() {
		netproxy.Default().Apply(storage.DefaultProxyConfig(), "")
	})

	root := t.TempDir()
	dirs := storage.AppDirs{
		Config: filepath.Join(root, "config"),
		Data:   filepath.Join(root, "data"),
		State:  filepath.Join(root, "state"),
		Cache:  filepath.Join(root, "cache"),
	}
	logsDir := filepath.Join(dirs.State, "logs")
	chatDir := filepath.Join(dirs.Cache, "chat-images-v1-test")
	for _, d := range []string{dirs.Config, dirs.Data, dirs.State, dirs.Cache, logsDir, chatDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(chatDir, "img-1"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirs.Cache, "cloud-abc.dat"), make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsDir, "app.log"), make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	localProfile := filepath.Join(dirs.Data, "local.dat")
	if err := os.WriteFile(localProfile, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	secrets := newMemorySecretStore()
	cfgStore := storage.NewConfigStore(dirs.ConfigPath())
	stores := Stores{
		Config:       cfgStore,
		State:        storage.NewStateStore(dirs.State),
		Secrets:      secrets,
		Dirs:         dirs,
		LogsDir:      logsDir,
		ChatImageDir: chatDir,
	}

	w, tt, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), stores)
	w.inspectSystemProxy = func(string) netproxy.SystemSummary {
		return netproxy.SystemSummary{Source: netproxy.SourceSystem, Scheme: "http", Host: "127.0.0.1:7890"}
	}
	var testedCfg storage.ProxyConfig
	var testedPass string
	w.testProxyConn = func(_ context.Context, cfg storage.ProxyConfig, pw, _ string) netproxy.TestResult {
		testedCfg = cfg
		testedPass = pw
		return netproxy.TestResult{OK: true, Latency: 25 * time.Millisecond}
	}

	w.showSettings(settingsTabStorage)
	flush()

	waitForUI(t, flush, "storage usage ready", func() bool {
		return tt.HasText("4.0 KiB") && tt.HasText("HTTP · 127.0.0.1:7890")
	})

	if err := tt.Click(locales.StorageClearItem(locales.StorageKindChatImages())); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "chat cache cleared", func() bool {
		_, err := os.Stat(filepath.Join(chatDir, "img-1"))
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(filepath.Join(dirs.Cache, "cloud-abc.dat")); err != nil {
		t.Fatalf("unrelated cloud cache deleted: %v", err)
	}
	if _, err := os.Stat(localProfile); err != nil {
		t.Fatalf("local profile file touched: %v", err)
	}

	if r, ok := tt.Find(locales.StorageLocalCache()); ok {
		tt.Scroll(r.Center(), 0, 400)
		flush()
	}

	if err := tt.Click(locales.NetworkProxyMode()); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click(locales.NetworkProxyModeManual()); err != nil {
		t.Fatal(err)
	}
	if r, ok := tt.Find(locales.NetworkProxyMode()); ok {
		tt.Scroll(r.Center(), 0, 400)
		flush()
	}
	if err := tt.Click(locales.NetworkProxyHost()); err != nil {
		t.Fatal(err)
	}
	tt.Type("127.0.0.1")
	if err := tt.Click(locales.NetworkProxyPort()); err != nil {
		t.Fatal(err)
	}
	tt.Type("7891")
	if err := tt.Click(locales.NetworkProxyUsername()); err != nil {
		t.Fatal(err)
	}
	tt.Type("demo")
	if err := tt.Click(locales.NetworkProxyPassword()); err != nil {
		t.Fatal(err)
	}
	tt.Type("secret123")
	flush()

	if err := tt.Click(locales.NetworkProxyTest()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "proxy test connected", func() bool {
		return tt.HasText("25.0 ms")
	})
	if testedCfg.Host != "127.0.0.1" || testedCfg.Port != 7891 || testedPass != "secret123" {
		t.Fatalf("unexpected tested proxy: %+v pass=%q", testedCfg, testedPass)
	}

	if err := tt.Click(locales.NetworkProxyApply()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "proxy applied", func() bool {
		return tt.HasText(locales.NetworkProxyApplied())
	})

	savedPass, err := secrets.Get(storage.ProxyCredentialID)
	if err != nil || string(savedPass) != "secret123" {
		t.Fatalf("saved proxy password = %q (%v), want secret123", string(savedPass), err)
	}
	loaded, err := cfgStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Proxy.Mode != storage.ProxyModeManual || loaded.Proxy.Host != "127.0.0.1" || loaded.Proxy.Port != 7891 {
		t.Fatalf("persisted proxy config = %+v", loaded.Proxy)
	}
}

func TestMemoryControlsAndActions(t *testing.T) {
	original := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(original) })

	dir := t.TempDir()
	cfgStore := storage.NewConfigStore(filepath.Join(dir, "config.json"))
	w, tt, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), Stores{
		Config: cfgStore,
		State:  storage.NewStateStore(dir),
	})

	w.settings.debugSection.Set(debugMemory)
	w.showSettings(settingsTabDebug)
	flush()

	if !tt.HasText(locales.MemoryClearCache()) || !tt.HasText(locales.MemoryFree()) {
		t.Fatalf("missing memory actions in %v", tt.Texts())
	}

	if got := debug.SetMemoryLimit(-1); got != initialMemoryLimit {
		t.Fatalf("disabled setting changed runtime limit to %d", got)
	}
	if err := tt.Click(locales.MemoryLimitEnable()); err != nil {
		t.Fatal(err)
	}
	flush()

	if !w.memoryLimitEnabled.Peek() {
		t.Fatal("memory limit switch did not toggle on")
	}
	if got, want := debug.SetMemoryLimit(-1), int64(storage.DefaultMemoryLimitMB)*mibBytes; got != want {
		t.Fatalf("runtime memory limit = %d, want %d", got, want)
	}

	key := teamspeak.Artwork{Icon: 42}
	w.artwork[key] = &artworkLoad{done: true}
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("LocalAppData", dir)
	t.Setenv("HOME", dir)
	sentinel := filepath.Join(netimageCacheDir(), "sentinel")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click(locales.MemoryClearCache()); err != nil {
		t.Fatal(err)
	}
	flush()
	if w.artwork[key] != nil {
		t.Fatal("clear cache kept idle artwork")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("memory clear removed disk cache: %v", err)
	}
	if err := tt.Click(locales.MemoryFree()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "memory freed toast", func() bool {
		return tt.HasText(locales.MemoryFreed())
	})

	if err := tt.Focus(locales.MemoryTrend()); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyLeft)
	flush()
	if !tt.HasText("总计 ") {
		t.Fatalf("keyboard did not select a sample: %v", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	flush()
	if tt.HasText("总计 ") {
		t.Fatal("Escape did not clear chart selection")
	}

	for range 8 {
		if tt.Focused(locales.MemoryLimitValue()) {
			break
		}
		tt.Key(0, ui.KeyTab)
	}
	if !tt.Focused(locales.MemoryLimitValue()) {
		t.Fatal("slider is not keyboard accessible")
	}
	tt.Key(0, ui.KeyRight)
	flush()
	if got := debug.SetMemoryLimit(-1); got != 768*mibBytes {
		t.Fatalf("slider set %d", got)
	}
	w.settings.debugSection.Set(debugConnection)
	flush()
	tt.Advance(time.Second)

	loaded, err := cfgStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Memory.LimitEnabled || loaded.Memory.LimitMB != 768 {
		t.Fatalf("persisted memory config = %+v", loaded.Memory)
	}
}

func TestProxyRestoreDoesNotReplaceNewerSettings(t *testing.T) {
	t.Cleanup(func() { netproxy.Default().Apply(storage.DefaultProxyConfig(), "") })
	secrets := newMemorySecretStore()
	if err := secrets.Set(storage.ProxyCredentialID, []byte("saved")); err != nil {
		t.Fatal(err)
	}
	pending := make(chan func(), 1)
	w := &Window{
		secrets:     secrets,
		rawDispatch: func(fn func()) { pending <- fn },
		proxyConfig: ui.NewSignalFunc(storage.DefaultProxyConfig(), storage.ProxyConfig.Equal),
	}
	w.restoreProxyConfig(storage.ProxyConfig{Mode: storage.ProxyModeManual, Host: "old.proxy", Port: 3128, CredentialID: storage.ProxyCredentialID})
	w.applyProxyConfig(storage.ProxyConfig{Mode: storage.ProxyModeOff}, "")
	select {
	case fn := <-pending:
		fn()
	case <-time.After(time.Second):
		t.Fatal("restore did not finish")
	}
	req, _ := http.NewRequest(http.MethodGet, netproxy.DefaultTestTarget, nil)
	if p, err := netproxy.Default().Proxy(req); err != nil || p != nil {
		t.Fatal("late keychain read replaced direct mode")
	}
}

type failingProxySecrets struct{ *memorySecretStore }

func (s failingProxySecrets) Delete(string) error { return os.ErrPermission }

func TestProxyCredentialScopeAndDeleteFailure(t *testing.T) {
	secrets := newMemorySecretStore()
	if err := secrets.Set(accountSecret, []byte("account")); err != nil {
		t.Fatal(err)
	}
	w := &Window{secrets: failingProxySecrets{secrets}}
	cfg := storage.ProxyConfig{Mode: storage.ProxyModeManual, CredentialID: accountSecret}
	if pw, err := w.proxyPassword(&cfg, proxyForm{}, false); err != nil || pw != "" {
		t.Fatal("proxy read an unrelated credential")
	}
	cfg.CredentialID = storage.ProxyCredentialID
	if _, err := w.proxyPassword(&cfg, proxyForm{clearPassword: true}, true); err != os.ErrPermission || cfg.CredentialID == "" {
		t.Fatalf("delete failed but credential was forgotten: %v", err)
	}
}

type countingMediaSession struct {
	*fakeSessionService
	artworkData  []byte
	artworkCalls atomic.Int32
	imageCalls   atomic.Int32
}

func (s *countingMediaSession) DownloadArtwork(context.Context, uint64, teamspeak.Artwork) ([]byte, error) {
	s.artworkCalls.Add(1)
	return s.artworkData, nil
}

func (s *countingMediaSession) DownloadChannelImage(ctx context.Context, gen uint64, ch ts.ChannelID, name string) ([]byte, error) {
	s.imageCalls.Add(1)
	return s.fakeSessionService.DownloadChannelImage(ctx, gen, ch, name)
}

func encodeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArtworkCacheSurvivesUnmountAndClearsOnIdleEvict(t *testing.T) {
	pngBytes := encodeTestPNG(t, 32, 32)
	base := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1})
	svc := &countingMediaSession{fakeSessionService: base, artworkData: pngBytes}

	var post func(func())
	w := NewWindow(svc, Stores{}, func(fn func()) { post(fn) })
	w.sounds.play = func(string) {}
	show := ui.NewSignal(true)
	key := teamspeak.Artwork{Icon: 42}
	tt := ui.NewTester(func() {
		post = ui.Current().Post
		ui.Show(show, func() {
			w.renderIcon(key.Icon, iconGroup, "Group", 16)
		})
	}, 200, 100)
	t.Cleanup(func() {
		if u := tt.Untracked(); len(u) > 0 {
			t.Errorf("untracked signal reads: %v", u)
		}
		if se := tt.StaticEffects(); len(se) > 0 {
			t.Errorf("static effects: %v", se)
		}
		w.Close()
		tt.Close()
	})

	waitForUI(t, tt.Frame, "artwork loaded", func() bool {
		load := w.artwork[key]
		return load != nil && load.done && load.result.Peek().image != nil
	})
	if got := svc.artworkCalls.Load(); got != 1 {
		t.Fatalf("artwork downloads = %d, want 1", got)
	}

	show.Set(false)
	tt.Frame()
	if load := w.artwork[key]; load == nil || load.users != 0 {
		t.Fatalf("expected idle cached artwork, got %+v", load)
	}

	show.Set(true)
	tt.Frame()
	if got := svc.artworkCalls.Load(); got != 1 {
		t.Fatalf("remount re-downloaded artwork: %d calls", got)
	}

	show.Set(false)
	tt.Frame()
	w.clearIdleArtwork()
	if _, ok := w.artwork[key]; ok {
		t.Fatal("clearIdleArtwork kept idle entry")
	}
	svc.artworkData = nil
	show.Set(true)
	waitForUI(t, tt.Frame, "failed artwork", func() bool {
		load := w.artwork[key]
		return load != nil && load.result.Peek().failed
	})
	show.Set(false)
	tt.Frame()
	if w.artwork[key] != nil {
		t.Fatal("failed artwork should be retried on remount")
	}
}

func TestChatImageCacheReusesAcrossRemountAndClearsOnChannelLeave(t *testing.T) {
	pngBytes := encodeTestPNG(t, 1200, 800)
	msg := teamspeak.ChatMessage{
		ID: 1, Target: ts.TextMessageTargetChannel, ChannelID: 7,
		Body: "[img]ts3image://pic.png?channel=7&path=/[/img]",
	}
	duplicate := msg
	duplicate.ID++
	base := newFakeSessionService(teamspeak.ServerSnapshot{
		Status: ts.StatusConnected, SessionGen: 1, SelfChannelID: 7,
		Messages: []teamspeak.ChatMessage{msg, duplicate},
	})
	base.channelImage = pngBytes
	svc := &countingMediaSession{fakeSessionService: base}

	w, tt, flush := newTestHarnessWithStores(t, svc, Stores{ChatImageDir: t.TempDir()})
	waitForUI(t, flush, "chat thumbnail rendered", func() bool {
		_, ok := tt.Find("查看图片 pic.png")
		return ok
	})
	if got := svc.imageCalls.Load(); got != 1 {
		t.Fatalf("initial image downloads = %d, want 1", got)
	}

	for _, entry := range w.chatImages {
		if entry.users != 2 {
			t.Fatalf("expected two thumbnail users, got %d", entry.users)
		}
		photo := entry.photo
		if _, err := w.clearStorageKind(storageKindChatImages, w.idleChatFiles(w.measureStorage().chatFiles)); err != nil {
			t.Fatal(err)
		}
		if _, err := photo.readOriginal(); err != nil {
			t.Fatalf("active original removed: %v", err)
		}
	}
	base.publish(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, SelfChannelID: 7})
	flush()
	if stats := w.readUIMemoryStats(); len(w.chatImages) != 1 || stats.thumbs <= 0 {
		t.Fatalf("expected cached chat image while still in channel: len=%d bytes=%d", len(w.chatImages), stats.thumbs)
	}
	base.publish(teamspeak.ServerSnapshot{
		Status: ts.StatusConnected, SessionGen: 1, SelfChannelID: 7,
		Messages: []teamspeak.ChatMessage{msg},
	})
	flush()
	if _, ok := tt.Find("查看图片 pic.png"); !ok {
		t.Fatal("cached chat thumbnail was not rendered immediately on remount")
	}
	if got := svc.imageCalls.Load(); got != 1 {
		t.Fatalf("remount re-downloaded chat image: %d calls", got)
	}

	base.publish(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, SelfChannelID: 8})
	flush()
	if stats := w.readUIMemoryStats(); len(w.chatImages) != 0 || stats.thumbs != 0 || stats.files != 0 {
		t.Fatalf("cache not cleared on channel leave: len=%d thumb=%d file=%d", len(w.chatImages), stats.thumbs, stats.files)
	}
}
