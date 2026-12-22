package safehttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/baditaflorin/go-common/cache"
	"github.com/baditaflorin/go-common/internal/privatehost"
)

// isTLSInternalAlert matches the TLS alert 80 ("internal error") that
// some servers send when TLS 1.3 + HTTP/2 ALPN goes sideways. It is
// distinct from "tls: handshake failure" and other failures we should
// NOT retry on (cert mismatch, unknown CA, etc.).
func isTLSInternalAlert(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "tls: internal error") ||
		strings.Contains(s, "remote error: tls: internal error")
}

var (
	// ErrBlocked is returned when a target resolves to a non-public network.
	ErrBlocked = errors.New("blocked address: resolves to a non-public network")
	// ErrInvalidScheme is returned for non-http(s) URLs.
	ErrInvalidScheme = errors.New("scheme must be http or https")
	// ErrMissingHost is returned when a URL has no host component.
	ErrMissingHost = errors.New("missing host")
	// ErrEgressNotAllowed is returned when a request targets a host that
	// is not in the configured outbound allowlist (see WithEgressAllowlist
	// / WithDenyAllEgress). The check fires AFTER the SSRF guard but
	// BEFORE any network I/O — no DNS resolution, no TCP connect.
	ErrEgressNotAllowed = errors.New("egress not allowed")
)

// IsBlocked reports whether ip falls in any blocked range:
// loopback, unspecified, multicast, link-local, private (RFC1918),
// CGNAT (100.64.0.0/10), 0.0.0.0/8, or ULA (fc00::/7). An IPv6 address that
// embeds an IPv4 one (IPv4-mapped, NAT64 64:ff9b::/96, 6to4 2002::/16) is
// blocked when the embedded IPv4 address is.
//
// Honors SAFEHTTP_ALLOW_PRIVATE_IPS — a comma-separated list of literal
// IPs that bypass the private-network check. Use it ONLY for trusted
// fleet egress targets (e.g. a LAN-IP loopback past the public NAT
// hairpin); leaving it unset keeps the SSRF defense intact.
//
// CAUTION — IsBlocked's allowlist is IP-only: it says nothing about
// which HOSTNAME produced ip. That's fine for a fixed, hardcoded
// target (e.g. a client that only ever calls one known internal URL).
// It is NOT safe to rely on for a service that resolves and fetches
// ARBITRARY caller-supplied hostnames (a URL-fetching proxy/analyzer):
// once an IP is allowlisted, every hostname that happens to resolve to
// it — including unrelated internal-only vhosts sharing the same
// gateway address — is reachable too. Callers in that shape should
// route through GuardHost/the safehttp dialer (which additionally
// consult SAFEHTTP_ALLOW_PRIVATE_HOSTS via IsBlockedForHost) rather
// than gate on IsBlocked(ip) alone. See IsBlockedForHost.
func IsBlocked(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if isAllowedPrivateIP(ip) {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsPrivate() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 {
			return true
		}
		// CGNAT 100.64.0.0/10
		if v4[0] == 100 && v4[1]&0xc0 == 64 {
			return true
		}
		return false
	}
	// ULA fc00::/7
	if len(ip) == 16 && ip[0]&0xfe == 0xfc {
		return true
	}
	// An IPv4 address carried inside an IPv6 one (NAT64, 6to4) is as reachable as
	// the IPv4 address itself once a translator is on the path, so judge the
	// embedded address by the IPv4 rules.
	if v4 := embeddedIPv4(ip); v4 != nil {
		return IsBlocked(v4)
	}
	return false
}

// embeddedIPv4 returns the IPv4 address carried by a NAT64 (64:ff9b::/96,
// RFC 6052) or 6to4 (2002::/16, RFC 3056) address, or nil for any other
// address. IPv4-mapped addresses (::ffff:a.b.c.d) never get here: To4 already
// turned them into IPv4.
func embeddedIPv4(ip net.IP) net.IP {
	if len(ip) != net.IPv6len {
		return nil
	}
	var zeros [8]byte
	if ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b && bytes.Equal(ip[4:12], zeros[:]) {
		return net.IPv4(ip[12], ip[13], ip[14], ip[15])
	}
	if ip[0] == 0x20 && ip[1] == 0x02 {
		return net.IPv4(ip[2], ip[3], ip[4], ip[5])
	}
	return nil
}

