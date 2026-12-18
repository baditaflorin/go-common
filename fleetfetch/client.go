package fleetfetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/baditaflorin/go-common/egress"
	"github.com/baditaflorin/go-common/graph"
	"github.com/baditaflorin/go-common/safehttp"
)

// PublicURL is the externally-resolvable HTTPS endpoint exposed at
// the gateway. Use it when calling from outside the fleet's Docker
// network. Use a scoped X-API-Key on internal and public paths. The
// internal DefaultURL avoids the public proxy but does not bypass auth.
const PublicURL = "https://infrastructure-fetch-cache.0exec.com"

// ForwardHeaderPrefix prefixes any caller-supplied per-request header
// sent to the fleet fetch cache. The cache strips this prefix and
// re-attaches the header to the upstream request, while also folding
// it into the cache key so that different header sets (e.g.
// Accept: application/rdap+json vs. default) don't collide.
const ForwardHeaderPrefix = "X-FF-Forward-"

// fetchCacheHopHeader is internal cache-control metadata used by server's
// loop guard. It must travel to the cache itself, not to the public origin
// and not through X-FF-Forward-* (where it would fragment cache identity).
const fetchCacheHopHeader = "X-Fetch-Cache-Hop"

// Response is the result of a fetch. Body is the upstream body
// verbatim; the cache-side metadata is broken out into typed fields
// so callers can log hit rates without parsing headers themselves.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Truncated is true when the body was longer than the client's limit
	// (DefaultMaxBodyBytes, WithMaxBodyBytes, EnvMaxBodyBytes) and Body holds only
	// its first bytes. Header, including Content-Length, still describes the whole
	// response. The fetch itself succeeded: a caller that cannot use a partial body
	// checks this, and one that needs larger bodies raises the limit.
	Truncated   bool
	FinalURL    string
	Hit         bool      // true if served from cache
	AgeSeconds  int       // age of the cached entry; 0 on miss
	UpstreamMS  int64     // time the original upstream fetch took
	FetchedAt   time.Time // when the cached entry was created
	ViaFallback bool      // true if cache was unreachable and we direct-fetched via safehttp

	// Render reports the renderer mode the cache actually honored
	// for this response. May differ from the requested mode if the
	// cache's allow/deny policy downgraded the request (e.g. asked
	// for "js" but the host wasn't on the allow list → cache served
	// "" / default). Empty string for older caches that don't emit
	// X-FetchCache-Render.
	Render string
	// Via reports which renderer produced this response on a cache
	// miss: "direct", "js-proxy", or "html-proxy". Empty on cache
	// hits (the cache doesn't remember which renderer originally
	// served the cached entry) and on older caches.
	Via string
}

// Render mode wire constants. These are the values sent as ?render=<mode>
// to go_infrastructure_fetch_cache v0.2+. Older caches ignore the param
// and serve the default (direct) shape, so clients can opt in without
// coordinating a fleet-wide cache upgrade.
const (
	// RenderDefault sends no render param — the cache uses its
	// SSRF-safe direct fetch (pre-v0.2 behavior). Cheapest; lowest
	// latency; no JS execution.
	RenderDefault = ""
	// RenderJS asks the cache to route through go-js-proxy (chromedp).
	// Returns post-JS DOM. Falls back through go-html-proxy and
	// finally direct if either proxy is unhealthy. Cache key is
	// distinct from default so JS-rendered and curl shapes don't
	// collide.
	RenderJS = "js"
	// RenderHTML asks the cache to route through go-html-proxy
	// (Webshare egress + UA rotation). No JS execution. Cheaper than
	// js but still better than direct for origins that block fleet IPs.
	RenderHTML = "html"
	// RenderJSNetwork asks the cache to route through go-js-proxy-network
	// (chromedp). Returns the post-JS DOM as the body PLUS the full
	// outbound network request log on the X-FetchCache-Network response
	// header. Use FetchNetwork to get the DOM + parsed []NetworkEntry in
	// one call. Cache key is distinct from js/default. Requires
	// go_infrastructure_fetch_cache v0.3+; older caches ignore the param
	// and serve the default shape (no network log).
	RenderJSNetwork = "js-network"
)

