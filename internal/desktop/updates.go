package desktop

import (
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/plugins/updater"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/storage"
	"mygospeak/locales"
)

const (
	repoURL       = "https://github.com/9bingyin/MyGoSpeak"
	repoIssuesURL = repoURL + "/issues"
)

type updateSettings struct {
	channel            *ui.Signal[string]
	channelIndex       *ui.Signal[int]
	automaticChecks    *ui.Signal[bool]
	automaticDownloads *ui.Signal[bool]
	enabled            *ui.Signal[bool]
	saving             *ui.Signal[bool]
	installed          *ui.Signal[bool]
	availableVersion   *ui.Signal[string]
	rolledBackVersion  *ui.Signal[string]
	lastCheck          *ui.Signal[time.Time]
	unsubscribeChange  func()
	unsubscribeInstall func()
}

func newUpdateSettings() updateSettings {
	return updateSettings{
		channel:            ui.NewSignal(storage.UpdateStable),
		channelIndex:       ui.NewSignal(0),
		automaticChecks:    ui.NewSignal(false),
		automaticDownloads: ui.NewSignal(false),
		enabled:            ui.NewSignal(false),
		saving:             ui.NewSignal(false),
		installed:          ui.NewSignal(false),
		availableVersion:   ui.NewSignal(""),
		rolledBackVersion:  ui.NewSignal(""),
		lastCheck:          ui.NewSignal(time.Time{}),
	}
}

func (u *updateSettings) close() {
	if u.unsubscribeChange != nil {
		u.unsubscribeChange()
		u.unsubscribeChange = nil
	}
	if u.unsubscribeInstall != nil {
		u.unsubscribeInstall()
		u.unsubscribeInstall = nil
	}
}

func updateChannelToIndex(channel string) int {
	if channel == storage.UpdatePreview {
		return 1
	}
	return 0
}

func updateIndexToChannel(index int) string {
	if index == 1 {
		return storage.UpdatePreview
	}
	return storage.UpdateStable
}

func formatVersion(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		return locales.UpdatesDevelopment()
	}
	if strings.HasPrefix(version, "v") || strings.HasPrefix(version, "V") {
		return version
	}
	return "v" + version
}

func (w *Window) setUpdateChannel(channel string) {
	if channel != storage.UpdatePreview {
		channel = storage.UpdateStable
	}
	w.updates.channel.Set(channel)
	w.updates.channelIndex.Set(updateChannelToIndex(channel))
	mygo.Updater.SetPrereleases(channel == storage.UpdatePreview)
}

func (w *Window) StartUpdates() {
	go func() {
		if !mygo.Updater.Enabled() {
			return
		}
		updater.LastCheck() // Load the plugin's state off the UI thread.
		rolledBack := mygo.Updater.RolledBack()
		w.dispatch(func() {
			w.updates.unsubscribeChange = updater.OnChange(func() {
				if !w.closed.Load() && !w.updates.saving.Peek() {
					w.syncUpdateSettings()
				}
			})
			w.updates.unsubscribeInstall = updater.OnInstalled(func() {
				if !w.closed.Load() {
					w.updates.installed.Set(true)
					w.syncUpdateSettings()
				}
			})
			if rolledBack != "" {
				w.updates.rolledBackVersion.Set(rolledBack)
				msg := locales.UpdatesRolledBack(formatVersion(rolledBack))
				if w.mounted {
					ui.Current().AddToast(ui.Toast{Title: msg, Type: "warning"})
				} else {
					w.pendingToasts = append(w.pendingToasts, ui.Toast{Title: msg, Type: "warning"})
				}
			}
			w.syncUpdateSettings()
			w.updates.enabled.Set(true)
		})
	}()
}

