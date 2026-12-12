package desktop

import (
	"fmt"
	"math"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
)

// renderUserDock renders the Discord-inspired floating bottom-left dock containing
// an optional voice-connected status strip (with app-audio share & disconnect)
// stacked directly above the user avatar/status and split mic/headphone/settings controls.
func (w *Window) renderUserDock() {
	ui.Column().Style(
		s.Width(s.Fill),
		s.NoShrink(true),
		s.Padding(0, 8, 8, 8),
	).Children(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Radius(12),
			s.Background(colorUserDockBg),
			s.BorderWidth(1),
			s.BorderColor(colorUserDockBorder),
			s.Shadow(s.BoxShadow{Y: 4, Blur: 14, Color: s.RGBA(0, 0, 0, 0.22)}),
		).Children(func() {
			w.renderVoiceConnectedStrip()
			w.renderUserDockRow()
		})
	})
}

func (w *Window) renderVoiceConnectedStrip() {
	showStrip := func() bool {
		snap := w.snapshot.Get()
		return snap.Status == ts.StatusConnected || snap.Reconnecting
	}

	ui.Show(showStrip, func() {
		ui.Row().Style(
			s.Width(s.Fill),
			s.Padding(8, 10),
			s.Align(s.Center),
			s.Gap(6),
			s.BorderWidth(0, 0, 1, 0),
			s.BorderColor(colorHairline),
		).Children(func() {
			ui.Column().Style(
				s.Grow(1),
				s.MinWidth(0),
				s.Padding(2, 4),
				s.Gap(2),
			).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
					ui.Box().Style(
						s.Width(7),
						s.Height(7),
						s.Radius(4),
						s.NoShrink(true),
						s.Background(func() s.Color {
							if w.snapshot.Get().Reconnecting {
								return s.Palette.Warning
							}
							return colorOnlineGreen
						}),
					)
					ui.Text(func() string {
						if w.snapshot.Get().Reconnecting {
							return "正在重连…"
						}
						return "语音已连接"
					}).Style(
						s.FontSize(12),
						s.FontWeight(s.Semibold),
						s.TextColor(func() s.Color {
							if w.snapshot.Get().Reconnecting {
								return s.Palette.Warning
							}
							return colorOnlineGreen
						}),
					)
					ui.Show(func() bool { return w.snapshot.Get().HasRoundTrip }, func() {
						ui.Text(func() string {
							return fmt.Sprintf("%d ms", w.snapshot.Get().RoundTrip.Milliseconds())
						}).Style(
							s.FontSize(10.5),
							s.FontFeatures("tnum"),
							s.TextColor(s.Palette.TextMuted),
						)
					})
				})

				ui.Text(func() string {
					snap := w.snapshot.Get()
					if ch, ok := snap.View.Channel(snap.SelfChannelID); ok && ch.Name != "" {
						return "# " + ch.Name
					}
					if title := snap.ServerTitle(); title != "" {
						return title
					}
					return "已连接频道"
				}).Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
					s.Width(s.Fill),
				)
			})

			shareActive := func() bool { return w.appAudio.activeID.Get() != "" }
			shareTip := func() string {
				id := w.appAudio.activeID.Get()
				if id == "" {
					return "共享应用音频"
				}
				name := w.appAudio.activeName.Get()
				if name == "" {
					name = id
				}
				if w.micMuted.Get() {
					return "正在共享：" + name + "（闭麦已静音）"
				}
				return "正在共享：" + name
			}
			shareBtn := ui.ButtonBase().
				Label("共享应用音频").
				Tooltip(shareTip).
				OnClick(w.toggleAppAudioPopover).
				Style(
					s.Width(28),
					s.Height(28),
					s.Radius(7),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					s.Hover(s.Background(colorRowSelectFill)),
					s.Dynamic(func() s.Attr {
						if !shareActive() {
							return s.Attr{}
						}
						if w.micMuted.Get() {
							return s.Background(colorWarningSurface)
						}
						return s.Background(colorActiveChannelFill)
					}),
				).
				Children(func() {
					ui.Icon(iconMusic).Style(
						s.FontSize(14),
						s.TextColor(func() s.Color {
							if !shareActive() {
								return s.Palette.TextMuted
							}
							if w.micMuted.Get() {
								return s.Palette.Warning
							}
							return s.Palette.Accent
						}),
					)
				})

			ui.Popover(shareBtn, w.appAudio.open, func(_ ui.Element) {
				w.renderAppAudioPopover()
			}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8})

			ui.ButtonBase().
				Label("断开连接").
				Tooltip("断开服务器连接").
				OnClick(w.disconnect).
				Style(
					s.Width(28),
					s.Height(28),
					s.Radius(7),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					s.Hover(s.Background(colorMutedPillBg)),
				).
				Children(func() {
					ui.Icon(iconPhoneOff).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted))
				})
		})
	})
}

