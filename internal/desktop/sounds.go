package desktop

import (
	"cmp"
	"context"
	"embed"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/audio"
	_ "github.com/egoist/mygo/audio/mp3"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

// Discord application sounds from 0b0t-org/discord-application-sounds, fda3dd9.
//
//go:embed sounds/*.mp3
var soundFiles embed.FS

// Integrated LUFS of the decoded MP3s (EBU R128, padded to at least 400 ms).
var soundList = []struct {
	id    string
	label func() string
	lufs  float64
}{
	{"deafen", locales.Deafen, -17.8},
	{"undeafen", locales.Undeafen, -16.6},
	{"mute", locales.MuteMic, -15.4},
	{"unmute", locales.UnmuteMic, -14.3},
	{"reconnect", locales.VoiceConnect, -15.8},
	{"disconnect", locales.VoiceDisconnect, -18.7},
	{"user_join", locales.MemberJoined, -17.2},
	{"user_leave", locales.MemberLeft, -17.8},
	{"user_moved", locales.MoveChannel, -15.7},
	{"message1", locales.NewMessage, -18.1},
	{"mention1", locales.PokeReceived, -16.7},
	{"camera_on", locales.CameraOn, -14.5},
	{"camera_off", locales.CameraOff, -18.2},
	{"stream_started", locales.StartStream, -16.0},
	{"stream_ended", locales.EndStream, -17.0},
	{"stream_user_joined", locales.ViewerJoined, -17.3},
	{"stream_user_left", locales.ViewerLeft, -18.4},
}

var speechMessages = map[string]func(string) string{
	"reconnect": func(name string) string {
		if name == "" {
			return locales.VoiceConnected()
		}
		return locales.SpeechConnected(name)
	},
	"disconnect":         func(string) string { return locales.SpeechDisconnected() },
	"user_join":          locales.SpeechMemberJoined,
	"user_leave":         locales.SpeechMemberLeft,
	"stream_user_joined": locales.SpeechViewerJoined,
	"stream_user_left":   locales.SpeechViewerLeft,
}

type soundEffects struct {
	volume         *ui.Signal[float64]
	disabled       *ui.Set[string]
	spoken         *ui.Set[string]
	play           func(string)
	speak          func(id, text string, preview bool)
	speech         chan speechRequest
	cancelSpeech   context.CancelFunc
	speechSlot     chan struct{}
	speechLanguage string
	lastID         string
	lastTime       time.Time
	request        uint64
	player         *audio.Player
	gain           float64
}

func (fx *soundEffects) notify(id string) {
	if fx.disabled.PeekHas(id) || fx.lastID == id && time.Since(fx.lastTime) < 300*time.Millisecond {
		return
	}
	fx.lastID, fx.lastTime = id, time.Now()
	fx.play(id)
}

func (fx *soundEffects) event(id, name string) {
	if !fx.spoken.PeekHas(id) {
		fx.notify(id)
		return
	}
	if fx.disabled.PeekHas(id) || fx.volume.Peek() == 0 {
		return
	}
	name = strings.Join(strings.Fields(name), " ")
	if id != "reconnect" && id != "disconnect" {
		name = cmp.Or(name, locales.SpeechSomeone())
	}
	fx.speak(id, speechMessages[id](name), false)
}

func decodeSound(id string) (*audio.Sound, error) {
	data, err := soundFiles.ReadFile("sounds/" + id + ".mp3")
	if err != nil {
		return nil, err
	}
	return audio.DecodeSound(data)
}

func (fx *soundEffects) updateVolume() {
	if fx.volume.Peek() == 0 {
		fx.stopSpeech()
	}
	if fx.player != nil {
		fx.player.SetVolume(fx.gain * fx.volume.Peek() / 100)
	}
}

func (w *Window) playSound(id string) {
	fx := &w.sounds
	fx.request++
	if fx.volume.Peek() == 0 {
		return
	}
	request := fx.request
	go func() {
		sound, err := decodeSound(id)
		if err != nil {
			w.notifyError(locales.DecodeSoundFailed(), err)
			return
		}
		w.dispatch(func() {
			if request != fx.request || fx.volume.Peek() == 0 {
				return
			}
			if fx.player != nil {
				fx.player.Stop()
			}
			fx.gain = 1
			for _, effect := range soundList {
				if effect.id == id {
					fx.gain = linearGain(-23 - effect.lufs)
					break
				}
			}
			player := sound.NewPlayer()
			fx.player = player
			fx.updateVolume()
			player.OnEnd(func() {
				w.dispatch(func() {
					if fx.player == player {
						fx.player = nil
					}
				})
			})
			player.Play()
		})
	}()
}

func (fx *soundEffects) onSnapshot(prev, next teamspeak.ServerSnapshot, newConnection bool) {
	if prev.SpeakerMuted != next.SpeakerMuted {
		fx.notify(ternaryString(next.SpeakerMuted, "deafen", "undeafen"))
	} else if prev.MicrophoneMuted != next.MicrophoneMuted {
		fx.notify(ternaryString(next.MicrophoneMuted, "mute", "unmute"))
	}
	wasConnected := prev.Status == ts.StatusConnected && !prev.Reconnecting
	connected := next.Status == ts.StatusConnected && !next.Reconnecting
	changedChannel := prev.SelfChannelID != 0 && prev.SelfChannelID != next.SelfChannelID
	if newConnection || wasConnected != connected || changedChannel {
		fx.stopSpeech()
	}
	if wasConnected != connected {
		fx.event(ternaryString(connected, "reconnect", "disconnect"), next.View.Server.Name)
	}
	if !wasConnected || !connected || newConnection || prev.View.Status != tsclient.ViewLive || next.View.Status != tsclient.ViewLive {
		return
	}
	channel := next.SelfChannelID
	if channel == 0 || prev.SelfChannelID == 0 {
		return
	}
	if changedChannel {
		fx.notify("user_moved")
	} else if prev.View.Revision != next.View.Revision {
		fx.channelChanges(prev.View.ClientsIn(channel), next.View.ClientsIn(channel), next.SelfID)
	}
}

// ClientsIn returns members in ascending client ID order.
func (fx *soundEffects) channelChanges(before, after []ts.ClientEntry, self ts.ClientID) {
	for len(before) > 0 || len(after) > 0 {
		switch {
		case len(after) == 0 || len(before) > 0 && before[0].ID < after[0].ID:
			if before[0].ID != self {
				fx.event("user_leave", before[0].Nickname)
			}
			before = before[1:]
		case len(before) == 0 || after[0].ID < before[0].ID:
			if after[0].ID != self {
				fx.event("user_join", after[0].Nickname)
			}
			after = after[1:]
		default:
			before, after = before[1:], after[1:]
		}
	}
}

func (fx *soundEffects) renderSoundMode(id, label string) {
	mode := "sound"
	if fx.disabled.PeekHas(id) {
		mode = "off"
	} else if fx.spoken.PeekHas(id) {
		mode = "speech"
	}
	selected := ui.NewSignal(mode)
	ui.SelectNamed(selected, []string{"off", "sound", "speech"}, func(value string) string {
		switch value {
		case "off":
			return locales.Off()
		case "speech":
			return locales.SpokenNotification()
		default:
			return locales.SoundEffect()
		}
	}).Label(locales.SoundMode(label)).Style(s.Width(158)).OnChange(func() {
		if fx.spoken.PeekHas(id) {
			fx.stopSpeech()
		}
		fx.spoken.Set(id, selected.Peek() == "speech")
		fx.disabled.Set(id, selected.Peek() == "off")
	})
}

func (fx *soundEffects) renderSettings() {
	row := func(id, label string) {
		message := speechMessages[id]
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(12, 0), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Start), s.Gap(4)).Children(func() {
				ui.Text(label).Style(s.FontSize(14), s.FontWeight(s.Medium))
				ui.ButtonBase().Label(locales.PreviewSound(label)).OnClick(func() {
					if message != nil && fx.spoken.PeekHas(id) {
						name := ternaryString(id == "reconnect", locales.SpeechSampleServer(), locales.SpeechSampleName())
						fx.speak(id, message(name), true)
					} else {
						fx.play(id)
					}
				}).Children(func() {
					ui.Text(locales.PreviewEffect()).Style(s.FontSize(12), s.TextColor(s.Palette.Accent))
				})
			})
			if message != nil {
				fx.renderSoundMode(id, label)
				return
			}
			enabled := ui.NewSignal(!fx.disabled.PeekHas(id))
			ui.Switch(enabled, "").Label(locales.EnableSound(label)).OnChange(func() { fx.disabled.Set(id, !enabled.Peek()) })
		})
	}
	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12), s.Padding(12, 0)).Children(func() {
			ui.Text(locales.MasterVolume()).Style(s.FontSize(14), s.FontWeight(s.Medium))
			ui.StepSlider(fx.volume, 0, storage.MaxSoundVolume, 1).Label(locales.SoundVolume()).OnChange(fx.updateVolume).Style(s.Grow(1))
			ui.Text(func() string { return fmt.Sprintf("%.0f%%", fx.volume.Get()) }).Style(s.Width(42), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
		})
		const common = 4
		for _, sound := range soundList[:common] {
			row(sound.id, sound.label())
		}
		open := ui.NewSignal(false)
		more := ui.CollapsibleBase(open)
		more.Trigger.Label(locales.MoreSounds()).Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(16, 0)).Children(func() {
			ui.Text(func() string {
				if open.Get() {
					return locales.HideSounds(len(soundList) - common)
				}
				return locales.ShowSounds(len(soundList) - common)
			}).Style(s.FontSize(14), s.FontWeight(s.Medium), s.Grow(1))
			ui.Icon(func() *ui.SVG {
				if open.Get() {
					return iconChevronDown
				}
				return iconChevronRight
			}).Style(s.FontSize(18), s.TextColor(s.Palette.TextMuted))
		})
		more.Panel(func(panel ui.Element) {
			panel.Style(s.Width(s.Fill))
			for _, sound := range soundList[common:] {
				row(sound.id, sound.label())
			}
		})
	})
}
