package desktop

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

const (
	settingsTabAccount    = "account"
	settingsTabIdentity   = "identity"
	settingsTabPrivacy    = "privacy"
	settingsTabVoice      = "voice"
	settingsTabLive       = "video"
	settingsTabSounds     = "sounds"
	settingsTabAppearance = "appearance"
	settingsTabUpdates    = "updates"
	settingsTabDebug      = "debug"
	settingsTabAbout      = "about"
)

type settingsState struct {
	open             *ui.Signal[bool]
	debugSection     *ui.Signal[int]
	activeTab        *ui.Signal[string]
	searchQuery      *ui.Signal[string]
	shareClientInfo  *ui.Signal[bool]
	inputDB          *ui.Signal[float64]
	outputDB         *ui.Signal[float64]
	noiseSuppression *ui.Signal[string]
	micLeveling      *ui.Signal[bool]
	echoCancellation *ui.Signal[bool]
	autoLeveling     *ui.Signal[bool]
	targetLUFS       *ui.Signal[float64]
}

func settingsCard(title string, children func()) {
	ui.Column().Style(s.Width(s.Fill), s.Background(colorElevatedBg), s.Radius(12), s.Padding(18), s.Gap(14)).Children(func() {
		ui.Text(title).Style(s.FontSize(14), s.FontWeight(s.Semibold))
		children()
	})
}

type settingsNavItem struct {
	id       string
	group    string
	label    string
	icon     *ui.SVG
	keywords string
}

func settingsNavItems() []settingsNavItem {
	return []settingsNavItem{
		{id: settingsTabAccount, group: locales.User(), label: locales.Account(), icon: iconAccount, keywords: locales.AccountSearch()},
		{id: settingsTabIdentity, group: locales.User(), label: locales.Identity(), icon: iconIdentity, keywords: locales.IdentitySearch()},
		{id: settingsTabPrivacy, group: locales.User(), label: locales.Privacy(), icon: iconLock, keywords: locales.PrivacySearch()},
		{
			id:       settingsTabVoice,
			group:    locales.Experience(),
			label:    locales.VoiceAudio(),
			icon:     iconMic,
			keywords: locales.VoiceSearch(),
		},
		{id: settingsTabLive, group: locales.Experience(), label: locales.Video(), icon: iconCamera, keywords: locales.VideoSearch()},
		{id: settingsTabSounds, group: locales.Experience(), label: locales.Sounds(), icon: iconMusic, keywords: locales.SoundsSearch()},
		{
			id:       settingsTabAppearance,
			group:    locales.Experience(),
			label:    locales.Appearance(),
			icon:     iconPalette,
			keywords: locales.AppearanceSearch(),
		},
		{id: settingsTabUpdates, group: locales.Application(), label: locales.Updates(), icon: iconArrowDown, keywords: locales.UpdatesSearch()},
		{id: settingsTabDebug, group: locales.Application(), label: locales.Debug(), icon: iconActivity, keywords: locales.DebugSearch()},
		{
			id:       settingsTabAbout,
			group:    locales.Application(),
			label:    locales.About(),
			icon:     iconInfo,
			keywords: locales.AboutSearch(),
		},
	}
}

func settingsTabTitle(tab string) string {
	for _, it := range settingsNavItems() {
		if it.id == tab {
			return it.label
		}
	}
	return locales.Settings()
}

func (w *Window) renderSettingsDialog() {
	ui.DialogBase(w.settings.open, func(backdrop, panel ui.Element) {
		backdrop.Style(
			s.Padding(44, 48), controlMotion,
			s.Enter(s.Background(s.Transparent)), s.Exit(s.Background(s.Transparent)),
			s.Background(s.RGBA(0, 0, 0, 0.55)),
		)
		panel.Label(locales.Settings()).Style(
			s.Padding(0),
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.MaxWidth(1040),
			s.Radius(12),
			s.Background(colorContentBg),
			s.When(w.glassEnabled, s.Background(s.Transparent)),
			s.BorderWidth(1),
			s.BorderColor(colorHairline),
			s.Shadow(s.BoxShadow{Y: 16, Blur: 48, Color: s.RGBA(0, 0, 0, 0.4)}),
			s.Overflow(s.Clip),
		)

		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), dialogSlide).Children(func() {
			w.renderSettingsSidebar()
			w.renderSettingsContent()
		})
	})
}

