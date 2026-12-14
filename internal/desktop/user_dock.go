package desktop

import (
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/locales"
)

const dockIconSize = 18

func (w *Window) renderUserDock() {
	ui.Column().Style(
		s.Width(s.Fill),
		s.NoShrink(true),
		s.Padding(0, 8, 8, 8),
	).Children(func() {
		ui.Column().MaterialFunc(w.barGlass).Style(
			s.Width(s.Fill),
			s.Radius(12),
			s.Background(colorUserDockBg),
			s.BorderWidth(1),
			s.BorderColor(colorUserDockBorder),
			s.When(w.glassEnabled, s.Radius(18), s.BorderColor(s.Transparent)),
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
		ui.Column().Style(
			s.Width(s.Fill), s.NoShrink(true),
			ui.Animate(&ui.Transition{Animation: quickMotion}),
			s.Enter(s.Collapse(true)), s.Exit(s.Collapse(true)),
		).Children(w.renderVoiceControls)
	})
}

func (w *Window) renderVoiceControls() {
	ui.Row().Style(
		s.Width(s.Fill), s.Padding(8, 10, 6, 10), s.Align(s.Center), s.Gap(6),
	).Children(func() {
		ui.Show(func() bool { return w.snapshot.Get().Reconnecting }, func() {
			ui.Text(locales.Reconnecting()).Style(s.Grow(1), s.FontSize(12), s.TextColor(s.Palette.Warning))
		}, w.renderVoiceConnection)

		shareTip := func() string {
			id := w.audio.appAudio.activeID.Get()
			if id == "" {
				return locales.ShareAppAudio()
			}
			name := w.audio.appAudio.activeName.Get()
			if name == "" {
				name = id
			}
			if w.outgoingMuted() {
				return locales.SharingMuted(name)
			}
			return locales.SharingApp(name)
		}
		shareBtn := ui.ButtonBase().Group().
			Label(locales.ShareAppAudio()).
			Tooltip(shareTip).
			OnClick(w.audio.toggleAppAudioPopover).
			Style(
				s.Width(28),
				s.Height(28),
				s.Radius(7), controlMotion,
				s.Align(s.Center),
				s.Justify(s.Center),
				s.NoShrink(true),
				s.Dynamic(func() s.Attr {
					if w.audio.appAudio.activeID.Get() == "" {
						return s.Of(s.TextColor(s.Palette.TextMuted), s.Hover(s.TextColor(s.Palette.Text), s.Background(colorRowSelectFill)))
					}
					if w.outgoingMuted() {
						return s.Of(s.TextColor(s.Palette.Warning), s.Background(colorWarningSurface))
					}
					return s.Of(s.TextColor(s.Palette.Accent), s.Background(colorActiveChannelFill))
				}),
			)
		shareBtn.Children(func() {
			ui.Icon(iconMusic).Style(dockIconMotion(shareBtn, 1.5, -7))
		})

		ui.Popover(shareBtn, w.audio.appAudio.open, func(panel ui.Element) {
			panel.MaterialFunc(w.panelGlass).Style(panelMotion)
			w.renderAppAudioPopover()
		}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8})

		hangup := ui.ButtonBase().
			Group().Label(locales.Disconnect()).
			Tooltip(locales.Disconnect()).
			OnClick(w.disconnect).
			Style(
				s.Width(28),
				s.Height(28),
				s.Radius(7), controlMotion,
				s.Align(s.Center),
				s.Justify(s.Center),
				s.NoShrink(true),
				s.Hover(s.Background(colorMutedPillBg)),
			)
		hangup.Children(func() {
			ui.Icon(iconPhoneOff).Style(
				s.TextColor(s.Palette.TextMuted), s.GroupHover(s.TextColor(colorMutedIcon)),
				dockIconMotion(hangup, 3, -8),
			)
		})
	})
	w.renderStreamButtons()
}

