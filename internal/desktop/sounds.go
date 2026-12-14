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
)

// Discord application sounds from 0b0t-org/discord-application-sounds, fda3dd9.
//
//go:embed sounds/*.mp3
var soundFiles embed.FS

// Integrated LUFS of the decoded MP3s (EBU R128, padded to at least 400 ms).
var soundList = []struct {
	id, label string
	lufs      float64
}{
	{"deafen", "耳机静音", -17.8},
	{"undeafen", "取消耳机静音", -16.6},
	{"mute", "麦克风静音", -15.4},
	{"unmute", "取消麦克风静音", -14.3},
	{"reconnect", "语音连接成功", -15.8},
	{"disconnect", "语音连接断开", -18.7},
	{"user_join", "成员加入当前频道", -17.2},
	{"user_leave", "成员离开当前频道", -17.8},
	{"user_moved", "切换频道", -15.7},
	{"message1", "收到消息", -18.1},
	{"mention1", "收到戳一戳", -16.7},
	{"camera_on", "摄像头开启", -14.5},
	{"camera_off", "摄像头关闭", -18.2},
	{"stream_started", "开始直播", -16.0},
	{"stream_ended", "结束直播", -17.0},
	{"stream_user_joined", "观众加入直播", -17.3},
	{"stream_user_left", "观众离开直播", -18.4},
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
			w.notifyError("提示音解码失败", err)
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
				ui.ButtonBase().Label("预览" + label).OnClick(func() { fx.play(id) }).Children(func() {
					ui.Text("预览音效").Style(s.FontSize(12), s.TextColor(s.Palette.Accent))
				})
			})
			ui.Switch(enabled, "").Label("启用" + label + "提示音").OnChange(func() { fx.disabled.Set(id, !enabled.Peek()) })
		})
	}
	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12), s.Padding(12, 0)).Children(func() {
			ui.Text("总音量").Style(s.FontSize(14), s.FontWeight(s.Medium))
			ui.StepSlider(fx.volume, 0, 150, 1).Label("提示音音量").OnChange(fx.updateVolume).Style(s.Grow(1))
			ui.Text(func() string { return fmt.Sprintf("%.0f%%", fx.volume.Get()) }).Style(s.Width(42), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
		})
		const common = 4
		for _, sound := range soundList[:common] {
			row(sound.id, sound.label)
		}
		open := ui.NewSignal(false)
		more := ui.CollapsibleBase(open)
		more.Trigger.Label("更多音效").Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(16, 0)).Children(func() {
			ui.Text(func() string {
				return fmt.Sprintf("%s %d 个音效", ternaryString(open.Get(), "收起", "展开其余"), len(soundList)-common)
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
				row(sound.id, sound.label)
			}
		})
	})
}
