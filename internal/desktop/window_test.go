package desktop

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/myteamspeak"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

type sentRecord struct {
	target ts.TextMessageTarget
	peerID ts.ClientID
	body   string
}

type awayRecord struct {
	away    bool
	message string
}

func (f *fakeService) DownloadArtwork(context.Context, uint64, teamspeak.Artwork) ([]byte, error) {
	return nil, errors.ErrUnsupported
}
func (f *fakeService) SendImage(ctx context.Context, gen uint64, channel ts.ChannelID, image *teamspeak.ImageUpload) error {
	if channel != f.Snapshot().SelfChannelID || len(image.Data) == 0 {
		return errors.New("bad channel or empty image")
	}
	return f.SendMessage(ctx, gen, ts.TextMessageTargetChannel, 0, image.Caption)
}
func (f *fakeService) DownloadChannelImage(context.Context, uint64, ts.ChannelID, string) ([]byte, error) {
	if f.channelImage == nil {
		return nil, errors.ErrUnsupported
	}
	return f.channelImage, nil
}
func (f *fakeService) PublishProfile(context.Context, teamspeak.MemberTarget, myteamspeak.VoiceProfile) error {
	return nil
}
func (f *fakeService) UploadAvatar(context.Context, teamspeak.MemberTarget, []byte) error { return nil }
func (f *fakeService) MemberConnection(context.Context, teamspeak.MemberTarget) (ts.ClientConnectionInfo, error) {
	return ts.ClientConnectionInfo{}, nil
}
func (f *fakeService) ActOnMember(context.Context, teamspeak.MemberTarget, teamspeak.MemberAction, string, time.Duration) error {
	return nil
}
func (f *fakeAudioSettingsService) SetMemberGains(uint64, map[ts.ClientID]float64) {}

type fakeService struct {
	mu           sync.Mutex
	snapshot     teamspeak.ServerSnapshot
	listeners    map[uint64]func(teamspeak.ServerSnapshot)
	nextListener uint64

	channelImage []byte
	connectCalls []teamspeak.ConnectParams
	sentMessages []sentRecord
	micChanges   []bool
	spkChanges   []bool
	awayChanges  []awayRecord
	moveCalls    []ts.ChannelID
	sendErr      error

	connectedCh  chan struct{}
	sentCh       chan struct{}
	sendFailedCh chan struct{}
	micCh        chan struct{}
	spkCh        chan struct{}
	awayCh       chan awayRecord
}

func newFakeService(initial teamspeak.ServerSnapshot) *fakeService {
	return &fakeService{
		snapshot:     initial,
		listeners:    make(map[uint64]func(teamspeak.ServerSnapshot)),
		connectedCh:  make(chan struct{}, 4),
		sentCh:       make(chan struct{}, 4),
		sendFailedCh: make(chan struct{}, 4),
		micCh:        make(chan struct{}, 4),
		spkCh:        make(chan struct{}, 4),
		awayCh:       make(chan awayRecord, 8),
	}
}