func (w *Window) syncUpdateSettings() {
	w.updates.automaticChecks.Set(updater.AutomaticChecks())
	w.updates.automaticDownloads.Set(updater.AutomaticDownloads())
	w.updates.lastCheck.Set(updater.LastCheck())
	w.updates.availableVersion.Set(updater.AvailableVersion())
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

func (w *Window) hasUpdateAttention() bool {
	return w.updates.installed.Get() || w.updates.availableVersion.Get() != ""
}

func (w *Window) renderUpdatesTab() {
	version := formatVersion(mygo.App.Version())
	hasAvailable := func() bool { return w.updates.availableVersion.Get() != "" }
	canAct := func() bool { return w.updates.installed.Get() || w.updates.enabled.Get() }

	// Top status card
	ui.Column().Style(
		s.Width(s.Fill),
		s.Background(colorElevatedBg),
		s.Radius(12),
		s.Padding(20),
		s.Gap(14),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
					ui.Show(canAct, func() {
						ui.Box().Style(
							s.Width(8),
							s.Height(8),
							s.Radius(4),
							s.NoShrink(true),
							s.Dynamic(func() s.Attr {
								switch {
								case w.updates.installed.Get():
									return s.Background(colorOnlineGreen)
								case hasAvailable():
									return s.Background(s.Palette.Accent)
								default:
									return s.Background(colorOnlineGreen)
								}
							}),
						)
					})

					ui.Text(func() string {
						avail := w.updates.availableVersion.Get()
						switch {
						case w.updates.installed.Get():
							if avail != "" {
								return locales.UpdatesReady(formatVersion(avail))
							}
							return locales.UpdatesRestartNow()
						case avail != "":
							return locales.UpdatesAvailable(formatVersion(avail))
						case w.updates.enabled.Get() && !w.updates.lastCheck.Get().IsZero():
							return locales.UpdatesUpToDate()
						default:
							return version
						}
					}).Selectable().Style(s.FontSize(15.5), s.FontWeight(s.Semibold), s.FontFeatures("tnum"))

					showVersionBadge := func() bool {
						return w.updates.installed.Get() || hasAvailable() || (w.updates.enabled.Get() && !w.updates.lastCheck.Get().IsZero())
					}
					ui.Show(showVersionBadge, func() {
						ui.Badge(version).Style(
							s.Padding(2, 8),
							s.FontWeight(s.Medium),
							s.FontFeatures("tnum"),
						)
					})
				})

				ui.Text(func() string {
					switch {
					case w.updates.installed.Get():
						return locales.UpdatesReadyHint()
					case !w.updates.enabled.Get():
						return locales.UpdatesUnavailable()
					case w.updates.lastCheck.Get().IsZero():
						return locales.UpdatesNeverChecked()
					default:
						last := w.updates.lastCheck.Get()
						return locales.UpdatesLastCheck(i18n.FormatDate(i18n.Locale(), last.Local(), i18n.DateOptions{Date: i18n.MediumStyle, Time: i18n.ShortStyle}))
					}
				}).Style(s.FontSize(12.5), s.TextColor(s.Palette.TextMuted))
			})

			ui.Show(canAct, func() {
				ui.PrimaryButton(func() string {
					switch {
					case w.updates.installed.Get():
						return locales.UpdatesRestartNow()
					case hasAvailable():
						return locales.UpdatesViewUpdate()
					default:
						return locales.UpdatesCheckNow()
					}
				}).
					OnClick(func() {
						if w.updates.installed.Peek() {
							mygo.App.Relaunch()
							return
						}
						updater.CheckForUpdates()
					}).
					Style(s.NoShrink(true))
			}, func() {
				ui.Button(locales.UpdatesCheckNow()).Disabled(true).Style(s.NoShrink(true))
			})
		})

		ui.Show(func() bool { return w.updates.rolledBackVersion.Get() != "" }, func() {
			ui.Divider()
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Icon(iconInfo).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				ui.Text(func() string {
					return locales.UpdatesRolledBack(formatVersion(w.updates.rolledBackVersion.Get()))
				}).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.TextColor(s.Palette.Warning))
			})
		})
	})

	// Channel & automatic behavior card
	ui.Column().Style(
		s.Width(s.Fill),
		s.Background(colorElevatedBg),
		s.Radius(12),
		s.Padding(18, 20),
		s.Gap(16),
	).Children(func() {
		readOnly := !w.configLoaded || w.configStore.ReadOnly()

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			var titleEl, hintEl ui.Element
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
				titleEl = ui.Text(locales.UpdatesChannel()).Style(s.FontSize(14), s.FontWeight(s.Medium))
				hintEl = ui.Text(locales.UpdatesChannelHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})

			seg := ui.Segmented(w.updates.channelIndex, locales.UpdatesStable(), locales.UpdatesPreview())
			seg.LabelledBy(titleEl).DescribedBy(hintEl).Disabled(readOnly).OnChange(func() {
				ch := updateIndexToChannel(w.updates.channelIndex.Peek())
				w.updates.channel.Set(ch)
				mygo.Updater.SetPrereleases(ch == storage.UpdatePreview)
			})
			if readOnly {
				seg.Choice(0).Disabled(true)
				seg.Choice(1).Disabled(true)
			}
		})

		ui.Divider()

		ui.Column().Style(s.Width(s.Fill), s.Gap(14)).Children(func() {
			ui.Text(locales.UpdatesBehavior()).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))

			checkDisabled := func() bool { return !w.updates.enabled.Get() || w.updates.saving.Get() }
			installDisabled := func() bool { return checkDisabled() || !w.updates.automaticChecks.Get() }

			renderUpdateSwitchRow(locales.UpdatesAutomaticCheck(), locales.UpdatesAutomaticCheckHint(), w.updates.automaticChecks, checkDisabled, func() {
				w.saveUpdatePreference(updater.SetAutomaticChecks, w.updates.automaticChecks.Peek())
			})
			renderUpdateSwitchRow(locales.UpdatesAutomaticInstall(), locales.UpdatesAutomaticInstallHint(), w.updates.automaticDownloads, installDisabled, func() {
				w.saveUpdatePreference(updater.SetAutomaticDownloads, w.updates.automaticDownloads.Peek())
			})
		})
	})
}

func renderUpdateSwitchRow(label, desc string, sig *ui.Signal[bool], disabled func() bool, onChange func()) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		var titleEl, descEl ui.Element
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
			titleEl = ui.Text(label).Style(
				s.FontSize(14),
				s.FontWeight(s.Medium),
				s.When(disabled, s.TextColor(s.Palette.TextMuted)),
			)
			if desc != "" {
				descEl = ui.Text(desc).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			}
		})
		sw := ui.Switch(sig, "").LabelledBy(titleEl).Disabled(disabled).OnChange(onChange)
		if descEl.Valid() {
			sw.DescribedBy(descEl)
		}
	})
}
