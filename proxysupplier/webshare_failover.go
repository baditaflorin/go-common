package proxysupplier

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
)

// The http.Client side of the 402 failover (egressproxy has its own, over WebshareSpentFailover).
//
// An HTTPS request learns of a spent plan from the proxy's answer to CONNECT, which
// Transport.OnProxyConnectResponse sees: nothing of the request has left the process then. A plain
// HTTP request gets a response like any other, so only one that carries Webshare's own error header
// counts: a 402 from the target site says nothing about the plan.

// WebshareErrorReasonHeader is set by Webshare's proxy on an HTTP error of its own.
const WebshareErrorReasonHeader = "X-Webshare-Error-Reason"

// IsWebsharePlanSpentResponse reports whether resp, the answer to a plain HTTP request sent through
// a Webshare proxy, is the proxy's own 402 and not the target's. Do not use it on an answer that
// came through a CONNECT tunnel: that one is always the target's.
func IsWebsharePlanSpentResponse(resp *http.Response) bool {
	return resp != nil && resp.StatusCode == http.StatusPaymentRequired && resp.Header.Get(WebshareErrorReasonHeader) != ""
}

type webshareAttemptKey struct{}

// webshareAttempt carries one round trip's pool choice from Transport.Proxy to the code that sees
// the proxy's answer.
type webshareAttempt struct {
	exclude []string // pools that already refused this request; read by Transport.Proxy

	mu        sync.Mutex
	selection WebshareSelection // set by Transport.Proxy
	refused   atomic.Bool       // the proxy answered CONNECT with 402
}

func (a *webshareAttempt) choose(selection WebshareSelection) {
	a.mu.Lock()
	a.selection = selection
	a.mu.Unlock()
}

func (a *webshareAttempt) chosen() WebshareSelection {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.selection
}

// proxyForRequest is the multi supplier's Transport.Proxy.
func (s *webshareMultiSupplier) proxyForRequest(req *http.Request) (*url.URL, error) {
	attempt, _ := req.Context().Value(webshareAttemptKey{}).(*webshareAttempt)
	var selection WebshareSelection
	var err error
	if attempt != nil && len(attempt.exclude) > 0 {
		selection, err = s.SelectDefaultPoolExcluding(attempt.exclude...)
	} else {
		selection, err = s.SelectDefaultPool()
	}
	if err != nil {
		return nil, ErrProxyUnavailable
	}
	if attempt != nil {
		attempt.choose(selection)
	}
	return url.Parse(selection.proxyURL)
}

// proxyConnectResponse is the multi supplier's Transport.OnProxyConnectResponse. Returning nil
// leaves the transport's own handling of the status, so the error a caller sees does not change.
func (s *webshareMultiSupplier) proxyConnectResponse(ctx context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
	if resp == nil || resp.StatusCode != http.StatusPaymentRequired {
		return nil
	}
	if attempt, ok := ctx.Value(webshareAttemptKey{}).(*webshareAttempt); ok {
		attempt.refused.Store(true)
		s.MarkSelectionSpent(attempt.chosen())
	}
	return nil
}

// roundTrip sends req and, while a pool's proxy refuses it with 402 and it is safe to send again,
// sends it through the next pool.
func (s *webshareMultiSupplier) roundTrip(next http.RoundTripper, req *http.Request) (*http.Response, error) {
	original := req
	var exclude []string
	for {
		attempt := &webshareAttempt{exclude: exclude}
		resp, err := next.RoundTrip(req.WithContext(context.WithValue(req.Context(), webshareAttemptKey{}, attempt)))
		if resp != nil {
			resp.Request = original
		}
		plain := err == nil && req.URL.Scheme == "http" && IsWebsharePlanSpentResponse(resp)
		if plain {
			s.MarkSelectionSpent(attempt.chosen())
		} else if err == nil || !attempt.refused.Load() {
			return resp, err
		}
		pool := attempt.chosen().PoolID
		if pool == "" || req.Context().Err() != nil || !resendable(req, plain) {
			return resp, err
		}
		exclude = append(exclude, pool) // a new pool every round, so this ends
		if !s.hasDefaultPoolExcluding(exclude) {
			return resp, err
		}
		if req.Body != nil && req.Body != http.NoBody {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return resp, err
			}
			req = req.WithContext(req.Context())
			req.Body = body
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
	}
}

// resendable reports whether req can be sent again after the proxy refused it. After a refused
// CONNECT nothing of it has left the process, so any method will do if the body can be produced
// again. A refused plain HTTP request did reach the proxy: only a body-less GET, HEAD or OPTIONS
// is repeated, as in egressproxy.
func resendable(req *http.Request, plain bool) bool {
	bodyless := req.Body == nil || req.Body == http.NoBody
	if !plain {
		return bodyless || req.GetBody != nil
	}
	switch req.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return bodyless
	}
	return false
}
