package desktop

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

func (w *Window) renderServerPage() {
	snap := w.snapshot.Peek()
	gen, connection := snap.SessionGen, snap.ConnectionID
	vars := pollConnection(w.mediaCtx, teamspeak.ConnectionInfoInterval, func(ctx context.Context) (ts.Properties, error) {
		return w.service.ServerVariables(ctx, gen, connection)
	})
	ui.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.When(func() bool { return w.live.current.Get() != nil }, s.MarginBottom(livePreviewHeight+livePreviewInset)),
	).Children(func() {
		ui.Box().Style(
			s.Width(s.Fill), s.NoShrink(true),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(colorHairline),
		).Children(func() {
			ui.Column().Style(
				s.Width(s.Fill), s.Padding(20, settingsInset, 0, settingsInset), s.Gap(14),
			).Children(func() {
				w.renderServerSummary(vars)
				tabs := ui.Tabs(w.serverTab, locales.AboutOverview(), locales.ServerEvents())
				tabs.Style(s.MarginLeft(-12), s.Gap(4))
				for i := range 2 {
					tabs.Choice(i).Style(s.Padding(8, 12, 10, 12), s.FontSize(13))
				}
			})
		})

		ui.TabPanels(w.serverTab, func() { w.renderServerInfo(vars) }, w.renderServerEvents).Style(s.Width(s.Fill))
	})
}

func (w *Window) renderServerInfo(vars *ui.Async[ts.Properties]) {
	openLink := serverLinkOpener()
	ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
		ui.Column().Style(
			s.Width(s.Fill), s.Padding(20, settingsInset, 32, settingsInset), s.Gap(18),
		).Children(func() {
			w.renderServerBanner(openLink)

			ui.Errored(func(err error, retry func()) {
				ui.Row().Style(
					s.Width(s.Fill), s.Align(s.Center), s.Padding(10, 14), s.Radius(10), s.Gap(12),
					s.Background(colorElevatedBg), s.BorderWidth(1), s.BorderColor(colorHairline),
				).Children(func() {
					ui.Text(errorText(err)).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.TextColor(s.Palette.TextMuted))
					ui.Button(locales.Retry()).OnClick(retry).Style(s.NoShrink(true), s.FontSize(12), s.Padding(4, 10))
				})
			}, func() {
				ui.Loading(serverStatsSkeleton, func() {
					renderServerLiveStats(vars)
				})
			})

			ui.DynamicOn(func() [2]string {
				srv := w.serverView.Get().Server
				host := strings.TrimSpace(srv.HostMessage)
				if srv.HostMessageMode != nil && *srv.HostMessageMode == ts.HostMessageNone {
					host = ""
				}
				return [2]string{strings.TrimSpace(srv.WelcomeMessage), host}
			}, func(msgs [2]string) {
				if msgs[0] != "" {
					renderServerNoticeCard(locales.ServerWelcome(), msgs[0], openLink)
				}
				if msgs[1] != "" && msgs[1] != msgs[0] {
					renderServerNoticeCard(locales.HostMessage(), msgs[1], openLink)
				}
			})

			w.renderServerDetails(vars, openLink)
		})
	})
}

