package readthrough

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/baditaflorin/go-common/capturestore"
)

const (
	defaultListLimit        = 25
	defaultWriteBackTimeout = 5 * time.Second
	defaultBodyKind         = "website_response"
	defaultSourceService    = "capsule-readthrough"
)

// Source describes how a read-through Get was satisfied.
type Source string

const (
	SourceCacheHit      Source = "cache_hit"
	SourceRevalidated   Source = "revalidated"
	SourceOriginFetch   Source = "origin_fetch"
	SourceStaleFallback Source = "stale_fallback"
)

// Store is the subset of capturestore.Client needed by the read-through cache.
// *capturestore.Client satisfies this interface directly.
type Store interface {
	List(ctx context.Context, o capturestore.ListOptions) (capturestore.ListResult, error)
	DownloadCapture(ctx context.Context, capture capturestore.Capture) ([]byte, error)
	Create(ctx context.Context, m capturestore.Metadata, body []byte) (capturestore.CreateResult, error)
}

// FreshnessToucher is optionally implemented by stores that support extending
// freshness/TTL metadata on 304 Not Modified without rewriting the body.
// *capturestore.Client satisfies this interface directly.
type FreshnessToucher interface {
	TouchFreshness(ctx context.Context, id string, req capturestore.FreshnessTouchRequest) (capturestore.Capture, error)
}

// FetchRequest is passed to FetchFunc on a cache miss or stale entry.
// When a stale capture exists, IfNoneMatch and IfModifiedSince are populated
// from its stored ETag / LastModified metadata for conditional revalidation.
type FetchRequest struct {
	URL             string
	IfNoneMatch     string
	IfModifiedSince string
}

// FetchResponse is returned by FetchFunc.
// Set NotModified=true (or StatusCode=http.StatusNotModified) when the origin
// confirmed the stale capture is still current.
type FetchResponse struct {
	StatusCode     int
	Body           []byte
	ContentType    string
	ETag           string
	LastModified   string
	TTL            time.Duration
	NotModified    bool
	Latency        time.Duration
	Outcome        string
	Recipe         string
	Settings       map[string]string
	RequestedRoute capturestore.RequestedRoute
	RouteVerified  bool
	Attempts       []capturestore.RouteAttempt
	RequestID      string
	BodyKind       string
}

// FetchFunc performs the origin fetch when the capsule has no fresh capture.
type FetchFunc func(ctx context.Context, req FetchRequest) (FetchResponse, error)

// Options configures a Cache or an individual Get call.
type Options struct {
	// Namespace scopes capsule lookups and write-backs.
	Namespace string
	// MaxAge is the maximum acceptable age for a cached capture.
	// If <= 0, the capture's own ExpiresAt / TTLSeconds metadata determines freshness
	// (and captures without explicit expiry metadata are treated as fresh).
	MaxAge time.Duration
	// AllowStaleOnError serves a stale cached capture if FetchFunc returns a
	// non-context error.
	AllowStaleOnError bool
	// WriteBackTimeout bounds capsule Create and TouchFreshness calls.
	// Defaults to 5s.
	WriteBackTimeout time.Duration
	// WriteBackAsync runs capsule write-back / freshness touches in a background
	// goroutine instead of blocking Get. Use Cache.Wait() to drain in-flight writes.
	WriteBackAsync bool
	// SkipWriteBackStatuses lists HTTP status codes that should not be written
	// back to the capsule (e.g. 429, 500, 502, 503). HTTP 304 is never written
	// back as a new body.
	SkipWriteBackStatuses []int
	// SourceService identifies the calling service in written capture metadata.
	SourceService string
	// SourceVersion identifies the calling service version in written capture metadata.
	SourceVersion string
	// BodyKind defaults to "website_response".
	BodyKind string
	// ListLimit bounds how many recent domain captures are inspected when
	// matching an exact URL. Defaults to 25 (capped at 100).
	ListLimit int
	// OnWriteBackError is invoked when a write-back or freshness touch fails
	// (especially useful when WriteBackAsync is enabled).
	OnWriteBackError func(rawURL string, err error)
	// Now overrides the wall clock for deterministic testing.
	Now func() time.Time
}

// Result is returned by Cache.Get.
type Result struct {
	Body         []byte
	Capture      capturestore.Capture
	StatusCode   int
	ContentType  string
	ETag         string
	LastModified string
	Source       Source
	WrittenBack  bool
	WriteBackErr error
}

// Cache is a fleet-wide read-through cache client over a capture store.
type Cache struct {
	store Store
	opts  Options
	wg    sync.WaitGroup
}

