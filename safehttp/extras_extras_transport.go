package safehttp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/baditaflorin/go-common/backoffcoord"
	"github.com/baditaflorin/go-common/egress"
	"github.com/baditaflorin/go-common/graph"
	"github.com/baditaflorin/go-common/header"
	"github.com/baditaflorin/go-common/response"
)

// coordinatorClient is the shared HTTP client for the fleet coordinator and
// tracer POSTs (backoff consult + trace emission). It is built once and
// reused so those internal calls pool keep-alive connections instead of
// doing a fresh TCP(+TLS) connect per call — the previous code allocated a
// new http.Client + http.Transport with DisableKeepAlives on every single
// invocation, so a service degraded against an upstream opened a brand-new
// connection to the coordinator on every request. Per-call deadlines are
// enforced via the request context (see consultBackoff/emitTrace), so this
// client carries no fixed Timeout. SSRF/proxy guards intentionally do NOT
// apply: these are explicit calls to known intra-mesh coordinator URLs, the
// same posture the fleet uses for all sibling-service calls.
var coordinatorClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: coordinatorConnectTimeout}).DialContext,
		ResponseHeaderTimeout: coordinatorReadTimeout,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
	},
}

// setServiceKey puts this service's own keystore key on a trace or backoff
// post. The tracer and the backoff coordinator sit behind the keystore (the
// containers check it themselves, and so does the gateway vhost a replica on
// another host reaches them through), so a post with no key is answered 401
// and the span or the consult is lost. The key is the one the service already
// uses for every call to a sibling: FLEET_API_KEY. It goes only to a fleet
// host (egress.Direct), never to an arbitrary URL a caller configured, and a
// key the request already carries is kept. An unset variable or the
// "default_token" placeholder sends nothing, as before.
func setServiceKey(req *http.Request) {
	if req == nil || req.URL == nil || req.Header.Get(header.APIKey) != "" {
		return
	}
	key := strings.TrimSpace(os.Getenv("FLEET_API_KEY"))
	if key == "" || key == "default_token" || !egress.Direct(req.URL.Hostname()) {
		return
	}
	req.Header.Set(header.APIKey, key)
}

// extrasTransport wraps the underlying RoundTripper with the three
// opt-in fleet hooks: backoff coordination (pre-call), trace
// emission (post-call, async) and degraded-sink append (post-call,
// sync). It is only inserted in the chain when at least one of the
// three knobs is configured — clients with no new options get an
// identical transport stack to v0.15.0.
type extrasTransport struct {
	inner http.RoundTripper

	traceURL   string
	backoffURL string

	degradedSink *[]string
	degradedMu   sync.Mutex

	// observer (optional) receives one EgressEvent per round-trip
	// attempt. Used by promx to record fleet-canonical Prometheus
	// metrics without coupling safehttp to client_golang.
	observer EgressObserver

	// fetchDelegate (optional, per-client) routes eligible outbound GETs
	// (no body, no Range header) through an alternate fetcher — the fleet
	// fetch cache — so many services fetching the same URL collapse to one
	// origin fetch. On a delegate error/nil result we fall through to the
	// normal direct path: a cache outage must never break a request.
	// Delegated GETs do NOT emit the safehttp egress observer (the fetch
	// happened in the cache, which emits its own fleet_fetch_cache_*
	// metrics). An explicit per-client WithFetchDelegate wins over the
	// process-wide default and applies even to withoutProxy clients.
	fetchDelegate FetchDelegate
	// useDefaultFetchCache, when true (set unless WithoutProxy /
	// WithoutFetchCache), consults the process-wide DefaultFetchDelegate
	// AT CALL TIME — mirroring the DefaultObserver resolution below — so a
	// delegate installed AFTER NewClient (the common server.New flow, vs.
	// package-level var clients built at import) still routes through it.
	useDefaultFetchCache bool
	// proxyFn is the same function passed to http.Transport.Proxy so
	// the observer can label each request with via_proxy / proxy_host.
	// nil means WithoutProxy was set (always direct).
	proxyFn func(*http.Request) (*url.URL, error)

	caller string // service slug derived from User-Agent

	// hostState tracks the last bad response per host so the
	// coordinator only gets consulted for follow-up calls (its
	// purpose is to coordinate retries, not gate every request).
	hostMu           sync.Mutex
	hostState        map[string]hostFailure
	persistHostState bool
	nextHostPrune    time.Time
	hostNow          func() time.Time

	// trace-emit failure log rate-limiter (unix seconds)
	lastTraceErrLog atomic.Int64
	traceEmitter    *legacyTraceEmitter // nil uses the bounded process-wide sender

	// fetch-cache debug log rate-limiter (unix seconds). Only used when
	// SAFEHTTP_FETCHCACHE_DEBUG is set — see fetchCacheDebug.
	lastFetchCacheDbgLog atomic.Int64
}