// allowedPrivateIPs holds the once-parsed SAFEHTTP_ALLOW_PRIVATE_IPS list.
// Mutable via SetAllowedPrivateIPs (mainly for tests). The default load
// happens at package init from the env var.
var (
	allowedPrivateIPsMu sync.RWMutex
	allowedPrivateIPs   = parseAllowedPrivateIPs(os.Getenv("SAFEHTTP_ALLOW_PRIVATE_IPS"))
)

func parseAllowedPrivateIPs(s string) []net.IP {
	if s == "" {
		return nil
	}
	out := make([]net.IP, 0, 4)
	for _, part := range strings.Split(s, ",") {
		if ip := net.ParseIP(strings.TrimSpace(part)); ip != nil {
			out = append(out, ip)
		}
	}
	return out
}

func isAllowedPrivateIP(ip net.IP) bool {
	allowedPrivateIPsMu.RLock()
	defer allowedPrivateIPsMu.RUnlock()
	for _, allowed := range allowedPrivateIPs {
		if allowed.Equal(ip) {
			return true
		}
	}
	return false
}

// SetAllowedPrivateIPs replaces the allowlist at runtime. Production
// callers should prefer the env-var path so operators can add a new
// fleet IP without rebuilding the binary.
func SetAllowedPrivateIPs(ips []net.IP) {
	allowedPrivateIPsMu.Lock()
	defer allowedPrivateIPsMu.Unlock()
	cpy := make([]net.IP, len(ips))
	copy(cpy, ips)
	allowedPrivateIPs = cpy
}

// allowedPrivateHosts holds the once-parsed SAFEHTTP_ALLOW_PRIVATE_HOSTS
// list: hostname suffixes (a bare domain matches itself and any
// subdomain) that, in combination with SAFEHTTP_ALLOW_PRIVATE_IPS, are
// permitted to resolve to a private/blocked address. See
// IsBlockedForHost for why this exists and how the two lists combine.
var (
	allowedPrivateHostsMu sync.RWMutex
	allowedPrivateHosts   = parseAllowedPrivateHosts(os.Getenv("SAFEHTTP_ALLOW_PRIVATE_HOSTS"))
)

func parseAllowedPrivateHosts(s string) []string {
	if s == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, part := range strings.Split(s, ",") {
		h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(part), "."))
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

