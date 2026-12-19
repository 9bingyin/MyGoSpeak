package desktop

import (
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
)

func TestSoundPolicyAndMigration(t *testing.T) {
	w, _, _ := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	fx := &w.sounds
	fx.load(storage.SoundsConfig{Volume: 75, Disabled: []string{"message1"}, Spoken: []string{"user_leave"}})
	if fx.allowed("private_message") || fx.allowed("server_message") || !fx.spoken.PeekHas("member_lost") || fx.allowed("muted_speech") {
		t.Fatal("old message and member preferences not inherited")
	}
	fx.disabled.Delete("private_message")
	fx.muted = true
	if fx.allowed("private_message") || !fx.allowed("undeafen") {
		t.Fatal("muted speakers should suppress messages but allow mute feedback")
	}
	fx.whileMuted.Set(true)
	fx.away = true
	if fx.allowed("private_message") {
		t.Fatal("away policy ignored")
	}
	fx.whileAway.Set(true)
	if !fx.allowed("private_message") {
		t.Fatal("explicit overrides ignored")
	}
	fx.load(storage.SoundsConfig{Grouped: true, Volume: 75, Disabled: []string{"message1"}})
	if !fx.allowed("undeafen") || fx.disabled.PeekHas("private_message") || fx.disabled.PeekHas("sent") {
		t.Fatal("new settings were migrated twice")
	}
}

func TestSoundSettingsKeepVoiceOutput(t *testing.T) {
	stores := newTestStores(t.TempDir())
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), stores)
	settings := storage.DefaultAudioConfig()
	settings.OutputDevice = "spk-1"
	audio := &fakeAudioService{settings: settings}
	w.SetAudioControls(audio)
	w.showSettings(settingsTabSounds)
	flush()
	if tester.HasText("提示音输出设备") {
		t.Fatal("output selection belongs to voice settings")
	}
	click := func(label string) storage.SoundsConfig {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatal(err)
		}
		flush()
		cfg, err := stores.Config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Audio.OutputDevice != settings.OutputDevice || audio.Settings().OutputDevice != settings.OutputDevice {
			t.Fatalf("%s changed the voice output", label)
		}
		return cfg.Sounds
	}
	if c := click("离开时播放通知"); !c.Grouped || !c.WhileAway || c.WhileMuted {
		t.Fatalf("unexpected away policy: %+v", c)
	}
	if c := click("显示成员开播通知"); !c.HideStreamAlerts || c.HidePokeAlerts || c.HideRecordingAlerts {
		t.Fatalf("unexpected stream policy: %+v", c)
	}
	if c := click("显示戳一戳通知"); !c.HidePokeAlerts || c.DesktopAlerts {
		t.Fatalf("unexpected poke policy: %+v", c)
	}
	if c := click("在后台时显示系统通知"); !c.DesktopAlerts {
		t.Fatal("desktop alerts not enabled")
	}
}

func TestPokeToast(t *testing.T) {
	snap := teamspeak.ServerSnapshot{SessionGen: 1, ConnectionID: 2, SelfID: 1, Status: ts.StatusConnected}
	svc := newFakeSessionService(snap)
	w, tt, flush := newTestHarness(t, svc, nil)
	poke := func(id uint64) {
		snap.Messages = append(snap.Messages, teamspeak.ChatMessage{
			ID: id, Target: ts.TextMessageTargetServer, System: true, Poke: true,
			SenderID: 3, SenderUID: "bob", SenderName: "小明", Body: "来打游戏吗？",
		})
		svc.publish(snap)
		flush()
	}
	poke(1)
	const title = "小明 戳了你一下"
	notice, ok := tt.AccessByRole(ui.RoleStatus, title)
	if !ok || !tt.HasExactText("来打游戏吗？") || notice.Bounds.Y < TopBarHeight || notice.Bounds.Y > 100 || notice.Bounds.X < 560 {
		t.Fatalf("expected a poke with a message below the top right toolbar: %v", notice.Bounds)
	}
	tt.MoveTo(notice.Bounds.Center())
	tt.Advance(10 * time.Second)
	if err := tt.Click("关闭通知"); err != nil {
		t.Fatal(err)
	}
	if tt.HasText(title) || w.memberPrompt.Peek() != nil {
		t.Fatal("closing the toast should dismiss it without replying")
	}
	poke(2)
	if err := tt.Click("回戳"); err != nil {
		t.Fatal(err)
	}
	p := w.memberPrompt.Peek()
	if p == nil || p.action != teamspeak.Poke || p.target.UID != "bob" || p.target.Session != 2 || tt.HasText(title) {
		t.Fatal("expected the existing poke dialog for the original sender")
	}
	w.memberPrompt.Set(nil)
	w.sounds.pokeAlerts.Set(false)
	poke(3)
	if tt.HasText(title) {
		t.Fatal("disabled poke notification shown")
	}
}