// logFetchCacheDebug emits a fetch-cache routing decision line, rate-limited
// to ~once / 2s so a busy client can't flood the log.
func (t *extrasTransport) logFetchCacheDebug(format string, args ...any) {
	now := time.Now().Unix()
	prev := t.lastFetchCacheDbgLog.Load()
	if now-prev < 2 {
		return
	}
	if !t.lastFetchCacheDbgLog.CompareAndSwap(prev, now) {
		return
	}
	log.Printf("safehttp fetchcache: "+format, args...)
}

func (t *extrasTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	requireFetchCache := RequiredFetchCacheFromContext(req.Context())

	// Fetch-cache routing: a plain GET (no request body, no Range
	// header) is eligible to be served by the fetch-cache delegate
	// instead of hitting origin directly. This is what lets many
	// services fetching the same URL collapse to one origin fetch
	// (the cache does server-side singleflight + caching). On any
	// delegate error or nil result we FALL THROUGH to the normal
	// direct path below — a cache outage must never break a request.
	// Per-client delegate takes precedence; otherwise fall back to the
	// process-wide DefaultFetchDelegate resolved AT CALL TIME (unless the
	// client opted out via WithoutProxy / WithoutFetchCache), so package-
	// level var clients built before server.New still route through it.
	delegate := t.fetchDelegate
	if delegate == nil && (t.useDefaultFetchCache || requireFetchCache) {
		delegate = DefaultFetchDelegate()
	}
	// Per-request opt-out: WithoutFetchCacheContext(ctx) bypasses the
	// process-wide default delegate (e.g. selftest probes validating the
	// real origin path). An explicit per-client WithFetchDelegate was wired
	// on purpose, so it still wins over the context flag.
	if t.fetchDelegate == nil && fetchCacheDisabledByContext(req.Context()) && !requireFetchCache {
		delegate = nil
	}
	eligibleGet := req.Method == http.MethodGet && req.Body == nil && req.Header.Get("Range") == ""
	archiveHead := requireFetchCache && req.Method == http.MethodHead && req.Body == nil && req.Header.Get("Range") == ""
	eligibleFetch := eligibleGet || archiveHead
	if requireFetchCache && eligibleFetch && delegate == nil {
		return requiredFetchCacheUnavailable(req), nil
	}
	if fetchCacheDebug && eligibleFetch {
		t.logFetchCacheDebug("decision host=%s perClientDelegate=%v useDefaultFetchCache=%v defaultDelegateInstalled=%v willRoute=%v",
			host, t.fetchDelegate != nil, t.useDefaultFetchCache, DefaultFetchDelegate() != nil, delegate != nil)
	}
	if delegate != nil && eligibleFetch {
		res, err := delegate.FetchGet(req.Context(), req.URL.String(), req.Header)
		if err == nil && res != nil {
			if fetchCacheDebug {
				t.logFetchCacheDebug("routed via cache host=%s status=%d bytes=%d", host, res.Status, len(res.Body))
			}
			// Cache-hit responses were never observed at all before — the
			// RoundTrip code below (where the observer normally fires) is
			// unreachable on this return path. The body is already fully
			// materialized (delegate.FetchGet did the real fetch
			// server-side), so bytes are exact with no counting wrapper
			// needed here, unlike the live-network path below.
			if obs := t.resolveObserver(); obs != nil {
				responseBytes := len(res.Body)
				if archiveHead {
					responseBytes = 0
				}
				obs.ObserveEgress(EgressEvent{
					Method:  req.Method,
					Host:    host,
					Scheme:  req.URL.Scheme,
					Path:    req.URL.Path,
					Status:  res.Status,
					Bytes:   int64(responseBytes),
					Channel: "cache_hit",
					Outcome: classifyOutcome(res.Status, nil),
				})
			}
			body := res.Body
			contentLength := int64(len(body))
			if archiveHead {
				body = nil
				if rawLength := res.Header.Get("Content-Length"); rawLength != "" {
					if parsed, err := strconv.ParseInt(rawLength, 10, 64); err == nil && parsed >= 0 {
						contentLength = parsed
					}
				}
			}
			return &http.Response{
				StatusCode:    res.Status,
				Status:        http.StatusText(res.Status),
				Header:        cloneOrEmptyHeader(res.Header),
				Body:          io.NopCloser(bytes.NewReader(body)),
				ContentLength: contentLength,
				Request:       req,
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
			}, nil
		}
		if requireFetchCache {
			return requiredFetchCacheUnavailable(req), nil
		}
		// delegate error / nil → fall through to direct egress.
		if fetchCacheDebug {
			t.logFetchCacheDebug("delegate fell through to direct host=%s err=%v", host, err)
		}
	}

	// Pre-call: if we've recently observed a 5xx/429 for this host,
	// consult the backoff coordinator. Fail-open on any error.
	if t.backoffURL != "" {
		if fail, ok := t.recentFailure(host); ok {
			waited, outcome, latency := t.consultBackoff(req.Context(), host, fail)
			if obs := DefaultBackoffObserver(); obs != nil {
				obs.ObserveBackoff(BackoffEvent{
					Host:           host,
					PriorStatus:    fail.status,
					Outcome:        outcome,
					ConsultLatency: latency,
					Waited:         waited,
				})
			}
		}
	}

	start := time.Now()
	resp, err := t.inner.RoundTrip(req)
	dur := time.Since(start)

	status := 0
	if resp != nil {
		status = resp.StatusCode
	}

	// Network timeouts and transport errors count as "host down"
	// for the degraded-sink + host-state tracking.
	isNetErr := err != nil
	is5xx := status >= 500 && status <= 599
	is429 := status == 429

	if is5xx || is429 || isNetErr {
		retryAfter := 0
		if resp != nil {
			retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		}
		t.recordFailure(host, status, retryAfter)
		if (is5xx || isNetErr) && t.degradedSink != nil {
			t.appendDegraded(host)
		}
	} else if status > 0 {
		t.clearFailure(host)
	}

	// Observer emit. Implementations are contracted to be cheap and
	// non-blocking (counter/histogram observations only).
	//
	// Per-client observer takes precedence; otherwise fall back to the
	// process-wide DefaultObserver resolved AT CALL TIME so that
	// observers installed AFTER NewClient (the common server.New →
	// safehttp.SetDefaultObserver flow, vs. package-level var clients
	// constructed at init) are still seen.
	if obs := t.resolveObserver(); obs != nil {
		viaProxy, proxyHost := t.resolveProxy(req)
		channel := "direct"
		if viaProxy {
			channel = "proxy"
		}
		ev := EgressEvent{
			Method:    req.Method,
			Host:      host,
			Scheme:    req.URL.Scheme,
			Path:      req.URL.Path,
			Status:    status,
			Duration:  dur,
			ViaProxy:  viaProxy,
			ProxyHost: proxyHost,
			Channel:   channel,
			Outcome:   classifyOutcome(status, err),
			Err:       err,
		}
		if resp != nil && resp.Body != nil {
			// Bytes aren't known yet — wrap the body so the real count
			// (the caller's actual Read()s, not a Content-Length guess) is
			// available when it's closed, and emit there instead of here.
			// See countingBody's doc comment (extras.go) and
			// EgressObserver's timing doc (observer.go) for the full
			// rationale and caveats.
			resp.Body = &countingBody{
				ReadCloser: resp.Body,
				fallback:   responseBytes(resp),
				onClose: func(n int64) {
					ev.Bytes = n
					obs.ObserveEgress(ev)
				},
			}
		} else {
			// No body to wrap (error path, SSRF block, etc.) — emit now,
			// exactly as before this change.
			ev.Bytes = responseBytes(resp)
			obs.ObserveEgress(ev)
		}
	}

	// Async trace emit — never blocks the response. Snapshot the
	// fields needed so the goroutine doesn't race with the caller
	// consuming the response.
	if t.traceURL != "" {
		method := req.Method
		path := req.URL.Path
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		t.queueTrace(traceFields{
			Caller:     t.caller,
			Host:       host,
			Method:     method,
			Path:       path,
			Status:     status,
			DurationMs: dur.Milliseconds(),
			TS:         start.UTC().Format(time.RFC3339Nano),
			Err:        errStr,
		})
	}

	return resp, err
}

