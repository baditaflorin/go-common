// Package proxysupplier resolves the upstream egress-proxy URL for outbound
// HTTP requests. It is the single source of truth for the proxy-supplier
// factory across the fleet: adding a new provider means adding one case here
// and bumping go-common; every consumer picks it up on the next dep bump.
//
// # Usage
//
//	s := proxysupplier.New()          // reads PROXY_SUPPLIER from env
//	client := proxysupplier.HTTPClient(s, 10*time.Second)
//	if client == nil {
//	    client = safehttp.NewClient(...)  // direct, SSRF-safe
//	}
//
// # Adding a new supplier
//
// 1. Add a case to [New] (or [NewFromConfig] if your service uses a struct config).
// 2. Implement [Supplier] — usually just a [urlSupplier] with the right URL.
// 3. Bump go-common; run fleet-runner update-dep.
//
// # PROXY_SUPPLIER values
//
//   - "plain_proxies" — PlainProxies DC; reads PROXY_HOST / PROXY_PORT /
//     PROXY_USERNAME / PROXY_PASSWORD
//   - "env"           — reads EXTERNAL_PROXY_URL, then falls back to
//     PROXY_HOST / PROXY_PORT / PROXY_PROTOCOL / PROXY_USERNAME / PROXY_PASSWORD
//   - "multi"         — weighted random across a pool; reads PROXY_URLS
//     (comma-separated list of proxy URLs) and optionally PROXY_WEIGHTS
//     (comma-separated integers, same length as PROXY_URLS; defaults to
//     equal weight). Each outbound request independently picks a proxy
//     proportional to its weight. Self-proxy entries are silently dropped.
//     Example:
//     PROXY_SUPPLIER=multi
//     PROXY_URLS=http://u:p@host1:1338,http://u:p@host2:80
//     PROXY_WEIGHTS=70,30
//   - "webshare_direct" — a single Webshare API-key catalog, optionally
//     narrowed with WEBSHARE_PLAN_ID; credentials are read from
//     WEBSHARE_API_KEY as before.
//   - "webshare_multi" — multiple named account-plan catalogs configured by
//     WEBSHARE_POOLS_FILE. The strict JSON file contains safe pool/account
//     labels, class, plan_id, api_key_file, and optional weight; API key
//     contents are read only from the referenced files. The compatibility
//     ProxyURL method selects DC pools only. Call WebsharePoolSelector for an
//     explicit class or named-pool selection, including residential pools.
//     Each pool also reads its plan's bandwidth quota from the Webshare account
//     API (WebshareQuotaPoll, on from EnvConfig unless WEBSHARE_QUOTA_POLL=off) and
//     reports it in WebsharePoolState.Bandwidth. WEBSHARE_POOL_PRIORITY and
//     WEBSHARE_POOL_RESERVE_GB rank the pools by it, and a pool whose proxy answers
//     402 (plan spent) is left for another one; see docs/webshare-multi-pools.md.
//   - "none" / ""     — direct connection (default)
//
// For explicit per-request provider routing, set PROXY_ROUTING_FILE and use
// NewRouteRouterFromEnv. This does not alter the Supplier default. Consumers
// resolve safe route candidates, enforce any route-specific budget, then select
// one exact RouteSelection. Residential selection requires an explicit caller
// permit and is never implied by request input alone.
//
// A self-proxy guard is always applied: if the resolved URL routes back to
// this host (loopback literal or own hostname), [noneSupplier] is returned
// to prevent proxy loops.
package proxysupplier

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/baditaflorin/go-common/graph"
)

// ErrProxyUnavailable means a required proxy supplier has no eligible proxy.
// Callers may retry when the supplier's pool has loaded or recovered.
var ErrProxyUnavailable = errors.New("proxysupplier: no eligible proxy available")

// Supplier resolves the upstream proxy URL for a single outbound request.
// ProxyURL returns "" for a direct (no-proxy) connection.
type Supplier interface {
	// Name returns the supplier identifier (e.g. "plain_proxies", "env", "none").
	Name() string
	// ProxyURL returns the full proxy URL string, or "" for direct.
	ProxyURL() string
}

// bypasser is an optional capability — Suppliers may implement it to expose
// NO_PROXY-style match rules. HTTPClient consults Bypass(host) before
// returning a proxy URL; if Bypass returns true the request goes direct.
type bypasser interface {
	Bypass(host string) bool
}

