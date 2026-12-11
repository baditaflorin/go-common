package fleetfetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baditaflorin/go-common/header"
)

// elsewhere is the server a relayed redirect points at. Following the redirect
// would send it this client's key, JWT-SVID, caller and forwarded headers.
type elsewhere struct {
	*httptest.Server
	reqs atomic.Int32
}

func newElsewhere(t *testing.T) *elsewhere {
	t.Helper()
	e := &elsewhere{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.reqs.Add(1)
		if r.Header.Get(header.APIKey) != "" || r.Header.Get(SPIFFEJWTHeader) != "" {
			t.Errorf("the Location host received the cache credentials")
		}
		_, _ = w.Write([]byte("elsewhere"))
	}))
	t.Cleanup(e.Close)
	return e
}

// relayingCache answers every fetch with status and, when location is set, that
// Location: with receipt, the way the fetch cache writes a renderer's 3xx;
// without, the way a redirect of the cache's own would look. It checks that the
// request carried the key and the JWT-SVID, so a client that followed the
// redirect would have had them to send on.
func relayingCache(t *testing.T, status int, location string, receipt bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get(header.APIKey) == "" || r.Header.Get(SPIFFEJWTHeader) == "" {
			t.Errorf("cache request without key or JWT-SVID")
		}
		if receipt {
			w.Header().Set("X-FetchCache-Hit", "false")
			w.Header().Set("X-FetchCache-Fetched-At", time.Now().UTC().Format(time.RFC3339))
		}
		if location != "" {
			w.Header().Set("Location", location)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type refusingTransport struct{ calls *atomic.Int32 }

func (r refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("direct egress refused")
}

func redirectTestClient(cacheURL string, fallback *http.Client, opts ...Option) *Client {
	return NewClient(append([]Option{
		WithCacheURL(cacheURL), WithAPIKey("k1234567890"), WithCaller("redirect-test"),
		WithIdentity(&fakeIdentity{life: 5 * time.Minute}, ""), WithFallbackClient(fallback),
		WithTimeout(3 * time.Second),
	}, opts...)...)
}

// A redirect relayed by the cache is never followed: the Location host gets no
// request, so none of the client's credentials. The fetch takes the cache-failure
// path instead: with a fallback that refuses direct egress it is an error, and with
// an ordinary one it is the direct fetch of the target, without credentials.
// The same holds for a redirect without the cache's receipt (the cache's own).
func TestRelayedRedirectIsNeverFollowed(t *testing.T) {
	SetDefaultIdentity(nil, "")
	type relayed struct {
		status  int
		receipt bool
	}
	cases := []relayed{{http.StatusFound, false}}
	for _, status := range []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	} {
		cases = append(cases, relayed{status, true})
	}
	for _, tc := range cases {
		status := tc.status
		name := http.StatusText(status)
		if !tc.receipt {
			name += " without receipt"
		}
		t.Run(name+"/refusing fallback", func(t *testing.T) {
			there := newElsewhere(t)
			cache, cacheCalls := relayingCache(t, status, there.URL+"/next", tc.receipt)
			var refused atomic.Int32
			c := redirectTestClient(cache.URL, &http.Client{Transport: refusingTransport{&refused}})

			resp, err := c.GetWithHeaders(context.Background(), "https://origin.example/", http.Header{"Accept": {"text/html"}})
			if err == nil {
				t.Fatalf("Get returned status %d, want an error", resp.Status)
			}
			if !strings.Contains(err.Error(), "relayed redirect") {
				t.Fatalf("error %q does not say the cache relayed a redirect", err)
			}
			if strings.Contains(err.Error(), there.URL) {
				t.Fatalf("error %q names the Location", err)
			}
			if n := there.reqs.Load(); n != 0 {
				t.Fatalf("Location host got %d requests, want 0", n)
			}
			if cacheCalls.Load() != 1 || refused.Load() != 1 {
				t.Fatalf("cache calls = %d, fallback calls = %d; want 1 and 1", cacheCalls.Load(), refused.Load())
			}
			if s := c.Stats(); s.Fallbacks != 1 || s.Errors != 1 || s.Misses != 0 {
				t.Fatalf("stats = %+v, want 1 fallback, 1 error, no miss", s)
			}
		})
		t.Run(name+"/direct fallback", func(t *testing.T) {
			there := newElsewhere(t)
			cache, _ := relayingCache(t, status, there.URL+"/next", tc.receipt)
			var originReqs atomic.Int32
			var leaked atomic.Bool
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				originReqs.Add(1)
				leaked.Store(r.Header.Get(header.APIKey) != "" || r.Header.Get(SPIFFEJWTHeader) != "" || r.Header.Get(header.FleetCaller) != "")
				_, _ = w.Write([]byte("direct"))
			}))
			defer origin.Close()
			c := redirectTestClient(cache.URL, &http.Client{Timeout: 3 * time.Second})

			resp, err := c.Get(context.Background(), origin.URL)
			if err != nil {
				t.Fatal(err)
			}
			if !resp.ViaFallback || resp.Status != http.StatusOK || string(resp.Body) != "direct" {
				t.Fatalf("got status %d, ViaFallback %v, body %q; want the direct fetch", resp.Status, resp.ViaFallback, resp.Body)
			}
			if n := there.reqs.Load(); n != 0 {
				t.Fatalf("Location host got %d requests, want 0", n)
			}
			if originReqs.Load() != 1 || leaked.Load() {
				t.Fatalf("origin requests = %d, credentials sent to origin = %v", originReqs.Load(), leaked.Load())
			}
		})
	}
}

