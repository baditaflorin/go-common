package fleetfetch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/baditaflorin/go-common/egress"
	"github.com/baditaflorin/go-common/header"
	"github.com/baditaflorin/go-common/meshresult"
	"github.com/baditaflorin/go-common/safehttp"
)

func TestGet_ProxyConnectForbiddenAfterCache502IsTargetUnreachable(t *testing.T) {
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer cacheSrv.Close()

	connectSeen := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method = %q, want CONNECT", r.Method)
		}
		connectSeen = true
		w.Header().Set("X-Webshare-Reason", "client_connect_forbidden_host")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxySrv.Close()
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	fallback := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			return proxyConnectResponseError(resp)
		},
	}}
	c := NewClient(WithCacheURL(cacheSrv.URL), WithFallbackClient(fallback))

	_, err = c.Get(context.Background(), "https://target-policy.example/")
	if !connectSeen {
		t.Fatal("fallback did not attempt the proxy CONNECT")
	}
	if !errors.Is(err, ErrProxyConnectForbidden) {
		t.Fatalf("Get error = %v (%T %#v), want ErrProxyConnectForbidden", err, err, err)
	}
	outcome, reason := meshresult.ClassifyFetchError(err)
	if outcome != meshresult.OutcomeUnreachable || reason != meshresult.ReasonProxyConnectForbidden {
		t.Fatalf("classification = (%q, %q), want (unreachable, proxy_connect_forbidden)", outcome, reason)
	}
}

func TestWithMaxBodyBytesLimitsCacheAndDirectResponses(t *testing.T) {
	const body = "abcdefgh"
	const limit = 4

	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-FetchCache-Fetched-At", time.Now().UTC().Format(time.RFC3339))
		w.Header().Set("X-FetchCache-Final-Url", "https://target.example/")
		_, _ = w.Write([]byte(body))
	}))
	defer cacheSrv.Close()

	cacheClient := NewClient(WithCacheURL(cacheSrv.URL), WithTimeout(2*time.Second), WithMaxBodyBytes(limit))
	cacheResponse, err := cacheClient.Get(context.Background(), "https://target.example/")
	if err != nil {
		t.Fatalf("cached Get() error = %v", err)
	}
	if got := string(cacheResponse.Body); got != body[:limit] {
		t.Fatalf("cached body = %q, want %q", got, body[:limit])
	}

	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer directSrv.Close()

	directClient := NewClient(WithoutCache(), WithTimeout(2*time.Second), WithMaxBodyBytes(limit), WithFallbackClient(directSrv.Client()))
	directResponse, err := directClient.Get(context.Background(), directSrv.URL)
	if err != nil {
		t.Fatalf("direct Get() error = %v", err)
	}
	if got := string(directResponse.Body); got != body[:limit] {
		t.Fatalf("direct body = %q, want %q", got, body[:limit])
	}
}

func TestGet_ProxyConnect403WithoutTargetPolicyMarkerRemainsError(t *testing.T) {
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer cacheSrv.Close()
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method = %q, want CONNECT", r.Method)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxySrv.Close()
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	fallback := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			return proxyConnectResponseError(resp)
		},
	}}
	c := NewClient(WithCacheURL(cacheSrv.URL), WithFallbackClient(fallback))

	_, err = c.Get(context.Background(), "https://target-policy.example/")
	if err == nil || errors.Is(err, ErrProxyConnectForbidden) {
		t.Fatalf("Get error = %v, want an unclassified proxy failure", err)
	}
	outcome, reason := meshresult.ClassifyFetchError(err)
	if outcome != meshresult.OutcomeError || reason != meshresult.ReasonUpstream5xx {
		t.Fatalf("classification = (%q, %q), want (error, upstream_5xx)", outcome, reason)
	}
}

