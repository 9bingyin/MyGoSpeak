package desktop

import (
	"embed"
	"fmt"
	"time"

	"github.com/egoist/mygo/audio"
	_ "github.com/egoist/mygo/audio/mp3"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/teamspeak"
	"teamspeak-client/locales"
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

type soundEffects struct {
	volume   *ui.Signal[float64]
	disabled *ui.Set[string]
	play     func(string)
	lastID   string
	lastTime time.Time
	request  uint64
	player   *audio.Player
	gain     float64
}

func (fx *soundEffects) notify(id string) {
	if fx.disabled.PeekHas(id) || fx.lastID == id && time.Since(fx.lastTime) < 300*time.Millisecond {
		return
	}
	fx.lastID, fx.lastTime = id, time.Now()
	fx.play(id)
}

func decodeSound(id string) (*audio.Sound, error) {
	data, err := soundFiles.ReadFile("sounds/" + id + ".mp3")
	if err != nil {
		return nil, err
	}
	return audio.DecodeSound(data)
}

func (fx *soundEffects) updateVolume() {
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
	if wasConnected != connected {
		fx.notify(ternaryString(connected, "reconnect", "disconnect"))
	}
	if !wasConnected || !connected || newConnection || prev.View.Status != tsclient.ViewLive || next.View.Status != tsclient.ViewLive {
		return
	}
	channel := next.SelfChannelID
	if channel == 0 || prev.SelfChannelID == 0 {
		return
	}
	if channel != prev.SelfChannelID {
		fx.notify("user_moved")
	} else if prev.View.Revision != next.View.Revision {
		before, after := len(prev.View.ClientsIn(channel)), len(next.View.ClientsIn(channel))
		if before != after {
			fx.notify(ternaryString(after > before, "user_join", "user_leave"))
		}
	}
}

func (fx *soundEffects) renderSettings() {
	row := func(id, label string) {
		enabled := ui.NewSignal(!fx.disabled.PeekHas(id))
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(12, 0), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline)).Children(func() {
			ui.Column().Style(s.Grow(1), s.Align(s.Start), s.Gap(4)).Children(func() {
				ui.Text(label).Style(s.FontSize(14), s.FontWeight(s.Medium))
				ui.ButtonBase().Label(locales.PreviewSound(label)).OnClick(func() { fx.play(id) }).Children(func() {
					ui.Text(locales.PreviewEffect()).Style(s.FontSize(12), s.TextColor(s.Palette.Accent))
				})
			})
			ui.Switch(enabled, "").Label(locales.EnableSound(label)).OnChange(func() { fx.disabled.Set(id, !enabled.Peek()) })
		})
	}
	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12), s.Padding(12, 0)).Children(func() {
			ui.Text(locales.MasterVolume()).Style(s.FontSize(14), s.FontWeight(s.Medium))
			ui.StepSlider(fx.volume, 0, 150, 1).Label(locales.SoundVolume()).OnChange(fx.updateVolume).Style(s.Grow(1))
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
