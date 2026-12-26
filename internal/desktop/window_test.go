package desktop

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/errutil"
	"mygospeak/internal/hotkey"
	"mygospeak/internal/live"
	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

func TestNotifyFailureKeepsIndependentErrors(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	ignored := errors.Join(context.Canceled, teamspeak.ErrStaleSession)
	w.notifyError("ignored", ignored)
	w.notifyError("failed", errors.Join(ignored, context.DeadlineExceeded))
	flush()
	if tt.HasText("ignored") || !tt.HasExactText(locales.ErrorDetail("failed", context.DeadlineExceeded.Error())) {
		t.Fatalf("unexpected notifications: %v", tt.Texts())
	}
}

func TestProbeErrorText(t *testing.T) {
	crash := &exec.ExitError{}
	err := errors.Join(errors.Join(context.DeadlineExceeded, crash), context.DeadlineExceeded)
	if got, want := probeErrorText(err), locales.DeviceProbeTimeout()+"\n"+locales.DeviceProbeExited(); got != want {
		t.Fatalf("probe errors: %q, want %q", got, want)
	}
	start := errors.New("engine unavailable")
	if got := probeErrorText(start); got != start.Error() {
		t.Fatalf("startup cause lost: %q", got)
	}
}

func TestPTTErrorTextPreservesCleanupErrors(t *testing.T) {
	cleanup := errors.New("close failed")
	for err, want := range map[error]string{
		hotkey.ErrUnsupported:   locales.PttUnavailable(),
		hotkey.ErrSessionClosed: locales.PttClosed(),
		hotkey.ErrCanceled:      locales.PttCanceled(),
		hotkey.ErrPermission:    locales.PttPermission(),
		hotkey.ErrUnbound:       locales.PttUnbound(),
	} {
		if got := errorText(errutil.Join(err, cleanup)); got != want+"\n"+cleanup.Error() {
			t.Errorf("%v: %q", err, got)
		}
	}
}

func TestErrorTextTranslatesOnlyDomainErrors(t *testing.T) {
	if got := errorText(nil); got != "" {
		t.Fatalf("nil error: %q", got)
	}
	if got := errorText(live.ErrMacCapture); got != locales.MacCapture() {
		t.Fatalf("capture error: %q", got)
	}
	taskErr := errors.New("capture backend refused request")
	if got := errorText(taskErr); got != taskErr.Error() {
		t.Fatalf("underlying error changed: %q", got)
	}
}

func TestAccountOfflineRetryCanBeClosedWithoutMountedWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := NewWindow(newFakeSessionService(teamspeak.ServerSnapshot{}), Stores{}, nil)
		w.account.loadAccount(&myteamspeak.Account{}, myteamspeak.ErrUnavailable, false)
		if status := w.account.status.Peek(); status == nil || status() != locales.OfflineRetry() {
			t.Fatal("offline retry status was not shown")
		}
		w.Close()
		if w.account.stop != nil {
			t.Fatal("window close left the offline retry scheduled")
		}
	})
}

type sentRecord struct {
	target ts.TextMessageTarget
	body   string
}

type awayRecord struct {
	away    bool
	message string
}

func (f *fakeSessionService) DownloadArtwork(context.Context, uint64, teamspeak.Artwork) ([]byte, error) {
	return nil, errors.ErrUnsupported
}
func (f *fakeSessionService) SendImage(ctx context.Context, gen uint64, channel ts.ChannelID, image *teamspeak.ImageUpload) error {
	if channel != f.Snapshot().SelfChannelID || len(image.Data) == 0 {
		return errors.New("bad channel or empty image")
	}
	return f.SendMessage(ctx, gen, ts.TextMessageTargetChannel, 0, image.Caption)
}
func (f *fakeSessionService) DownloadServerBanner(ctx context.Context, gen, _ uint64, channel ts.ChannelID, path string) ([]byte, error) {
	return f.DownloadChannelImage(ctx, gen, channel, path)
}
func (f *fakeSessionService) DownloadChannelImage(context.Context, uint64, ts.ChannelID, string) ([]byte, error) {
	if f.channelImage == nil {
		return nil, errors.ErrUnsupported
	}
	return f.channelImage, nil
}
func (f *fakeSessionService) SetAccount(*teamspeak.AccountProfile, func(string, string) (bool, bool)) {
}
func (f *fakeSessionService) Streams(uint64, uint64) (*stream.Streams, func(string), error) {
	return nil, nil, teamspeak.ErrStaleSession
}
func (f *fakeSessionService) ForgetConnection(context.Context) error { return nil }
func (f *fakeAudioService) PlayStream(uint64, uint16, int64, float64, []byte) error {
	return nil
}
func (f *fakeAudioService) EndStream(uint64) {}
func (f *fakeSessionService) PublishProfile(ctx context.Context, gen, connection uint64, badges, matrix string) error {
	return f.publishProfile(ctx, gen, connection, badges, matrix)
}
func (f *fakeSessionService) MemberConnection(ctx context.Context, target teamspeak.MemberTarget) (teamspeak.ConnectionInfo, error) {
	if f.memberConnection != nil {
		return f.memberConnection(ctx, target)
	}
	return teamspeak.ConnectionInfo{}, nil
}
func (f *fakeSessionService) ActOnMember(context.Context, teamspeak.MemberTarget, teamspeak.MemberAction, string, time.Duration) error {
	return nil
}
func (f *fakeAudioService) SetMemberGains(uint64, uint64, map[ts.ClientID]audioengine.SpeakerGain) {}

type fakeSessionService struct {
	mu           sync.Mutex
	snapshot     teamspeak.ServerSnapshot
	listeners    map[uint64]func(teamspeak.ServerSnapshot)
	onStreamLog  func()
	nextListener uint64

	memberConnection func(context.Context, teamspeak.MemberTarget) (teamspeak.ConnectionInfo, error)
	serverVariables  func(context.Context, uint64, uint64) (ts.Properties, error)
	clientInfo       string
	channelImage     []byte
	connectCalls     []teamspeak.ConnectParams
	publishProfile   func(context.Context, uint64, uint64, string, string) error
	sentMessages     []sentRecord
	rtt              time.Duration
	awayChanges      []awayRecord
	moveCalls        []ts.ChannelID
	moveMembers      func([]teamspeak.MemberTarget, ts.ChannelID, string) error
	sendErr          error

	connectedCh  chan struct{}
	sentCh       chan struct{}
	sendFailedCh chan struct{}
	muteCh       chan struct{}
	awayCh       chan awayRecord
}

func newFakeSessionService(initial teamspeak.ServerSnapshot) *fakeSessionService {
	return &fakeSessionService{
		snapshot:     initial,
		listeners:    make(map[uint64]func(teamspeak.ServerSnapshot)),
		connectedCh:  make(chan struct{}, 4),
		sentCh:       make(chan struct{}, 4),
		sendFailedCh: make(chan struct{}, 4),
		muteCh:       make(chan struct{}, 4),
		awayCh:       make(chan awayRecord, 8),
	}
}

func (f *fakeSessionService) PacketLoss(context.Context, uint64, uint64) (*float64, *float64, error) {
	return new(0.012), new(0.0), nil
}

func (f *fakeSessionService) ServerVariables(ctx context.Context, gen, connection uint64) (ts.Properties, error) {
	if f.serverVariables != nil {
		return f.serverVariables(ctx, gen, connection)
	}
	return nil, nil
}

func (f *fakeSessionService) RoundTrip() (tsclient.RoundTripEstimate, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return tsclient.RoundTripEstimate{Mean: f.rtt}, f.rtt > 0
}

func (f *fakeSessionService) Snapshot() teamspeak.ServerSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot
}

func (f *fakeSessionService) ConnectionLogs() []teamspeak.LogEntry { return f.Snapshot().ConnectLogs }

func (f *fakeSessionService) SetStreamLogCallback(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onStreamLog = fn
}

func (f *fakeSessionService) OnChange(fn func(teamspeak.ServerSnapshot)) func() {
	f.mu.Lock()
	f.nextListener++
	id := f.nextListener
	f.listeners[id] = fn
	f.mu.Unlock()

	return func() {
		f.mu.Lock()
		delete(f.listeners, id)
		f.mu.Unlock()
	}
}

func (f *fakeSessionService) publish(snap teamspeak.ServerSnapshot) {
	f.mu.Lock()
	f.snapshot = snap
	fns := make([]func(teamspeak.ServerSnapshot), 0, len(f.listeners))
	for _, fn := range f.listeners {
		fns = append(fns, fn)
	}
	f.mu.Unlock()

	for _, fn := range fns {
		fn(snap)
	}
}

func (f *fakeSessionService) SetClientInfo(info string) { f.clientInfo = info }