func dockIconMotion(button ui.Element, rise, tilt float32) s.Attr {
	y, turn := ui.NewAnimated(0, quickMotion), ui.NewAnimated(0, quickMotion)
	button.OnHover(func(in bool) {
		if !in {
			y.Set(0)
			turn.Set(0)
			return
		}
		y.Play([]ui.Keyframe{
			{},
			{At: 160 * time.Millisecond, Value: -rise, Ease: ui.EaseOut},
			{At: 350 * time.Millisecond, Value: rise * 0.25, Ease: ui.EaseInOut},
			{At: 470 * time.Millisecond, Ease: ui.EaseOut},
		})
		turn.Play([]ui.Keyframe{
			{},
			{At: 100 * time.Millisecond, Value: tilt, Ease: ui.EaseOut},
			{At: 230 * time.Millisecond, Value: -tilt * 0.65, Ease: ui.EaseInOut},
			{At: 340 * time.Millisecond, Value: tilt * 0.25, Ease: ui.EaseInOut},
			{At: 450 * time.Millisecond, Ease: ui.EaseOut},
		})
	})
	return s.Of(s.FontSize(dockIconSize), controlMotion, s.GroupPressed(s.Scale(0.9)), ui.LivePose(ui.AnimatedPose{Y: y, Rotate: turn}))
}

var (
	dockStatusMotion = dockTextMotion(-12)
	dockNameMotion   = dockTextMotion(12)
	settingsGear     = s.Of(
		s.FontSize(dockIconSize), s.NoShrink(true),
		ui.Animate(&ui.Transition{
			Animation: ui.Animation{Duration: 360 * time.Millisecond, Ease: ui.CubicBezier(0.22, 0.7, 0.25, 1)},
			Pose:      true, Colors: true,
		}),
		s.GroupHover(s.Rotate(180), s.TextColor(s.Palette.Text)),
	)
)

func dockTextMotion(y float32) s.Attr {
	return s.Of(overlayTransition, s.Enter(s.Opacity(0), s.Y(y)), s.Exit(s.Opacity(0), s.Y(y)))
}

func (w *Window) renderUserDockRow() {
	statusText := func() string {
		snap := w.snapshot.Get()
		switch {
		case snap.Status == ts.StatusConnected:
			if w.away.Get() {
				if msg := strings.TrimSpace(w.awayMessage.Get()); msg != "" {
					return locales.AwayStatus(msg)
				}
				return locales.Away()
			}
			if w.speakerMuted.Get() {
				return locales.Muted()
			}
			if w.micMuted.Get() {
				return locales.MicMuted()
			}
			return locales.Online()
		case snap.Reconnecting || snap.Status == ts.StatusConnecting:
			return statusLabel(snap.Status, snap.Reconnecting)
		default:
			if w.away.Get() {
				return locales.AwayDisconnected()
			}
			return locales.Offline()
		}
	}

	hovered := ui.NewSignal(false)
	ui.Row().OnHover(hovered.Set).Style(
		s.Width(s.Fill),
		s.Padding(7, 8),
		s.Align(s.Center),
		s.Gap(6),
	).Children(func() {
		ui.Row().Style(
			s.Grow(1),
			s.MinWidth(0),
			s.Padding(3, 4, 3, 3),
			s.Align(s.Center),
			s.Gap(8),
		).Children(func() {
			ui.Box().Style(s.Width(34), s.Height(34), s.NoShrink(true)).Children(func() {
				w.renderAvatar(34, w.selfAvatar)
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
							if w.away.Get() {
								return s.Palette.Warning
							}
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
				ui.Text(w.displayNickname).
					TooltipTruncated().
					Style(
						s.FontSize(13),
						s.FontWeight(s.Semibold),
						s.SingleLine(true),
					)
				ui.Box().Style(s.Width(s.Fill), s.Overflow(s.Clip), s.FontSize(11), s.TextColor(s.Palette.TextMuted)).Children(func() {
					accountName := func() string {
						if user := w.account.user.Get(); user != nil {
							return user.Name
						}
						return ""
					}
					ui.Show(func() bool { return hovered.Get() && accountName() != "" }, func() {
						ui.Text(accountName).TooltipTruncated().Style(s.SingleLine(true), dockNameMotion)
					}, func() {
						ui.Text(statusText).TooltipTruncated().Style(s.SingleLine(true), dockStatusMotion)
					})
				})
			})
		})

		ui.Row().Style(s.Align(s.Center), s.Gap(3), s.NoShrink(true)).Children(func() {
			w.renderDockAFKControl()

			w.renderDockAudioControl(w.microphoneControl())

			w.renderDockAudioControl(dockAudioControlConfig{
				muted:         w.speakerMuted,
				mutedLabel:    locales.Unmute(),
				unmutedLabel:  locales.Mute(),
				iconNormal:    iconHeadphones,
				iconMuted:     iconHeadphonesOff,
				arrowLabel:    locales.ChooseSpeakers(),
				arrowTooltip:  locales.OutputOptions(),
				onToggleMuted: func() { w.setSpeakerMuted(w.speakerMuted.Peek()) },
				device:        w.audio.outputDevice,
				deviceTitle:   locales.OutputDevice(),
				volumeTitle:   locales.OutputVolume(),
				volumeSig:     w.settings.outputDB,
			})

			ui.ButtonBase().Group().
				Label(locales.AudioSettings()).
				Tooltip(locales.VoiceAudioSettings()).
				OnClick(w.openSettings).
				Style(
					s.Width(28),
					s.Height(30),
					s.Radius(8),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					controlMotion,
					s.Hover(s.Background(colorRowSelectFill)),
					s.Pressed(s.Scale(0.92)),
				).
				Children(func() {
					ui.Icon(iconSettings).Style(s.TextColor(s.Palette.TextMuted), settingsGear)
				})
		})
	})
}

