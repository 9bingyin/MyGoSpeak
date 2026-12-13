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

var soundList = []struct{ id, label string }{
	{"deafen", "耳机静音"},
	{"undeafen", "取消耳机静音"},
	{"mute", "麦克风静音"},
	{"unmute", "取消麦克风静音"},
	{"reconnect", "语音连接成功"},
	{"disconnect", "语音连接断开"},
	{"user_join", "成员加入当前频道"},
	{"user_leave", "成员离开当前频道"},
	{"user_moved", "切换频道"},
	{"message1", "收到消息"},
	{"mention1", "收到戳一戳"},
	{"camera_on", "摄像头开启"},
	{"camera_off", "摄像头关闭"},
	{"stream_started", "开始直播"},
	{"stream_ended", "结束直播"},
	{"stream_user_joined", "观众加入直播"},
	{"stream_user_left", "观众离开直播"},
}

type soundEffects struct {
	disabled *ui.Set[string]
	play     func(string)
	lastID   string
	lastTime time.Time
	request  uint64
	player   *audio.Player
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

func (w *Window) playSound(id string) {
	w.sounds.request++
	request := w.sounds.request
	go func() {
		sound, err := decodeSound(id)
		if err != nil {
			w.notifyError("提示音解码失败", err)
			return
		}
		w.dispatch(func() {
			if request != w.sounds.request {
				return
			}
			if w.sounds.player != nil {
				w.sounds.player.Stop()
			}
			player := sound.NewPlayer().SetVolume(min(1, linearGain(w.settings.outputDB.Peek())))
			w.sounds.player = player
			player.OnEnd(func() {
				w.dispatch(func() {
					if w.sounds.player == player {
						w.sounds.player = nil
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
