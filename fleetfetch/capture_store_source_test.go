package fleetfetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCaptureStoreSourceFailsClosedAndOverridesPinnedLive(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if got := r.URL.Query().Get("source"); got != "capture-store" {
			t.Errorf("source=%q", got)
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	c := NewClient(WithCacheURL(server.URL), WithSource(SourceLive))
	ctx := WithRequestSource(context.Background(), SourceCaptureStore)
	resp, err := c.Get(ctx, "https://example.test/")
	if err == nil || resp != nil || hits != 1 || c.Stats().Fallbacks != 0 {
		t.Fatalf("response=%v err=%v cache requests=%d", resp, err, hits)
	}
}

func TestCaptureSharedUsesCacheQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("capture"); got != "shared" {
			t.Errorf("capture=%q", got)
		}
		w.Header().Set("X-FetchCache-Fetched-At", "2026-12-01T00:00:00Z")
		w.Header().Set("X-FetchCache-Capture-Outcome", "stored")
		w.Header().Set("X-FetchCache-Capture-ID", "capture_1")
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()
	c := NewClient(WithCacheURL(server.URL))
	if _, err := c.Get(WithCaptureShared(context.Background()), "https://example.test/"); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureStoreArchiveMissIsNotLiveFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-FetchCache-Source", "capture-store")
		w.Header().Set("X-CaptureStore-Capture-Found", "false")
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()
	c := NewClient(WithCacheURL(server.URL))
	resp, err := c.Get(WithRequestSource(context.Background(), SourceCaptureStore), "https://example.test/")
	if err != nil || resp == nil || resp.Status != http.StatusNotFound || resp.ViaFallback {
		t.Fatalf("response=%v err=%v", resp, err)
	}
}

func TestCaptureSharedRefusesMissingStorageReceipt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-FetchCache-Fetched-At", "2026-12-01T00:00:00Z")
		w.Header().Set("X-FetchCache-Capture-Outcome", "disabled")
		_, _ = w.Write([]byte("page"))
	}))
	defer server.Close()
	c := NewClient(WithCacheURL(server.URL))
	resp, err := c.Get(WithCaptureShared(context.Background()), "https://example.test/")
	if err == nil || resp != nil || c.Stats().Fallbacks != 0 {
		t.Fatalf("response=%v err=%v fallbacks=%d", resp, err, c.Stats().Fallbacks)
	}
}

func TestFleetCorpusRequiresDistinctWireModeAndReceipt(t *testing.T) {
	ack := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("source") != "fleet-capture-store" {
			t.Errorf("source=%q", r.URL.Query().Get("source"))
		}
		if ack {
			w.Header().Set("X-FetchCache-Capture-Corpus", "fleet")
		}
		w.Header().Set("X-FetchCache-Source", "capture-store")
		w.Header().Set("X-FetchCache-Fetched-At", "2026-12-01T00:00:00Z")
		_, _ = w.Write([]byte("stored"))
	}))
	defer server.Close()
	client := NewClient(WithCacheURL(server.URL))
	ctx := WithFleetCaptureCorpus(WithRequestSource(context.Background(), SourceCaptureStore))
	if response, err := client.Get(ctx, "https://example.test/"); err == nil || response != nil {
		t.Fatalf("missing receipt: response=%v err=%v", response, err)
	}
	ack = true
	if response, err := client.Get(ctx, "https://example.test/"); err != nil || string(response.Body) != "stored" {
		t.Fatalf("response=%v err=%v", response, err)
	}
	if client.Stats().Fallbacks != 0 {
		t.Fatal("archive request fell back")
	}
}

func TestFleetSharedUsesDistinctWireModeAndDenialDoesNotPoisonOtherRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("capture") == "fleet-shared" {
			w.Header().Set("X-FetchCache-Capture-Corpus-Error", "denied")
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		w.Header().Set("X-FetchCache-Fetched-At", "2026-12-01T00:00:00Z")
		_, _ = w.Write([]byte("normal"))
	}))
	defer server.Close()
	client := NewClient(WithCacheURL(server.URL))
	ctx := WithFleetCaptureCorpus(WithCaptureShared(context.Background()))
	if response, err := client.Get(ctx, "https://example.test/"); err == nil || response != nil {
		t.Fatalf("response=%v err=%v", response, err)
	}
	if response, err := client.Get(context.Background(), "https://example.test/"); err != nil || string(response.Body) != "normal" {
		t.Fatalf("ordinary request response=%v err=%v", response, err)
	}
}

func TestArchiveErrorLabelsIdentifyRequestedPolicy(t *testing.T) {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rejected", http.StatusBadRequest)
	}))
	defer cache.Close()
	client := NewClient(WithCacheURL(cache.URL))
	for _, tc := range []struct {
		source Source
		shared bool
		want   string
	}{
		{SourceCaptureStore, false, "Capture Store"},
		{SourceCommonCrawl, false, "Common Crawl"},
		{SourceLive, true, "shared capture"},
	} {
		ctx := WithRequestSource(context.Background(), tc.source)
		if tc.shared {
			ctx = WithCaptureShared(ctx)
		}
		_, err := client.Get(ctx, "https://example.test/")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("source=%q shared=%v got %v, want error naming %s", tc.source, tc.shared, err, tc.want)
		}
	}
}