// ErrCacheTimeout is returned by Get when the call to the fetch cache
// exceeds the client timeout and WithFallbackOnTimeout was not set. It
// signals "the cache is reachable but slow" (typically a cold miss on
// a slow origin), as distinct from "the cache is down" (which still
// transparently falls back to a direct fetch). Callers can retry — a
// second attempt usually lands on a now-warm cache entry.
var (
	ErrCacheTimeout = errors.New("fleetfetch: cache request timed out")

	// ErrCacheAuth is returned when the cache itself rejects this client's
	// credential with 401 or 403. It is terminal for the Client: because the
	// API key cannot change after construction, the client opens an auth
	// circuit and subsequent calls fail fast until a new Client is created.
	ErrCacheAuth = errors.New("fleetfetch: cache authentication rejected")

	// ErrGatewayRateLimited identifies an explicit gateway admission refusal.
	ErrGatewayRateLimited = errors.New("fleetfetch: cache gateway rate limited")

	// ErrRenderBusy is the sentinel wrapped by *RenderBusyError when the
	// fetch cache explicitly sheds a rendered request. It is distinct from
	// a cache transport outage and from an upstream 503 replayed by the
	// cache. Callers may use errors.Is(err, ErrRenderBusy), then errors.As
	// to inspect Retry-After without parsing an error string.
	ErrRenderBusy = errors.New("fleetfetch: renderer at capacity")

	// ErrArchiveUnavailable means an archive-only fetch returned a cache-side 503.
	// It is distinct from an archive miss and never triggers a live fallback.
	ErrArchiveUnavailable = errors.New("fleetfetch: Common Crawl cache unavailable")

	// ErrProxyConnectForbidden means the fallback HTTP proxy rejected the
	// CONNECT tunnel with a target-policy 403. This is not a fetch-cache
	// failure, even when a preceding cache 502 is also present in the chain.
	ErrProxyConnectForbidden = errors.New("fleetfetch: proxy CONNECT forbidden by target policy")
)

// ProxyConnectForbiddenError is returned when the fallback transport receives
// a clear HTTP-proxy CONNECT 403. Its stable message deliberately omits proxy
// endpoints, target URLs, and untrusted response text.
type ProxyConnectForbiddenError struct{}

func (*ProxyConnectForbiddenError) Error() string                 { return ErrProxyConnectForbidden.Error() }
func (*ProxyConnectForbiddenError) Unwrap() error                 { return ErrProxyConnectForbidden }
func (*ProxyConnectForbiddenError) IsProxyConnectForbidden() bool { return true }

// CacheAuthError describes a cache-side 401/403. CircuitOpen is true on
// calls rejected locally after an earlier authentication failure; false on
// the first response received from the cache.
type CacheAuthError struct {
	StatusCode  int
	CircuitOpen bool
}

func (e *CacheAuthError) Error() string {
	if e == nil {
		return ErrCacheAuth.Error()
	}
	if e.CircuitOpen {
		return fmt.Sprintf("%s (http %d; circuit open)", ErrCacheAuth, e.StatusCode)
	}
	return fmt.Sprintf("%s (http %d)", ErrCacheAuth, e.StatusCode)
}

// Unwrap makes errors.Is(err, ErrCacheAuth) work while errors.As retains
// the status and whether the error came from the open circuit.
func (e *CacheAuthError) Unwrap() error { return ErrCacheAuth }

// ArchiveUnavailableError retains Retry-After on an archive-only cache-side
// 503, whether caused by admission pressure or archive unavailability. It
// does not identify which condition occurred and does not schedule a retry.
type ArchiveUnavailableError struct {
	StatusCode int
	RetryAfter string
	Source     Source
}

func (e *ArchiveUnavailableError) Error() string {
	if e == nil {
		return ErrArchiveUnavailable.Error()
	}
	if e.Source == SourceCaptureStore {
		return fmt.Sprintf("fleetfetch: Capture Store cache status %d", e.StatusCode)
	}
	return fmt.Sprintf("fleetfetch: Common Crawl cache status %d", e.StatusCode)
}
func (e *ArchiveUnavailableError) Unwrap() error { return ErrArchiveUnavailable }

// RetryDelay converts Retry-After into a delay without performing a retry.
func (e *ArchiveUnavailableError) RetryDelay(now time.Time) (time.Duration, bool) {
	if e == nil {
		return 0, false
	}
	return retryAfterDelay(e.RetryAfter, now)
}

// GatewayRateLimitError carries a valid Retry-After value, if one was sent.
// It does not schedule a retry.
type GatewayRateLimitError struct{ RetryAfter string }

func (e *GatewayRateLimitError) Error() string { return ErrGatewayRateLimited.Error() }
func (e *GatewayRateLimitError) Unwrap() error { return ErrGatewayRateLimited }
func (e *GatewayRateLimitError) RetryDelay(now time.Time) (time.Duration, bool) {
	if e == nil {
		return 0, false
	}
	delay, ok := gatewayRetryDelay(e.RetryAfter, now)
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	return delay, ok
}