func (w *Window) renderUserDockRow() {
	statusText := func() string {
		snap := w.snapshot.Get()
		switch {
		case snap.Status == ts.StatusConnected:
			if w.speakerMuted.Get() {
				return "已静音"
			}
			if w.micMuted.Get() {
				return "已闭麦"
			}
			return "在线"
		case snap.Reconnecting:
			return "正在重连…"
		case snap.Status == ts.StatusConnecting:
			return "正在连接…"
		default:
			return "离线"
		}
	}

	ui.Row().Style(
		s.Width(s.Fill),
		s.Padding(7, 8),
		s.Align(s.Center),
		s.Gap(6),
	).Children(func() {
		// Left: Avatar with bottom-right status badge + stacked nickname/status.
		ui.Row().Style(
			s.Grow(1),
			s.MinWidth(0),
			s.Padding(3, 5, 3, 3),
			s.Align(s.Center),
			s.Gap(8),
		).Children(func() {
			ui.Box().Style(s.Width(34), s.Height(34), s.NoShrink(true)).Children(func() {
				ui.DynamicOn(w.displayNickname, func(nick string) {
					ui.Avatar(nick, nil).Style(
						s.Width(34),
						s.Height(34),
						s.FontSize(13),
					)
				})
				ui.Box().Style(
					s.Position(s.Absolute),
					s.Bottom(-1),
					s.Right(-1),
					s.Width(12),
					s.Height(12),
					s.Radius(6),
					s.BorderWidth(2),
					s.BorderColor(colorUserDockBg),
					s.Background(func() s.Color {
						snap := w.snapshot.Get()
						switch {
						case snap.Status == ts.StatusConnected:
							return colorOnlineGreen
						case snap.Status == ts.StatusConnecting || snap.Reconnecting:
							return s.Palette.Warning
						default:
							return s.Palette.TextMuted.Alpha(0.65)
						}
					}),
				)
			})

			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				ui.Text(w.displayNickname).Style(
					s.FontSize(13),
					s.FontWeight(s.Semibold),
					s.SingleLine(true),
				)
				ui.Text(statusText).Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
				)
			})
		})

		// Right: Discord-style split mic pill, split headphones pill, and gear settings button.
		ui.Row().Style(s.Align(s.Center), s.Gap(3), s.NoShrink(true)).Children(func() {
			w.renderDockMicControl()
			w.renderDockSpeakerControl()

			ui.ButtonBase().
				Label("音频设置").
				Tooltip("语音和音频设置").
				OnClick(w.openAudioSettings).
				Style(
					s.Width(30),
					s.Height(30),
					s.Radius(8),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					s.Hover(s.Background(colorRowSelectFill)),
					s.Pressed(s.Background(colorRowSelectFill)),
				).
				Children(func() {
					ui.Icon(iconSettings).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted))
				})
		})
	})
}