func (w *Window) renderServerSummary(vars *ui.Async[ts.Properties]) {
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		ui.Box().Style(
			s.Width(48), s.Height(48), s.NoShrink(true), s.Radius(12),
			s.Background(colorElevatedBg), s.BorderWidth(1), s.BorderColor(colorHairline),
			s.Align(s.Center), s.Justify(s.Center),
		).Children(func() {
			ui.DynamicOn(func() ts.IconID { return w.serverView.Get().Server.IconID }, func(id ts.IconID) {
				w.renderIcon(id, iconDefaultServer, locales.Server(), 32)
			})
		})
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(5)).Children(func() {
			ui.Text(func() string { return w.snapshot.Get().ServerTitle() }).Selectable().Style(
				s.FontSize(20), s.FontWeight(s.Bold),
			)
			ui.Row().Style(s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
				counts := func(vars *ui.Async[ts.Properties]) {
					ui.Text(func() string {
						var p ts.Properties
						if vars != nil && vars.Err() == nil {
							p = vars.Get()
						}
						return w.serverUsers(p) + " · " + locales.ServerChannels(len(w.serverView.Get().Channels()))
					}).Style(s.FontSize(12.5), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
				}
				ui.Loading(func() { counts(nil) }, func() { counts(vars) })

				// Highlight encryption only when forced off; encrypted is the ordinary state.
				ui.DynamicOn(func() voiceEncryption {
					return voiceEncryptionPolicy(w.serverView.Get().Server.CodecEncryptionMode, nil)
				}, func(enc voiceEncryption) {
					if enc.label == "" || enc.enabled {
						return
					}
					ui.Row().Style(
						s.Align(s.Center), s.Gap(5), s.Padding(2, 8), s.Radius(999),
						s.Background(colorWarningSurface), s.TextColor(s.Palette.Warning),
					).Children(func() {
						ui.Icon(iconInfo).Style(s.FontSize(12))
						ui.Text(enc.label).Style(s.FontSize(11.5), s.FontWeight(s.Medium))
					})
				})
			})
		})
	})
}

var serverStatTileStyle = s.Of(
	s.Width(s.Fill), s.Height(60), s.Padding(10, 14), s.Radius(10),
	s.Background(colorElevatedBg), s.BorderWidth(1), s.BorderColor(colorHairline),
	s.Justify(s.Center), s.Gap(4),
)

func serverStatGrid(content func()) ui.Element {
	grid := ui.Box().Style(s.Width(s.Fill), s.Gap(10))
	size := grid.Size()
	return grid.Style(s.Dynamic(func() s.Attr {
		cols := 4
		if size.Get().Width < 4*136+3*10 {
			cols = 2
		}
		return s.Columns(s.Repeat(cols, s.Fr(1)))
	})).Children(content)
}

func serverStatsSkeleton() {
	serverStatGrid(func() {
		for _, w := range []float32{64, 54, 48, 42} {
			ui.Column().Style(serverStatTileStyle).Children(func() {
				skeleton(s.Width(44), s.Height(11))
				skeleton(s.Width(w), s.Height(15))
			})
		}
	}).Role(ui.RoleStatus).Label(locales.ServerInfo())
}

func renderServerLiveStats(vars *ui.Async[ts.Properties]) {
	hasStats := func() bool {
		p := vars.Get()
		return p["virtualserver_uptime"] != "" ||
			p["virtualserver_total_ping"] != "" ||
			p["virtualserver_total_packetloss_total"] != "" ||
			p["virtualserver_client_connections"] != ""
	}
	ui.Show(hasStats, func() {
		serverStatGrid(func() {
			serverStatTile(locales.ServerUptime(), func() string { return formatServerUptime(vars.Get()["virtualserver_uptime"]) })
			serverStatTile(locales.AvgPing(), func() string { return formatServerPing(vars.Get()["virtualserver_total_ping"]) })
			serverStatTile(locales.AvgLoss(), func() string { return formatServerLoss(vars.Get()["virtualserver_total_packetloss_total"]) })
			serverStatTile(locales.ServerConnections(), func() string { return formatServerCount(vars.Get()["virtualserver_client_connections"]) })
		})
	})
}

func serverStatTile(label string, value func() string) {
	ui.Column().Style(serverStatTileStyle).Children(func() {
		ui.Text(label).TooltipTruncated().Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
		ui.Text(value).TooltipTruncated().Style(
			s.FontSize(15), s.FontWeight(s.Semibold), s.FontFeatures("tnum"), s.SingleLine(true),
		)
	})
}