func gatewayRetryDelay(raw string, now time.Time) (time.Duration, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, false
	}
	digits := true
	for _, r := range value {
		if r < '0' || r > '9' {
			digits = false
			break
		}
	}
	if !digits {
		if _, err := http.ParseTime(value); err != nil {
			return 0, false
		}
	}
	return retryAfterDelay(value, now)
}

// RenderBusyError preserves the structured load-shed response returned by
// the fetch cache. RetryAfter is the exact wire value (seconds or HTTP-date)
// so a coordinator can propagate it without losing information.
type RenderBusyError struct {
	StatusCode int
	RetryAfter string
	Message    string
}

func (e *RenderBusyError) Error() string {
	if e == nil {
		return ErrRenderBusy.Error()
	}
	detail := e.Message
	if detail == "" {
		detail = ErrRenderBusy.Error()
	}
	if e.RetryAfter != "" {
		return fmt.Sprintf("%s (http %d, retry-after %s)", detail, e.StatusCode, e.RetryAfter)
	}
	return fmt.Sprintf("%s (http %d)", detail, e.StatusCode)
}

// Unwrap makes errors.Is(err, ErrRenderBusy) work while retaining typed
// Retry-After details through errors.As.
func (e *RenderBusyError) Unwrap() error { return ErrRenderBusy }

// RetryDelay converts Retry-After into a non-negative delay. Both forms
// allowed by RFC 9110 are accepted: integer seconds and an HTTP date.
func (e *RenderBusyError) RetryDelay(now time.Time) (time.Duration, bool) {
	if e == nil {
		return 0, false
	}
	return retryAfterDelay(e.RetryAfter, now)
}