func TestProxyConnectResponseErrorRequiresExplicitWebshareTargetPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reason string
		want   bool
	}{
		{name: "explicit target policy", status: http.StatusForbidden, reason: "client_connect_forbidden_host", want: true},
		{name: "case and whitespace normalized", status: http.StatusForbidden, reason: " Client_Connect_Forbidden_Host ", want: true},
		{name: "other 403", status: http.StatusForbidden, reason: "proxy_authentication_failed"},
		{name: "marker on non-403", status: http.StatusBadGateway, reason: "client_connect_forbidden_host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{"X-Webshare-Reason": []string{tc.reason}}}
			err := proxyConnectResponseError(resp)
			if got := errors.Is(err, ErrProxyConnectForbidden); got != tc.want {
				t.Fatalf("classified=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestNewClient_DefaultsAndEnv(t *testing.T) {
	t.Setenv(EnvCacheURL, "https://override.example/")
	t.Setenv(EnvAPIKey, "secret")
	t.Setenv(EnvAPIKeyFile, "")
	c := NewClient()
	if c.cacheURL != "https://override.example" {
		t.Errorf("cacheURL: got %q want env override, trailing slash trimmed", c.cacheURL)
	}
	if c.apiKey != "secret" {
		t.Errorf("apiKey: got %q want env value", c.apiKey)
	}
}

func TestNewClient_ReadsAPIKeyFile(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "fetch-cache-api-key")
	if err := os.WriteFile(keyPath, []byte("scoped-cache-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvAPIKeyFile, keyPath)

	c := NewClient()
	if c.apiKey != "scoped-cache-key" {
		t.Fatalf("apiKey = %q, want trimmed file content", c.apiKey)
	}
	if c.apiKeyErr != nil {
		t.Fatalf("apiKeyErr = %v, want nil", c.apiKeyErr)
	}
}

func TestNewClient_APIKeyEnvironmentTakesPrecedenceOverFile(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "fetch-cache-api-key")
	if err := os.WriteFile(keyPath, []byte("file-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAPIKey, "environment-key")
	t.Setenv(EnvAPIKeyFile, keyPath)

	c := NewClient()
	if c.apiKey != "environment-key" {
		t.Fatalf("apiKey = %q, want environment key", c.apiKey)
	}
}

func TestNewClient_APIKeyFileReadErrorIsReturnedByClient(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "missing")
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvAPIKeyFile, missingPath)

	originHits := 0
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		originHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()

	c := NewClient(WithFallbackClient(originSrv.Client()))
	_, err := c.Get(context.Background(), originSrv.URL)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get error = %v, want missing API key file error", err)
	}
	if originHits != 0 {
		t.Fatalf("origin hits = %d, want no direct fallback on credential configuration error", originHits)
	}
}

func TestCacheProxyForURLUsesProxyOnlyForHTTPS(t *testing.T) {
	if got := cacheProxyForURL(DefaultURL); got != nil {
		t.Fatal("internal Docker URL must bypass environment proxy")
	}
	if got := cacheProxyForURL("http://10.10.10.20:18205"); got != nil {
		t.Fatal("private HTTP cache URL must bypass environment proxy")
	}
	got := cacheProxyForURL("https://infrastructure-fetch-cache.0exec.com")
	if got == nil {
		t.Fatal("HTTPS cache URL must carry the egress proxy policy")
	}
	// The cache is one of our own services: reached directly even though the
	// call crosses hosts, whatever NO_PROXY the host happens to carry. Pin that
	// the policy is the shared egress rule (not http.ProxyFromEnvironment).
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(egress.Proxy).Pointer() {
		t.Fatal("HTTPS cache client must use egress.Proxy")
	}
	for _, target := range []string{"https://infrastructure-fetch-cache.0exec.com/fetch", "https://fetch.0crawl.com/fetch"} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		if proxy, err := got(req); err != nil || proxy != nil {
			t.Fatalf("proxy for %s = %v, %v; want a direct connection", target, proxy, err)
		}
	}
}

func TestNewClient_DefaultIsInternalContainerDNS(t *testing.T) {
	// Make sure no leftover env interferes.
	t.Setenv(EnvCacheURL, "")
	t.Setenv(EnvAPIKey, "")
	c := NewClient()
	if c.cacheURL != DefaultURL {
		t.Errorf("default cacheURL: got %q want %q", c.cacheURL, DefaultURL)
	}
	if DefaultURL != "http://go_infrastructure_fetch_cache:18205" {
		t.Errorf("DefaultURL: got %q want internal container-DNS form", DefaultURL)
	}
}

func TestNewClient_DoesNotInventAPIKey(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvAPIKeyFile, "")
	c := NewClient()
	if c.apiKey != "" {
		t.Fatalf("apiKey must remain unset without explicit configuration")
	}
}