func (w *Window) renderDockAFKControl() {
	afkLabel := func() string {
		return ternaryString(w.away.Get(), locales.BackOnline(), locales.SetAway())
	}
	afkTooltip := func() string {
		if w.away.Get() {
			if msg := strings.TrimSpace(w.awayMessage.Get()); msg != "" {
				return locales.AwayReason(msg)
			}
			return locales.BackOnline()
		}
		return locales.SetAwayAFK()
	}

	ui.Row().Style(
		s.Height(30),
		s.Radius(8),
		s.Align(s.Center),
		s.NoShrink(true),
		controlMotion,
		s.When(w.away, s.Background(colorWarningSurface)),
	).Children(func() {
		ui.ToggleBase(w.away).Group().
			Label(afkLabel).
			Tooltip(afkTooltip).
			OnChange(func() {
				w.afkPopoverOpen.Set(false)
				w.afkEditingMsg.Set(false)
				w.setAway(w.away.Peek(), "")
			}).
			Style(
				s.Width(27),
				s.Height(30),
				s.Radius(8, 0, 0, 8),
				s.Align(s.Center),
				s.Justify(s.Center),
				controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(iconAFK).Style(
					s.FontSize(dockIconSize), controlMotion, s.TextColor(s.Palette.TextMuted),
					s.GroupHover(s.TextColor(s.Palette.Text), s.Y(-1.5), s.Rotate(-10)),
					s.GroupPressed(s.Y(0), s.Rotate(0), s.Scale(0.9)),
					s.When(w.away, s.TextColor(s.Palette.Warning), s.GroupHover(s.TextColor(s.Palette.Warning))),
				)
			})

		ui.Box().Style(s.Width(1), s.Height(16), s.When(w.away, s.Background(s.Palette.Warning.Alpha(0.35))))

		arrow := ui.ButtonBase().
			Label(locales.AwayMenu()).
			Tooltip(locales.StatusAndMessage()).
			OnClick(w.toggleAFKPopover).
			Style(
				s.Width(16),
				s.Height(30),
				s.Radius(0, 8, 8, 0),
				s.Align(s.Center),
				s.Justify(s.Center),
				controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
				s.When(w.afkPopoverOpen, s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(iconChevronDown).Style(
					s.FontSize(11),
					chevronMotion,
					s.Rotate(func() float32 {
						if w.afkPopoverOpen.Get() {
							return 180
						}
						return 0
					}),
					s.TextColor(func() s.Color {
						if w.afkPopoverOpen.Get() {
							return s.Palette.Accent
						}
						if w.away.Get() {
							return s.Palette.Warning
						}
						return s.Palette.TextMuted
					}),
				)
			})

		ui.PopoverBase(arrow, w.afkPopoverOpen, func(panel ui.Element) {
			w.renderAFKPopover(panel)
		}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8})
	})
}

