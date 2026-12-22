package safehttp

import (
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/baditaflorin/go-common/graph"
	"github.com/baditaflorin/go-common/internal/tracehttp"
	"net/http"
	"net/url"
	"os"
	"time"
)

// Messages of the two start-up checks in NewClientE. NewClient panics with
// exactly these strings, so keep them stable.
const (
	errProxyOptionsConflict = "safehttp: WithoutProxy and RequireProxy are mutually exclusive"
	errProxyRequiredMissing = "safehttp: RequireProxy set but no HTTP(S)_PROXY env var found — refusing to start (service.yaml has proxy_egress: true but /opt/_shared/proxy.env was not mounted)"
)

// NewClient returns an *http.Client with a guarded transport. The transport
// blocks private/internal IPs on every dial, including after redirects, making
// it safe against DNS-rebind and open-redirect SSRF chains.
//
// NewClient panics when the proxy setup is wrong: WithoutProxy together with
// RequireProxy, or RequireProxy (or FLEET_REQUIRE_PROXY=1) with no proxy
// variable set. That is a deployment mistake and the service should stop at
// start-up, so call NewClient from start-up code. Code that runs per request
// or in a goroutine, and checks that want to report the problem instead of
// crashing, use NewClientE.
func NewClient(opts ...Option) *http.Client {
	c, err := NewClientE(opts...)
	if err != nil {
		panic(err.Error())
	}
	return c
}