// New constructs a Cache backed by store and default options.
func New(store Store, opts Options) (*Cache, error) {
	if store == nil {
		return nil, errors.New("readthrough: nil store")
	}
	return &Cache{store: store, opts: opts}, nil
}

// Wait blocks until all in-flight asynchronous write-backs have completed.
func (c *Cache) Wait() {
	c.wg.Wait()
}

// Get returns a fresh body for rawURL from the capsule when available, or
// invokes fetchFn on miss/expiry with conditional validators and writes back
// the result. Per-call override options replace non-zero fields of the Cache defaults.
func (c *Cache) Get(ctx context.Context, rawURL string, fetchFn FetchFunc, override ...Options) (Result, error) {
	if c == nil || c.store == nil {
		return Result{}, errors.New("readthrough: nil cache")
	}
	if fetchFn == nil {
		return Result{}, errors.New("readthrough: nil fetch function")
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Hostname() == "" {
		return Result{}, errors.New("readthrough: URL must be http or https with a hostname")
	}

	opts := c.resolveOptions(override...)
	now := opts.now()

	// Step 1: Look up latest capture matching this URL in the capsule.
	candidate, found := c.lookupLatest(ctx, opts, parsedURL.Hostname(), rawURL)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	// Step 2: Serve immediately on fresh hit (zero external HTTP fetch).
	if found && isFresh(candidate, opts.MaxAge, now) {
		body, dlErr := c.store.DownloadCapture(ctx, candidate)
		if dlErr == nil {
			return Result{
				Body:         body,
				Capture:      candidate,
				StatusCode:   candidate.HTTPStatus,
				ContentType:  candidate.ContentType,
				ETag:         candidate.ETag,
				LastModified: candidate.LastModified,
				Source:       SourceCacheHit,
			}, nil
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		// If download failed, fall through to origin fetch rather than failing the request.
	}

	// Step 3: Miss or stale -> invoke FetchFunc with conditional validators when available.
	req := FetchRequest{URL: rawURL}
	if found {
		req.IfNoneMatch = candidate.ETag
		req.IfModifiedSince = candidate.LastModified
	}

	resp, fetchErr := fetchFn(ctx, req)
	if fetchErr != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if opts.AllowStaleOnError && found {
			body, dlErr := c.store.DownloadCapture(ctx, candidate)
			if dlErr == nil {
				return Result{
					Body:         body,
					Capture:      candidate,
					StatusCode:   candidate.HTTPStatus,
					ContentType:  candidate.ContentType,
					ETag:         candidate.ETag,
					LastModified: candidate.LastModified,
					Source:       SourceStaleFallback,
				}, nil
			}
		}
		return Result{}, fetchErr
	}

	// Step 4: Handle 304 Not Modified by refreshing freshness without re-downloading/rewriting body.
	if (resp.NotModified || resp.StatusCode == http.StatusNotModified) && found {
		body, dlErr := c.store.DownloadCapture(ctx, candidate)
		if dlErr != nil {
			return Result{}, fmt.Errorf("readthrough: download revalidated capture %s: %w", candidate.ID, dlErr)
		}
		checkedAt := opts.now()
		ttl := effectiveTTL(resp.TTL, opts.MaxAge, candidate.TTLSeconds)
		touchReq := buildTouchRequest(checkedAt, ttl, resp.ETag, resp.LastModified)

		updatedCapture := candidate
		updatedCapture.NotModifiedCheckedAt = touchReq.CheckedAt
		if touchReq.ETag != "" {
			updatedCapture.ETag = touchReq.ETag
		}
		if touchReq.LastModified != "" {
			updatedCapture.LastModified = touchReq.LastModified
		}
		if touchReq.TTLSeconds != nil {
			updatedCapture.TTLSeconds = *touchReq.TTLSeconds
		}
		if touchReq.ExpiresAt != "" {
			updatedCapture.ExpiresAt = touchReq.ExpiresAt
		}

		res := Result{
			Body:         body,
			Capture:      updatedCapture,
			StatusCode:   candidate.HTTPStatus,
			ContentType:  candidate.ContentType,
			ETag:         updatedCapture.ETag,
			LastModified: updatedCapture.LastModified,
			Source:       SourceRevalidated,
		}

		if toucher, ok := c.store.(FreshnessToucher); ok {
			if opts.WriteBackAsync {
				c.wg.Add(1)
				go func() {
					defer c.wg.Done()
					tCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opts.WriteBackTimeout)
					defer cancel()
					if _, err := toucher.TouchFreshness(tCtx, candidate.ID, touchReq); err != nil && opts.OnWriteBackError != nil {
						opts.OnWriteBackError(rawURL, err)
					}
				}()
			} else {
				tCtx, cancel := context.WithTimeout(ctx, opts.WriteBackTimeout)
				touched, err := toucher.TouchFreshness(tCtx, candidate.ID, touchReq)
				cancel()
				if err != nil {
					res.WriteBackErr = err
					if opts.OnWriteBackError != nil {
						opts.OnWriteBackError(rawURL, err)
					}
				} else {
					res.Capture = touched
					res.ETag = touched.ETag
					res.LastModified = touched.LastModified
					res.WrittenBack = true
				}
			}
		}
		return res, nil
	}

	// Step 5: Origin fetch succeeded with a body; write back unless skipped.
	res := Result{
		Body:         resp.Body,
		StatusCode:   resp.StatusCode,
		ContentType:  resp.ContentType,
		ETag:         resp.ETag,
		LastModified: resp.LastModified,
		Source:       SourceOriginFetch,
	}

	if shouldSkipWriteBack(resp.StatusCode, opts.SkipWriteBackStatuses) {
		return res, nil
	}

	fetchedAt := opts.now()
	meta := buildMetadata(rawURL, resp, opts, fetchedAt)
	bodyCopy := append([]byte(nil), resp.Body...)

	if opts.WriteBackAsync {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			wbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opts.WriteBackTimeout)
			defer cancel()
			if _, err := c.store.Create(wbCtx, meta, bodyCopy); err != nil && opts.OnWriteBackError != nil {
				opts.OnWriteBackError(rawURL, err)
			}
		}()
		return res, nil
	}

	wbCtx, cancel := context.WithTimeout(ctx, opts.WriteBackTimeout)
	created, wbErr := c.store.Create(wbCtx, meta, bodyCopy)
	cancel()
	if wbErr != nil {
		res.WriteBackErr = wbErr
		if opts.OnWriteBackError != nil {
			opts.OnWriteBackError(rawURL, wbErr)
		}
	} else {
		res.Capture = created.Capture
		res.WrittenBack = true
	}
	return res, nil
}