// isAllowedPrivateHost reports whether host equals, or is a subdomain
// of, one of the SAFEHTTP_ALLOW_PRIVATE_HOSTS entries.
func isAllowedPrivateHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	allowedPrivateHostsMu.RLock()
	defer allowedPrivateHostsMu.RUnlock()
	for _, suffix := range allowedPrivateHosts {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// hasAllowedPrivateHosts reports whether SAFEHTTP_ALLOW_PRIVATE_HOSTS (or
// SetAllowedPrivateHosts) currently configures any entries.
func hasAllowedPrivateHosts() bool {
	allowedPrivateHostsMu.RLock()
	defer allowedPrivateHostsMu.RUnlock()
	return len(allowedPrivateHosts) > 0
}

// SetAllowedPrivateHosts replaces the hostname allowlist at runtime
// (mainly for tests). Production callers should prefer the
// SAFEHTTP_ALLOW_PRIVATE_HOSTS env var.
func SetAllowedPrivateHosts(hosts []string) {
	allowedPrivateHostsMu.Lock()
	defer allowedPrivateHostsMu.Unlock()
	cpy := make([]string, len(hosts))
	copy(cpy, hosts)
	allowedPrivateHosts = cpy
}

// IsBlockedForHost is IsBlocked with an additional, narrower bypass:
// when SAFEHTTP_ALLOW_PRIVATE_HOSTS is configured, an IP that is on the
// SAFEHTTP_ALLOW_PRIVATE_IPS allowlist is only treated as reachable for
// hostnames that are ALSO on SAFEHTTP_ALLOW_PRIVATE_HOSTS. Both lists
// must agree before a blocked-range IP is let through.
//
// Why this exists: a fleet's split-horizon internal DNS commonly
// rewrites a whole family of hostnames — the operator's own public
// sites AND every sibling fleet service's hostname — to the SAME
// internal gateway IP (to skip a NAT hairpin). Allowlisting that IP
// with SAFEHTTP_ALLOW_PRIVATE_IPS alone (via IsBlocked) would let a
// caller reach ANY hostname that resolves there, not just the
// intended ones — including internal-only sibling services that share
// the gateway address and have no other network-layer protection
// (e.g. an internal-only service configured with auth: none, gated
// purely by an upstream IP allowlist that already trusts the whole
// internal LAN). That's a real SSRF pivot for any service whose job is
// fetching ARBITRARY caller-supplied URLs (a URL-fetching
// proxy/analyzer), because the attacker fully controls the hostname.
//
// IsBlockedForHost closes that gap: set SAFEHTTP_ALLOW_PRIVATE_HOSTS to
// the specific hostname(s) that are actually meant to resolve
// privately (e.g. "example.com,example.org" — subdomains included
// automatically) alongside SAFEHTTP_ALLOW_PRIVATE_IPS with the
// gateway IP(s). Only that combination is treated as safe; every other
// hostname that happens to resolve to the same private IP stays
// blocked exactly as before.
//
// Backward compatible: when SAFEHTTP_ALLOW_PRIVATE_HOSTS is unset (the
// default — nothing in the fleet sets it today), IsBlockedForHost
// behaves identically to IsBlocked, so this is a pure opt-in.
//
// GuardHost and the safehttp dialer's DNS-rebind re-check both call
// this instead of IsBlocked, so both real enforcement points honor the
// host-scoped allowlist. Call sites that only ever see a raw IP
// literal placed directly in a URL (no hostname to scope by — the
// caller already controls the IP directly) intentionally keep calling
// IsBlocked unchanged.
func IsBlockedForHost(host string, ip net.IP) bool {
	if ip == nil {
		return true
	}
	if isAllowedPrivateIP(ip) {
		if !hasAllowedPrivateHosts() || isAllowedPrivateHost(host) {
			return false
		}
		return true
	}
	return IsBlocked(ip)
}

// Legacy numeric IPv4 spellings are interpreted differently by system DNS,
// browsers, and proxies (for example 0177.0.0.1 may mean 177.0.0.1 or
// loopback). Refuse these before resolving or handing the host to another
// parser. Canonical IP literals continue through the ordinary IP policy.
var ambiguousNumericIPv4 = regexp.MustCompile(`(?i)^(?:0x[0-9a-f]+|[0-9]+)(?:\.(?:0x[0-9a-f]+|[0-9]+)){0,3}\.?$`)

func isAmbiguousNumericIPv4(host string) bool {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	return net.ParseIP(host) == nil && ambiguousNumericIPv4.MatchString(host)
}

// GuardHost resolves host and returns ErrBlocked if any returned IP is in a
// blocked range. Accepts a bare IP literal as well as a hostname. DNS is
// revalidated with a 3-second timeout (DNS-rebind safe when combined with
// the Dialer.Control re-check in NewClient).
//
// Definitive verdicts (allowed / ErrBlocked) for hostnames are cached for a
// short TTL (guardCacheTTL) so the per-request validation path (CheckURL)
// and the dialer don't re-resolve the same host on every call. Transient
// DNS lookup failures are never cached. The cache is NOT a security
// boundary: the Dialer.Control re-check validates the actually-connected IP
// independently, so a stale "allowed" verdict can never let a connection
// reach a blocked address.
func GuardHost(ctx context.Context, host string) error {
	if host == "" {
		return ErrMissingHost
	}
	if isAmbiguousNumericIPv4(host) {
		return ErrBlocked
	}
	if RequiredFetchCacheFromContext(ctx) {
		// Archive lookups never connect to the target host, so DNS is not a
		// prerequisite. Keep static local-name and IP checks here so archive
		// mode cannot turn an internal target into live egress if routing regresses.
		return guardArchiveHost(host)
	}
	if IsDomainDenied(host) {
		return ErrDomainDenied
	}
	if ip := net.ParseIP(host); ip != nil {
		if IsBlockedForHost(host, ip) {
			return ErrBlocked
		}
		return nil
	}
	if verdict, ok := defaultGuardCache.get(host); ok {
		return verdict
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(rctx, "ip", host)
	if err != nil {
		// Transient failure — do not cache; let the caller retry/resolve again.
		return fmt.Errorf("dns lookup failed: %w", err)
	}
	if len(ips) == 0 {
		defaultGuardCache.put(host, ErrBlocked)
		return ErrBlocked
	}
	for _, ip := range ips {
		if IsBlockedForHost(host, ip) {
			defaultGuardCache.put(host, ErrBlocked)
			return ErrBlocked
		}
	}
	defaultGuardCache.put(host, nil)
	return nil
}

func guardArchiveHost(host string) error {
	host = normHost(hostWithoutPort(strings.TrimSpace(host)))
	if host == "" {
		return ErrMissingHost
	}
	if IsDomainDenied(host) {
		return ErrDomainDenied
	}
	if isAmbiguousNumericIPv4(host) {
		return ErrBlocked
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		host == "home.arpa" || strings.HasSuffix(host, ".home.arpa") {
		return ErrBlocked
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && IsBlocked(ip) {
		return ErrBlocked
	}
	return nil
}

// ValidateURL checks that u uses http or https and has a non-empty host.
func ValidateURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return ErrInvalidScheme
	}
	if u.Host == "" {
		return ErrMissingHost
	}
	return nil
}

// GuardedDialer returns a DialContext func that blocks connections to private
// or internal addresses. Set portCheck=true to restrict to ports 80 and 443.
// The guard runs before DNS resolution and again at socket creation time
// (Dialer.Control) to defend against DNS-rebind attacks.
func GuardedDialer(portCheck bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return makeDialer(portCheck)
}

// options holds NewClient configuration.
type options struct {
	timeout      time.Duration
	maxRedirects int
	userAgent    string
	portCheck    bool
	connWrapper  func(context.Context, net.Conn) (net.Conn, error)

	// forceHTTP2 sets Transport.ForceAttemptHTTP2 so the client offers
	// "h2" in the TLS ClientHello ALPN. Off by default — see
	// WithForceHTTP2 for why a custom dialer otherwise disables it.
	forceHTTP2 bool

	// maxIdleConnsPerHost caps Transport.MaxIdleConnsPerHost. The Go
	// standard library defaults this to 2 (http.DefaultMaxIdleConnsPerHost),
	// which throttles connection reuse for services that hammer a single
	// upstream — every request past the 2nd in flight opens a fresh TCP+TLS
	// connection instead of reusing a pooled one. Zero value means "use the
	// safehttp default" (see defaultMaxIdleConnsPerHost); set explicitly via
	// WithMaxIdleConnsPerHost.
	maxIdleConnsPerHost int

	// Fleet integration hooks — see extras.go for the constructors
	// (WithTraceCollector, WithBackoffCoordinator, WithDegradedSink).
	// All three are opt-in; zero values preserve v0.15.0 behaviour.
	traceURL     string
	backoffURL   string
	degradedSink *[]string

	// Proxy posture — see WithoutProxy / RequireProxy. Defaults to
	// "follow HTTPS_PROXY env if set, else direct" (Go std behaviour).
	withoutProxy  bool
	requireProxy  bool
	proxyURL      *url.URL
	proxyURLError error

	// Egress observer — see WithObserver. nil = no observation.
	observer EgressObserver

	// fetchDelegate, when set, routes eligible outbound GETs through an
	// alternate fetcher (e.g. the fleet fetch cache). See
	// WithFetchDelegate. A per-client delegate wins over the process-wide
	// DefaultFetchDelegate and applies even to withoutProxy clients.
	fetchDelegate FetchDelegate

	// noFetchCache forces the direct egress path even when a process-wide
	// DefaultFetchDelegate is installed. See WithoutFetchCache. An
	// explicit fetchDelegate still wins over this flag.
	noFetchCache bool

	// egressAllowlist, when non-nil, restricts outbound requests to
	// the listed hostnames (lowercased). nil means "no enforcement"
	// — backwards-compatible default. An empty non-nil map means
	// "deny all" (see WithDenyAllEgress). See WithEgressAllowlist.
	egressAllowlist map[string]struct{}

	// proxyConnectResponseHook observes CONNECT responses before net/http
	// validates the proxy's status code. nil preserves standard behavior.
	proxyConnectResponseHook func(context.Context, *url.URL, *http.Request, *http.Response) error
	tlsClientSessionCache    tls.ClientSessionCache

	// Persistent local breaker-state cache — opt-in via
	// WithPersistentBreakerState (see breaker_state.go). Only takes
	// effect when extrasTransport is already in the chain (i.e. at
	// least one of traceURL/backoffURL/degradedSink is set), since
	// the state to persist lives on that transport.
	breakerState *breakerStateConfig
}

// ProxyConnectResponseHook observes the HTTP response to an HTTPS proxy
// CONNECT request before net/http validates that response. Returning an error
// aborts the request; hooks should classify only an explicit proxy response,
// not infer outcomes from ordinary origin status codes.
type ProxyConnectResponseHook func(context.Context, *url.URL, *http.Request, *http.Response) error

// WithProxyConnectResponseHook installs a narrowly scoped observer for proxy
// CONNECT responses. It is intended for proxy-specific policy signals that the
// standard transport otherwise reduces to an untyped request error.
func WithProxyConnectResponseHook(hook ProxyConnectResponseHook) Option {
	return func(o *options) { o.proxyConnectResponseHook = hook }
}

// WithTLSClientSessionCache enables TLS resumption on the primary transport.
// Hostname and certificate verification still use the standard TLS defaults.
// Use separate cache namespaces for distinct egress identities or trust policies.
// A nil cache leaves the default handshakes in place.
func WithTLSClientSessionCache(cache tls.ClientSessionCache) Option {
	return func(o *options) { o.tlsClientSessionCache = cache }
}

// Option configures NewClient.
type Option func(*options)

// WithMaxIdleConnsPerHost sets Transport.MaxIdleConnsPerHost — the number
// of idle keep-alive connections safehttp will pool per upstream host.
//
// The Go standard library defaults this to 2, which silently caps
// connection reuse: a service issuing many concurrent requests to the same
// host opens (and tears down) a fresh TCP+TLS connection for everything
// past the 2nd in-flight request. safehttp raises the default to 10
// (defaultMaxIdleConnsPerHost). Raise it further for hot single-upstream
// callers (e.g. a tight crawl/poll loop against one API); n is clamped
// below MaxIdleConns (20) by the transport regardless. A value <= 0
// restores the safehttp default.
func WithMaxIdleConnsPerHost(n int) Option {
	return func(o *options) { o.maxIdleConnsPerHost = n }
}

// WithoutProxy explicitly disables proxy use even if HTTP_PROXY /
// HTTPS_PROXY are set in the environment. Use for services that
// legitimately need a direct egress path (SSRF probers, smuggling
// tests, port scanners) where routing through the fleet proxy would
// defeat the purpose. Mutually exclusive with RequireProxy — passing
// both panics in NewClient (NewClientE returns the error instead).
func WithoutProxy() Option { return func(o *options) { o.withoutProxy = true } }

// WithProxyURL pins this client to an explicitly configured HTTP(S) proxy
// instead of reading HTTP_PROXY / HTTPS_PROXY. It still uses safehttp's
// guarded dialer and redirect checks. The URL may contain proxy credentials;
// callers must not log it. Invalid values are rejected by NewClientE.
func WithProxyURL(raw string) Option {
	return func(o *options) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Fragment != "" {
			o.proxyURL = nil
			o.proxyURLError = errors.New("safehttp: invalid explicit proxy URL")
			return
		}
		o.proxyURL = u
		o.proxyURLError = nil
	}
}

// RequireProxy asserts HTTPS_PROXY (or HTTP_PROXY) is set in the
// environment at NewClient time. Services declared `proxy_egress:
// true` in service.yaml should pass this so a misconfigured deploy
// fails loudly at startup instead of silently leaking the dockerhost
// IP. Mutually exclusive with WithoutProxy. A missing variable makes
// NewClient panic; NewClientE returns the error instead.
//
// Fleet-wide enforcement: when the environment variable
// FLEET_REQUIRE_PROXY=1 is set (rendered by fleet-runner deploy for
// every service with proxy_egress: true), NewClient behaves as if
// RequireProxy() was passed even when the caller forgot to. This is
// the belt-and-suspenders gate that catches every caller that grabs
// safehttp.NewClient() without thinking about proxy posture — see
// the 2026-05-21 Hetzner abuse complaint where five fleet tools
// leaked from the dockerhost IP because their NewClient() calls
// omitted RequireProxy() and the HTTPS_PROXY env happened to be
// unset at startup. WithoutProxy() still wins so SSRF probers,
// smuggling tests, and port scanners can opt out explicitly.
func RequireProxy() Option { return func(o *options) { o.requireProxy = true } }

// fleetRequireProxyEnv returns true when FLEET_REQUIRE_PROXY is set
// to a truthy value (1/true/yes, case-insensitive). Rendered into
// per-service env by fleet-runner deploy when service.yaml has
// proxy_egress: true.
func fleetRequireProxyEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_REQUIRE_PROXY")))
	return v == "1" || v == "true" || v == "yes"
}

