package backoffcoord

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/baditaflorin/go-common/response"
)

func TestConsultFleetEnvelope(t *testing.T) {
	tests := []struct {
		name string
		wait int64
		want time.Duration
	}{
		{"retry-after", 250, 250 * time.Millisecond},
		{"healthy zero", 0, 0},
		{"circuit open capped", 300_000, 500 * time.Millisecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(response.Success(map[string]any{"wait_ms": tc.wait, "classification": "server-error"}))
			}))
			defer srv.Close()
			var ev Event
			c := (&Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxWait: 500 * time.Millisecond}).SetObserver(observerFunc(func(e Event) { ev = e }))
			res, err := c.Consult(context.Background(), "fixture.invalid", Failure{Status: 0})
			if err != nil || res.FellOpen || res.Wait != tc.want {
				t.Fatalf("result=%+v err=%v, want wait=%v", res, err, tc.want)
			}
			wantOutcome := "no_wait"
			if tc.want > 0 {
				wantOutcome = "waited"
			}
			if ev.Outcome != wantOutcome {
				t.Fatalf("outcome=%q, want %q", ev.Outcome, wantOutcome)
			}
		})
	}
}

func TestConsultContractFailureIsObservable(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		outcome string
	}{
		{"rejected", http.StatusBadRequest, `{"status":"error","error":{"code":400}}`, "rejected"},
		{"missing wait", http.StatusOK, `{"status":"success","data":{"streak":1}}`, "invalid_response"},
		{"null wait", http.StatusOK, `{"status":"success","data":{"wait_ms":null}}`, "invalid_response"},
		{"negative wait", http.StatusOK, `{"status":"success","data":{"wait_ms":-1}}`, "invalid_response"},
		{"error envelope with flat wait", http.StatusOK, `{"status":"error","error":{"code":500},"wait_ms":100}`, "invalid_response"},
		{"malformed", http.StatusOK, `{"wait_ms":`, "invalid_response"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var ev Event
			c := (&Client{BaseURL: srv.URL, HTTP: srv.Client()}).SetObserver(observerFunc(func(e Event) { ev = e }))
			res, err := c.Consult(context.Background(), "fixture.invalid", Failure{Status: 500})
			if err != nil || !res.FellOpen || res.Wait != 0 || ev.Outcome != tc.outcome {
				t.Fatalf("result=%+v err=%v event=%+v, want fail-open outcome=%s", res, err, ev, tc.outcome)
			}
		})
	}
}

func TestDecodeWaitContractLimits(t *testing.T) {
	tests := []struct {
		name string
		body string
		want time.Duration
		bad  bool
	}{
		{"overflow-sized advice", `{"status":"success","data":{"wait_ms":9223372036854775807}}`, 500 * time.Millisecond, false},
		{"legacy positive advice", `{"wait_ms":125}`, 125 * time.Millisecond, false},
		{"legacy explicit zero", `{"wait_ms":0}`, 0, false},
		{"wrong status on envelope", `{"status":"pending","data":{"wait_ms":10}}`, 0, true},
		{"missing envelope status", `{"data":{"wait_ms":10},"wait_ms":10}`, 0, true},
		{"null body", `null`, 0, true},
		{"oversized reply", `{"wait_ms":10,"padding":"` + strings.Repeat("x", maxDecisionBytes) + `"}`, 0, true},
		{"trailing JSON", `{"wait_ms":10}{}`, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeWait(strings.NewReader(tc.body), 500*time.Millisecond)
			if tc.bad != (err != nil) || got != tc.want {
				t.Fatalf("got wait=%v err=%v, want wait=%v bad=%t", got, err, tc.want, tc.bad)
			}
		})
	}
}