func retryAfterDelay(raw string, now time.Time) (time.Duration, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			seconds = 0
		}
		if seconds > math.MaxInt64/int64(time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	delay := when.Sub(now)
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

// Option configures a Client.
type Option func(*Client)

// WithoutCache makes the client skip the fetch cache entirely: every Get
// goes straight to the SSRF-safe, proxy-aware direct fetch (via the
// fallback client, which honors HTTP(S)_PROXY for proxy_egress services).
//
// Use for services that probe speculative, mostly-nonexistent, or
// one-shot URLs — e.g. a docs-platform detector guessing developer.<dom>.com
// for every input. Routing those through the cache pays a Docker-internal
// round-trip AND pollutes the shared cache + its singleflight with
// throwaway lookups that no other service will ever reuse. WithoutCache
// turns the call into a single direct fetch instead.
//
// The Response shape is unchanged (Body/Status/FinalURL/Header), with
// ViaFallback=true to mark that it took the direct path. WithRender has
// no effect under WithoutCache — rendering requires the cache's headless
// renderer; a direct fetch returns raw origin bytes. Cacheable, shareable
// work (e.g. a JS render worth warming once per domain) should keep using
// a normal cache client.
//
// Observability: these fetches emit fleet_fetch_total with result="direct"
// (returned a response) or "direct_error" (the direct fetch failed) — never
// "hit"/"miss"/"fallback"/"error", so by-design cache-bypass traffic is
// always distinguishable from real cache activity on a dashboard.
func WithoutCache() Option {
	return func(c *Client) { c.noCache = true }
}

// cacheProxyForURL keeps the Docker-network default off the environment
// proxy. An explicitly configured HTTPS endpoint is reached across hosts, but
// the cache is one of our own services (infrastructure-fetch-cache.0exec.com),
// so egress.Proxy sends it direct; only a cache outside our domains would use
// the service's configured egress proxy.
func cacheProxyForURL(cacheURL string) func(*http.Request) (*url.URL, error) {
	u, err := url.Parse(cacheURL)
	if err == nil && strings.EqualFold(u.Scheme, "https") {
		return egress.Proxy
	}
	return nil
}

// NewClient returns a Client wired with sensible defaults. Reads
// FLEET_FETCH_SOURCE, FLEET_FETCH_CACHE_URL and either
// FLEET_FETCH_CACHE_API_KEY or the protected FLEET_FETCH_CACHE_API_KEY_FILE
// path when corresponding options aren't given. Explicit options override
// environment defaults.
func NewClient(opts ...Option) *Client {
	c := &Client{
		timeout: 15 * time.Second,
	}
	switch source := strings.ToLower(strings.TrimSpace(os.Getenv(EnvSource))); source {
	case "", "live":
		c.source = SourceLive
	default:
		c.source = Source(source)
	}
	for _, o := range opts {
		o(c)
	}
	if c.cacheURL == "" {
		if env := os.Getenv(EnvCacheURL); env != "" {
			c.cacheURL = env
		} else {
			c.cacheURL = DefaultURL
		}
	}
	// "http://cache:18205/" would make every request go to "//fetch", which the
	// cache's ServeMux answers with a redirect, and the cache client follows none.
	c.cacheURL = strings.TrimRight(c.cacheURL, "/")
	if c.maxBodyBytes == 0 {
		c.maxBodyBytes = bodyLimitFromEnv()
	}
	if c.apiKey == "" {
		c.apiKey = os.Getenv(EnvAPIKey)
	}
	if c.apiKey == "" {
		if keyPath := os.Getenv(EnvAPIKeyFile); keyPath != "" {
			keyBytes, err := os.ReadFile(keyPath)
			if err != nil {
				c.apiKeyErr = fmt.Errorf("fleetfetch: read API key file: %w", err)
			} else {
				c.apiKey = strings.TrimSpace(string(keyBytes))
				if c.apiKey == "" {
					c.apiKeyErr = errors.New("fleetfetch: API key file is empty")
				} else {
					c.attachAPIKeyFile(keyPath)
				}
			}
		}
	}
	if c.cacheClient == nil {
		// Keep Docker-network cache hops off the proxy, which cannot resolve
		// internal service DNS. Cross-host callers configure the public HTTPS
		// endpoint and proxy_egress, so that hop uses ProxyFromEnvironment.
		c.cacheClient = &http.Client{
			Transport: graph.RoundTripper(&http.Transport{Proxy: cacheProxyForURL(c.cacheURL)}),
			Timeout:   c.timeout,
			// Never follow a redirect the cache relays. net/http would send
			// X-API-Key, X-Spiffe-Jwt, X-Fleet-Caller and X-FF-Forward-* to
			// the Location host, from here, around the cache and the fallback
			// client. fetchSource handles the 3xx (isFollowedRedirect).
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if c.fallback == nil {
		// A fleetfetch fallback must never resolve safehttp's process-wide
		// fetch-cache delegate: doing so re-enters this Client when the cache
		// is unavailable or rejects a request. directFetch also stamps the
		// per-request context opt-out so caller-provided safehttp fallbacks get
		// the same protection.
		c.fallback = safehttp.NewClient(
			safehttp.WithTimeout(c.timeout),
			safehttp.WithoutFetchCache(),
			safehttp.WithProxyConnectResponseHook(func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
				return proxyConnectResponseError(resp)
			}),
		)
	}
	return c
}

// parseNetworkLog decodes the X-FetchCache-Network header value (a JSON
// array) into []NetworkEntry. Returns nil for an empty/absent header or
// invalid JSON — the network log is advisory telemetry, so a malformed
// header must never fail the caller's fetch (they still have the DOM).
func parseNetworkLog(raw string) []NetworkEntry {
	if raw == "" || raw == "[]" {
		return nil
	}
	var entries []NetworkEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	return entries
}

// Stats returns a snapshot of the client's lifetime counters. Useful
// for /metrics exposition or debug endpoints.
type Stats struct {
	Hits      int64
	Misses    int64
	Fallbacks int64
	Timeouts  int64
	Errors    int64
	// Truncated counts responses whose body was cut at the limit.
	Truncated int64
}

// isTimeout reports whether err represents a deadline/timeout (as
// opposed to a connection-level transport failure). Used to tell a
// slow-but-reachable cache apart from a dead one.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// mergeHeaders returns base ∪ overlay with overlay overriding base on
// per-name collisions. Either side may be nil. Returned map is safe
// for the caller to mutate.
func mergeHeaders(base, overlay http.Header) http.Header {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := http.Header{}
	for k, vs := range base {
		out[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
	}
	for k, vs := range overlay {
		out[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
	}
	return out
}

// proxyConnectResponseError classifies only Webshare's explicit target-policy
// denial. Status alone is insufficient because other proxies may use 403 for
// their own authentication or policy failures.
func proxyConnectResponseError(resp *http.Response) error {
	if resp != nil && resp.StatusCode == http.StatusForbidden &&
		strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Webshare-Reason")), "client_connect_forbidden_host") {
		return ErrProxyConnectForbidden
	}
	return nil
}
