package desktop

import (
	"fmt"
	"math"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

func (w *Window) renderConnectModal() {
	ui.Dialog(w.connectForm.open, func(panel ui.Element) {
		panel.Label("连接服务器")
		canSubmit := func() bool {
			return strings.TrimSpace(w.connectForm.address.Get()) != ""
		}
		submitIfReady := func() {
			if strings.TrimSpace(w.connectForm.address.Peek()) != "" {
				w.submitConnectForm()
			}
		}

		ui.Column().Style(s.Width(420), s.Padding(22), s.Gap(16)).Children(func() {
			ui.Text(func() string {
				if w.connectForm.editingID.Get() != "" {
					return "编辑书签"
				}
				return "连接服务器"
			}).Style(s.FontSize(17), s.FontWeight(s.Bold))

			ui.Form(func() {
				ui.Field("服务器地址", func() {
					ui.TextInput(w.connectForm.address).
						Placeholder("例如 127.0.0.1 或 ts.example.com:9987").
						OnSubmit(submitIfReady).
						AutoFocus().
						Style(s.Width(s.Fill))
				})

				ui.Field("身份", func() {
					ui.Row().Style(s.Width(s.Fill)).Children(func() { w.identitySelect(w.connectForm.identityID, true) })
				})
				ui.Field("昵称", func() {
					ui.TextInput(w.connectForm.nickname).
						Placeholder("留空使用身份昵称").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field("书签名称", func() {
					ui.TextInput(w.connectForm.name).
						Placeholder("可选，留空则使用服务器地址").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field("服务器密码", func() {
					ui.TextInput(w.connectForm.serverPassword).
						Password(true).
						Placeholder("可选，无密码可留空").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field("默认频道", func() {
					ui.TextInput(w.connectForm.defaultChannel).
						Placeholder("可选，例如 Lobby").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Show(func() bool { return w.connectForm.editingID.Get() == "" }, func() {
					ui.Field("", func() {
						ui.Checkbox(w.connectForm.saveBookmark, "保存为服务器书签")
					})
				})
			})

			ui.Show(func() bool {
				return w.snapshot.Get().LastError != "" && w.connectForm.editingID.Get() == ""
			}, func() {
				ui.Text(func() string { return "上次错误：" + w.snapshot.Get().LastError }).
					Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
			})

			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				ui.Spacer()
				ui.Button("取消").OnClick(func() {
					w.connectForm.open.Set(false)
				})
				ui.PrimaryButton(func() string {
					if w.connectForm.editingID.Get() != "" {
						return "保存"
					}
					return "连接"
				}).Disabled(func() bool { return !canSubmit() }).OnClick(submitIfReady)
			})
		})
	})
}

func (w *Window) submitConnectForm() {
	address := strings.TrimSpace(w.connectForm.address.Peek())
	nickname := strings.TrimSpace(w.connectForm.nickname.Peek())
	if address == "" {
		return
	}

	name := strings.TrimSpace(w.connectForm.name.Peek())
	if name == "" {
		name = address
	}

	identityID := w.connectForm.identityID.Peek()
	bookmarkID := w.connectForm.editingID.Peek()
	serverPassword := w.connectForm.serverPassword.Peek()
	defaultChannel := strings.TrimSpace(w.connectForm.defaultChannel.Peek())

	if w.connectForm.saveBookmark.Peek() || bookmarkID != "" {
		next := slices.Clone(w.profile.Peek().Bookmarks)
		if bookmarkID == "" {
			bookmarkID = storage.NewID()
			next = append(next, storage.Bookmark{
				ID:             bookmarkID,
				IdentityID:     identityID,
				Name:           name,
				Address:        address,
				Nickname:       nickname,
				ServerPassword: serverPassword,
				DefaultChannel: defaultChannel,
			})
		} else {
			for i := range next {
				if next[i].ID == bookmarkID {
					next[i].IdentityID = identityID
					next[i].Name = name
					next[i].Address = address
					next[i].Nickname = nickname
					next[i].ServerPassword = serverPassword
					if next[i].DefaultChannel != defaultChannel {
						next[i].ChannelPassword = ""
					}
					next[i].DefaultChannel = defaultChannel
					break
				}
			}
		}
		if !w.saveBookmarks(next) {
			return
		}
	}

	shouldConnect := w.connectForm.connectNow
	params := teamspeak.ConnectParams{
		BookmarkID:     bookmarkID,
		Address:        address,
		Nickname:       nickname,
		ServerPassword: serverPassword,
		DefaultChannel: defaultChannel,
	}
	w.connectForm.open.Set(false)

	if shouldConnect {
		w.connectWithParams(params, identityID)
	}
}

func (w *Window) renderChannelPasswordModal() {
	ui.Dialog(w.passwordPrompt.open, func(panel ui.Element) {
		panel.Label("加入加密频道")
		ui.Column().Style(s.Width(360), s.Padding(22), s.Gap(14)).Children(func() {
			ui.Column().Style(s.Gap(4)).Children(func() {
				ui.Text("加入加密频道").Style(s.FontSize(17), s.FontWeight(s.Bold))
				ui.Text(func() string {
					return "请输入“" + w.passwordPrompt.channelName.Get() + "”的频道密码。"
				}).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})

			ui.TextInput(w.passwordPrompt.password).
				Password(true).
				Placeholder("频道密码").
				OnSubmit(w.confirmChannelPassword).
				AutoFocus().
				Style(s.Width(s.Fill))

			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				ui.Spacer()
				ui.Button("取消").OnClick(func() {
					w.passwordPrompt.open.Set(false)
				})
				ui.PrimaryButton("加入").OnClick(w.confirmChannelPassword)
			})
		})
	})
}

func (w *Window) confirmChannelPassword() {
	gen := w.passwordPrompt.sessionGen
	cid := w.passwordPrompt.channelID
	pwd := w.passwordPrompt.password.Peek()
	w.passwordPrompt.open.Set(false)
	w.passwordPrompt.password.Set("")
	w.joinChannel(gen, cid, pwd)
}

func (w *Window) renderDeleteBookmarkAlert() {
	ui.AlertDialog(
		w.deleteConfirm.open,
		func() string { return "删除书签“" + w.deleteConfirm.bookmarkName.Get() + "”？" },
		"此操作无法撤销，但不会影响当前已建立的连接。",
		ui.AlertButton{Label: "取消"},
		ui.AlertButton{
			Label:       "删除",
			Destructive: true,
			OnClick: func() {
				w.deleteBookmark(w.deleteConfirm.bookmarkID)
				w.deleteConfirm.bookmarkID = ""
				w.deleteConfirm.bookmarkName.Set("")
			},
		},
	)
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
	{
		id:       settingsTabVoice,
		group:    "音频与体验",
		label:    "语音和音频",
		icon:     iconMic,
		keywords: "语音 音频 麦克风 扬声器 输入 输出 音量 降噪 噪音 抑制 回声 消除 抵消 平衡 响度 诊断 voice audio mic speaker LUFS",
	},
	{
		id:       settingsTabAppearance,
		group:    "音频与体验",
		label:    "外观",
		icon:     iconPalette,
		keywords: "外观 主题 深色 浅色 系统 theme dark light appearance",
	},
	{
		id:       settingsTabAbout,
		group:    "应用",
		label:    "关于",
		icon:     iconInfo,
		keywords: "关于 版本 协议 引擎 about version",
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

func (w *Window) renderAudioSettingsModal() {
	ui.DialogBase(w.audioModal.open, func(backdrop, panel ui.Element) {
		backdrop.Style(
			s.Padding(44, 48),
			s.Background(s.RGBA(0, 0, 0, 0.55)),
		)
		panel.Label("设置").Style(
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
		// Top user identity summary matching Discord's settings rail header.
		ui.Row().Style(s.Width(s.Fill), s.Padding(4, 6), s.Align(s.Center), s.Gap(10)).Children(func() {
			w.renderAvatar(36, w.selfAvatar)
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				ui.Text(w.displayNickname).Style(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true))
				ui.Text("TeamSpeak 客户端").Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
			})
		})

		// Native SearchField with clear button and Escape-to-clear.
		ui.SearchField(w.audioModal.searchQuery).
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

		// Native MyGo Sidebar source list with grouped sections, keyboard Up/Down/Home/End, and RoleTree a11y.
		ui.Sidebar(w.audioModal.activeTab, func() {
			ui.Dynamic(func() {
				q := strings.ToLower(strings.TrimSpace(w.audioModal.searchQuery.Get()))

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
		// Right header bar with section title and close button (Discord style).
		ui.Row().Style(
			s.Width(s.Fill),
			s.Height(56),
			s.NoShrink(true),
			s.Padding(0, 20, 0, 36),
			s.Align(s.Center),
			s.BorderWidth(0, 0, 1, 0),
			s.BorderColor(colorHairline),
		).Children(func() {
			ui.Text(func() string {
				return settingsTabTitle(w.audioModal.activeTab.Get())
			}).Style(s.FontSize(15), s.FontWeight(s.Semibold), s.Grow(1))

			ui.ButtonBase().
				Label("完成").
				Tooltip("关闭设置").
				OnClick(func() { w.audioModal.open.Set(false) }).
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

		ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
			ui.Column().Style(
				s.Width(s.Fill),
				s.Align(s.Center),
				s.Padding(28, 36, 36, 36),
			).Children(func() {
				ui.Column().Style(
					s.Width(s.Fill),
					s.MaxWidth(700),
					s.Gap(24),
				).Children(func() {
					ui.DynamicOn(w.audioModal.activeTab.Get, func(tab string) {
						switch tab {
						case settingsTabAccount:
							w.renderAccountTab()
						case settingsTabIdentity:
							w.renderIdentityTab()
						case settingsTabAppearance:
							w.renderSettingsAppearanceTab()
						case settingsTabAbout:
							w.renderSettingsAboutTab()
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
	// Section 1: Voice devices + input/output volume sliders (Discord layout, without input profiles).
	ui.Column().Style(s.Width(s.Fill), s.Gap(18)).Children(func() {
		ui.Text("语音").Style(s.FontSize(18), s.FontWeight(s.Semibold))

		ui.Box().Style(
			s.Width(s.Fill),
			s.Columns(s.Repeat(2, s.Fr(1))),
			s.Gap(18),
		).Children(func() {
			// Left column: Microphone device + Microphone volume.
			ui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
					ui.Text("麦克风").Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
					w.renderDeviceSelect("麦克风", w.quickInputID, w.quickInputDevices, w.activeInputDeviceName)
				})

				ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
						ui.Text("麦克风音量").Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
						ui.Spacer()
						ui.Text(func() string {
							return fmt.Sprintf("%d%%", int(math.Round(w.audioModal.inputVolume.Get()*100)))
						}).Style(s.FontSize(11.5), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
					})
					ui.Slider(w.audioModal.inputVolume, 0, 2).
						Label("麦克风音量").
						OnChange(func() { w.setInputVolume(w.audioModal.inputVolume.Peek()) }).
						Style(s.Width(s.Fill))
				})
			})

			// Right column: Speaker device + Speaker volume.
			ui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
					ui.Text("扬声器").Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
					w.renderDeviceSelect("扬声器", w.quickOutputID, w.quickOutputDevices, w.activeOutputDeviceName)
				})

				ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
						ui.Text("扬声器音量").Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
						ui.Spacer()
						ui.Text(func() string {
							return fmt.Sprintf("%d%%", int(math.Round(w.audioModal.outputVolume.Get()*100)))
						}).Style(s.FontSize(11.5), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
					})
					ui.Slider(w.audioModal.outputVolume, 0, 2).
						Label("扬声器音量").
						OnChange(func() { w.setOutputVolume(w.audioModal.outputVolume.Peek()) }).
						Style(s.Width(s.Fill))
				})
			})
		})
	})

	ui.Divider()

	// Section 2: DSP voice processing (no input profile section).
	ui.Column().Style(s.Width(s.Fill), s.Gap(18)).Children(func() {
		renderSettingsSwitchRow(
			"噪音抑制",
			"减少您麦克风的背景噪声 · 由 RNNoise 提供支持",
			w.audioModal.noiseSuppression,
			"启用麦克风降噪",
			w.applyAudioModalSettings,
		)

		renderSettingsSwitchRow(
			"回声抵消",
			"使用 WebRTC AEC3 消除扬声器外放回声",
			w.audioModal.echoCancellation,
			"启用回声消除",
			w.applyAudioModalSettings,
		)

		renderSettingsSwitchRow(
			"自动平衡成员音量",
			"逐个调节收到的人声音量，保留立体声共享的原始动态",
			w.audioModal.autoLeveling,
			"启用自动平衡成员音量",
			w.applyAudioModalSettings,
		)
		ui.Show(w.audioModal.autoLeveling, func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
				ui.Text("目标响度").Style(s.FontSize(13))
				ui.StepSlider(w.audioModal.targetLUFS, storage.MinTargetLUFS, storage.MaxTargetLUFS, 1).
					Label("目标响度").OnChange(w.applyAudioModalSettings).Style(s.Grow(1), s.MinWidth(0))
				ui.Textf("%.0f LUFS", w.audioModal.targetLUFS).Style(s.FontFeatures("tnum"), s.FontSize(13))
				ui.Button("恢复默认").Label("恢复默认响度").OnClick(func() {
					w.audioModal.targetLUFS.Set(storage.DefaultTargetLUFS)
					w.applyAudioModalSettings()
				})
			})
		})
	})

	ui.Divider()

	// Section 3: Native CollapsibleBase advanced voice settings & live telemetry.
	ui.Column().Style(s.Width(s.Fill), s.Gap(14)).Children(func() {
		adv := ui.CollapsibleBase(w.audioModal.advancedOpen)
		adv.Trigger.
			Label("显示高级语音设置").
			OnChange(func() {
				if w.audioModal.advancedOpen.Peek() {
					w.refreshAudioStats()
				}
			}).
			Style(
				s.Width(s.Fill),
				s.Padding(6, 4),
				s.Radius(8),
				s.Align(s.Center),
				s.Gap(16),
				s.Hover(s.Background(colorRowHoverSoft)),
			).
			Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
					ui.Text("显示高级语音设置").Style(s.FontSize(14), s.FontWeight(s.Medium))
					ui.Text("语音引擎诊断、抖动缓冲与丢包恢复统计").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				})
				ui.Box().Style(
					s.Width(32),
					s.Height(32),
					s.Radius(6),
					s.NoShrink(true),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.Background(colorElevatedBg),
					s.BorderWidth(1),
					s.BorderColor(colorHairline),
				).Children(func() {
					ui.Icon(iconChevronDown).Style(
						s.FontSize(14),
						s.TextColor(s.Palette.TextMuted),
						s.Rotate(func() float32 {
							if w.audioModal.advancedOpen.Get() {
								return 180
							}
							return 0
						}),
					)
				})
			})

		adv.Panel(func(panel ui.Element) {
			panel.Style(s.Width(s.Fill), s.Gap(12))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				ui.Text("语音引擎诊断").Style(s.FontSize(14), s.FontWeight(s.Semibold))
				ui.Spacer()
				ui.Button("刷新").
					Style(s.FontSize(12), s.Padding(4, 12)).
					OnClick(w.refreshAudioStats)
			})

			ui.Show(w.audioModal.hasStats, func() {
				ui.Column().Style(
					s.Width(s.Fill),
					s.Padding(12, 14),
					s.Gap(6),
					s.Radius(8),
					s.Background(colorElevatedBg),
					s.BorderWidth(1),
					s.BorderColor(colorHairline),
				).Children(func() {
					ui.Text(func() string {
						st := w.audioModal.stats.Get()
						return fmt.Sprintf(
							"抖动缓冲 %d ms · 收包 %d（乱序 %d / 迟到 %d / 重复 %d / 无效 %d）",
							st.JitterBufferMs, st.PacketsReceived, st.PacketsReordered, st.PacketsLate, st.PacketsDuplicate, st.PacketsInvalid,
						)
					}).Style(s.Font("monospace"), s.FontSize(11.5), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))

					ui.Text(func() string {
						st := w.audioModal.stats.Get()
						return fmt.Sprintf(
							"丢包恢复 FEC %d / PLC %d · 欠载 %d / 采丢 %d · 流错误 播 %d / 采 %d",
							st.FramesFEC, st.FramesPLC, st.PlaybackUnderruns, st.CaptureDrops, st.PlaybackStreamErrors, st.CaptureStreamErrors,
						)
					}).Style(s.Font("monospace"), s.FontSize(11.5), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
				})
			}, func() {
				ui.Text("暂无语音引擎诊断数据").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
	})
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
				w.applyThemeMode(w.themeMode.Peek())
			})
		})
	})
}