func TestGet_CacheReturns400_WithoutFetchCacheHeader_FallsBack(t *testing.T) {
	// A malformed cache request is not an origin response and may still
	// degrade to a direct fetch. Authentication rejections are tested
	// separately because they open the auth circuit instead.
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
	}))
	defer cacheSrv.Close()

	originHit := 0
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit++
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "direct after 400")
	}))
	defer originSrv.Close()

	c := NewClient(
		WithCacheURL(cacheSrv.URL),
		WithFallbackClient(&http.Client{Timeout: 5 * time.Second}),
	)
	r, err := c.Get(context.Background(), originSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ViaFallback {
		t.Error("expected ViaFallback=true on cache-side 400")
	}
	if string(r.Body) != "direct after 400" {
		t.Errorf("body: %q", r.Body)
	}
	if originHit != 1 {
		t.Errorf("origin hit count: %d", originHit)
	}
}

func TestGet_CacheAuthRejectionIsTerminalAndOpensCircuit(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			cacheHits := 0
			cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				cacheHits++
				w.WriteHeader(status)
			}))
			defer cacheSrv.Close()

			originHits := 0
			originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				originHits++
				w.WriteHeader(http.StatusOK)
			}))
			defer originSrv.Close()

			c := NewClient(
				WithCacheURL(cacheSrv.URL),
				WithFallbackClient(originSrv.Client()),
			)
			for call := 0; call < 2; call++ {
				_, err := c.Get(context.Background(), originSrv.URL)
				if !errors.Is(err, ErrCacheAuth) {
					t.Fatalf("call %d: got %v, want ErrCacheAuth", call+1, err)
				}
				var authErr *CacheAuthError
				if !errors.As(err, &authErr) || authErr.StatusCode != status {
					t.Fatalf("call %d: auth error = %#v", call+1, authErr)
				}
				if authErr.CircuitOpen != (call == 1) {
					t.Fatalf("call %d: CircuitOpen=%v", call+1, authErr.CircuitOpen)
				}
			}
			if cacheHits != 1 {
				t.Fatalf("auth circuit should suppress retries: cache hits=%d, want 1", cacheHits)
			}
			if originHits != 0 {
				t.Fatalf("auth rejection must not use fleetfetch direct fallback: origin hits=%d", originHits)
			}
			if stats := c.Stats(); stats.Fallbacks != 0 || stats.Errors != 2 {
				t.Fatalf("stats=%+v", stats)
			}
		})
	}
}

type countingFetchDelegate struct{ calls int }

func (d *countingFetchDelegate) FetchGet(context.Context, string, http.Header) (*safehttp.FetchResult, error) {
	d.calls++
	return nil, errors.New("unexpected recursive delegate call")
}

func TestGet_Cache400FallbackDoesNotResolveProcessDefaultDelegate(t *testing.T) {
	safehttp.SetAllowedPrivateIPs([]net.IP{net.ParseIP("127.0.0.1")})
	t.Cleanup(func() { safehttp.SetAllowedPrivateIPs(nil) })

	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer cacheSrv.Close()
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct origin")
	}))
	defer originSrv.Close()

	// Construct an ordinary safehttp fallback while a process-wide delegate
	// is installed. directFetch's context guard must bypass that delegate.
	d := &countingFetchDelegate{}
	safehttp.SetDefaultFetchDelegate(d)
	t.Cleanup(func() { safehttp.SetDefaultFetchDelegate(nil) })
	c := NewClient(
		WithCacheURL(cacheSrv.URL),
		WithFallbackClient(safehttp.NewClient(safehttp.WithTimeout(2*time.Second))),
	)

	resp, err := c.Get(context.Background(), originSrv.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(resp.Body) != "direct origin" || !resp.ViaFallback {
		t.Fatalf("response=%+v body=%q", resp, resp.Body)
	}
	if d.calls != 0 {
		t.Fatalf("fallback recursively resolved process delegate %d times", d.calls)
	}
}

