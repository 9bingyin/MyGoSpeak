package desktop

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

type sentRecord struct {
	target ts.TextMessageTarget
	peerID ts.ClientID
	body   string
}

type fakeService struct {
	mu           sync.Mutex
	snapshot     teamspeak.ServerSnapshot
	listeners    map[uint64]func(teamspeak.ServerSnapshot)
	nextListener uint64

	connectCalls []teamspeak.ConnectParams
	sentMessages []sentRecord
	micChanges   []bool
	spkChanges   []bool
	moveCalls    []ts.ChannelID
	sendErr      error

	connectedCh chan struct{}
	sentCh      chan struct{}
	micCh       chan struct{}
	spkCh       chan struct{}
}

func newFakeService(initial teamspeak.ServerSnapshot) *fakeService {
	return &fakeService{
		snapshot:    initial,
		listeners:   make(map[uint64]func(teamspeak.ServerSnapshot)),
		connectedCh: make(chan struct{}, 4),
		sentCh:      make(chan struct{}, 4),
		micCh:       make(chan struct{}, 4),
		spkCh:       make(chan struct{}, 4),
	}
}

func (f *fakeService) Snapshot() teamspeak.ServerSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot
}

func (f *fakeService) OnChange(fn func(teamspeak.ServerSnapshot)) func() {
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

func (f *fakeService) publish(snap teamspeak.ServerSnapshot) {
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

func (f *fakeService) Connect(_ context.Context, params teamspeak.ConnectParams) error {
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

func (f *fakeService) Reconnect(ctx context.Context) error {
	f.mu.Lock()
	var last teamspeak.ConnectParams
	if len(f.connectCalls) > 0 {
		last = f.connectCalls[len(f.connectCalls)-1]
	}
	f.mu.Unlock()
	return f.Connect(ctx, last)
}

func (f *fakeService) Disconnect(_ context.Context) error {
	f.mu.Lock()
	snap := f.snapshot
	snap.Status = ts.StatusDisconnected
	f.mu.Unlock()
	f.publish(snap)
	return nil
}

func (f *fakeService) MoveToChannel(_ context.Context, _ uint64, channelID ts.ChannelID, _ string) error {
	f.mu.Lock()
	f.moveCalls = append(f.moveCalls, channelID)
	snap := f.snapshot
	snap.SelfChannelID = channelID
	f.mu.Unlock()
	f.publish(snap)
	return nil
}

func (f *fakeService) SendMessage(_ context.Context, _ uint64, target ts.TextMessageTarget, peerID ts.ClientID, message string) error {
	f.mu.Lock()
	if f.sendErr != nil {
		err := f.sendErr
		f.mu.Unlock()
		return err
	}
	f.sentMessages = append(f.sentMessages, sentRecord{target: target, peerID: peerID, body: message})
	snap := f.snapshot
	snap.Messages = append(snap.Messages, teamspeak.ChatMessage{
		ID:         uint64(len(snap.Messages) + 1),
		Target:     target,
		ChannelID:  snap.SelfChannelID,
		PeerID:     peerID,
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

func (f *fakeService) SetMicrophoneMuted(_ context.Context, muted bool) error {
	f.mu.Lock()
	f.micChanges = append(f.micChanges, muted)
	snap := f.snapshot
	snap.MicrophoneMuted = muted
	f.mu.Unlock()

	f.publish(snap)
	select {
	case f.micCh <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeService) SetSpeakerMuted(_ context.Context, muted bool) error {
	f.mu.Lock()
	f.spkChanges = append(f.spkChanges, muted)
	snap := f.snapshot
	snap.SpeakerMuted = muted
	f.mu.Unlock()

	f.publish(snap)
	select {
	case f.spkCh <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeService) ChannelDetails(_ context.Context, _ uint64, channelID ts.ChannelID) (ts.Channel, error) {
	desc := "测试频道描述"
	return ts.Channel{ID: channelID, Name: "Lobby", Description: &desc}, nil
}

func newTestHarness(svc Service, bookmarks *storage.BookmarkStore) (*Window, *ui.Tester, func()) {
	var mu sync.Mutex
	var queued []func()

	win := NewWindow(svc, bookmarks, func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
	})

	drain := func() {
		mu.Lock()
		pending := queued
		queued = nil
		mu.Unlock()
		for _, fn := range pending {
			fn()
		}
	}

	tester := ui.NewTester(func(c *ui.Context) {
		drain()
		win.View(c)
	}, 1120, 720)

	return win, tester, tester.Frame
}

func TestWindowEmptyStateAndConnectFlow(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	bookmarks := storage.NewBookmarkStore(t.TempDir())

	win, tester, flush := newTestHarness(svc, bookmarks)
	defer win.Close()

	if _, ok := tester.Find("连接服务器"); !ok {
		t.Fatalf("expected empty state connect button")
	}

	if err := tester.Click("连接服务器"); err != nil {
		t.Fatalf("click connect button: %v", err)
	}
	if !win.connectForm.open {
		t.Fatalf("expected connect modal to open")
	}

	win.connectForm.address = "127.0.0.1:9987"
	win.connectForm.nickname = "Alice"
	win.connectForm.name = "My Server"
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

	saved, err := bookmarks.Load()
	if err != nil {
		t.Fatalf("load saved bookmarks: %v", err)
	}
	if len(saved) != 1 || saved[0].Name != "My Server" {
		t.Fatalf("expected bookmark saved, got %+v", saved)
	}
}

func TestWindowChatAndVoiceControls(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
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

	win, tester, flush := newTestHarness(svc, nil)
	defer win.Close()

	if _, ok := tester.Find("欢迎加入频道"); !ok {
		t.Fatalf("expected existing channel message to render")
	}

	// Send a message into the current channel.
	win.composerText = "你好 TeamSpeak"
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

	// Toggle microphone mute and speaker deafen controls.
	if err := tester.Click("闭麦"); err != nil {
		t.Fatalf("click mic toggle: %v", err)
	}
	select {
	case <-svc.micCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SetMicrophoneMuted")
	}
	flush()

	if err := tester.Click("静音"); err != nil {
		t.Fatalf("click speaker toggle: %v", err)
	}
	select {
	case <-svc.spkCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SetSpeakerMuted")
	}
	flush()

	svc.mu.Lock()
	if len(svc.micChanges) != 1 || !svc.micChanges[0] {
		t.Fatalf("expected mic muted=true, got %+v", svc.micChanges)
	}
	if len(svc.spkChanges) != 1 || !svc.spkChanges[0] {
		t.Fatalf("expected speaker muted=true, got %+v", svc.spkChanges)
	}
	svc.mu.Unlock()

	// Toggle the on-demand right-hand inspector via the toolbar button.
	if err := tester.Click("显示检查器"); err != nil {
		t.Fatalf("open inspector: %v", err)
	}
	if !win.inspectorOpen {
		t.Fatalf("expected inspector to open")
	}
	if _, ok := tester.Find("服务器信息"); !ok {
		t.Fatalf("expected server inspector heading to render")
	}
	if err := tester.Click("关闭检查器"); err != nil {
		t.Fatalf("close inspector: %v", err)
	}
	if win.inspectorOpen {
		t.Fatalf("expected inspector to close")
	}
}

type fakeAudioSettingsService struct {
	mu           sync.Mutex
	settings     storage.AudioSettings
	stats        audioengine.Stats
	inputs       []audioengine.Device
	outputs      []audioengine.Device
	applyErr     error
	loadedCh     chan struct{}
	appliedCh    chan storage.AudioSettings
	audioApps    []audioengine.AudioApp
	audioAppsErr error
	appAudioID   string
	appAudioVol  float64
	appLoadedCh  chan struct{}
	appStartedCh chan string
	appStoppedCh chan struct{}
	appVolCh     chan float64
	startBlockCh chan struct{}
	appAudioCb   func(string)
}

func (f *fakeAudioSettingsService) InputDevices() ([]audioengine.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) > 0 {
		return f.inputs, nil
	}
	return []audioengine.Device{{ID: "mic-1", Name: "USB Mic", IsDefault: true}}, nil
}

func (f *fakeAudioSettingsService) OutputDevices() ([]audioengine.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.outputs) > 0 {
		return f.outputs, nil
	}
	return []audioengine.Device{{ID: "spk-1", Name: "Headset", IsDefault: true}}, nil
}

func (f *fakeAudioSettingsService) Settings() storage.AudioSettings {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settings
}

func (f *fakeAudioSettingsService) ApplySettings(s storage.AudioSettings) error {
	f.mu.Lock()
	if f.applyErr != nil {
		err := f.applyErr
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

func (f *fakeAudioSettingsService) Stats() (audioengine.Stats, error) {
	f.mu.Lock()
	st := f.stats
	ch := f.loadedCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return st, nil
}

func (f *fakeAudioSettingsService) AudioApps() ([]audioengine.AudioApp, error) {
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

func (f *fakeAudioSettingsService) StartAppAudio(appID string) error {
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

func (f *fakeAudioSettingsService) StopAppAudio() error {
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

func (f *fakeAudioSettingsService) SetAppAudioVolume(volume float64) error {
	f.mu.Lock()
	f.appAudioVol = volume
	ch := f.appVolCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- volume:
		default:
		}
	}
	return nil
}

func (f *fakeAudioSettingsService) AppAudioState() (string, float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appAudioID, f.appAudioVol
}

func (f *fakeAudioSettingsService) SetAppAudioCallback(fn func(string)) {
	f.mu.Lock()
	f.appAudioCb = fn
	f.mu.Unlock()
}

func TestWindowAudioSettingsModalTogglesDSP(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Alice"})
	audioSvc := &fakeAudioSettingsService{
		settings: storage.DefaultAudioSettings(),
		stats: audioengine.Stats{
			JitterBufferMs:  40,
			PacketsReceived: 120,
			FramesFEC:       2,
		},
		loadedCh:  make(chan struct{}, 4),
		appliedCh: make(chan storage.AudioSettings, 4),
	}
	audioStore := storage.NewAudioSettingsStore(t.TempDir())

	win, tester, flush := newTestHarness(svc, nil)
	defer win.Close()
	win.SetAudioControls(audioSvc, audioStore)
	flush()

	if err := tester.Click("音频设置"); err != nil {
		t.Fatalf("open audio settings: %v", err)
	}
	if !win.audioModal.open {
		t.Fatalf("expected audio settings modal to open")
	}

	// Wait for async device & stats load to settle.
	select {
	case <-audioSvc.loadedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for async audio settings load")
	}
	// Give the goroutine a moment to queue the dispatch closure, then flush UI frames.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if win.audioModal.hasStats {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, ok := tester.Find("自动平衡成员音量"); !ok {
		t.Fatalf("expected auto leveling toggle label")
	}
	if _, ok := tester.Find("回声消除"); !ok {
		t.Fatalf("expected echo cancellation toggle label")
	}
	if _, ok := tester.Find("语音引擎诊断"); !ok {
		t.Fatalf("expected audio diagnostics section")
	}

	if err := tester.Click("启用麦克风降噪"); err != nil {
		t.Fatalf("toggle noise suppression: %v", err)
	}
	select {
	case got := <-audioSvc.appliedCh:
		if got.NoiseSuppression {
			t.Fatalf("expected NoiseSuppression=false after toggle")
		}
		if !got.EchoCancellation {
			t.Fatalf("expected EchoCancellation to stay true")
		}
		if !got.AutoLeveling {
			t.Fatalf("expected AutoLeveling to stay true")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ApplySettings")
	}

	// Wait for store.Save to finish after ApplySettings succeeded.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := audioStore.Load()
		if err == nil && !saved.NoiseSuppression {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	saved, err := audioStore.Load()
	if err != nil {
		t.Fatalf("load persisted audio settings: %v", err)
	}
	if saved.NoiseSuppression {
		t.Fatalf("expected persisted NoiseSuppression=false, got %+v", saved)
	}

	if err := tester.Click("完成"); err != nil {
		t.Fatalf("close audio settings: %v", err)
	}
	if win.audioModal.open {
		t.Fatalf("expected audio settings modal closed")
	}
}

func TestBuildDeviceOptionsDisambiguatesNamesAndPreservesOfflineSelection(t *testing.T) {
	devices := []audioengine.Device{
		{ID: "usb-a", Name: "USB Audio"},
		{ID: "usb-b", Name: "USB Audio"},
	}

	opts, labels, selected := buildDeviceOptions(devices, "usb-b")
	if len(labels) != 3 {
		t.Fatalf("expected 3 options, got %v", labels)
	}
	if labels[1] == labels[2] {
		t.Fatalf("expected duplicate device names to be disambiguated, got %v", labels)
	}
	if gotID := resolveDeviceID(opts, selected); gotID != "usb-b" {
		t.Fatalf("expected selected ID usb-b, got %q", gotID)
	}

	// Saved offline device must remain bound to its original ID instead of resetting to "".
	optsOffline, _, selectedOffline := buildDeviceOptions(devices, "missing-mic")
	if gotID := resolveDeviceID(optsOffline, selectedOffline); gotID != "missing-mic" {
		t.Fatalf("expected offline device ID preserved, got %q", gotID)
	}
}

func TestWindowSessionSwitchResetsPrivatePeerAndSendFailurePreservesDraft(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	svc.sendErr = errors.New("network down")

	win, _, flush := newTestHarness(svc, nil)
	defer win.Close()

	win.openPrivateChat(ts.ClientEntry{ID: 99, Nickname: "Bob"})
	win.composerText = "unsent draft"
	win.sendCurrentMessage()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if win.composerText == "unsent draft" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if win.composerText != "unsent draft" {
		t.Fatalf("expected failed send to restore draft, got %q", win.composerText)
	}

	// Switching to a new session generation must clear private peer state.
	svc.publish(teamspeak.ServerSnapshot{
		SessionGen: 2,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	flush()

	if win.privatePeerID != 0 || win.chatTab == 2 {
		t.Fatalf("expected session switch to reset private peer, got peer=%d tab=%d", win.privatePeerID, win.chatTab)
	}
}

func TestWindowHIGSidebarShortcutsPaletteAndDeleteAlert(t *testing.T) {
	bookmarks := storage.NewBookmarkStore(t.TempDir())
	initialBM := []storage.Bookmark{
		{ID: "bm-1", Name: "Work TS", Address: "ts.work.local:9987", Nickname: "Alice"},
	}
	if err := bookmarks.Save(initialBM); err != nil {
		t.Fatalf("seed bookmarks: %v", err)
	}

	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	win, tester, flush := newTestHarness(svc, bookmarks)
	defer win.Close()

	// Welcome view should surface saved bookmarks directly for one-click connection.
	if _, ok := tester.Find("已保存的服务器"); !ok {
		t.Fatalf("expected saved bookmarks section in welcome view")
	}
	if _, ok := tester.Find("Work TS"); !ok {
		t.Fatalf("expected seeded bookmark in welcome view")
	}

	// Toggle sidebar and inspector via toolbar & shortcuts.
	if err := tester.Click("隐藏侧边栏"); err != nil {
		t.Fatalf("hide sidebar: %v", err)
	}
	if win.sidebarOpen {
		t.Fatalf("expected sidebar closed")
	}
	tester.Key(ui.Cmd, ui.KeyB)
	if !win.sidebarOpen {
		t.Fatalf("expected Cmd+B to reopen sidebar")
	}

	tester.Key(ui.Cmd, ui.KeyI)
	if !win.inspectorOpen {
		t.Fatalf("expected Cmd+I to open inspector")
	}
	tester.Key(ui.Cmd, ui.KeyI)
	if win.inspectorOpen {
		t.Fatalf("expected Cmd+I to close inspector")
	}

	// Open command palette with Cmd+K and close with Escape.
	tester.Key(ui.Cmd, ui.KeyK)
	if !win.paletteState.Open {
		t.Fatalf("expected Cmd+K to open command palette")
	}
	tester.Key(0, ui.KeyEscape)
	if win.paletteState.Open {
		t.Fatalf("expected Escape to close command palette")
	}

	// Destructive delete alert must default to Cancel on Enter (Apple HIG),
	// and only delete when explicitly clicking "删除".
	win.requestDeleteBookmark(initialBM[0])
	flush()
	if !win.deleteConfirm.open {
		t.Fatalf("expected delete confirmation alert open")
	}
	tester.Key(0, ui.KeyEnter)
	if len(win.savedBookmarks) != 1 {
		t.Fatalf("expected Enter on destructive alert to cancel, got %d bookmarks", len(win.savedBookmarks))
	}

	win.requestDeleteBookmark(initialBM[0])
	flush()
	if err := tester.Click("删除"); err != nil {
		t.Fatalf("click destructive delete button: %v", err)
	}
	if len(win.savedBookmarks) != 0 {
		t.Fatalf("expected bookmark deleted, got %+v", win.savedBookmarks)
	}
}

func TestWindowConnectingShowsRawDebugLogsAndDisconnectReturnsWelcome(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Address:    "voice01.example.com",
		Nickname:   "Alice",
		Status:     ts.StatusConnecting,
		ConnectLogs: []string{
			`time=22:55:01.000 level=DEBUG msg="trying tsdns direct" domain=voice01.example.com`,
		},
	})

	win, tester, flush := newTestHarness(svc, nil)
	defer win.Close()

	if _, ok := tester.Find("正在连接到 voice01.example.com"); !ok {
		t.Fatalf("expected connecting progress header")
	}
	if _, ok := tester.Find(`time=22:55:01.000 level=DEBUG msg="trying tsdns direct" domain=voice01.example.com`); !ok {
		t.Fatalf("expected raw debug log line to render while connecting")
	}
	if _, ok := tester.Find("重新连接"); ok {
		t.Fatalf("must not display '重新连接' during initial connection")
	}

	// Simulate connected state with chat messages, then disconnect: must return to welcome screen.
	svc.publish(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Address:    "voice01.example.com",
		Nickname:   "Alice",
		Status:     ts.StatusConnected,
		Messages: []teamspeak.ChatMessage{
			{ID: 1, Target: ts.TextMessageTargetChannel, SenderName: "Bob", Body: "hello", SentAt: time.Now()},
		},
	})
	flush()
	if _, ok := tester.Find("hello"); !ok {
		t.Fatalf("expected chat message while connected")
	}

	svc.publish(teamspeak.ServerSnapshot{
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
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Alice"})
	audioSvc := &fakeAudioSettingsService{
		settings: storage.DefaultAudioSettings(),
		audioApps: []audioengine.AudioApp{
			{ID: "app:netease", Name: "网易云音乐", Active: true},
			{ID: "app:firefox", Name: "Firefox", Active: false},
		},
		appAudioVol:  0.5,
		appLoadedCh:  make(chan struct{}, 4),
		appStartedCh: make(chan string, 4),
		appStoppedCh: make(chan struct{}, 4),
		appVolCh:     make(chan float64, 4),
	}

	win, tester, flush := newTestHarness(svc, nil)
	defer win.Close()
	win.SetAudioControls(audioSvc, nil)
	flush()

	if err := tester.Click("共享应用音频"); err != nil {
		t.Fatalf("open app audio popover: %v", err)
	}
	if !win.appAudio.open {
		t.Fatalf("expected app audio popover to open")
	}

	select {
	case <-audioSvc.appLoadedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for async audio apps load")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if len(win.appAudio.apps) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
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
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if win.appAudio.activeID == "app:netease" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := tester.Find("停止共享"); !ok {
		t.Fatalf("expected '停止共享' button while app audio is active")
	}

	win.setAppAudioVolume(0.0)
	select {
	case gotVol := <-audioSvc.appVolCh:
		if gotVol != 0.0 {
			t.Fatalf("expected SetAppAudioVolume(0.0), got %v", gotVol)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SetAppAudioVolume(0.0)")
	}

	if err := tester.Click("停止共享"); err != nil {
		t.Fatalf("click stop sharing: %v", err)
	}
	select {
	case <-audioSvc.appStoppedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for StopAppAudio")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if win.appAudio.activeID == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if win.appAudio.activeID != "" {
		t.Fatalf("expected activeID cleared after stopping, got %q", win.appAudio.activeID)
	}
}

func TestWindowAppAudioGuardsDisconnectRaceAndNaturalExit(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	blockCh := make(chan struct{})
	audioSvc := &fakeAudioSettingsService{
		settings:     storage.DefaultAudioSettings(),
		audioApps:    []audioengine.AudioApp{{ID: "app:netease", Name: "网易云音乐", Active: true}},
		appAudioVol:  0.5,
		startBlockCh: blockCh,
		appStartedCh: make(chan string, 4),
		appStoppedCh: make(chan struct{}, 4),
	}

	win, _, flush := newTestHarness(svc, nil)
	defer win.Close()
	win.SetAudioControls(audioSvc, nil)
	flush()

	// Start sharing, then disconnect before StartAppAudio finishes.
	win.selectAppAudio(audioengine.AudioApp{ID: "app:netease", Name: "网易云音乐"})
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
	stopped := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		select {
		case <-audioSvc.appStoppedCh:
			stopped = true
		default:
		}
		if stopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !stopped {
		t.Fatalf("expected stale StartAppAudio after session switch to trigger StopAppAudio")
	}
	flush()
	if win.appAudio.activeID != "" {
		t.Fatalf("expected stale StartAppAudio not to re-light UI, got %q", win.appAudio.activeID)
	}

	// Natural exit callback from voice pipeline must clear activeID on UI thread.
	win.appAudio.activeID = "app:netease"
	win.appAudio.activeName = "网易云音乐"
	audioSvc.mu.Lock()
	cb := audioSvc.appAudioCb
	audioSvc.mu.Unlock()
	if cb == nil {
		t.Fatalf("expected SetAppAudioCallback registered")
	}
	cb("")
	flush()
	if win.appAudio.activeID != "" || win.appAudio.activeName != "" {
		t.Fatalf("expected natural exit callback to clear UI state, got (%q, %q)", win.appAudio.activeID, win.appAudio.activeName)
	}
}