func (w *Window) renderSettingsAboutTab() {
	rows := []struct {
		label string
		value string
	}{
		{"客户端", "TeamSpeak Desktop Client (Go + MyGo 1.0)"},
		{"协议栈", "teamspeak-go (支持 TeamSpeak 3 & TeamSpeak 6)"},
		{"音频引擎", "Rust 音频管线（WebRTC AEC3 · RNNoise · BS.1770 响度平衡 · libopus · 单应用音频捕获）"},
	}

	ui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
		ui.Text("关于").Style(s.FontSize(18), s.FontWeight(s.Semibold))

		ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
			for i, r := range rows {
				if i > 0 {
					ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Background(colorHairline))
				}
				ui.Row().Style(s.Width(s.Fill), s.Padding(12, 2), s.Align(s.Center), s.Gap(16)).Children(func() {
					ui.Text(r.label).Style(s.Width(96), s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
					ui.Text(r.value).Selectable().Style(s.FontSize(13), s.Grow(1))
				})
			}
		})
	})
}

func (w *Window) renderDeviceSelect(
	label string,
	selectedID *ui.Signal[string],
	devices *ui.Signal[[]audioengine.Device],
	activeName func() string,
) {
	sel := ui.SelectBase(selectedID)
	sel.Trigger.
		Label(label).
		OnChange(w.applyAudioModalSettings).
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
			ui.Text(activeName).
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
					items := deviceMenuItems(devices.Get(), selectedID.Get())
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
