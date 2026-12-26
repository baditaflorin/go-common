package safehttp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/baditaflorin/go-common/response"
)

type backoffContractRoundTripper func(*http.Request) (*http.Response, error)

func (f backoffContractRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type backoffContractObserver func(BackoffEvent)

func (f backoffContractObserver) ObserveBackoff(e BackoffEvent) { f(e) }

func TestBackoffTransportNetworkFailureFleetEnvelope(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		outcome string
		waited  time.Duration
	}{
		{"valid fleet envelope", http.StatusOK, string(mustBackoffContractJSON(t, response.Success(map[string]any{"wait_ms": 40}))), "consulted_waited", 40 * time.Millisecond},
		{"explicit zero", http.StatusOK, `{"status":"success","data":{"wait_ms":0}}`, "consulted_no_wait", 0},
		{"legacy flat", http.StatusOK, `{"wait_ms":0}`, "consulted_no_wait", 0},
		{"bad payload rejection", http.StatusBadRequest, `{"status":"error","error":{"code":400}}`, "rejected", 0},
		{"missing wait", http.StatusOK, `{"status":"success","data":{}}`, "invalid_response", 0},
	}
	previous := DefaultBackoffObserver()
	t.Cleanup(func() { SetDefaultBackoffObserver(previous) })
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := make(chan *int, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var observation struct {
					LastResponse struct {
						Status *int `json:"status"`
					} `json:"last_response"`
				}
				if err := json.NewDecoder(r.Body).Decode(&observation); err != nil {
					t.Errorf("invalid emitted observation: %v", err)
				}
				status <- observation.LastResponse.Status
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var event BackoffEvent
			SetDefaultBackoffObserver(backoffContractObserver(func(e BackoffEvent) { event = e }))
			calls := 0
			tr := &extrasTransport{backoffURL: srv.URL, inner: backoffContractRoundTripper(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return nil, errors.New("synthetic network timeout")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			})}
			req := httptest.NewRequest(http.MethodGet, "http://upstream.invalid/", nil)
			if _, err := tr.RoundTrip(req); err == nil {
				t.Fatal("expected upstream network error")
			}
			start := time.Now()
			resp, err := tr.RoundTrip(req)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("coordinator interfered with upstream request: %v", err)
			}
			resp.Body.Close()
			select {
			case got := <-status:
				if got == nil || *got != 0 {
					t.Fatal("transport did not emit explicit status=0")
				}
			default:
				t.Fatal("coordinator was not consulted")
			}
			if event.PriorStatus != 0 || event.Outcome != tc.outcome || event.Waited != tc.waited {
				t.Fatalf("event=%+v, want outcome=%s wait=%v", event, tc.outcome, tc.waited)
			}
			elapsed := time.Since(start)
			if elapsed < tc.waited {
				t.Fatalf("retried too early: elapsed=%v, expected >=%v", elapsed, tc.waited)
			}
			if event.Waited > 0 && event.ConsultLatency+event.Waited > elapsed {
				t.Fatalf("consultation latency includes the intentional sleep: latency=%v wait=%v elapsed=%v", event.ConsultLatency, event.Waited, elapsed)
			}
		})
	}
}

func mustBackoffContractJSON(t *testing.T, data any) []byte {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
