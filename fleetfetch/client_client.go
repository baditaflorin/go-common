package fleetfetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/baditaflorin/go-common/credfile"
	"github.com/baditaflorin/go-common/header"
	"github.com/baditaflorin/go-common/loadshed"
	"github.com/baditaflorin/go-common/safehttp"
)

// Client wraps the HTTP plumbing for talking to the fleet fetch cache,
// with transparent fallback to a SSRF-safe direct fetch when the cache
// is unreachable. Safe for concurrent use.
type Client struct {
	cacheURL  string
	apiKey    string
	apiKeyErr error
	// apiKeySrc is set when the key came from FLEET_FETCH_CACHE_API_KEY_FILE:
	// every request then sends the file's current key (package credfile), so
	// a renewed key is used without a restart.
	apiKeySrc *credfile.Source
	// identity, when set, adds a JWT-SVID next to the key (identity.go). Nil:
	// the process default (SetDefaultIdentity), else nothing.
	identity       *identity
	cacheClient    *http.Client // HTTP client used to talk to the cache itself
	fallback       *http.Client // SSRF-safe client used when cache is down
	timeout        time.Duration
	render         string // "" | "js" | "html"; forwarded as ?render=<mode>
	source         Source // "" (live) | "commoncrawl"; forwarded as ?source=<source>
	sourceExplicit bool   // true when WithSource pins this client over request context

	// caller is the X-Fleet-Caller value this client sends to the cache,
	// identifying the calling service so downstream renderers (go-js-proxy)
	// can attribute render load per-enricher. Empty = fall back to the
	// process default (SetDefaultCaller) then env; see resolveCaller.
	caller string

	// maxBodyBytes bounds the bytes retained from a response body: positive is
	// the limit, unboundedBody (negative) none, and zero "not set", which NewClient
	// resolves from EnvMaxBodyBytes or DefaultMaxBodyBytes (body_limit.go).
	maxBodyBytes int64

	// defaultHeaders are sent on every Get; per-request headers passed
	// to GetWithHeaders are merged on top (per-request wins).
	defaultHeaders http.Header

	// fallbackOnTimeout controls what happens when the cache is
	// reachable but too slow (the request to the cache exceeds
	// `timeout`). Default false: a slow cache is NOT treated like a
	// dead one — we surface ErrCacheTimeout instead of direct-fetching
	// the same (likely-slow) origin and bypassing the cache's
	// singleflight. Set true via WithFallbackOnTimeout to opt into
	// best-effort direct fetch on timeout.
	fallbackOnTimeout bool

	// gatewayRateLimit is opt-in: only the dedicated gateway route with a
	// trusted admission marker may suppress the historical direct fallback.
	gatewayRateLimit bool

	// noCache, when set via WithoutCache, makes every Get bypass the
	// fetch cache entirely and go straight to the SSRF-safe, proxy-aware
	// direct fetch (the same path directFetch uses). For callers that
	// probe speculative / one-shot URLs not worth caching — they
	// shouldn't pay the cache round-trip OR pollute the shared cache
	// (and its singleflight) with throwaway lookups.
	noCache bool

	// Counters for observability. Exposed via Stats().
	hits      atomic.Int64
	misses    atomic.Int64
	fallbacks atomic.Int64
	timeouts  atomic.Int64
	errs      atomic.Int64
	truncated atomic.Int64

	// authRejected is a per-client circuit opened by a cache-side 401/403.
	// Retrying the same credentials on every origin request can only hammer
	// the cache. A key from WithAPIKey or the env var is immutable, so for it
	// the circuit stays open for the life of the client (a new client,
	// normally a process restart after credential rotation, starts closed).
	// A file-backed key closes it again as soon as the file holds another key
	// (authRejectedGen is the credfile generation that was refused).
	authRejected    atomic.Int32
	authRejectedGen atomic.Uint64
}

// Get fetches targetURL through the cache. Genuine cache-service/network
// failures fall back to a direct SSRF-safe fetch. Cached upstream failures
// are returned as-is, and typed load shedding for rendered modes returns
// ErrRenderBusy rather than silently substituting unrendered bytes.
func (c *Client) Get(ctx context.Context, targetURL string) (*Response, error) {
	return c.fetch(ctx, targetURL, 0, nil, c.render)
}