// An archive-only fetch never goes live: a relayed redirect is an error, with no
// request to the Location host and none to the fallback. That holds for each
// archive-only request: Common Crawl, the Capture Store and a shared capture.
func TestRelayedRedirectArchiveOnlyIsAnError(t *testing.T) {
	SetDefaultIdentity(nil, "")
	for _, tc := range []struct {
		name  string
		opts  []Option
		ctx   func(context.Context) context.Context
		label string
	}{
		{"Common Crawl", []Option{WithSource(SourceCommonCrawl)}, func(ctx context.Context) context.Context { return ctx }, "Common Crawl"},
		{"Capture Store", nil, func(ctx context.Context) context.Context { return WithRequestSource(ctx, SourceCaptureStore) }, "Capture Store"},
		{"shared capture", nil, WithCaptureShared, "shared capture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			there := newElsewhere(t)
			cache, _ := relayingCache(t, http.StatusFound, there.URL+"/next", true)
			var fallbackCalls atomic.Int32
			c := redirectTestClient(cache.URL, &http.Client{Transport: refusingTransport{&fallbackCalls}}, tc.opts...)

			resp, err := c.Get(tc.ctx(context.Background()), "https://origin.example/")
			if err == nil {
				t.Fatalf("Get returned status %d, want an error", resp.Status)
			}
			if !strings.Contains(err.Error(), tc.label+" cache relayed redirect") {
				t.Fatalf("error %q does not say the %s cache relayed a redirect", err, tc.label)
			}
			if there.reqs.Load() != 0 || fallbackCalls.Load() != 0 {
				t.Fatalf("Location host requests = %d, fallback calls = %d; want 0 and 0", there.reqs.Load(), fallbackCalls.Load())
			}
		})
	}
}

// A 3xx that net/http would not have followed is the response, as before: a 304
// (no Location), a 300 even with a Location, and a 302 without one.
func TestUnfollowedRedirectStatusIsTheResponse(t *testing.T) {
	SetDefaultIdentity(nil, "")
	for _, tc := range []struct {
		status      int
		hasLocation bool
	}{{http.StatusNotModified, false}, {http.StatusMultipleChoices, true}, {http.StatusFound, false}} {
		name := http.StatusText(tc.status)
		if !tc.hasLocation {
			name += " without Location"
		}
		t.Run(name, func(t *testing.T) {
			there := newElsewhere(t)
			location := ""
			if tc.hasLocation {
				location = there.URL + "/choice"
			}
			cache, _ := relayingCache(t, tc.status, location, true)
			var fallbackCalls atomic.Int32
			c := redirectTestClient(cache.URL, &http.Client{Transport: refusingTransport{&fallbackCalls}})

			resp, err := c.Get(context.Background(), "https://origin.example/")
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status != tc.status || resp.ViaFallback {
				t.Fatalf("got status %d, ViaFallback %v; want %d from the cache", resp.Status, resp.ViaFallback, tc.status)
			}
			if resp.Header.Get("Location") != location {
				t.Fatalf("Location = %q, want %q", resp.Header.Get("Location"), location)
			}
			if there.reqs.Load() != 0 || fallbackCalls.Load() != 0 {
				t.Fatalf("Location host requests = %d, fallback calls = %d; want 0 and 0", there.reqs.Load(), fallbackCalls.Load())
			}
			if s := c.Stats(); s.Misses != 1 || s.Fallbacks != 0 || s.Errors != 0 {
				t.Fatalf("stats = %+v, want one miss", s)
			}
		})
	}
}

// A cache URL ending in "/" still reaches the cache. Without the trim every
// request would go to "//fetch", the cache's ServeMux would answer with a
// redirect to "/fetch", and the client, which follows none, would fall back.
func TestCacheURLTrailingSlashReachesTheCache(t *testing.T) {
	SetDefaultIdentity(nil, "")
	mux := http.NewServeMux()
	var fetches atomic.Int32
	mux.HandleFunc("/fetch", func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Header().Set("X-FetchCache-Hit", "true")
		w.Header().Set("X-FetchCache-Fetched-At", time.Now().UTC().Format(time.RFC3339))
		_, _ = w.Write([]byte("cached"))
	})
	cache := httptest.NewServer(mux)
	defer cache.Close()
	var fallbackCalls atomic.Int32
	c := redirectTestClient(cache.URL+"/", &http.Client{Transport: refusingTransport{&fallbackCalls}})

	resp, err := c.Get(context.Background(), "https://origin.example/")
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Hit || string(resp.Body) != "cached" || fetches.Load() != 1 || fallbackCalls.Load() != 0 {
		t.Fatalf("hit=%v body=%q cache fetches=%d fallback calls=%d; want the cached answer", resp.Hit, resp.Body, fetches.Load(), fallbackCalls.Load())
	}
}