// keepAliver is an optional capability — Suppliers built via NewFromConfig
// with Config.KeepAliveEnabled implement it. HTTPClient consults it to
// decide the Transport's DisableKeepAlives setting; a Supplier that does
// not implement this interface (including any pre-existing custom Supplier
// implementation from before this interface existed) gets the original
// unconditional DisableKeepAlives: true behavior, unchanged.
type keepAliver interface {
	KeepAliveEnabled() bool
}

// ResultReporter is an optional capability -- currently implemented only
// by the webshare_direct supplier -- for callers that can judge a
// request's outcome at a level the HTTP transport itself cannot see. A
// transport-level success/failure signal (connection error vs not) can't
// tell "the exit IP got a 200 whose body was a rate limiter's challenge
// page" from a genuinely good response; only the caller inspecting that
// body can. Exported (unlike bypasser/keepAliver, which HTTPClient
// consults internally) because the reporting caller lives in the
// APPLICATION, not this package -- e.g. a search-scraping service that
// parses DDG's response body for bot-detection markers reports back here
// after the fact, in a different repo, well after HTTPClient's own
// Transport.Proxy call already picked and used the entry.
//
// Type-assert the Supplier ResolveSupplier()/NewFromConfig() returned:
//
//	if rr, ok := supplier.(proxysupplier.ResultReporter); ok {
//	    rr.MarkResult(addr, ok)
//	}
//
// addr is the plain host:port a caller recovers via
// httptrace.ClientTrace's GotConn/ConnectDone hooks reading
// conn.RemoteAddr() -- see webshareDirectSupplier.MarkResult's doc comment
// for why that, not ProxyURL()'s full credentialed URL, is the key.
type ResultReporter interface {
	MarkResult(addr string, ok bool)
}

// KeyedSupplier is an optional capability — currently implemented only by
// the webshare_direct supplier — for a caller that wants the SAME exit IP
// across several separate requests (session/domain affinity) instead of
// ProxyURL()'s per-call round-robin. Selection is deterministic: the same
// key always maps to the same proxy entry, as long as it stays eligible
// (see ResultReporter) and pool membership hasn't changed.
//
// HTTPClient consults this automatically via StickyKeyHeader — no need to
// type-assert in the common case. Type-assert directly only when building
// a Proxy func by hand instead of using HTTPClient:
//
//	if ks, ok := supplier.(proxysupplier.KeyedSupplier); ok {
//	    proxyURL := ks.ProxyURLForKey(key)
//	}
//
// This does NOT mean the same TCP connection is reused across those
// requests — HTTPClient still forces a fresh connection per request for
// suppliers that don't opt into KeepAliveEnabled (webshare_direct
// deliberately never does, see TestWebshareDirect_HTTPClientKeepsFreshConnectionPerRequest).
// Each request still pays its own connect/handshake cost; what's pinned is
// WHICH exit IP it lands on, not the socket.
type KeyedSupplier interface {
	ProxyURLForKey(key string) string
}

// PoolClass identifies the kind of Webshare pool selected by a caller.
// The default ProxyURL implementation of webshare_multi selects only DC
// pools; residential pools require an explicit class or pool-ID selection.
type PoolClass string

const (
	PoolClassDC          PoolClass = "dc"
	PoolClassResidential PoolClass = "residential"
)

// WebshareSelection is one exact Webshare proxy selection. Its public fields
// are safe operational labels; credentials, plan IDs, and the raw proxy URL
// are held privately and are never included in its formatted representation.
// Use ProxyURL only to build the request transport, and do not log its result.
type WebshareSelection struct {
	PoolID      string
	AccountID   string
	Class       PoolClass
	ASNNumber   int
	ASNName     string
	Subnet24    string
	CountryCode string

	owner    *webshareMultiSupplier
	pool     *webshareNamedPool
	entry    *webshareDirectEntry
	proxyURL string
	spentGen uint64 // the pool's 402 count when the selection was made
}

// String deliberately omits the credential-bearing proxy URL and entry
// pointer so ordinary structured logs do not expose secrets.
func (s WebshareSelection) String() string {
	return fmt.Sprintf("WebshareSelection{PoolID:%q AccountID:%q Class:%q}", s.PoolID, s.AccountID, s.Class)
}

