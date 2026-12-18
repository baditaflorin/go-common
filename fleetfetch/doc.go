// Package fleetfetch is the canonical caller-side client for
// go-infrastructure-fetch-cache.0exec.com — the fleet-wide HTTP fetch
// cache. Use it from any producer that fetches a user-supplied URL
// for analysis (HTML scrapers, structured-data extractors, tech
// fingerprinters, etc.).
//
// Without fleetfetch, every producer in a domainscope-style fanout
// does its own HTTPS fetch of the target URL — 20 producers per
// categorize request = 20× redundant upstream traffic, 20 slightly-
// different snapshots of the page, and 20× chances of being blocked
// or rate-limited by the origin.
//
// With fleetfetch, the first producer to ask for a given URL triggers
// one upstream fetch via the cache; the other 19 receive the same
// cached bytes microseconds later (singleflight collapse on the cache
// side). All 20 producers analyze identical bytes. Origin sees one
// request from the fleet, not twenty.
//
// # Drop-in usage for HTML-fetching producers
//
// Before (each producer does its own fetch):
//
//	client := safehttp.NewClient(
//	    safehttp.WithTimeout(10*time.Second),
//	    safehttp.WithUserAgent(ua.Build(ServiceID, Version)),
//	)
//	resp, err := client.Get(ctx, url)
//
// After (producer routes through the shared cache):
//
//	client := fleetfetch.NewClient(
//	    fleetfetch.WithAPIKey(os.Getenv("FLEET_API_KEY")),
//	)
//	r, err := client.Get(ctx, url)
//	// r.Body is the upstream body; r.Hit / r.AgeSeconds tell you
//	// whether you saved an upstream round-trip.
//
// # When NOT to use fleetfetch
//
//   - Authenticated fetches where the caller supplies session cookies or
//     auth headers (the cache can't safely share those between callers).
//   - Non-idempotent operations (POST, PUT, DELETE).
//   - Crawlers fetching one-shot unique URLs (cache hit rate = 0%).
//   - Live probe semantics where freshness < cache TTL matters
//     (port scans, http3 detection, live RBL lookups).
//
// For those, keep using safehttp directly.
//
// # Resilience
//
// If the cache itself returns an untyped 5xx, rejects the request (4xx with
// no X-FetchCache-* headers), or is unreachable at the transport level
// (connection refused / DNS / no route), fleetfetch transparently falls
// back to a direct safehttp.NewClient fetch (with SSRF guard intact). The
// caller sees that degradation through Response.ViaFallback and metric
// result="fallback". An upstream 5xx carrying X-FetchCache-Fetched-At is
// instead returned as-is so negative caching is not defeated.
//
// A redirect the cache relays (301, 302, 303, 307 or 308 with a Location,
// receipt or not) is never followed: net/http would carry the API key, the
// JWT-SVID, X-Fleet-Caller and the forwarded headers to the Location host.
// It takes the same direct fallback (an error for an archive-only source).
// Any other 3xx, such as a 304, is returned as the response.
//
// A canonical load_shed 503 is also distinct from an outage. Default/static
// fetches may degrade to equivalent direct bytes, but rendered modes return
// ErrRenderBusy (metric result="busy") with Retry-After preserved on the
// typed *RenderBusyError. This prevents a saturated renderer from causing
// one unshared direct origin request per waiting service and prevents raw
// HTML from being mistaken for post-JS evidence.
//
// WithGatewayRateLimit opts a client into treating any cache-side 429 without
// an origin receipt as ErrGatewayRateLimited, without direct fallback. A
// valid dedicated gateway marker permits a retry hint capped at five minutes;
// callers decide when to retry. Enable this only for an endpoint that strips
// the admission marker from upstream responses and preserves origin receipts.
//
// Archive-only cache-side 503 responses return ErrArchiveUnavailable and
// *ArchiveUnavailableError with Retry-After intact. They never fall back to a
// live origin, and the client does not automatically retry.
//
// A *slow* cache is treated differently from a *dead* one. When the
// request to the cache exceeds the client timeout — typically a cold
// miss while the cache fetches a slow origin — the default is NOT to
// fall back: direct-fetching the same slow origin would hit the same
// latency, bypass the cache's singleflight de-dup, and register as
// direct egress (proxy bypass). Instead Get returns ErrCacheTimeout
// (metric result="timeout"), which the caller can retry against a
// now-warming cache. Opt into best-effort direct fetch on timeout with
// WithFallbackOnTimeout when a body matters more than avoiding egress.
//
// # Response size
//
// A Client keeps at most DefaultMaxBodyBytes (32 MiB) of a response body, whichever
// path served it. A longer body is cut there and Response.Truncated is set; the
// fetch is not an error. WithMaxBodyBytes sets another limit, the environment
// variable FLEET_FETCH_MAX_BODY_BYTES changes it for clients that set none, and
// WithUnboundedBody (or the variable at 0) removes it, which is discouraged: the
// pages a scraper fetches are chosen by strangers, and one oversized response then
// takes all of a worker's memory.
//
// # Endpoint
//
// Default endpoint is http://go_infrastructure_fetch_cache:18205 —
// the cache container's Docker DNS name, reachable from containers on the
// same Docker network without the public gateway or an environment proxy.
// The configured service API key is still sent. The internal cache hop
// bypasses environment proxies and, when Fleet Graph is enabled with a
// writer key, is recorded as a service-to-service call.
//
// External callers (outside the fleet network) should override with
// the public gateway URL via env:
//
//	export FLEET_FETCH_CACHE_URL=https://infrastructure-fetch-cache.0exec.com
//	export FLEET_FETCH_CACHE_API_KEY_FILE=/run/secrets/fetch-cache-api-key
//
// Cross-host callers should use a service-scoped API key and the configured
// proxy_egress route. Internal callers also send the key required by the
// fetch-cache service's current access policy.
package fleetfetch