func TestGet_CacheReturns4xx_WithFetchCacheHeader_PassesThrough(t *testing.T) {
	// Cache returns 404 WITH X-FetchCache-* headers — meaning the
	// upstream returned 404 and the cache faithfully passed it through.
	// Should NOT fall back; the producer should see the real 404.
	originHit := 0
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit++
		w.Header().Set("X-FetchCache-Hit", "false")
		w.Header().Set("X-FetchCache-Fetched-At", time.Now().UTC().Format(time.RFC3339))
		w.WriteHeader(404)
		_, _ = io.WriteString(w, "upstream 404")
	}))
	defer cacheSrv.Close()

	c := NewClient(WithCacheURL(cacheSrv.URL))
	r, err := c.Get(context.Background(), "https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	if r.ViaFallback {
		t.Error("upstream 4xx should NOT trigger fallback")
	}
	if r.Status != 404 {
		t.Errorf("status: got %d want 404", r.Status)
	}
	if originHit != 1 {
		t.Errorf("cache hit count: %d (no fallback expected)", originHit)
	}
}

func TestNewClient_OptionsBeatEnv(t *testing.T) {
	t.Setenv(EnvCacheURL, "https://env.example/")
	c := NewClient(WithCacheURL("https://opt.example/"))
	if c.cacheURL != "https://opt.example" {
		t.Fatalf("option should beat env: got %q", c.cacheURL)
	}
}

func TestGet_CacheHit(t *testing.T) {
	var gotPath, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		gotKey = r.Header.Get(header.APIKey)
		w.Header().Set("X-FetchCache-Hit", "true")
		w.Header().Set("X-FetchCache-Age-Seconds", "42")
		w.Header().Set("X-FetchCache-Final-Url", "https://example.com/")
		w.Header().Set("X-FetchCache-Upstream-Ms", "118")
		w.Header().Set("X-FetchCache-Fetched-At", time.Now().UTC().Format(time.RFC3339))
		w.WriteHeader(200)
		_, _ = w.Write([]byte("<html>cached</html>"))
	}))
	defer srv.Close()

	c := NewClient(WithCacheURL(srv.URL), WithAPIKey("k"))
	r, err := c.Get(context.Background(), "https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != 200 {
		t.Errorf("status: %d", r.Status)
	}
	if !r.Hit {
		t.Error("expected Hit=true")
	}
	if r.AgeSeconds != 42 {
		t.Errorf("age: %d", r.AgeSeconds)
	}
	if r.UpstreamMS != 118 {
		t.Errorf("upstream_ms: %d", r.UpstreamMS)
	}
	if !strings.Contains(string(r.Body), "cached") {
		t.Errorf("body: %q", r.Body)
	}
	if !strings.Contains(gotPath, "/fetch?") || !strings.Contains(gotPath, "url=https") {
		t.Errorf("path didn't include encoded target: %q", gotPath)
	}
	if gotKey != "k" {
		t.Errorf("API key not forwarded: %q", gotKey)
	}
	if got := c.Stats(); got.Hits != 1 || got.Misses != 0 {
		t.Errorf("stats: %+v", got)
	}
}

func TestGet_MissCountsCorrectly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-FetchCache-Hit", "false")
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := NewClient(WithCacheURL(srv.URL))
	if _, err := c.Get(context.Background(), "https://example.com/"); err != nil {
		t.Fatal(err)
	}
	if s := c.Stats(); s.Misses != 1 || s.Hits != 0 {
		t.Errorf("stats: %+v", s)
	}
}

