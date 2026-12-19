package desktop

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/audio"
	_ "github.com/egoist/mygo/audio/mp4"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/errutil"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

// Discord MP3s: https://github.com/0b0t-org/discord-application-sounds/tree/fda3dd9
// 44.1 kHz stereo 16-bit ALAC, fixed gain to -23 LUFS (EBU R128) then TPDF dither.
// Pad clips shorter than 400 ms only for measurement.
//
//go:embed sounds/*.m4a
var soundFiles embed.FS

type soundSpec struct {
	id, clip string
	label    func() string
	speech   func(string) string
}

func phrase(text func() string) func(string) string {
	return func(string) string { return text() }
}

var soundGroups = []struct {
	label func() string
	items []soundSpec
}{
	{locales.SoundControls, []soundSpec{
		{"mute", "mute", locales.MuteMic, nil},
		{"unmute", "unmute", locales.UnmuteMic, nil},
		{"deafen", "deafen", locales.Deafen, nil},
		{"undeafen", "undeafen", locales.Undeafen, nil},
		{"muted_speech", "mention1", locales.NotifyMutedSpeech, phrase(locales.SayMutedSpeech)},
	}},
	{locales.SoundConnection, []soundSpec{
		{"reconnect", "reconnect", locales.VoiceConnect, locales.SpeechConnected},
		{"disconnect", "disconnect", locales.VoiceDisconnect, phrase(locales.SpeechDisconnected)},
		{"lost", "deafen", locales.NotifyLost, phrase(locales.SayLost)},
		{"reconnected", "reconnect", locales.NotifyReconnected, phrase(locales.SayReconnected)},
		{"connect_failed", "disconnect", locales.NotifyConnectFailed, phrase(locales.SayConnectFailed)},
		{"away_on", "mute", locales.NotifyAwayOn, phrase(locales.SayAwayOn)},
		{"away_off", "unmute", locales.NotifyAwayOff, phrase(locales.SayAwayOff)},
		{"user_moved", "user_moved", locales.MoveChannel, phrase(locales.SayUserMoved)},
		{"self_moved", "stream_user_joined", locales.NotifySelfMoved, locales.SaySelfMoved},
		{"self_kick_channel", "deafen", locales.NotifySelfKickChannel, phrase(locales.SaySelfKickChannel)},
		{"self_kick_server", "deafen", locales.NotifySelfKickServer, phrase(locales.SaySelfKickServer)},
		{"self_ban", "deafen", locales.NotifySelfBan, phrase(locales.SaySelfBan)},
	}},
	{locales.SoundMembers, []soundSpec{
		{"user_join", "user_join", locales.MemberJoined, locales.SpeechMemberJoined},
		{"user_leave", "user_leave", locales.MemberLeft, locales.SpeechMemberLeft},
		{"member_connected", "reconnect", locales.NotifyMemberConnected, locales.SayMemberConnected},
		{"member_disconnected", "disconnect", locales.NotifyMemberDisconnected, locales.SayMemberDisconnected},
		{"member_lost", "deafen", locales.NotifyMemberLost, locales.SayMemberLost},
		{"moved_in", "stream_user_joined", locales.NotifyMovedIn, locales.SayMovedIn},
		{"moved_out", "stream_user_left", locales.NotifyMovedOut, locales.SayMovedOut},
		{"kicked_in", "user_moved", locales.NotifyKickedIn, locales.SayKickedIn},
		{"member_kick_channel", "user_moved", locales.NotifyMemberKickChannel, locales.SayMemberKickChannel},
		{"member_kick_server", "deafen", locales.NotifyMemberKickServer, locales.SayMemberKickServer},
		{"member_ban", "deafen", locales.NotifyMemberBan, locales.SayMemberBan},
	}},
	{locales.SoundStreams, []soundSpec{
		{"stream_started", "stream_started", locales.StartStream, nil},
		{"stream_ended", "stream_ended", locales.EndStream, nil},
		{"camera_on", "camera_on", locales.CameraOn, nil},
		{"camera_off", "camera_off", locales.CameraOff, nil},
		{"stream_user_joined", "stream_user_joined", locales.ViewerJoined, locales.SpeechViewerJoined},
		{"stream_user_left", "stream_user_left", locales.ViewerLeft, locales.SpeechViewerLeft},
		{"live_start", "stream_started", locales.NotifyLiveStart, locales.SayLiveStart},
		{"live_stop", "stream_ended", locales.NotifyLiveStop, locales.SayLiveStop},
		{"video_start", "camera_on", locales.NotifyVideoStart, locales.SayVideoStart},
		{"video_stop", "camera_off", locales.NotifyVideoStop, locales.SayVideoStop},
		{"watch_end", "stream_ended", locales.NotifyWatchEnd, phrase(locales.SayWatchEnd)},
	}},
	{locales.SoundChat, []soundSpec{
		{"private_message", "mention1", locales.NotifyPrivateMessage, nil},
		{"message1", "message1", locales.NotifyMessage1, nil},
		{"server_message", "message1", locales.NotifyServerMessage, nil},
		{"mention1", "mention1", locales.PokeReceived, nil},
		{"sent", "unmute", locales.NotifySent, nil},
		{"whisper", "mention1", locales.NotifyWhisper, phrase(locales.SayWhisper)},
	}},
	{locales.SoundPrivacy, []soundSpec{
		{"record_start", "mention1", locales.NotifyRecordStart, locales.SayRecordStart},
		{"record_stop", "stream_ended", locales.NotifyRecordStop, locales.SayRecordStop},
		{"record_active", "mention1", locales.NotifyRecordActive, phrase(locales.SayRecordActive)},
	}},
	{locales.SoundAdmin, []soundSpec{
		{"permission", "deafen", locales.NotifyPermission, phrase(locales.SayPermission)},
		{"talk_granted", "unmute", locales.NotifyTalkGranted, phrase(locales.SayTalkGranted)},
		{"talk_revoked", "mute", locales.NotifyTalkRevoked, phrase(locales.SayTalkRevoked)},
		{"talk_requested", "mention1", locales.NotifyTalkRequested, locales.SayTalkRequested},
		{"group_added", "user_join", locales.NotifyGroupAdded, phrase(locales.SayGroupAdded)},
		{"group_removed", "user_leave", locales.NotifyGroupRemoved, phrase(locales.SayGroupRemoved)},
		{"channel_group", "user_moved", locales.NotifyChannelGroup, phrase(locales.SayChannelGroup)},
		{"channel_edited", "message1", locales.NotifyChannelEdited, phrase(locales.SayChannelEdited)},
		{"operation_failed", "mute", locales.NotifyOperationFailed, nil},
	}},
}