// GetWithMaxAge is Get with an explicit max-age override (in seconds
// on the wire). maxAge=0 = use cache default (60s).
func (c *Client) GetWithMaxAge(ctx context.Context, targetURL string, maxAge time.Duration) (*Response, error) {
	return c.fetch(ctx, targetURL, maxAge, nil, c.render)
}

// GetWithHeaders is Get with per-request headers forwarded to the
// upstream fetch. Headers are sent to the cache prefixed with
// ForwardHeaderPrefix; the cache strips the prefix, attaches them to
// the upstream request, and includes them in the cache key so
// requests with different header sets don't share an entry.
//
// Default headers configured via WithDefaultHeaders are merged in
// first; per-request headers win on collisions. Pass nil to get the
// same behavior as Get.
func (c *Client) GetWithHeaders(ctx context.Context, targetURL string, headers http.Header) (*Response, error) {
	return c.fetch(ctx, targetURL, 0, headers, c.render)
}

// GetRendered fetches targetURL with a per-call render override. Pass
// RenderJS / RenderHTML / RenderDefault. Useful when the client-wide
// default doesn't fit a particular call (e.g. a JS-rendering client
// that needs a single cheap default-mode lookup).
func (c *Client) GetRendered(ctx context.Context, targetURL string, mode string) (*Response, error) {
	return c.fetch(ctx, targetURL, 0, nil, mode)
}

// GetFromSource fetches a URL from the selected source with default rendering.
func (c *Client) GetFromSource(ctx context.Context, targetURL string, source Source) (*Response, error) {
	return c.fetchSource(ctx, targetURL, 0, nil, RenderDefault, source)
}

// FetchNetwork fetches targetURL with render=js-network and returns the
// rendered DOM (Response.Body) together with the page's outbound network
// request log parsed from the X-FetchCache-Network header. One render per
// (url, js-network) is shared fleet-wide via the cache, so the FIRST caller
// of a given domain pays the cold-render cost (up to ~60s) and every
// subsequent caller gets a cache hit (~ms) with the same log replayed.
//
// This is the consumer-facing API for request-fingerprint detection: a
// detector calls FetchNetwork(domain) and walks the returned []NetworkEntry
// URLs for tool signatures (GA /g/collect, api.segment.io, *.ingest.sentry.io).
//
// The returned slice is nil (not an error) when the cache served a
// non-network shape — e.g. an older cache that doesn't honor js-network, or
// a fallback to a DOM-only renderer when go-js-proxy-network was unhealthy.
// Callers should treat a nil/empty log as "no network signal available",
// not as a hard failure (the DOM in Response.Body is still usable). Inspect
// Response.Render / Response.Via to tell whether the network renderer
// actually served the request.
//
// On cache-unreachable fallback (Response.ViaFallback == true) there is no
// network log — the direct SSRF fetch can't capture one — so the slice is
// nil. The error is non-nil only on a genuine fetch failure.
func (c *Client) FetchNetwork(ctx context.Context, targetURL string) (*Response, []NetworkEntry, error) {
	resp, err := c.fetch(ctx, targetURL, 0, nil, RenderJSNetwork)
	if err != nil {
		return resp, nil, err
	}
	return resp, parseNetworkLog(resp.Header.Get(NetworkHeader)), nil
}

// fetch is the shared implementation behind Get/GetWithMaxAge/GetWithHeaders.
func (c *Client) fetch(ctx context.Context, targetURL string, maxAge time.Duration, perReqHeaders http.Header, render string) (fetchRes *Response, retErr error) {
	return c.fetchSource(ctx, targetURL, maxAge, perReqHeaders, render, c.SourceForRequest(ctx))
}

