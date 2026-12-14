package desktop

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

const (
	settingsTabAccount    = "account"
	settingsTabIdentity   = "identity"
	settingsTabPrivacy    = "privacy"
	settingsTabVoice      = "voice"
	settingsTabVideo      = "video"
	settingsTabSounds     = "sounds"
	settingsTabAppearance = "appearance"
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

var settingsNavItems = []settingsNavItem{
	{id: settingsTabAccount, group: "用户", label: "账户", icon: iconAccount, keywords: "myteamspeak 账号 登录 同步 书签"},
	{id: settingsTabIdentity, group: "用户", label: "身份", icon: iconIdentity, keywords: "安全级别 默认 昵称 唯一标识符 导入 identity"},
	{id: settingsTabPrivacy, group: "用户", label: "隐私", icon: iconLock, keywords: "共享 真实 系统 平台 客户端 版本 隐藏 上报 privacy platform version"},
	{
		id:       settingsTabVoice,
		group:    "音频与体验",
		label:    "语音和音频",
		icon:     iconMic,
		keywords: "语音 音频 麦克风 扬声器 输入 输出 音量 调试 监听 增益 dB RNNoise DeepFilterNet 3 DFN3 WebRTC 降噪 噪音 抑制 回声 消除 抵消 平衡 响度 voice audio mic speaker LUFS",
	},
	{id: settingsTabVideo, group: "音频与体验", label: "视频", icon: iconCamera, keywords: "直播 屏幕共享 硬件加速 编码 解码 H264 HEVC AV1"},
	{id: settingsTabSounds, group: "音频与体验", label: "提示音", icon: iconMusic, keywords: "音效 声音 通知 静音 闭麦 消息 频道 戳一戳 直播 摄像头 sound"},
	{
		id:       settingsTabAppearance,
		group:    "音频与体验",
		label:    "外观",
		icon:     iconPalette,
		keywords: "外观 主题 深色 浅色 系统 theme dark light appearance",
	},
	{id: settingsTabDebug, group: "应用", label: "调试", icon: iconActivity, keywords: "诊断 连接 网络 日志 音频 降噪 回声 平衡 内存 直播 管线 GC debug logs memory"},
	{
		id:       settingsTabAbout,
		group:    "应用",
		label:    "关于",
		icon:     iconInfo,
		keywords: "关于 版本 MyGoSpeak about version",
	},
}

func settingsTabTitle(tab string) string {
	for _, it := range settingsNavItems {
		if it.id == tab {
			return it.label
		}
	}
	return "设置"
}

func (w *Window) renderSettingsDialog() {
	ui.DialogBase(w.settings.open, func(backdrop, panel ui.Element) {
		backdrop.Style(
			s.Padding(44, 48),
			s.Background(s.RGBA(0, 0, 0, 0.55)),
		)
		panel.Label("设置").Style(
			dialogMotion,
			s.Padding(0),
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.MaxWidth(1040),
			s.Radius(12),
			s.Background(colorContentBg),
			s.BorderWidth(1),
			s.BorderColor(colorHairline),
			s.Shadow(s.BoxShadow{Y: 16, Blur: 48, Color: s.RGBA(0, 0, 0, 0.4)}),
			s.Overflow(s.Clip),
		)

		ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			w.renderSettingsSidebar()
			w.renderSettingsContent()
		})
	})
}

func (w *Window) renderSettingsSidebar() {
	ui.Column().Style(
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
			Placeholder("搜索").
			Label("搜索设置").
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
				for _, item := range settingsNavItems {
					if q != "" && !strings.Contains(strings.ToLower(item.label+" "+item.keywords), q) {
						continue
					}
					if len(groups) == 0 || groups[len(groups)-1].title != item.group {
						groups = append(groups, navGroup{title: item.group})
					}
					groups[len(groups)-1].items = append(groups[len(groups)-1].items, item)
				}

				if len(groups) == 0 {
					ui.Text("无匹配设置项").Style(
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
							ui.SidebarItem(item.id, item.icon, item.label)
						}
					})
				}
			})
		}).Label("设置导航").Style(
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
				Label("完成").
				Tooltip("关闭设置").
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
			ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(22, 24, 30, 24)).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.MaxWidth(700), s.Gap(18)).Children(func() {
						switch tab {
						case settingsTabAccount:
							w.renderAccountTab()
						case settingsTabIdentity:
							w.renderIdentityTab()
						case settingsTabPrivacy:
							renderSettingsSwitchRow("共享系统和客户端版本",
								"允许服务器和其他用户读取系统类型和 MyGoSpeak 版本。关闭时只显示 Windows / 3.?.?。下次手动连接时生效。",
								w.settings.shareClientInfo, "共享真实系统和客户端版本", w.applyClientInfo)
						case settingsTabVideo:
							w.renderVideoSettings()
						case settingsTabSounds:
							w.sounds.renderSettings()
						case settingsTabAppearance:
							w.renderSettingsAppearanceTab()
						case settingsTabAbout:
							renderAboutTab()
						default:
							w.renderSettingsVoiceTab()
						}
					})
				})
			})
		})
	})
}