// Proxy decisions are short-lived optimizations, not SSRF authorization. The
// guarded dialer still validates the connected IP after DNS and redirects.
const (
	proxySkipCacheTTL = 30 * time.Second
	proxySkipCacheCap = 8192
)

var proxySkipCache = cache.New[string, bool](proxySkipCacheCap, proxySkipCacheTTL)

// proxySkippingPrivate wraps http.ProxyFromEnvironment and returns nil (direct)
// when the target host resolves entirely to private / loopback addresses.
// This is needed because Go's standard NO_PROXY CIDR matching only fires for
// IP literals in the URL — Docker compose service names (e.g. go_foo-app-1)
// do not match RFC 1918 CIDR entries even though they resolve to Docker-
// internal addresses. Without this, proxy-egress services route intra-Docker
// traffic through the external Webshare proxy, which cannot resolve those
// names → target_connect_resolve_failed.
func proxySkippingPrivate(req *http.Request) (*url.URL, error) {
	return proxySkippingPrivateWith(req, http.ProxyFromEnvironment)
}

// proxySkippingPrivateWith is proxySkippingPrivate with the proxy lookup
// injected: http.ProxyFromEnvironment reads the environment once per process,
// which tests cannot vary.
func proxySkippingPrivateWith(req *http.Request, viaProxy func(*http.Request) (*url.URL, error)) (*url.URL, error) {
	return proxySkippingPrivateWithLookup(req, viaProxy, net.DefaultResolver.LookupHost, proxySkipCache)
}

