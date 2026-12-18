package fleetfetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayRateLimitOptInAndProvenance(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		enabled, receipt, duplicate, marker, malformed bool
		status                                         int
		source                                         Source
		wantError, wantFallback                        bool
	}{
		{name: "opted-in", enabled: true, marker: true, status: 429, wantError: true},
		{name: "archive", enabled: true, marker: true, status: 429, source: SourceCommonCrawl, wantError: true},
		{name: "default unchanged", marker: true, status: 429, wantFallback: true},
		{name: "no marker", enabled: true, status: 429, wantError: true},
		{name: "duplicate marker", enabled: true, marker: true, duplicate: true, status: 429, wantError: true},
		{name: "malformed marker", enabled: true, marker: true, malformed: true, status: 429, wantError: true},
		{name: "origin receipt wins", enabled: true, marker: true, receipt: true, status: 429},
		{name: "other status", enabled: true, marker: true, status: 400, wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); w.WriteHeader(200) }))
			defer origin.Close()
			cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.marker {
					value := "rate-limited"
					if tc.malformed {
						value = "untrusted"
					}
					w.Header().Add("X-Fleet-Cache-Admission", value)
				}
				if tc.duplicate {
					w.Header().Add("X-Fleet-Cache-Admission", "rate-limited")
				}
				if tc.receipt {
					w.Header().Set("X-FetchCache-Fetched-At", time.Now().UTC().Format(time.RFC3339))
				}
				w.Header().Set("Retry-After", "99999")
				w.WriteHeader(tc.status)
			}))
			defer cache.Close()
			opts := []Option{WithCacheURL(cache.URL), WithFallbackClient(origin.Client()), WithSource(tc.source)}
			if tc.enabled {
				opts = append(opts, WithGatewayRateLimit())
			}
			c := NewClient(opts...)
			result, err := c.Get(context.Background(), origin.URL)
			if tc.wantError {
				var limited *GatewayRateLimitError
				if !errors.As(err, &limited) || !errors.Is(err, ErrGatewayRateLimited) {
					t.Fatalf("expected rate limit, got %v", err)
				}
				if tc.marker && !tc.duplicate && !tc.malformed {
					if limited.RetryAfter != "300" {
						t.Fatalf("wire retry hint was not capped: %q", limited.RetryAfter)
					}
					if d, ok := limited.RetryDelay(time.Now()); !ok || d != 5*time.Minute {
						t.Fatalf("delay=%v ok=%v", d, ok)
					}
				} else if limited.RetryAfter != "" {
					t.Fatalf("untrusted retry hint: %q", limited.RetryAfter)
				}
				if result != nil || hits.Load() != 0 {
					t.Fatalf("unexpected result or direct origin: %+v %d", result, hits.Load())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantFallback {
				if result == nil || !result.ViaFallback || hits.Load() != 1 {
					t.Fatalf("fallback=%+v origin=%d", result, hits.Load())
				}
			} else if result == nil || result.Status != tc.status || result.ViaFallback || hits.Load() != 0 {
				t.Fatalf("receipt response=%+v origin=%d", result, hits.Load())
			}
		})
	}
}

func TestGatewayRateLimitRetryDelay(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		raw   string
		delay time.Duration
		ok    bool
	}{{"garbage", 0, false}, {"-1", 0, false}, {"+1", 0, false}, {"1", time.Second, true}, {now.Add(10 * time.Minute).Format(http.TimeFormat), 5 * time.Minute, true}, {now.Add(10 * time.Second).Format(http.TimeFormat), 10 * time.Second, true}} {
		got, ok := (&GatewayRateLimitError{RetryAfter: tc.raw}).RetryDelay(now)
		if got != tc.delay || ok != tc.ok {
			t.Errorf("%q: %v %v", tc.raw, got, ok)
		}
	}
}