func (w *Window) renderSettingsSidebar() {
	ui.Column().MaterialFunc(w.sidebarGlass).Style(
		s.Width(228),
		s.Height(s.Fill),
		s.NoShrink(true),
		s.Background(colorSidebarBg),
		s.BorderWidth(0, 1, 0, 0),
		s.BorderColor(colorHairline),
		s.Padding(14, 12),
		s.Gap(12),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Padding(4, 6), s.Align(s.Center), s.Gap(10)).Children(func() {
			w.renderAvatar(36, w.selfAvatar)
			ui.Text(w.displayNickname).TooltipTruncated().Style(s.Grow(1), s.MinWidth(0), s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true))
		})

		ui.SearchField(w.settings.searchQuery).
			Placeholder(locales.Search()).
			Label(locales.SearchSettings()).
			Style(
				s.Width(s.Fill),
				s.NoShrink(true),
				s.Height(34),
				s.Radius(7),
				s.Background(colorElevatedBg),
				s.BorderColor(colorHairline),
				s.FontSize(12.5),
			)

		ui.Sidebar(w.settings.activeTab, func() {
			ui.Dynamic(func() {
				q := strings.ToLower(strings.TrimSpace(w.settings.searchQuery.Get()))

				type navGroup struct {
					title string
					items []settingsNavItem
				}
				var groups []navGroup
				for _, item := range settingsNavItems() {
					if q != "" && !strings.Contains(strings.ToLower(item.label+" "+item.keywords), q) {
						continue
					}
					if len(groups) == 0 || groups[len(groups)-1].title != item.group {
						groups = append(groups, navGroup{title: item.group})
					}
					groups[len(groups)-1].items = append(groups[len(groups)-1].items, item)
				}

				if len(groups) == 0 {
					ui.Text(locales.NoSettings()).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.TextMuted),
						s.Padding(12, 8),
					)
					return
				}

				for _, grp := range groups {
					g := grp
					ui.SidebarSection(g.title, nil, func() {
						for _, item := range g.items {
							entry := ui.SidebarItem(item.id, item.icon, item.label)
							if item.id == settingsTabUpdates {
								entry.Children(func() {
									ui.Show(w.hasUpdateAttention, func() {
										ui.Badge(func() string {
											if w.updates.installed.Get() {
												return locales.UpdatesReadyBadge()
											}
											return locales.UpdatesAvailableBadge()
										}).Style(
											s.TextColor(s.Palette.AccentText),
											s.Dynamic(func() s.Attr {
												if w.updates.installed.Get() {
													return s.Background(colorOnlineGreen)
												}
												return s.Background(s.Palette.Accent)
											}),
										)
									})
								})
							}
						}
					})
				}
			})
		}).Label(locales.SettingsNav()).Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Background(s.Transparent),
			s.Padding(2, 0),
		)
	})
}

func (w *Window) renderSettingsContent() {
	ui.Column().Style(
		s.Grow(1),
		s.Height(s.Fill),
		s.MinWidth(0),
		s.Background(colorContentBg),
	).Children(func() {
		ui.Row().Style(
			s.Width(s.Fill),
			s.Height(56),
			s.NoShrink(true),
			s.Padding(0, 16),
			s.Align(s.Center),
			s.BorderWidth(0, 0, 1, 0),
			s.BorderColor(colorHairline),
		).Children(func() {
			ui.Text(func() string {
				return settingsTabTitle(w.settings.activeTab.Get())
			}).Style(s.FontSize(15), s.FontWeight(s.Semibold), s.Grow(1))

			ui.ButtonBase().
				Label(locales.Done()).
				Tooltip(locales.CloseSettings()).
				OnClick(func() { w.settings.open.Set(false) }).
				Style(
					s.Width(30),
					s.Height(30),
					s.Radius(6),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					s.Hover(s.Background(colorRowSelectFill)),
				).
				Children(func() {
					ui.Icon(iconClose).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted))
				})
		})

		ui.DynamicOn(w.settings.activeTab.Get, func(tab string) {
			if tab == settingsTabDebug {
				w.renderDebugTab()
				return
			}
			if tab == settingsTabAbout {
				w.renderAboutTab()
				return
			}
			settingsPage(func() {
				switch tab {
				case settingsTabAccount:
					w.renderAccountTab()
				case settingsTabIdentity:
					w.renderIdentityTab()
				case settingsTabPrivacy:
					renderSettingsSwitchRow(locales.ShareVersion(),
						locales.ShareVersionHint(),
						w.settings.shareClientInfo, locales.ShareRealVersion(), w.applyClientInfo)
				case settingsTabLive:
					w.renderLiveSettings()
				case settingsTabSounds:
					w.sounds.renderSettings()
				case settingsTabAppearance:
					w.renderSettingsAppearanceTab()
				case settingsTabUpdates:
					w.renderUpdatesTab()
				default:
					w.renderSettingsVoiceTab()
				}
			})
		})
	})
}