func (w *Window) renderAFKPopover(panel ui.Element) {
	panel.MaterialFunc(w.panelGlass).Style(
		panelMotion,
		s.Width(272),
		s.Padding(8),
		s.Radius(10),
		s.Background(colorUserDockBg),
		s.BorderWidth(1),
		s.BorderColor(colorUserDockBorder),
		s.Shadow(s.BoxShadow{Y: 10, Blur: 28, Color: s.RGBA(0, 0, 0, 0.36)}),
	)

	ui.Show(w.afkEditingMsg, func() {
		w.renderAFKMessageEditorView()
	}, func() {
		w.renderAFKMenuMainView()
	})
}

func (w *Window) renderAFKMenuMainView() {
	toggleActionLabel := func() string {
		if w.away.Get() {
			return locales.ClearAway()
		}
		if w.snapshot.Get().Status == ts.StatusConnected {
			return locales.AwayOnServer()
		}
		return locales.SetAway()
	}

	ui.Column().Style(s.Width(s.Fill), s.Gap(4), s.Align(s.Stretch)).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Padding(4, 8, 4, 8), s.Gap(3)).Children(func() {
			ui.Text(func() string {
				if w.away.Get() {
					return locales.IsAway()
				}
				return locales.Status()
			}).Style(
				s.FontSize(12),
				s.FontWeight(s.Medium),
				s.TextColor(func() s.Color {
					if w.away.Get() {
						return s.Palette.Warning
					}
					return s.Palette.TextMuted
				}),
			)

			ui.Show(func() bool { return w.away.Get() && strings.TrimSpace(w.awayMessage.Get()) != "" }, func() {
				ui.Text(func() string {
					return locales.CurrentAwayMessage(w.awayMessage.Get())
				}).Style(
					s.FontSize(11.5),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
				)
			})
		})

		ui.ButtonBase().
			Label(toggleActionLabel).
			OnClick(func() {
				next := !w.away.Peek()
				w.afkPopoverOpen.Set(false)
				w.setAway(next, "")
			}).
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
				ui.Icon(iconAFK).Style(
					s.FontSize(17),
					s.NoShrink(true),
					s.TextColor(func() s.Color {
						if w.away.Get() {
							return s.Palette.Warning
						}
						return s.Palette.Text
					}),
				)
				ui.Text(toggleActionLabel).Style(s.FontSize(13.5), s.FontWeight(s.Medium), s.Grow(1))
			})

		ui.ButtonBase().
			Label(locales.SetAwayMessage()).
			OnClick(w.openAFKMessageEditor).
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
				ui.Icon(iconEdit).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
				ui.Text(locales.SetAwayMessage()).Style(s.FontSize(13.5), s.FontWeight(s.Medium), s.Grow(1))
				ui.Icon(iconChevronRight).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
			})
	})
}