func proxySkippingPrivateWithLookup(req *http.Request, viaProxy func(*http.Request) (*url.URL, error), lookup func(context.Context, string) ([]string, error), decisions *cache.Cache[string, bool]) (*url.URL, error) {
	host := req.URL.Hostname()

	// IP literal fast-path.
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return nil, nil
		}
		return viaProxy(req)
	}

	// Well-known Docker-internal names that may not resolve on Linux.
	if strings.EqualFold(host, "host.docker.internal") || strings.EqualFold(host, "localhost") {
		return nil, nil
	}

	// Container names, single-label hosts and reserved internal suffixes can
	// never be public: go direct without a lookup. Before this check a name that
	// did not resolve from this container (a stale or not-yet-started compose
	// name) fell through to the external proxy on every request, which cannot
	// resolve it either and bills the attempt as target_connect_resolve_failed.
	if privatehost.Name(host) {
		return nil, nil
	}

	// Cache lookup.
	skip, cached := decisions.Get(normHost(host))
	if cached {
		if skip {
			return nil, nil
		}
		return viaProxy(req)
	}

	// Resolve and check whether all addresses are private.
	addrs, err := lookup(req.Context(), host)
	if err == nil && len(addrs) > 0 {
		skip = true
		for _, addr := range addrs {
			ip := net.ParseIP(addr)
			if ip == nil || (!ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()) {
				skip = false
				break
			}
		}
		decisions.Set(normHost(host), skip)
	}

	if skip {
		return nil, nil
	}
	return viaProxy(req)
}

