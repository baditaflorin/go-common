package capturestore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTouchFreshness(t *testing.T) {
	var gotPath, gotMethod string
	var gotReq FreshnessTouchRequest
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(Capture{
			ID: "cap_123",
			Metadata: Metadata{
				URL:                  "https://example.com/",
				ETag:                 gotReq.ETag,
				LastModified:         gotReq.LastModified,
				TTLSeconds:           *gotReq.TTLSeconds,
				NotModifiedCheckedAt: gotReq.CheckedAt,
				ExpiresAt:            gotReq.ExpiresAt,
			},
			BodyBytes: 42,
			SHA256:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			GzipBytes: 24,
		})
	}))
	defer s.Close()

	c, err := New(Config{URL: s.URL, Token: "test-token", Transport: s.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}
	ttl := int64(3600)
	got, err := c.TouchFreshness(context.Background(), "cap_123", FreshnessTouchRequest{
		CheckedAt:    "2026-12-19T20:00:00Z",
		TTLSeconds:   &ttl,
		ExpiresAt:    "2026-12-19T21:00:00Z",
		ETag:         `"v2"`,
		LastModified: "Sat, 19 Dec 2026 19:00:00 GMT",
	})
	if err != nil {
		t.Fatalf("TouchFreshness: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/captures/cap_123/freshness" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if got.ETag != `"v2"` || got.TTLSeconds != 3600 || got.NotModifiedCheckedAt != "2026-12-19T20:00:00Z" {
		t.Fatalf("unexpected capture: %+v", got)
	}
}

func TestTouchFreshnessRejectsInvalidID(t *testing.T) {
	c, err := New(Config{URL: "https://capsule.example.com", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.TouchFreshness(context.Background(), "../bad", FreshnessTouchRequest{}); err == nil {
		t.Fatal("expected error for invalid ID")
	}
}