func (w *Window) renderSettingsVoiceTab() {
	w.refreshQuickAudioDevices()
	ui.Column().Style(s.Width(s.Fill), s.Gap(18)).Children(func() {
		ui.Text("语音").Style(s.FontSize(18), s.FontWeight(s.Semibold))

		ui.Box().Style(
			s.Width(s.Fill),
			s.Columns(s.Repeat(2, s.Fr(1))),
			s.Gap(18),
		).Children(func() {
			w.renderAudioDevice("麦克风", w.inputDevice, w.settings.inputDB)
			w.renderAudioDevice("扬声器", w.outputDevice, w.settings.outputDB)
		})
		ui.Dynamic(w.renderMicMonitor)
	})

	ui.Divider()

	ui.Column().Style(s.Width(s.Fill), s.Gap(18)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Text("噪音抑制").Style(s.Grow(1), s.FontSize(14), s.FontWeight(s.Medium))
			ui.Select(w.settings.noiseSuppression, []string{storage.NoiseRNNoise, storage.NoiseDeepFilterNet3, storage.NoiseWebRTC, "关闭"}).
				Label("降噪算法").OnChange(w.applyAudioSettings).Style(s.Width(184))
		})

		renderSettingsSwitchRow(
			"回声抵消",
			"使用 WebRTC AEC3 消除扬声器外放回声",
			w.settings.echoCancellation,
			"启用回声消除",
			w.applyAudioSettings,
		)

		renderSettingsSwitchRow("麦克风自动增益", "在手动增益前平衡说话音量", w.settings.micLeveling, "启用麦克风自动增益", w.applyAudioSettings)
		renderSettingsSwitchRow(
			"自动平衡成员音量",
			"逐个调节收到的人声音量，保留立体声共享的原始动态",
			w.settings.autoLeveling,
			"启用自动平衡成员音量",
			w.applyAudioSettings,
		)
		ui.Show(func() bool { return w.settings.autoLeveling.Get() || w.settings.micLeveling.Get() }, func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
				ui.Text("目标响度").Style(s.FontSize(13))
				ui.StepSlider(w.settings.targetLUFS, storage.MinTargetLUFS, storage.MaxTargetLUFS, 1).
					Label("目标响度").OnChange(w.applyAudioSettings).Style(s.Grow(1), s.MinWidth(0))
				ui.Textf("%.0f LUFS", w.settings.targetLUFS).Style(s.FontFeatures("tnum"), s.FontSize(13))
				ui.Button("恢复默认").Label("恢复默认响度").OnClick(func() {
					w.settings.targetLUFS.Set(storage.DefaultTargetLUFS)
					w.applyAudioSettings()
				})
			})
		})
	})
}

func noiseLabel(mode string) string {
	if mode == storage.NoiseOff {
		return "关闭"
	}
	return mode
}

func (w *Window) micTestDisabledReason() string {
	if w.audioService == nil {
		return "音频引擎不可用"
	}
	var states []string
	if w.away.Get() {
		states = append(states, "离开状态")
	}
	if w.manualMicMuted.Get() {
		states = append(states, "闭麦")
	}
	if w.speakerMuted.Get() {
		states = append(states, "扬声器静音")
	}
	if len(states) == 0 {
		return ""
	}
	return "请先取消" + strings.Join(states, "、")
}

func (w *Window) renderMicMonitor() {
	if !w.settings.open.Get() {
		return
	}
	reason := w.micTestDisabledReason()
	active := ui.NewSignal(false)
	level := ui.NewSignal(-60.0)
	ui.Row().Style(s.Width(s.Fill), s.Gap(14), s.Align(s.Center)).Children(func() {
		button := ui.PrimaryButton(func() string { return ternaryString(active.Get(), "停止监听", "麦克风调试") }).Style(s.Width(112))
		if reason != "" {
			button.Disabled(true).Tooltip(reason)
			ui.Text(reason).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.Shrink(1))
			return
		}
		button.Tooltip("仅在本机监听，建议佩戴耳机").OnClick(func() { level.Set(-60); active.Set(!active.Peek()) })
		ui.Meter(level, -60, 0, &ui.MeterLevels{Warning: -12, Critical: -3}).Label("麦克风电平").Style(s.Grow(1), s.MinWidth(0), s.Height(10))
	})
	ui.Effect(func() {
		if !active.Get() {
			return
		}
		ctx, cancel := context.WithCancel(w.ctx)
		ui.OnCleanup(cancel)
		svc := w.audioService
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
					w.notifyError("麦克风调试失败", err)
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

func (w *Window) renderSettingsAppearanceTab() {
	ui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
		ui.Text("主题").Style(s.FontSize(18), s.FontWeight(s.Semibold))

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
				ui.Text("外观模式").Style(s.FontSize(14), s.FontWeight(s.Medium))
				ui.Text("选择界面配色主题，或自动跟随系统外观").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			ui.Segmented(w.themeMode, "跟随系统", "深色", "浅色").OnChange(func() {
				applyThemeMode(w.themeMode.Peek())
			})
		})
	})
}

func renderAboutTab() {
	ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(48, 0), s.Gap(8)).Children(func() {
		wordmark(28)
		if version := mygo.App.Version(); version != "" {
			ui.Text("v"+version).Selectable().Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
		}
	})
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
			return "默认 - " + d.Name
		}
	}
	return "系统默认"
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
			label: selectedID + " (当前不可用)",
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
		w.renderVolumeSlider(label+"音量", volume)
	})
}

const muteDB = -61 // one step below the -60 dB end of the gain scale

func gainDB(gain float64) float64 {
	if gain <= 0 {
		return muteDB
	}
	return max(muteDB+1, 20*math.Log10(gain))
}

func linearGain(db float64) float64 {
	if db <= muteDB {
		return 0
	}
	return math.Pow(10, db/20)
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
		ui.StepSlider(volume, muteDB, storage.MaxGainDB, 1).Label(label).OnChange(w.applyAudioSettings).Style(s.Width(s.Fill))
	})
}

func (w *Window) renderDeviceSelect(label string, device deviceSelector) {
	sel := ui.SelectBase(device.selectedID)
	sel.Trigger.
		Label(label).
		OnChange(w.applyAudioSettings).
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
		panel.Style(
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
			ui.Text(desc).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
		sw := ui.Switch(sig, "").Label(a11yLabel)
		if onChange != nil {
			sw.OnChange(onChange)
		}
	})
}
