package safehttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestLegacyTraceEmissionBoundsSlowCollectorAndStops(t *testing.T) {
	started := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	emitter := newLegacyTraceEmitter(2)
	tr := &extrasTransport{traceURL: server.URL, traceEmitter: emitter}
	for range 2 {
		tr.queueTrace(traceFields{Host: "example.com", Caller: "test-service"})
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("collector request did not start")
		}
	}
	for range 1000 {
		tr.queueTrace(traceFields{Host: "example.com", Caller: "test-service"})
	}
	if got := emitter.snapshot(); got.InFlight != 2 || got.Dropped != 1000 {
		t.Fatalf("sender stats=%+v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := emitter.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if got := emitter.snapshot().InFlight; got != 0 {
		t.Fatalf("shutdown retained %d emissions", got)
	}
	tr.queueTrace(traceFields{Host: "example.com", Caller: "test-service"})
	if got := emitter.snapshot().Dropped; got != 1001 {
		t.Fatalf("post-shutdown dropped=%d", got)
	}
	if err := emitter.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyTraceShutdownHonorsDeadlineWithoutWaiterGoroutine(t *testing.T) {
	emitter := newLegacyTraceEmitter(1)
	if _, ok := emitter.acquire(); !ok {
		t.Fatal("first admission refused")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := emitter.shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown err=%v", err)
	}
	emitter.release(traceFailed)
	if err := emitter.shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkLegacyTraceDrop(b *testing.B) {
	emitter := newLegacyTraceEmitter(1)
	_, _ = emitter.acquire()
	tr := &extrasTransport{traceEmitter: emitter}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tr.queueTrace(traceFields{Host: "example.com", Caller: "test-service"})
	}
	b.StopTimer()
	emitter.release(traceFailed)
	_ = emitter.shutdown(context.Background())
}

func TestTraceFieldsNormalization(t *testing.T) {
	got, valid := (traceFields{Host: "example.com"}).normalized("configured-service")
	if !valid || got.Caller != "configured-service" || got.Method != http.MethodGet || got.Path != "/" {
		t.Fatalf("root/default normalization: %+v valid=%v", got, valid)
	}
	got, valid = (traceFields{Caller: "configured-UA", Host: "example.com", Method: http.MethodHead, Path: "/probe"}).normalized("other-service")
	if !valid || got.Caller != "configured-UA" || got.Method != http.MethodHead || got.Path != "/probe" {
		t.Fatalf("explicit trace fields were not preserved: %+v valid=%v", got, valid)
	}
	if _, ok := (traceFields{Host: "example.com"}).normalized(""); ok {
		t.Fatal("missing producer accepted")
	}
	if _, ok := (traceFields{Caller: "service"}).normalized(""); ok {
		t.Fatal("missing target accepted")
	}
}

func TestTraceAcknowledged(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"status":"success","data":{"accepted":1}}`, true},
		{`{"accepted":1}`, true},
		{`{"status":"success","data":{"accepted":0}}`, false},
		{`{"status":"success","data":{"accepted":2}}`, false},
		{`{"status":"error","accepted":1}`, false},
		{`{"status":"success","accepted":1}`, false},
		{`{"accepted":1,"error":null}`, false},
		{`{"data":{"accepted":1}}`, false},
		{`not JSON`, false},
	} {
		if got := traceAcknowledged([]byte(tc.body)); got != tc.want {
			t.Errorf("traceAcknowledged(%s) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestLegacyTraceEmissionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		noTarget bool
		want     traceOutcome
	}{
		{"canonical", 200, `{"status":"success","data":{"accepted":1}}`, false, traceAccepted},
		{"legacy", 200, `{"accepted":1}`, false, traceAccepted},
		{"permanent rejection", 400, `{"status":"error","error":{"error_code":"trace.missing_path"}}`, false, traceRejected},
		{"server failed", 503, `unavailable`, false, traceFailed},
		{"ack absent", 200, `{"status":"success","data":{}}`, false, traceUnconfirmed},
		{"unexpected response", 200, `not JSON`, false, traceUnconfirmed},
		{"invalid local target", 200, `{"accepted":1}`, true, traceInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var received atomic.Int32
			tracer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received.Add(1)
				var msg struct {
					Spans []struct {
						Caller string `json:"from_service"`
						Path   string `json:"path"`
						Method string `json:"method"`
					} `json:"spans"`
				}
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil || len(msg.Spans) != 1 {
					t.Errorf("invalid emitted span shape: %v", err)
				} else if sp := msg.Spans[0]; sp.Caller != "test-service" || sp.Path != "/" || sp.Method != http.MethodGet {
					t.Errorf("incorrect emitted span: %+v", sp)
				}
				if got := r.Header.Get("X-Fleet-Trace-Contract"); got != "2" {
					t.Errorf("contract header = %q, want 2", got)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer tracer.Close()
			emitter := newLegacyTraceEmitter(1)
			tr := &extrasTransport{traceURL: tracer.URL, traceEmitter: emitter}
			fields := traceFields{Host: "example.com", Caller: "test-service"}
			if tc.noTarget {
				fields.Host = ""
			}
			tr.queueTrace(fields)
			deadline := time.After(3 * time.Second)
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for emitter.snapshot().InFlight != 0 {
				select {
				case <-deadline:
					t.Fatal("trace delivery did not finish")
				case <-ticker.C:
				}
			}
			if err := emitter.shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := emitter.snapshot()
			want := TraceEmissionStats{Admitted: 1}
			switch tc.want {
			case traceAccepted:
				want.Accepted = 1
			case traceRejected:
				want.Rejected = 1
			case traceFailed:
				want.Failed = 1
			case traceInvalid:
				want.Invalid = 1
			case traceUnconfirmed:
				want.Unconfirmed = 1
			}
			if got != want {
				t.Errorf("terminal stats = %+v, want %+v", got, want)
			}
			wantRequests := int32(1)
			if tc.noTarget {
				wantRequests = 0
			}
			if got := received.Load(); got != wantRequests {
				t.Errorf("collector calls = %d, want %d (no retry)", got, wantRequests)
			}
		})
	}
}
