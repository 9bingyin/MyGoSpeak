package desktop

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/storage"
	"mygospeak/locales"
)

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
	}).Label(locales.SoundMode(label)).Style(s.Width(142)).OnChange(func() {
		if fx.spoken.PeekHas(id) {
			fx.stopSpeech()
		}
		fx.spoken.Set(id, selected.Peek() == "speech")
		fx.disabled.Set(id, selected.Peek() == "off")
	})
}

func (fx *soundEffects) preview(item soundSpec) {
	fx.stopSpeech()
	fx.stopEffects()
	if item.speech == nil || !fx.spoken.PeekHas(item.id) {
		fx.play(item.id)
		return
	}
	var name string
	switch item.id {
	case "reconnect":
		name = locales.SpeechSampleServer()
	case "self_moved":
		name = locales.SoundPreviewChannel()
	default:
		name = locales.SpeechSampleName()
	}
	fx.speak(item.id, item.speech(name), true)
}

func (fx *soundEffects) renderSoundRow(item soundSpec) {
	id, label := item.id, item.label()
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.MinHeight(52), s.Gap(12), s.Padding(8, 0)).Children(func() {
		ui.ButtonBase().Label(locales.PreviewSound(label)).Tooltip(locales.PreviewEffect()).
			Style(s.Size(32), s.Radius(7), s.Align(s.Center), s.Justify(s.Center), s.TextColor(s.Palette.TextMuted), s.Hover(s.Background(colorElevatedHover), s.TextColor(s.Palette.Accent))).
			OnClick(func() { fx.preview(item) }).Children(func() { ui.Icon(iconVolume).Style(s.FontSize(16)) })
		ui.Text(label).Style(s.FontSize(14), s.Grow(1), s.MinWidth(0))
		if item.speech != nil {
			fx.renderSoundMode(id, label)
			return
		}
		enabled := ui.NewSignal(!fx.disabled.PeekHas(id))
		ui.Switch(enabled, "").Label(locales.EnableSound(label)).OnChange(func() { fx.disabled.Set(id, !enabled.Peek()) })
	})
}

func (fx *soundEffects) renderSettings() {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(18), s.Padding(6, 0)).Children(func() {
		ui.Text(locales.MasterVolume()).Style(s.FontSize(14), s.FontWeight(s.Medium))
		ui.StepSlider(fx.volume, 0, storage.MaxSoundVolume, 1).Label(locales.SoundVolume()).OnChange(fx.updateVolume).Style(s.Grow(1))
		ui.Textf("%.0f%%", fx.volume).Style(s.Width(42), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
	})

	ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(44)).Children(func() {
		column := s.Of(s.Basis(280), s.Grow(1), s.Gap(20))
		ui.Column().Style(column).Children(func() {
			renderSettingsSwitchRow(locales.SoundWhenMuted(), "", fx.whileMuted, "", nil)
			renderSettingsSwitchRow(locales.SoundWhenAway(), "", fx.whileAway, "", nil)
			renderSettingsSwitchRow(locales.SoundDesktopAlerts(), "", fx.desktopAlerts, "", nil)
		})
		ui.Column().Style(column).Children(func() {
			renderSettingsSwitchRow(locales.SoundPokeToast(), "", fx.pokeAlerts, "", nil)
			renderSettingsSwitchRow(locales.SoundLiveToast(), "", fx.streamAlerts, "", nil)
			renderSettingsSwitchRow(locales.SoundRecordToast(), "", fx.recordAlerts, "", nil)
		})
	})
	for _, group := range soundGroups {
		ui.Column().Style(s.Width(s.Fill)).Children(func() {
			ui.Text(group.label()).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted), s.Padding(12, 0, 8, 0))
			for _, item := range group.items {
				fx.renderSoundRow(item)
			}
		})
	}
}
