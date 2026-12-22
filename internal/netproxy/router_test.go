package netproxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	mygonetproxy "github.com/egoist/mygo/netproxy"

	"mygospeak/internal/storage"
)

func TestRouterModesAndBypass(t *testing.T) {
	r := NewRouter()
	req, _ := http.NewRequest(http.MethodGet, DefaultTestTarget, nil)
	want, wantErr := mygonetproxy.Proxy(req)
	got, err := r.Proxy(req)
	if (err != nil) != (wantErr != nil) || (got == nil) != (want == nil) || got != nil && got.String() != want.String() {
		t.Fatal("system mode differs from MyGo")
	}

	r.Apply(storage.ProxyConfig{Mode: storage.ProxyModeOff}, "")
	got, err = r.Proxy(req)
	if err != nil || got != nil {
		t.Fatalf("off mode proxy = %v, %v; want nil", got, err)
	}

	r.Apply(storage.ProxyConfig{
		Mode:     storage.ProxyModeManual,
		Scheme:   storage.ProxySchemeSOCKS5,
		Host:     "127.0.0.1",
		Port:     1080,
		Username: "alice",
		Bypass:   []string{"*.internal.test", "10.0.0.0/8", "direct.example:8443"},
	}, "s3cr3t")

	got, err = r.Proxy(req)
	if err != nil || got == nil || got.Scheme != "socks5" || got.Host != "127.0.0.1:1080" {
		t.Fatalf("manual proxy = %v, %v", got, err)
	}
	if pw, ok := got.User.Password(); !ok || got.User.Username() != "alice" || pw != "s3cr3t" {
		t.Fatalf("manual proxy userinfo = %v", got.User)
	}

	for _, bypassed := range []string{
		"http://localhost:8080/",
		"http://127.0.0.1:9000/",
		"https://api.internal.test/",
		"https://internal.test/",
		"https://10.24.0.5/",
		"https://direct.example:8443/",
	} {
		u, _ := http.NewRequest(http.MethodGet, bypassed, nil)
		if p, err := r.Proxy(u); err != nil || p != nil {
			t.Errorf("expected %s to bypass proxy, got %v (%v)", bypassed, p, err)
		}
	}

	otherPort, _ := http.NewRequest(http.MethodGet, "https://direct.example:443/", nil)
	if p, err := r.Proxy(otherPort); err != nil || p == nil {
		t.Errorf("expected direct.example:443 to use proxy, got %v (%v)", p, err)
	}
}

func TestInspectSystemStripsCredentials(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://user:pass@127.0.0.1:7890")
	p, _ := url.Parse("http://user:pass@127.0.0.1:7890")
	want := SystemSummary{Source: SourceEnv, Scheme: "http", Host: "127.0.0.1:7890"}
	if systemSummary(p) != want {
		t.Fatal("unexpected proxy summary")
	}
}

func TestConcurrentApplyAndTransport(t *testing.T) {
	r := NewRouter()
	var wg sync.WaitGroup
	wg.Go(func() { r.Apply(storage.DefaultProxyConfig(), "") })
	wg.Go(func() { r.Transport().CloseIdleConnections() })
	wg.Wait()
}

func TestConnectionDirectAndProxyAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer srv.Close()

	res := TestConnection(context.Background(), storage.ProxyConfig{Mode: storage.ProxyModeOff}, "", srv.URL)
	if !res.OK || res.ErrKind != TestErrNone {
		t.Fatalf("direct test failed: %+v", res)
	}

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("expected CONNECT, got %s", r.Method)
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer authSrv.Close()

	addr := authSrv.Listener.Addr().(*net.TCPAddr)
	res = TestConnection(t.Context(), storage.ProxyConfig{Mode: storage.ProxyModeManual, Host: addr.IP.String(), Port: addr.Port}, "", "https://example.invalid/")
	if res.OK || res.ErrKind != TestErrProxyAuth {
		t.Fatalf("407 test = %+v; want TestErrProxyAuth", res)
	}

	invalid := TestConnection(context.Background(), storage.ProxyConfig{Mode: storage.ProxyModeManual, Host: "", Port: 0}, "", srv.URL)
	if invalid.OK || invalid.ErrKind != TestErrInvalidConfig {
		t.Fatalf("invalid config test = %+v; want TestErrInvalidConfig", invalid)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	timedOut := TestConnection(ctx, storage.ProxyConfig{Mode: storage.ProxyModeOff}, "", srv.URL)
	if timedOut.OK || timedOut.ErrKind != TestErrTimeout {
		t.Fatalf("canceled timeout test = %+v; want TestErrTimeout", timedOut)
	}
}