// SourceForRequest returns the source this client will use for ctx, applying
// explicit client configuration before a request-scoped override and the
// environment-derived default. It lets adapters preserve source-specific
// failure semantics without duplicating fleetfetch's precedence rules.
func (c *Client) SourceForRequest(ctx context.Context) Source {
	if c == nil {
		return SourceLive
	}
	// An explicitly requested private archive must never be overridden by a
	// client pinned to live; doing so could contact the origin unexpectedly.
	if requestSource, ok := RequestSourceFromContext(ctx); ok && requestSource == SourceCaptureStore {
		return requestSource
	}
	if !c.sourceExplicit {
		if requestSource, ok := RequestSourceFromContext(ctx); ok {
			return requestSource
		}
	}
	return c.source
}

func (c *Client) fetchSource(ctx context.Context, targetURL string, maxAge time.Duration, perReqHeaders http.Header, render string, source Source) (fetchRes *Response, retErr error) {
	if targetURL == "" {
		return nil, errors.New("fleetfetch: empty target url")
	}
	if source != SourceLive && source != SourceCommonCrawl && source != SourceCaptureStore {
		return nil, fmt.Errorf("fleetfetch: unsupported source %q", source)
	}
	if source == SourceCommonCrawl && render != RenderDefault {
		return nil, errors.New("fleetfetch: Common Crawl cannot be combined with live render modes")
	}
	if CaptureSharedFromContext(ctx) && (source != SourceLive || c.noCache) {
		return nil, errors.New("fleetfetch: shared capture requires a live fetch-cache request")
	}
	fleetCorpus := FleetCaptureCorpusFromContext(ctx)
	if fleetCorpus && source != SourceCaptureStore && !CaptureSharedFromContext(ctx) {
		return nil, errors.New("fleetfetch: fleet corpus requires capture-store or shared capture")
	}
	start := time.Now()
	// idOutcome is what the identity path did for the last cache request of this
	// call ("" when it is not enabled), reported as Event.Identity.
	var idOutcome string
	defer func() {
		ev := Event{Host: hostOf(targetURL), Duration: time.Since(start), Identity: idOutcome}
		if fetchRes != nil && fetchRes.Truncated {
			ev.Truncated = true
			c.truncated.Add(1)
			noteTruncated(ev.Host, c.bodyLimit())
		}
		switch {
		// WithoutCache clients never touch the cache — tag their direct
		// fetches distinctly so they don't read as cache hits/errors on a
		// cache dashboard. "direct" = the direct fetch returned a response;
		// "direct_error" = the direct fetch itself failed (DNS / transport /
		// timeout to origin, common when probing speculative URLs).
		case c.noCache && retErr != nil:
			ev.Result = "direct_error"
		case c.noCache:
			ev.Result = "direct"
			if fetchRes != nil {
				ev.Status = fetchRes.Status
			}
		case errors.Is(retErr, ErrCacheTimeout):
			ev.Result = "timeout"
		case errors.Is(retErr, ErrRenderBusy):
			ev.Result = "busy"
			ev.Status = http.StatusServiceUnavailable
		case retErr != nil:
			ev.Result = "error"
		case fetchRes == nil:
			ev.Result = "error"
		case fetchRes.ViaFallback:
			ev.Result = "fallback"
			ev.Status = fetchRes.Status
		case fetchRes.Hit:
			ev.Result = "hit"
			ev.Status = fetchRes.Status
			ev.AgeSeconds = fetchRes.AgeSeconds
		default:
			ev.Result = "miss"
			ev.Status = fetchRes.Status
		}
		emit(ev)
	}()
	merged := mergeHeaders(c.defaultHeaders, perReqHeaders)
	// The server loop marker controls the cache request itself. Keeping it
	// out of merged prevents both public-header leakage and a unique
	// X-FF-Forward-* cache-key cohort for delegated requests.
	cacheHop := merged.Get(fetchCacheHopHeader)
	merged.Del(fetchCacheHopHeader)

	// WithoutCache: never touch the cache — fetch direct via the
	// proxy-aware fallback client. Emits result="direct" / "direct_error"
	// (NOT "fallback"/"error") so a cache dashboard never misreads these
	// by-design direct probes as cache traffic. ViaFallback stays true on
	// the Response (the body came via the direct path). Keeps these
	// throwaway probes out of the cache and its singleflight entirely.
	if c.noCache && source != SourceLive {
		return nil, errors.New("fleetfetch: archive source requires the fetch cache")
	}
	if c.noCache {
		return c.directFetch(ctx, targetURL, merged, nil)
	}
	// An explicitly requested capture also requires the cache. Falling back
	// directly would return a successful page without even attempting retention.
	archiveOnly := source != SourceLive || CaptureSharedFromContext(ctx)
	if c.apiKeyErr != nil {
		c.errs.Add(1)
		return nil, c.apiKeyErr
	}

	// Authentication failures are configuration failures, not cache
	// availability failures. Once this client has seen a 401/403, fail fast
	// without repeatedly presenting the same immutable credential. The
	// safehttp process-wide delegate treats this error as a signal to use its
	// own direct transport, while direct fleetfetch callers get a typed error
	// that makes the bad configuration visible.
	apiKey, keyGen := c.currentAPIKey()
	if status := int(c.authRejected.Load()); status != 0 {
		if c.apiKeySrc == nil || keyGen == c.authRejectedGen.Load() {
			c.errs.Add(1)
			return nil, &CacheAuthError{StatusCode: status, CircuitOpen: true}
		}
		// The key file has changed since the cache refused it: try the new key.
		c.authRejected.CompareAndSwap(int32(status), 0)
	}

	q := url.Values{}
	q.Set("url", targetURL)
	if maxAge > 0 {
		q.Set("max_age", strconv.FormatInt(int64(maxAge.Seconds()), 10))
	}
	if render != "" {
		// Older caches (<v0.2) ignore unknown query params, so this is
		// always safe to send — they'll just serve the default shape.
		q.Set("render", render)
	}
	if source != SourceLive {
		q.Set("source", string(source))
	}
	if fleetCorpus && source == SourceCaptureStore {
		q.Set("source", "fleet-capture-store")
	}
	if CaptureSharedFromContext(ctx) && source == SourceLive {
		q.Set("capture", "shared")
		if fleetCorpus {
			q.Set("capture", "fleet-shared")
		}
	}
	reqURL := c.cacheURL + "/fetch?" + q.Encode()

	cctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var (
		resp      *http.Response
		body      []byte
		truncated bool
		fetchedAt string
	)
	defer func() {
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, reqURL, nil)
		if err != nil {
			if archiveOnly {
				c.errs.Add(1)
				return nil, fmt.Errorf("fleetfetch: Common Crawl cache request: %w", err)
			}
			c.errs.Add(1)
			return nil, fmt.Errorf("fleetfetch: build cache request: %w", err)
		}
		if apiKey != "" {
			req.Header.Set(header.APIKey, apiKey)
		}
		// DUAL MODE: a JWT-SVID next to the key, never instead of it (identity.go).
		if id := c.currentIdentity(); id != nil {
			if tok := id.jwt(cctx); tok != "" {
				req.Header.Set(SPIFFEJWTHeader, tok)
				idOutcome = IdentitySPIFFE
			} else {
				idOutcome = IdentityUnavailable
			}
		}
		// Identify the calling service to the cache so it can forward
		// X-Fleet-Caller to go-js-proxy / go-html-proxy for per-enricher load
		// attribution. Set ONLY on the internal cache request — never on the
		// direct-to-origin fallback (directFetch), which would leak an internal
		// header to a public site. Empty caller → header omitted (no regression).
		if caller := c.resolveCaller(); caller != "" {
			req.Header.Set(header.FleetCaller, caller)
		}
		if cacheHop != "" {
			req.Header.Set(fetchCacheHopHeader, cacheHop)
		}
		for name, vals := range merged {
			for _, v := range vals {
				req.Header.Add(ForwardHeaderPrefix+name, v)
			}
		}

		resp, err = c.cacheClient.Do(req)
		if err != nil {
			// Caller's own context expired/cancelled — they gave up.
			// Don't fall back or direct-fetch; just propagate.
			if ctx.Err() != nil {
				c.errs.Add(1)
				return nil, fmt.Errorf("fleetfetch: caller context done: %w", ctx.Err())
			}
			if archiveOnly {
				c.errs.Add(1)
				return nil, fmt.Errorf("fleetfetch: Common Crawl cache unavailable: %w", err)
			}
			// Cache reachable but slow (our per-request deadline fired, not
			// a transport failure). A direct fetch of the same origin would
			// hit the same latency and bypass singleflight, so by default
			// we surface a timeout instead of bypassing the cache.
			if isTimeout(err) {
				c.timeouts.Add(1)
				if archiveOnly {
					c.errs.Add(1)
					return nil, fmt.Errorf("fleetfetch: Common Crawl cache timeout: %w", err)
				}
				if !c.fallbackOnTimeout {
					c.errs.Add(1)
					return nil, fmt.Errorf("%w: %v", ErrCacheTimeout, err)
				}
				return c.directFetch(ctx, targetURL, merged, fmt.Errorf("cache timeout: %w", err))
			}
			// Genuine transport failure (refused / DNS / no route): the
			// cache is unreachable, so a direct fetch is the right
			// degradation.
			return c.directFetch(ctx, targetURL, merged, fmt.Errorf("cache transport: %w", err))
		}
		body, truncated, err = c.readBody(resp.Body)
		if err != nil {
			if archiveOnly {
				c.errs.Add(1)
				return nil, fmt.Errorf("fleetfetch: Common Crawl cache body: %w", err)
			}
			return c.directFetch(ctx, targetURL, merged, fmt.Errorf("cache body: %w", err))
		}

		// A fetched-at marker means the cache is replaying an origin result,
		// including a negative-cached 5xx. Preserve it exactly; direct-fetching
		// here defeats negative caching and multiplies origin load per caller.
		fetchedAt = resp.Header.Get("X-FetchCache-Fetched-At")
		if fleetCorpus && resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-FetchCache-Capture-Corpus-Error") == "denied" {
			c.errs.Add(1)
			return nil, errors.New("fleetfetch: fleet corpus access denied")
		}
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && fetchedAt == "" {
			// A file-backed key that the cache does not know may just have been
			// renewed: read the file once more and, if it holds another key, send
			// the request once more with it. Never a second time.
			if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.apiKeySrc != nil {
				if _, changed := c.apiKeySrc.Rejected(apiKey); changed {
					_ = resp.Body.Close()
					apiKey, keyGen = c.apiKeySrc.Current()
					continue
				}
			}
			c.authRejectedGen.Store(keyGen)
			c.authRejected.CompareAndSwap(0, int32(resp.StatusCode))
			c.errs.Add(1)
			return nil, &CacheAuthError{StatusCode: resp.StatusCode}
		}
		break
	}
	// The cache relayed a redirect: one its renderer stopped at (go-html-proxy
	// returns the last 3xx of a long chain), or one of its own. cacheClient does
	// not follow it (NewClient), and it is not the page either, so it takes the
	// path of any other answer the cache could not complete: the direct
	// fallback (an error with a fallback client that refuses direct egress),
	// and never a live fetch for an archive-only request (Common Crawl, Capture
	// Store, shared capture). A 3xx net/http would not have followed (a 304, any
	// 3xx without a Location) is the response, as before.
	if isFollowedRedirect(resp) {
		if archiveOnly {
			c.errs.Add(1)
			return nil, fmt.Errorf("fleetfetch: %s cache relayed redirect %d, not followed", archiveRequestLabel(source, CaptureSharedFromContext(ctx)), resp.StatusCode)
		}
		return c.directFetch(ctx, targetURL, merged, fmt.Errorf("cache relayed redirect %d, not followed", resp.StatusCode))
	}
	if resp.StatusCode >= 500 && fetchedAt == "" {
		if archiveOnly {
			c.errs.Add(1)
			if CaptureSharedFromContext(ctx) {
				return nil, errors.New("fleetfetch: shared capture service unavailable")
			}
			if resp.StatusCode == http.StatusServiceUnavailable {
				return nil, &ArchiveUnavailableError{StatusCode: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After"), Source: source}
			}
			return nil, fmt.Errorf("fleetfetch: %s cache status %d", archiveRequestLabel(source, CaptureSharedFromContext(ctx)), resp.StatusCode)
		}
		if message, shed := loadshed.DecodeShed(resp.StatusCode, body); shed {
			busyErr := &RenderBusyError{
				StatusCode: resp.StatusCode,
				RetryAfter: resp.Header.Get("Retry-After"),
				Message:    message,
			}
			// A static/default fetch can degrade to a semantically equivalent
			// direct request. Rendered modes cannot: doing so silently replaces
			// post-JS evidence with raw HTML and creates unshared origin work.
			if render != RenderDefault {
				c.errs.Add(1)
				return nil, busyErr
			}
			return c.directFetch(ctx, targetURL, merged, busyErr)
		}
		// Preserve the historical fallback for genuine cache-service 5xx
		// responses that are neither origin replay nor typed load shedding.
		return c.directFetch(ctx, targetURL, merged, fmt.Errorf("cache status %d", resp.StatusCode))
	}
	// A dedicated gateway admission refusal is not an origin response and must
	// not turn into unshared direct-origin work for opted-in consumers.
	markers := resp.Header.Values("X-Fleet-Cache-Admission")
	if c.gatewayRateLimit && resp.StatusCode == http.StatusTooManyRequests && fetchedAt == "" {
		retryAfter := ""
		if values := resp.Header.Values("Retry-After"); len(markers) == 1 && markers[0] == "rate-limited" && len(values) == 1 {
			if delay, ok := gatewayRetryDelay(values[0], time.Now()); ok {
				retryAfter = values[0]
				if delay > 5*time.Minute {
					retryAfter = "300"
				}
			}
		}
		c.errs.Add(1)
		return nil, &GatewayRateLimitError{RetryAfter: retryAfter}
	}
	// Cache returned a 4xx but the response has no X-FetchCache-*
	// headers → the cache itself rejected us (auth, malformed input,
	// rate limit), not an upstream-passed 4xx. Fall back so the
	// producer still gets a real response.
	if fleetCorpus && resp.Header.Get("X-FetchCache-Capture-Corpus") != "fleet" {
		c.errs.Add(1)
		return nil, errors.New("fleetfetch: fleet corpus receipt missing")
	}
	archiveMiss := source == SourceCaptureStore && resp.StatusCode == http.StatusNotFound && resp.Header.Get("X-CaptureStore-Capture-Found") == "false" && resp.Header.Get("X-FetchCache-Source") == string(SourceCaptureStore)
	if resp.StatusCode >= 400 && fetchedAt == "" && !archiveMiss {
		if archiveOnly {
			c.errs.Add(1)
			return nil, fmt.Errorf("fleetfetch: %s cache rejected with status %d", archiveRequestLabel(source, CaptureSharedFromContext(ctx)), resp.StatusCode)
		}
		return c.directFetch(ctx, targetURL, merged, fmt.Errorf("cache rejected with status %d (no X-FetchCache headers)", resp.StatusCode))
	}
	if CaptureSharedFromContext(ctx) && (resp.Header.Get("X-FetchCache-Capture-Outcome") != "stored" || resp.Header.Get("X-FetchCache-Capture-ID") == "") {
		c.errs.Add(1)
		return nil, errors.New("fleetfetch: requested shared capture was not stored")
	}

	out := &Response{
		Status:    resp.StatusCode,
		Header:    resp.Header.Clone(),
		Body:      body,
		Truncated: truncated,
		FinalURL:  resp.Header.Get("X-FetchCache-Final-Url"),
	}
	out.Hit, _ = strconv.ParseBool(resp.Header.Get("X-FetchCache-Hit"))
	if v := resp.Header.Get("X-FetchCache-Age-Seconds"); v != "" {
		out.AgeSeconds, _ = strconv.Atoi(v)
	}
	if v := resp.Header.Get("X-FetchCache-Upstream-Ms"); v != "" {
		out.UpstreamMS, _ = strconv.ParseInt(v, 10, 64)
	}
	if fetchedAt != "" {
		out.FetchedAt, _ = time.Parse(time.RFC3339, fetchedAt)
	}
	out.Render = resp.Header.Get("X-FetchCache-Render")
	out.Via = resp.Header.Get("X-FetchCache-Via")
	if out.FinalURL == "" {
		out.FinalURL = targetURL
	}

	if out.Hit {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
	return out, nil
}

// directFetch is the fallback path when the cache is unreachable.
// Uses the SSRF-safe fallback client to fetch targetURL directly
// from origin. Returns a Response with ViaFallback=true.
//
// Deliberately opens its OWN fresh c.timeout window rather than
// sharing whatever remains of the ctx passed into fetch — a call that
// times out against the cache and then falls back here can cost up to
// 2×c.timeout in total. See the WithTimeout doc comment in
// client_with.go for the full rationale and the two existing tests
// that pin this as intended, not a bug.
func (c *Client) directFetch(ctx context.Context, targetURL string, headers http.Header, cacheErr error) (*Response, error) {
	c.fallbacks.Add(1)

	fctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	// This is already the cache's degradation path. A normal safehttp client
	// resolves the process-wide fetch delegate at RoundTrip time, so without
	// this request-level opt-out it can route straight back into this same
	// fleetfetch client (cache rejects -> fallback -> delegate -> cache ...).
	// Keep the guard even though NewClient's built-in fallback also opts out:
	// callers may supply an ordinary safehttp client via WithFallbackClient.
	fctx = safehttp.WithoutFetchCacheContext(fctx)

	req, err := http.NewRequestWithContext(fctx, http.MethodGet, targetURL, nil)
	if err != nil {
		c.errs.Add(1)
		return nil, fmt.Errorf("fleetfetch: fallback build (cache=%v): %w", cacheErr, err)
	}
	for name, vals := range headers {
		for _, v := range vals {
			req.Header.Add(name, v)
		}
	}
	resp, err := c.fallback.Do(req)
	if err != nil {
		c.errs.Add(1)
		if isProxyConnectForbidden(err) {
			return nil, &ProxyConnectForbiddenError{}
		}
		return nil, fmt.Errorf("fleetfetch: fallback transport (cache=%v): %w", cacheErr, err)
	}
	defer resp.Body.Close()

	body, truncated, err := c.readBody(resp.Body)
	if err != nil {
		c.errs.Add(1)
		return nil, fmt.Errorf("fleetfetch: fallback body (cache=%v): %w", cacheErr, err)
	}

	final := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
	}
	return &Response{
		Status:      resp.StatusCode,
		Header:      resp.Header.Clone(),
		Body:        body,
		Truncated:   truncated,
		FinalURL:    final,
		Hit:         false,
		ViaFallback: true,
		FetchedAt:   time.Now().UTC(),
	}, nil
}