func (w *Window) renderDockMicControl() {
	micLabel := func() string {
		return ternaryString(w.micMuted.Get(), "取消闭麦", "闭麦")
	}

	ui.Row().Style(
		s.Height(30),
		s.Radius(8),
		s.Align(s.Center),
		s.When(w.micMuted, s.Background(colorMutedPillBg)),
	).Children(func() {
		ui.ToggleBase(w.micMuted).
			Label(micLabel).
			Tooltip(micLabel).
			OnChange(func() {
				w.setMicrophoneMuted(w.micMuted.Peek())
			}).
			Style(
				s.Width(28),
				s.Height(30),
				s.Radius(8, 0, 0, 8),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Hover(s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(func() *ui.SVG {
					if w.micMuted.Get() {
						return iconMicOff
					}
					return iconMic
				}).Style(
					s.FontSize(15),
					s.TextColor(func() s.Color {
						if w.micMuted.Get() {
							return colorMutedIcon
						}
						return s.Palette.TextMuted
					}),
				)
			})

		ui.Show(w.micMuted, func() {
			ui.Box().Style(
				s.Width(1),
				s.Height(16),
				s.Background(colorMutedIcon.Alpha(0.25)),
			)
		})

		arrow := ui.ButtonBase().
			Label("选择麦克风").
			Tooltip("输入设备与输入音量").
			OnClick(w.toggleMicPopover).
			Style(
				s.Width(17),
				s.Height(30),
				s.Radius(0, 8, 8, 0),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Hover(s.Background(colorRowSelectFill)),
				s.When(w.micPopoverOpen, s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(iconChevronDown).Style(
					s.FontSize(11),
					s.Rotate(func() float32 {
						if w.micPopoverOpen.Get() {
							return 180
						}
						return 0
					}),
					s.TextColor(func() s.Color {
						if w.micMuted.Get() {
							return colorMutedIcon
						}
						return s.Palette.TextMuted
					}),
				)
			})

		ui.PopoverBase(arrow, w.micPopoverOpen, func(panel ui.Element) {
			w.renderQuickAudioPopover(panel, quickAudioPopoverConfig{
				deviceTitle:    "输入设备",
				volumeTitle:    "输入音量",
				activeName:     w.activeInputDeviceName,
				devices:        w.quickInputDevices,
				selectedIDSig:  w.quickInputID,
				deviceMenuOpen: w.micDeviceMenuOpen,
				volumeSig:      w.audioModal.inputVolume,
				onSelectDevice: w.selectQuickInputDevice,
				onVolumeChange: w.setInputVolume,
			})
		}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8})
	})
}

func (w *Window) renderDockSpeakerControl() {
	speakerLabel := func() string {
		return ternaryString(w.speakerMuted.Get(), "取消静音", "静音")
	}

	ui.Row().Style(
		s.Height(30),
		s.Radius(8),
		s.Align(s.Center),
		s.When(w.speakerMuted, s.Background(colorMutedPillBg)),
	).Children(func() {
		ui.ToggleBase(w.speakerMuted).
			Label(speakerLabel).
			Tooltip(speakerLabel).
			OnChange(func() {
				w.setSpeakerMuted(w.speakerMuted.Peek())
			}).
			Style(
				s.Width(28),
				s.Height(30),
				s.Radius(8, 0, 0, 8),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Hover(s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(func() *ui.SVG {
					if w.speakerMuted.Get() {
						return iconHeadphonesOff
					}
					return iconHeadphones
				}).Style(
					s.FontSize(15),
					s.TextColor(func() s.Color {
						if w.speakerMuted.Get() {
							return colorMutedIcon
						}
						return s.Palette.TextMuted
					}),
				)
			})

		ui.Show(w.speakerMuted, func() {
			ui.Box().Style(
				s.Width(1),
				s.Height(16),
				s.Background(colorMutedIcon.Alpha(0.25)),
			)
		})

		arrow := ui.ButtonBase().
			Label("选择扬声器").
			Tooltip("输出设备与输出音量").
			OnClick(w.toggleSpkPopover).
			Style(
				s.Width(17),
				s.Height(30),
				s.Radius(0, 8, 8, 0),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Hover(s.Background(colorRowSelectFill)),
				s.When(w.spkPopoverOpen, s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(iconChevronDown).Style(
					s.FontSize(11),
					s.Rotate(func() float32 {
						if w.spkPopoverOpen.Get() {
							return 180
						}
						return 0
					}),
					s.TextColor(func() s.Color {
						if w.speakerMuted.Get() {
							return colorMutedIcon
						}
						return s.Palette.TextMuted
					}),
				)
			})

		ui.PopoverBase(arrow, w.spkPopoverOpen, func(panel ui.Element) {
			w.renderQuickAudioPopover(panel, quickAudioPopoverConfig{
				deviceTitle:    "输出设备",
				volumeTitle:    "输出音量",
				activeName:     w.activeOutputDeviceName,
				devices:        w.quickOutputDevices,
				selectedIDSig:  w.quickOutputID,
				deviceMenuOpen: w.spkDeviceMenuOpen,
				volumeSig:      w.audioModal.outputVolume,
				onSelectDevice: w.selectQuickOutputDevice,
				onVolumeChange: w.setOutputVolume,
			})
		}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8})
	})
}

