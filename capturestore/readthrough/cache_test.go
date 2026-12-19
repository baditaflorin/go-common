package readthrough

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/baditaflorin/go-common/capturestore"
)

type mockStore struct {
	mu          sync.Mutex
	captures    map[string]capturestore.Capture
	bodies      map[string][]byte
	listCalls   int
	createCalls int
	touchCalls  int
	listErr     error
	createErr   error
	touchErr    error
	nextID      int
}

func newMockStore() *mockStore {
	return &mockStore{
		captures: map[string]capturestore.Capture{},
		bodies:   map[string][]byte{},
	}
}

func (m *mockStore) seed(c capturestore.Capture, body []byte) capturestore.Capture {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.ID == "" {
		m.nextID++
		c.ID = fmt.Sprintf("cap_%d", m.nextID)
	}
	sum := sha256.Sum256(body)
	c.SHA256 = hex.EncodeToString(sum[:])
	c.BodyBytes = int64(len(body))
	if c.GzipBytes == 0 {
		c.GzipBytes = int64(len(body))
	}
	if c.BodyKind == "" {
		c.BodyKind = defaultBodyKind
	}
	m.captures[c.ID] = c
	m.bodies[c.ID] = append([]byte(nil), body...)
	return c
}

func (m *mockStore) List(_ context.Context, o capturestore.ListOptions) (capturestore.ListResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++
	if m.listErr != nil {
		return capturestore.ListResult{}, m.listErr
	}
	var out []capturestore.Capture
	for _, c := range m.captures {
		if o.Namespace != "" && c.Namespace != o.Namespace {
			continue
		}
		if o.Domain != "" {
			u, err := url.Parse(c.URL)
			if err != nil || u.Hostname() != o.Domain {
				continue
			}
		}
		out = append(out, c)
	}
	return capturestore.ListResult{Captures: out, Total: int64(len(out)), Limit: o.Limit}, nil
}

func (m *mockStore) DownloadCapture(_ context.Context, c capturestore.Capture) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bodies[c.ID]
	if !ok {
		return nil, errors.New("body not found")
	}
	return append([]byte(nil), b...), nil
}

func (m *mockStore) Create(_ context.Context, meta capturestore.Metadata, body []byte) (capturestore.CreateResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	if m.createErr != nil {
		return capturestore.CreateResult{}, m.createErr
	}
	m.nextID++
	id := fmt.Sprintf("cap_%d", m.nextID)
	sum := sha256.Sum256(body)
	c := capturestore.Capture{
		ID:        id,
		Metadata:  meta,
		BodyBytes: int64(len(body)),
		SHA256:    hex.EncodeToString(sum[:]),
		GzipBytes: int64(len(body)),
		CreatedAt: meta.FetchedAt,
	}
	m.captures[id] = c
	m.bodies[id] = append([]byte(nil), body...)
	return capturestore.CreateResult{Capture: c}, nil
}

func (m *mockStore) TouchFreshness(_ context.Context, id string, req capturestore.FreshnessTouchRequest) (capturestore.Capture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.touchCalls++
	if m.touchErr != nil {
		return capturestore.Capture{}, m.touchErr
	}
	c, ok := m.captures[id]
	if !ok {
		return capturestore.Capture{}, errors.New("not found")
	}
	if req.CheckedAt != "" {
		c.NotModifiedCheckedAt = req.CheckedAt
	}
	if req.ETag != "" {
		c.ETag = req.ETag
	}
	if req.LastModified != "" {
		c.LastModified = req.LastModified
	}
	if req.TTLSeconds != nil {
		c.TTLSeconds = *req.TTLSeconds
	}
	if req.ExpiresAt != "" {
		c.ExpiresAt = req.ExpiresAt
	}
	m.captures[id] = c
	return c, nil
}