func (w *Window) renderAFKMessageEditorView() {
	ui.Column().Style(s.Width(s.Fill), s.Padding(4, 6), s.Gap(12), s.Align(s.Stretch)).Children(func() {
		ui.ButtonBase().
			Label(locales.Back()).
			OnClick(func() { w.afkEditingMsg.Set(false) }).
			Style(
				s.Padding(4, 4),
				s.Radius(6),
				s.Align(s.Center),
				s.Gap(6),
				s.AlignSelf(s.Start),
				s.Hover(s.Background(colorElevatedHover)),
			).
			Children(func() {
				ui.Icon(iconChevronLeft).Style(s.FontSize(15), s.TextColor(s.Palette.Accent), s.NoShrink(true))
				ui.Text(locales.Back()).Style(s.FontSize(14), s.FontWeight(s.Semibold))
			})

		ui.Row().Style(
			s.Width(s.Fill),
			s.Height(36),
			s.Padding(0, 8, 0, 12),
			s.Radius(999),
			s.Background(colorElevatedBg),
			s.BorderWidth(1.5),
			s.BorderColor(colorHairline),
			s.FocusWithin(s.BorderColor(s.Palette.Accent)),
			s.Align(s.Center),
			s.Gap(6),
		).Children(func() {
			ui.TextInput(w.afkDraftMsg).
				Placeholder(locales.AwayMessage()).
				OnSubmit(w.submitAFKMessage).
				AutoFocus().
				Label(locales.AwayMessage()).
				FocusRing(false).
				Style(
					s.Grow(1),
					s.Background(s.Transparent),
					s.BorderWidth(0),
					s.Padding(0),
					s.FontSize(13),
				)

			ui.Show(func() bool { return w.afkDraftMsg.Get() != "" }, func() {
				ui.ButtonBase().
					Label(locales.ClearMessage()).
					Tooltip(locales.Clear()).
					OnClick(func() { w.afkDraftMsg.Set("") }).
					Style(
						s.Width(22),
						s.Height(22),
						s.Radius(6),
						s.Align(s.Center),
						s.Justify(s.Center),
						s.NoShrink(true),
						s.Hover(s.Background(colorRowSelectFill)),
					).
					Children(func() {
						ui.Icon(iconBackspace).Style(s.FontSize(14), s.TextColor(s.Palette.Accent))
					})
			})
		})

		ui.Row().Style(s.Width(s.Fill), s.Padding(2, 4, 0, 4), s.Align(s.Center)).Children(func() {
			ui.ButtonBase().
				Label(locales.Away()).
				OnClick(w.submitAFKMessage).
				Style(
					s.Padding(6, 12),
					s.Radius(6),
					s.Hover(s.Background(colorElevatedHover)),
				).
				Children(func() {
					ui.Text(locales.Away()).Style(
						s.FontSize(13.5),
						s.FontWeight(s.Semibold),
						s.TextColor(s.Palette.Accent),
					)
				})

			ui.Spacer()

			ui.ButtonBase().
				Label(locales.Cancel()).
				OnClick(func() {
					w.afkEditingMsg.Set(false)
					w.afkPopoverOpen.Set(false)
				}).
				Style(
					s.Padding(6, 12),
					s.Radius(6),
					s.Hover(s.Background(colorMutedPillBg)),
				).
				Children(func() {
					ui.Text(locales.Cancel()).Style(
						s.FontSize(13.5),
						s.FontWeight(s.Semibold),
						s.TextColor(colorMutedIcon),
					)
				})
		})
	})
}

type dockAudioControlConfig struct {
	muted                    *ui.Signal[bool]
	mutedLabel               string
	unmutedLabel             string
	iconNormal               *ui.SVG
	iconMuted                *ui.SVG
	arrowLabel               string
	arrowTooltip             string
	onToggleMuted            func()
	device                   deviceSelector
	deviceTitle, volumeTitle string
	volumeSig                *ui.Signal[float64]
}

func (w *Window) microphoneControl() dockAudioControlConfig {
	return dockAudioControlConfig{
		muted:         w.micMuted,
		mutedLabel:    locales.UnmuteMicrophone(),
		unmutedLabel:  locales.MuteMicrophone(),
		iconNormal:    iconMic,
		iconMuted:     iconMicOff,
		arrowLabel:    locales.ChooseMic(),
		arrowTooltip:  locales.InputOptions(),
		onToggleMuted: func() { w.setMicrophoneMuted(w.micMuted.Peek()) },
		device:        w.audio.inputDevice,
		deviceTitle:   locales.InputDevice(),
		volumeTitle:   locales.InputVolume(),
		volumeSig:     w.settings.inputDB,
	}
}

