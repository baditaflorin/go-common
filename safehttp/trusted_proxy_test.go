package safehttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseTrustedProxy(t *testing.T) {
	for in, want := range map[string]string{
		"10.10.10.20:18002": "10.10.10.20:18002", " Egress.Internal:3001 ": "egress.internal:3001", "[fd00::1]:80": "[fd00::1]:80",
		"": "", "10.10.10.20": "", "10.10.10.20:": "", ":18002": "", "http://10.10.10.20:18002": "", "h:8a": "",
	} {
		if got := parseTrustedProxy(in); got != want {
			t.Errorf("parseTrustedProxy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProxyDialAddrFillsTheDefaultPort(t *testing.T) {
	for in, want := range map[string]string{"http://u:p@H.example": "h.example:80", "https://h": "h:443", "socks5://h": "h:1080", "http://10.0.0.1:18002": "10.0.0.1:18002"} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := proxyDialAddr(u); got != want {
			t.Errorf("proxyDialAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func countingProxy(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "proxy saw "+r.Method+" "+r.Host)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestTrustedProxyChild is the body of TestTrustedProxyEndToEnd, run in a child process: net/http reads HTTP_PROXY once per process.
func TestTrustedProxyChild(t *testing.T) {
	mode := os.Getenv("TRUSTED_PROXY_CHILD")
	if mode == "" {
		t.Skip("run by TestTrustedProxyEndToEnd")
	}
	opts := []Option{WithoutFetchCache(), WithTimeout(5 * time.Second)}
	target := "http://public.example.invalid/x"
	switch mode {
	case "portcheck":
		opts = append(opts, WithPortCheck())
	case "explicit-proxy-url":
		opts = append(opts, WithProxyURL(os.Getenv("HTTP_PROXY")))
	case "proxy-as-target":
		target = os.Getenv("HTTP_PROXY") + "/x" // private target: it is never routed through the proxy, so it stays guarded
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	resp, err := NewClient(opts...).Do(req)
	if err != nil {
		t.Log("RESULT error: " + err.Error())
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	t.Log("RESULT ok: " + string(body))
}

func TestTrustedProxyEndToEnd(t *testing.T) {
	srv, hits := countingProxy(t)
	addr := strings.TrimPrefix(srv.URL, "http://")
	cases := []struct {
		mode, trusted string
		reaches       bool
	}{
		{"plain", addr, true},
		{"portcheck", addr, true},
		{"plain", "", false},                // not opted in: the guard behaves as before
		{"plain", "127.0.0.1:1", false},     // another port is another address
		{"plain", "not an address", false},  // malformed trusts nothing
		{"explicit-proxy-url", addr, false}, // a caller-supplied proxy is never trusted
		{"proxy-as-target", addr, false},    // the trusted address is not thereby a permitted target
	}
	for _, c := range cases {
		before := hits.Load()
		cmd := exec.Command(os.Args[0], "-test.run=^TestTrustedProxyChild$", "-test.v")
		cmd.Env = append(os.Environ(), "TRUSTED_PROXY_CHILD="+c.mode, "HTTP_PROXY="+srv.URL, "http_proxy="+srv.URL, "NO_PROXY=", "no_proxy=",
			TrustedProxyEnv+"="+c.trusted, "SAFEHTTP_ALLOW_PRIVATE_IPS=", "FLEET_REQUIRE_PROXY=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s/%q: child failed: %v\n%s", c.mode, c.trusted, err, out)
		}
		reached := hits.Load() > before
		if reached != c.reaches {
			t.Errorf("%s/%q: proxy reached = %v, want %v\n%s", c.mode, c.trusted, reached, c.reaches, out)
		}
		if c.reaches && !strings.Contains(string(out), "RESULT ok: proxy saw GET public.example.invalid") {
			t.Errorf("%s/%q: unexpected result\n%s", c.mode, c.trusted, out)
		}
		if !c.reaches && !strings.Contains(string(out), "RESULT error:") {
			t.Errorf("%s/%q: expected a blocked request\n%s", c.mode, c.trusted, out)
		}
	}
}