func renderServerNoticeCard(label, message string, openLink func(string)) {
	ui.Column().Label(label).Style(
		s.Width(s.Fill), s.Background(colorElevatedBg), s.Radius(12),
		s.BorderWidth(1), s.BorderColor(colorHairline),
		s.Padding(18, 22), s.Gap(10),
	).Children(func() {
		ui.Text(label).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
		ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
			renderServerWelcome(message, openLink)
		})
	})
}

func (w *Window) renderServerDetails(vars *ui.Async[ts.Properties], openLink func(string)) {
	address := func() string { return w.snapshot.Get().Address }
	uid := func() string { return w.snapshot.Get().ServerUID }
	version := func() string { return w.serverView.Get().Server.Raw["virtualserver_version"] }
	platform := func() string { return w.serverView.Get().Server.Raw["virtualserver_platform"] }
	created := func() string { return formatServerCreated(w.serverView.Get().Server.Raw["virtualserver_created"]) }
	encryption := func() string { return formatServerEncryption(w.serverView.Get().Server.CodecEncryptionMode) }
	reserved := func() string {
		if r := w.serverView.Get().Server.ReservedSlots; r != nil && *r > 0 {
			return strconv.Itoa(int(*r))
		}
		return ""
	}
	website := func() string { return chatURL(w.serverView.Get().Server.HostButtonURL) }
	websiteText := func() string {
		srv := w.serverView.Get().Server
		if tip := strings.TrimSpace(srv.HostButtonTooltip); tip != "" {
			return tip
		}
		return linkOrigin(website())
	}

	hasStatic := func() bool {
		return address() != "" || uid() != "" || version() != "" || platform() != "" ||
			created() != "" || encryption() != "" || reserved() != "" || website() != ""
	}

	ui.Show(hasStatic, func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
			ui.Divider().Style(s.MarginBottom(8))
			ui.Show(func() bool { return address() != "" }, func() {
				serverCopyRow(locales.ServerAddress(), address, true)
			})
			ui.Show(func() bool { return uid() != "" }, func() {
				serverCopyRow(locales.UniqueId(), uid, true)
			})
			ui.Show(func() bool { return version() != "" }, func() {
				serverCopyRow(locales.AboutVersion(), version, false)
			})
			ui.Show(func() bool { return platform() != "" }, func() {
				serverDetailRow(locales.AboutPlatform(), platform)
			})
			ui.Show(func() bool { return created() != "" }, func() {
				serverDetailRow(locales.ServerCreated(), created)
			})
			ui.Show(func() bool { return encryption() != "" }, func() {
				serverDetailRow(locales.ServerEncryption(), encryption)
			})
			ui.Show(func() bool { return reserved() != "" }, func() {
				serverDetailRow(locales.ReservedSlots(), reserved)
			})
			ui.Show(func() bool { return website() != "" }, func() {
				serverLinkRow(locales.ServerWebsite(), websiteText, website, openLink)
			})
			// Error feedback is already shown by the live stats boundary above.
			ui.Errored(func(error, func()) {}, func() {
				ui.Loading(func() {}, func() {
					secLevel := func() string { return formatServerCount(vars.Get()["virtualserver_needed_identity_security_level"]) }
					hasSecLevel := func() bool { return vars.Get()["virtualserver_needed_identity_security_level"] != "" }
					hasPassword := func() bool { return vars.Get()["virtualserver_flag_password"] == "1" }
					ui.Show(hasSecLevel, func() {
						serverDetailRow(locales.RequiredSecurityLevel(), secLevel)
					})
					ui.Show(hasPassword, func() {
						serverDetailRow(locales.PasswordProtected(), locales.Enabled)
					})
				})
			})
		})
	})
}

var serverRowStyle = s.Of(
	s.Width(s.Fill), s.MinHeight(38), s.Padding(8, 12), s.Align(s.Center), s.Gap(12),
)