func (s WebshareSelection) GoString() string { return s.String() }

// ProxyURL returns a copy of the credential-bearing URL for this selection.
// Callers should pass it directly to an HTTP transport and never log it.
func (s WebshareSelection) ProxyURL() (*url.URL, error) {
	if s.proxyURL == "" || s.owner == nil || s.pool == nil || s.entry == nil {
		return nil, ErrProxyUnavailable
	}
	u, err := url.Parse(s.proxyURL)
	if err != nil || u.Scheme != "http" || s.entry == nil || u.Host != s.entry.addr {
		return nil, ErrProxyUnavailable
	}
	return u, nil
}

// WebsharePoolInfo is the safe, non-secret health projection of a configured
// pool. Plan IDs, key paths, API credentials, and entry addresses are omitted.
type WebsharePoolInfo struct {
	PoolID     string
	AccountID  string
	Class      PoolClass
	Default    bool // true when WEBSHARE_DEFAULT_POOL_ID pins this DC pool
	Total      int
	Eligible   int
	InCooldown int
}

// WebsharePoolSelector provides explicit tier selection for callers that own
// retry policy. Excluding prior pool IDs prevents retrying the same account
// pool; residential pools are reached only when the caller explicitly asks.
type WebsharePoolSelector interface {
	SelectPool(class PoolClass, excludePoolIDs ...string) (WebshareSelection, error)
	SelectPoolID(poolID string) (WebshareSelection, error)
	MarkSelectionResult(selection WebshareSelection, ok bool)
	Pools() []WebsharePoolInfo
}

// WebshareDefaultSelector is the additive optional capability used by
// process-level egress adapters. It does not change WebsharePoolSelector's
// existing interface contract for consumers and test doubles.
type WebshareDefaultSelector interface {
	SelectDefaultPool() (WebshareSelection, error)
}

// WebshareASNExcludedSelector is an additive optional capability that allows
// retry callers to exclude previously challenged ASNs in addition to pool IDs.
type WebshareASNExcludedSelector interface {
	SelectPoolExcludingASNs(class PoolClass, excludePoolIDs []string, excludeASNs []int) (WebshareSelection, error)
	SelectPoolIDExcludingASNs(poolID string, excludeASNs []int) (WebshareSelection, error)
}

// PacedProxyURLSupplier is implemented by the webshare_direct and
// webshare_multi suppliers: NextProxyURL is ProxyURL with an error saying why
// no URL was returned (ErrProxyUnavailable, or a *PacedError when per-ASN
// pacing holds every eligible ASN back). Use it with SelectWait to block:
//
//	raw, err := proxysupplier.SelectWait(ctx, ps.NextProxyURL)
type PacedProxyURLSupplier interface {
	NextProxyURL() (string, error)
}

// WebsharePoolStateProvider is implemented by suppliers that expose bounded,
// non-secret per-pool health snapshots for metrics collection.
type WebsharePoolStateProvider interface {
	WebsharePoolStates() []WebsharePoolState
}

// WebshareSelectionReporter records the outcome against the exact pool entry
// selected for a request, even if another configured account has the same
// address. Implemented by WebsharePoolSelector.
type WebshareSelectionReporter interface {
	MarkSelectionResult(selection WebshareSelection, ok bool)
}

// StickyKeyHeader is the request header HTTPClient checks to opt a single
// outbound request into KeyedSupplier selection instead of the supplier's
// default round-robin. Set it before calling client.Do(req):
//
//	req.Header.Set(proxysupplier.StickyKeyHeader, "checkout-flow-user-42")
//	resp, err := client.Do(req)
//
// HTTPClient always strips the header before the request is sent — even
// against a Supplier that doesn't implement KeyedSupplier — so it never
// leaks to the proxy or the origin regardless of which supplier is active.
const StickyKeyHeader = "X-Fleet-Proxy-Sticky-Key"