func soundFor(id string) soundSpec {
	for _, group := range soundGroups {
		for _, item := range group.items {
			if item.id == id {
				return item
			}
		}
	}
	return soundSpec{}
}

type soundEffects struct {
	volume                     *ui.Signal[float64]
	disabled, spoken           *ui.Set[string]
	whileMuted, whileAway      *ui.Signal[bool]
	streamAlerts, recordAlerts *ui.Signal[bool]
	pokeAlerts, desktopAlerts  *ui.Signal[bool]
	muted, away                bool
	play                       func(string)
	speak                      func(id, text string, preview bool)
	speech                     chan speechRequest
	cancelSpeech               context.CancelFunc
	speechSlot                 chan struct{}
	speechLanguage             string
	last                       map[string]time.Time
	playing                    [2]*playingEffect
	clips                      map[string]*audio.Sound
}

func (w *Window) initSounds() {
	w.sounds = soundEffects{
		volume:   ui.NewSignal(0.0),
		disabled: ui.NewSet[string](), spoken: ui.NewSet[string](),
		whileMuted: ui.NewSignal(false), whileAway: ui.NewSignal(false),
		streamAlerts: ui.NewSignal(true), recordAlerts: ui.NewSignal(true),
		pokeAlerts: ui.NewSignal(true), desktopAlerts: ui.NewSignal(false),
		play: w.playSound, speak: w.speakSound,
		last: make(map[string]time.Time), clips: make(map[string]*audio.Sound),
	}
	w.sounds.load(storage.DefaultConfig().Sounds)
}

