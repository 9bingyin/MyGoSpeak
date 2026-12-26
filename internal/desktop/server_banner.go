package desktop

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/netproxy"
	"mygospeak/locales"
)

func linkOrigin(link string) string {
	u, err := url.Parse(link)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func serverLinkOpener() func(string) {
	open := ui.NewSignal(false)
	var target string
	ui.AlertDialog(open, locales.OpenExternalLinkPrompt(), func() string { return linkOrigin(target) },
		ui.AlertButton{Label: locales.OpenExternalLink(), OnClick: func() { ui.Current().OpenURL(target) }},
		ui.AlertButton{Label: locales.Cancel()},
	)
	return func(raw string) {
		link := chatURL(raw)
		if link == "" {
			return
		}
		u, _ := url.Parse(link)
		if u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") {
			host := strings.ToLower(u.Hostname())
			for _, domain := range []string{"teamspeak.com", "myteamspeak.com", "tmspk.gg", "tmspk.net"} {
				if host == domain || strings.HasSuffix(host, "."+domain) {
					ui.Current().OpenURL(link)
					return
				}
			}
		}
		target = link
		open.Set(true)
	}
}

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func publicBannerIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedAddressSpace.Contains(ip) && ip.Zone() == ""
}

func serverBannerURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return ""
	}
	if addr, err := netip.ParseAddr(host); err == nil && !publicBannerIP(addr) {
		return ""
	}
	return u.String()
}

var errBannerProxy = errors.New("proxy resolves banner host")

func downloadBanner(ctx context.Context, image string, allowProxy bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, image, nil)
	if err != nil {
		return nil, err
	}
	router := netproxy.Default()
	proxy, err := router.Proxy(req)
	if err != nil {
		return nil, err
	}
	if proxy != nil && !allowProxy {
		// Only the proxy sees the resolved destination. Ask before loading via proxy.
		return nil, errBannerProxy
	}
	tr := router.Transport().Clone()
	defer tr.CloseIdleConnections()
	tr.Proxy = http.ProxyURL(proxy)
	if proxy == nil {
		// Check the resolved address of each attempted connection, not a separate DNS lookup.
		dialer := net.Dialer{Control: func(_, addr string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(addr)
			if err != nil {
				return err
			}
			if !publicBannerIP(ap.Addr()) {
				return errors.New("non-public banner address")
			}
			return nil
		}}
		tr.DialContext = dialer.DialContext
	}
	client := http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, myteamspeak.MaxImageBytes+1))
}

type serverBanner struct {
	image, link string
	channel     ts.ChannelID
	fit         ui.Fit
	interval    time.Duration
}

func (w *Window) serverBanner() serverBanner {
	srv := w.serverView.Get().Server
	b := serverBanner{fit: ui.NaturalSize}
	if srv.BannerMode != nil {
		switch *srv.BannerMode {
		case ts.BannerModeAdjustIgnoreAspect:
			b.fit = ui.FillBox
		case ts.BannerModeAdjustKeepAspect:
			b.fit = ui.Contain
		}
	}
	if srv.BannerInterval != nil && *srv.BannerInterval > 0 {
		b.interval = max(time.Minute, *srv.BannerInterval)
	}
	link := strings.TrimSpace(srv.BannerURL)
	if link != "" && !strings.Contains(link, "://") {
		link = "https://" + link
	}
	b.link = chatURL(link)
	raw := strings.TrimSpace(srv.BannerImageURL)
	if scheme, rest, ok := strings.Cut(raw, "://"); ok && strings.EqualFold(scheme, "ts3image") {
		rest, _, _ = strings.Cut(rest, "#")
		name, query, _ := strings.Cut(rest, "?")
		params, err := url.ParseQuery(query)
		if err != nil {
			return serverBanner{}
		}
		if filename := params.Get("filename"); filename != "" {
			name = url.PathEscape(filename)
		}
		id, err := strconv.ParseUint(params.Get("channel"), 10, 64)
		if err != nil {
			return serverBanner{}
		}
		b.channel = ts.ChannelID(id)
		b.image = channelImagePath(name, params, b.channel)
	} else {
		b.image = serverBannerURL(raw)
	}
	return b
}

func (w *Window) renderServerBanner(openLink func(string)) {
	ui.DynamicOn(w.serverBanner, func(b serverBanner) {
		if b.image == "" {
			return
		}
		snap := w.snapshot.Peek()
		gen, connection := snap.SessionGen, snap.ConnectionID
		allowProxy := ui.NewSignal(false)
		remote := ui.NewAsync(allowProxy.Get, func(ctx context.Context, proxy bool) (*ui.Bitmap, error) {
			var data []byte
			var err error
			if b.channel != 0 {
				data, err = w.service.DownloadServerBanner(ctx, gen, connection, b.channel, b.image)
			} else {
				data, err = downloadBanner(ctx, b.image, proxy)
			}
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			bitmap, _, _, err := decodeThumbnail(data, 1600)
			return bitmap, err
		})
		refreshVisible(w.mediaCtx, remote, b.interval)
		ui.Errored(func(err error, retry func()) {
			if errors.Is(err, errBannerProxy) {
				ui.Button(locales.LoadProxyBanner(linkOrigin(b.image))).OnClick(func() { allowProxy.Set(true) })
			} else {
				ui.Button(locales.RetryBanner()).OnClick(retry)
			}
		}, func() {
			ui.Show(func() bool { return remote.Get() != nil }, func() {
				ui.Box().Style(s.Width(s.Fill), s.Height(140), s.Radius(12), s.Overflow(s.Clip), s.Background(colorElevatedBg)).Children(func() {
					ui.Image(func() ui.ImageSource { return remote.Get() }).Fit(b.fit).Style(s.Width(s.Fill), s.Height(s.Fill))
					if b.link != "" {
						ui.Button("").Label(locales.ServerWebsite()).Tooltip(linkOrigin(b.link)).OnClick(func() { openLink(b.link) }).Style(
							s.Position(s.Absolute), s.Right(10), s.Bottom(10), s.Padding(7), s.Radius(8),
						).Children(func() { ui.Icon(iconArrowRight).Style(s.FontSize(15)) })
					}
				})
			})
		})
	})
}