// Config holds the raw proxy configuration values. Populate it from env vars,
// a struct config, or a YAML file — whatever the calling service uses.
type Config struct {
	// Supplier selects the backend: "plain_proxies", "env", "multi", "none" / "".
	Supplier string

	// PlainProxies / generic URL-based suppliers
	Host     string
	Port     string
	Username string
	Password string
	Protocol string // defaults to "http"

	// Legacy env-style: full URL takes precedence over Host/Port fields.
	ExternalProxyURL string

	// Multi-proxy pool (PROXY_SUPPLIER=multi).
	// ProxyURLs is a comma-separated list of proxy URLs.
	// ProxyWeights is an optional comma-separated list of positive integers
	// with the same length as ProxyURLs. Defaults to equal weight when empty.
	ProxyURLs    string
	ProxyWeights string

	// NoProxy: comma-separated list of hosts/domains/CIDRs that bypass the
	// proxy. Matches Go's standard NO_PROXY semantics plus our extensions:
	//
	//   - "localhost" / "127.0.0.1" / "::1"     — exact host match
	//   - ".0crawl.com" / "0crawl.com"          — domain suffix match (with or without leading dot)
	//   - "10.0.0.0/8" / "172.16.0.0/12"        — CIDR match against resolved IP and literal IP
	//   - "host.docker.internal"                — exact host match
	//   - "*"                                   — match all (disables the proxy entirely)
	//
	// Calls to matching hosts go DIRECT (no proxy). Without this, the
	// proxy provider tries to resolve internal docker hostnames externally
	// and fails with target_connect_resolve_failed.
	//
	// Fleet default: ".0crawl.com,.0exec.com,localhost,127.0.0.1,::1,10.0.0.0/8,172.16.0.0/12,host.docker.internal"
	NoProxy string

	// WebshareAPIKey selects PROXY_SUPPLIER=webshare_direct: round-robins
	// every ProxyURL() call across a Webshare account's individually-
	// dialable proxy IPs (fetched from Webshare's own account API), rather
	// than the shared p.webshare.io rotating gateway's opaque per-
	// connection assignment. This is the account-level API token (Webshare
	// dashboard -> API), distinct from the per-proxy username/password in
	// Host/Port/Username/Password. The fleet materializes this as
	// WEBSHARE_API_KEY alongside the other shared proxy creds.
	//
	// Use this instead of KeepAliveEnabled when the target itself rate-
	// limits by IP reputation (traced live 2026-08-26: DuckDuckGo search
	// began serving bot-detection "anomaly" pages under sustained volume
	// through the shared gateway) -- reusing one warm connection
	// concentrates request volume onto whichever single exit IP that
	// connection landed on, which is the wrong direction for evading an
	// IP-reputation-based limiter. Deterministic round-robin across the
	// full pool spreads load evenly instead.
	WebshareAPIKey string
	// WebsharePlanID optionally scopes webshare_direct to one plan. It is
	// passed only as a catalog query parameter; it is never logged or exposed
	// in pool metadata.
	WebsharePlanID string
	// KeepAliveEnabled controls whether HTTPClient's Transport reuses
	// connections. Zero-value false preserves this package's original,
	// unconditional behavior (DisableKeepAlives: true, a fresh proxy
	// connection per request) -- existing callers that construct Config{}
	// directly or via EnvConfig() before this field existed are completely
	// unaffected; only a caller that explicitly reads the new env var (or
	// sets this field) opts in.
	//
	// Why this needs to be a real option, not just a doc note: fresh-
	// connection-per-request is the RIGHT tradeoff for suppliers where
	// rotation is the entire point and the target is lenient about connect
	// latency. It is the WRONG tradeoff for a strained/rate-limited proxy
	// pool, where every request paying a full TCP+TLS+CONNECT handshake
	// turns ordinary pool congestion into request-level timeouts -- traced
	// live 2026-08-26: go-search-duck-go's DDG search requests were
	// failing with "context deadline exceeded" against the shared Webshare
	// gateway not because the gateway was fully down (a direct probe from
	// the same egress path succeeded 2 of 3 tries), but because every
	// single search paid a fresh handshake into an already-congested pool.
	// go-html-proxy's webshare_direct mode solved the identical problem
	// for its own traffic by keeping per-IP connections warm; this field
	// is the equivalent knob for services still on PROXY_SUPPLIER=env that
	// choose to accept "a few connections see more traffic" in exchange
	// for not re-paying handshake cost on every request.
	KeepAliveEnabled bool

	// WebsharePoolsFile selects the strict JSON config file used by
	// PROXY_SUPPLIER=webshare_multi. The file contains pool labels, plan IDs,
	// dedicated API-key file paths, classes, and optional weights. Secret
	// contents are read only from the referenced files.
	WebsharePoolsFile string

	// WebshareDefaultPoolID pins Supplier.ProxyURL and egressproxy's default
	// Webshare selection to one configured DC pool. Residential pools are not
	// valid defaults; callers must explicitly select them through policy APIs.
	WebshareDefaultPoolID string

	// WebsharePacing turns on per-ASN request pacing for webshare_direct and
	// webshare_multi (see WebsharePacing). The zero value leaves it off.
	// EnvConfig fills it from WEBSHARE_PACING_PER_IP_RATE,
	// WEBSHARE_PACING_MIN_ASN_RATE and WEBSHARE_PACING_BURST.
	WebsharePacing WebsharePacing

	// WebshareQuotaPoll makes webshare_multi read each pool's bandwidth quota from the Webshare
	// account API (used bytes about every 60 to 120 s per pool, plan limits about every 10 minutes
	// per account) so the pool gauges can say how much of the plan is left. It is read-only and
	// changes selection only together with WebsharePoolPriority or WebsharePoolReserveGB. The zero
	// value leaves it off, so a Config built by hand polls nothing; EnvConfig turns it on unless
	// WEBSHARE_QUOTA_POLL is off, false, 0, no or disabled.
	WebshareQuotaPoll bool

	// WebsharePoolPriority and WebsharePoolReserveGB rank the webshare_multi pools, each as
	// "pool=number" entries separated by commas. The pool with the lowest priority number is used
	// first and equal priorities share by weight; a pool without one has priority 0. A pool whose
	// quota reading leaves no more than its reserve (GB of 2^30 bytes, default 0) is used only
	// after the pools above theirs. Both empty (the default) changes nothing. The reserve needs
	// WebshareQuotaPoll. EnvConfig fills them from WEBSHARE_POOL_PRIORITY and
	// WEBSHARE_POOL_RESERVE_GB.
	WebsharePoolPriority  string
	WebsharePoolReserveGB string
}

