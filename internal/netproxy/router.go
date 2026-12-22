package netproxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	mygonetproxy "github.com/egoist/mygo/netproxy"

	"mygospeak/internal/storage"
)

const DefaultTestTarget = "https://clientapi.myteamspeak.com/"

type Source uint8

const (
	SourceNone Source = iota
	SourceEnv
	SourceSystem
)

type SystemSummary struct {
	Source Source
	Scheme string
	Host   string
	Direct bool
}

type TestErrKind uint8

const (
	TestErrNone TestErrKind = iota
	TestErrInvalidConfig
	TestErrProxyAuth
	TestErrProxyConnect
	TestErrTimeout
	TestErrTLS
	TestErrUnreachable
)

type TestResult struct {
	OK      bool
	Latency time.Duration
	ErrKind TestErrKind
	Err     error
}

type state struct {
	mode   string
	manual *url.URL
	err    error
	bypass []bypassRule
}

type bypassRule struct {
	all    bool
	prefix netip.Prefix
	hasIP  bool
	ip     netip.Addr
	suffix string
	exact  string
	port   string
}

type Router struct {
	cur       atomic.Pointer[state]
	transport *http.Transport
}

var defaultRouter = NewRouter()

func Default() *Router { return defaultRouter }

func NewRouter() *Router {
	r := &Router{transport: mygonetproxy.Transport().Clone()}
	r.transport.Proxy = r.Proxy
	r.cur.Store(&state{mode: storage.ProxyModeSystem})
	return r
}

func (r *Router) Apply(cfg storage.ProxyConfig, password string) {
	r.cur.Store(buildState(cfg, password))
	r.transport.CloseIdleConnections()
}

func (r *Router) Transport() *http.Transport { return r.transport }

func (r *Router) Proxy(req *http.Request) (*url.URL, error) {
	return r.cur.Load().proxyFor(req)
}

func (r *Router) InspectSystem(targetURL string) SystemSummary {
	if strings.TrimSpace(targetURL) == "" {
		targetURL = DefaultTestTarget
	}
	u, err := url.Parse(targetURL)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		u, _ = url.Parse(DefaultTestTarget)
	}
	p, err := mygonetproxy.Proxy(&http.Request{URL: u})
	if err != nil {
		return SystemSummary{Direct: true}
	}
	return systemSummary(p)
}

func systemSummary(p *url.URL) SystemSummary {
	if p == nil {
		return SystemSummary{Direct: true}
	}
	source := SourceSystem
	for _, key := range proxyEnvNames {
		if os.Getenv(key) != "" {
			source = SourceEnv
			break
		}
	}
	return SystemSummary{Source: source, Scheme: p.Scheme, Host: p.Host}
}

func TestConnection(ctx context.Context, cfg storage.ProxyConfig, password, targetURL string) TestResult {
	st := buildState(cfg, password)
	if st.err != nil {
		return TestResult{ErrKind: TestErrInvalidConfig, Err: st.err}
	}
	if strings.TrimSpace(targetURL) == "" {
		targetURL = DefaultTestTarget
	}
	tr := mygonetproxy.Transport().Clone()
	tr.DisableKeepAlives = true
	tr.Proxy = st.proxyFor
	tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
		if resp.StatusCode == http.StatusProxyAuthRequired {
			return errProxyAuth
		}
		return nil
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return TestResult{ErrKind: TestErrInvalidConfig, Err: err}
	}
	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start)
	if err != nil {
		return TestResult{Latency: latency, ErrKind: classifyTestError(err), Err: err}
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusProxyAuthRequired {
		return TestResult{Latency: latency, ErrKind: TestErrProxyAuth}
	}
	return TestResult{OK: true, Latency: latency}
}