// newBaseTransport builds the primary guarded *http.Transport that
// NewClient wraps. Extracted so the ALPN/HTTP2 behaviour can be
// exercised directly in tests (the wrapped chain hides the underlying
// transport behind unexported types).
func newBaseTransport(o *options, proxyFn func(*http.Request) (*url.URL, error)) *http.Transport {
	var tlsConfig *tls.Config
	if o.tlsClientSessionCache != nil {
		tlsConfig = &tls.Config{ClientSessionCache: o.tlsClientSessionCache}
	}
	return &http.Transport{
		// Honor the standard HTTP_PROXY / HTTPS_PROXY / NO_PROXY env vars.
		// This is what every Go program on the planet expects out of an
		// http.Transport; the previous absence meant `safehttp` clients
		// silently bypassed every operator-configured egress proxy. In
		// practice the fleet uses this to route active scans through
		// Webshare residential proxies — direct egress from the dockerhost
		// IP gets German-DC abuse complaints when scanners hit bug-bounty
		// targets.
		//
		// SSRF interaction: when a proxy is in use, the dialer is called
		// with the proxy's IP, not the target's. The target hostname is
		// never resolved by this side. The SSRF guard still runs against
		// the proxy IP (sanity-checks it's a real public host); the
		// target-side guarantees move to the proxy operator. This is the
		// correct trade — explicit env-var opt-in, no surprise behavior.
		//
		// Override via WithoutProxy (force direct) or RequireProxy
		// (fail-fast if env not set). See those options above.
		Proxy:                  proxyFn,
		DialContext:            makeDialerWithConnWrapper(o.portCheck, o.connWrapper),
		OnProxyConnectResponse: o.proxyConnectResponseHook,
		TLSClientConfig:        tlsConfig,
		// ForceAttemptHTTP2 must be set explicitly: because DialContext
		// above is a custom dialer, net/http otherwise disables HTTP/2,
		// suppressing "h2" in the ALPN offer. Off by default; opt in via
		// WithForceHTTP2. See that option for the full rationale.
		ForceAttemptHTTP2:     o.forceHTTP2,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          20,
		MaxIdleConnsPerHost:   resolveMaxIdleConnsPerHost(o.maxIdleConnsPerHost),
		IdleConnTimeout:       30 * time.Second,
	}
}