func (c *Cache) lookupLatest(ctx context.Context, opts Options, host, rawURL string) (capturestore.Capture, bool) {
	listRes, err := c.store.List(ctx, capturestore.ListOptions{
		Namespace: opts.Namespace,
		Domain:    host,
		Limit:     opts.ListLimit,
	})
	if err != nil {
		return capturestore.Capture{}, false
	}
	var best capturestore.Capture
	var bestTime time.Time
	found := false
	for _, cap := range listRes.Captures {
		if cap.URL != rawURL {
			continue
		}
		if cap.BodyKind != "" && cap.BodyKind != opts.BodyKind {
			continue
		}
		ts := captureTimestamp(cap)
		if !found || ts.After(bestTime) {
			best = cap
			bestTime = ts
			found = true
		}
	}
	return best, found
}

func (c *Cache) resolveOptions(overrides ...Options) Options {
	out := c.opts
	for _, ov := range overrides {
		if ov.Namespace != "" {
			out.Namespace = ov.Namespace
		}
		if ov.MaxAge != 0 {
			out.MaxAge = ov.MaxAge
		}
		if ov.AllowStaleOnError {
			out.AllowStaleOnError = true
		}
		if ov.WriteBackTimeout > 0 {
			out.WriteBackTimeout = ov.WriteBackTimeout
		}
		if ov.WriteBackAsync {
			out.WriteBackAsync = true
		}
		if len(ov.SkipWriteBackStatuses) > 0 {
			out.SkipWriteBackStatuses = ov.SkipWriteBackStatuses
		}
		if ov.SourceService != "" {
			out.SourceService = ov.SourceService
		}
		if ov.SourceVersion != "" {
			out.SourceVersion = ov.SourceVersion
		}
		if ov.BodyKind != "" {
			out.BodyKind = ov.BodyKind
		}
		if ov.ListLimit > 0 {
			out.ListLimit = ov.ListLimit
		}
		if ov.OnWriteBackError != nil {
			out.OnWriteBackError = ov.OnWriteBackError
		}
		if ov.Now != nil {
			out.Now = ov.Now
		}
	}
	if out.WriteBackTimeout <= 0 {
		out.WriteBackTimeout = defaultWriteBackTimeout
	}
	if out.ListLimit <= 0 {
		out.ListLimit = defaultListLimit
	}
	if out.ListLimit > 100 {
		out.ListLimit = 100
	}
	if out.BodyKind == "" {
		out.BodyKind = defaultBodyKind
	}
	if out.SourceService == "" {
		out.SourceService = defaultSourceService
	}
	return out
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

func isFresh(c capturestore.Capture, maxAge time.Duration, now time.Time) bool {
	if maxAge > 0 {
		ts := captureTimestamp(c)
		if ts.IsZero() {
			return false
		}
		return now.Sub(ts) <= maxAge
	}
	if c.ExpiresAt != "" {
		if exp, err := parseTimestamp(c.ExpiresAt); err == nil {
			return !now.After(exp)
		}
	}
	if c.TTLSeconds > 0 {
		ts := captureTimestamp(c)
		if ts.IsZero() {
			return false
		}
		return now.Sub(ts) <= time.Duration(c.TTLSeconds)*time.Second
	}
	return true
}

func captureTimestamp(c capturestore.Capture) time.Time {
	var best time.Time
	for _, raw := range []string{c.NotModifiedCheckedAt, c.FetchedAt, c.CreatedAt} {
		if raw == "" {
			continue
		}
		if ts, err := parseTimestamp(raw); err == nil && ts.After(best) {
			best = ts
		}
	}
	return best
}

func parseTimestamp(raw string) (time.Time, error) {
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, err
	}
	return ts.UTC(), nil
}