func settingsPage(content func()) {
	ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(22, 24, 30, 24)).Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.MaxWidth(700), s.Gap(18)).Children(content)
		})
	})
}

func (w *Window) renderSettingsVoiceTab() {
	w.audio.refreshQuickAudioDevices()
	ui.Column().Style(s.Width(s.Fill), s.Gap(18)).Children(func() {
		ui.Text(locales.Voice()).Style(s.FontSize(18), s.FontWeight(s.Semibold))

		ui.Box().Style(
			s.Width(s.Fill),
			s.Columns(s.Repeat(2, s.Fr(1))),
			s.Gap(18),
		).Children(func() {
			w.renderAudioDevice(locales.Microphone(), w.audio.inputDevice, w.settings.inputDB)
			w.renderAudioDevice(locales.Speakers(), w.audio.outputDevice, w.settings.outputDB)
		})
		ui.Dynamic(w.renderMicMonitor)
	})

	ui.Divider()

	ui.Column().Style(s.Width(s.Fill), s.Gap(18)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Text(locales.NoiseSuppression()).Style(s.Grow(1), s.FontSize(14), s.FontWeight(s.Medium))
			ui.SelectNamed(w.settings.noiseSuppression, []string{storage.NoiseRNNoise, storage.NoiseDeepFilterNet3, storage.NoiseWebRTC, storage.NoiseOff}, noiseLabel).
				Label(locales.Denoiser()).OnChange(w.audio.applyAudioSettings).Style(s.Width(184))
		})

		renderSettingsSwitchRow(locales.EchoCancellation(), "", w.settings.echoCancellation, locales.EnableEcho(), w.audio.applyAudioSettings)
		renderSettingsSwitchRow(locales.AutomaticGain(), locales.AutomaticGainHint(), w.settings.micLeveling, locales.EnableGain(), w.audio.applyAudioSettings)
		renderSettingsSwitchRow(locales.Balance(), locales.BalanceHint(), w.settings.autoLeveling, locales.EnableBalance(), w.audio.applyAudioSettings)
		ui.Show(func() bool { return w.settings.autoLeveling.Get() || w.settings.micLeveling.Get() }, func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
				ui.Text(locales.TargetLoudness()).Style(s.FontSize(13))
				ui.StepSlider(w.settings.targetLUFS, storage.MinTargetLUFS, storage.MaxTargetLUFS, 1).
					Label(locales.TargetLoudness()).OnChange(w.audio.applyAudioSettings).Style(s.Grow(1), s.MinWidth(0))
				ui.Textf("%.0f LUFS", w.settings.targetLUFS).Style(s.FontFeatures("tnum"), s.FontSize(13))
				ui.Button(locales.RestoreDefaults()).Label(locales.ResetLoudness()).OnClick(func() {
					w.settings.targetLUFS.Set(storage.DefaultTargetLUFS)
					w.audio.applyAudioSettings()
				})
			})
		})
	})
}

func noiseLabel(mode string) string {
	switch mode {
	case storage.NoiseRNNoise:
		return string(audioengine.NoiseRNNoise)
	case storage.NoiseDeepFilterNet3:
		return string(audioengine.NoiseDeepFilterNet3)
	case storage.NoiseWebRTC:
		return string(audioengine.NoiseWebRTC)
	case storage.NoiseOff:
		return locales.Off()
	default:
		return mode
	}
}