// EnvConfig builds a Config by reading the canonical fleet env vars.
// Call this in your main() or factory and pass the result to NewFromConfig.
//
//	cfg := proxysupplier.EnvConfig()
//	s   := proxysupplier.NewFromConfig(cfg)
func EnvConfig() Config {
	return Config{
		Supplier:              strings.ToLower(strings.TrimSpace(os.Getenv("PROXY_SUPPLIER"))),
		Host:                  os.Getenv("PROXY_HOST"),
		Port:                  os.Getenv("PROXY_PORT"),
		Username:              os.Getenv("PROXY_USERNAME"),
		Password:              os.Getenv("PROXY_PASSWORD"),
		Protocol:              os.Getenv("PROXY_PROTOCOL"),
		ExternalProxyURL:      os.Getenv("EXTERNAL_PROXY_URL"),
		ProxyURLs:             os.Getenv("PROXY_URLS"),
		ProxyWeights:          os.Getenv("PROXY_WEIGHTS"),
		NoProxy:               firstNonEmpty(os.Getenv("NO_PROXY"), os.Getenv("no_proxy")),
		KeepAliveEnabled:      strings.EqualFold(strings.TrimSpace(os.Getenv("PROXY_KEEPALIVE_ENABLED")), "true"),
		WebshareAPIKey:        os.Getenv("WEBSHARE_API_KEY"),
		WebsharePlanID:        os.Getenv("WEBSHARE_PLAN_ID"),
		WebsharePoolsFile:     os.Getenv("WEBSHARE_POOLS_FILE"),
		WebshareDefaultPoolID: strings.TrimSpace(os.Getenv("WEBSHARE_DEFAULT_POOL_ID")),
		WebsharePacing:        WebsharePacingFromEnv(),
		WebshareQuotaPoll:     webshareQuotaPollFromEnv(),
		WebsharePoolPriority:  strings.TrimSpace(os.Getenv(EnvWebsharePoolPriority)),
		WebsharePoolReserveGB: strings.TrimSpace(os.Getenv(EnvWebsharePoolReserveGB)),
	}
}