func (fx *soundEffects) load(c storage.SoundsConfig) {
	fx.volume.Set(c.Volume)
	fx.disabled.Replace(c.Disabled...)
	fx.spoken.Replace(c.Spoken...)
	fx.whileMuted.Set(c.WhileMuted)
	fx.whileAway.Set(c.WhileAway)
	fx.pokeAlerts.Set(!c.HidePokeAlerts)
	fx.desktopAlerts.Set(c.DesktopAlerts)
	fx.streamAlerts.Set(!c.HideStreamAlerts)
	fx.recordAlerts.Set(!c.HideRecordingAlerts)
	if c.Grouped {
		return
	}
	for _, id := range []string{"muted_speech", "sent", "video_stop", "permission", "talk_granted", "talk_revoked", "talk_requested", "group_added", "group_removed", "channel_group", "channel_edited", "operation_failed"} {
		fx.disabled.Set(id, true)
	}
	for _, id := range []string{"self_kick_channel", "self_kick_server", "self_ban", "record_start", "record_active"} {
		fx.spoken.Set(id, true)
	}
	for parent, children := range map[string][]string{
		"message1":   {"private_message", "server_message"},
		"user_join":  {"member_connected", "moved_in", "kicked_in"},
		"user_leave": {"member_disconnected", "member_lost", "moved_out", "member_kick_channel", "member_kick_server", "member_ban"},
		"reconnect":  {"reconnected"},
		"disconnect": {"lost"},
		"user_moved": {"self_moved"},
	} {
		for _, child := range children {
			fx.disabled.Set(child, fx.disabled.PeekHas(parent))
			fx.spoken.Set(child, fx.spoken.PeekHas(parent))
		}
	}
}

func (fx *soundEffects) config() storage.SoundsConfig {
	return storage.SoundsConfig{
		Grouped:             true,
		Volume:              fx.volume.Get(),
		Disabled:            fx.disabled.Keys(),
		Spoken:              fx.spoken.Keys(),
		WhileMuted:          fx.whileMuted.Get(),
		WhileAway:           fx.whileAway.Get(),
		DesktopAlerts:       fx.desktopAlerts.Get(),
		HidePokeAlerts:      !fx.pokeAlerts.Get(),
		HideStreamAlerts:    !fx.streamAlerts.Get(),
		HideRecordingAlerts: !fx.recordAlerts.Get(),
	}
}

func (fx *soundEffects) detectMutedSpeech() bool {
	return !fx.disabled.Has("muted_speech") && fx.volume.Get() > 0
}

func importantSound(id string) bool {
	switch id {
	case "lost", "self_kick_server", "self_ban", "self_kick_channel", "record_start", "record_active", "watch_end":
		return true
	}
	return false
}

func (fx *soundEffects) allowed(id string) bool {
	if fx.disabled.PeekHas(id) || fx.volume.Peek() == 0 {
		return false
	}
	switch id {
	case "mute", "unmute", "deafen", "undeafen", "away_on", "away_off":
		return true
	}
	return (!fx.muted || fx.whileMuted.Peek()) && (!fx.away || fx.whileAway.Peek())
}

func (fx *soundEffects) notify(id string) { fx.event(id, "") }

func (fx *soundEffects) event(id, name string) {
	if !fx.allowed(id) {
		return
	}
	speech := soundFor(id).speech
	spoken := speech != nil && fx.spoken.PeekHas(id)
	interval := 300 * time.Millisecond
	if id == "muted_speech" {
		interval = 5 * time.Second
	}
	now := time.Now()
	if now.Sub(fx.last[id]) < interval && (!spoken || name == "") {
		return
	}
	fx.last[id] = now
	if !spoken {
		fx.play(id)
		return
	}
	name = strings.Join(strings.Fields(name), " ")
	if id == "reconnect" && name == "" {
		fx.speak(id, locales.VoiceConnected(), false)
		return
	}
	if id == "self_moved" && name == "" {
		name = locales.Channel()
	}
	fx.speak(id, speech(cmp.Or(name, locales.SpeechSomeone())), false)
}