func (f *fakeSessionService) Connect(_ context.Context, params teamspeak.ConnectParams) error {
	f.mu.Lock()
	f.connectCalls = append(f.connectCalls, params)
	snap := f.snapshot
	snap.SessionGen++
	snap.BookmarkID = params.BookmarkID
	snap.Address = params.Address
	snap.Nickname = params.Nickname
	snap.HasLastConnect = true
	snap.Status = ts.StatusConnected
	f.mu.Unlock()

	f.publish(snap)
	select {
	case f.connectedCh <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeSessionService) Reconnect(ctx context.Context) error {
	f.mu.Lock()
	var last teamspeak.ConnectParams
	if len(f.connectCalls) > 0 {
		last = f.connectCalls[len(f.connectCalls)-1]
	}
	f.mu.Unlock()
	return f.Connect(ctx, last)
}

func (f *fakeSessionService) Disconnect(_ context.Context) error {
	f.mu.Lock()
	snap := f.snapshot
	snap.Status = ts.StatusDisconnected
	f.mu.Unlock()
	f.publish(snap)
	return nil
}

func (f *fakeSessionService) MoveMembers(_ context.Context, members []teamspeak.MemberTarget, channel ts.ChannelID, password string) error {
	if f.moveMembers == nil {
		return errors.ErrUnsupported
	}
	return f.moveMembers(members, channel, password)
}

func (f *fakeSessionService) MoveToChannel(_ context.Context, _ uint64, channelID ts.ChannelID, _ string) error {
	f.mu.Lock()
	f.moveCalls = append(f.moveCalls, channelID)
	snap := f.snapshot
	snap.SelfChannelID = channelID
	f.mu.Unlock()
	f.publish(snap)
	return nil
}

func (f *fakeSessionService) SendMessage(_ context.Context, _ uint64, target ts.TextMessageTarget, _ ts.ClientID, message string) error {
	f.mu.Lock()
	if f.sendErr != nil {
		err := f.sendErr
		f.mu.Unlock()
		select {
		case f.sendFailedCh <- struct{}{}:
		default:
		}
		return err
	}
	f.sentMessages = append(f.sentMessages, sentRecord{target: target, body: message})
	snap := f.snapshot
	snap.Messages = append(snap.Messages, teamspeak.ChatMessage{
		ID:         uint64(len(snap.Messages) + 1),
		Target:     target,
		ChannelID:  snap.SelfChannelID,
		SenderName: snap.Nickname,
		Body:       message,
		SentAt:     time.Now(),
	})
	f.mu.Unlock()

	f.publish(snap)
	select {
	case f.sentCh <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeSessionService) SetMuteState(_ context.Context, mic, speaker bool) error {
	snap := f.Snapshot()
	snap.MicrophoneMuted, snap.SpeakerMuted = mic, speaker
	f.publish(snap)
	f.muteCh <- struct{}{}
	return nil
}

func (f *fakeSessionService) SetAway(_ context.Context, away bool, message string) error {
	f.mu.Lock()
	rec := awayRecord{away: away, message: message}
	f.awayChanges = append(f.awayChanges, rec)
	snap := f.snapshot
	snap.Away = away
	snap.AwayMessage = message
	f.mu.Unlock()

	f.publish(snap)
	select {
	case f.awayCh <- rec:
	default:
	}
	return nil
}

func newTestStores(dir string) Stores {
	return Stores{
		Profiles: storage.NewProfileStore(dir, nil),
		Config:   storage.NewConfigStore(filepath.Join(dir, "config.json")),
		State:    storage.NewStateStore(dir),
	}
}

func newTestHarness(t *testing.T, svc SessionService, bookmarks *storage.ProfileStore) (*Window, *ui.Tester, func()) {
	t.Helper()
	return newTestHarnessWithStores(t, svc, Stores{Profiles: bookmarks})
}

func newTestHarnessWithStores(t *testing.T, svc SessionService, stores Stores) (*Window, *ui.Tester, func()) {
	t.Helper()
	var post func(func())
	win := NewWindow(svc, stores, func(fn func()) { post(fn) })
	win.sounds.play = func(string) {}
	tester := ui.NewTester(func() {
		post = ui.Current().Post
		win.View()
	}, 1120, 720)
	t.Cleanup(func() {
		if u := tester.Untracked(); len(u) > 0 {
			t.Errorf("untracked signal reads: %v", u)
		}
		if se := tester.StaticEffects(); len(se) > 0 {
			t.Errorf("static effects: %v", se)
		}
		if ow := tester.OwnedWrites(); len(ow) > 0 {
			t.Errorf("owned signal writes: %v", ow)
		}
		win.Close()
		tester.Close()
	})

	return win, tester, tester.Frame
}

func waitForUI(t *testing.T, flush func(), description string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		flush()
		if ready() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestWindowPreservesUnreadableConfigAndState(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(cfgPath, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte("{broken-state"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	audio := &fakeAudioService{transmission: storage.TransmitVAD}
	w.SetAudioControls(audio)
	flush()
	if audio.transmission != "" {
		t.Fatalf("unreadable config enabled %q", audio.transmission)
	}
	for _, name := range []string{"音频设置", "语音传输模式", "语音激活"} {
		if err := tester.Click(name); err != nil {
			t.Fatal(err)
		}
		flush()
	}
	if audio.transmission != storage.TransmitVAD {
		t.Fatal("explicit mode selection did not resume transmission")
	}
	w.themeMode.Set(1)
	w.bookmarksExpanded.Set(false)
	flush()
	if data, err := os.ReadFile(cfgPath); err != nil || string(data) != "{broken" {
		t.Fatalf("config after theme change: %q, %v", data, err)
	}
	if data, err := os.ReadFile(statePath); err != nil || string(data) != "{broken-state" {
		t.Fatalf("state after toggle: %q, %v", data, err)
	}
}

func TestWindowReadOnlySymlinkConfigAllowsRuntimeTweaks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nix-config.json")
	raw := []byte("{\"appearance\":{\"mode\":\"dark\",\"dark_theme\":\"mocha\"}}\n")
	if err := os.WriteFile(target, raw, 0444); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	if w.themeMode.Peek() != 1 || darkThemes[w.darkTheme.Peek()].key != "mocha" {
		t.Fatalf("symlink config not loaded: mode=%d dark=%q", w.themeMode.Peek(), darkThemes[w.darkTheme.Peek()].key)
	}
	// Runtime adjustment works in memory without clobbering symlink or showing save error toast.
	w.themeMode.Set(2)
	flush()
	if w.themeMode.Peek() != 2 {
		t.Fatal("runtime theme tweak did not take effect")
	}
	if tester.HasText(locales.SavePrefsFailed()) {
		t.Fatal("read-only config must not show save error toast")
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was overwritten: info=%v err=%v", info, err)
	}
}

func TestWindowUpdateSettingsSaveChannel(t *testing.T) {
	dir := t.TempDir()
	prevPrereleases := mygo.Updater.Prereleases()
	defer mygo.Updater.SetPrereleases(prevPrereleases)

	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	w.showSettings(settingsTabAbout)
	flush()
	if err := tester.Click("更新"); err != nil {
		t.Fatal(err)
	}
	if !tester.HasText("无法在应用内更新") {
		t.Fatal("expected the development build to explain why updates are unavailable")
	}
	if w.updates.channel.Peek() != storage.UpdateStable || !tester.HasExactText("正式版") {
		t.Fatal("expected stable updates by default")
	}
	if mygo.Updater.Prereleases() {
		t.Fatal("expected prereleases disabled on stable channel")
	}
	if button, ok := tester.AccessNamed("检查更新"); !ok || !button.Disabled {
		t.Fatal("expected the manual check button to be disabled in development builds")
	}
	w.updates.enabled.Set(true)
	flush()
	if button, ok := tester.AccessNamed("检查更新"); !ok || button.Disabled {
		t.Fatal("turning off automatic checks must not disable manual checks")
	}
	if sw, ok := tester.AccessByRole(ui.RoleSwitch, "自动下载并安装"); !ok || !sw.Disabled {
		t.Fatal("automatic downloads require automatic checks")
	}
	w.updates.automaticChecks.Set(true)
	flush()
	if sw, ok := tester.AccessByRole(ui.RoleSwitch, "自动下载并安装"); !ok || sw.Disabled {
		t.Fatal("expected automatic downloads to be configurable")
	}
	if err := tester.Click("预览版"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !mygo.Updater.Prereleases() {
		t.Fatal("switching to preview channel must enable prereleases immediately")
	}

	restored, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	restored.showSettings(settingsTabUpdates)
	flush()
	if restored.updates.channel.Peek() != storage.UpdatePreview || restored.updates.channelIndex.Peek() != 1 || !tester.HasExactText("预览版") {
		t.Fatal("expected the selected update channel to survive restart")
	}
	if !mygo.Updater.Prereleases() {
		t.Fatal("expected prereleases to remain enabled after restart on preview channel")
	}
	if untracked := tester.Untracked(); len(untracked) > 0 {
		t.Fatalf("unexpected untracked signal reads on updates tab: %v", untracked)
	}
}

func TestWindowUpdateStatesAndBadges(t *testing.T) {
	dir := t.TempDir()
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	w.updates.enabled.Set(true)
	w.showSettings(settingsTabUpdates)
	flush()

	w.updates.release.Set(&mygo.Update{Version: "0.2.0"})
	w.updates.phase.Set(updateAvailable)
	flush()
	if !tester.HasText("发现新版本 v0.2.0") {
		t.Fatal("expected updates tab to display available version")
	}
	if !tester.HasExactText("新版本") {
		t.Fatal("expected sidebar badge for available update")
	}
	if _, ok := tester.AccessNamed("下载"); !ok {
		t.Fatal("expected Download primary button when update is available")
	}

	// Switch to About tab and verify clicking anywhere on the update banner opens Updates
	if err := tester.Click("关于"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !tester.HasText("发现新版本 v0.2.0") {
		t.Fatal("expected about tab to show available update banner")
	}
	if err := tester.Click("发现新版本 v0.2.0"); err != nil {
		t.Fatal(err)
	}
	flush()
	if w.settings.activeTab.Peek() != settingsTabUpdates {
		t.Fatalf("expected clicking update banner row to open updates tab, got %q", w.settings.activeTab.Peek())
	}

	// Installed update switches CTA and badge to restart state
	w.updates.phase.Set(updateReady)
	flush()
	if !tester.HasText("新版本 v0.2.0 已就绪") {
		t.Fatal("expected installed update status text")
	}
	if !tester.HasExactText("待重启") {
		t.Fatal("expected sidebar badge to reflect restart-ready update")
	}
	if button, ok := tester.AccessNamed("重启并更新"); !ok || button.Disabled {
		t.Fatal("expected enabled Restart to Update button once installed")
	}

	// Rollback notice banner
	w.updates.rolledBackVersion.Set("0.1.9")
	flush()
	if !tester.HasText("版本 v0.1.9 启动失败") {
		t.Fatal("expected rollback warning banner when rolledBackVersion is set")
	}
	if untracked := tester.Untracked(); len(untracked) > 0 {
		t.Fatalf("unexpected untracked signal reads: %v", untracked)
	}
}

func TestWindowSettingsSwitchRowFullClickAndKeyboard(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	w.showSettings(settingsTabPrivacy)
	flush()

	// Click directly on the left title text rather than only the switch track.
	if err := tt.Click(locales.ShareVersion()); err != nil {
		t.Fatal(err)
	}
	flush()
	if !w.settings.shareClientInfo.Peek() {
		t.Fatal("clicking switch row label must toggle setting")
	}

	// Keyboard Space toggles the focused full-row switch.
	if err := tt.Focus(locales.ShareRealVersion()); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeySpace)
	flush()
	if w.settings.shareClientInfo.Peek() {
		t.Fatal("pressing Space on focused switch row must toggle setting")
	}
	if untracked := tt.Untracked(); len(untracked) > 0 {
		t.Fatalf("unexpected untracked signal reads: %v", untracked)
	}
	if static := tt.StaticEffects(); len(static) > 0 {
		t.Fatalf("unexpected static effects: %v", static)
	}
}

func TestWindowComposerImageBusyPreservesEditorBounds(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected}), nil)
	before, ok := tt.AccessNamed(locales.SendMessage())
	if !ok {
		t.Fatal("missing chat editor")
	}
	w.imageBusy.Set(true)
	flush()
	after, ok := tt.AccessNamed(locales.SendMessage())
	if !ok {
		t.Fatal("missing chat editor while busy")
	}
	if before.Bounds != after.Bounds {
		t.Fatalf("editor bounds changed when imageBusy changed: before=%+v after=%+v", before.Bounds, after.Bounds)
	}
}

func TestWindowAboutPage(t *testing.T) {
	dir := t.TempDir()
	version := mygo.App.Version()
	mygo.App.SetVersion("1.2.3")
	defer mygo.App.SetVersion(version)

	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	w.showSettings(settingsTabAbout)
	flush()

	if !tester.HasText("v1.2.3") || !tester.HasText(platformSummary()) {
		t.Fatal("expected about tab to show version and platform details")
	}

	if err := tester.Click("复制信息"); err != nil {
		t.Fatal(err)
	}
	flush()
	clip := tester.Clipboard()
	if !strings.Contains(clip, "MyGoSpeak v1.2.3") || !strings.Contains(clip, "Platform: ") || !strings.Contains(clip, "Runtime: Go ") {
		t.Fatalf("unexpected copied client info: %q", clip)
	}
	if !tester.HasText("已复制版本信息") {
		t.Fatal("expected copy confirmation toast")
	}

	if err := tester.Click("GitHub 仓库"); err != nil {
		t.Fatal(err)
	}
	if err := tester.Click("反馈问题"); err != nil {
		t.Fatal(err)
	}
	flush()
	urls := tester.OpenedURLs()
	if len(urls) < 2 || urls[0] != repoURL || urls[1] != repoIssuesURL {
		t.Fatalf("unexpected opened URLs: %v", urls)
	}

	if err := tester.Click("开源许可"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !tester.HasText("teamspeak-go") || tester.HasText("复制信息") {
		t.Fatal("expected credits to replace the overview")
	}
	if err := tester.Click("媒体组件源码与补丁（所有平台）"); err != nil {
		t.Fatal(err)
	}
	flush()
	if err := tester.Click("FFmpeg"); err != nil {
		t.Fatal(err)
	}
	urls = tester.OpenedURLs()
	if len(urls) != 3 || !strings.HasPrefix(urls[2], "https://github.com/FFmpeg/FFmpeg/") {
		t.Fatalf("unexpected FFmpeg source URL: %v", urls)
	}
	if err := tester.Click("媒体组件源码与补丁（所有平台）"); err != nil {
		t.Fatal(err)
	}
	flush()
	ffmpeg, license := "FFmpeg · LGPLv2.1", lgpl21
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		ffmpeg, license = "FFmpeg · GPLv3", gpl3
	}
	for title, included := range map[string]bool{
		"x264 · GPLv3":                       runtime.GOOS != "darwin",
		"dav1d · BSD-2-Clause":               true,
		"x265 · GPLv3":                       runtime.GOOS == "linux",
		"SVT-AV1 · BSD-3-Clause-Clear / AOM": runtime.GOOS == "linux",
	} {
		if tester.HasExactText(title) != included {
			t.Fatalf("unexpected license visibility for %s on %s", title, runtime.GOOS)
		}
	}
	for _, item := range []struct{ title, text string }{
		{"DeepFilterNet · MIT", deepFilterLicense},
		{"Opus · BSD-3-Clause", opusLicense},
		{ffmpeg, license},
	} {
		if err := tester.Click(item.title); err != nil {
			t.Fatal(err)
		}
		flush()
		if !tester.HasExactText(item.text) {
			t.Fatalf("missing full license for %s", item.title)
		}
		if err := tester.Click(item.title); err != nil {
			t.Fatal(err)
		}
		flush()
	}
	if len(tester.OpenedURLs()) != len(urls) {
		t.Fatal("reading licenses should not open a browser")
	}
	if err := tester.Click("概览"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !tester.HasText("复制信息") {
		t.Fatal("expected to return to the overview")
	}
	if untracked := tester.Untracked(); len(untracked) > 0 {
		t.Fatalf("unexpected untracked signal reads on about tab: %v", untracked)
	}
}

func TestWindowClientInfoPrivacy(t *testing.T) {
	const toggle = "共享真实系统和客户端版本"
	dir := t.TempDir()
	version := mygo.App.Version()
	mygo.App.SetVersion("1.2.3")
	defer mygo.App.SetVersion(version)

	t.Run("enable", func(t *testing.T) {
		svc := newFakeSessionService(teamspeak.ServerSnapshot{})
		w, tester, flush := newTestHarnessWithStores(t, svc, newTestStores(dir))
		w.showSettings(settingsTabAccount)
		flush()
		if err := tester.Click("隐私"); err != nil {
			t.Fatal(err)
		}
		if tester.Checked(toggle) || svc.clientInfo != "" {
			t.Fatal("client info sharing must be off by default")
		}
		if err := tester.Click(toggle); err != nil {
			t.Fatal(err)
		}
		flush()
		if !tester.Checked(toggle) || svc.clientInfo != "MyGoSpeak 1.2.3" {
			t.Fatalf("shared client info = %q", svc.clientInfo)
		}
	})

	svc := newFakeSessionService(teamspeak.ServerSnapshot{})
	stores := newTestStores(dir)
	w, tester, flush := newTestHarnessWithStores(t, svc, stores)
	w.showSettings(settingsTabPrivacy)
	flush()
	if !tester.Checked(toggle) || svc.clientInfo != "MyGoSpeak 1.2.3" {
		t.Fatal("client info sharing did not survive restart")
	}
	if err := tester.Click(toggle); err != nil {
		t.Fatal(err)
	}
	flush()
	if cfg, err := stores.Config.Load(); err != nil || cfg.Privacy.ShareClientInfo || svc.clientInfo != "" {
		t.Fatalf("opt-out: saved=%t, info=%q, err=%v", cfg.Privacy.ShareClientInfo, svc.clientInfo, err)
	}
}

func TestWindowPublishesAccountForEachVoiceConnection(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{})
	published := make(chan uint64, 4)
	svc.publishProfile = func(_ context.Context, _, connection uint64, _, _ string) error {
		published <- connection
		return nil
	}
	w, _, flush := newTestHarness(t, svc, nil)
	w.account.user.Set(&myteamspeak.Account{Name: "Alice"})
	w.account.base.Set(&myteamspeak.Snapshot{})
	snap := teamspeak.ServerSnapshot{SessionGen: 1, ConnectionID: 1, SelfID: 3, Status: ts.StatusConnected}
	svc.publish(snap)
	flush()
	snap.ShareAccount = true
	for _, connection := range []uint64{1, 2} {
		snap.ConnectionID = connection
		svc.publish(snap)
		flush()
		svc.publish(snap)
		waitForUI(t, flush, "account profile", func() bool { return len(published) != 0 })
		if got := <-published; got != connection {
			t.Fatalf("published for connection %d, want %d", got, connection)
		}
	}
}

func TestWindowSettingsPanelFadesOnClose(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	w.SetAudioControls(&fakeAudioService{})
	w.showSettings(settingsTabVoice)
	flush()
	tt.Advance(time.Second)
	button, ok := tt.Find(locales.TestMic())
	if !ok {
		t.Fatal("missing microphone test button")
	}
	buttonFill := func() uint8 { return tt.Image().RGBAAt(int(button.X+8), int(button.Center().Y)).R }
	open := buttonFill()
	tt.Key(0, ui.KeyEscape)
	tt.Advance(quickMotion.Duration / 2)
	closing := buttonFill()
	tt.Advance(quickMotion.Duration)
	closed := buttonFill()
	if closing <= min(open, closed) || closing >= max(open, closed) {
		t.Fatalf("settings content did not fade with the backdrop: %d → %d → %d", open, closing, closed)
	}
}

func TestWindowSettingsContentAlignment(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	bounds := func(label string) ui.Rect {
		t.Helper()
		r, ok := tt.Find(label)
		if !ok {
			t.Fatalf("missing %q", label)
		}
		return r
	}
	for _, width := range []float32{1120, 900} {
		tt.Resize(width, 720)
		w.showSettings(settingsTabAccount)
		flush()
		tt.Advance(time.Second)
		field := bounds(locales.Email())
		w.showSettings(settingsTabPrivacy)
		flush()
		label, toggle := bounds(locales.ShareVersion()), bounds(locales.ShareRealVersion())
		if label.X != field.X || toggle.X+toggle.W != field.X+field.W {
			t.Errorf("width %v: privacy row %v..%v, account field %v..%v", width, label.X, toggle.X+toggle.W, field.X, field.X+field.W)
		}
		w.showSettings(settingsTabDebug)
		flush()
		if x := bounds(locales.Server()).X; x != field.X {
			t.Errorf("width %v: diagnostics start at %v, account field at %v", width, x, field.X)
		}
	}
}

func TestWindowSettingsSearch(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	w.showSettings(settingsTabAbout)
	flush()
	if err := tt.Click("搜索设置"); err != nil {
		t.Fatal(err)
	}
	tt.Type("lufs")
	if !tt.HasExactText("音频与外观") || tt.HasExactText("应用") || tt.HasExactText("提示音") {
		t.Fatalf("unexpected settings groups for LUFS: %q", tt.Texts())
	}
	if err := tt.Click("语音和音频"); err != nil {
		t.Fatal(err)
	}
	if w.settings.activeTab.Peek() != settingsTabVoice {
		t.Fatal("filtered item did not open voice settings")
	}

	for _, tag := range []string{"en", "zh-Hans"} {
		tt.SetLocale(tag)
		w.settings.searchQuery.Set(locales.StreamStats())
		flush()
		if !tt.HasExactText(locales.Debug()) {
			t.Errorf("searching for %q did not find diagnostics", locales.StreamStats())
		}
	}
}

func TestWindowLanguage(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	w.showSettings(settingsTabAppearance)
	flush()
	for _, test := range []struct{ tag, language, sounds, volume string }{
		{"en", "Language", "Sounds", "Master volume"},
		{"zh-Hans", "语言", "提示音", "总音量"},
	} {
		tt.SetLocale(test.tag)
		if tt.HasExactText("English") || tt.HasExactText("简体中文") {
			t.Fatal("language options visible before opening dropdown")
		}
		if err := tt.Click(test.language); err != nil {
			t.Fatal(err)
		}
		if !tt.HasExactText("English") || !tt.HasExactText("简体中文") {
			t.Fatalf("missing language choices for %s", test.tag)
		}
		tt.Key(0, ui.KeyEscape)
		if err := tt.Click(test.sounds); err != nil {
			t.Fatal(err)
		}
		if !tt.HasExactText(test.volume) {
			t.Fatalf("missing %q", test.volume)
		}
		w.showSettings(settingsTabAppearance)
		flush()
	}
}

func TestWindowLanguagePersistsAcrossRemount(t *testing.T) {
	stores := newTestStores(t.TempDir())
	w, tt, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), stores)
	tt.SetLocale("zh-Hans")
	w.setLocale = tt.SetLocale
	w.showSettings(settingsTabAppearance)
	flush()

	for _, step := range []struct{ menu, choice, want string }{
		{"语言", "English", "en"},
		{"Language", "简体中文", "zh-Hans"},
		{"语言", "English", "en"},
		{"Language", "System", storage.LanguageSystem},
	} {
		if err := tt.Click(step.menu); err != nil {
			t.Fatal(err)
		}
		if err := tt.Click(step.choice); err != nil {
			t.Fatal(err)
		}
		flush()
		cfg, err := stores.Config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Language != step.want {
			t.Fatalf("after choosing %q: saved %q, want %q", step.choice, cfg.Language, step.want)
		}
	}
}

func TestWindowThemeFollowsSystem(t *testing.T) {
	dir := t.TempDir()
	t.Run("choose", func(t *testing.T) {
		w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
		tester.Resize(1120, 900)
		tester.SetDark(true)
		w.showSettings(settingsTabAppearance)
		flush()
		tester.Advance(400 * time.Millisecond)
		if tester.Checked("启用液态玻璃") {
			t.Fatal("liquid glass should be off by default")
		}
		for _, label := range []string{"启用液态玻璃", "浅色主题 Latte", "深色主题 Mocha", "Teal"} {
			if err := tester.Click(label); err != nil {
				t.Fatal(err)
			}
			flush()
		}
	})
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(dir))
	w.showSettings(settingsTabAppearance)
	flush()
	if !tester.Checked("启用液态玻璃") {
		t.Fatal("liquid glass preference did not survive restart")
	}
	for _, dark := range []bool{true, false, true} {
		tester.SetDark(dark)
		var theme *ui.Theme
		w.dispatch(func() { theme = ui.Current().Theme() })
		flush()
		background, accent := s.Hex("#eff1f5"), s.Hex("#179299")
		if dark {
			background, accent = s.Hex("#1e1e2e"), s.Hex("#94e2d5")
		}
		if theme.Resolve(colorContentBg) != background || theme.Accent != accent {
			t.Fatalf("dark=%t: background=%v accent=%v", dark, theme.Background, theme.Accent)
		}
	}
}