func (f *fakeService) RoundTrip() (tsclient.RoundTripEstimate, bool) {
	snap := f.Snapshot()
	return tsclient.RoundTripEstimate{Mean: snap.RoundTrip}, snap.HasRoundTrip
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
		select {
		case f.sendFailedCh <- struct{}{}:
		default:
		}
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

func (f *fakeService) SetAway(_ context.Context, away bool, message string) error {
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

func newTestHarness(t *testing.T, svc Service, bookmarks *storage.ProfileStore) (*Window, *ui.Tester, func()) {
	t.Helper()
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

	tester := ui.NewTester(win.View, 1120, 720)
	flush := func() {
		drain()
		tester.Frame()
	}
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

	return win, tester, flush
}

func TestWindowPreferencesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	t.Run("save", func(t *testing.T) {
		svc := newFakeService(teamspeak.ServerSnapshot{})
		w, _, flush := newTestHarness(t, svc, storage.NewProfileStore(dir, nil))
		w.themeMode.Set(1)
		w.bookmarksExpanded.Set(false)
		w.sidebarOpen.Set(false)
		svc.publish(teamspeak.ServerSnapshot{MicrophoneMuted: true, SpeakerMuted: true, Away: true})
		flush()
		w.sidebarWidth.Set(410)
		flush()
	})
	svc := newFakeService(teamspeak.ServerSnapshot{})
	w, _, flush := newTestHarness(t, svc, storage.NewProfileStore(dir, nil))
	flush()
	if w.themeMode.Peek() != 1 || w.bookmarksExpanded.Peek() || w.sidebarOpen.Peek() || w.sidebarWidth.Peek() != 410 {
		t.Fatal("window preferences did not survive restart")
	}
	if snap := svc.Snapshot(); !snap.MicrophoneMuted || !snap.SpeakerMuted || snap.Away {
		t.Fatal("expected only manual mute settings to survive restart")
	}
}

func TestWindowEmptyStateAndConnectFlow(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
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

	win, tester, flush := newTestHarness(t, svc, nil)

	if _, ok := tester.Find("欢迎加入频道"); !ok {
		t.Fatalf("expected existing channel message to render")
	}

	// Send a message into the current channel.
	win.composerText.Set("你好 TeamSpeak")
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
	if after, ok := tester.Find("设为离开"); !ok || after != afkBefore {
		t.Fatalf("mute controls moved AFK from %v to %v", afkBefore, after)
	}

	svc.mu.Lock()
	if len(svc.micChanges) != 1 || !svc.micChanges[0] {
		t.Fatalf("expected mic muted=true, got %+v", svc.micChanges)
	}
	if len(svc.spkChanges) != 1 || !svc.spkChanges[0] {
		t.Fatalf("expected speaker muted=true, got %+v", svc.spkChanges)
	}
	svc.mu.Unlock()

	// Right-hand inspector has been completely removed.
	if _, ok := tester.Find("显示检查器"); ok {
		t.Fatalf("must not render removed right-hand inspector toggle")
	}
}

type fakeAudioSettingsService struct {
	mu             sync.Mutex
	settings       storage.AudioSettings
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

	appliedCh    chan storage.AudioSettings
	audioApps    []audioengine.AudioApp
	audioAppsErr error
	appAudioID   string
	appLoadedCh  chan struct{}
	appStartedCh chan string
	appStoppedCh chan struct{}
	startBlockCh chan struct{}
	appAudioCb   func(string)
}

func (f *fakeAudioSettingsService) InputDevices() ([]audioengine.Device, error) {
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

func (f *fakeAudioSettingsService) MonitorMicrophone(ctx context.Context, level func(float64)) error {
	level(-12)
	<-ctx.Done()
	return nil
}
func (f *fakeAudioSettingsService) SetDiagnostics(enabled bool) error {
	f.diagnostics = enabled
	return nil
}
func (f *fakeAudioSettingsService) Stats() (audioengine.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats, nil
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

func (f *fakeAudioSettingsService) AppAudioState() (string, float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appAudioID, f.settings.AppAudioVolume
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

		appliedCh: make(chan storage.AudioSettings, 4),
	}
	audioStore := storage.NewAudioSettingsStore(t.TempDir())

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc, audioStore)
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

	for _, want := range []string{"语音", "麦克风", "扬声器", "麦克风音量", "扬声器音量", "麦克风调试", "噪音抑制", "回声抵消", "自动平衡成员音量"} {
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
	if err := tester.Click("Debug"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if _, ok := tester.Find("120"); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, want := range []string{"40 ms", "120", "RNNoise", "AEC3", "-21 LUFS"} {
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

	// Wait for store.Save to finish after ApplySettings succeeded.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := audioStore.Load()
		if err == nil && saved.NoiseSuppression == storage.NoiseOff {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	saved, err := audioStore.Load()
	if err != nil {
		t.Fatalf("load persisted audio settings: %v", err)
	}
	if saved.NoiseSuppression != storage.NoiseOff || saved.TargetLUFS != -21 {
		t.Fatalf("expected persisted NoiseSuppression=off, got %+v", saved)
	}

	// Switch tabs inside the Discord-style two-column settings modal.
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

func TestWindowDeviceSelectBindsExactIDAcrossDuplicateNames(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Bingyin"})
	audioSvc := &fakeAudioSettingsService{
		settings: storage.DefaultAudioSettings(),
		inputs: []audioengine.Device{
			{ID: "id-1", Name: "Mic"},
			{ID: "id-2", Name: "Mic"},
			{ID: "id-3", Name: "Mic #2"},
		},
		outputs: []audioengine.Device{{ID: "spk-1", Name: "Headset", IsDefault: true}},

		appliedCh: make(chan storage.AudioSettings, 4),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc, nil)
	flush()

	if err := tester.Click("音频设置"); err != nil {
		t.Fatalf("open audio settings: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if len(win.quickInputDevices.Peek()) == 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Open the native SelectBase dropdown for Microphone:
	// "Mic", "Mic", "Mic #2" must all have distinct display labels and bind their exact IDs.
	if err := tester.Click("麦克风"); err != nil {
		t.Fatalf("open mic SelectBase popup: %v", err)
	}
	if err := tester.Click("Mic #2 #2"); err != nil {
		t.Fatalf("choose 3rd device option (Mic #2 #2 -> id-3): %v", err)
	}
	select {
	case got := <-audioSvc.appliedCh:
		if got.InputDeviceID != "id-3" {
			t.Fatalf("expected InputDeviceID=id-3 for 3rd device, got %q", got.InputDeviceID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ApplySettings(id-3)")
	}
	flush()

	// Picking the 2nd duplicate "Mic" (displayed as "Mic #2") must bind id-2.
	if err := tester.Click("麦克风"); err != nil {
		t.Fatalf("reopen mic SelectBase popup: %v", err)
	}
	if err := tester.Click("Mic #2"); err != nil {
		t.Fatalf("choose 2nd device option (Mic #2 -> id-2): %v", err)
	}
	select {
	case got := <-audioSvc.appliedCh:
		if got.InputDeviceID != "id-2" {
			t.Fatalf("expected InputDeviceID=id-2 for 2nd device, got %q", got.InputDeviceID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ApplySettings(id-2)")
	}

	// Saved offline device ID must remain represented in deviceMenuItems instead of resetting.
	items := deviceMenuItems(audioSvc.inputs, "missing-mic")
	foundOffline := false
	for _, it := range items {
		if it.id == "missing-mic" {
			foundOffline = true
		}
	}
	if !foundOffline {
		t.Fatalf("expected offline device ID missing-mic preserved in deviceMenuItems, got %+v", items)
	}
}

func TestWindowDeviceRefreshDoesNotClobberInFlightVolumeAndStaleErrorDoesNotRevert(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Bingyin"})
	blockCh := make(chan struct{})
	release := sync.OnceFunc(func() { close(blockCh) })
	defer release()
	audioSvc := &fakeAudioSettingsService{
		settings: storage.DefaultAudioSettings(),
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
		appliedCh:    make(chan storage.AudioSettings, 8),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc, nil)
	flush()

	// 1. Open mic popover (first device refresh) and wait for its result to land in UI.
	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("open mic popover: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if len(win.quickInputDevices.Peek()) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(win.quickInputDevices.Peek()) != 1 {
		t.Fatalf("expected first device refresh to populate 1 device")
	}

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

	// Close and reopen mic popover -> wait until the 2nd (delayed) refresh ACTUALLY lands
	// in quickInputDevices (length becomes 2) while svc.Settings() is still 1.0!
	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("close mic popover: %v", err)
	}
	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("reopen mic popover: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if len(win.quickInputDevices.Peek()) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(win.quickInputDevices.Peek()) != 2 {
		t.Fatalf("expected second delayed device refresh to land 2 devices in UI")
	}
	if got := win.settings.inputDB.Peek(); got != adjustedVol {
		t.Fatalf("device refresh clobbered in-flight volume: want %.2f, got %.2f", adjustedVol, got)
	}

	// 2. Make the blocked ApplySettings fail once, AND queue a newer volume edit before releasing it:
	// the stale failure must NOT overwrite the newer UI volume.
	audioSvc.mu.Lock()
	audioSvc.applyErr = errors.New("transient device busy")
	audioSvc.applyErrOnce = true
	audioSvc.applyBlockCh = nil
	audioSvc.mu.Unlock()

	win.settings.inputDB.Set(-6)
	win.applyAudioSettings()
	release()

	select {
	case got := <-audioSvc.appliedCh:
		if got.InputVolume != linearGain(-6) {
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
	svc := newFakeService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	svc.sendErr = errors.New("network down")

	win, tester, flush := newTestHarness(t, svc, nil)

	if _, ok := tester.Find("服务器"); ok {
		t.Fatalf("must not render removed server chat scope tab")
	}

	// Drive send failure strictly via UI input + Send button click.
	if err := tester.Focus("发送消息"); err != nil {
		t.Fatalf("focus composer: %v", err)
	}
	tester.Type("unsent draft")
	flush()
	if err := tester.Click("发送"); err != nil {
		t.Fatalf("click send button: %v", err)
	}

	// Must confirm SendMessage was actually invoked and returned an error.
	select {
	case <-svc.sendFailedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected SendMessage to be called and fail")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if win.composerText.Peek() == "unsent draft" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := win.composerText.Peek(); got != "unsent draft" {
		t.Fatalf("expected failed send to restore draft, got %q", got)
	}
}

func TestWindowSidebarTogglePreservesComposerFocusAndSplitterCapsWidth(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Status:     ts.StatusConnected,
		Nickname:   "Alice",
	})
	win, tester, flush := newTestHarness(t, svc, nil)

	if err := tester.Focus("发送消息"); err != nil {
		t.Fatalf("focus composer: %v", err)
	}
	tester.Type("keep focus")
	flush()
	if !tester.Focused("发送消息") {
		t.Fatalf("expected composer focused before sidebar toggle")
	}

	// Click actual toolbar button (with KeepFocus) -> composer must keep focus.
	if err := tester.Click("隐藏侧边栏"); err != nil {
		t.Fatalf("click hide sidebar button: %v", err)
	}
	if win.sidebarOpen.Peek() {
		t.Fatalf("expected sidebar closed")
	}
	if !tester.Focused("发送消息") {
		t.Fatalf("clicking hide sidebar button stole composer focus")
	}

	if err := tester.Click("显示侧边栏"); err != nil {
		t.Fatalf("click show sidebar button: %v", err)
	}
	if !win.sidebarOpen.Peek() {
		t.Fatalf("expected sidebar reopened")
	}
	if !tester.Focused("发送消息") {
		t.Fatalf("clicking show sidebar button stole composer focus")
	}

	// Splitter exposes RoleSplitter with Range and keyboard resizing, and enforces main min width at 800px.
	splitter, ok := tester.AccessByRole(ui.RoleSplitter, "调整侧边栏宽度")
	if !ok {
		t.Fatalf("expected RoleSplitter for sidebar resizer")
	}
	if splitter.Min != float64(minSidebarWidth) || splitter.Max != float64(maxSidebarWidth) || splitter.Step != float64(sidebarResizeStep) {
		t.Fatalf("unexpected splitter range/step: min=%v max=%v step=%v", splitter.Min, splitter.Max, splitter.Step)
	}
	if err := tester.Focus("调整侧边栏宽度"); err != nil {
		t.Fatalf("focus splitter: %v", err)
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
	if sp, ok := tester.AccessByRole(ui.RoleSplitter, "调整侧边栏宽度"); !ok || sp.Now != 399 || sp.Max != 399 || sp.Step != float64(sidebarResizeStep) {
		t.Fatalf("expected splitter a11y Now=399 Max=399 Step=%v in 800px window, got %+v", sidebarResizeStep, sp)
	}
	tester.Key(0, ui.KeyLeft)
	flush()
	if sp, ok := tester.AccessByRole(ui.RoleSplitter, "调整侧边栏宽度"); !ok || sp.Now != 389 {
		t.Fatalf("expected first KeyLeft from 399px to move immediately to 389px, got %+v", sp)
	}
}

func TestWindowSidebarToggleAndDeleteAlert(t *testing.T) {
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

	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	win, tester, flush := newTestHarness(t, svc, bookmarks)

	// Welcome view should surface saved bookmarks directly for one-click connection.
	if _, ok := tester.Find("已保存的服务器"); !ok {
		t.Fatalf("expected saved bookmarks section in welcome view")
	}
	if _, ok := tester.Find("Work TS"); !ok {
		t.Fatalf("expected seeded bookmark in welcome view")
	}

	// Toggle sidebar via toolbar button.
	if err := tester.Click("隐藏侧边栏"); err != nil {
		t.Fatalf("hide sidebar: %v", err)
	}
	if win.sidebarOpen.Peek() {
		t.Fatalf("expected sidebar closed")
	}
	if err := tester.Click("显示侧边栏"); err != nil {
		t.Fatalf("reopen sidebar: %v", err)
	}
	if !win.sidebarOpen.Peek() {
		t.Fatalf("expected toolbar button to reopen sidebar")
	}

	// Destructive delete alert must default to Cancel on Enter,
	// and only delete when explicitly clicking "删除".
	win.requestDeleteBookmark(initialBM[0])
	flush()
	if !win.deleteConfirm.open.Peek() {
		t.Fatalf("expected delete confirmation alert open")
	}
	tester.Key(0, ui.KeyEnter)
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
}

func TestWindowConnectingOpensDebugLogsAndDisconnectReturnsWelcome(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
		SessionGen: 1,
		Address:    "voice01.example.com",
		Nickname:   "Alice",
		Status:     ts.StatusConnecting,
		ConnectLogs: []string{
			`time=22:55:01.000 level=DEBUG msg="trying tsdns direct" domain=voice01.example.com`,
		},
	})

	_, tester, flush := newTestHarness(t, svc, nil)

	if _, ok := tester.Find("正在连接到 voice01.example.com"); !ok {
		t.Fatalf("expected connecting progress header")
	}
	line := svc.Snapshot().ConnectLogs[0]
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
		appLoadedCh:  make(chan struct{}, 4),
		appStartedCh: make(chan string, 4),
		appStoppedCh: make(chan struct{}, 4),
		appliedCh:    make(chan storage.AudioSettings, 4),
	}

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc, nil)
	flush()

	if err := tester.Click("共享应用音频"); err != nil {
		t.Fatalf("open app audio popover: %v", err)
	}
	if !win.appAudio.open.Peek() {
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
		if len(win.appAudio.apps.Peek()) == 2 {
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
		if win.appAudio.activeID.Peek() == "app:netease" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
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
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if win.appAudio.activeID.Peek() == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if win.appAudio.activeID.Peek() != "" {
		t.Fatalf("expected activeID cleared after stopping, got %q", win.appAudio.activeID.Peek())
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
		startBlockCh: blockCh,
		appStartedCh: make(chan string, 4),
		appStoppedCh: make(chan struct{}, 4),
	}

	win, _, flush := newTestHarness(t, svc, nil)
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
	if win.appAudio.activeID.Peek() != "" {
		t.Fatalf("expected stale StartAppAudio not to re-light UI, got %q", win.appAudio.activeID.Peek())
	}

	// Natural exit callback from voice pipeline must clear activeID on UI thread.
	win.appAudio.activeID.Set("app:netease")
	win.appAudio.activeName.Set("网易云音乐")
	audioSvc.mu.Lock()
	cb := audioSvc.appAudioCb
	audioSvc.mu.Unlock()
	if cb == nil {
		t.Fatalf("expected SetAppAudioCallback registered")
	}
	cb("")
	flush()
	if win.appAudio.activeID.Peek() != "" || win.appAudio.activeName.Peek() != "" {
		t.Fatalf("expected natural exit callback to clear UI state, got (%q, %q)", win.appAudio.activeID.Peek(), win.appAudio.activeName.Peek())
	}
}

func TestWindowRedesignedHomeQuickConnectAndDiscordDock(t *testing.T) {
	bookmarks := storage.NewProfileStore(t.TempDir(), nil)
	seed := []storage.Bookmark{
		{ID: "bm-1", Name: "Alpha Guild", Address: "alpha.ts.local:9987", Nickname: "Bingyin"},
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

	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusDisconnected})
	win, tester, flush := newTestHarness(t, svc, bookmarks)

	// Disconnected home must show TS6-style bookmarks + quick-connect with zero community clutter.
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

	// Sidebar search filters bookmarks live via actual SearchField UI typing.
	if err := tester.Focus("搜索书签或连接服务器"); err != nil {
		t.Fatalf("focus sidebar search field: %v", err)
	}
	tester.Type("beta")
	flush()
	if got := win.sidebarSearch.Peek(); got != "beta" {
		t.Fatalf("expected SearchField typing to update sidebarSearch, got %q", got)
	}
	filtered := win.filteredBookmarks()
	if len(filtered) != 1 || filtered[0].ID != "bm-2" {
		t.Fatalf("expected sidebar search 'beta' to match only bm-2, got %+v", filtered)
	}

	// Quick-connect bar connects directly with the entered address and nickname.
	win.quickAddress.Set("voice.example.com:9987")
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
	flush()

	// Connected state must show Discord-style voice strip & online status in bottom-left dock.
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
	case <-svc.micCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for dock mic mute")
	}
	flush()
	if _, ok := tester.Find("已闭麦"); !ok {
		t.Fatalf("expected dock status subtitle to reflect muted state")
	}
}

func TestWindowDiscordAudioPopoversAndVoiceSettingsJump(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, Nickname: "Bingyin"})
	audioSvc := &fakeAudioSettingsService{
		settings: storage.DefaultAudioSettings(),
		inputs: []audioengine.Device{
			{ID: "mic-1", Name: "PD200X Podcast Mic", IsDefault: true},
			{ID: "mic-2", Name: "Studio USB Mic"},
		},
		outputs: []audioengine.Device{
			{ID: "spk-1", Name: "Fosi Audio SK02", IsDefault: true},
			{ID: "spk-2", Name: "ADAM Audio D3V"},
		},
		appliedCh: make(chan storage.AudioSettings, 8),
	}
	audioStore := storage.NewAudioSettingsStore(t.TempDir())

	win, tester, flush := newTestHarness(t, svc, nil)
	win.SetAudioControls(audioSvc, audioStore)
	flush()

	// 1. Open Discord-style Mic popover via the chevron button.
	if err := tester.Click("选择麦克风"); err != nil {
		t.Fatalf("open mic popover: %v", err)
	}
	if !win.micPopoverOpen.Peek() {
		t.Fatalf("expected mic popover open")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		flush()
		if len(win.quickInputDevices.Peek()) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	for _, want := range []string{"输入设备", "默认 - PD200X Podcast Mic", "输入音量", "语音设置"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in mic popover", want)
		}
	}
	if _, ok := tester.Find("输入配置文件"); ok {
		t.Fatalf("must not render input profile inside mic popover")
	}

	// Open right-side input device radio submenu and pick Studio USB Mic.
	if err := tester.Click("输入设备"); err != nil {
		t.Fatalf("open input device submenu: %v", err)
	}
	if !win.micDeviceMenuOpen.Peek() {
		t.Fatalf("expected input device submenu open")
	}
	if err := tester.Click("Studio USB Mic"); err != nil {
		t.Fatalf("select input device from submenu: %v", err)
	}
	select {
	case got := <-audioSvc.appliedCh:
		if got.InputDeviceID != "mic-2" {
			t.Fatalf("expected InputDeviceID=mic-2, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for input device ApplySettings")
	}
	flush()
	if win.micDeviceMenuOpen.Peek() {
		t.Fatalf("expected input device submenu to close after selection")
	}

	// Adjust input volume via actual Slider UI interaction and confirm live apply.
	inSliderInfo, ok := tester.AccessByRole(ui.RoleSlider, "输入音量")
	if !ok {
		t.Fatalf("expected input volume slider in mic popover")
	}
	inSlider := inSliderInfo.Bounds
	tester.ClickAt(ui.Point{X: inSlider.X + inSlider.W - 1, Y: inSlider.Y + inSlider.H/2})
	select {
	case got := <-audioSvc.appliedCh:
		if got.InputVolume != 10 {
			t.Fatalf("expected InputVolume +20 dB from slider UI click, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for input volume ApplySettings")
	}
	flush()

	// Click "语音设置" -> must close popover and jump straight to Settings Modal (Voice tab).
	if err := tester.Click("语音设置"); err != nil {
		t.Fatalf("click voice settings jump: %v", err)
	}
	if win.micPopoverOpen.Peek() {
		t.Fatalf("expected mic popover to close when jumping to voice settings")
	}
	if !win.settings.open.Peek() || win.settings.activeTab.Peek() != settingsTabVoice {
		t.Fatalf("expected settings modal open on voice tab, got open=%v tab=%v", win.settings.open.Peek(), win.settings.activeTab.Peek())
	}
	if err := tester.Click("完成"); err != nil {
		t.Fatalf("close settings modal: %v", err)
	}

	// 2. Open Speaker popover, switch output device, and adjust output volume.
	if err := tester.Click("选择扬声器"); err != nil {
		t.Fatalf("open speaker popover: %v", err)
	}
	if !win.spkPopoverOpen.Peek() {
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
		if got.OutputDeviceID != "spk-2" {
			t.Fatalf("expected OutputDeviceID=spk-2, got %+v", got)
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
		if got.OutputVolume < 0.55 || got.OutputVolume > 0.95 {
			t.Fatalf("expected OutputVolume near 0.75 from slider UI click, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for output volume ApplySettings")
	}
	flush()
}

func TestWindowAFKToggleAndAwayMessagePopover(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{
		Address:  "voice.example.com",
		Nickname: "Bingyin",
		Status:   ts.StatusConnected,
	})
	win, tester, flush := newTestHarness(t, svc, nil)

	// Verify AFK control sits directly to the LEFT of the Mic control in the bottom-left dock.
	afkRect, okAFK := tester.Find("设为离开")
	micRect, okMic := tester.Find("闭麦")
	if !okAFK || !okMic {
		t.Fatalf("expected both AFK and Mic dock toggles visible")
	}
	if afkRect.X >= micRect.X || afkRect.Y != micRect.Y {
		t.Fatalf("expected AFK toggle to the left of Mic on the same row: afk=%+v mic=%+v", afkRect, micRect)
	}

	// 1. Open AFK popover -> main menu view.
	if err := tester.Click("离开状态菜单"); err != nil {
		t.Fatalf("open afk popover: %v", err)
	}
	if !win.afkPopoverOpen.Peek() {
		t.Fatalf("expected afk popover open")
	}
	for _, want := range []string{"在线状态", "在当前服务器上设为离开", "设置离开消息"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("expected %q in AFK main popover", want)
		}
	}

	// 2. Navigate to away message editor view and type + submit a custom away message via UI.
	if err := tester.Click("设置离开消息"); err != nil {
		t.Fatalf("open away message editor: %v", err)
	}
	if !win.afkEditingMsg.Peek() {
		t.Fatalf("expected afk message editor view active")
	}
	for _, want := range []string{"返回", "设置一条消息，让其他人知道您离开的原因。", "离开", "取消"} {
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

	// 3. Reopen popover while away -> should show active away status and "取消离开状态".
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

	// 4. Direct one-click toggle on the AFK icon button.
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
	svc := newFakeService(teamspeak.ServerSnapshot{
		Status: ts.StatusConnected, SelfChannelID: 7,
		Messages: []teamspeak.ChatMessage{{ID: 1, Target: ts.TextMessageTargetChannel, ChannelID: 7, Body: "[img]ts3image://test.png?channel=7&path=/[/img]"}},
	})
	svc.channelImage = data.Bytes()
	w, tt, flush := newTestHarness(t, svc, nil)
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
}

func TestChatImageDraft(t *testing.T) {
	svc := newFakeService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SelfChannelID: 7, Messages: []teamspeak.ChatMessage{{ID: 1, Target: ts.TextMessageTargetChannel, Body: `{"msg_type":"ts.file.myts","file_id":"file","chat_user_id":"@alice:chat-2.tmspk.net","file_name":"image.png","file_size":307315,"body":"访问 https://example.org。","v2":true}`}}})
	w, tt, flush := newTestHarness(t, svc, nil)
	if !tt.HasText("image.png · 登录 myTeamSpeak 后查看图片") {
		t.Fatal("missing attachment placeholder")
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	tt.SetClipboardData(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, img.Bytes()))))
	tt.Focus("发送消息")
	tt.Command("paste")
	wait := func() {
		deadline := time.Now().Add(2 * time.Second)
		for w.imageBusy.Peek() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
			flush()
		}
		if w.imageBusy.Peek() {
			t.Fatal("image operation timed out")
		}
	}
	wait()
	if w.draftImage.Peek() == nil {
		t.Fatal("paste lost image")
	}
	w.composerText.Set("说明")
	svc.sendErr = errors.New("offline")
	w.sendCurrentMessage()
	wait()
	if w.draftImage.Peek() == nil || w.composerText.Peek() != "说明" {
		t.Fatal("send failure lost draft")
	}
	svc.sendErr = nil
	w.sendCurrentMessage()
	wait()
	if w.draftImage.Peek() != nil || w.composerText.Peek() != "" || len(svc.sentMessages) != 1 {
		t.Fatal("retry did not send exactly once")
	}
}

func TestLivePreviewFollowsWindowAndChannel(t *testing.T) {
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1, ConnectionID: 1, SelfChannelID: 7}
	w, tt, flush := newTestHarness(t, newFakeService(snap), nil)
	if w.video.settings.Peek().SoftwareOnly {
		t.Fatal("hardware acceleration should be enabled by default")
	}
	for _, label := range []string{"共享屏幕", "开启摄像头"} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("missing %s", label)
		}
		_ = tt.Click(label)
		if w.video.picker.Peek() != nil {
			t.Fatalf("opened %s without STREAM_P2P", label)
		}
	}
	snap.StreamP2P = true
	w.applySnapshot(snap)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &liveSession{publishing: true, cancel: cancel, ready: ui.NewSignal(true)}
	w.video.current.Set(session)
	flush()
	if err := tt.Click("展开画面"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("全屏"); err != nil {
		t.Fatal(err)
	}
	tt.SetWindowActive(false)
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
	if w.video.fullscreen.Peek() || !w.video.expanded.Peek() {
		t.Fatal("Escape should leave full screen")
	}
	snap.SelfChannelID++
	w.applySnapshot(snap)
	flush()
	if ctx.Err() == nil || w.video.current.Peek() != nil || w.video.expanded.Peek() {
		t.Fatal("live session survived a channel change")
	}
}