type quickAudioPopoverConfig struct {
	deviceTitle    string
	volumeTitle    string
	activeName     func() string
	devices        *ui.Signal[[]audioengine.Device]
	selectedIDSig  *ui.Signal[string]
	deviceMenuOpen *ui.Signal[bool]
	volumeSig      *ui.Signal[float64]
	onSelectDevice func(id string)
	onVolumeChange func(volume float64)
}

func (w *Window) renderQuickAudioPopover(panel ui.Element, cfg quickAudioPopoverConfig) {
	panel.Style(
		s.Width(242),
		s.Padding(6),
		s.Radius(10),
		s.Background(colorUserDockBg),
		s.BorderWidth(1),
		s.BorderColor(colorUserDockBorder),
		s.Shadow(s.BoxShadow{Y: 10, Blur: 28, Color: s.RGBA(0, 0, 0, 0.34)}),
	)

	ui.Column().Style(s.Width(s.Fill), s.Gap(2), s.Align(s.Stretch)).Children(func() {
		// 1. Device selector row with right-side radio submenu.
		trigger := ui.ButtonBase().
			Label(cfg.deviceTitle).
			OnClick(func() {
				cfg.deviceMenuOpen.Set(!cfg.deviceMenuOpen.Peek())
			}).
			Style(
				s.Width(s.Fill),
				s.Padding(9, 10),
				s.Radius(7),
				s.Align(s.Center),
				s.Gap(8),
				s.Hover(s.Background(colorElevatedHover)),
				s.When(cfg.deviceMenuOpen, s.Background(colorElevatedHover)),
			).
			Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
					ui.Text(cfg.deviceTitle).Style(
						s.FontSize(13.5),
						s.FontWeight(s.Medium),
					)
					ui.Text(cfg.activeName).Style(
						s.FontSize(11.5),
						s.LineHeight(1.35),
						s.TextColor(s.Palette.TextMuted),
					)
				})
				ui.Icon(iconChevronRight).Style(
					s.FontSize(14),
					s.TextColor(s.Palette.TextMuted),
					s.NoShrink(true),
				)
			})

		ui.PopoverBase(trigger, cfg.deviceMenuOpen, func(sub ui.Element) {
			renderQuickDeviceSubmenu(sub, cfg)
		}, ui.Placement{Side: ui.SideRight, Align: s.Start, Offset: 10})

		// Divider
		ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Margin(5, 4), s.Background(colorHairline))

		// 2. Volume slider (0% - 200%).
		ui.Column().Style(s.Width(s.Fill), s.Padding(6, 10, 8, 10), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				ui.Text(cfg.volumeTitle).Style(s.FontSize(13), s.FontWeight(s.Medium))
				ui.Spacer()
				ui.Text(func() string {
					return fmt.Sprintf("%d%%", int(math.Round(cfg.volumeSig.Get()*100)))
				}).Style(
					s.FontSize(11.5),
					s.FontFeatures("tnum"),
					s.TextColor(s.Palette.TextMuted),
				)
			})
			ui.Slider(cfg.volumeSig, 0, 2).
				Label(cfg.volumeTitle).
				OnChange(func() {
					cfg.onVolumeChange(cfg.volumeSig.Peek())
				}).
				Style(s.Width(s.Fill))
		})

		// Divider
		ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Margin(5, 4), s.Background(colorHairline))

		// 3. Jump directly to Settings -> Voice & Audio.
		ui.ButtonBase().
			Label("语音设置").
			OnClick(w.openAudioSettings).
			Style(
				s.Width(s.Fill),
				s.Padding(9, 10),
				s.Radius(7),
				s.Align(s.Center),
				s.Gap(10),
				s.Hover(s.Background(colorElevatedHover)),
				s.Pressed(s.Background(colorElevatedHover)),
			).
			Children(func() {
				ui.Icon(iconSettings).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
				ui.Text("语音设置").Style(s.FontSize(13.5), s.FontWeight(s.Medium))
			})
	})
}