func requiredFetchCacheUnavailable(req *http.Request) *http.Response {
	body := []byte("required fetch cache unavailable")
	contentLength := int64(len(body))
	if req.Method == http.MethodHead {
		body = nil
	}
	return &http.Response{
		StatusCode:    http.StatusBadGateway,
		Status:        http.StatusText(http.StatusBadGateway),
		Header:        http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: contentLength,
		Request:       req,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
	}
}

func (t *extrasTransport) appendDegraded(host string) {
	if host == "" {
		return
	}
	t.degradedMu.Lock()
	defer t.degradedMu.Unlock()
	*t.degradedSink = append(*t.degradedSink, host+"-down")
}

func (t *extrasTransport) recordFailure(host string, status, retryAfter int) {
	if host == "" || (t.backoffURL == "" && !t.persistHostState) {
		return
	}
	now := t.failureNow()
	t.hostMu.Lock()
	defer t.hostMu.Unlock()
	t.pruneFailuresLocked(now)
	t.storeFailureLocked(host, hostFailure{
		status:            status,
		retryAfterSeconds: retryAfter,
		ts:                now,
	})
}

func (t *extrasTransport) clearFailure(host string) {
	t.hostMu.Lock()
	defer t.hostMu.Unlock()
	if t.hostState != nil {
		delete(t.hostState, host)
	}
}