// defaultMaxIdleConnsPerHost is safehttp's default cap on idle keep-alive
// connections per upstream host. The Go std default is 2
// (http.DefaultMaxIdleConnsPerHost); we raise it to 10 so high-throughput
// single-upstream callers (the common fleet shape — a service polling one
// API or one sibling) actually reuse pooled connections instead of churning
// TCP+TLS handshakes. Capped below MaxIdleConns (20) so the per-host pool
// can never starve a multi-host client.
const defaultMaxIdleConnsPerHost = 10

// resolveMaxIdleConnsPerHost maps the zero value (caller didn't set the
// option) onto defaultMaxIdleConnsPerHost while letting an explicit value
// through unchanged. A negative value falls back to the default too.
func resolveMaxIdleConnsPerHost(n int) int {
	if n <= 0 {
		return defaultMaxIdleConnsPerHost
	}
	return n
}

// NegotiatedProtocol returns the TLS ALPN protocol the server selected
// for resp (e.g. "h2" or "http/1.1"), or "" when resp carried no TLS
// state (plain HTTP, or a nil/errored response). It is nil-safe.
//
// To get a reliable "h2" here the client MUST be built with
// WithForceHTTP2 — the default safehttp transport installs a custom
// dialer, which makes net/http conservatively disable HTTP/2 and omit
// "h2" from the ClientHello ALPN, so this field comes back empty even
// against HTTP/2-capable origins. WithForceHTTP2 + NegotiatedProtocol is
// the fleet-canonical replacement for a dedicated TCP/443 ALPN-probe
// handshake.
//
// Fetch-cache callers: since v0.71.0, WithForceHTTP2 also opts the
// client out of the process-wide default fetch-cache delegate. Before
// that, a delegate-served response was reconstructed from cached bytes
// with no live TLS connection behind it — resp.TLS was always nil, so
// this function returned "" (or, worse, callers reading resp.Proto
// directly saw a hardcoded "HTTP/1.1") no matter what the origin
// actually negotiated. If you're inspecting a response from a client
// built WITHOUT WithForceHTTP2 (or one with an explicit
// WithFetchDelegate), an empty result here still means "unknown", not
// "confirmed HTTP/1.1".
func NegotiatedProtocol(resp *http.Response) string {
	if resp == nil || resp.TLS == nil {
		return ""
	}
	return resp.TLS.NegotiatedProtocol
}

func makeDialer(portCheck bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return makeDialerWithConnWrapper(portCheck, nil)
}

func makeDialerWithConnWrapper(portCheck bool, wrap func(context.Context, net.Conn) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return makeClientDialer(portCheck, wrap, nil)
}