func TestGet_CacheReturns5xx_FallsBackToDirect(t *testing.T) {
	// Cache always 503.
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer cacheSrv.Close()

	// Origin returns real content.
	originHit := 0
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit++
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "direct from origin")
	}))
	defer originSrv.Close()

	// Override fallback with a plain client so we can target the
	// origin testserver (safehttp blocks 127.0.0.1 by default).
	c := NewClient(
		WithCacheURL(cacheSrv.URL),
		WithFallbackClient(&http.Client{Timeout: 5 * time.Second}),
	)
	r, err := c.Get(context.Background(), originSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ViaFallback {
		t.Error("expected ViaFallback=true")
	}
	if string(r.Body) != "direct from origin" {
		t.Errorf("body: %q", r.Body)
	}
	if originHit != 1 {
		t.Errorf("origin hit count: %d", originHit)
	}
	if s := c.Stats(); s.Fallbacks != 1 {
		t.Errorf("stats: %+v", s)
	}
}

func TestGet_CacheTimeout_DoesNotFallBackByDefault(t *testing.T) {
	// Cache is reachable but slower than the client timeout.
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer cacheSrv.Close()

	originHit := 0
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit++
		w.WriteHeader(200)
	}))
	defer originSrv.Close()

	c := NewClient(
		WithCacheURL(cacheSrv.URL),
		WithTimeout(40*time.Millisecond),
		WithFallbackClient(&http.Client{Timeout: 5 * time.Second}),
	)
	_, err := c.Get(context.Background(), originSrv.URL)
	if err == nil {
		t.Fatal("expected ErrCacheTimeout, got nil")
	}
	if !errors.Is(err, ErrCacheTimeout) {
		t.Fatalf("expected ErrCacheTimeout, got %v", err)
	}
	if originHit != 0 {
		t.Errorf("must NOT direct-fetch origin on timeout by default; origin hit %d times", originHit)
	}
	if s := c.Stats(); s.Timeouts != 1 || s.Fallbacks != 0 {
		t.Errorf("stats: %+v (want Timeouts=1, Fallbacks=0)", s)
	}
}

func TestGet_CacheTimeout_FallsBackWhenOptedIn(t *testing.T) {
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer cacheSrv.Close()

	originHit := 0
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit++
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "direct after timeout")
	}))
	defer originSrv.Close()

	c := NewClient(
		WithCacheURL(cacheSrv.URL),
		WithTimeout(40*time.Millisecond),
		WithFallbackOnTimeout(),
		WithFallbackClient(&http.Client{Timeout: 5 * time.Second}),
	)
	r, err := c.Get(context.Background(), originSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ViaFallback {
		t.Error("expected ViaFallback=true when WithFallbackOnTimeout is set")
	}
	if string(r.Body) != "direct after timeout" {
		t.Errorf("body: %q", r.Body)
	}
	if originHit != 1 {
		t.Errorf("origin hit count: %d", originHit)
	}
	if s := c.Stats(); s.Timeouts != 1 || s.Fallbacks != 1 {
		t.Errorf("stats: %+v (want Timeouts=1, Fallbacks=1)", s)
	}
}

func TestGet_EmptyURL(t *testing.T) {
	c := NewClient()
	if _, err := c.Get(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty url")
	}
}

func TestGetWithMaxAge_EmitsMaxAgeParam(t *testing.T) {
	var gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.RawQuery
		w.Header().Set("X-FetchCache-Hit", "false")
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := NewClient(WithCacheURL(srv.URL))
	_, err := c.GetWithMaxAge(context.Background(), "https://example.com/", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotURL, "max_age=30") {
		t.Errorf("missing max_age=30 in query: %q", gotURL)
	}
}