func (t *extrasTransport) recentFailure(host string) (hostFailure, bool) {
	t.hostMu.Lock()
	defer t.hostMu.Unlock()
	if t.hostState == nil {
		return hostFailure{}, false
	}
	f, ok := t.hostState[host]
	if !ok {
		return hostFailure{}, false
	}
	if t.failureNow().Sub(f.ts) > hostFailureTTL {
		delete(t.hostState, host)
		return hostFailure{}, false
	}
	return f, true
}

// A full cache may be dropped: host state only avoids redundant coordinator
// consults and is not an authorization or circuit-breaking boundary.
const hostFailureCap = 8192

func (t *extrasTransport) failureNow() time.Time {
	if t.hostNow != nil {
		return t.hostNow()
	}
	return time.Now()
}

func (t *extrasTransport) pruneFailuresLocked(now time.Time) {
	if now.Before(t.nextHostPrune) {
		return
	}
	for host, failure := range t.hostState {
		if now.Sub(failure.ts) > hostFailureTTL {
			delete(t.hostState, host)
		}
	}
	t.nextHostPrune = now.Add(hostFailureTTL)
}

func (t *extrasTransport) storeFailureLocked(host string, failure hostFailure) {
	if _, exists := t.hostState[host]; !exists && len(t.hostState) >= hostFailureCap {
		t.hostState = nil
	}
	if t.hostState == nil {
		t.hostState = make(map[string]hostFailure)
	}
	t.hostState[host] = failure
}

// consultBackoff POSTs the coordinator within its connect+read budget,
// then sleeps up to wait_ms (capped by maxBackoffSleep). The reported
// consultation latency excludes the intentional backoff delay.
func (t *extrasTransport) consultBackoff(parentCtx context.Context, host string, fail hostFailure) (time.Duration, string, time.Duration) {
	start := time.Now()
	body := map[string]any{
		"host": host,
		"last_response": map[string]any{
			"status":             fail.status,
			"retry_after_header": fail.retryAfterSeconds,
			"ts":                 fail.ts.UTC().Format(time.RFC3339Nano),
		},
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return 0, "unreachable", time.Since(start)
	}

	// Bound the coordinator HTTP request independently of the advised sleep.
	overall := coordinatorConnectTimeout + coordinatorReadTimeout
	ctx, cancel := context.WithTimeout(parentCtx, overall)
	defer cancel()

	cli := coordinatorClient
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.backoffURL+"/backoff", bytes.NewReader(buf))
	if err != nil {
		return 0, "unreachable", time.Since(start)
	}
	req.Header.Set("Content-Type", "application/json")
	setServiceKey(req)
	resp, err := cli.Do(req)
	if err != nil {
		return 0, "unreachable", time.Since(start) // fail-open: silent fall-through
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "rejected", time.Since(start)
	}
	wait, err := backoffcoord.DecodeWait(resp.Body, maxBackoffSleep)
	if err != nil {
		return 0, "invalid_response", time.Since(start)
	}
	latency := time.Since(start)
	if wait == 0 {
		return 0, "consulted_no_wait", latency
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return wait, "consulted_waited", latency
	case <-parentCtx.Done():
		return 0, "cancelled", latency
	}
}