func TestFreshHitSkipsOriginFetch(t *testing.T) {
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	st := newMockStore()
	st.seed(capturestore.Capture{
		Metadata: capturestore.Metadata{
			Namespace:   "domainscope",
			URL:         "https://example.com/about",
			FetchedAt:   now.Add(-5 * time.Minute).Format(time.RFC3339),
			HTTPStatus:  200,
			ContentType: "text/html",
			ETag:        `"v1"`,
		},
	}, []byte("<html>cached</html>"))

	cache, err := New(st, Options{
		Namespace: "domainscope",
		MaxAge:    time.Hour,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	originCalls := 0
	res, err := cache.Get(context.Background(), "https://example.com/about", func(context.Context, FetchRequest) (FetchResponse, error) {
		originCalls++
		return FetchResponse{}, errors.New("should not be called")
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if originCalls != 0 {
		t.Fatalf("expected 0 origin calls, got %d", originCalls)
	}
	if res.Source != SourceCacheHit {
		t.Fatalf("expected SourceCacheHit, got %s", res.Source)
	}
	if string(res.Body) != "<html>cached</html>" || res.StatusCode != 200 || res.ETag != `"v1"` {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestMissAndSyncWriteBack(t *testing.T) {
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	st := newMockStore()
	cache, err := New(st, Options{
		Namespace:     "domainscope",
		SourceService: "enrichment",
		MaxAge:        30 * time.Minute,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := cache.Get(context.Background(), "https://example.com/pricing", func(_ context.Context, req FetchRequest) (FetchResponse, error) {
		if req.IfNoneMatch != "" || req.IfModifiedSince != "" {
			t.Errorf("expected empty validators on miss, got %+v", req)
		}
		return FetchResponse{
			StatusCode:   200,
			Body:         []byte("<html>pricing</html>"),
			ContentType:  "text/html",
			ETag:         `"p1"`,
			LastModified: "Sat, 19 Dec 2026 19:00:00 GMT",
			Latency:      45 * time.Millisecond,
		}, nil
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if res.Source != SourceOriginFetch || !res.WrittenBack || res.WriteBackErr != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	if st.createCalls != 1 {
		t.Fatalf("expected 1 create call, got %d", st.createCalls)
	}
	if res.Capture.ETag != `"p1"` || res.Capture.TTLSeconds != 1800 {
		t.Fatalf("expected freshness metadata written back, got %+v", res.Capture)
	}

	// Second call should now be a fresh cache hit with zero origin fetches.
	second, err := cache.Get(context.Background(), "https://example.com/pricing", func(context.Context, FetchRequest) (FetchResponse, error) {
		t.Fatal("origin should not be called after write-back")
		return FetchResponse{}, nil
	})
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if second.Source != SourceCacheHit || string(second.Body) != "<html>pricing</html>" {
		t.Fatalf("unexpected second result: %+v", second)
	}
}

func TestStaleHitConditional304RefreshesWithoutRewritingBody(t *testing.T) {
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	st := newMockStore()
	seeded := st.seed(capturestore.Capture{
		Metadata: capturestore.Metadata{
			Namespace:    "domainscope",
			URL:          "https://example.com/contact",
			FetchedAt:    now.Add(-2 * time.Hour).Format(time.RFC3339),
			HTTPStatus:   200,
			ContentType:  "text/html",
			ETag:         `"c1"`,
			LastModified: "Sat, 19 Dec 2026 17:00:00 GMT",
			TTLSeconds:   3600,
		},
	}, []byte("<html>contact</html>"))

	cache, err := New(st, Options{
		Namespace: "domainscope",
		MaxAge:    time.Hour,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotReq FetchRequest
	res, err := cache.Get(context.Background(), "https://example.com/contact", func(_ context.Context, req FetchRequest) (FetchResponse, error) {
		gotReq = req
		return FetchResponse{
			StatusCode:  http.StatusNotModified,
			NotModified: true,
			ETag:        `"c1"`,
		}, nil
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotReq.IfNoneMatch != `"c1"` || gotReq.IfModifiedSince != "Sat, 19 Dec 2026 17:00:00 GMT" {
		t.Fatalf("conditional validators not forwarded: %+v", gotReq)
	}
	if res.Source != SourceRevalidated || !res.WrittenBack {
		t.Fatalf("expected revalidated result, got %+v", res)
	}
	if string(res.Body) != "<html>contact</html>" {
		t.Fatalf("unexpected body: %q", string(res.Body))
	}
	if st.createCalls != 0 {
		t.Fatalf("304 must not rewrite body via Create; got %d create calls", st.createCalls)
	}
	if st.touchCalls != 1 {
		t.Fatalf("expected 1 TouchFreshness call, got %d", st.touchCalls)
	}
	if res.Capture.ID != seeded.ID || res.Capture.NotModifiedCheckedAt == "" {
		t.Fatalf("expected updated capture freshness, got %+v", res.Capture)
	}

	// Next call 10 minutes later should now be a fresh cache hit!
	now = now.Add(10 * time.Minute)
	hit, err := cache.Get(context.Background(), "https://example.com/contact", func(context.Context, FetchRequest) (FetchResponse, error) {
		t.Fatal("origin should not be called after 304 revalidation")
		return FetchResponse{}, nil
	})
	if err != nil {
		t.Fatalf("post-304 Get: %v", err)
	}
	if hit.Source != SourceCacheHit {
		t.Fatalf("expected SourceCacheHit after 304 touch, got %s", hit.Source)
	}
}

func TestStaleFallbackOnOriginError(t *testing.T) {
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	st := newMockStore()
	st.seed(capturestore.Capture{
		Metadata: capturestore.Metadata{
			Namespace:   "domainscope",
			URL:         "https://example.com/",
			FetchedAt:   now.Add(-3 * time.Hour).Format(time.RFC3339),
			HTTPStatus:  200,
			ContentType: "text/html",
		},
	}, []byte("<html>stale-home</html>"))

	cache, err := New(st, Options{
		Namespace:         "domainscope",
		MaxAge:            time.Hour,
		AllowStaleOnError: true,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := cache.Get(context.Background(), "https://example.com/", func(context.Context, FetchRequest) (FetchResponse, error) {
		return FetchResponse{}, errors.New("upstream 503")
	})
	if err != nil {
		t.Fatalf("expected stale fallback, got err: %v", err)
	}
	if res.Source != SourceStaleFallback || string(res.Body) != "<html>stale-home</html>" {
		t.Fatalf("unexpected fallback result: %+v", res)
	}

	// Without AllowStaleOnError, error must propagate.
	strictCache, _ := New(st, Options{
		Namespace:         "domainscope",
		MaxAge:            time.Hour,
		AllowStaleOnError: false,
		Now:               func() time.Time { return now },
	})
	if _, err := strictCache.Get(context.Background(), "https://example.com/", func(context.Context, FetchRequest) (FetchResponse, error) {
		return FetchResponse{}, errors.New("upstream 503")
	}); err == nil {
		t.Fatal("expected error when AllowStaleOnError is false")
	}
}

func TestSkipWriteBackStatusesAndAsyncWriteBack(t *testing.T) {
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	st := newMockStore()
	cache, err := New(st, Options{
		Namespace:             "domainscope",
		MaxAge:                time.Hour,
		SkipWriteBackStatuses: []int{429, 500, 503},
		Now:                   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := cache.Get(context.Background(), "https://example.com/rate-limited", func(context.Context, FetchRequest) (FetchResponse, error) {
		return FetchResponse{StatusCode: 429, Body: []byte("slow down")}, nil
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if res.WrittenBack || st.createCalls != 0 {
		t.Fatalf("expected 429 to skip write-back; writtenBack=%v calls=%d", res.WrittenBack, st.createCalls)
	}

	// Async write-back path.
	asyncCache, _ := New(st, Options{
		Namespace:      "domainscope",
		MaxAge:         time.Hour,
		WriteBackAsync: true,
		Now:            func() time.Time { return now },
	})
	_, err = asyncCache.Get(context.Background(), "https://example.com/async", func(context.Context, FetchRequest) (FetchResponse, error) {
		return FetchResponse{StatusCode: 200, Body: []byte("async-ok")}, nil
	})
	if err != nil {
		t.Fatalf("async Get: %v", err)
	}
	asyncCache.Wait()
	if st.createCalls != 1 {
		t.Fatalf("expected 1 async create call after Wait, got %d", st.createCalls)
	}
}

func TestContextCancellation(t *testing.T) {
	st := newMockStore()
	st.seed(capturestore.Capture{
		Metadata: capturestore.Metadata{
			Namespace: "domainscope",
			URL:       "https://example.com/cancel",
			FetchedAt: time.Now().Add(-5 * time.Hour).Format(time.RFC3339),
		},
	}, []byte("stale"))

	cache, _ := New(st, Options{
		Namespace:         "domainscope",
		MaxAge:            time.Hour,
		AllowStaleOnError: true,
	})

	// Pre-canceled context returns immediately.
	preCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.Get(preCtx, "https://example.com/cancel", func(context.Context, FetchRequest) (FetchResponse, error) {
		t.Fatal("fetch must not run on canceled context")
		return FetchResponse{}, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Mid-fetch cancellation must NOT fall back to stale.
	midCtx, midCancel := context.WithCancel(context.Background())
	if _, err := cache.Get(midCtx, "https://example.com/cancel", func(ctx context.Context, _ FetchRequest) (FetchResponse, error) {
		midCancel()
		return FetchResponse{}, ctx.Err()
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on mid-fetch cancel, got %v", err)
	}
}