func renderVoiceIcon(muted *ui.Signal[bool], normal, off *ui.SVG) {
	sweep := ui.NewAnimated(100, quickMotion)
	turn := ui.NewAnimated(0, quickMotion)
	last := muted.Peek()
	ui.Watch(muted.Get, func(on, _ bool) {
		if last == on {
			return
		}
		last = on
		sweep.Jump(0)
		sweep.Set(100)
		turn.Play([]ui.Keyframe{
			{},
			{At: 90 * time.Millisecond, Value: 12, Ease: ui.EaseOut},
			{At: 200 * time.Millisecond, Value: -8, Ease: ui.EaseInOut},
			{At: 340 * time.Millisecond, Value: 0, Ease: ui.EaseOut},
		})
	})

	ui.Box().Style(
		s.Width(dockIconSize), s.Height(dockIconSize), s.FontSize(dockIconSize),
		s.TextColor(s.Palette.TextMuted), s.GroupHover(s.TextColor(s.Palette.Text)),
		s.When(muted, s.TextColor(colorMutedIcon), s.GroupHover(s.TextColor(colorMutedIcon))),
		controlMotion, s.GroupPressed(s.Scale(0.9)),
		ui.LivePose(ui.AnimatedPose{Rotate: turn}),
	).Children(func() {
		// The muted glyph is mirrored so the slash sweeps from bottom left to top right.
		wipe := func(slashed bool) s.Attr {
			return s.ClipInset(func() s.Inset {
				on, inset := muted.Get(), sweep.Get()
				if on == slashed {
					inset = 100 - inset
				}
				if on {
					return s.Inset{Left: inset, Percent: true}
				}
				return s.Inset{Right: inset, Percent: true}
			})
		}
		ui.Icon(normal).Style(wipe(false))
		ui.Icon(off).Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.ScaleX(-1), wipe(true))
	})
}

func (w *Window) renderDockAudioControl(cfg dockAudioControlConfig) {
	label := func() string {
		return ternaryString(cfg.muted.Get(), cfg.mutedLabel, cfg.unmutedLabel)
	}

	ui.Row().Style(
		s.Height(30),
		s.Radius(8),
		s.Align(s.Center),
		s.NoShrink(true),
		controlMotion,
		s.Hover(s.Background(colorRowHoverSoft)),
		s.When(cfg.muted, s.Background(colorMutedPillBg), s.Hover(s.Background(colorMutedPillBg))),
	).Children(func() {
		ui.ToggleBase(cfg.muted).Group().
			Label(label).
			Tooltip(label).
			OnChange(cfg.onToggleMuted).
			Style(
				s.Width(27),
				s.Height(30),
				s.Radius(8, 0, 0, 8),
				s.Align(s.Center),
				s.Justify(s.Center),
				controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
				s.When(cfg.muted, s.Hover(s.Background(colorMutedPillBg))),
			).
			Children(func() { renderVoiceIcon(cfg.muted, cfg.iconNormal, cfg.iconMuted) })

		ui.Box().Style(s.Width(1), s.Height(16), controlMotion, s.When(cfg.muted, s.Background(colorMutedIcon.Alpha(0.25))))

		arrow := ui.ButtonBase().
			Label(cfg.arrowLabel).
			Tooltip(cfg.arrowTooltip).
			OnClick(func() {
				if cfg.device.popoverOpen.Peek() {
					cfg.device.popoverOpen.Set(false)
					cfg.device.menuOpen.Set(false)
					return
				}
				w.closeQuickAudioPopovers()
				cfg.device.popoverOpen.Set(true)
				w.audio.refreshQuickAudioDevices()
			}).
			Style(
				s.Width(16),
				s.Height(30),
				s.Radius(0, 8, 8, 0),
				s.Align(s.Center),
				s.Justify(s.Center),
				controlMotion,
				s.Hover(s.Background(colorRowSelectFill)),
				s.When(cfg.muted, s.Hover(s.Background(colorMutedPillBg))),
				s.When(cfg.device.popoverOpen, s.Background(colorRowSelectFill)),
			).
			Children(func() {
				ui.Icon(iconChevronDown).Style(
					s.FontSize(11),
					controlMotion,
					s.Rotate(func() float32 {
						if cfg.device.popoverOpen.Get() {
							return 180
						}
						return 0
					}),
					s.TextColor(func() s.Color {
						if cfg.muted.Get() {
							return colorMutedIcon
						}
						return s.Palette.TextMuted
					}),
				)
			})

		ui.PopoverBase(arrow, cfg.device.popoverOpen, func(panel ui.Element) {
			w.renderQuickAudioPopover(panel, cfg)
		}, ui.Placement{Side: ui.SideTop, Align: s.Start, Offset: 8})
	})
}

