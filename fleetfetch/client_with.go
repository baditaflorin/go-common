package fleetfetch

import (
	"net/http"
	"time"
)

// WithCacheURL overrides the cache endpoint. Default order:
// WithCacheURL → FLEET_FETCH_CACHE_URL env → DefaultURL. A trailing "/" is
// dropped. Give the exact URL: the client does not follow a redirect from it.
func WithCacheURL(u string) Option {
	return func(c *Client) { c.cacheURL = u }
}

// WithAPIKey sets the X-API-Key header sent to the cache. Default
// order: WithAPIKey → FLEET_FETCH_CACHE_API_KEY env →
// FLEET_FETCH_CACHE_API_KEY_FILE → none. Cross-host and public-gateway
// callers should use a service-scoped key from a protected secret source.
func WithAPIKey(k string) Option {
	return func(c *Client) { c.apiKey = k }
}

// WithTimeout sets the per-request timeout for both the cache-side
// call and the fallback direct fetch. Default 15s. This bounds how
// long a cold miss (where the cache fetches a slow origin) may take
// before the cache call is considered a timeout — set it generously
// enough that a normal cold-miss upstream fetch completes inside the
// cache call rather than tripping ErrCacheTimeout. See
// WithFallbackOnTimeout for the slow-cache behavior.
//
// Worst-case latency of a single Get/fetch call is up to 2×d, not d,
// when WithFallbackOnTimeout is also set: a slow cache call runs for
// the full d before directFetch takes over, and directFetch then
// opens its own fresh d-length window rather than sharing what's left
// of the caller's budget. This is deliberate — the cache attempt and
// the direct fallback are treated as two independent, fully-timed
// attempts, not one attempt split across a shared budget (see
// TestGet_CacheTimeout_FallsBackWhenOptedIn /
// TestNewHTTPClient_SlowCacheFallsBackNot502 in client_test.go, which
// pin this as intended behavior). Callers that wrap Get in their own
// ctx.WithTimeout — or derive a caller-side timeout constant from d —
// must budget for 2×d, not d, or they will see their own context
// expire mid-fallback and misread it as a fleetfetch bug. Confirmed
// live 2026-07-05/06 across multiple consumer services
// (go_domain_open_source_presence, go_domain_tech_eol_flagger,
// go_api_extractor, go_domain_mobile_app_resolver,
// go_seasonal_detector, go_cdn_detector) that each independently
// doubled their own timeout constants after hitting this.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) { c.timeout = d }
}

// WithMaxBodyBytes sets the most of a response body the client keeps, for both
// cache responses and direct fallback responses. Without it the limit is
// EnvMaxBodyBytes, else DefaultMaxBodyBytes (32 MiB). A longer body is cut at n
// bytes and Response.Truncated is set; the fetch is not turned into an error. A
// non-positive n is ignored (the limit stays the default): it used to mean
// "unlimited", which is now spelled WithUnboundedBody so that nobody gets it by
// passing an unset configuration value.
//
// A caller that wants to know a body was over its own limit can ask for n+1 bytes
// and compare len(Body) with n, as many do, or read Response.Truncated.
func WithMaxBodyBytes(n int64) Option {
	return func(c *Client) {
		if n > 0 {
			c.maxBodyBytes = n
		}
	}
}

// WithUnboundedBody removes the response-body limit for this client: every body is
// read whole, whatever its size. It is the explicit opt-out from
// DefaultMaxBodyBytes and discouraged. A scraping client reads pages that
// strangers choose, and one multi-gigabyte response then takes all of a worker's
// memory. Prefer WithMaxBodyBytes with the largest body the service can use. It
// overrides EnvMaxBodyBytes; the last of it and WithMaxBodyBytes wins.
func WithUnboundedBody() Option {
	return func(c *Client) { c.maxBodyBytes = unboundedBody }
}

// WithFallbackOnTimeout makes a slow cache (a cache request that
// exceeds the client timeout) fall back to a direct SSRF-safe fetch,
// the same as a dead cache. Off by default: a timeout usually means
// the cache is mid-fetch of a slow origin, so direct-fetching the same
// origin would hit the same latency AND bypass the cache's
// singleflight de-dup. Leaving this off keeps slow-cache events out of
// the "direct egress / proxy bypass" metric (they're reported as
// result="timeout", not result="fallback"). Turn it on only when a
// best-effort body matters more than avoiding redundant egress.
func WithFallbackOnTimeout() Option {
	return func(c *Client) { c.fallbackOnTimeout = true }
}

// WithGatewayRateLimit treats a cache-side 429 without an origin receipt as
// an admission error instead of doing an unshared direct fetch, even if its
// marker is missing or malformed. Retry hints are accepted only with the
// dedicated gateway marker. Enable only when the configured cache endpoint
// strips upstream admission markers and preserves origin-receipt headers.
func WithGatewayRateLimit() Option {
	return func(c *Client) { c.gatewayRateLimit = true }
}

// WithFallbackClient replaces the default safehttp-based fallback
// client. Provide your own if you need a custom user-agent / proxy /
// observability wrapper on the SSRF-safe path.
func WithFallbackClient(h *http.Client) Option {
	return func(c *Client) { c.fallback = h }
}

// WithRender pins the upstream renderer for every fetch issued by
// this client. Accepts "" (default, direct fetch), "js" (chromedp via
// go-js-proxy), or "html" (Webshare egress via go-html-proxy). When
// the cache's allow/deny policy refuses the requested mode for a given
// host, the cache silently downgrades to direct — the client can
// inspect Response.Header.Get("X-FetchCache-Render") to tell which
// mode actually served.
//
// Default unset → no ?render= query param sent → cache uses its
// pre-v0.2 direct path. Existing producers don't need any code change.
func WithRender(mode string) Option {
	return func(c *Client) { c.render = mode }
}

// Source selects the origin of response bytes, independently of Render mode.
// CommonCrawl returns archived HTTP captures and must never trigger live fallback.
type Source string

const (
	SourceLive         Source = ""
	SourceCommonCrawl  Source = "commoncrawl"
	SourceCaptureStore Source = "capture-store"
)

// WithSource selects live fetching (default) or a Common Crawl archive capture.
// It pins this client, overriding request-scoped source and FLEET_FETCH_SOURCE.
func WithSource(source Source) Option {
	return func(c *Client) {
		c.source = source
		c.sourceExplicit = true
	}
}

// WithCaller sets the X-Fleet-Caller header this client sends to the fetch
// cache, identifying the calling service so downstream renderers
// (go-js-proxy / go-html-proxy) can attribute render load per-enricher.
// Overrides the process default (SetDefaultCaller) and the env fallback.
// Most services need not set this: server.New seeds the default from
// AppName, which every fleetfetch client in the process then inherits.
func WithCaller(id string) Option {
	return func(c *Client) { c.caller = sanitizeCaller(id) }
}

// WithDefaultHeaders sets headers attached to every fetch issued by
// this client. Per-request headers passed to GetWithHeaders override
// these on a per-name basis. Common use: a fleet-wide User-Agent or
// Accept-Language. Values are forwarded through the cache (and
// therefore included in the cache key) so the cache won't conflate
// requests with different default headers.
func WithDefaultHeaders(h http.Header) Option {
	return func(c *Client) {
		if h == nil {
			c.defaultHeaders = nil
			return
		}
		c.defaultHeaders = h.Clone()
	}
}