func TestWindowGlassBackdrop(t *testing.T) {
	w, tester, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	tester.SetVibrancy(true)
	check := func(transparent bool) {
		t.Helper()
		flush()
		img := tester.Image()
		sidebar, toolbar, content := img.RGBAAt(120, 400).A, img.RGBAAt(600, 20).A, img.RGBAAt(600, 480).A
		if (sidebar < 255) != transparent || (toolbar < 255) != transparent || content != 255 {
			t.Errorf("transparent=%t: sidebar=%d toolbar=%d content=%d", transparent, sidebar, toolbar, content)
		}
	}
	check(false)
	w.liquidGlass.Set(true)
	check(true)
	tester.SetPreferences(ui.Preferences{ReduceTransparency: true})
	check(false)
	tester.SetPreferences(ui.Preferences{})
	check(true)
	w.liquidGlass.Set(false)
	check(false)
}

func TestWindowPreferencesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	t.Run("save", func(t *testing.T) {
		svc := newFakeSessionService(teamspeak.ServerSnapshot{})
		w, _, flush := newTestHarnessWithStores(t, svc, newTestStores(dir))
		w.themeMode.Set(1)
		w.bookmarksExpanded.Set(false)
		svc.publish(teamspeak.ServerSnapshot{MicrophoneMuted: true, SpeakerMuted: true, Away: true})
		flush()
		w.sidebarWidth.Set(410)
		flush()
	})
	svc := newFakeSessionService(teamspeak.ServerSnapshot{})
	w, _, flush := newTestHarnessWithStores(t, svc, newTestStores(dir))
	flush()
	if w.themeMode.Peek() != 1 || w.bookmarksExpanded.Peek() || w.sidebarWidth.Peek() != 410 {
		t.Fatal("window preferences did not survive restart")
	}
	if snap := svc.Snapshot(); !snap.MicrophoneMuted || !snap.SpeakerMuted || snap.Away {
		t.Fatal("expected only manual mute settings to survive restart")
	}
}

type delayedUnmute struct {
	*teamspeak.Session
	release chan struct{}
}

func (s *delayedUnmute) SetMuteState(ctx context.Context, mic, speaker bool) error {
	if !mic && !speaker {
		<-s.release
	}
	return s.Session.SetMuteState(ctx, mic, speaker)
}

func TestSpeakerMuteSupersedesPendingUnmute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := &delayedUnmute{teamspeak.NewSession(nil), make(chan struct{})}
		if err := svc.SetMuteState(t.Context(), true, false); err != nil {
			t.Fatal(err)
		}
		w := NewWindow(svc, Stores{}, func(func()) {})
		defer w.Close()
		w.setMicrophoneMuted(false)
		synctest.Wait()
		w.setSpeakerMuted(true)
		synctest.Wait()
		if !svc.Snapshot().SpeakerMuted {
			t.Error("speaker mute blocked behind pending unmute")
		}
		close(svc.release)
		synctest.Wait()
		if !svc.Snapshot().SpeakerMuted {
			t.Error("late unmute reopened the microphone")
		}
	})
}

func TestWindowSpeakerMuteDoesNotPersistAsManualMute(t *testing.T) {
	stores := newTestStores(t.TempDir())
	w, tt, flush := newTestHarnessWithStores(t, teamspeak.NewSession(nil), stores)
	if err := tt.Click("静音"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "speaker muted", func() bool { return w.snapshot.Peek().SpeakerMuted })
	if _, ok := tt.Find("取消闭麦"); !ok || !w.outgoingMuted() {
		t.Fatal("speaker mute did not mute the microphone")
	}
	st, err := stores.State.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !st.SpeakerMuted || st.MicrophoneMuted {
		t.Fatalf("saved speaker=%v, manual mic=%v", st.SpeakerMuted, st.MicrophoneMuted)
	}
	if err := tt.Click("取消闭麦"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "speaker restored", func() bool { return !w.snapshot.Peek().SpeakerMuted })
	tt.Advance(time.Second)
	if w.outgoingMuted() || w.speakerMuted.Peek() || tt.Animating() {
		t.Fatal("unmuting did not settle with both controls on")
	}
}

func TestWindowEmptyStateAndConnectFlow(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	bookmarks := storage.NewProfileStore(t.TempDir(), nil)

	win, tester, flush := newTestHarness(t, svc, bookmarks)

	if _, ok := tester.Find("连接服务器"); !ok {
		t.Fatalf("expected empty state connect button")
	}

	if err := tester.Click("连接服务器"); err != nil {
		t.Fatalf("click connect button: %v", err)
	}
	if !win.connectForm.open.Peek() {
		t.Fatalf("expected connect modal to open")
	}

	win.connectForm.address.Set("127.0.0.1:9987")
	win.connectForm.nickname.Set("Alice")
	win.connectForm.name.Set("My Server")
	flush()

	if err := tester.Click("连接"); err != nil {
		t.Fatalf("click submit connect: %v", err)
	}

	select {
	case <-svc.connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Connect call")
	}
	flush()

	svc.mu.Lock()
	calls := len(svc.connectCalls)
	svc.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected 1 Connect call, got %d", calls)
	}

	profile, err := bookmarks.Load()
	saved := profile.Bookmarks
	if err != nil {
		t.Fatalf("load saved bookmarks: %v", err)
	}
	if len(saved) != 1 || saved[0].Name != "My Server" {
		t.Fatalf("expected bookmark saved, got %+v", saved)
	}
}

func TestServerWelcomeLink(t *testing.T) {
	tt := ui.NewTester(func() {
		renderServerWelcome("Welcome to TeamSpeak, check [URL]www.teamspeak.com[/URL] for latest information", serverLinkOpener())
	}, 540, 200)
	defer tt.Close()
	link, ok := tt.AccessByRole(ui.RoleLink, "www.teamspeak.com")
	if !ok || tt.HasText("[URL]") {
		t.Fatalf("default server welcome: %v", tt.Texts())
	}
	tt.ClickAt(link.Bounds.Center())
	if urls := tt.OpenedURLs(); len(urls) != 1 || urls[0] != "https://www.teamspeak.com" {
		t.Fatalf("welcome link opened %v", urls)
	}
}

func TestServerWelcomeStyleAndBannerURL(t *testing.T) {
	var st welcomeStyle
	st.apply("size=+2")
	st.apply("size=invalid")
	if got := st.size; got != 21 {
		t.Fatalf("invalid nested size overwrote outer size: %v", got)
	}
	st.apply("/size")
	st.apply("size=18")
	if got := st.size; got != 18 {
		t.Fatalf("numeric size = %v, want 18", got)
	}
	st.apply("size=999")
	if got := st.size; got != 42 {
		t.Fatalf("clamped max size = %v, want 42", got)
	}
	st.apply("color=#1574db")
	st.apply("color=notacolor")
	if got := st.color; !got.IsSet() {
		t.Fatal("invalid nested color cleared outer color")
	}

	if got := serverBannerURL("https://cdn.example.org/banner.png"); got != "https://cdn.example.org/banner.png" {
		t.Fatalf("valid https banner rejected: %q", got)
	}
	for _, bad := range []string{
		"http://cdn.example.org/banner.png",
		"https://localhost/banner.png",
		"https://127.0.0.1/banner.png",
		"https://192.168.1.10/banner.png",
		"https://[::1]/banner.png",
		"https://[::ffff:127.0.0.1]/banner.png",
		"https://100.64.0.5/banner.png",
		"https://169.254.1.1/banner.png",
		"https://user:pass@cdn.example.org/banner.png",
	} {
		if got := serverBannerURL(bad); got != "" {
			t.Fatalf("unsafe banner URL accepted: %q -> %q", bad, got)
		}
	}
}

type bannerSession struct {
	*fakeSessionService
	requests chan string
}