func buildState(cfg storage.ProxyConfig, password string) *state {
	cfg = cfg.Normalized()
	st := &state{mode: cfg.Mode, err: cfg.Validate()}
	if cfg.Mode != storage.ProxyModeManual || st.err != nil {
		return st
	}
	host := strings.Trim(cfg.Host, "[]")
	u := &url.URL{
		Scheme: cfg.Scheme,
		Host:   net.JoinHostPort(host, strconv.Itoa(cfg.Port)),
	}
	if password != "" {
		u.User = url.UserPassword(cfg.Username, password)
	} else if cfg.Username != "" {
		u.User = url.User(cfg.Username)
	}
	st.manual = u
	st.bypass = compileBypass(cfg.Bypass)
	return st
}

func (st *state) proxyFor(req *http.Request) (*url.URL, error) {
	switch st.mode {
	case storage.ProxyModeOff:
		return nil, nil
	case storage.ProxyModeManual:
		if st.err != nil || isLoopback(req.URL.Hostname()) || matchesBypass(st.bypass, req.URL) {
			return nil, st.err
		}
		u := *st.manual
		return &u, nil
	default:
		return mygonetproxy.Proxy(req)
	}
}

var proxyEnvNames = [...]string{
	"HTTP_PROXY", "http_proxy",
	"HTTPS_PROXY", "https_proxy",
	"ALL_PROXY", "all_proxy",
	"NO_PROXY", "no_proxy",
}

func isLoopback(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback()
	}
	return false
}

func compileBypass(entries []string) []bypassRule {
	rules := make([]bypassRule, 0, len(entries))
	for _, raw := range entries {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if entry == "*" {
			rules = append(rules, bypassRule{all: true})
			continue
		}
		if pfx, err := netip.ParsePrefix(entry); err == nil {
			rules = append(rules, bypassRule{prefix: pfx})
			continue
		}
		host, port := splitHostPortOptional(entry)
		if ip, err := netip.ParseAddr(host); err == nil {
			rules = append(rules, bypassRule{hasIP: true, ip: ip.Unmap(), port: port})
			continue
		}
		if strings.HasPrefix(host, "*.") {
			host = host[1:]
		}
		if strings.HasPrefix(host, ".") {
			rules = append(rules, bypassRule{suffix: host, exact: host[1:], port: port})
			continue
		}
		rules = append(rules, bypassRule{exact: host, suffix: "." + host, port: port})
	}
	return rules
}

func splitHostPortOptional(entry string) (string, string) {
	if strings.HasPrefix(entry, "[") {
		if h, p, err := net.SplitHostPort(entry); err == nil {
			return h, p
		}
		return strings.Trim(entry, "[]"), ""
	}
	if strings.Count(entry, ":") == 1 {
		if h, p, err := net.SplitHostPort(entry); err == nil {
			return h, p
		}
	}
	return entry, ""
}

func matchesBypass(rules []bypassRule, u *url.URL) bool {
	if len(rules) == 0 || u == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	addr, addrErr := netip.ParseAddr(host)
	if addrErr == nil {
		addr = addr.Unmap()
	}
	for _, r := range rules {
		if r.all {
			return true
		}
		if r.port != "" && r.port != port {
			continue
		}
		if r.prefix.IsValid() {
			if addrErr == nil && r.prefix.Contains(addr) {
				return true
			}
			continue
		}
		if r.hasIP {
			if addrErr == nil && r.ip == addr {
				return true
			}
			continue
		}
		if host == r.exact || (r.suffix != "" && strings.HasSuffix(host, r.suffix)) {
			return true
		}
	}
	return false
}

var errProxyAuth = errors.New("proxy authentication required")

func classifyTestError(err error) TestErrKind {
	if errors.Is(err, errProxyAuth) {
		return TestErrProxyAuth
	}
	if err == nil {
		return TestErrNone
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return TestErrTimeout
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return TestErrTimeout
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return TestErrTLS
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return TestErrTLS
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return TestErrTLS
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return TestErrTLS
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "username/password authentication failed") ||
		strings.Contains(msg, "no acceptable authentication methods"):
		return TestErrProxyAuth
	case strings.Contains(msg, "proxyconnect") ||
		strings.Contains(msg, "socks connect") ||
		strings.Contains(msg, "socks5"):
		return TestErrProxyConnect
	case strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:"):
		return TestErrTLS
	default:
		return TestErrUnreachable
	}
}