func TestSoundEventDelivery(t *testing.T) {
	snap := teamspeak.ServerSnapshot{SessionGen: 1, ConnectionID: 2, SelfChannelID: 5, SelfID: 1, Status: ts.StatusConnected}
	svc := newFakeSessionService(snap)
	w, tester, flush := newTestHarness(t, svc, nil)
	var played []string
	w.sounds.play = func(id string) { played = append(played, id) }
	w.sounds.speak = func(id, _ string, _ bool) { played = append(played, id) }
	publish := func() { svc.publish(snap); flush() }
	snap.Streams = []stream.Info{{ID: "screen", ClientID: 2}}
	publish()
	if len(played) != 0 {
		t.Fatal("discovering a stream is not a start event")
	}
	snap.Notifications = []teamspeak.Notification{
		{ID: 1, Kind: "member_connected", Channel: 4},
		{ID: 2, Kind: "live_start", Channel: 5, Name: "小明", StreamID: "screen"},
	}
	publish()
	publish()
	if !slices.Equal(played, []string{"live_start"}) || !tester.HasText("小明开始了直播") || !tester.HasText("观看直播") {
		t.Fatalf("unexpected stream notification: %v", played)
	}
	snap.Streams = nil
	snap.Notifications = append(snap.Notifications, teamspeak.Notification{ID: 3, Kind: "live_stop", StreamID: "screen", Channel: 5})
	publish()
	if tester.HasText("观看直播") {
		t.Fatal("watch action still available after the stream ended")
	}
	snap.Reconnecting = true
	snap.Status = ts.StatusDisconnected
	snap.Notifications = append(snap.Notifications, teamspeak.Notification{ID: 4, Kind: "lost"})
	publish()
	publish()
	snap.Reconnecting = false
	snap.Status = ts.StatusConnected
	snap.ConnectionID++
	publish()
	snap.Status = ts.StatusDisconnected
	snap.Notifications = append(snap.Notifications, teamspeak.Notification{ID: 5, Kind: "self_ban"})
	publish()
	if !slices.Equal(played, []string{"live_start", "live_stop", "lost", "reconnected", "self_ban"}) {
		t.Fatalf("duplicate or missing events %v", played)
	}
}

func TestRecordingAndChatAlerts(t *testing.T) {
	w, _, _ := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	var played []string
	w.sounds.play = func(id string) { played = append(played, id) }
	w.sounds.speak = func(id, _ string, _ bool) { played = append(played, id) }
	w.sounds.recordAlerts.Set(false)
	members := []ts.ClientEntry{{ID: 1, IsRecording: new(true)}, {ID: 2, IsRecording: new(true)}, {ID: 3, IsRecording: new(true)}}
	w.recordingChanges(nil, members[:1], 1, true)
	if len(played) != 0 {
		t.Fatal("own recording triggered a notification")
	}
	w.recordingChanges(nil, members, 1, true)
	w.recordingChanges(members, members, 1, false)
	stopped := slices.Clone(members)
	stopped[1].IsRecording = new(false)
	w.recordingChanges(members, stopped, 1, false)
	w.recordingChanges(stopped, members, 1, false)
	for _, target := range []ts.TextMessageTarget{ts.TextMessageTargetClient, ts.TextMessageTargetChannel, ts.TextMessageTargetServer} {
		w.incomingMessages([]teamspeak.ChatMessage{{SenderID: 2, Target: target}}, teamspeak.ServerSnapshot{SelfID: 1})
	}
	if !slices.Equal(played, []string{"record_active", "record_stop", "record_start", "private_message", "message1", "server_message"}) {
		t.Fatalf("unexpected notifications %v", played)
	}
}