func (s *bannerSession) DownloadServerBanner(ctx context.Context, gen, connection uint64, channel ts.ChannelID, path string) ([]byte, error) {
	if gen != 1 || connection != 2 || channel != 9 {
		return nil, teamspeak.ErrStaleSession
	}
	select {
	case s.requests <- path:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.channelImage, nil
}

func TestServerBannerRefreshAndLink(t *testing.T) {
	snap := teamspeak.ServerSnapshot{SessionGen: 1, ConnectionID: 2, Status: ts.StatusConnected, SelfChannelID: 7, Address: "voice.example.org"}
	interval := time.Second
	mode := ts.BannerModeAdjustKeepAspect
	snap.View.Server = tsclient.ViewServer{
		BannerImageURL: "ts3image://a%20b.png?channel=9&path=/images&server=untrusted",
		BannerURL:      "example.org/banner?token=secret", BannerMode: &mode, BannerInterval: &interval,
	}
	svc := &bannerSession{newFakeSessionService(snap), make(chan string, 4)}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	svc.channelImage = buf.Bytes()
	_, tt, flush := newTestHarness(t, svc, nil)
	if err := tt.Click(snap.ServerTitle()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "banner", func() bool { _, ok := tt.Find(locales.ServerWebsite()); return ok })
	if path := <-svc.requests; path != "/images/a b.png" {
		t.Fatalf("wrong banner file %q", path)
	}
	tt.Advance(50 * time.Second)
	if len(svc.requests) > 0 {
		t.Fatal("banner refreshed before the minimum interval")
	}
	tt.Advance(11 * time.Second)
	waitForUI(t, flush, "banner refreshed", func() bool { return len(svc.requests) > 0 })
	if err := tt.Click(locales.ServerWebsite()); err != nil || !tt.HasText("https://example.org") || tt.HasText("token=") {
		t.Fatalf("banner link confirmation: %v %v", err, tt.Texts())
	}
	if err := tt.Click(locales.OpenExternalLink()); err != nil || !slices.Equal(tt.OpenedURLs(), []string{"https://example.org/banner?token=secret"}) {
		t.Fatalf("banner link did not preserve its destination: %v", err)
	}
}

func TestServerMixedNotice(t *testing.T) {
	tt := ui.NewTester(func() {
		renderServerWelcome("[color=red][center]Hello[/center][/color]\n[color=green][url=https://example.org][b]Site[/b][/url] ||secret||[/color]\n\n- First\n- Second", serverLinkOpener())
	}, 520, 340)
	defer tt.Close()
	if !tt.HasText("Hello") || tt.HasText(":::") || tt.HasText("[url") || tt.HasText("secret") || !tt.HasText("Second") {
		t.Fatal(tt.Texts())
	}
	if err := tt.Click(locales.FormatReveal()); err != nil || !tt.HasText("secret") {
		t.Fatalf("reveal spoiler: %v %v", err, tt.Texts())
	}
	if err := tt.Click("Site"); err != nil || !tt.HasText(locales.OpenExternalLinkPrompt()) {
		t.Fatalf("nested link: %v %v", err, tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	if len(tt.OpenedURLs()) != 0 {
		t.Fatal("cancelled external link opened")
	}
}

func TestServerStyledMarkdown(t *testing.T) {
	const message = "[color=red]Hello ==hi== H~2~O x^3^[/color]\n\nBefore\n\n`[size=42]`\n\nAfter"
	tt := ui.NewTester(func() { renderServerWelcome(message, serverLinkOpener()) }, 520, 340)
	defer tt.Close()
	before, found := tt.Find("Before")
	after, ok := tt.Find("After")
	if !tt.HasText("Hello hi H2O x3") || !tt.HasText("[size=42]") || !found || !ok || after.H != before.H {
		t.Fatal(tt.Texts(), before, after)
	}
}

func TestServerVariablesCancelledOnSwitch(t *testing.T) {
	snap := teamspeak.ServerSnapshot{SessionGen: 1, ConnectionID: 1, Status: ts.StatusConnected, Address: "voice.example.org"}
	svc := newFakeSessionService(snap)
	cancelled := make(chan struct{})
	svc.serverVariables = func(ctx context.Context, _, connection uint64) (ts.Properties, error) {
		if connection == 1 {
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}
		return ts.Properties{"virtualserver_total_ping": "22"}, nil
	}
	w, tt, flush := newTestHarness(t, svc, nil)
	if err := tt.Click(snap.ServerTitle()); err != nil {
		t.Fatal(err)
	}
	snap.ConnectionID++
	w.applySnapshot(snap)
	flush()
	if err := tt.Click(snap.ServerTitle()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "new connection stats and previous request cancelled", func() bool {
		select {
		case <-cancelled:
			return tt.HasText("22.0 ms") && !tt.HasText(locales.Retry())
		default:
			return false
		}
	})
}

func TestServerVariablesErrorRetryAndHiddenPause(t *testing.T) {
	snap := teamspeak.ServerSnapshot{
		SessionGen: 1, ConnectionID: 1, Status: ts.StatusConnected, SelfChannelID: 7,
		Address: "voice.example.org", ServerUID: "server-uid",
	}
	snap.View.Server = tsclient.ViewServer{Name: "Test Server"}
	var calls sync.Mutex
	count := 0
	svc := newFakeSessionService(snap)
	svc.serverVariables = func(context.Context, uint64, uint64) (ts.Properties, error) {
		calls.Lock()
		count++
		n := count
		calls.Unlock()
		if n == 1 {
			return nil, errors.New("server variables unavailable")
		}
		return ts.Properties{
			"virtualserver_clientsonline":      strconv.Itoa(n + 10),
			"virtualserver_queryclientsonline": "1",
			"virtualserver_uptime":             "3660",
			"virtualserver_total_ping":         "12.0",
			"virtualserver_client_connections": "9",
		}, nil
	}
	w, tt, flush := newTestHarness(t, svc, nil)
	tt.Resize(800, 600)
	w.sidebarWidth.Set(400)
	flush()
	if err := tt.Click(snap.ServerTitle()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "server variables error state", func() bool {
		return tt.HasText("server variables unavailable") && tt.HasText(locales.Retry())
	})
	if err := tt.Click(locales.Retry()); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "server variables retry recovery", func() bool {
		return tt.HasText("12.0 ms") && tt.HasText("9")
	})

	uptime, ok := tt.Find(locales.ServerUptime())
	loss, found := tt.Find(locales.AvgLoss())
	if !ok || !found || loss.Y <= uptime.Y || loss.X != uptime.X {
		t.Fatalf("narrow server stats should use two rows: %v %v", uptime, loss)
	}
	if err := tt.Click(locales.ServerEvents()); err != nil {
		t.Fatal(err)
	}
	if !tt.HasText(locales.ServerUsers("11")) {
		t.Fatal(tt.Texts())
	}
	tt.SetWindowHidden(true)
	flush()
	calls.Lock()
	beforeHidden := count
	calls.Unlock()
	tt.Advance(teamspeak.ConnectionInfoInterval + time.Second)
	flush()
	calls.Lock()
	afterHidden := count
	calls.Unlock()
	if afterHidden != beforeHidden {
		t.Fatalf("hidden window kept polling ServerVariables: %d -> %d", beforeHidden, afterHidden)
	}

	tt.SetWindowHidden(false)
	flush()
	tt.Advance(teamspeak.ConnectionInfoInterval + time.Second)
	waitForUI(t, flush, "online count updated on events tab", func() bool {
		return tt.HasText(locales.ServerUsers("12"))
	})
}

func TestServerEventJumpAvoidsUpdateNotice(t *testing.T) {
	snap := teamspeak.ServerSnapshot{SessionGen: 1, ConnectionID: 1, Status: ts.StatusConnected, Address: "voice.example.org"}
	for i := range 50 {
		snap.Messages = append(snap.Messages, teamspeak.ChatMessage{ID: uint64(i + 1), Target: ts.TextMessageTargetServer, Body: strconv.Itoa(i)})
	}
	w, tt, flush := newTestHarness(t, newFakeSessionService(snap), nil)
	for _, label := range []string{snap.ServerTitle(), locales.ServerEvents()} {
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	tt.Advance(time.Second)
	tt.Scroll(ui.Point{X: 700, Y: 420}, 0, -1600)
	w.updates.phase.Set(updateAvailable)
	flush()
	tt.Advance(time.Second)
	jump, found := tt.Find(locales.JumpToLatest())
	notice, ok := tt.Find(locales.UpdatesFound())
	if !found || !ok || jump.Y+jump.H > notice.Y {
		t.Fatalf("jump button %v obscured by update notice %v", jump, notice)
	}
}

func TestWindowServerNavigation(t *testing.T) {
	encOn := ts.CodecEncryptionModeForcedOn
	encOff := ts.CodecEncryptionModeForcedOff
	hostMode := ts.HostMessageNone
	snap := teamspeak.ServerSnapshot{
		SessionGen: 1, ConnectionID: 1, Status: ts.StatusConnected, SelfChannelID: 7,
		Address: "voice.example.org", ServerUID: "server-uid",
		Messages: []teamspeak.ChatMessage{
			{ID: 1, Target: ts.TextMessageTargetChannel, ChannelID: 7, Body: "channel message"},
			{ID: 2, Target: ts.TextMessageTargetServer, SenderName: "Alice", Body: "server message"},
			{ID: 3, Target: ts.TextMessageTargetServer, Poke: true, Body: "private poke"},
			{ID: 4, Target: ts.TextMessageTargetClient, Body: "private message"},
		},
	}
	snap.View.Server = tsclient.ViewServer{
		Name:                "Test Server",
		CodecEncryptionMode: &encOn,
		HostMessageMode:     &hostMode,
		HostMessage:         "disabled notice",
		WelcomeMessage:      "[center][size=+2][color=#1574db][b]Welcome[/b][/color][/size]\n[url=https://example.org]Server rules[/url][/center]",
		HostButtonTooltip:   "Community Site",
		HostButtonURL:       "https://community.example.org",
		Raw: ts.Properties{
			"virtualserver_version":  "3.13.7",
			"virtualserver_platform": "Linux",
			"virtualserver_created":  "1704067200",
		},
	}
	svc := newFakeSessionService(snap)
	svc.serverVariables = func(context.Context, uint64, uint64) (ts.Properties, error) {
		return ts.Properties{
			"virtualserver_uptime":                         "90061",
			"virtualserver_total_ping":                     "18.5000",
			"virtualserver_total_packetloss_total":         "0.0050",
			"virtualserver_client_connections":             "42",
			"virtualserver_clientsonline":                  "10",
			"virtualserver_queryclientsonline":             "1",
			"virtualserver_needed_identity_security_level": "16",
			"virtualserver_flag_password":                  "1",
		}, nil
	}
	w, tt, flush := newTestHarness(t, svc, nil)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	w.composer.InsertText("channel draft")
	click(snap.ServerTitle())
	if !tt.HasText("Welcome") || tt.HasText("[color") || tt.HasText("[size") || tt.HasText(locales.ConnectMenu()) || tt.HasText("channel message") {
		t.Fatalf("server header should open server info: %v", tt.Texts())
	}
	if tt.HasText("disabled notice") || !tt.HasText("Linux") || !tt.HasText(locales.ServerEncryptionOn()) {
		t.Fatalf("missing static server details: %v", tt.Texts())
	}
	waitForUI(t, flush, "live server variables", func() bool {
		return tt.HasText(locales.ServerUsers("9")) && tt.HasText("18.5 ms") && tt.HasText("0.5%") && tt.HasText("42") && tt.HasText("16") && tt.HasText(locales.Enabled())
	})
	click(locales.ServerWebsite())
	if len(tt.OpenedURLs()) != 0 || !tt.HasText("https://community.example.org") {
		t.Fatal("untrusted website did not prompt before opening")
	}
	click(locales.OpenExternalLink())
	if urls := tt.OpenedURLs(); len(urls) != 1 || urls[0] != "https://community.example.org" {
		t.Fatalf("website row opened %v", urls)
	}
	if tt.HasText(locales.Secure()) || tt.HasText(locales.Insecure()) {
		t.Fatalf("ordinary encrypted server should remain unbadged: %v", tt.Texts())
	}
	snap.View.Server.CodecEncryptionMode = &encOff
	snap.View.Revision++
	svc.publish(snap)
	flush()
	if !tt.HasText(locales.Insecure()) {
		t.Fatalf("unencrypted server should show warning badge: %v", tt.Texts())
	}
	beforeUID, ok := tt.Find(locales.UniqueId())
	if !ok {
		t.Fatal("missing unique id row")
	}
	copyAddress := locales.Copy() + " " + locales.ServerAddress()
	copyUID := locales.Copy() + " " + locales.UniqueId()
	if err := tt.Hover(copyAddress); err != nil {
		t.Fatal(err)
	}
	if afterUID, ok := tt.Find(locales.UniqueId()); !ok || afterUID != beforeUID {
		t.Fatalf("hover shifted adjacent row: %+v -> %+v", beforeUID, afterUID)
	}
	click(locales.ServerAddress())
	if got := tt.Clipboard(); got != "" {
		t.Fatalf("clicking address label should not copy: %q", got)
	}
	click(copyAddress)
	if got := tt.Clipboard(); got != "voice.example.org" {
		t.Fatalf("clicking address copy button copied %q", got)
	}
	if err := tt.Focus(copyUID); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	if got := tt.Clipboard(); got != "server-uid" {
		t.Fatalf("keyboard activating unique id copy button copied %q", got)
	}
	click("Server rules")
	click(locales.OpenExternalLink())
	if urls := tt.OpenedURLs(); len(urls) != 2 || urls[1] != "https://example.org" {
		t.Fatalf("welcome link opened %v", urls)
	}
	click(locales.ServerEvents())
	if !tt.HasText("server message") || tt.HasText("private") || tt.HasText("channel message") {
		t.Fatalf("unexpected server events: %v", tt.Texts())
	}
	snap.Messages = append(snap.Messages, teamspeak.ChatMessage{ID: 5, Target: ts.TextMessageTargetServer, System: true, Body: "new event"})
	svc.publish(snap)
	flush()
	if !tt.HasText("new event") {
		t.Fatal("missing live server event")
	}
	click(locales.BackToChat())
	if !tt.HasText("channel message") || tt.HasText("server message") || w.composer.Text().String() != "channel draft" {
		t.Fatal("returning to the channel lost its messages or draft")
	}
	if err := tt.RightClick(snap.ServerTitle()); err != nil {
		t.Fatal(err)
	}
	if !tt.HasText(locales.ConnectMenu()) || w.serverOpen.Peek() {
		t.Fatal("right-click should open only the server menu")
	}
	tt.Key(0, ui.KeyEscape)
	click(locales.SwitchServer())
	if !tt.HasText(locales.ConnectMenu()) || w.serverOpen.Peek() {
		t.Fatal("server switcher should open only the server menu")
	}
	tt.Key(0, ui.KeyEscape)
	click(snap.ServerTitle())
	snap.SelfChannelID++
	svc.publish(snap)
	flush()
	if _, ok := tt.Find(locales.SendMessage()); !ok {
		t.Fatal("joining a channel did not return to chat")
	}
}

func TestWindowChatAndVoiceControls(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		Address:  "127.0.0.1:9987",
		Nickname: "Alice",
		Status:   ts.StatusConnected,
		Messages: []teamspeak.ChatMessage{
			{
				ID:         1,
				Target:     ts.TextMessageTargetChannel,
				SenderName: "Bob",
				Body:       "欢迎加入频道",
				SentAt:     time.Now(),
			},
		},
	})

	win, tester, flush := newTestHarness(t, svc, nil)

	if _, ok := tester.Find("欢迎加入频道"); !ok {
		t.Fatalf("expected existing channel message to render")
	}

	win.composer.InsertText("你好 TeamSpeak")
	flush()
	if err := tester.Click("发送"); err != nil {
		t.Fatalf("click send: %v", err)
	}

	select {
	case <-svc.sentCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SendMessage")
	}
	flush()

	svc.mu.Lock()
	if len(svc.sentMessages) != 1 || svc.sentMessages[0].body != "你好 TeamSpeak" || svc.sentMessages[0].target != ts.TextMessageTargetChannel {
		t.Fatalf("unexpected sent messages: %+v", svc.sentMessages)
	}
	svc.mu.Unlock()

	if _, ok := tester.Find("你好 TeamSpeak"); !ok {
		t.Fatalf("expected sent message to appear in chat list")
	}

	afkBefore, ok := tester.Find("设为离开")
	if !ok {
		t.Fatal("missing AFK control")
	}
	if err := tester.Click("闭麦"); err != nil {
		t.Fatalf("click mic toggle: %v", err)
	}
	select {
	case <-svc.muteCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mic mute")
	}
	flush()

	if err := tester.Click("静音"); err != nil {
		t.Fatalf("click speaker toggle: %v", err)
	}
	select {
	case <-svc.muteCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for speaker mute")
	}
	flush()
	if after, ok := tester.Find("设为离开"); !ok || after != afkBefore {
		t.Fatalf("mute controls moved AFK from %v to %v", afkBefore, after)
	}

	if snap := svc.Snapshot(); !snap.MicrophoneMuted || !snap.SpeakerMuted {
		t.Fatal("speaker mute lost manual mic preference")
	}

	if _, ok := tester.Find("显示检查器"); ok {
		t.Fatalf("must not render removed right-hand inspector toggle")
	}
}

type fakeAudioService struct {
	transmission   string
	mu             sync.Mutex
	settings       storage.AudioConfig
	stats          audioengine.Stats
	diagnostics    bool
	inputs         []audioengine.Device
	inputSnapshots [][]audioengine.Device
	inputDelay     time.Duration
	inputCalls     int
	outputs        []audioengine.Device
	applyErr       error
	applyErrOnce   bool
	applyBlockCh   chan struct{}
	applyStarted   chan struct{}

	appliedCh    chan storage.AudioConfig
	audioApps    []audioengine.AudioApp
	audioAppsErr error
	appAudioID   string
	appLoadedCh  chan struct{}
	appStartedCh chan string
	appStoppedCh chan struct{}
	startBlockCh chan struct{}
	appAudioCb   func(string)
}

func (f *fakeAudioService) InputDevices() ([]audioengine.Device, error) {
	f.mu.Lock()
	delay := f.inputDelay
	idx := f.inputCalls
	f.inputCalls++
	var inputs []audioengine.Device
	if len(f.inputSnapshots) > 0 {
		if idx >= len(f.inputSnapshots) {
			idx = len(f.inputSnapshots) - 1
		}
		inputs = f.inputSnapshots[idx]
	} else {
		inputs = f.inputs
	}
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if len(inputs) > 0 {
		return inputs, nil
	}
	return []audioengine.Device{{ID: "mic-1", Name: "USB Mic", IsDefault: true}}, nil
}

func (f *fakeAudioService) OutputDevices() ([]audioengine.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.outputs) > 0 {
		return f.outputs, nil
	}
	return []audioengine.Device{{ID: "spk-1", Name: "Headset", IsDefault: true}}, nil
}

func (f *fakeAudioService) Settings() storage.AudioConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settings
}

func (f *fakeAudioService) ApplySettings(s storage.AudioConfig) error {
	f.mu.Lock()
	started := f.applyStarted
	block := f.applyBlockCh
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		<-block
	}
	f.mu.Lock()
	if f.applyErr != nil {
		err := f.applyErr
		if f.applyErrOnce {
			f.applyErr = nil
			f.applyErrOnce = false
		}
		f.mu.Unlock()
		return err
	}
	f.settings = s
	f.mu.Unlock()
	select {
	case f.appliedCh <- s:
	default:
	}
	return nil
}

func (f *fakeAudioService) MonitorMicrophone(ctx context.Context, level func(float64)) error {
	level(-12)
	<-ctx.Done()
	return nil
}
func (f *fakeAudioService) SetDiagnostics(enabled bool) error {
	f.diagnostics = enabled
	return nil
}
func (f *fakeAudioService) Stats() (audioengine.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats, nil
}

func (f *fakeAudioService) AudioApps() ([]audioengine.AudioApp, error) {
	f.mu.Lock()
	apps := append([]audioengine.AudioApp(nil), f.audioApps...)
	err := f.audioAppsErr
	ch := f.appLoadedCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return apps, err
}

func (f *fakeAudioService) StartAppAudio(appID string) error {
	f.mu.Lock()
	block := f.startBlockCh
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	f.mu.Lock()
	f.appAudioID = appID
	ch := f.appStartedCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- appID:
		default:
		}
	}
	return nil
}

func (f *fakeAudioService) StopAppAudio() error {
	f.mu.Lock()
	f.appAudioID = ""
	ch := f.appStoppedCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return nil
}

func (f *fakeAudioService) AppAudioState() (string, float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appAudioID, f.settings.AppAudioVolume
}

func (f *fakeAudioService) SetTransmission(mode string)                              { f.transmission = mode }
func (f *fakeAudioService) SetPTT(bool, time.Duration)                               {}
func (f *fakeAudioService) SetVoiceNotifications(bool, func(uint64, uint64, string)) {}
func (f *fakeAudioService) SetAppAudioCallback(fn func(string)) {
	f.mu.Lock()
	f.appAudioCb = fn
	f.mu.Unlock()
}

func TestNotificationSounds(t *testing.T) {
	seen := map[string]bool{}
	for _, group := range soundGroups {
		for _, effect := range group.items {
			if seen[effect.id] {
				t.Fatalf("duplicate notification: %s", effect.id)
			}
			seen[effect.id] = true
			sound, err := decodeSound(soundFor(effect.id).clip)
			if err != nil || sound.Duration() <= 0 {
				t.Fatalf("decode %s: %v", effect.id, err)
			}
		}
	}
	dir := t.TempDir()
	stores := newTestStores(dir)
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected, SelfID: 1}
	svc := newFakeSessionService(snap)
	w, tester, flush := newTestHarnessWithStores(t, svc, stores)
	var played []string
	w.sounds.play = func(id string) { played = append(played, id) }
	w.showSettings(settingsTabSounds)
	flush()
	if !tester.HasExactText("100%") {
		t.Fatal("expected default sound volume of 100%")
	}
	if err := tester.Focus("提示音音量"); err != nil {
		t.Fatal(err)
	}
	tester.Key(0, ui.KeyHome)
	tester.Advance(300 * time.Millisecond)
	restored, tt, render := newTestHarnessWithStores(t, newFakeSessionService(snap), newTestStores(dir))
	restored.showSettings(settingsTabSounds)
	render()
	if !tt.HasExactText("0%") {
		t.Fatal("muted sound volume was not restored")
	}
	tester.Key(0, ui.KeyEnd)
	if !tester.HasExactText("150%") {
		t.Fatal("expected maximum sound volume of 150%")
	}
	click := func(label string) error {
		if err := tester.Focus(label); err != nil {
			return err
		}
		tester.Advance(300 * time.Millisecond)
		return tester.Click(label)
	}
	for _, label := range []string{"启用麦克风静音提示音", "预览麦克风静音"} {
		if err := click(label); err != nil {
			t.Fatal(err)
		}
	}
	for _, label := range []string{"语音连接成功", "语音连接断开", "成员加入当前频道", "成员离开当前频道", "观众加入直播", "观众离开直播"} {
		if _, ok := tester.Find(label + "播放方式"); !ok {
			t.Errorf("missing notification selector for %s", label)
		}
	}
	preview, _ := tester.Find("预览麦克风静音")
	tester.Scroll(preview.Center(), 0, 240)
	if err := click("语音连接成功播放方式"); err != nil {
		t.Fatal(err)
	}
	if !tester.HasExactText("关闭") || !tester.HasExactText("提示音") || !tester.HasExactText("语音播报") {
		t.Fatal("expected off, sound and speech choices")
	}
	var spoken []string
	w.sounds.speak = func(_, text string, _ bool) { spoken = append(spoken, text) }
	for _, label := range []string{"语音播报", "预览语音连接成功"} {
		if err := tester.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(spoken, []string{"已连接到游戏大厅"}) {
		t.Fatalf("speech preview: %v", spoken)
	}
	snap.MicrophoneMuted = true
	snap.Messages = []teamspeak.ChatMessage{{ID: 1, SenderID: 1}, {ID: 2, System: true}}
	svc.publish(snap)
	flush()
	snap.Messages = append(snap.Messages, teamspeak.ChatMessage{ID: 3, SenderID: 2, Body: "hello"})
	svc.publish(snap)
	flush()
	snap.MicrophoneMuted = false
	svc.publish(snap)
	flush()
	if !slices.Equal(played, []string{"mute", "message1", "unmute"}) {
		t.Fatalf("unexpected sounds: %v", played)
	}
	cfg, err := stores.Config.Load()
	if err != nil || !slices.Contains(cfg.Sounds.Disabled, "mute") {
		t.Fatalf("disabled sounds: %v, %v", cfg.Sounds.Disabled, err)
	}
	restarted, _, _ := newTestHarnessWithStores(t, newFakeSessionService(snap), newTestStores(dir))
	restarted.sounds.speak = w.sounds.speak
	snap.View.Server.Name = "测试服"
	restarted.sounds.event("reconnect", snap.View.Server.Name)
	if !slices.Equal(spoken, []string{"已连接到游戏大厅", "已连接到测试服"}) {
		t.Fatalf("speech after restart: %v", spoken)
	}
}

func TestChannelSpeech(t *testing.T) {
	w, _, _ := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	fx := &w.sounds
	fx.spoken.Replace("user_join", "user_leave")
	var spoken []string
	fx.speak = func(_, text string, _ bool) { spoken = append(spoken, text) }
	w.deliverNotifications(teamspeak.ServerSnapshot{}, []teamspeak.Notification{
		{Kind: "user_leave", Name: "小明"}, {Kind: "user_leave", Name: "Alex"}, {Kind: "user_join", Name: "Alice"}, {Kind: "user_join", Name: "小白"},
	})
	if !slices.Equal(spoken, []string{"小明离开当前频道", "Alex离开当前频道", "Alice进入当前频道", "小白进入当前频道"}) {
		t.Fatalf("speech: %v", spoken)
	}
}