// NewClientE is NewClient that returns an error where NewClient panics: when
// WithoutProxy and RequireProxy are both set, and when RequireProxy (or
// FLEET_REQUIRE_PROXY=1 without WithoutProxy) is in force but no HTTPS_PROXY,
// https_proxy, HTTP_PROXY or http_proxy variable is set. The error text is the
// text NewClient panics with. No client is returned with an error, so a caller
// that fails closed on the error never reaches the network without the proxy.
//
// Use it where a panic is not acceptable: lazily built clients on a request
// path or in a worker goroutine, and /selftest or start-up checks that report
// the problem instead of crashing the process.
func NewClientE(opts ...Option) (*http.Client, error) {
	o := &options{timeout: 8 * time.Second, maxRedirects: 5}
	for _, opt := range opts {
		opt(o)
	}
	if o.proxyURLError != nil {
		return nil, o.proxyURLError
	}
	if o.withoutProxy && o.requireProxy {
		return nil, errors.New(errProxyOptionsConflict)
	}
	if o.withoutProxy && o.proxyURL != nil {
		return nil, errors.New("safehttp: WithoutProxy and WithProxyURL are mutually exclusive")
	}
	// Fleet-wide enforcement: FLEET_REQUIRE_PROXY=1 promotes any
	// caller to RequireProxy posture unless they explicitly opted
	// out with WithoutProxy. fleet-runner deploy renders this env
	// var into every service whose service.yaml has proxy_egress:
	// true, so a caller that forgot to pass RequireProxy() still
	// fails-fast on a missing HTTPS_PROXY instead of silently
	// leaking the dockerhost IP.
	if !o.withoutProxy && o.proxyURL == nil && !o.requireProxy && fleetRequireProxyEnv() {
		o.requireProxy = true
	}
	if o.requireProxy && o.proxyURL == nil && os.Getenv("HTTPS_PROXY") == "" && os.Getenv("https_proxy") == "" && os.Getenv("HTTP_PROXY") == "" && os.Getenv("http_proxy") == "" {
		return nil, errors.New(errProxyRequiredMissing)
	}
	proxyFn := func(req *http.Request) (*url.URL, error) {
		return proxySkippingPrivateWith(req, func(req *http.Request) (*url.URL, error) {
			if o.proxyURL == nil {
				return http.ProxyFromEnvironment(req)
			}
			proxy := *o.proxyURL
			return &proxy, nil
		})
	}
	if o.withoutProxy {
		proxyFn = nil
	}
	t := newBaseTransport(o, proxyFn)
	// Only the proxy from the environment can be trusted, never one given by WithProxyURL (see trusted_proxy.go).
	var trusted *trustedProxy
	if o.proxyURL == nil {
		trusted = newTrustedProxy(os.Getenv(TrustedProxyEnv), proxyFn)
	}
	if trusted != nil {
		t.Proxy = trusted.proxy
		t.DialContext = makeClientDialer(o.portCheck, o.connWrapper, trusted)
	}
	// Mirror transport with TLS pinned to ≤ 1.2 — used only as a retry
	// fallback when the default (TLS 1.3) handshake throws an "internal
	// error". Some servers (e.g. older nginx + OpenSSL 3.x combos)
	// negotiate TLS 1.3 ALPN and then send alert 80 mid-handshake; on
	// macOS LibreSSL the same handshake succeeds, so what looks like
	// "site is down" from Linux is actually a server-side TLS quirk.
	// Falling back to 1.2 recovers the response in those cases.
	t12 := t.Clone()
	t12.TLSClientConfig = &tls.Config{MaxVersion: tls.VersionTLS12}

	// Wrap with the fleet-graph observer + TLS-fallback. No-op if
	// GRAPH_ENABLED=false or no collector URL configured. Every outbound
	// call from any fleet service flows through this transport, so this
	// single line gives us fleet-wide outbound observation.
	var rt http.RoundTripper = graph.RoundTripper(&tls12FallbackTransport{primary: t, fallback: t12, trusted: trusted})
	// Add a privacy-conscious client span around actual outbound transports.
	// Keeping it inside extrasTransport preserves the transport's public
	// wrapping contract while propagating context on real network/cache-client
	// requests. Cache hits do not create a network span.
	rt = tracehttp.NewTransport(rt)

	// If any of the auto-trace / auto-backoff / degraded-sink opt-ins
	// were set, wrap the transport once more so those hooks run on
	// every outbound call. Backwards-compat: with none of the three
	// configured, the chain matches v0.15.0 byte-for-byte.
	// Always wrap with extrasTransport so that a process-wide
	// DefaultObserver installed AFTER NewClient (the canonical
	// server.New → safehttp.SetDefaultObserver flow vs. package-level
	// var clients) is still picked up — extrasTransport.RoundTrip
	// resolves DefaultObserver at CALL time when observer is nil.
	// Pre-v0.26 the wrap was conditional on at least one knob being
	// configured; the unconditional wrap is a no-op when nothing is
	// set (the hot path is one extra function call).
	// Resolve the fetch delegate. A per-client WithFetchDelegate always
	// wins. Otherwise fall back to the process-wide default — but ONLY
	// when the client didn't opt out (WithoutFetchCache) AND isn't a
	// direct-egress client (WithoutProxy). SSRF probers / smuggling
	// detectors / port scanners pass WithoutProxy precisely because they
	// must observe real origin behavior; routing them through the cache
	// would defeat the purpose and hide the origin's true response.
	// The process-wide default delegate is consulted AT CALL TIME (see
	// extrasTransport.RoundTrip) so it reaches clients built before
	// server.New installs it. Here we only capture the per-client explicit
	// delegate and whether this client is eligible to consult the default.
	//
	// forceHTTP2 also disqualifies the DEFAULT delegate, for the same
	// reason WithoutProxy does. extrasTransport's cache path synthesizes
	// its *http.Response from delegate-returned bytes with NO live TLS
	// connection behind it: resp.TLS is always nil and resp.Proto is a
	// hardcoded "HTTP/1.1" (see extras_extras_transport.go), because the
	// current FetchResult/fleetfetch wire contract carries no ALPN/protocol
	// signal at all. A caller that passed WithForceHTTP2() is explicitly
	// asking to observe the real negotiated protocol via
	// NegotiatedProtocol(resp) — silently serving that request from the
	// cache always reports "" / HTTP/1.1 regardless of what the origin
	// actually negotiated, defeating the option outright. This is exactly
	// what happened to go_page_load_metrics in 2026-07: WithForceHTTP2 was
	// added and verified present in the built binary, but every probe was
	// still served by the fleet fetch-cache, so the fix had zero observable
	// effect. An explicit per-client WithFetchDelegate is a deliberate
	// opt-in and still wins — only the *default* (process-wide) delegate is
	// skipped here.
	useDefaultFetchCache := !o.noFetchCache && !o.withoutProxy && o.proxyURL == nil && !o.forceHTTP2

	extras := &extrasTransport{
		inner:                rt,
		traceURL:             o.traceURL,
		backoffURL:           o.backoffURL,
		persistHostState:     o.breakerState != nil,
		degradedSink:         o.degradedSink,
		observer:             o.observer,
		proxyFn:              proxyFn,
		caller:               callerFromUA(o.userAgent),
		fetchDelegate:        o.fetchDelegate,
		useDefaultFetchCache: useDefaultFetchCache,
	}
	rt = extras

	// User-Agent injection — wraps the transport so EVERY outbound
	// request carries the configured UA. Pre-v0.35.0 the WithUserAgent
	// option only set the UA on redirect-follow requests via the
	// Client.CheckRedirect hook, so the INITIAL request still went
	// out with Go's default "Go-http-client/1.1". Upstreams that gate
	// on UA (Wikidata WDQS T400119, GitHub, many CDNs) silently 403'd
	// every fleet caller. The injection is no-op when WithUserAgent
	// is not set, preserving v0.15.0 behavior for opted-out callers.
	//
	// Per-request override path: if the caller explicitly sets a
	// User-Agent header on the *Request before sending, that value
	// wins — we only inject when the header is unset. This matters
	// for scrapers / fingerprinters that need per-call UA control.
	if o.userAgent != "" {
		rt = &uaTransport{inner: rt, ua: o.userAgent}
	}

	// Egress allowlist — runs as the outermost wrapper so the check
	// fires before any other transport (including extras' backoff
	// consult and the underlying dialer's SSRF guard) attempts I/O.
	// Nil egressAllowlist = no enforcement; matches v0.15.0 chain.
	if o.egressAllowlist != nil {
		rt = &egressAllowlistTransport{
			inner: rt,
			allow: o.egressAllowlist,
		}
	}
	ua, maxR := o.userAgent, o.maxRedirects
	client := &http.Client{
		Transport: rt,
		Timeout:   o.timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxR {
				return fmt.Errorf("stopped after %d redirects", maxR)
			}
			if err := ValidateURL(req.URL); err != nil {
				return err
			}
			if ua != "" {
				req.Header.Set("User-Agent", ua)
			}
			return nil
		},
	}
	if o.breakerState != nil && extras != nil {
		store := newBreakerStore(o.breakerState, extras)
		registerBreakerStore(client, store)
	}
	return client, nil
}