// makeClientDialer is the guarded dialer of one client. trusted is that client's trusted egress proxy, or nil (see trusted_proxy.go).
func makeClientDialer(portCheck bool, wrap func(context.Context, net.Conn) (net.Conn, error), trusted *trustedProxy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if trusted.isDial(ctx, addr) {
			d := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
			return wrapConn(ctx, d, network, addr, wrap)
		}
		if portCheck && port != "80" && port != "443" {
			return nil, fmt.Errorf("blocked port %s: only ports 80 and 443 are allowed", port)
		}
		if err := GuardHost(ctx, host); err != nil {
			return nil, err
		}
		d := &net.Dialer{
			Timeout:   4 * time.Second,
			KeepAlive: 30 * time.Second,
			Control: func(network, address string, c syscall.RawConn) error {
				h, _, _ := net.SplitHostPort(address)
				ip := net.ParseIP(h)
				// host is the ORIGINAL hostname captured above, before
				// resolution — this is the DNS-rebind re-check, so it
				// must validate the ACTUAL connected ip against that
				// original host via IsBlockedForHost, not just the
				// bare IsBlocked(ip). See IsBlockedForHost's doc for
				// why an IP-only check here would be exploitable.
				if ip == nil || IsBlockedForHost(host, ip) {
					return ErrBlocked
				}
				return nil
			},
		}
		return wrapConn(ctx, d, network, addr, wrap)
	}
}

// wrapConn dials with d and applies the caller's connection wrapper, when there is one.
func wrapConn(ctx context.Context, d *net.Dialer, network, addr string, wrap func(context.Context, net.Conn) (net.Conn, error)) (net.Conn, error) {
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil || wrap == nil {
		return conn, err
	}
	wrapped, err := wrap(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if wrapped == nil {
		_ = conn.Close()
		return nil, errors.New("safehttp: connection wrapper returned nil")
	}
	return wrapped, nil
}

// NormalizeURL parses raw into a validated *url.URL.
// Prepends "https://" if no scheme is present. Trims whitespace.
func NormalizeURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty url")
	}
	if !strings.Contains(raw, "://") {
		if strings.HasPrefix(raw, "//") {
			return nil, ErrInvalidScheme
		}
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	return u, ValidateURL(u)
}

// CheckURL normalizes rawURL, validates scheme, and guards the host against
// RFC1918/loopback/CGNAT/ULA addresses. It is the one-call replacement for
// the parse ��� ValidateURL ��� GuardHost pattern used in every service handler.
// Returns the validated, ready-to-use *url.URL.
//
// Rebind caveat: the host verdict is cached for up to guardCacheTTL (see
// GuardHost). When you then dial through this package's NewClient, the
// Dialer.Control re-check re-validates the actually-connected IP, so a stale
// "allowed" verdict is harmless. But if you validate with CheckURL and then
// connect with a plain net/http.Client (no safehttp dialer — e.g. the
// intra-mesh sibling-call pattern), there is NO Control backstop, so do not
// rely on CheckURL alone as a DNS-rebind defense for that path.
func CheckURL(ctx context.Context, rawURL string) (*url.URL, error) {
	u, err := NormalizeURL(rawURL)
	if err != nil {
		return nil, err
	}
	if err := ValidateURL(u); err != nil {
		return nil, err
	}
	if RequiredFetchCacheFromContext(ctx) {
		// Common Crawl reads a captured URL from the archive; it never opens a
		// connection to the target host. DNS is neither needed nor available in
		// archive-only staging. Apply the same static internal-target policy as
		// GuardHost without resolving public hostnames.
		if err := guardArchiveHost(u.Hostname()); err != nil {
			return nil, err
		}
		return u, nil
	}
	if err := GuardHost(ctx, u.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

// TestBlockedHosts is a canonical list of hosts/IPs that every service's SSRF
// guard must reject. Use in table-driven tests instead of copying the list.
var TestBlockedHosts = []string{
	"127.0.0.1",
	"::1",
	"10.0.0.1",
	"172.16.0.1",
	"192.168.1.1",
	"169.254.169.254",
	"fc00::1",
	"100.64.0.1",
}

// TestAllowedHosts is a canonical list of public IPs that must NOT be blocked.
var TestAllowedHosts = []string{
	"8.8.8.8",
	"1.1.1.1",
	"93.184.216.34",
}