func TestWindowTransmissionModes(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	stores := newTestStores(t.TempDir())
	win, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), stores)
	click := func(label string) {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatal(err)
		}
		flush()
	}
	click("音频设置")
	click("语音传输模式")
	click("按键说话")
	if tester.HasText("按住快捷键说话") || tester.HasExactText(locales.PttUnavailable()) {
		t.Fatal("unnecessary shortcut hint")
	}
	win.ptt.status.Set(pttStatus{err: hotkey.ErrUnsupported})
	flush()
	if !tester.HasExactText("当前桌面不支持全局快捷键") || tester.HasExactText(locales.Retry()) {
		t.Fatal("expected only the unsupported desktop hint")
	}
	win.ptt.status.Set(pttStatus{err: hotkey.ErrPermission})
	flush()
	if tester.HasExactText(locales.PttUnavailable()) || tester.HasExactText(locales.PttPermission()) || !tester.HasExactText(locales.Retry()) {
		t.Fatal("expected a retry button without inline error text")
	}
	win.ptt.status.Set(pttStatus{})
	flush()
	if delay, ok := tester.AccessByRole(ui.RoleSlider, "松开延迟"); !ok || delay.Now != 200 {
		t.Fatalf("release delay: %+v", delay)
	}
	click("设置快捷键")
	if !win.ptt.recording.Peek() {
		t.Fatal("not recording")
	}
	click("取消")
	if win.ptt.recording.Peek() {
		t.Fatal("cancel did not stop recording")
	}
	click("设置快捷键")
	tester.SetWindowActive(false)
	flush()
	tester.SetWindowActive(true)
	flush()
	if win.ptt.recording.Peek() {
		t.Fatal("still recording")
	}
	click("语音传输模式")
	click("持续传输")
	if _, ok := tester.Find("松开延迟"); ok || tester.HasText("麦克风未静音时") {
		t.Fatal("unexpected PTT controls")
	}
	cfg, err := stores.Config.Load()
	if err != nil || cfg.Transmission.Mode != storage.TransmitContinuous {
		t.Fatalf("config: %+v, %v", cfg.Transmission, err)
	}
}

func TestWindowAudioSettingsModalTogglesDSP(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Alice"})
	audioSvc := &fakeAudioService{
		settings: storage.DefaultAudioConfig(),
		stats: audioengine.Stats{
			JitterBufferMs:  40,
			PacketsReceived: 120,
			FramesFEC:       2,
		},

		appliedCh: make(chan storage.AudioConfig, 4),
	}
	stores := newTestStores(t.TempDir())

	win, tester, flush := newTestHarnessWithStores(t, svc, stores)
	win.SetAudioControls(audioSvc)
	flush()

	if err := tester.Click("音频设置"); err != nil {
		t.Fatalf("open audio settings: %v", err)
	}
	if !win.settings.open.Peek() {
		t.Fatalf("expected audio settings modal to open")
	}
	panelBox, ok := tester.Find("设置")
	if !ok {
		t.Fatalf("expected settings dialog with accessibility label '设置'")
	}
	if panelBox.W < 950 || panelBox.W > 1050 || panelBox.H < 600 {
		t.Fatalf("expected Discord-proportioned settings dialog in 1120x720 window (~1024x632), got %.0fx%.0f", panelBox.W, panelBox.H)
	}
	if _, ok := tester.Find("显示高级语音设置"); ok {
		t.Fatal("diagnostics must stay in Debug")
	}

	for _, want := range []string{"麦克风", "扬声器", "麦克风音量", "扬声器音量", "麦克风调试", "噪音抑制", "回声抵消", "自动平衡成员音量"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in voice settings tab", want)
		}
	}
	if _, ok := tester.Find("输入配置文件"); ok {
		t.Fatalf("must not render input profile section in voice settings")
	}

	target, ok := tester.AccessByRole(ui.RoleSlider, "目标响度")
	if !ok || target.Now != -18 || target.Step != 1 {
		t.Fatalf("unexpected target loudness control: %+v", target)
	}
	tester.ClickAt(target.Bounds.Center())
	flush()
	select {
	case got := <-audioSvc.appliedCh:
		if got.TargetLUFS != -21 {
			t.Fatalf("target after slider click: %v", got.TargetLUFS)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("target loudness was not applied")
	}

	if err := tester.Click("麦克风调试"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tester.Find("停止监听"); !ok || audioSvc.diagnostics {
		t.Fatal("mic monitor should run independently of diagnostics")
	}
	if err := tester.Click("诊断"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "packet loss", func() bool { return tester.HasExactText("1.2%") && tester.HasExactText("0.0%") })
	if tester.HasExactText("上次全部退出") {
		t.Error("showing an exit time before any media process exited")
	}
	if audioSvc.diagnostics || tester.HasText("Go 堆") {
		t.Fatal("connection page should not poll audio or memory")
	}
	if err := tester.Click("语音统计"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "voice metrics", func() bool { return tester.HasExactText("120") })
	for _, want := range []string{"40 ms", "120", "2 帧", "RNNoise", "AEC3", "-21 LUFS", "最大抖动缓冲目标", "语音概率 *", "回声延迟 *"} {
		if _, ok := tester.Find(want); !ok {
			t.Errorf("missing Debug value %q", want)
		}
	}
	if !audioSvc.diagnostics {
		t.Fatal("diagnostics did not start")
	}
	if err := tester.Click("语音和音频"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tester.Find("麦克风调试"); !ok || audioSvc.diagnostics {
		t.Fatal("monitor or diagnostics still active after leaving their tabs")
	}
	for _, mode := range []string{storage.NoiseDeepFilterNet3, storage.NoiseOff} {
		if err := tester.Click("降噪算法"); err != nil {
			t.Fatal(err)
		}
		if err := tester.Click(noiseLabel(mode)); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-audioSvc.appliedCh:
			if got.NoiseSuppression != mode || !got.EchoCancellation || !got.AutoLeveling {
				t.Fatalf("unexpected DSP settings after choosing %s: %+v", mode, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out applying %s", mode)
		}
	}

	win.audio.audioApplyWG.Wait()
	flush()
	saved, err := stores.Config.Load()
	if err != nil {
		t.Fatalf("load persisted config: %v", err)
	}
	if saved.Audio.NoiseSuppression != storage.NoiseOff || saved.Audio.TargetLUFS != -21 {
		t.Fatalf("expected persisted NoiseSuppression=off, got %+v", saved.Audio)
	}

	if _, ok := tester.Find("快捷键"); ok {
		t.Fatalf("must not render removed shortcuts settings tab")
	}
	if err := tester.Click("外观"); err != nil {
		t.Fatalf("switch to appearance settings tab: %v", err)
	}
	if _, ok := tester.Find("外观模式"); !ok {
		t.Fatalf("expected appearance theme mode control")
	}
	if _, ok := tester.Find("界面布局"); ok {
		t.Fatalf("must not render removed layout section inside appearance settings")
	}
	if err := tester.Click("关于"); err != nil {
		t.Fatalf("switch to about settings tab: %v", err)
	}
	if !tester.HasText("MyGoSpeak") || tester.HasText("协议栈") {
		t.Fatalf("expected about settings content")
	}

	if err := tester.Click("完成"); err != nil {
		t.Fatalf("close audio settings: %v", err)
	}
	if win.settings.open.Peek() {
		t.Fatalf("expected audio settings modal closed")
	}
}

func TestIdentitySelectNavigatesOffscreenIDsAndDefault(t *testing.T) {
	var profile storage.Profile
	for i := range 80 {
		profile.Identities = append(profile.Identities, storage.Identity{ID: strconv.Itoa(i), Name: "身份 " + strconv.Itoa(i)})
	}
	w := &Window{profile: ui.NewSignalFunc(profile, storage.Profile.Equal), glassEnabled: func() bool { return false }}
	selected := ui.NewSignal("")
	tt := ui.NewTester(func() { ui.Row().Children(func() { w.identitySelect(selected, true) }) }, 360, 320)
	defer tt.Close()
	tt.Frame()
	for _, step := range []struct {
		key ui.Key
		id  string
	}{{ui.KeyEnd, "79"}, {ui.KeyHome, ""}} {
		if err := tt.Click(locales.SelectIdentity()); err != nil {
			t.Fatal(err)
		}
		tt.Key(0, step.key)
		tt.Key(0, ui.KeyEnter)
		if got := selected.Peek(); got != step.id {
			t.Fatalf("selected identity %q, want %q", got, step.id)
		}
	}
}

func TestWindowDeviceSelectBindsExactIDAcrossDuplicateNames(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Bingyin"})
	audioSvc := &fakeAudioService{
		settings: storage.DefaultAudioConfig(),
		inputs: []audioengine.Device{
			{ID: "id-1", Name: "Mic"},
			{ID: "id-2", Name: "Mic"},
			{ID: "id-3", Name: "Mic #2"},
		},
		outputs: []audioengine.Device{{ID: "spk-1", Name: "Headset", IsDefault: true}},

		appliedCh: make(chan storage.AudioConfig, 4),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc)
	flush()

	if err := tester.Click("音频设置"); err != nil {
		t.Fatalf("open audio settings: %v", err)
	}
	waitForUI(t, flush, "three input devices", func() bool { return len(win.audio.inputDevice.devices.Peek()) == 3 })

	for _, option := range []struct{ label, id string }{
		{"Mic #2 #2", "id-3"},
		{"Mic #2", "id-2"},
	} {
		if err := tester.Click("麦克风"); err != nil {
			t.Fatal(err)
		}
		if err := tester.Click(option.label); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-audioSvc.appliedCh:
			if got.InputDevice != option.id {
				t.Fatalf("%q selected %q, want %q", option.label, got.InputDevice, option.id)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out applying %q", option.label)
		}
		flush()
	}

	items := deviceMenuItems(audioSvc.inputs, "missing-mic")
	if !slices.Contains(items.ids, "missing-mic") || items.labels["missing-mic"] != locales.DeviceUnavailable("missing-mic") {
		t.Fatalf("expected offline device ID missing-mic preserved in deviceMenuItems, got %+v", items)
	}
}

func TestMemberLevelKeyUsesBothIdentities(t *testing.T) {
	key := memberLevelKey("server", "member")
	if key == 0 || key != memberLevelKey("server", "member") || key == memberLevelKey("other", "member") || key == memberLevelKey("server", "other") {
		t.Fatal("automatic volume history must be scoped to the server and member")
	}
	if memberLevelKey("", "member") != 0 || memberLevelKey("server", "") != 0 {
		t.Fatal("unknown identities must skip gain history")
	}
}

func TestWindowDeviceRefreshDoesNotClobberInFlightVolumeAndStaleErrorDoesNotRevert(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Bingyin"})
	blockCh := make(chan struct{})
	release := sync.OnceFunc(func() { close(blockCh) })
	defer release()
	audioSvc := &fakeAudioService{
		settings: storage.DefaultAudioConfig(),
		inputSnapshots: [][]audioengine.Device{
			{{ID: "mic-1", Name: "PD200X", IsDefault: true}},
			{
				{ID: "mic-1", Name: "PD200X", IsDefault: true},
				{ID: "mic-2", Name: "Second Refresh Mic"},
			},
		},
		inputDelay:   30 * time.Millisecond,
		outputs:      []audioengine.Device{{ID: "spk-1", Name: "Fosi SK02", IsDefault: true}},
		applyBlockCh: blockCh,
		applyStarted: make(chan struct{}, 4),
		appliedCh:    make(chan storage.AudioConfig, 8),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc)
	flush()

	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("open mic popover: %v", err)
	}
	waitForUI(t, flush, "initial input device", func() bool { return len(win.audio.inputDevice.devices.Peek()) == 1 })

	sliderInfo, ok := tester.AccessByRole(ui.RoleSlider, "输入音量")
	if !ok || sliderInfo.Now != 0 || sliderInfo.Step != 1 || sliderInfo.Max != 20 {
		t.Fatalf("unexpected input gain slider: %+v", sliderInfo)
	}
	sliderRect := sliderInfo.Bounds
	tester.ClickAt(ui.Point{X: sliderRect.X + sliderRect.W*0.78, Y: sliderRect.Y + sliderRect.H/2})
	flush()
	adjustedVol := win.settings.inputDB.Peek()
	if adjustedVol != 5 {
		t.Fatalf("expected +5 dB, got %.2f", adjustedVol)
	}

	select {
	case <-audioSvc.applyStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected blocked ApplySettings to start")
	}

	// Refresh while the volume change is still blocked.
	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("close mic popover: %v", err)
	}
	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("reopen mic popover: %v", err)
	}
	waitForUI(t, flush, "refreshed input devices", func() bool { return len(win.audio.inputDevice.devices.Peek()) == 2 })
	if got := win.settings.inputDB.Peek(); got != adjustedVol {
		t.Fatalf("device refresh clobbered in-flight volume: want %.2f, got %.2f", adjustedVol, got)
	}

	// A stale failure must not overwrite a newer volume edit.
	audioSvc.mu.Lock()
	audioSvc.applyErr = errors.New("transient device busy")
	audioSvc.applyErrOnce = true
	audioSvc.applyBlockCh = nil
	audioSvc.mu.Unlock()

	win.settings.inputDB.Set(-6)
	win.audio.applyAudioSettings()
	release()

	select {
	case got := <-audioSvc.appliedCh:
		if got.InputGainDB != -6 {
			t.Fatalf("expected newer volume -6 dB applied after stale error, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for newer volume ApplySettings")
	}
	flush()
	if got := win.settings.inputDB.Peek(); math.Abs(got+6) > 1e-9 {
		t.Fatalf("stale error reverted newer volume: want -6 dB, got %.2f", got)
	}
}

func TestWindowSendFailurePreservesDraftAndChannelOnlyChat(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	svc.sendErr = errors.New("network down")

	win, tester, flush := newTestHarness(t, svc, nil)

	if _, ok := tester.Find("服务器"); ok {
		t.Fatalf("must not render removed server chat scope tab")
	}

	if err := tester.Focus("发送消息"); err != nil {
		t.Fatalf("focus composer: %v", err)
	}
	tester.Type("unsent draft")
	flush()
	if err := tester.Click("发送"); err != nil {
		t.Fatalf("click send button: %v", err)
	}

	select {
	case <-svc.sendFailedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected SendMessage to be called and fail")
	}

	waitForUI(t, flush, "failed send to restore draft", func() bool { return win.composer.Text().String() == "unsent draft" })
}

func TestWindowSidebarSplitterCapsWidth(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	win, tester, flush := newTestHarness(t, svc, nil)

	// Splitter exposes RoleSplitter with Range and keyboard resizing, and enforces main min width at 800px.
	const sidebarResizeStep float32 = 10
	splitter, ok := tester.AccessByRole(ui.RoleSplitter, "")
	if !ok || splitter.Name == "" {
		t.Fatalf("expected RoleSplitter for sidebar resizer")
	}
	if splitter.Min != float64(minSidebarWidth) || splitter.Max != float64(maxSidebarWidth) || splitter.Step != float64(sidebarResizeStep) {
		t.Fatalf("unexpected splitter range/step: min=%v max=%v step=%v", splitter.Min, splitter.Max, splitter.Step)
	}
	if err := tester.Focus(splitter.Name); err != nil {
		t.Fatalf("focus splitter: %v", err)
	}
	tester.Key(0, ui.KeyHome)
	flush()
	if got := win.sidebarWidth.Peek(); got != minSidebarWidth {
		t.Fatalf("Home set sidebar width to %v", got)
	}
	beforeW := win.sidebarWidth.Peek()
	tester.Key(0, ui.KeyRight)
	flush()
	if gotW := win.sidebarWidth.Peek(); gotW != beforeW+sidebarResizeStep {
		t.Fatalf("expected KeyRight to widen sidebar by %.0f, got %.0f -> %.0f", sidebarResizeStep, beforeW, gotW)
	}

	// Grow sidebar to 480px, then shrink window to 800px:
	// main workspace must stay >= 400px, splitter a11y Now must report effective 399px,
	// and the very first KeyLeft press must shrink immediately to 389px.
	tester.Key(0, ui.KeyEnd)
	flush()
	tester.Resize(800, 600)
	flush()
	if toolbar, ok := tester.AccessByRole(ui.RoleToolbar, "主工具栏"); !ok || toolbar.Bounds.W < minMainWorkspaceWidth {
		t.Fatalf("expected main workspace preserved at >=%.0fpx in 800px window, got toolbar=%+v", minMainWorkspaceWidth, toolbar.Bounds)
	}
	if sp, ok := tester.AccessByRole(ui.RoleSplitter, splitter.Name); !ok || sp.Now != 399 || sp.Max != 399 || sp.Step != float64(sidebarResizeStep) {
		t.Fatalf("expected splitter a11y Now=399 Max=399 Step=%v in 800px window, got %+v", sidebarResizeStep, sp)
	}
	tester.Key(0, ui.KeyLeft)
	flush()
	if sp, ok := tester.AccessByRole(ui.RoleSplitter, splitter.Name); !ok || sp.Now != 389 {
		t.Fatalf("expected first KeyLeft from 399px to move immediately to 389px, got %+v", sp)
	}
}

func TestWindowBookmarkDeletionRequiresExplicitConfirmation(t *testing.T) {
	bookmarks := storage.NewProfileStore(t.TempDir(), nil)
	initialBM := []storage.Bookmark{
		{ID: "bm-1", Name: "Work TS", Address: "ts.work.local:9987", Nickname: "Alice"},
	}
	profile, err := bookmarks.Load()
	if err != nil {
		t.Fatal(err)
	}
	profile.Bookmarks = initialBM
	if err := bookmarks.Save(profile); err != nil {
		t.Fatalf("seed bookmarks: %v", err)
	}

	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	win, tester, flush := newTestHarness(t, svc, bookmarks)
	win.bookmarkIcons[initialBM[0].Address] = iconDefaultServer

	win.requestDeleteBookmark(initialBM[0])
	flush()
	if !win.deleteConfirm.open.Peek() {
		t.Fatalf("expected delete confirmation alert open")
	}
	tester.Key(0, ui.KeyEnter)
	if win.deleteConfirm.open.Peek() {
		t.Fatal("Enter did not dismiss the delete confirmation")
	}
	if len(win.profile.Peek().Bookmarks) != 1 {
		t.Fatalf("expected Enter on destructive alert to cancel, got %d bookmarks", len(win.profile.Peek().Bookmarks))
	}

	win.requestDeleteBookmark(initialBM[0])
	flush()
	if err := tester.Click("删除"); err != nil {
		t.Fatalf("click destructive delete button: %v", err)
	}
	if len(win.profile.Peek().Bookmarks) != 0 {
		t.Fatalf("expected bookmark deleted, got %+v", win.profile.Peek().Bookmarks)
	}
	if len(win.bookmarkIcons) != 0 {
		t.Fatal("deleted bookmark retained its server icon")
	}
}

func TestDebugMemoryOnlyRefreshesWhileVisible(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected})
	w, tt, flush := newTestHarness(t, svc, nil)
	audio := &fakeAudioService{stats: audioengine.Stats{RustHeapBytes: 3 << 20}}
	w.SetAudioControls(audio)
	w.openConnectionLogs()
	flush()
	if svc.onStreamLog == nil {
		t.Fatal("missing stream log subscription")
	}
	if err := tt.Click("内存"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "audio heap", func() bool { return tt.HasText("3.0 MiB") })
	if tt.HasExactText("常驻内存") {
		t.Error("memory details should start collapsed")
	}
	if err := tt.Click("详细信息"); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"常驻内存", "Go 映射总量", "Go 物理内存 *", "Go 堆对象", "GC 次数", "聊天缩略图 *", "待发送预览图 *", "头像与图标 *"} {
		if !tt.HasExactText(label) {
			t.Errorf("missing memory label %q", label)
		}
	}
	if tt.HasText("媒体子进程常驻内存") {
		t.Error("empty media process section")
	}
	if svc.onStreamLog != nil || audio.diagnostics {
		t.Fatal("memory tab left another tab's subscription active")
	}
	audio.mu.Lock()
	audio.stats.RustHeapBytes = 7 << 20
	audio.mu.Unlock()
	tt.Advance(3 * time.Second)
	waitForUI(t, flush, "updated audio heap", func() bool { return tt.HasText("7.0 MiB") })
	tt.SetWindowHidden(true)
	tt.Advance(4 * time.Second)
	if tt.HasText("Go 堆对象") {
		t.Fatal("memory panel remained mounted while hidden")
	}
}