// webshareQuotaPollFromEnv is on unless WEBSHARE_QUOTA_POLL says otherwise.
func webshareQuotaPollFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WEBSHARE_QUOTA_POLL"))) {
	case "off", "false", "0", "no", "disabled":
		return false
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// HTTPClient returns an *http.Client configured to route through s.
// Returns nil when s is "none" — the caller should use its default client
// (e.g. safehttp) instead.
//
// For multi-proxy suppliers the Proxy function is evaluated per-request so
// each outbound call independently draws from the weighted pool.
//
// Keep-alives are disabled on the returned transport so that each outbound
// request opens a fresh TCP connection to the proxy. This is required for
// rotating-IP endpoints (e.g. PlainProxies "-ttl-0", BrightData per-request
// sessions) to actually rotate — pooled connections pin the upstream proxy
// to a single exit IP for the lifetime of the connection.
//
//	client := proxysupplier.HTTPClient(s, 8*time.Second)
//	if client == nil {
//	    client = safehttp.NewClient(...)
//	}
func HTTPClient(s Supplier, timeout time.Duration) *http.Client {
	return httpClient(s, timeout, false)
}

// HTTPClientFailClosed is like HTTPClient, but refuses an outbound request
// when its supplier has no eligible proxy. Explicit bypass rules are retained.
// It returns nil for a nil or "none" supplier just like HTTPClient.
func HTTPClientFailClosed(s Supplier, timeout time.Duration) *http.Client {
	return httpClient(s, timeout, true)
}

func httpClient(s Supplier, timeout time.Duration, failClosed bool) *http.Client {
	// Some suppliers, such as webshare_direct, populate their proxy pool
	// asynchronously. Checking ProxyURL at construction time would return nil
	// during that startup window and leave callers with a permanently nil
	// client even after the pool becomes available. A Supplier named "none"
	// is the explicit direct/no-proxy sentinel; all other suppliers get a
	// transport whose Proxy function resolves the current URL per request.
	if s == nil || s.Name() == "none" {
		return nil
	}
	// Capture optional capabilities once — cheaper than asserting every request.
	bp, _ := s.(bypasser)
	ka, _ := s.(keepAliver)
	ks, _ := s.(KeyedSupplier)
	// webshare_multi moves a request to another pool when a proxy answers 402.
	multi, _ := s.(*webshareMultiSupplier)
	// Fresh TCP per request by default — required for rotating-IP endpoints
	// to actually rotate: the proxy gateway routes each new CONNECT tunnel
	// through a different exit IP. A Supplier built with
	// Config.KeepAliveEnabled opts out of that per request in exchange for
	// not re-paying handshake cost against a congested pool — see
	// Config.KeepAliveEnabled's doc comment for when that tradeoff is right.
	disableKeepAlives := true
	if ka != nil && ka.KeepAliveEnabled() {
		disableKeepAlives = false
	}
	transport := &http.Transport{
		// net/http may continue establishing a connection after a caller's
		// request context expires. Bound both TCP setup and TLS negotiation so
		// an abandoned proxy tunnel cannot remain open indefinitely.
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		// Proxy is called per-request; single-URL suppliers always return
		// the same URL, multi-proxy suppliers pick a weighted-random one.
		// NO_PROXY-style bypass: if the supplier's bypass rules match
		// the request host, return nil (direct connection) — critical
		// for intra-fleet calls that the proxy provider cannot resolve.
		Proxy: func(req *http.Request) (*url.URL, error) {
			if bp != nil && bp.Bypass(req.URL.Hostname()) {
				return nil, nil
			}
			// StickyKeyHeader opts THIS request into session/domain
			// affinity (see KeyedSupplier) instead of the default
			// round-robin. Always stripped, even when ks is nil, so it
			// never leaks to the proxy or origin regardless of which
			// supplier is active.
			var raw string
			if key := req.Header.Get(StickyKeyHeader); key != "" {
				req.Header.Del(StickyKeyHeader)
				if ks != nil {
					raw = ks.ProxyURLForKey(key)
				}
			}
			if multi != nil {
				return multi.proxyForRequest(req)
			}
			if raw == "" {
				raw = s.ProxyURL()
			}
			if raw == "" {
				if failClosed || s.Name() == "webshare_multi" {
					return nil, ErrProxyUnavailable
				}
				return nil, nil
			}
			return url.Parse(raw)
		},
		DisableKeepAlives: disableKeepAlives,
	}
	// Keep proxy-supplier traffic on the same Fleet Graph observation path
	// as safehttp.NewClient. This client is used by services that need a
	// rotating upstream proxy, so leaving its custom transport unwrapped
	// silently drops every proxied outbound edge from the graph.
	observed := &graphObservedTransport{Transport: transport, observed: graph.RoundTripper(transport)}
	if multi != nil {
		transport.OnProxyConnectResponse = multi.proxyConnectResponse
		observed.send = multi.roundTrip
	}
	return &http.Client{Transport: observed, Timeout: timeout}
}