func serverCopyRow(label string, value func() string, mono bool) {
	ui.Row().Style(serverRowStyle).Children(func() {
		ui.Text(label).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		ui.Spacer()
		text := ui.Text(value).Selectable().TooltipTruncated().Style(
			s.MinWidth(0), s.SingleLine(true), s.FontSize(13), s.FontFeatures("tnum"),
		)
		if mono {
			text.Style(s.FontSize(12.5), s.Font("monospace"))
		}
		ui.ButtonBase().
			Label(locales.Copy()+" "+label).
			OnClick(func() {
				if v := value(); v != "" {
					c := ui.Current()
					c.WriteClipboard(v)
					c.AddToast(ui.Toast{Title: locales.Copied()})
				}
			}).
			Style(
				s.Width(26), s.Height(26), s.Radius(6), s.NoShrink(true),
				s.Align(s.Center), s.Justify(s.Center), controlMotion,
				s.TextColor(s.Palette.TextMuted),
				s.Hover(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
				s.Focused(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
				s.Pressed(s.Background(colorRowSelectFill), s.TextColor(s.Palette.Text)),
			).
			Children(func() {
				ui.Icon(iconCopy).Style(s.FontSize(13.5))
			})
	})
}

func serverLinkRow(label string, text, url func() string, openLink func(string)) {
	ui.ButtonBase().Group().
		Label(label).
		Tooltip(func() string { return linkOrigin(url()) }).
		OnClick(func() { openLink(url()) }).
		Style(
			serverRowStyle, s.Radius(8), controlMotion,
			s.Hover(s.Background(colorRowHoverSoft)),
			s.Focused(s.Background(colorRowSelectFill)),
			s.Pressed(s.Background(colorRowSelectFill)),
		).
		Children(func() {
			ui.Text(label).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
			ui.Spacer()
			ui.Text(text).TooltipTruncated().Style(
				s.MinWidth(0), s.SingleLine(true), s.FontSize(13), s.TextColor(s.Palette.Accent),
			)
			ui.Icon(iconArrowRight).Style(
				s.FontSize(13.5), s.NoShrink(true),
				s.TextColor(s.Palette.TextMuted),
				s.GroupHover(s.TextColor(s.Palette.Accent)),
			)
		})
}

func serverDetailRow(label string, value func() string) {
	ui.Row().Style(serverRowStyle).Children(func() {
		ui.Text(label).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
		ui.Spacer()
		ui.Text(value).Selectable().TooltipTruncated().Style(
			s.MinWidth(0), s.SingleLine(true), s.FontSize(13), s.FontFeatures("tnum"),
		)
	})
}

func formatServerUptime(raw string) string {
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sec < 0 {
		return "—"
	}
	days := sec / 86400
	hours := (sec % 86400) / 3600
	mins := (sec % 3600) / 60
	secs := sec % 60
	switch {
	case days > 0:
		return locales.UptimeDays(int(days), int(hours))
	case hours > 0:
		return locales.UptimeHours(int(hours), int(mins))
	case mins > 0:
		return locales.UptimeMinutes(int(mins), int(secs))
	default:
		return locales.UptimeSeconds(int(secs))
	}
}

func formatServerPing(raw string) string {
	ms, err := strconv.ParseFloat(raw, 64)
	if err != nil || ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 1) {
		return "—"
	}
	return fmt.Sprintf("%.1f ms", ms)
}

func formatServerLoss(raw string) string {
	ratio, err := strconv.ParseFloat(raw, 64)
	if err != nil || ratio < 0 || ratio > 1 || math.IsNaN(ratio) {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", ratio*100)
}

func formatServerCount(raw string) string {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return "—"
	}
	return strconv.FormatInt(n, 10)
}

func formatServerCreated(raw string) string {
	tsSec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || tsSec <= 0 {
		return ""
	}
	return time.Unix(tsSec, 0).Local().Format("2006-01-02 15:04")
}

func formatServerEncryption(mode *ts.CodecEncryptionMode) string {
	if mode == nil {
		return ""
	}
	switch *mode {
	case ts.CodecEncryptionModeForcedOn:
		return locales.ServerEncryptionOn()
	case ts.CodecEncryptionModeForcedOff:
		return locales.ServerEncryptionOff()
	case ts.CodecEncryptionModePerChannel:
		return locales.ServerEncryptionPerChannel()
	default:
		return ""
	}
}

func (w *Window) serverUsers(p ts.Properties) string {
	view := w.serverView.Get()
	total, err := strconv.Atoi(p["virtualserver_clientsonline"])
	query, queryErr := strconv.Atoi(p["virtualserver_queryclientsonline"])
	count := total - query
	if err != nil || queryErr != nil || total < query || query < 0 {
		count = 0
		for _, c := range view.Clients() {
			if c.Type == ts.ClientTypeVoice {
				count++
			}
		}
	}
	online := strconv.Itoa(count)
	if limit := view.Server.MaxClients; limit != nil {
		online += " / " + strconv.Itoa(int(*limit))
	}
	return locales.ServerUsers(online)
}

func (w *Window) renderServerEvents() {
	history := ui.NewMemoFunc(func() []teamspeak.ChatMessage { return w.snapshot.Get().Messages }, sameHistory[teamspeak.ChatMessage])
	events := ui.NewMemoFunc(func() []teamspeak.ChatMessage {
		var out []teamspeak.ChatMessage
		for _, msg := range history.Get() {
			if msg.Target == ts.TextMessageTargetServer && !msg.Poke {
				out = append(out, msg)
			}
		}
		return out
	}, slices.Equal[[]teamspeak.ChatMessage])
	ui.Show(func() bool { return len(events.Get()) > 0 }, func() {
		ui.Box().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
			list := ui.List(events, func(msg teamspeak.ChatMessage) uint64 { return msg.ID }, func(msg teamspeak.ChatMessage, _ ui.ListRow) {
				ui.Row().Style(
					s.Width(s.Fill), s.Padding(10, 12), s.Gap(16), s.Align(s.Start), s.Radius(8),
					s.Hover(s.Background(colorRowHoverSoft)),
				).Children(func() {
					ui.Text(metricTime(msg.SentAt)).Style(
						s.Width(64), s.NoShrink(true), s.PaddingTop(3),
						s.FontSize(11.5), s.Font("monospace"), s.FontFeatures("tnum"),
						s.TextColor(s.Palette.TextMuted), s.SingleLine(true),
					)
					if msg.SenderName != "" {
						ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
							ui.Text(msg.SenderName).Style(
								s.FontSize(13), s.FontWeight(s.Semibold),
								s.When(func() bool { return msg.SenderID == w.snapshot.Get().SelfID }, s.TextColor(s.Palette.Accent)),
							)
							ui.Text(msg.Body).Selectable().Style(s.Width(s.Fill), s.FontSize(13), s.LineHeight(1.5))
						})
					} else {
						ui.Text(msg.Body).Selectable().Style(s.Grow(1), s.MinWidth(0), s.FontSize(13), s.LineHeight(1.5))
					}
				})
			}).FollowEnd().FollowAnimation(ui.Smooth).Style(
				s.Width(s.Fill), s.Height(s.Fill), s.Padding(16, settingsInset, 24, settingsInset), s.Gap(2),
			)

			w.renderJumpToLatest(list.AtEnd, list.ScrollToEnd)
		})
	}, func() {
		ui.Column().Style(
			s.Grow(1), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center),
			s.Padding(32), s.Gap(10),
		).Children(func() {
			ui.Icon(iconActivity).Style(s.FontSize(22), s.TextColor(s.Palette.TextMuted.Alpha(0.6)))
			ui.Text(locales.NoServerEvents()).Style(s.FontSize(13.5), s.TextColor(s.Palette.TextMuted))
		})
	})
}
