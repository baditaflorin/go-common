package safehttp

// The one private-network egress proxy an operator trusts.
//
// Why. The SSRF guard runs on every dial, including the dial to the proxy (see newBaseTransport). That was right while the proxy was
// a public provider. A fleet-run egress proxy lives on a private address, so every safehttp client that really used it failed with
// "proxyconnect tcp: blocked address: resolves to a non-public network" (and, with WithPortCheck, "blocked port"), while clients
// answered by the fetch cache looked healthy. SAFEHTTP_ALLOW_PRIVATE_IPS is the wrong tool for this: it opens the address as a
// TARGET, so a URL-fetching service would let its callers reach every port on that host.
//
// What this does, and only this: when a request is actually routed through the proxy named by HTTP_PROXY/HTTPS_PROXY, and that
// proxy's host:port is exactly SAFEHTTP_TRUSTED_PROXY, the connection TO THE PROXY skips the address and port guard. A request whose
// TARGET is that address is not routed through itself and stays blocked. A proxy given by WithProxyURL is never trusted: a service
// may take it from its caller.
//
// Two rules keep the exemption from travelling. The route is decided once per round trip and Transport.Proxy is given that same
// decision, so the dialer cannot be exempt for one answer while net/http connects according to another. The decision is kept in the
// request context under a key that belongs to the one client that made it, and the response carries the caller's own request again:
// code that reuses resp.Request.Context() for another request (a crawler following links by hand) takes no exemption with it.
//
// The operator takes on one obligation by setting it: the proxy must refuse private destinations itself, because safehttp does not
// resolve a proxied target (GoCommon's egressproxy does so by default).

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// TrustedProxyEnv is the environment variable naming the trusted private egress proxy as host:port.
const TrustedProxyEnv = "SAFEHTTP_TRUSTED_PROXY"

// trustedProxy belongs to one client. A nil *trustedProxy trusts nothing.
type trustedProxy struct {
	addr   string
	decide func(*http.Request) (*url.URL, error)
}

type trustedProxyKey struct{ owner *trustedProxy }

type proxyDecision struct {
	url *url.URL
	err error
}

// parseTrustedProxy returns the canonical host:port, or "" for an empty or malformed value (which trusts nothing).
func parseTrustedProxy(value string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil || host == "" || port == "" || strings.Trim(port, "0123456789") != "" {
		return ""
	}
	return net.JoinHostPort(strings.ToLower(host), port)
}

func newTrustedProxy(value string, decide func(*http.Request) (*url.URL, error)) *trustedProxy {
	addr := parseTrustedProxy(value)
	if addr == "" || decide == nil {
		return nil
	}
	return &trustedProxy{addr: addr, decide: decide}
}

// proxyDialAddr is the address net/http dials for proxy URL u.
func proxyDialAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// route returns req carrying this client's proxy decision for one round trip, replacing any earlier one.
func (p *trustedProxy) route(req *http.Request) *http.Request {
	u, err := p.decide(req)
	return req.WithContext(context.WithValue(req.Context(), trustedProxyKey{p}, &proxyDecision{url: u, err: err}))
}

// proxy is the client's Transport.Proxy: the decision route made, so it is never computed twice for one round trip.
func (p *trustedProxy) proxy(req *http.Request) (*url.URL, error) {
	if d, ok := req.Context().Value(trustedProxyKey{p}).(*proxyDecision); ok {
		return d.url, d.err
	}
	return p.decide(req)
}

// isDial reports whether this dial is the connection to the trusted proxy of a request routed through it.
func (p *trustedProxy) isDial(ctx context.Context, addr string) bool {
	if p == nil {
		return false
	}
	d, _ := ctx.Value(trustedProxyKey{p}).(*proxyDecision)
	return d != nil && d.err == nil && d.url != nil && proxyDialAddr(d.url) == p.addr && strings.ToLower(addr) == p.addr
}