func effectiveTTL(respTTL, maxAge time.Duration, existingTTLSeconds int64) time.Duration {
	if respTTL > 0 {
		return respTTL
	}
	if maxAge > 0 {
		return maxAge
	}
	if existingTTLSeconds > 0 {
		return time.Duration(existingTTLSeconds) * time.Second
	}
	return 0
}

func buildTouchRequest(checkedAt time.Time, ttl time.Duration, etag, lastModified string) capturestore.FreshnessTouchRequest {
	req := capturestore.FreshnessTouchRequest{
		CheckedAt:    checkedAt.UTC().Format(time.RFC3339Nano),
		ETag:         etag,
		LastModified: lastModified,
	}
	if ttl > 0 {
		secs := int64(ttl / time.Second)
		if secs < 1 {
			secs = 1
		}
		req.TTLSeconds = &secs
		req.ExpiresAt = checkedAt.UTC().Add(time.Duration(secs) * time.Second).Format(time.RFC3339Nano)
	}
	return req
}

func shouldSkipWriteBack(status int, skip []int) bool {
	if status == http.StatusNotModified {
		return true
	}
	for _, code := range skip {
		if status == code {
			return true
		}
	}
	return false
}

func buildMetadata(rawURL string, resp FetchResponse, opts Options, fetchedAt time.Time) capturestore.Metadata {
	bodySum := sha256.Sum256(resp.Body)
	idemInput := fmt.Sprintf("%s|%s|%d|%s|%x", opts.Namespace, rawURL, fetchedAt.UnixNano(), hex.EncodeToString(bodySum[:8]), resp.StatusCode)
	idemSum := sha256.Sum256([]byte(idemInput))
	idemKey := "rt_" + hex.EncodeToString(idemSum[:16])

	reqID := resp.RequestID
	if reqID == "" {
		reqID = idemKey
	}
	outcome := resp.Outcome
	if outcome == "" {
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			outcome = "ok"
		} else {
			outcome = "http_error"
		}
	}
	bodyKind := resp.BodyKind
	if bodyKind == "" {
		bodyKind = opts.BodyKind
	}
	settings := resp.Settings
	if settings == nil {
		settings = map[string]string{}
	}
	attempts := resp.Attempts
	if attempts == nil {
		attempts = []capturestore.RouteAttempt{}
	}
	ns := opts.Namespace
	if ns == "" {
		ns = "default"
	}

	m := capturestore.Metadata{
		IdempotencyKey: idemKey,
		Namespace:      ns,
		SourceService:  opts.SourceService,
		SourceVersion:  opts.SourceVersion,
		RequestID:      reqID,
		URL:            rawURL,
		FetchedAt:      fetchedAt.UTC().Format(time.RFC3339Nano),
		HTTPStatus:     resp.StatusCode,
		ContentType:    resp.ContentType,
		LatencyMS:      resp.Latency.Milliseconds(),
		Recipe:         resp.Recipe,
		Settings:       settings,
		RequestedRoute: resp.RequestedRoute,
		RouteVerified:  resp.RouteVerified,
		Outcome:        outcome,
		Attempts:       attempts,
		BodyKind:       bodyKind,
		ETag:           resp.ETag,
		LastModified:   resp.LastModified,
	}
	ttl := effectiveTTL(resp.TTL, opts.MaxAge, 0)
	if ttl > 0 {
		secs := int64(ttl / time.Second)
		if secs < 1 {
			secs = 1
		}
		m.TTLSeconds = secs
		m.ExpiresAt = fetchedAt.UTC().Add(time.Duration(secs) * time.Second).Format(time.RFC3339Nano)
	}
	return m
}