func TestWindowConnectingOpensDebugLogsAndDisconnectReturnsWelcome(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Address:    "voice01.example.com",
		Nickname:   "Alice",
		Status:     ts.StatusConnecting,
		ConnectLogs: []teamspeak.LogEntry{
			{ID: 1, Line: `time=22:55:01.000 level=DEBUG msg="trying tsdns direct" domain=voice01.example.com`},
		},
	})

	_, tester, flush := newTestHarness(t, svc, nil)

	if _, ok := tester.Find("正在连接到 voice01.example.com"); !ok {
		t.Fatalf("expected connecting progress header")
	}
	line := svc.Snapshot().ConnectLogs[0].Line
	if _, ok := tester.Find(line); ok {
		t.Fatal("unexpected raw log on connection screen")
	}
	if err := tester.Click("连接日志"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tester.Find(line); !ok {
		t.Fatal("missing raw connection log in Debug")
	}
	if err := tester.Click("完成"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tester.Find("重新连接"); ok {
		t.Fatalf("must not display '重新连接' during initial connection")
	}

	joining := svc.Snapshot()
	joining.View.Status = tsclient.ViewLoading
	joining.ConnectionID = 1
	svc.publish(joining)
	flush()
	if !tester.HasExactText("正在同步频道") || tester.HasExactText("在线") {
		t.Error("reported online or wrong phase before channel sync")
	}

	// Simulate connected state with chat messages, then disconnect: must return to welcome screen.
	svc.publish(teamspeak.ServerSnapshot{
		SessionGen:    1,
		Address:       "voice01.example.com",
		Nickname:      "Alice",
		Status:        ts.StatusConnected,
		SelfChannelID: 7,
		Messages: []teamspeak.ChatMessage{
			{ID: 1, Target: ts.TextMessageTargetChannel, ChannelID: 7, SenderName: "Bob", Body: "hello", SentAt: time.Now()},
		},
	})
	flush()
	if _, ok := tester.Find("hello"); !ok {
		t.Fatalf("expected chat message while connected")
	}

	interrupted := svc.Snapshot()
	interrupted.Revision = 2
	interrupted.Reconnecting = true
	interrupted.Status = ts.StatusDisconnected
	svc.publish(interrupted)
	svc.publish(teamspeak.ServerSnapshot{Revision: 1, SessionGen: 1, Status: ts.StatusConnected})
	flush()
	if !tester.HasExactText("正在重连…") || !tester.HasText("hello") || tester.HasExactText("在线") {
		t.Error("reconnect should retain chat without showing online")
	}

	svc.publish(teamspeak.ServerSnapshot{
		Revision:       3,
		SessionGen:     1,
		HasLastConnect: true,
		Status:         ts.StatusDisconnected,
		Messages: []teamspeak.ChatMessage{
			{ID: 1, Target: ts.TextMessageTargetChannel, SenderName: "Bob", Body: "hello", SentAt: time.Now()},
		},
	})
	flush()

	if _, ok := tester.Find("连接服务器"); !ok {
		t.Fatalf("expected disconnected state to return to welcome view")
	}
	if _, ok := tester.Find("已断开服务器连接"); ok {
		t.Fatalf("must not stay on stale disconnected chat banner")
	}
}

func TestWindowAppAudioPopoverStartVolumeAndStop(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Alice"})
	audioSvc := &fakeAudioService{
		settings: storage.DefaultAudioConfig(),
		audioApps: []audioengine.AudioApp{
			{ID: "app:netease", Name: "网易云音乐", Active: true},
			{ID: "app:firefox", Name: "Firefox", Active: false},
		},
		appLoadedCh:  make(chan struct{}, 4),
		appStartedCh: make(chan string, 4),
		appStoppedCh: make(chan struct{}, 4),
		appliedCh:    make(chan storage.AudioConfig, 4),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc)
	flush()

	if err := tester.Click("共享应用音频"); err != nil {
		t.Fatalf("open app audio popover: %v", err)
	}
	if !win.audio.appAudio.open.Peek() {
		t.Fatalf("expected app audio popover to open")
	}

	select {
	case <-audioSvc.appLoadedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for async audio apps load")
	}
	waitForUI(t, flush, "application list", func() bool { return len(win.audio.appAudio.apps.Peek()) == 2 })
	if _, ok := tester.Find("网易云音乐"); !ok {
		t.Fatalf("expected discovered app '网易云音乐' inside popover")
	}

	if err := tester.Click("网易云音乐"); err != nil {
		t.Fatalf("select app to share: %v", err)
	}
	select {
	case gotID := <-audioSvc.appStartedCh:
		if gotID != "app:netease" {
			t.Fatalf("expected StartAppAudio(app:netease), got %q", gotID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for StartAppAudio")
	}
	waitForUI(t, flush, "application audio to start", func() bool { return win.audio.appAudio.activeID.Peek() == "app:netease" })
	if _, ok := tester.Find("停止共享"); !ok {
		t.Fatalf("expected '停止共享' button while app audio is active")
	}

	slider, ok := tester.AccessByRole(ui.RoleSlider, "应用音量")
	if !ok {
		t.Fatal("missing app audio volume slider")
	}
	tester.ClickAt(ui.Point{X: slider.Bounds.X + 1, Y: slider.Bounds.Center().Y})
	flush()
	select {
	case applied := <-audioSvc.appliedCh:
		gotVol := applied.AppAudioVolume
		if gotVol != 0.0 {
			t.Fatalf("expected ApplySettings with zero app volume, got %v", gotVol)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ApplySettings with zero app volume")
	}

	if err := tester.Click("停止共享"); err != nil {
		t.Fatalf("click stop sharing: %v", err)
	}
	select {
	case <-audioSvc.appStoppedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for StopAppAudio")
	}
	waitForUI(t, flush, "application audio to stop", func() bool { return win.audio.appAudio.activeID.Peek() == "" })
}

func TestWindowAppAudioGuardsDisconnectRaceAndNaturalExit(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	blockCh := make(chan struct{})
	audioSvc := &fakeAudioService{
		settings:     storage.DefaultAudioConfig(),
		audioApps:    []audioengine.AudioApp{{ID: "app:netease", Name: "网易云音乐", Active: true}},
		startBlockCh: blockCh,
		appStartedCh: make(chan string, 4),
		appStoppedCh: make(chan struct{}, 4),
	}

	win, _, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc)
	flush()

	// Start sharing, then disconnect before StartAppAudio finishes.
	win.audio.selectAppAudio(audioengine.AudioApp{ID: "app:netease", Name: "网易云音乐"})
	svc.publish(teamspeak.ServerSnapshot{
		SessionGen: 2,
		Status:     ts.StatusDisconnected,
		Nickname:   "Alice",
	})
	flush()
	close(blockCh)

	select {
	case <-audioSvc.appStartedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for in-flight StartAppAudio")
	}
	// Stale StartAppAudio across session change must not re-light UI and must stop the stale stream.
	waitForUI(t, flush, "stale application audio to stop", func() bool {
		select {
		case <-audioSvc.appStoppedCh:
			return true
		default:
			return false
		}
	})
	flush()
	if win.audio.appAudio.activeID.Peek() != "" {
		t.Fatalf("expected stale StartAppAudio not to re-light UI, got %q", win.audio.appAudio.activeID.Peek())
	}

	win.audio.appAudio.activeID.Set("app:netease")
	win.audio.appAudio.activeName.Set("网易云音乐")
	audioSvc.mu.Lock()
	cb := audioSvc.appAudioCb
	audioSvc.mu.Unlock()
	if cb == nil {
		t.Fatalf("expected SetAppAudioCallback registered")
	}
	cb("")
	flush()
	if win.audio.appAudio.activeID.Peek() != "" || win.audio.appAudio.activeName.Peek() != "" {
		t.Fatalf("expected natural exit callback to clear UI state, got (%q, %q)", win.audio.appAudio.activeID.Peek(), win.audio.appAudio.activeName.Peek())
	}
}

func TestWindowRedesignedHomeQuickConnectAndDiscordDock(t *testing.T) {
	bookmarks := storage.NewProfileStore(t.TempDir(), nil)
	seed := []storage.Bookmark{
		{ID: "bm-1", Name: "Alpha Guild", Address: "alpha.ts.local:9987", Nickname: "Bingyin", DisableMyTeamSpeak: true},
		{ID: "bm-2", Name: "Beta Lounge", Address: "beta.ts.local:9987", Nickname: "Bingyin"},
	}
	profile, err := bookmarks.Load()
	if err != nil {
		t.Fatal(err)
	}
	profile.Bookmarks = seed
	if err := bookmarks.Save(profile); err != nil {
		t.Fatalf("seed bookmarks: %v", err)
	}

	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	win, tester, flush := newTestHarness(t, svc, bookmarks)

	for _, want := range []string{"书签", "快速连接", "已保存的服务器", "Alpha Guild", "Beta Lounge", "Bingyin", "离线"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q on redesigned home screen", want)
		}
	}
	for _, forbidden := range []string{"热门服务器", "创建 TeamSpeak 社区", "探索所有社区", "添加联系人", "加入群聊"} {
		if _, ok := tester.Find(forbidden); ok {
			t.Fatalf("must not render community feature %q", forbidden)
		}
	}

	if err := tester.Focus("搜索书签或连接服务器"); err != nil {
		t.Fatalf("focus sidebar search field: %v", err)
	}
	tester.Type("beta")
	flush()
	// Both bookmarks stay on the home page. Only Beta should also appear in the sidebar.
	buttons := make(map[string]int)
	for _, node := range tester.AccessAll() {
		if node.Role == ui.RoleButton {
			buttons[node.Name]++
		}
	}
	if buttons["连接 Alpha Guild"] != 1 || buttons["连接 Beta Lounge"] != 2 {
		t.Fatalf("unexpected bookmark buttons after filtering: %v", buttons)
	}

	win.quickAddress.Set("ALPHA.ts.local")
	win.quickNickname.Set("Bingyin")
	flush()
	if err := tester.Click("快速连接"); err != nil {
		t.Fatalf("click quick connect: %v", err)
	}
	select {
	case <-svc.connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for quick Connect call")
	}
	if !svc.connectCalls[0].DisableMyTeamSpeak {
		t.Fatal("quick connect ignored the bookmark's myTeamSpeak opt-out")
	}
	flush()

	if _, ok := tester.Find("语音已连接"); !ok {
		t.Fatalf("expected Discord-style voice connected strip in bottom-left dock")
	}
	if _, ok := tester.Find("在线"); !ok {
		t.Fatalf("expected online status in bottom-left dock")
	}
	if err := tester.Click("闭麦"); err != nil {
		t.Fatalf("click dock mic mute: %v", err)
	}
	select {
	case <-svc.muteCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for dock mic mute")
	}
	flush()
	if _, ok := tester.Find("已闭麦"); !ok {
		t.Fatalf("expected dock status subtitle to reflect muted state")
	}
}

func TestVoiceLatencyGrades(t *testing.T) {
	for _, tc := range []struct {
		ms   int
		want string
	}{
		{99, "极佳"}, {100, "良好"}, {149, "良好"}, {150, "一般"},
		{299, "一般"}, {300, "较差"}, {400, "较差"}, {401, "极差"},
	} {
		if got := latencyQuality(time.Duration(tc.ms) * time.Millisecond); got.label != tc.want {
			t.Errorf("%d ms: got %s, want %s", tc.ms, got.label, tc.want)
		}
	}
}

func TestVoiceEncryptionPolicy(t *testing.T) {
	perChannel := ts.CodecEncryptionModePerChannel
	for _, tc := range []struct {
		mode  *ts.CodecEncryptionMode
		plain *bool
		want  voiceEncryption
	}{
		{nil, new(false), voiceEncryption{}},
		{&perChannel, nil, voiceEncryption{}},
		{&perChannel, new(true), voiceEncryption{"非安全连接", false}},
		{&perChannel, new(false), voiceEncryption{"安全连接", true}},
		{new(ts.CodecEncryptionModeForcedOn), new(true), voiceEncryption{"安全连接", true}},
		{new(ts.CodecEncryptionModeForcedOff), new(false), voiceEncryption{"非安全连接", false}},
	} {
		if got := voiceEncryptionPolicy(tc.mode, tc.plain); got != tc.want {
			t.Errorf("policy: got %+v, want %+v", got, tc.want)
		}
	}
}

func TestWindowVoiceDetails(t *testing.T) {
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected}
	snap.View.Server.CodecEncryptionMode = new(ts.CodecEncryptionModeForcedOn)
	svc := newFakeSessionService(snap)
	svc.rtt = 320 * time.Millisecond
	_, tt, flush := newTestHarness(t, svc, nil)
	if err := tt.Hover("语音已连接"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	if _, ok := tt.Find("语音已连接"); ok {
		t.Fatal("connected label did not roll away")
	}
	if err := tt.Click("语音详情"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "packet loss", func() bool { return tt.HasExactText("1.2%") })
	for _, label := range []string{"较差", "320.0 ms", "丢包率（输入）", "丢包率（输出）", "0.0%", "安全连接"} {
		if !tt.HasExactText(label) {
			t.Errorf("missing %q in voice details", label)
		}
	}
	if tt.HasText("160.0 ms") || tt.HasText("估算") || tt.HasText("频道加密策略") || tt.HasText("语音上行") || tt.HasText("语音引擎") {
		t.Errorf("unexpected details: %v", tt.Texts())
	}
	snap.View.Server.CodecEncryptionMode = new(ts.CodecEncryptionModeForcedOff)
	svc.publish(snap)
	flush()
	if !tt.HasExactText("非安全连接") || tt.HasExactText("安全连接") {
		t.Error("voice security did not update")
	}
	svc.mu.Lock()
	svc.rtt = 0
	svc.mu.Unlock()
	tt.Advance(6 * time.Second)
	if _, ok := tt.Find("等待采样"); !ok {
		t.Fatal("stale latency after measurements stopped")
	}
	snap.Status = ts.StatusDisconnected
	svc.publish(snap)
	flush()
	tt.Advance(time.Second)
	if _, ok := tt.Find("语音详情"); ok || tt.Animating() {
		t.Fatal("voice details did not close on disconnect")
	}
}

func TestWindowDiscordAudioPopoversAndVoiceSettingsJump(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Bingyin"})
	audioSvc := &fakeAudioService{
		settings: storage.DefaultAudioConfig(),
		inputs: []audioengine.Device{
			{ID: "mic-1", Name: "PD200X Podcast Mic", IsDefault: true},
			{ID: "mic-2", Name: "Studio USB Mic"},
		},
		outputs: []audioengine.Device{
			{ID: "spk-1", Name: "Fosi Audio SK02", IsDefault: true},
			{ID: "spk-2", Name: "ADAM Audio D3V"},
		},
		appliedCh: make(chan storage.AudioConfig, 8),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc)
	flush()

	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("open mic popover: %v", err)
	}
	if !win.audio.inputDevice.popoverOpen.Peek() {
		t.Fatalf("expected mic popover open")
	}
	waitForUI(t, flush, "microphone menu devices", func() bool { return len(win.audio.inputDevice.devices.Peek()) == 2 })

	for _, want := range []string{"输入设备", "默认 - PD200X Podcast Mic", "输入音量", "语音设置"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in mic popover", want)
		}
	}
	if _, ok := tester.Find("输入配置文件"); ok {
		t.Fatalf("must not render input profile inside mic popover")
	}

	if err := tester.Click("输入设备"); err != nil {
		t.Fatalf("open input device submenu: %v", err)
	}
	if !tester.HasExactText("Studio USB Mic") {
		t.Fatalf("expected input device options, got %q", tester.Texts())
	}
	tester.Key(0, ui.KeyEnd)
	tester.Key(0, ui.KeyEnter)
	select {
	case got := <-audioSvc.appliedCh:
		if got.InputDevice != "mic-2" {
			t.Fatalf("expected InputDevice=mic-2, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for input device ApplySettings")
	}
	flush()
	if tester.HasExactText("PD200X Podcast Mic") {
		t.Fatalf("expected input device submenu to close after selection")
	}

	inSliderInfo, ok := tester.AccessByRole(ui.RoleSlider, "输入音量")
	if !ok {
		t.Fatalf("expected input volume slider in mic popover")
	}
	inSlider := inSliderInfo.Bounds
	tester.ClickAt(ui.Point{X: inSlider.X + inSlider.W - 1, Y: inSlider.Y + inSlider.H/2})
	select {
	case got := <-audioSvc.appliedCh:
		if got.InputGainDB != 20 {
			t.Fatalf("expected InputGainDB +20 dB from slider UI click, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for input volume ApplySettings")
	}
	flush()

	if err := tester.Click("语音设置"); err != nil {
		t.Fatalf("click voice settings jump: %v", err)
	}
	if win.audio.inputDevice.popoverOpen.Peek() {
		t.Fatalf("expected mic popover to close when jumping to voice settings")
	}
	if !win.settings.open.Peek() || win.settings.activeTab.Peek() != settingsTabVoice {
		t.Fatalf("expected settings modal open on voice tab, got open=%v tab=%v", win.settings.open.Peek(), win.settings.activeTab.Peek())
	}
	if err := tester.Click("完成"); err != nil {
		t.Fatalf("close settings modal: %v", err)
	}

	if err := tester.Click("选择扬声器"); err != nil {
		t.Fatalf("open speaker popover: %v", err)
	}
	if !win.audio.outputDevice.popoverOpen.Peek() {
		t.Fatalf("expected speaker popover open")
	}
	for _, want := range []string{"输出设备", "默认 - Fosi Audio SK02", "输出音量", "语音设置"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in speaker popover", want)
		}
	}
	if err := tester.Click("输出设备"); err != nil {
		t.Fatalf("open output device submenu: %v", err)
	}
	if err := tester.Click("ADAM Audio D3V"); err != nil {
		t.Fatalf("select output device from submenu: %v", err)
	}
	select {
	case got := <-audioSvc.appliedCh:
		if got.OutputDevice != "spk-2" {
			t.Fatalf("expected OutputDevice=spk-2, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for output device ApplySettings")
	}
	outSliderInfo, ok := tester.AccessByRole(ui.RoleSlider, "输出音量")
	if !ok {
		t.Fatalf("expected output volume slider in speaker popover")
	}
	outSlider := outSliderInfo.Bounds
	tester.ClickAt(ui.Point{X: outSlider.X + outSlider.W*0.70, Y: outSlider.Y + outSlider.H/2})
	select {
	case got := <-audioSvc.appliedCh:
		if got.OutputLinearGain() < 0.55 || got.OutputLinearGain() > 0.95 {
			t.Fatalf("expected OutputLinearGain near 0.75 from slider UI click, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for output volume ApplySettings")
	}
	flush()
}

func TestWindowAFKToggleAndAwayMessagePopover(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		Address:  "voice.example.com",
		Nickname: "Bingyin",
		Status:   ts.StatusConnected,
	})
	win, tester, flush := newTestHarness(t, svc, nil)

	afkRect, okAFK := tester.Find("设为离开")
	micRect, okMic := tester.Find("闭麦")
	if !okAFK || !okMic {
		t.Fatalf("expected both AFK and Mic dock toggles visible")
	}
	if afkRect.X >= micRect.X || afkRect.Y != micRect.Y {
		t.Fatalf("expected AFK toggle to the left of Mic on the same row: afk=%+v mic=%+v", afkRect, micRect)
	}

	if err := tester.Click("离开状态菜单"); err != nil {
		t.Fatalf("open afk popover: %v", err)
	}
	if !win.afkPopoverOpen.Peek() {
		t.Fatalf("expected afk popover open")
	}
	for _, want := range []string{"在当前服务器上设为离开", "设置离开消息"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in AFK main popover", want)
		}
	}
	if tester.HasExactText("在线状态") {
		t.Fatalf("did not expect redundant status header when not away")
	}

	if err := tester.Click("设置离开消息"); err != nil {
		t.Fatalf("open away message editor: %v", err)
	}
	if !win.afkEditingMsg.Peek() {
		t.Fatalf("expected afk message editor view active")
	}
	for _, want := range []string{"返回", "离开消息", "离开", "取消"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in AFK message editor", want)
		}
	}

	tester.Type("吃饭中")
	flush()
	if err := tester.Click("离开"); err != nil {
		t.Fatalf("submit away message: %v", err)
	}
	select {
	case rec := <-svc.awayCh:
		if !rec.away || rec.message != "吃饭中" {
			t.Fatalf("expected SetAway(true, 吃饭中), got %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SetAway(true)")
	}
	flush()
	if after, ok := tester.Find("取消离开"); !ok || after != afkRect {
		t.Fatalf("AFK toggle moved from %v to %v", afkRect, after)
	}
	if win.afkPopoverOpen.Peek() {
		t.Fatalf("expected afk popover to close after submitting away message")
	}
	if _, ok := tester.Find("离开 · 吃饭中"); !ok {
		t.Fatalf("expected user dock status to display away message")
	}

	if err := tester.Click("离开状态菜单"); err != nil {
		t.Fatalf("reopen afk popover: %v", err)
	}
	if _, ok := tester.Find("取消离开状态"); !ok {
		t.Fatalf("expected '取消离开状态' action while away")
	}
	if err := tester.Click("取消离开状态"); err != nil {
		t.Fatalf("clear away via popover: %v", err)
	}
	select {
	case rec := <-svc.awayCh:
		if rec.away || rec.message != "" {
			t.Fatalf("expected SetAway(false, \"\"), got %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SetAway(false)")
	}
	flush()
	if _, ok := tester.Find("在线"); !ok {
		t.Fatalf("expected user dock status back to 在线 after clearing away")
	}

	if err := tester.Click("设为离开"); err != nil {
		t.Fatalf("direct click AFK toggle: %v", err)
	}
	select {
	case rec := <-svc.awayCh:
		if !rec.away || rec.message != "" {
			t.Fatalf("expected direct toggle SetAway(true, \"\"), got %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for direct AFK toggle")
	}
}

func TestChatImageViewer(t *testing.T) {
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1600, 900))); err != nil {
		t.Fatal(err)
	}
	svc := newFakeSessionService(teamspeak.ServerSnapshot{
		Status: ts.StatusConnected, SelfChannelID: 7,
		Messages: []teamspeak.ChatMessage{{ID: 1, Target: ts.TextMessageTargetChannel, ChannelID: 7, Body: "[img]ts3image://test.png?channel=7&path=/[/img]"}},
	})
	svc.channelImage = data.Bytes()
	dir := t.TempDir()
	w, tt, flush := newTestHarnessWithStores(t, svc, Stores{ChatImageDir: dir})
	tt.SetReduceMotion(true)
	waitFor := func(label string) ui.Rect {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			flush()
			tt.Advance(time.Second)
			if box, ok := tt.Find(label); ok && box.W > 0 {
				return box
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("missing %s", label)
		return ui.Rect{}
	}
	waitFor("查看图片 test.png")
	tt.Advance(time.Second)
	if err := tt.Click("查看图片 test.png"); err != nil {
		t.Fatal(err)
	}
	stage := waitFor("图片画布")
	photo := w.zoomImage.Peek()
	if photo == nil || filepath.Dir(photo.originalPath) != dir {
		t.Fatal("image was not cached in the instance directory")
	}
	if raw, err := photo.readOriginal(); err != nil || !bytes.Equal(raw, data.Bytes()) {
		t.Fatalf("cached original mismatch: %v", err)
	}
	if err := tt.Click("原始大小"); err != nil {
		t.Fatal(err)
	}
	original := waitFor("原图")
	if original.W != 1600 || original.H != 900 {
		t.Fatalf("viewer used a thumbnail at 100%%: %v", original)
	}
	p := ui.Point{X: stage.X + stage.W/3, Y: stage.Y + stage.H/2}
	tt.Wheel(p, 0, -99, false, 0)
	zoomed := waitFor("原图")
	anchor := p.X - (p.X-original.X)*1.2
	if !tt.HasText("120%") || math.Round(float64(zoomed.W)) != 1920 || math.Abs(float64(zoomed.X-anchor)) > 1 {
		t.Fatalf("wheel zoom: %v", zoomed)
	}
	tt.Drag(p, ui.Point{X: p.X + 80, Y: p.Y})
	if moved := waitFor("原图"); math.Abs(float64(moved.X-zoomed.X-80)) > 1 {
		t.Fatalf("pan: %v -> %v", zoomed, moved)
	}
	tt.Key(0, ui.KeyEscape)
	flush()
	if w.zoomImage.Peek() != nil {
		t.Fatal("Escape kept the image viewer open")
	}
	if stats := w.readUIMemoryStats(); stats.thumbs <= 0 || stats.thumbs > 600*600*4 || stats.files != 0 {
		t.Fatalf("chat image buffers: %d pixel bytes, %d file bytes", stats.thumbs, stats.files)
	}
	svc.publish(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SelfChannelID: 8})
	flush()
	if stats := w.readUIMemoryStats(); stats.thumbs != 0 || stats.files != 0 {
		t.Fatal("chat image still counted after leaving the channel")
	}
}