func renderQuickDeviceSubmenu(panel ui.Element, cfg quickAudioPopoverConfig) {
	panel.Style(
		s.Width(306),
		s.MaxHeight(320),
		s.Padding(6),
		s.Radius(10),
		s.Background(colorUserDockBg),
		s.BorderWidth(1),
		s.BorderColor(colorUserDockBorder),
		s.Shadow(s.BoxShadow{Y: 10, Blur: 28, Color: s.RGBA(0, 0, 0, 0.36)}),
	)

	ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(306)).Children(func() {
		ui.RadioGroup(func() {
			ui.Dynamic(func() {
				devices := cfg.devices.Get()
				curID := cfg.selectedIDSig.Get()

				items := make([]deviceOption, 0, len(devices)+2)
				items = append(items, deviceOption{
					id:    "",
					label: defaultDeviceMenuLabel(devices),
				})
				foundSelected := curID == ""
				for _, dev := range devices {
					label := strings.TrimSpace(dev.Name)
					if label == "" {
						label = dev.ID
					}
					items = append(items, deviceOption{id: dev.ID, label: label})
					if curID != "" && dev.ID == curID {
						foundSelected = true
					}
				}
				if !foundSelected {
					items = append(items, deviceOption{
						id:    curID,
						label: curID + " (当前不可用)",
					})
				}

				for _, opt := range items {
					id := opt.id
					label := opt.label
					selected := func() bool { return cfg.selectedIDSig.Get() == id }

					ui.RadioBase(cfg.selectedIDSig, id).
						Label(label).
						OnChange(func() { cfg.onSelectDevice(id) }).
						Style(
							s.Width(s.Fill),
							s.Padding(9, 10),
							s.Radius(6),
							s.Align(s.Center),
							s.Gap(12),
							s.Hover(s.Background(colorElevatedHover)),
							s.Pressed(s.Background(colorElevatedHover)),
						).
						Children(func() {
							ui.Text(label).Style(
								s.FontSize(13),
								s.SingleLine(true),
								s.Grow(1),
							)

							ui.Show(selected, func() {
								ui.Box().Style(
									s.Width(18),
									s.Height(18),
									s.Radius(9),
									s.NoShrink(true),
									s.Align(s.Center),
									s.Justify(s.Center),
									s.Background(s.Palette.Accent),
								).Children(func() {
									ui.Box().Style(
										s.Width(6),
										s.Height(6),
										s.Radius(3),
										s.Background(s.Hex("#ffffff")),
									)
								})
							}, func() {
								ui.Box().Style(
									s.Width(18),
									s.Height(18),
									s.Radius(9),
									s.NoShrink(true),
									s.BorderWidth(1.5),
									s.BorderColor(s.Palette.TextMuted.Alpha(0.55)),
								)
							})
						})
				}
			})
		}).Label(cfg.deviceTitle).Style(s.Width(s.Fill), s.Gap(2), s.Align(s.Stretch))
	})
}
