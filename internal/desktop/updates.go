package desktop

import (
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/plugins/updater"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/storage"
	"mygospeak/locales"
)

type updateSettings struct {
	channel            *ui.Signal[string]
	automaticChecks    *ui.Signal[bool]
	automaticDownloads *ui.Signal[bool]
	enabled            *ui.Signal[bool]
	saving             *ui.Signal[bool]
	lastCheck          *ui.Signal[time.Time]
	unsubscribe        func()
}

func newUpdateSettings() updateSettings {
	return updateSettings{
		channel:            ui.NewSignal(storage.UpdateStable),
		automaticChecks:    ui.NewSignal(false),
		automaticDownloads: ui.NewSignal(false),
		enabled:            ui.NewSignal(false),
		saving:             ui.NewSignal(false),
		lastCheck:          ui.NewSignal(time.Time{}),
	}
}

func (w *Window) StartUpdates() {
	go func() {
		if !mygo.Updater.Enabled() {
			return
		}
		updater.LastCheck() // Load the plugin's state off the UI thread.
		w.dispatch(func() {
			w.updates.unsubscribe = updater.OnChange(func() {
				if !w.closed.Load() && !w.updates.saving.Peek() {
					w.syncUpdateSettings()
				}
			})
			w.syncUpdateSettings()
			w.updates.enabled.Set(true)
		})
	}()
}

func (w *Window) syncUpdateSettings() {
	w.updates.automaticChecks.Set(updater.AutomaticChecks())
	w.updates.automaticDownloads.Set(updater.AutomaticDownloads())
	w.updates.lastCheck.Set(updater.LastCheck())
}

func (w *Window) saveUpdatePreference(set func(bool), enabled bool) {
	w.updates.saving.Set(true)
	go func() {
		set(enabled)
		w.dispatch(func() {
			w.syncUpdateSettings()
			w.updates.saving.Set(false)
		})
	}()
}

func (w *Window) renderUpdatesTab() {
	version := mygo.App.Version()
	if version == "" {
		version = locales.UpdatesDevelopment()
	}

	ui.Column().Style(
		s.Width(s.Fill),
		s.Background(colorElevatedBg),
		s.Radius(12),
		s.Padding(18, 20),
		s.Gap(14),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(14)).Children(func() {
			ui.Box().Style(
				s.Width(40),
				s.Height(40),
				s.Radius(10),
				s.NoShrink(true),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Background(colorRowSelectFill),
				s.When(w.updates.enabled.Get, s.Background(colorActiveChannelFill)),
			).Children(func() {
				ui.Icon(iconArrowDown).Style(
					s.FontSize(18),
					s.TextColor(s.Palette.TextMuted),
					s.When(w.updates.enabled.Get, s.TextColor(s.Palette.Accent)),
				)
			})

			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(4)).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Text(locales.UpdatesVersion()).Style(s.FontSize(14), s.FontWeight(s.Semibold))
					ui.Box().Style(
						s.Padding(2, 8),
						s.Radius(6),
						s.Background(colorRowSelectFill),
					).Children(func() {
						ui.Text(version).Selectable().Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.FontFeatures("tnum"))
					})
				})
				ui.Show(w.updates.enabled, func() {
					ui.Text(func() string {
						last := w.updates.lastCheck.Get()
						if last.IsZero() {
							return locales.UpdatesNeverChecked()
						}
						return locales.UpdatesLastCheck(i18n.FormatDate(i18n.Locale(), last.Local(), i18n.DateOptions{Date: i18n.MediumStyle, Time: i18n.ShortStyle}))
					}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				})
			})

			ui.PrimaryButton(locales.UpdatesCheckNow()).
				Disabled(func() bool { return !w.updates.enabled.Get() }).
				OnClick(updater.CheckForUpdates).
				Style(s.NoShrink(true))
		})

		ui.Show(func() bool { return !w.updates.enabled.Get() }, func() {
			ui.Row().Style(
				s.Width(s.Fill),
				s.Align(s.Center),
				s.Gap(8),
				s.Padding(10, 12),
				s.Radius(8),
				s.Background(colorRowSelectFill),
			).Children(func() {
				ui.Icon(iconInfo).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
				ui.Text(locales.UpdatesUnavailable()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.TextColor(s.Palette.TextMuted))
			})
		})
	})

	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
			ui.Text(locales.UpdatesChannel()).AccessHidden(true).Style(s.FontSize(14), s.FontWeight(s.Medium))
			ui.Text(locales.UpdatesChannelHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
		ui.SelectNamed(w.updates.channel, []string{storage.UpdateStable, storage.UpdatePreview}, func(channel string) string {
			if channel == storage.UpdatePreview {
				return locales.UpdatesPreview()
			}
			return locales.UpdatesStable()
		}).Label(locales.UpdatesChannel()).Disabled(!w.configLoaded || w.configStore.ReadOnly()).Style(s.Width(184))
	})

	ui.Divider()

	ui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
		ui.Text(locales.UpdatesBehavior()).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))

		checkDisabled := func() bool { return !w.updates.enabled.Get() || w.updates.saving.Get() }
		installDisabled := func() bool { return checkDisabled() || !w.updates.automaticChecks.Get() }

		renderUpdateSwitchRow(locales.UpdatesAutomaticCheck(), w.updates.automaticChecks, checkDisabled, func() {
			w.saveUpdatePreference(updater.SetAutomaticChecks, w.updates.automaticChecks.Peek())
		})
		renderUpdateSwitchRow(locales.UpdatesAutomaticInstall(), w.updates.automaticDownloads, installDisabled, func() {
			w.saveUpdatePreference(updater.SetAutomaticDownloads, w.updates.automaticDownloads.Peek())
		})
	})
}

func renderUpdateSwitchRow(label string, sig *ui.Signal[bool], disabled func() bool, onChange func()) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		ui.Text(label).AccessHidden(true).Style(
			s.Grow(1),
			s.MinWidth(0),
			s.FontSize(14),
			s.FontWeight(s.Medium),
			s.When(disabled, s.TextColor(s.Palette.TextMuted)),
		)
		ui.Switch(sig, "").Label(label).Disabled(disabled).OnChange(onChange)
	})
}