func TestChatImageDraft(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SelfChannelID: 7, Messages: []teamspeak.ChatMessage{{ID: 1, Target: ts.TextMessageTargetChannel, Body: `{"msg_type":"ts.file.myts","file_id":"file","chat_user_id":"@alice:chat-2.tmspk.net","file_name":"image.png","file_size":307315,"body":"访问 https://example.org。","v2":true}`}}})
	w, tt, flush := newTestHarness(t, svc, nil)
	if !tt.HasText("image.png · 登录 myTeamSpeak 后查看图片") {
		t.Fatal("missing attachment placeholder")
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	tt.SetClipboardData(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, img.Bytes()))))
	if err := tt.Focus("发送消息"); err != nil {
		t.Fatal(err)
	}
	tt.Command("paste")
	wait := func() {
		t.Helper()
		waitForUI(t, flush, "image operation", func() bool { return !w.imageBusy.Peek() })
	}
	wait()
	if w.draftImage.Peek() == nil {
		t.Fatal("paste lost image")
	}
	w.composer.InsertText("说明")
	svc.sendErr = errors.New("offline")
	w.sendCurrentMessage()
	wait()
	if w.draftImage.Peek() == nil || w.composer.Text().String() != "说明" {
		t.Fatal("send failure lost draft")
	}
	svc.sendErr = nil
	w.sendCurrentMessage()
	wait()
	if w.draftImage.Peek() != nil || w.composer.Text().Len() != 0 || len(svc.sentMessages) != 1 {
		t.Fatal("retry did not send exactly once")
	}
}

func TestLiveDecoderPreferencesRoundTrip(t *testing.T) {
	cfg := storage.DefaultLiveConfig()
	cfg.Codec = storage.CodecAV1
	cfg.Backends = storage.LiveBackends{
		H264: storage.CodecBackend{Encoder: "libx264", Decoder: "h264"},
		H265: storage.CodecBackend{Decoder: "hevc"},
		AV1:  storage.CodecBackend{Decoder: "libdav1d"},
		VP8:  storage.CodecBackend{Decoder: "vp8"},
		VP9:  storage.CodecBackend{Decoder: "vp9_vaapi"},
	}
	if got := liveToConfig(liveFromConfig(cfg)); got != cfg {
		t.Fatalf("live config changed: %+v", got)
	}
}

func TestLiveViewerStackOnlyForPublisher(t *testing.T) {
	ids := []ts.ClientID{11, 12, 13, 14, 15, 16, 17, 18, 19, 20}
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7, StreamP2P: true}
	w, tt, flush := newTestHarness(t, newFakeSessionService(snap), nil)
	session := w.live.newSession(func() {}, &live.Config{Settings: live.Settings{}.Normalized(), Source: live.Source{Name: "BLUE ANTHEM - 青嵐総合芸術院 - Sonora"}})
	session.ready.Set(true)
	w.live.current.Set(session)
	for _, id := range ids {
		w.live.viewerChanged(session, id, true)
	}
	w.live.viewerChanged(session, 11, true)
	flush()
	tt.Advance(350 * time.Millisecond)
	first, ok := tt.Find("#11")
	second, ok2 := tt.Find("#12")
	if !ok || !ok2 || second.X <= first.X || second.X >= first.X+first.W {
		t.Fatalf("expected overlapping viewer avatars: %v %v", first, second)
	}
	hidden := 0
	for _, id := range ids {
		if _, ok := tt.Find("#" + strconv.Itoa(int(id))); !ok {
			hidden++
		}
	}
	if hidden == 0 || !tt.HasExactText("+"+strconv.Itoa(hidden)) {
		t.Fatalf("missing overflow badge for %d viewers", hidden)
	}
	for _, enabled := range []bool{false, true, false} {
		w.live.statsEnabled.Set(enabled)
		flush()
		for _, name := range []string{"#11", locales.StreamViewers()} {
			if _, button := tt.AccessByRole(ui.RoleButton, name); button != enabled {
				t.Fatalf("%s: button=%v with stats enabled=%v", name, button, enabled)
			}
		}
	}
	for _, label := range []string{session.config.Peek().Source.Name, "#11", locales.StreamViewers()} {
		bounds, ok := tt.Find(label)
		if !ok {
			t.Fatalf("missing %s", label)
		}
		tt.ClickAt(bounds.Center())
		if !w.live.expanded.Peek() {
			t.Fatalf("clicking %s did not expand the preview", label)
		}
		tt.Key(0, ui.KeyEscape)
		tt.Advance(300 * time.Millisecond)
	}
	cfg := *session.config.Peek()
	cfg.Source.Name = "A"
	session.config.Set(&cfg)
	flush()
	if _, ok := tt.Find("#20"); !ok {
		t.Fatal("short title left space for more viewers")
	}
	for _, id := range ids[1:] {
		w.live.viewerChanged(session, id, false)
	}
	flush()
	if _, ok := tt.Find("#12"); ok {
		t.Fatal("stale viewer")
	}
	if _, ok := tt.Find("#11"); !ok {
		t.Fatal("missing remaining viewer")
	}
	w.live.stop(false)
	watch := w.live.newSession(func() {}, nil)
	watch.title = "Other stream"
	w.live.current.Set(watch)
	w.live.viewerChanged(session, 12, true)
	w.live.viewerChanged(watch, 13, true)
	flush()
	tt.Advance(350 * time.Millisecond)
	if !tt.HasExactText(watch.title) {
		t.Fatal("missing watched stream title")
	}
	for _, label := range []string{"#11", "#12", "#13"} {
		if _, ok := tt.Find(label); ok {
			t.Fatalf("viewer %s shown while watching", label)
		}
	}
}