func (w *Window) renderQuickAudioPopover(panel ui.Element, cfg dockAudioControlConfig) {
	panel.MaterialFunc(w.panelGlass).Style(
		panelMotion,
		s.Width(242),
		s.Padding(6),
		s.Radius(10),
		s.Background(colorUserDockBg),
		s.BorderWidth(1),
		s.BorderColor(colorUserDockBorder),
		s.Shadow(s.BoxShadow{Y: 10, Blur: 28, Color: s.RGBA(0, 0, 0, 0.34)}),
	)

	ui.Column().Style(s.Width(s.Fill), s.Gap(2), s.Align(s.Stretch)).Children(func() {
		trigger := ui.ButtonBase().
			Label(cfg.deviceTitle).
			OnClick(func() {
				cfg.device.menuOpen.Set(!cfg.device.menuOpen.Peek())
			}).
			Style(
				s.Width(s.Fill),
				s.Padding(9, 10),
				s.Radius(7),
				s.Align(s.Center),
				s.Gap(8),
				s.Hover(s.Background(colorElevatedHover)),
				s.When(cfg.device.menuOpen, s.Background(colorElevatedHover)),
			).
			Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
					ui.Text(cfg.deviceTitle).Style(
						s.FontSize(13.5),
						s.FontWeight(s.Medium),
					)
					ui.Text(cfg.device.activeName).Style(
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

		ui.PopoverBase(trigger, cfg.device.menuOpen, func(sub ui.Element) {
			w.renderQuickDeviceSubmenu(sub, cfg)
		}, ui.Placement{Side: ui.SideRight, Align: s.Start, Offset: 10})

		ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Margin(5, 4), s.Background(colorHairline))

		ui.Box().Style(s.Width(s.Fill), s.Padding(6, 10, 8, 10)).Children(func() { w.renderVolumeSlider(cfg.volumeTitle, cfg.volumeSig) })

		ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Margin(5, 4), s.Background(colorHairline))

		ui.ButtonBase().Group().
			Label(locales.VoiceSettings()).
			OnClick(func() {
				cfg.device.popoverOpen.Set(false)
				w.openSettings()
			}).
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
				ui.Icon(iconSettings).Style(s.TextColor(s.Palette.TextMuted), settingsGear)
				ui.Text(locales.VoiceSettings()).Style(s.FontSize(13.5), s.FontWeight(s.Medium))
			})
	})
}

func (w *Window) renderQuickDeviceSubmenu(panel ui.Element, cfg dockAudioControlConfig) {
	panel.MaterialFunc(w.panelGlass).Style(
		submenuMotion,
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
				items := deviceMenuItems(cfg.device.devices.Get(), cfg.device.selectedID.Get())
				for _, opt := range items {
					id := opt.id
					label := opt.label
					selected := func() bool { return cfg.device.selectedID.Get() == id }

					ui.RadioBase(cfg.device.selectedID, id).
						Label(label).
						OnChange(func() {
							cfg.device.menuOpen.Set(false)
							w.audio.applyAudioSettings()
						}).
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