func (c *Client) Stats() Stats {
	return Stats{
		Hits:      c.hits.Load(),
		Misses:    c.misses.Load(),
		Fallbacks: c.fallbacks.Load(),
		Timeouts:  c.timeouts.Load(),
		Errors:    c.errs.Load(),
		Truncated: c.truncated.Load(),
	}
}

// isFollowedRedirect reports whether net/http's client would have followed
// resp had CheckRedirect allowed it: 301, 302, 303, 307 or 308 with a Location.
// The Location is not looked at further: whatever host it names, following it
// would carry this client's credentials there.
func isFollowedRedirect(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return resp.Header.Get("Location") != ""
	}
	return false
}

// isProxyConnectForbidden recognizes only the HTTP proxy CONNECT 403 shape or
// Webshare's explicit target-policy reason. An ordinary origin 403 response is
// returned as Response.Status and never classified through this error path.
func isProxyConnectForbidden(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrProxyConnectForbidden)
}

// currentAPIKey is the key the next cache request sends and, for a
// file-backed key, its credfile generation (0 otherwise).
func (c *Client) currentAPIKey() (string, uint64) {
	if c.apiKeySrc != nil {
		return c.apiKeySrc.Current()
	}
	return c.apiKey, 0
}

// archiveRequestLabel describes the actual requested policy in diagnostics.
func archiveRequestLabel(source Source, shared bool) string {
	if shared {
		return "shared capture"
	}
	if source == SourceCaptureStore {
		return "Capture Store"
	}
	return "Common Crawl"
}