func TestStreamUploadWhileViewerConnects(t *testing.T) {
	stats := map[ts.ClientID]live.RTCStats{1: {HasRate: true, UpBPS: 2e6}, 2: {}}
	if v := totalUpload(stats); !v.valid || !v.partial || v.bps != 2e6 {
		t.Fatalf("connecting viewer hid active upload: %+v", v)
	}
	stats[2] = live.RTCStats{HasRate: true, UpBPS: 1e6}
	if v := totalUpload(stats); !v.valid || v.partial || v.bps != 3e6 {
		t.Fatalf("missing upload after connection: %+v", v)
	}
}

func TestStreamUploadHistoryClearsWhenEmpty(t *testing.T) {
	stats := ui.NewSignalFunc(map[ts.ClientID]live.RTCStats{}, nil)
	tt := ui.NewTester(func() {
		ui.Column().Children(func() {
			streamRateChart(locales.StreamUpload(), func() streamRate { return totalUpload(stats.Get()) })
		})
	}, 300, 92)
	defer tt.Close()
	tt.Frame()
	empty := bytes.Clone(tt.Image().Pix)
	stats.Set(map[ts.ClientID]live.RTCStats{1: {HasRate: true, UpBPS: 4e6}})
	tt.Frame()
	stats.Set(map[ts.ClientID]live.RTCStats{2: {}})
	tt.Frame()
	if !tt.HasExactText("—") || bytes.Equal(empty, tt.Image().Pix) {
		t.Fatal("lost upload history while a viewer was connecting")
	}
	stats.Set(nil)
	tt.Frame()
	if !bytes.Equal(empty, tt.Image().Pix) {
		t.Fatal("upload history remained after the last viewer left")
	}
}

func TestMemberConnectionRefreshAndClose(t *testing.T) {
	requests := make(chan context.Context, 1)
	replies := make(chan error, 1)
	svc := &fakeSessionService{memberConnection: func(ctx context.Context, _ teamspeak.MemberTarget) (teamspeak.ConnectionInfo, error) {
		requests <- ctx
		select {
		case <-ctx.Done():
			return teamspeak.ConnectionInfo{}, ctx.Err()
		case err := <-replies:
			var info teamspeak.ConnectionInfo
			info.Ping = 12 * time.Millisecond
			return info, err
		}
	}}
	w := &Window{service: svc, mediaCtx: t.Context()}
	open := ui.NewSignal(true)
	tt := ui.NewTester(func() { ui.Show(open, func() { w.renderMemberConnection(teamspeak.MemberTarget{}) }) }, 350, 420)
	defer tt.Close()
	tt.Frame()
	replies <- nil
	waitForUI(t, tt.Frame, "first ping", func() bool { return tt.HasExactText("12.0 ± 0.0 ms") })
	<-requests
	tt.Advance(2 * time.Second)
	replies <- errors.New("connection lost")
	waitForUI(t, tt.Frame, "refresh error", func() bool { return tt.HasExactText("connection lost") })
	<-requests
	open.Set(false)
	tt.Frame()
	open.Set(true)
	tt.Frame()
	waitForUI(t, tt.Frame, "pending connection request", func() bool { return len(requests) > 0 })
	pending := <-requests
	open.Set(false)
	tt.Frame()
	waitForUI(t, tt.Frame, "request cancellation on close", func() bool { return pending.Err() != nil })
}

func TestStreamServerLinkRetry(t *testing.T) {
	target := teamspeak.MemberTarget{Generation: 1, Session: 2, ID: 3, UID: "viewer"}
	replies := make(chan error, 1)
	svc := &fakeSessionService{memberConnection: func(ctx context.Context, got teamspeak.MemberTarget) (teamspeak.ConnectionInfo, error) {
		if got != target {
			return teamspeak.ConnectionInfo{}, teamspeak.ErrStaleSession
		}
		select {
		case <-ctx.Done():
			return teamspeak.ConnectionInfo{}, ctx.Err()
		case err := <-replies:
			var info teamspeak.ConnectionInfo
			info.Ping, info.PingDeviation = 10*time.Millisecond, 2*time.Millisecond
			return info, err
		}
	}}
	w := &Window{service: svc}
	tt := ui.NewTester(func() { ui.Column().Children(func() { w.renderStreamServerLink(target) }) }, 350, 300)
	defer tt.Close()
	tt.Frame()
	if !tt.HasExactText(locales.LoadingConnection()) {
		t.Fatal("missing connection loading state")
	}
	replies <- errors.New("denied")
	waitForUI(t, tt.Frame, "connection error", func() bool { return tt.HasExactText("denied") })
	if err := tt.Click(locales.Retry()); err != nil {
		t.Fatal(err)
	}
	replies <- nil
	waitForUI(t, tt.Frame, "retried connection", func() bool { return tt.HasExactText("10.0 ± 2.0 ms") && !tt.HasExactText("denied") })
}

func TestStreamStatsPanel(t *testing.T) {
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7, StreamP2P: true, Streams: []stream.Info{{ID: "test", ClientID: 2, Transport: new(stream.TransportP2P), Bitrate: new(1500000), Viewers: new(9)}}}
	w, tt, flush := newTestHarnessWithStores(t, newFakeSessionService(snap), newTestStores(t.TempDir()))
	session := w.live.newSession(func() {}, &live.Config{Settings: live.Settings{Kbps: 4000}.Normalized(), Source: live.Source{Name: "Screen"}})
	session.streamID = "test"
	session.ready.Set(true)
	w.live.current.Set(session)
	w.live.viewerChanged(session, 11, true)
	w.live.viewerChanged(session, 12, true)
	flush()
	tt.Advance(300 * time.Millisecond)

	// Disabled by default: neither control bar nor submenu shows stream stats.
	if _, ok := tt.AccessNamed("直播统计"); ok {
		t.Fatal("stream stats button must be hidden until enabled in diagnostics")
	}
	if err := tt.Click("直播设置"); err != nil {
		t.Fatal(err)
	}
	flush()
	if tt.HasExactText("直播统计") {
		t.Fatal("stream stats must not appear in the stream submenu")
	}
	tt.Key(0, ui.KeyEscape)
	flush()

	// Enable stream stats from Diagnostics -> Connection & streams.
	w.settings.debugSection.Set(debugConnection)
	w.showSettings(settingsTabDebug)
	flush()
	if err := tt.Click("直播统计"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !w.live.statsEnabled.Peek() {
		t.Fatal("expected diagnostics switch to enable stream stats")
	}
	if cfg, err := w.configStore.Load(); err != nil || !cfg.Live.StreamStats {
		t.Fatalf("expected stream_stats persisted in config, got %+v err=%v", cfg.Live, err)
	}
	w.settings.open.Set(false)
	flush()
	tt.Advance(300 * time.Millisecond)

	if err := tt.Click("#11"); err != nil {
		t.Fatal(err)
	}
	flush()
	tt.Advance(300 * time.Millisecond)
	if !tt.HasExactText("#11 · 直播统计") || !tt.HasExactText("P2P · 1.50 Mbps") {
		t.Fatal("missing selected peer or server announcement")
	}
	w.live.viewerChanged(session, 11, false)
	flush()
	if !tt.HasExactText("4.00 Mbps") || !tt.HasExactText("1") {
		t.Fatal("overview did not use the active viewers and local target")
	}
	tt.Advance(4 * time.Second)
	if err := tt.Click("关闭直播统计"); err != nil {
		t.Fatal(err)
	}
	w.live.stop(false)
	watch := w.live.newSession(func() {}, nil)
	watch.streamID, watch.hostID = "test", 2
	w.live.current.Set(watch)
	w.live.expanded.Set(true)
	flush()
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click("直播统计"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !tt.HasExactText("#2 · 直播统计") || tt.HasExactText("观看成员") {
		t.Fatal("watcher must see only the publisher connection")
	}
	tt.Key(0, ui.KeyEscape)
	flush()
	if watch.statsOpen.Peek() || !w.live.expanded.Peek() {
		t.Fatal("Escape did not dismiss only statistics")
	}

	// Re-open stats, then turn off in Diagnostics -> overlay closes and button hides.
	if err := tt.Click("直播统计"); err != nil {
		t.Fatal(err)
	}
	flush()
	w.settings.debugSection.Set(debugConnection)
	w.showSettings(settingsTabDebug)
	flush()
	if err := tt.Click("直播统计"); err != nil {
		t.Fatal(err)
	}
	flush()
	w.settings.open.Set(false)
	flush()
	tt.Advance(300 * time.Millisecond)
	if watch.statsOpen.Peek() {
		t.Fatal("disabling stream stats must close open stats panel")
	}
	if _, ok := tt.AccessNamed("直播统计"); ok {
		t.Fatal("disabling stream stats must hide the control bar button")
	}
}

func TestLiveStageKeepsBlackCanvasAndThemedControls(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7, StreamP2P: true}), nil)
	watch := w.live.newSession(func() {}, nil)
	watch.title = "Test"
	w.live.current.Set(watch)
	flush()
	tt.SetDark(true)
	for _, mode := range []int{2, 1, 2, 0} {
		w.themeMode.Set(mode)
		w.live.expanded.Set(false)
		flush()
		tt.Advance(400 * time.Millisecond)
		preview, ok := tt.Find(locales.LiveStage())
		if !ok {
			t.Fatal("missing preview")
		}
		if bg := tt.Image().RGBAAt(int(preview.X+12), int(preview.Center().Y)); bg.R != 0 || bg.G != 0 || bg.B != 0 {
			t.Errorf("mode=%d: preview background=%v", mode, bg)
		}
		tt.ClickAt(preview.Center())
		flush()
		tt.Advance(400 * time.Millisecond)
		stage, ok := tt.Find("直播画面")
		if !ok {
			t.Fatal("missing stage")
		}
		img := tt.Image()
		hint, ok := tt.Find(locales.ConnectingStream())
		if !ok {
			t.Fatal("missing connection hint")
		}
		var brightest uint8
		for y := int(hint.Y); y < int(hint.Y+hint.H); y++ {
			for x := int(hint.X); x < int(hint.X+hint.W); x++ {
				brightest = max(brightest, img.RGBAAt(x, y).G)
			}
		}
		// On black, neutral text needs at least #757575 for 4.5:1 contrast.
		if brightest < 0x75 {
			t.Errorf("mode=%d: connection hint too dim: %d", mode, brightest)
		}
		bg := img.RGBAAt(int(stage.X+stage.W/4), int(stage.Y+stage.H/2))
		full, ok := tt.Find("全屏")
		if !ok {
			t.Fatal("missing fullscreen control")
		}
		controls := img.RGBAAt(int(full.X+3), int(full.Y+3))
		dark := mode != 2
		if bg.R != 0 || bg.G != 0 || bg.B != 0 || (controls.R < 128) != dark {
			t.Errorf("mode=%d: background=%v controls=%v", mode, bg, controls)
		}
	}
}

func TestLiveInterruptionFollowsSession(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7, StreamP2P: true}), nil)
	watch := w.live.newSession(func() {}, nil)
	w.live.current.Set(watch)
	watch.display.OnReconnecting(true)
	flush()
	if _, ok := tt.Find(locales.Reconnecting()); !ok {
		t.Fatal("missing reconnect hint")
	}
	host := w.live.newSession(func() {}, &live.Config{})
	w.live.current.Set(host)
	host.display.OnAudioLost(true)
	watch.display.OnReconnecting(false)
	flush()
	if _, ok := tt.Find(locales.StreamAudioLost()); !ok {
		t.Fatal("missing audio hint")
	}
	host.display.OnAudioLost(false)
	flush()
	if _, ok := tt.Find(locales.StreamAudioLost()); ok {
		t.Fatal("audio hint remains after recovery")
	}
}

func TestLivePreviewFollowsWindowAndChannel(t *testing.T) {
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7}
	w, tt, flush := newTestHarness(t, newFakeSessionService(snap), nil)
	if w.live.settings.Peek().SoftwareOnly {
		t.Fatal("hardware acceleration should be enabled by default")
	}
	for _, label := range []string{"共享屏幕", "开启摄像头"} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("missing %s", label)
		}
		_ = tt.Click(label)
		if w.live.picker.Peek() != nil {
			t.Fatalf("opened %s without STREAM_P2P", label)
		}
	}
	snap.StreamP2P = true
	w.applySnapshot(snap)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := w.live.newSession(cancel, &live.Config{Settings: live.Settings{}.Normalized()})
	session.ready.Set(true)
	w.live.current.Set(session)
	flush()
	for _, text := range []string{"", "1\n2\n3\n4\n5"} {
		if text != "" {
			w.composer.InsertText(text)
		}
		tt.Advance(300 * time.Millisecond)
		preview, ok := tt.Find(locales.LiveStage())
		toolbar, found := tt.Find(locales.FormatToolbar())
		if !ok || !found || preview.Y+preview.H >= toolbar.Y {
			t.Fatalf("preview %v must stay above composer toolbar %v", preview, toolbar)
		}
	}
	if err := tt.Click("展开画面"); err != nil {
		t.Fatal(err)
	}
	stage, _ := tt.Find("直播画面")
	back, ok := tt.Find("返回聊天")
	if !ok || back.X > stage.X+32 || back.Y > stage.Y+32 {
		t.Errorf("back button outside top left corner: %v in %v", back, stage)
	}
	tt.Advance(4 * time.Second)
	for _, label := range []string{"返回聊天", "全屏", "停止直播"} {
		if _, ok := tt.Find(label); ok {
			t.Errorf("%s still visible after idle", label)
		}
	}
	tt.MoveTo(ui.Point{X: stage.X + 80, Y: stage.Y + 80})
	if err := tt.Click("全屏"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("直播设置"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.Find("更改直播"); !ok {
		t.Fatal("missing stream menu")
	}
	tt.Advance(4 * time.Second)
	if _, ok := tt.Find("更改直播"); !ok {
		t.Fatal("idle timeout closed the stream menu")
	}
	tt.Key(0, ui.KeyEscape)
	for _, open := range []bool{true, false} {
		if err := tt.Click("选择麦克风"); err != nil {
			t.Fatal(err)
		}
		if _, visible := tt.Find("输入设备"); visible != open {
			t.Fatalf("live microphone panel visible=%t, want %t", visible, open)
		}
	}
	session.display.SetPreview(&live.Frame{
		Format: "nv12", Width: 16, Height: 16, Strides: [3]int{16, 16},
		Planes: [3][]byte{make([]byte, 256), make([]byte, 128)},
	})
	tt.Advance(100 * time.Millisecond)
	if !tt.HasExactText("16p 30 FPS") {
		t.Fatal("missing preview frame")
	}
	tt.SetWindowActive(false)
	if tt.HasExactText("16p 30 FPS") || session.display.FrameBytes() != 0 {
		t.Fatal("paused preview kept the previous frame")
	}
	if _, ok := tt.Find("已暂停本地预览"); !ok || !session.display.Paused.Load() || ctx.Err() != nil {
		t.Fatal("losing focus should pause only the preview")
	}
	tt.SetWindowActive(true)
	if session.display.Paused.Load() {
		t.Fatal("preview did not resume")
	}
	tt.SetWindowHidden(true)
	if !session.display.Paused.Load() || ctx.Err() != nil {
		t.Fatal("minimizing should pause only the preview")
	}
	tt.SetWindowHidden(false)
	tt.Key(0, ui.KeyEscape)
	flush()
	if w.live.fullscreen.Peek() || !w.live.expanded.Peek() {
		t.Fatal("Escape should leave full screen")
	}
	if err := tt.Click("返回聊天"); err != nil {
		t.Fatal(err)
	}
	if w.live.expanded.Peek() || w.live.current.Peek() != session || ctx.Err() != nil {
		t.Fatal("back should minimize without stopping the stream")
	}
	snap.SelfChannelID++
	w.applySnapshot(snap)
	flush()
	if ctx.Err() == nil || w.live.current.Peek() != nil || w.live.expanded.Peek() {
		t.Fatal("live session survived a channel change")
	}
}
