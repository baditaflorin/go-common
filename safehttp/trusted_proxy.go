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
// TARGET is that address is not routed through itself, carries no mark and stays blocked. A proxy given by WithProxyURL is never
// trusted: a service may take it from its caller.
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

type trustedProxyDialKey struct{}

// parseTrustedProxy returns the canonical host:port, or "" for an empty or malformed value (which trusts nothing).
func parseTrustedProxy(value string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil || host == "" || port == "" || strings.Trim(port, "0123456789") != "" {
		return ""
	}
	return net.JoinHostPort(strings.ToLower(host), port)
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

// markTrustedProxy marks a request that proxyFn routes to the trusted proxy. Transport.Proxy cannot change the request context, so
// the mark is set one layer above the transport; the dialer then sees it (context values reach DialContext).
func markTrustedProxy(req *http.Request, proxyFn func(*http.Request) (*url.URL, error), trusted string) *http.Request {
	if trusted == "" || proxyFn == nil {
		return req
	}
	u, err := proxyFn(req)
	if err != nil || u == nil || proxyDialAddr(u) != trusted {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), trustedProxyDialKey{}, trusted))
}

// isTrustedProxyDial reports whether this dial is the marked connection to the trusted proxy.
func isTrustedProxyDial(ctx context.Context, addr string) bool {
	trusted, _ := ctx.Value(trustedProxyDialKey{}).(string)
	return trusted != "" && strings.ToLower(addr) == trusted
}