type playingEffect struct {
	important bool
	cancel    context.CancelFunc
	player    *audio.Player
}

func (p *playingEffect) stop() {
	p.cancel()
	if p.player != nil {
		p.player.Stop()
	}
}

func (fx *soundEffects) stopEffects() {
	for i, p := range fx.playing {
		if p != nil {
			p.stop()
			fx.playing[i] = nil
		}
	}
}

func (fx *soundEffects) updateVolume() {
	if fx.volume.Peek() == 0 {
		fx.stopSpeech()
		fx.stopEffects()
		return
	}
	for _, p := range fx.playing {
		if p != nil && p.player != nil {
			p.player.SetVolume(fx.volume.Peek() / 100)
		}
	}
}

func soundData(clip string) ([]byte, error) {
	return soundFiles.ReadFile("sounds/" + clip + ".m4a")
}

func decodeSound(clip string) (*audio.Sound, error) {
	data, err := soundData(clip)
	if err != nil {
		return nil, err
	}
	return audio.DecodeSound(data)
}

func (w *Window) playSound(id string) {
	fx := &w.sounds
	if fx.volume.Peek() == 0 {
		return
	}
	slot := -1
	for i, p := range fx.playing {
		if p == nil {
			slot = i
			break
		}
		if !p.important {
			slot = i
		}
	}
	if slot < 0 {
		return
	}
	if old := fx.playing[slot]; old != nil {
		old.stop()
	}
	ctx, cancel := context.WithCancel(w.ctx)
	p := &playingEffect{important: importantSound(id), cancel: cancel}
	fx.playing[slot] = p
	done := func(err error) {
		w.dispatch(func() {
			if fx.playing[slot] != p {
				return
			}
			fx.playing[slot] = nil
			cancel()
			if err != nil {
				w.showToast(ui.Toast{Title: locales.ErrorDetail(locales.SoundPlaybackFailed(), errorText(err)), Type: "error"})
			}
		})
	}
	clip := soundFor(id).clip
	if device := w.audio.appliedAudio.Peek().OutputDevice; device != "" {
		volume := fx.volume.Peek() / 100
		go func() { done(playOnDevice(ctx, clip, device, volume)) }()
		return
	}

	play := func(sound *audio.Sound) {
		p.player = sound.NewPlayer().SetVolume(fx.volume.Peek() / 100)
		p.player.OnEnd(func() { done(p.player.Err()) })
		p.player.Play()
	}
	if sound := fx.clips[clip]; sound != nil {
		play(sound)
		return
	}
	go func() {
		sound, err := decodeSound(clip)
		if err != nil {
			done(err)
			return
		}
		w.dispatch(func() {
			if ctx.Err() != nil {
				return
			}
			fx.clips[clip] = sound
			play(sound)
		})
	}()
}

// MyGo's player uses the system default. For a pinned output, keep its decoder
// and send just this short clip to the native CPAL device.
func playOnDevice(ctx context.Context, clip, device string, volume float64) (err error) {
	data, err := soundData(clip)
	if err != nil {
		return err
	}
	decoder, _, err := audio.NewDecoder(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if closer, ok := decoder.(io.Closer); ok {
		defer func() { err = errutil.Join(err, closer.Close()) }()
	}
	if decoder.Channels() != 2 {
		return errors.New("expected a stereo notification")
	}
	var samples []float32
	buf := make([]float32, 4096)
	for {
		n, err := decoder.Read(buf)
		for _, v := range buf[:n] {
			samples = append(samples, v*float32(volume))
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	effect, err := audioengine.NewEffect()
	if err != nil {
		return err
	}
	closeEffect := sync.OnceValue(effect.Close)
	stop := context.AfterFunc(ctx, func() { _ = closeEffect() })
	err = effect.Play(device, int32(decoder.SampleRate()), samples)
	stop()
	return errutil.Join(err, closeEffect())
}