func (w *Window) micTestDisabledReason() string {
	if w.audio.service == nil {
		return locales.AudioUnavailable()
	}
	var states []string
	if w.away.Get() {
		states = append(states, locales.AwayState())
	}
	if w.manualMicMuted.Get() || w.snapshot.Get().ChannelMuted {
		states = append(states, locales.MutedMic())
	}
	if w.speakerMuted.Get() {
		states = append(states, locales.MutedSpeaker())
	}
	if len(states) == 0 {
		return ""
	}
	return locales.DisableFirst(i18n.FormatList(i18n.Locale(), states, i18n.ListOptions{}))
}

func (w *Window) renderMicMonitor() {
	if !w.settings.open.Get() {
		return
	}
	reason := w.micTestDisabledReason()
	active := ui.NewSignal(false)
	level := ui.NewSignal(-60.0)
	ui.Row().Style(s.Width(s.Fill), s.Gap(14), s.Align(s.Center)).Children(func() {
		button := ui.PrimaryButton(func() string { return ternaryString(active.Get(), locales.StopMonitor(), locales.TestMic()) }).Style(s.MinWidth(112), s.NoShrink(true))
		if reason != "" {
			button.Disabled(true).Tooltip(reason)
			ui.Text(reason).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.Shrink(1))
			return
		}
		button.Tooltip(locales.MonitorHint()).OnClick(func() { level.Set(-60); active.Set(!active.Peek()) })
		ui.Meter(level, -60, 0, &ui.MeterLevels{Warning: -12, Critical: -3}).Label(locales.MicLevel()).Style(s.Grow(1), s.MinWidth(0), s.Height(10))
	})
	ui.Effect(func() {
		if !active.Get() {
			return
		}
		ctx, cancel := context.WithCancel(w.ctx)
		ui.OnCleanup(cancel)
		svc := w.audio.service
		go func() {
			err := svc.MonitorMicrophone(ctx, func(db float64) {
				w.dispatch(func() {
					if ctx.Err() == nil {
						level.Set(max(-60, db))
					}
				})
			})
			w.dispatch(func() {
				if ctx.Err() == nil {
					active.Set(false)
					level.Set(-60)
					w.notifyError(locales.MonitorFailed(), err)
				}
			})
		}()
	})
}

func (w *Window) applyClientInfo() {
	if !w.settings.shareClientInfo.Peek() {
		w.service.SetClientInfo("")
		return
	}
	w.service.SetClientInfo(AppName + " " + cmp.Or(mygo.App.Version(), "dev"))
}

type deviceOption struct {
	id    string
	label string
}

type deviceSelector struct {
	devices               *ui.Signal[[]audioengine.Device]
	selectedID            *ui.Signal[string]
	popoverOpen, menuOpen *ui.Signal[bool]
}

func newDeviceSelector() deviceSelector {
	return deviceSelector{
		devices:     ui.NewSignalFunc([]audioengine.Device(nil), nil),
		selectedID:  ui.NewSignal(""),
		popoverOpen: ui.NewSignal(false),
		menuOpen:    ui.NewSignal(false),
	}
}

func (d deviceSelector) activeName() string {
	id := d.selectedID.Get()
	items := deviceMenuItems(d.devices.Get(), id)
	for _, item := range items {
		if item.id == id {
			return item.label
		}
	}
	return items[0].label
}

func defaultDeviceMenuLabel(devices []audioengine.Device) string {
	for _, d := range devices {
		if d.IsDefault && strings.TrimSpace(d.Name) != "" {
			return locales.DefaultDevice(d.Name)
		}
	}
	return locales.SystemDefault()
}

