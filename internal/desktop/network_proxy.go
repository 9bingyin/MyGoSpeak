package desktop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/netproxy"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

func proxyModeLabel(mode string) string {
	switch mode {
	case storage.ProxyModeManual:
		return locales.NetworkProxyModeManual()
	case storage.ProxyModeOff:
		return locales.NetworkProxyModeOff()
	default:
		return locales.NetworkProxyModeSystem()
	}
}

func proxySchemeLabel(scheme string) string {
	switch scheme {
	case storage.ProxySchemeHTTPS:
		return "HTTPS"
	case storage.ProxySchemeSOCKS5:
		return "SOCKS5"
	default:
		return "HTTP"
	}
}

func formatSystemProxySummary(summary netproxy.SystemSummary) string {
	if summary.Direct || summary.Host == "" {
		return locales.NetworkProxyNoneDetected()
	}
	scheme := strings.ToUpper(strings.TrimSpace(summary.Scheme))
	if scheme == "SOCKS5H" {
		scheme = "SOCKS5"
	}
	endpoint := summary.Host
	if scheme != "" {
		endpoint = scheme + " · " + summary.Host
	}
	switch summary.Source {
	case netproxy.SourceEnv:
		return locales.NetworkProxySummaryWithSource(endpoint, locales.NetworkProxySourceEnv())
	case netproxy.SourceSystem:
		return locales.NetworkProxySummaryWithSource(endpoint, locales.NetworkProxySourceSystem())
	default:
		return endpoint
	}
}

func formatProxyLatency(d time.Duration) string {
	ms := math.Max(float64(d)/float64(time.Millisecond), 1)
	if ms < 100 {
		return fmt.Sprintf("%.1f ms", ms)
	}
	return fmt.Sprintf("%.0f ms", ms)
}

type proxyForm struct {
	mode, scheme, host, port, username, password, bypass string
	clearPassword                                        bool
}

func (f proxyForm) config(base storage.ProxyConfig) storage.ProxyConfig {
	base.Mode = f.mode
	if f.mode == storage.ProxyModeManual {
		base.Scheme, base.Host, base.Username = f.scheme, f.host, f.username
		base.Port, _ = strconv.Atoi(strings.TrimSpace(f.port))
		base.Bypass = storage.ParseBypassList(f.bypass)
	}
	return base.Normalized()
}

func (w *Window) proxyPassword(cfg *storage.ProxyConfig, f proxyForm, save bool) (string, error) {
	if cfg.Mode != storage.ProxyModeManual {
		return "", nil
	}
	switch {
	case f.password != "":
		if save {
			if w.secrets == nil {
				return "", errors.ErrUnsupported
			}
			if err := w.secrets.Set(storage.ProxyCredentialID, []byte(f.password)); err != nil {
				return "", err
			}
			cfg.CredentialID = storage.ProxyCredentialID
		}
		return f.password, nil
	case cfg.CredentialID != storage.ProxyCredentialID:
		return "", nil
	case w.secrets == nil:
		return "", errors.ErrUnsupported
	case f.clearPassword:
		if save {
			if err := w.secrets.Delete(storage.ProxyCredentialID); err != nil && !errors.Is(err, mygo.ErrSecretNotFound) {
				return "", err
			}
			cfg.CredentialID = ""
		}
		return "", nil
	default:
		data, err := w.secrets.Get(storage.ProxyCredentialID)
		return string(data), err
	}
}

func (w *Window) applyProxyConfig(cfg storage.ProxyConfig, password string) {
	w.proxyRevision++
	netproxy.Default().Apply(cfg, password)
	w.proxyConfig.Set(cfg)
}

func (w *Window) restoreProxyConfig(cfg storage.ProxyConfig) {
	netproxy.Default().Apply(cfg, "")
	if cfg.Mode != storage.ProxyModeManual || cfg.CredentialID != storage.ProxyCredentialID {
		return
	}
	version := w.proxyRevision
	go func() {
		pw, err := w.proxyPassword(&cfg, proxyForm{}, false)
		w.dispatch(func() {
			if version != w.proxyRevision {
				return
			}
			if err != nil {
				w.notifyError(locales.NetworkProxyErrCredential(), err)
				return
			}
			netproxy.Default().Apply(cfg, pw)
		})
	}()
}

