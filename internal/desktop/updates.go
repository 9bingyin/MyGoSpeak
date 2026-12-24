package desktop

import (
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/storage"
	"mygospeak/locales"
)

const (
	repoURL       = "https://github.com/9bingyin/MyGoSpeak"
	repoIssuesURL = repoURL + "/issues"
)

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

func (w *Window) hasUpdateAttention() bool {
	return w.updates.release.Get() != nil
}

func (w *Window) renderUpdatesTab() {
	u := &w.updates
	confirming := ui.NewSignal(false)
	version := formatVersion(mygo.App.Version())
	busy := func() bool { return u.phase.Get().busy() }
	hideAction := func() bool { return busy() || confirming.Get() }
	channelLocked := func() bool { return !w.configLoaded || w.configStore.ReadOnly() || busy() || u.ready() }

	ui.Column().Style(settingsCardStyle, s.Gap(16)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(4)).Children(func() {
				ui.Text(AppName+" "+version).Style(s.FontSize(15), s.FontWeight(s.Semibold), s.FontFeatures("tnum"))
				ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Wrap(true)).Role(ui.RoleStatus).Children(func() {
					ui.Show(busy, u.renderProgress)
					ui.Text(u.pageStatus).Tooltip(u.failureDetail).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted),
						s.When(func() bool { return u.phase.Get() == updateFailed }, s.TextColor(s.Palette.Danger)),
						s.When(u.ready, s.TextColor(colorOnlineGreen)))
					ui.Show(func() bool { return u.phase.Get() == updateUpToDate }, func() {
						ui.Text(u.lastCheckLabel).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					})
				})
			})
			ui.PrimaryButton(func() string {
				if u.ready() {
					return locales.UpdatesRestartNow()
				}
				return u.actionLabel()
			}).
				Disabled(func() bool { return !u.enabled.Get() || hideAction() }).
				IgnoreInput(hideAction).
				AccessHidden(hideAction).
				OnClick(func() {
					if u.phase.Peek() == updateReady && w.snapshot.Peek().Status == ts.StatusConnected {
						confirming.Set(true)
						return
					}
					w.updateAction()
				}).
				Style(s.NoShrink(true), s.When(hideAction, s.Opacity(0)))
		})

		ui.Show(confirming, func() {
			ui.Divider()
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
				ui.Text(locales.UpdatesRestartHint()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(13), s.TextColor(s.Palette.Warning))
				ui.Button(locales.Cancel()).OnClick(func() { confirming.Set(false) }).Style(s.NoShrink(true))
				ui.PrimaryButton(locales.UpdatesRestart()).OnClick(func() {
					confirming.Set(false)
					mygo.App.Relaunch()
				}).Style(s.NoShrink(true))
			})
		})

		ui.Show(func() bool { return u.rolledBackVersion.Get() != "" }, func() {
			ui.Divider()
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Icon(iconInfo).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				ui.Text(func() string {
					return locales.UpdatesRolledBack(formatVersion(u.rolledBackVersion.Get()))
				}).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.TextColor(s.Palette.Warning))
			})
		})
	})

	ui.DynamicOn(u.release.Get, renderUpdateNotes)

	// Channel & automatic behavior card
	ui.Column().Style(settingsCardStyle, s.Gap(16)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			var titleEl, hintEl ui.Element
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
				titleEl = ui.Text(locales.UpdatesChannel()).Style(s.FontSize(14), s.FontWeight(s.Medium))
				hintEl = ui.Text(locales.UpdatesChannelHint()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})

			seg := ui.Segmented(u.channelIndex, locales.UpdatesStable(), locales.UpdatesPreview())
			seg.LabelledBy(titleEl).DescribedBy(hintEl).Disabled(channelLocked).OnChange(func() {
				w.setUpdateChannel(updateIndexToChannel(u.channelIndex.Peek()))
				u.checkErr, u.installErr = nil, nil
				u.release.Set(nil)
				u.phase.Set(updateIdle)
				u.lastCheck.Set(time.Time{})
				if u.enabled.Peek() {
					w.saveUpdatePreferences()
				}
				w.scheduleUpdateCheck(time.Second)
			})
			seg.Choice(0).Disabled(channelLocked)
			seg.Choice(1).Disabled(channelLocked)
		})

		ui.Divider()

		ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
			checkDisabled := func() bool { return !u.enabled.Get() || u.readOnly.Get() }
			installDisabled := func() bool { return checkDisabled() || !u.automaticChecks.Get() }

			renderSettingsSwitchRow(locales.UpdatesAutomaticCheck(), "", u.automaticChecks, "", func() {
				w.saveUpdatePreferences()
				w.scheduleUpdateCheck(time.Second)
			}).Disabled(checkDisabled)
			renderSettingsSwitchRow(locales.UpdatesAutomaticInstall(), locales.UpdatesAutomaticInstallHint(), u.automaticDownloads, "", func() {
				w.saveUpdatePreferences()
				if u.canAutoInstall() {
					w.installUpdate()
				}
			}).Disabled(installDisabled)
		})
	})
}

func (u *updateSettings) lastCheckLabel() string {
	last := u.lastCheck.Get()
	if last.IsZero() {
		return locales.UpdatesNeverChecked()
	}
	return locales.UpdatesLastCheck(i18n.FormatDate(i18n.Locale(), last.Local(), i18n.DateOptions{Date: i18n.MediumStyle, Time: i18n.ShortStyle}))
}

func (u *updateSettings) failureDetail() string {
	if u.phase.Get().busy() {
		return ""
	}
	err := u.installErr
	if err == nil {
		err = u.checkErr
	}
	// Keep the original error for diagnosis, never the signed URL in the UI.
	if req, ok := errors.AsType[*url.Error](err); ok {
		err = req.Err
	}
	detail := errorText(err)
	if strings.Contains(detail, "://") || strings.Contains(detail, "?") {
		return ""
	}
	return detail
}

func (u *updateSettings) pageStatus() string {
	switch u.phase.Get() {
	case updateReady:
		return locales.UpdatesReady(formatVersion(u.version()))
	case updateAvailable:
		return locales.UpdatesAvailable(formatVersion(u.version()))
	case updateIdle:
		if !u.enabled.Get() {
			return locales.UpdatesUnavailable()
		}
		return u.lastCheckLabel()
	case updateUpToDate:
		return locales.UpdatesUpToDate()
	default:
		return u.status()
	}
}

func renderUpdateNotes(up *mygo.Update) {
	if up == nil || strings.TrimSpace(up.Notes) == "" {
		return
	}
	ui.Column().Style(settingsCardStyle, s.Gap(12)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(locales.UpdatesNotes()).Style(s.FontSize(14), s.FontWeight(s.Semibold))
			ui.Text(formatVersion(up.Version)).Style(s.Grow(1), s.FontSize(12.5), s.TextColor(s.Palette.TextMuted))
			if !up.Date.IsZero() {
				ui.Text(i18n.FormatDate(i18n.Locale(), up.Date.Local(), i18n.DateOptions{Date: i18n.MediumStyle})).
					Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			}
		})
		ui.Divider()
		markdown.View(up.Notes, &markdown.Options{Theme: &markdown.Theme{FontSize: 13}})
	})
}