// TestNewHTTPClient_SlowCacheFallsBackNot502 is a regression for the bug
// where NewHTTPClient set http.Client.Timeout == the per-fetch timeout, so
// the outer deadline cancelled the request context at the exact moment the
// cache attempt timed out — leaving no budget for the WithFallbackOnTimeout
// direct fetch. The slow cache must degrade to a 200 from the fallback, not
// a hard error.
func TestNewHTTPClient_SlowCacheFallsBackNot502(t *testing.T) {
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond) // past the 200ms per-fetch timeout
		w.Header().Set("X-FetchCache-Hit", "false")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "slow cache body")
	}))
	defer cacheSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "direct fallback body")
	}))
	defer originSrv.Close()

	hc := NewHTTPClient(
		WithCacheURL(cacheSrv.URL),
		WithFallbackClient(&http.Client{Timeout: 5 * time.Second}),
		WithFallbackOnTimeout(),
		WithTimeout(200*time.Millisecond),
	)
	resp, err := hc.Get(originSrv.URL)
	if err != nil {
		t.Fatalf("slow cache must fall back, got error (the 502 bug): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "direct fallback body" {
		t.Fatalf("body: got %q want %q", body, "direct fallback body")
	}
	if resp.Header.Get("X-FetchCache-Via-Fallback") != "true" {
		t.Errorf("expected X-FetchCache-Via-Fallback=true")
	}
}

// TestWithoutCache_BypassesCacheEntirely locks the WithoutCache contract:
// the client must NEVER call the cache URL and must direct-fetch the origin
// instead — for services probing speculative URLs not worth caching.
func TestWithoutCache_BypassesCacheEntirely(t *testing.T) {
	var cacheHits int
	cacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cacheHits++
		w.WriteHeader(500)
	}))
	defer cacheSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "direct origin body")
	}))
	defer originSrv.Close()

	c := NewClient(
		WithCacheURL(cacheSrv.URL),
		WithoutCache(),
		// Plain fallback client so the direct fetch can reach the
		// 127.0.0.1 httptest origin (safehttp would SSRF-block it).
		WithFallbackClient(&http.Client{Timeout: 5 * time.Second}),
	)
	r, err := c.Get(context.Background(), originSrv.URL)
	if err != nil {
		t.Fatalf("WithoutCache Get: %v", err)
	}
	if cacheHits != 0 {
		t.Fatalf("cache must NOT be contacted under WithoutCache; got %d hits", cacheHits)
	}
	if r.Status != 200 {
		t.Fatalf("status: got %d want 200", r.Status)
	}
	if string(r.Body) != "direct origin body" {
		t.Fatalf("body: got %q want %q", r.Body, "direct origin body")
	}
	if !r.ViaFallback {
		t.Error("expected ViaFallback=true on the direct path")
	}
}

// captureObserver records every fetch Event for assertions.
type captureObserver struct{ events []Event }

func (c *captureObserver) ObserveFleetFetch(e Event) { c.events = append(c.events, e) }

// TestWithoutCache_EmitsDirectResultLabels locks the observability contract:
// WithoutCache fetches must emit result="direct" (success) / "direct_error"
// (direct fetch failed) — NEVER "fallback"/"error"/"hit" — so by-design
// cache-bypass traffic is distinguishable from real cache activity.
func TestWithoutCache_EmitsDirectResultLabels(t *testing.T) {
	obs := &captureObserver{}
	SetDefaultObserver(obs)
	defer SetDefaultObserver(nil)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	}))
	deadURL := origin.URL

	c := NewClient(
		WithCacheURL("http://cache.invalid"), // must never be contacted
		WithoutCache(),
		WithFallbackClient(&http.Client{Timeout: 3 * time.Second}),
	)

	// 1) successful direct fetch → result="direct"
	if _, err := c.Get(context.Background(), origin.URL); err != nil {
		t.Fatalf("direct success Get: %v", err)
	}
	// 2) close origin, refetch → connection refused → result="direct_error"
	origin.Close()
	if _, err := c.Get(context.Background(), deadURL); err == nil {
		t.Fatal("expected direct fetch to fail against a closed origin")
	}

	if len(obs.events) != 2 {
		t.Fatalf("want 2 emitted events, got %d (%+v)", len(obs.events), obs.events)
	}
	if obs.events[0].Result != "direct" {
		t.Errorf("success event: got result=%q, want %q", obs.events[0].Result, "direct")
	}
	if obs.events[1].Result != "direct_error" {
		t.Errorf("failure event: got result=%q, want %q", obs.events[1].Result, "direct_error")
	}
}