type proxyStatus struct {
	text            string
	failed, applied bool
}

func proxyTestStatus(res netproxy.TestResult) proxyStatus {
	if res.OK {
		return proxyStatus{text: locales.NetworkProxyConnected(formatProxyLatency(res.Latency))}
	}
	msg := locales.NetworkProxyErrUnreachable
	switch res.ErrKind {
	case netproxy.TestErrInvalidConfig:
		msg = locales.NetworkProxyErrInvalid
	case netproxy.TestErrProxyAuth:
		msg = locales.NetworkProxyErrAuth
	case netproxy.TestErrProxyConnect:
		msg = locales.NetworkProxyErrConnect
	case netproxy.TestErrTimeout:
		msg = locales.NetworkProxyErrTimeout
	case netproxy.TestErrTLS:
		msg = locales.NetworkProxyErrTLS
	}
	return proxyStatus{text: msg(), failed: true}
}

func (w *Window) renderNetworkProxySection() {
	mode, scheme := ui.NewSignal(""), ui.NewSignal("")
	host, port := ui.NewSignal(""), ui.NewSignal("")
	username, password := ui.NewSignal(""), ui.NewSignal("")
	clearSavedPassword := ui.NewSignal(false)
	bypass := ui.NewSignal("")
	hasSavedPassword := ui.NewMemo(func() bool { return w.proxyConfig.Get().CredentialID != "" })
	testing := ui.NewSignal(false)
	status := ui.NewSignal(proxyStatus{})
	busy := func() bool { return w.proxyApplying.Get() || testing.Get() }
	form := ui.NewMemo(func() proxyForm {
		return proxyForm{
			mode: mode.Get(), scheme: scheme.Get(), host: host.Get(), port: port.Get(),
			username: username.Get(), password: password.Get(), clearPassword: clearSavedPassword.Get(), bypass: bypass.Get(),
		}
	})
	ui.WatchFunc(w.proxyConfig.Get, func(cfg, _ storage.ProxyConfig) {
		mode.Set(cfg.Mode)
		scheme.Set(cfg.Scheme)
		host.Set(cfg.Host)
		if cfg.Port > 0 {
			port.Set(strconv.Itoa(cfg.Port))
		} else {
			port.Set("")
		}
		username.Set(cfg.Username)
		bypass.Set(storage.FormatBypassList(cfg.Bypass))
	}, storage.ProxyConfig.Equal)

	hasNetStatus := mygo.App.IsReady()
	initialNet := mygo.NetworkStatus{Online: true}
	if hasNetStatus {
		initialNet = mygo.Network.Status()
	}
	netStatus := ui.NewSignal(initialNet)
	if hasNetStatus {
		off := mygo.Network.OnChanged(func(st mygo.NetworkStatus) {
			netStatus.Set(st)
		})
		ui.OnCleanup(off)
	}

	refreshVersion := ui.NewSignal(0)
	refreshSystem := func() { refreshVersion.Set(refreshVersion.Peek() + 1) }
	inspect := w.inspectSystemProxy
	if inspect == nil {
		inspect = netproxy.Default().InspectSystem
	}
	systemSummary := ui.NewAsync(refreshVersion.Get, func(context.Context, int) (netproxy.SystemSummary, error) {
		return inspect(netproxy.DefaultTestTarget), nil
	})

	hasChanges := func() bool {
		f, base := form.Get(), w.proxyConfig.Get()
		return f.mode == storage.ProxyModeManual && (f.password != "" || f.clearPassword) || !f.config(base).Equal(base)
	}
	var cancelTest context.CancelFunc
	alive := true
	ui.OnCleanup(func() {
		alive = false
		if cancelTest != nil {
			cancelTest()
		}
	})
	ui.Watch(form.Get, func(f, _ proxyForm) {
		if f.password != "" && f.clearPassword {
			clearSavedPassword.Set(false)
		}
		if cancelTest != nil {
			cancelTest()
			cancelTest = nil
			testing.Set(false)
		}
		if !status.Peek().applied || ui.Untrack(hasChanges) {
			status.Set(proxyStatus{})
		}
	})

	submit := func(save bool) {
		if busy() || save && !hasChanges() {
			return
		}
		f := form.Peek()
		cfg := f.config(w.proxyConfig.Peek())
		if cfg.Validate() != nil || cfg.Mode == storage.ProxyModeManual && strings.ContainsAny(f.password, "\r\n") {
			status.Set(proxyStatus{text: locales.NetworkProxyErrInvalid(), failed: true})
			return
		}
		status.Set(proxyStatus{})
		ctx, cancel := context.WithCancel(w.ctx)
		if save {
			w.proxyApplying.Set(true)
		} else {
			cancelTest = cancel
			testing.Set(true)
		}
		test := w.testProxyConn
		if test == nil {
			test = netproxy.TestConnection
		}
		go func() {
			pw, err := w.proxyPassword(&cfg, f, save)
			var res netproxy.TestResult
			if !save && err == nil && ctx.Err() == nil {
				testCtx, stop := context.WithTimeout(ctx, 12*time.Second)
				res = test(testCtx, cfg, pw, netproxy.DefaultTestTarget)
				stop()
			}
			w.dispatch(func() {
				defer cancel()
				if ctx.Err() != nil {
					return
				}
				if save {
					w.proxyApplying.Set(false)
				} else {
					testing.Set(false)
					cancelTest = nil
				}
				if err != nil {
					w.notifyError(locales.NetworkProxyErrCredential(), err)
					return
				}
				if !save {
					status.Set(proxyTestStatus(res))
					return
				}
				w.applyProxyConfig(cfg, pw)
				if alive {
					password.Set("")
					clearSavedPassword.Set(false)
					status.Set(proxyStatus{text: locales.NetworkProxyApplied(), applied: true})
				}
			})
		}()
	}
	apply := func() { submit(true) }
	runTest := func() { submit(false) }
	statusText := func() string {
		if testing.Get() {
			return locales.NetworkProxyTesting()
		}
		return status.Get().text
	}

	settingsCard(locales.NetworkProxyGroup(), func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
			ui.Text(locales.NetworkProxyMode()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(13.5), s.FontWeight(s.Medium))
			if hasNetStatus {
				ui.Show(func() bool {
					st := netStatus.Get()
					return !st.Online || st.Metered
				}, func() {
					ui.Badge(func() string {
						if !netStatus.Get().Online {
							return locales.Offline()
						}
						return locales.NetworkMetered()
					}).Style(
						s.NoShrink(true),
						s.Dynamic(func() s.Attr {
							if !netStatus.Get().Online {
								return s.Of(s.Background(colorDangerSurface), s.TextColor(s.Palette.Danger))
							}
							return s.Of(s.Background(colorWarningSurface), s.TextColor(s.Palette.Warning))
						}),
					)
				})
			}
			ui.SelectNamed(mode, []string{storage.ProxyModeSystem, storage.ProxyModeManual, storage.ProxyModeOff}, proxyModeLabel).Disabled(w.proxyApplying).
				Label(locales.NetworkProxyMode()).
				OnChange(func() {
					if mode.Peek() == storage.ProxyModeManual && strings.TrimSpace(bypass.Peek()) == "" && len(w.proxyConfig.Peek().Bypass) == 0 {
						bypass.Set(storage.FormatBypassList(storage.DefaultProxyBypass()))
					}
				}).
				Style(s.Width(196))
		})

		ui.Show(func() bool { return mode.Get() == storage.ProxyModeSystem }, func() {
			ui.Divider()
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
					ui.Text(locales.NetworkProxyDetected()).Style(s.FontSize(13.5), s.FontWeight(s.Medium))
					ui.Text(func() string {
						return formatSystemProxySummary(systemSummary.Get())
					}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				})
				ui.Show(func() bool { return ui.IsPending(func() { systemSummary.Get() }) }, func() {
					ui.Box().Style(s.Width(30), s.Height(30), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
						ui.Spinner().Style(s.Width(14), s.Height(14))
					})
				}, func() {
					settingsIconButton(locales.NetworkProxyRefresh(), iconRefresh, refreshSystem)
				})
			})
		})

		ui.Show(func() bool { return mode.Get() == storage.ProxyModeManual }, func() {
			ui.Divider()
			ui.Column().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
					ui.Text(locales.NetworkProxyScheme()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(13.5), s.FontWeight(s.Medium))
					ui.SelectNamed(scheme, []string{storage.ProxySchemeHTTP, storage.ProxySchemeHTTPS, storage.ProxySchemeSOCKS5}, proxySchemeLabel).Disabled(w.proxyApplying).
						Label(locales.NetworkProxyScheme()).
						Style(s.Width(196))
				})

				ui.Box().Style(s.Width(s.Fill), s.Columns(s.Tracks(s.Fr(2), s.Fr(1))), s.Gap(12)).Children(func() {
					ui.Field(locales.NetworkProxyHost(), func() {
						ui.TextInput(host).Placeholder("127.0.0.1").OnSubmit(apply).Disabled(w.proxyApplying).Label(locales.NetworkProxyHost()).Style(s.Width(s.Fill))
					})
					ui.Field(locales.NetworkProxyPort(), func() {
						ui.TextInput(port).
							Placeholder(func() string {
								if scheme.Get() == storage.ProxySchemeSOCKS5 {
									return "1080"
								}
								return "7890"
							}).
							OnSubmit(apply).Disabled(w.proxyApplying).
							Label(locales.NetworkProxyPort()).
							Style(s.Width(s.Fill))
					})
				})

				ui.Box().Style(s.Width(s.Fill), s.Columns(s.Repeat(2, s.Fr(1))), s.Gap(12)).Children(func() {
					ui.Field(locales.NetworkProxyUsername(), func() {
						ui.TextInput(username).Placeholder(locales.Optional()).OnSubmit(apply).Disabled(w.proxyApplying).Label(locales.NetworkProxyUsername()).Style(s.Width(s.Fill))
					})
					ui.Field(locales.NetworkProxyPassword(), func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.TextInput(password).
								Password(true).
								Placeholder(func() string {
									if hasSavedPassword.Get() && !clearSavedPassword.Get() {
										return locales.NetworkProxyPasswordSaved()
									}
									return locales.Optional()
								}).
								OnSubmit(apply).Disabled(w.proxyApplying).
								Label(locales.NetworkProxyPassword()).
								Style(s.Grow(1), s.MinWidth(0))
							ui.Show(func() bool {
								return hasSavedPassword.Get() && !clearSavedPassword.Get() && password.Get() == ""
							}, func() {
								settingsIconButton(locales.NetworkProxyClearPassword(), iconClose, func() { clearSavedPassword.Set(true) }).Disabled(w.proxyApplying)
							})
						})
					})
				})

				ui.Field(locales.NetworkProxyBypass(), func() {
					ui.TextInput(bypass).
						Placeholder("localhost, 127.0.0.1, ::1").
						OnSubmit(apply).Disabled(w.proxyApplying).
						Label(locales.NetworkProxyBypass()).
						Style(s.Width(s.Fill))
				})
			})
		})

		ui.Divider()

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
			ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Show(testing, func() {
					ui.Spinner().Style(s.Width(13), s.Height(13))
				})
				ui.Text(statusText).Style(
					s.Grow(1),
					s.MinWidth(0),
					s.FontSize(12.5),
					s.Dynamic(func() s.Attr {
						if status.Get().failed {
							return s.TextColor(s.Palette.Danger)
						}
						if status.Get().text != "" {
							return s.TextColor(colorOnlineGreen)
						}
						return s.TextColor(s.Palette.TextMuted)
					}),
				)
			})

			ui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
				ui.Button(locales.NetworkProxyTest()).
					Disabled(busy).
					OnClick(runTest)
				ui.PrimaryButton(locales.NetworkProxyApply()).
					Disabled(func() bool { return busy() || !hasChanges() }).
					OnClick(apply)
			})
		})
	})
}