// emitTrace attempts delivery once; tracing must remain fail-open and
// must not retry a rejected payload. The outcome is counted separately
// from the caller's outbound HTTP status.
func (t *extrasTransport) emitTrace(parent context.Context, s traceFields) (outcome traceOutcome) {
	outcome = traceFailed
	defer func() {
		// Belt-and-braces: a panicking trace emit must never crash the
		// calling service or leak a panic value into logs.
		if recover() != nil {
			t.maybeLogTraceErr("panic")
			outcome = traceFailed
		}
	}()

	// The configured UA is retained when present. For clients without
	// one, the local process's configured graph identity is available
	// even when the caller constructed its client before server.New.
	fallback := ""
	if strings.TrimSpace(s.Caller) == "" {
		fallback = graph.ServiceID()
	}
	var valid bool
	s, valid = s.normalized(fallback)
	if !valid {
		t.maybeLogTraceErr("missing producer or target")
		return traceInvalid
	}

	// Tracer expects {"spans":[{...}]} with from_service/to_service
	// fields and an opaque trace_id/span_id. We mint a synthetic
	// pair here — full distributed-tracing IDs would require
	// context-propagation plumbing the caller doesn't have today.
	span := map[string]any{
		"trace_id":     randomID(),
		"span_id":      randomID(),
		"from_service": s.Caller,
		"to_service":   s.Host,
		"method":       s.Method,
		"path":         s.Path,
		"status":       s.Status,
		"duration_ms":  s.DurationMs,
		"ts":           s.TS,
	}
	if s.Err != "" {
		span["error"] = s.Err
	}
	body, err := json.Marshal(map[string]any{"spans": []any{span}})
	if err != nil {
		t.maybeLogTraceErr("marshal")
		return traceFailed
	}

	ctx, cancel := context.WithTimeout(parent, coordinatorConnectTimeout+coordinatorReadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.traceURL+"/traces", bytes.NewReader(body))
	if err != nil {
		t.maybeLogTraceErr("new request")
		return traceFailed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fleet-Trace-Contract", "2")
	setServiceKey(req)
	resp, err := coordinatorClient.Do(req)
	if err != nil {
		t.maybeLogTraceErr("post failed")
		return traceFailed
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		t.maybeLogTraceErr("collector rejected request (%d)", resp.StatusCode)
		return traceRejected
	}
	if resp.StatusCode >= 500 {
		t.maybeLogTraceErr("collector failed (%d)", resp.StatusCode)
		return traceFailed
	}
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || !traceAcknowledged(body) {
		t.maybeLogTraceErr("collector acknowledgement unconfirmed")
		return traceUnconfirmed
	}
	return traceAccepted
}

// traceAcknowledged accepts the canonical response envelope and the legacy
// bare accepted-count response, without treating any arbitrary 2xx as delivery.
func traceAcknowledged(body []byte) bool {
	var wire struct {
		Status   string          `json:"status"`
		Accepted *int            `json:"accepted"`
		Data     json.RawMessage `json:"data"`
		Error    json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &wire) != nil {
		return false
	}
	if wire.Status == "" && len(wire.Data) == 0 && len(wire.Error) == 0 {
		return wire.Accepted != nil && *wire.Accepted == 1
	}
	var ack struct {
		Accepted int `json:"accepted"`
	}
	return wire.Status == "success" && response.DecodeDataBytes(body, &ack) == nil && ack.Accepted == 1
}

// maybeLogTraceErr rate-limits trace-emit failure logs to at most
// once per minute per client so a down collector does not flood
// stderr.
func (t *extrasTransport) maybeLogTraceErr(format string, args ...any) {
	now := time.Now().Unix()
	prev := t.lastTraceErrLog.Load()
	if now-prev < 60 {
		return
	}
	if !t.lastTraceErrLog.CompareAndSwap(prev, now) {
		return
	}
	log.Printf("safehttp: trace emit failed: "+format, args...)
}

// resolveObserver returns the effective EgressObserver for this transport:
// the per-client one if set, else the process-wide DefaultObserver resolved
// AT CALL TIME (so an observer installed after NewClient — the common
// server.New → SetDefaultObserver flow, vs. a package-level var client built
// at init — is still seen). Shared by both the cache-hit and live-network
// RoundTrip paths so they resolve identically.
func (t *extrasTransport) resolveObserver() EgressObserver {
	if t.observer != nil {
		return t.observer
	}
	return DefaultObserver()
}

// resolveProxy mirrors what http.Transport will do internally: invoke the
// configured Proxy func to decide if this request goes through a proxy. We
// invoke the same function rather than introspect Transport state because
// it's the only source of truth for env-var resolution (NO_PROXY,
// HTTPS_PROXY vs HTTP_PROXY, scheme/host matching). Errors fall back to
// "direct"; that matches Go's own behaviour.
func (t *extrasTransport) resolveProxy(req *http.Request) (viaProxy bool, proxyHost string) {
	if t.proxyFn == nil {
		return false, ""
	}
	u, err := t.proxyFn(req)
	if err != nil || u == nil {
		return false, ""
	}
	return true, u.Host
}