func deviceMenuItems(devices []audioengine.Device, selectedID string) []deviceOption {
	defaultLabel := defaultDeviceMenuLabel(devices)
	items := make([]deviceOption, 1, len(devices)+2)
	items[0].label = defaultLabel
	usedLabels := map[string]bool{defaultLabel: true}
	foundSelected := selectedID == ""
	for _, dev := range devices {
		base := strings.TrimSpace(dev.Name)
		if base == "" {
			base = dev.ID
		}
		label := base
		for suffix := 2; usedLabels[label]; suffix++ {
			label = fmt.Sprintf("%s #%d", base, suffix)
		}
		usedLabels[label] = true
		items = append(items, deviceOption{id: dev.ID, label: label})
		if dev.ID == selectedID {
			foundSelected = true
		}
	}
	if !foundSelected {
		items = append(items, deviceOption{
			id:    selectedID,
			label: locales.DeviceUnavailable(selectedID),
		})
	}
	return items
}

func (w *Window) renderAudioDevice(label string, device deviceSelector, volume *ui.Signal[float64]) {
	ui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
			ui.Text(label).Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
			w.renderDeviceSelect(label, device)
		})
		w.renderVolumeSlider(locales.DeviceVolume(label), volume)
	})
}

const muteDB = storage.MuteGainDB

func linearGain(db float64) float64 {
	return storage.LinearGain(db)
}

func gainLabel(db float64) string {
	db = math.Round(db)
	if db == muteDB {
		return "−∞ dB"
	}
	if db == 0 {
		return "0 dB"
	}
	return fmt.Sprintf("%+.0f dB", db)
}

func (w *Window) renderVolumeSlider(label string, volume *ui.Signal[float64]) {
	ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			ui.Text(label).Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
			ui.Spacer()
			ui.Text(func() string { return gainLabel(volume.Get()) }).Style(s.FontSize(11.5), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
		})
		ui.StepSlider(volume, muteDB, storage.MaxGainDB, 1).Label(label).OnChange(w.audio.applyAudioSettings).Style(s.Width(s.Fill))
	})
}

func (w *Window) renderDeviceSelect(label string, device deviceSelector) {
	sel := ui.SelectBase(device.selectedID)
	sel.Trigger.
		Label(label).
		OnChange(w.audio.applyAudioSettings).
		Style(
			s.Width(s.Fill),
			s.Height(36),
			s.Padding(0, 10, 0, 12),
			s.Radius(7),
			s.Background(colorElevatedBg),
			s.BorderWidth(1),
			s.BorderColor(colorHairline),
			s.Hover(s.Background(colorElevatedHover)),
			s.Align(s.Center),
			s.Gap(8),
		).
		Children(func() {
			ui.Text(device.activeName).
				TooltipTruncated().
				Style(
					s.FontSize(13),
					s.SingleLine(true),
					s.Grow(1),
				)
			ui.Icon(iconChevronDown).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		})

	sel.Popup(func(panel ui.Element) {
		panel.MaterialFunc(w.panelGlass).Style(
			s.Padding(5),
			s.Radius(8),
			s.MaxHeight(260),
			s.Background(colorUserDockBg),
			s.BorderWidth(1),
			s.BorderColor(colorUserDockBorder),
			s.Shadow(s.BoxShadow{Y: 8, Blur: 24, Color: s.RGBA(0, 0, 0, 0.34)}),
		)

		ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(248)).Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(2), s.Align(s.Stretch)).Children(func() {
				ui.Dynamic(func() {
					items := deviceMenuItems(device.devices.Get(), device.selectedID.Get())
					for _, opt := range items {
						id := opt.id
						name := opt.label
						sel.Item(id).
							Label(name).
							Style(
								s.Width(s.Fill),
								s.Padding(8, 10),
								s.Radius(6),
								s.Align(s.Center),
								s.Gap(8),
								s.Hover(s.Background(colorElevatedHover)),
								s.Focused(s.Background(colorElevatedHover)),
								s.Checked(s.Background(colorActiveChannelFill)),
							).
							Children(func() {
								ui.Text(name).Style(s.FontSize(13), s.SingleLine(true), s.Grow(1))
							})
					}
				})
			})
		})
	})
}

func renderSettingsSwitchRow(title, desc string, sig *ui.Signal[bool], a11yLabel string, onChange func()) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
			ui.Text(title).Style(s.FontSize(14), s.FontWeight(s.Medium))
			if desc != "" {
				ui.Text(desc).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			}
		})
		sw := ui.Switch(sig, "").Label(a11yLabel)
		if onChange != nil {
			sw.OnChange(onChange)
		}
	})
}