// graphObservedTransport preserves access to the underlying proxy selector
// for callers and tests that inspect the returned transport, while routing
// every request through the graph observer.
type graphObservedTransport struct {
	*http.Transport
	observed http.RoundTripper
	// send, when set, wraps each round trip to act on a proxy's 402 (webshare_multi).
	send func(next http.RoundTripper, req *http.Request) (*http.Response, error)
}

func (t *graphObservedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.send != nil {
		return t.send(t.observed, req)
	}
	return t.observed.RoundTrip(req)
}

// Proxy delegates to the configured proxy selector for compatibility with
// callers that inspect the client transport.
func (t *graphObservedTransport) Proxy(req *http.Request) (*url.URL, error) {
	return t.Transport.Proxy(req)
}

// KeepAlivesDisabled reports the underlying transport's connection policy.
// This keeps the policy inspectable without exposing the observer wrapper.
func (t *graphObservedTransport) KeepAlivesDisabled() bool {
	return t.Transport.DisableKeepAlives
}

// --- implementations --------------------------------------------------------

// --- multiSupplier ----------------------------------------------------------

// multiEntry is a single proxy in the weighted pool.
type multiEntry struct {
	rawURL string
	weight int
}

// newMultiSupplier parses proxyURLs (comma-separated) and weights
// (comma-separated integers; optional). Entries that resolve to the current
// host are silently dropped. Returns nil if the resulting pool is empty.
func newMultiSupplier(proxyURLs, proxyWeights string) *multiSupplier {
	if proxyURLs == "" {
		return nil
	}
	rawURLs := splitTrim(proxyURLs, ',')
	weights := splitTrim(proxyWeights, ',')

	entries := make([]multiEntry, 0, len(rawURLs))
	for i, raw := range rawURLs {
		if raw == "" || isSelfProxy(raw) {
			continue
		}
		w := 1
		if i < len(weights) {
			if v, err := strconv.Atoi(weights[i]); err == nil && v > 0 {
				w = v
			}
		}
		entries = append(entries, multiEntry{rawURL: raw, weight: w})
	}
	if len(entries) == 0 {
		return nil
	}
	total := 0
	for _, e := range entries {
		total += e.weight
	}
	return &multiSupplier{entries: entries, total: total}
}

func splitTrim(s string, sep rune) []string {
	parts := strings.Split(s, string(sep))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

// --- helpers ----------------------------------------------------------------

func buildURL(protocol, host, port, username, password string) string {
	if host == "" {
		return ""
	}
	if protocol == "" {
		protocol = "http"
	}
	// JoinHostPort brackets an IPv6 literal ("[::1]:3001"); a bare "::1:3001"
	// is not a URL authority, and net/url rejects it from Go 1.26 on
	// (GODEBUG urlstrictcolons). Trim first so a host given as "[::1]" is
	// not bracketed twice.
	hostport := net.JoinHostPort(strings.Trim(host, "[]"), port)
	if username != "" && password != "" {
		return fmt.Sprintf("%s://%s:%s@%s/", protocol, username, password, hostport)
	}
	return fmt.Sprintf("%s://%s/", protocol, hostport)
}

// isSelfProxy returns true when rawURL would route back to this process.
// Checks loopback literals, own hostname, and DNS resolution.
func isSelfProxy(rawURL string) bool {
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, lb := range []string{"localhost", "127.0.0.1", "::1", "0.0.0.0"} {
		if host == lb {
			return true
		}
	}
	if h, err := os.Hostname(); err == nil && strings.EqualFold(host, h) {
		return true
	}
	if addrs, err := net.LookupHost(host); err == nil {
		for _, addr := range addrs {
			if ip := net.ParseIP(addr); ip != nil && ip.IsLoopback() {
				return true
			}
		}
	}
	return false
}
