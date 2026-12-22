package proxysupplier

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// quotaFake is a stand-in for the Webshare account API: the proxy list (so the catalog refresh of the
// pools succeeds), /subscription/plan/, /subscription/ and /stats/aggregate/. Like the live API
// it answers /stats/aggregate/ for ANY plan id, with another plan's figures for one that is
// cancelled or unknown (foreignFigure).
type quotaFake struct {
	srv *httptest.Server

	mu                 sync.Mutex
	plans              []map[string]any
	planStatus         int // non-zero: /subscription/plan/ answers this status
	subscription       map[string]any
	subscriptionStatus int
	used               map[string]any // plan id -> bandwidth_total; nil value answers {} (no field)
	foreignFigure      float64
	statsStatus        int // non-zero: /stats/aggregate/ answers this status
	retryAfter         string
	planPages          map[string]string // raw query of /subscription/plan/ -> JSON body override
	redirectPlansTo    string            // non-empty: /subscription/plan/ answers 302 to it

	hits       map[string]int
	statsAsked []string
	queries    []string
	auth       map[string]int
}

func newQuotaFake(t *testing.T) *quotaFake {
	t.Helper()
	f := &quotaFake{
		hits: map[string]int{}, auth: map[string]int{}, used: map[string]any{},
		subscription:  map[string]any{"start_date": "2026-12-01T00:00:00Z", "end_date": "2099-01-01T00:00:00Z"},
		foreignFigure: 9.99e11,
	}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *quotaFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !strings.HasPrefix(r.URL.Path, "/api/v2/") {
		// The proxy list the pools' catalog refresh reads.
		_ = json.NewEncoder(w).Encode(webshareListResponse{Results: []webshareEntry{{Username: "u", Password: "p", ProxyAddress: "192.0.2.1", Port: 8000, Valid: true}}})
		return
	}
	f.hits[r.URL.Path]++
	f.auth[r.Header.Get("Authorization")]++
	switch r.URL.Path {
	case "/api/v2/subscription/plan/":
		if f.redirectPlansTo != "" {
			http.Redirect(w, r, f.redirectPlansTo, http.StatusFound)
			return
		}
		if f.planStatus != 0 {
			w.WriteHeader(f.planStatus)
			return
		}
		if body, ok := f.planPages[r.URL.RawQuery]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"count": len(f.plans), "next": nil, "previous": nil, "results": f.plans})
	case "/api/v2/subscription/":
		if f.subscriptionStatus != 0 {
			w.WriteHeader(f.subscriptionStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(f.subscription)
	case "/api/v2/stats/aggregate/":
		plan := r.URL.Query().Get("plan_id")
		f.statsAsked = append(f.statsAsked, plan)
		f.queries = append(f.queries, r.URL.RawQuery)
		if f.statsStatus != 0 {
			if f.retryAfter != "" {
				w.Header().Set("Retry-After", f.retryAfter)
			}
			w.WriteHeader(f.statsStatus)
			return
		}
		v, ok := f.used[plan]
		switch {
		case !ok:
			_ = json.NewEncoder(w).Encode(map[string]any{"bandwidth_total": f.foreignFigure})
		case v == nil:
			_, _ = w.Write([]byte(`{"requests_total": 5}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"bandwidth_total": v, "requests_total": 5})
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *quotaFake) set(fn func(f *quotaFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *quotaFake) hitCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *quotaFake) apiHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.hits {
		n += c
	}
	return n
}

func (f *quotaFake) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.statsAsked...)
}

func quotaPlan(id int64, status string, limitGB any) map[string]any {
	return map[string]any{"id": id, "status": status, "bandwidth_limit": limitGB, "proxy_type": "datacenter"}
}

// quotaTiming is a fast cadence: stats every 20 ms, the plan listing effectively once (a test that
// wants it repeated shortens AccountInterval).
func quotaTiming() webshareQuotaTiming {
	return webshareQuotaTiming{
		StatsInterval: 20 * time.Millisecond, AccountInterval: time.Hour, AccountRetryBase: 20 * time.Millisecond,
		SampleStaleAfter: 5 * time.Second, PlanStaleAfter: 10 * time.Second, RateLimitFloor: 150 * time.Millisecond,
	}
}

// startQuotaSupplier builds a webshare_multi supplier whose catalog and quota both talk to f and
// starts its quota pollers through NewFromConfig, the way a service does.
func startQuotaSupplier(t *testing.T, f *quotaFake, timing webshareQuotaTiming, pools ...WebsharePoolConfig) *webshareMultiSupplier {
	t.Helper()
	withWebshareDirectBaseURL(t, f.srv.URL)
	origRoot, origTiming := webshareQuotaAPIRoot, webshareQuotaDefaultTiming
	webshareQuotaAPIRoot, webshareQuotaDefaultTiming = f.srv.URL+"/api/v2/", timing
	t.Cleanup(func() { webshareQuotaAPIRoot, webshareQuotaDefaultTiming = origRoot, origTiming })
	sup := NewFromConfig(Config{Supplier: "webshare_multi", WebsharePoolsFile: writePoolConfig(t, pools...), WebshareQuotaPoll: true})
	m, ok := sup.(*webshareMultiSupplier)
	if !ok {
		t.Fatalf("supplier = %T, want webshare_multi", sup)
	}
	t.Cleanup(m.Close) // runs before the restore above
	return m
}

func bandwidthOf(m *webshareMultiSupplier, pool string) WebshareBandwidth {
	for _, st := range m.WebsharePoolStates() {
		if st.PoolID == pool {
			return st.Bandwidth
		}
	}
	return WebshareBandwidth{}
}

func quotaEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// syncBuffer is a log sink the pollers can write to while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureQuotaLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

func TestWebshareQuotaReportsUsedLimitAndSampleAge(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 1.14e12
	})
	dir := t.TempDir()
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, dir, "legacy-dc", "legacy", PoolClassDC, "13462661", 0))

	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "legacy-dc").Known })
	bw := bandwidthOf(m, "legacy-dc")
	if bw.UsedBytes != 1.14e12 {
		t.Errorf("UsedBytes = %v, want 1.14e12 (bandwidth_total is bytes)", bw.UsedBytes)
	}
	if bw.LimitBytes != 5000*(1<<30) {
		t.Errorf("LimitBytes = %v, want 5000 x 2^30 (Webshare's GB is 2^30 bytes)", bw.LimitBytes)
	}
	if !bw.HasSample || bw.SampleAgeSeconds < 0 || bw.SampleAgeSeconds > 2 {
		t.Errorf("sample age = %v (has sample %v), want a fresh one", bw.SampleAgeSeconds, bw.HasSample)
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !bw.TermStart.Equal(want) {
		t.Errorf("TermStart = %v, want %v", bw.TermStart, want)
	}
	if bw.TermEnd.IsZero() {
		t.Error("TermEnd was not read from /subscription/")
	}

	// The aggregate is asked for the current term only: the plan id and nothing else, in particular no
	// timestamp (a window before the subscription's start_date is a request error). Every API call carries
	// the pool's key as a Token header.
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) == 0 {
		t.Fatal("no /stats/aggregate/ request seen")
	}
	for _, q := range f.queries {
		if q != "plan_id=13462661" {
			t.Errorf("aggregate query = %q, want exactly plan_id=13462661", q)
		}
	}
	if len(f.auth) != 1 || f.auth["Token key-legacy-dc"] == 0 {
		t.Errorf("Authorization headers seen = %v, want only the pool's own key", f.auth)
	}
}

func TestWebshareQuotaTwoPoolsOnOneAccountShareThePlanListing(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{
			quotaPlan(15142612, "active", 3204), quotaPlan(15142550, "active", 250), quotaPlan(13462661, "active", 5000),
			quotaPlan(14895467, "cancelled", 3204),
		}
		f.used["15142612"], f.used["15142550"], f.used["13462661"] = 2.2e9, 1.7e6, 1.14e12
	})
	dir := t.TempDir()
	quality := poolConfig(t, dir, "quality-dc", "quality", PoolClassDC, "15142612", 0)
	isp := poolConfig(t, dir, "static-isp", "quality", PoolClassResidential, "15142550", 0)
	isp.APIKeyFile = quality.APIKeyFile // the same Webshare account: one API key
	legacy := poolConfig(t, dir, "legacy-dc", "legacy", PoolClassDC, "13462661", 0)
	m := startQuotaSupplier(t, f, quotaTiming(), quality, isp, legacy)

	quotaEventually(t, "three known readings", func() bool {
		return bandwidthOf(m, "quality-dc").Known && bandwidthOf(m, "static-isp").Known && bandwidthOf(m, "legacy-dc").Known
	})
	for pool, want := range map[string][2]float64{
		"quality-dc": {2.2e9, 3204 << 30}, "static-isp": {1.7e6, 250 << 30}, "legacy-dc": {1.14e12, 5000 << 30},
	} {
		if bw := bandwidthOf(m, pool); bw.UsedBytes != want[0] || bw.LimitBytes != want[1] {
			t.Errorf("%s: used %v of %v, want %v of %v", pool, bw.UsedBytes, bw.LimitBytes, want[0], want[1])
		}
	}
	// Let every pool poll several more times, so a per-pool listing would show.
	quotaEventually(t, "several aggregate polls", func() bool { return len(f.asked()) >= 12 })

	// Two accounts, three pools: the plan listing and the subscription are read once per account, not per pool.
	if got := f.hitCount("/api/v2/subscription/plan/"); got != 2 {
		t.Errorf("plan listing requested %d times for 2 accounts, want 2", got)
	}
	if got := f.hitCount("/api/v2/subscription/"); got != 2 {
		t.Errorf("subscription requested %d times for 2 accounts, want 2", got)
	}
	for _, id := range f.asked() {
		if id != "15142612" && id != "15142550" && id != "13462661" {
			t.Errorf("aggregate asked for plan %q, which no pool is configured with", id)
		}
	}
}

func TestWebshareQuotaCancelledOrUnknownPlanIsNeverTrusted(t *testing.T) {
	logs := captureQuotaLog(t)
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		// 14895467 was quality-dc before its plan was re-customised; 14895468 is not in the listing at all.
		f.plans = []map[string]any{quotaPlan(15142612, "active", 3204), quotaPlan(14895467, "cancelled", 3204)}
		f.used["15142612"] = 2.2e9
		f.foreignFigure = 2.2e9 // what the live API answers for such a plan id: another plan's figures
	})
	dir := t.TempDir()
	active := poolConfig(t, dir, "quality-dc", "quality", PoolClassDC, "15142612", 0)
	cancelled := poolConfig(t, dir, "old-quality", "quality", PoolClassDC, "14895467", 0)
	unknown := poolConfig(t, dir, "old-isp", "quality", PoolClassResidential, "14895468", 0)
	for _, p := range []*WebsharePoolConfig{&cancelled, &unknown} {
		p.APIKeyFile = active.APIKeyFile
	}
	m := startQuotaSupplier(t, f, quotaTiming(), active, cancelled, unknown)

	quotaEventually(t, "the active plan's reading and a few polls", func() bool {
		return bandwidthOf(m, "quality-dc").Known && len(f.asked()) >= 10
	})
	for _, id := range f.asked() {
		if id != "15142612" {
			t.Fatalf("aggregate asked for plan %q: a plan that is not active must not be polled (the API would answer with another plan's figures)", id)
		}
	}
	for _, pool := range []string{"old-quality", "old-isp"} {
		if bw := bandwidthOf(m, pool); bw.Known || bw.HasSample || bw.UsedBytes != 0 || bw.LimitBytes != 0 {
			t.Errorf("%s reads %+v, want no reading at all", pool, bw)
		}
	}
	// One line per streak, naming the pool and never the plan id or the key.
	out := logs.String()
	for _, want := range []string{`pool "old-quality"`, `pool "old-isp"`} {
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%s logged %d times, want once per streak\n%s", want, n, out)
		}
	}
	for _, secret := range []string{"14895467", "14895468", "15142612", "key-"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaks %q:\n%s", secret, out)
		}
	}
}

func TestWebshareQuotaLimitZeroIsAbsentNotZero(t *testing.T) {
	for name, limit := range map[string]any{"zero": 0, "null": nil, "missing": "omit"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaFake(t)
			plan := quotaPlan(13462661, "active", limit)
			if limit == "omit" {
				delete(plan, "bandwidth_limit")
			}
			f.set(func(f *quotaFake) {
				f.plans = []map[string]any{plan}
				f.used["13462661"] = 1e9
			})
			m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
			quotaEventually(t, "the plan listing", func() bool { return f.hitCount("/api/v2/subscription/plan/") >= 1 })
			time.Sleep(150 * time.Millisecond)
			if bw := bandwidthOf(m, "legacy-dc"); bw.Known || bw.HasSample {
				t.Errorf("limit %s: reading %+v, want none", name, bw)
			}
			if n := len(f.asked()); n != 0 {
				t.Errorf("limit %s: %d aggregate polls for a plan without a limit, want none", name, n)
			}
		})
	}
}

func TestWebshareQuotaRateLimitKeepsLastSampleAndLogsOncePerStreak(t *testing.T) {
	logs := captureQuotaLog(t)
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 100.0
	})
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "legacy-dc").Known })

	f.set(func(f *quotaFake) { f.statsStatus = http.StatusTooManyRequests })
	before := len(f.asked())
	time.Sleep(700 * time.Millisecond)
	attempts := len(f.asked()) - before

	// A 429 pauses the account for the floor (150 ms here) instead of polling every 20 ms: about 5
	// attempts in 700 ms, not 35.
	if attempts < 2 || attempts > 9 {
		t.Errorf("%d aggregate attempts in 700 ms of 429s, want a few (2..9), paced by the floor and not by the interval", attempts)
	}
	bw := bandwidthOf(m, "legacy-dc")
	if !bw.Known || bw.UsedBytes != 100 {
		t.Errorf("after 429s the reading is %+v, want the last sample kept", bw)
	}
	if bw.SampleAgeSeconds < 0.5 {
		t.Errorf("sample age %v after 700 ms of failing polls, want it to grow", bw.SampleAgeSeconds)
	}
	if n := strings.Count(logs.String(), "aggregate poll failed"); n != 1 {
		t.Errorf("failure logged %d times over %d failed polls, want once per streak\n%s", n, attempts, logs.String())
	}

	f.set(func(f *quotaFake) { f.statsStatus = 0; f.used["13462661"] = 200.0 })
	quotaEventually(t, "the recovered sample", func() bool { return bandwidthOf(m, "legacy-dc").UsedBytes == 200 })
	quotaEventually(t, "the recovery log line", func() bool { return strings.Contains(logs.String(), "recovered after") })
	if n := strings.Count(logs.String(), "aggregate poll failed"); n != 1 {
		t.Errorf("failure logged %d times after recovery, want 1", n)
	}
	if strings.Contains(logs.String(), "key-") || strings.Contains(logs.String(), "13462661") {
		t.Errorf("log leaks a key or plan id:\n%s", logs.String())
	}
}

func TestWebshareQuotaRetryAfterLongerThanFloorWins(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 100.0
	})
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "legacy-dc").Known })
	before := len(f.asked())
	f.set(func(f *quotaFake) { f.statsStatus = http.StatusTooManyRequests; f.retryAfter = "2" })
	quotaEventually(t, "the 429", func() bool { return len(f.asked()) > before })
	// The poller is one goroutine, so no poll can start before the 429 has set the pause.
	afterFirst := len(f.asked())
	time.Sleep(900 * time.Millisecond)
	if n := len(f.asked()) - afterFirst; n != 0 {
		t.Errorf("%d aggregate polls within a 2 s Retry-After (the floor is only 150 ms here), want none", n)
	}
}

func TestWebshareQuotaStaleSampleIsWithheldButItsAgeKeepsGrowing(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 100.0
	})
	timing := quotaTiming()
	timing.SampleStaleAfter = 250 * time.Millisecond
	m := startQuotaSupplier(t, f, timing, poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "legacy-dc").Known })

	f.set(func(f *quotaFake) { f.statsStatus = http.StatusInternalServerError })
	quotaEventually(t, "used and limit to disappear", func() bool { return !bandwidthOf(m, "legacy-dc").Known })
	bw := bandwidthOf(m, "legacy-dc")
	if bw.UsedBytes != 0 || bw.LimitBytes != 0 {
		t.Errorf("a withheld reading carries used %v limit %v, want zeros that no caller can mistake for data (Known=false)", bw.UsedBytes, bw.LimitBytes)
	}
	if !bw.HasSample || bw.SampleAgeSeconds < 0.25 {
		t.Errorf("stale reading %+v, want the sample age still reported and past the threshold", bw)
	}
	time.Sleep(100 * time.Millisecond)
	if later := bandwidthOf(m, "legacy-dc"); later.SampleAgeSeconds <= bw.SampleAgeSeconds {
		t.Errorf("sample age did not grow: %v then %v", bw.SampleAgeSeconds, later.SampleAgeSeconds)
	}

	f.set(func(f *quotaFake) { f.statsStatus = 0; f.used["13462661"] = 300.0 })
	quotaEventually(t, "the reading to come back", func() bool {
		bw := bandwidthOf(m, "legacy-dc")
		return bw.Known && bw.UsedBytes == 300
	})
}

func TestWebshareQuotaPlanListingFailureKeepsTheReadingUntilItIsStale(t *testing.T) {
	logs := captureQuotaLog(t)
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 100.0
	})
	timing := quotaTiming()
	timing.AccountInterval = 40 * time.Millisecond
	timing.PlanStaleAfter = 500 * time.Millisecond
	m := startQuotaSupplier(t, f, timing, poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "legacy-dc").Known })

	f.set(func(f *quotaFake) { f.planStatus = http.StatusInternalServerError })
	quotaEventually(t, "the failure to be logged", func() bool { return strings.Contains(logs.String(), "plan listing of account") })
	if !bandwidthOf(m, "legacy-dc").Known {
		t.Error("one failed plan listing already withheld the reading, want the last listing kept until it is stale")
	}
	quotaEventually(t, "the stale listing to withhold the reading", func() bool { return !bandwidthOf(m, "legacy-dc").Known })
	time.Sleep(150 * time.Millisecond)
	if n := strings.Count(logs.String(), "plan listing of account"); n != 1 {
		t.Errorf("plan listing failure logged %d times, want once per streak\n%s", n, logs.String())
	}

	f.set(func(f *quotaFake) { f.planStatus = 0 })
	quotaEventually(t, "the reading to return", func() bool { return bandwidthOf(m, "legacy-dc").Known })
	quotaEventually(t, "the recovery line", func() bool { return strings.Contains(logs.String(), "plan listing of account \"legacy\" recovered") })
	if strings.Contains(logs.String(), "key-") {
		t.Errorf("log leaks a key:\n%s", logs.String())
	}
}

func TestWebshareQuotaSubscriptionFailureDoesNotHideTheReading(t *testing.T) {
	logs := captureQuotaLog(t)
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 100.0
		f.subscriptionStatus = http.StatusForbidden
	})
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "legacy-dc").Known })
	if bw := bandwidthOf(m, "legacy-dc"); !bw.TermStart.IsZero() || !bw.TermEnd.IsZero() {
		t.Errorf("term %v..%v without a subscription answer, want zero", bw.TermStart, bw.TermEnd)
	}
	if !strings.Contains(logs.String(), `subscription of account "legacy" failed`) {
		t.Errorf("subscription failure not logged:\n%s", logs.String())
	}
}

func TestWebshareQuotaAggregateWithoutBandwidthTotalIsNoSample(t *testing.T) {
	logs := captureQuotaLog(t)
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = nil // the answer has no bandwidth_total
	})
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "several polls", func() bool { return len(f.asked()) >= 5 })
	if bw := bandwidthOf(m, "legacy-dc"); bw.Known || bw.HasSample || bw.UsedBytes != 0 {
		t.Errorf("reading %+v from an answer without bandwidth_total, want none (never a zero)", bw)
	}
	if n := strings.Count(logs.String(), "no usable bandwidth_total"); n != 1 {
		t.Errorf("logged %d times, want once per streak\n%s", n, logs.String())
	}
}

func TestWebshareQuotaDoesNotFollowRedirects(t *testing.T) {
	var mu sync.Mutex
	var elsewhere []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere = append(elsewhere, r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	defer other.Close()
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) { f.redirectPlansTo = other.URL + "/api/v2/subscription/plan/" })
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "the redirected request", func() bool { return f.hitCount("/api/v2/subscription/plan/") >= 1 })
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(elsewhere) != 0 {
		t.Errorf("a redirect was followed with Authorization %q: the API key would have left the Webshare origin", elsewhere)
	}
	if bw := bandwidthOf(m, "legacy-dc"); bw.Known {
		t.Errorf("reading %+v after a redirected plan listing", bw)
	}
}

func TestWebshareQuotaPlanListingPagination(t *testing.T) {
	f := newQuotaFake(t)
	var next string
	f.set(func(f *quotaFake) {
		next = f.srv.URL + "/api/v2/subscription/plan/?page=2"
		first, _ := json.Marshal(map[string]any{"count": 2, "next": next, "results": []map[string]any{quotaPlan(15142612, "active", 3204)}})
		second, _ := json.Marshal(map[string]any{"count": 2, "next": nil, "results": []map[string]any{quotaPlan(15142550, "active", 250)}})
		f.planPages = map[string]string{"": string(first), "page=2": string(second)}
		f.used["15142612"], f.used["15142550"] = 2.2e9, 1.7e6
	})
	dir := t.TempDir()
	a := poolConfig(t, dir, "quality-dc", "quality", PoolClassDC, "15142612", 0)
	b := poolConfig(t, dir, "static-isp", "quality", PoolClassResidential, "15142550", 0)
	b.APIKeyFile = a.APIKeyFile
	m := startQuotaSupplier(t, f, quotaTiming(), a, b)
	quotaEventually(t, "both plans, one on each page", func() bool { return bandwidthOf(m, "quality-dc").Known && bandwidthOf(m, "static-isp").Known })
	if got := f.hitCount("/api/v2/subscription/plan/"); got != 2 {
		t.Errorf("plan listing pages requested = %d, want 2", got)
	}
}

func TestWebshareQuotaPlanListingToleratesRowsItCannotUse(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		// A string id and a differently written status still count; rows with an unusable id are skipped,
		// they do not fail the listing.
		body := `{"results":[{"id":"abc","status":"active","bandwidth_limit":1},{"id":null},{"id":1.5e3,"status":"active"},` +
			`{"id":"15142612","status":" Active ","bandwidth_limit":3204}]}`
		f.planPages = map[string]string{"": body}
		f.used["15142612"] = 2.2e9
	})
	m := startQuotaSupplier(t, f, quotaTiming(), poolConfig(t, t.TempDir(), "quality-dc", "quality", PoolClassDC, "15142612", 0))
	quotaEventually(t, "a known reading", func() bool { return bandwidthOf(m, "quality-dc").Known })
	if bw := bandwidthOf(m, "quality-dc"); bw.LimitBytes != 3204<<30 {
		t.Errorf("LimitBytes = %v, want 3204 x 2^30", bw.LimitBytes)
	}
}

func TestWebshareQuotaRefusesAPaginationLinkToAnotherOrigin(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		body, _ := json.Marshal(map[string]any{"next": "https://evil.example/api/v2/subscription/plan/?page=2", "results": []map[string]any{quotaPlan(13462661, "active", 5000)}})
		f.planPages = map[string]string{"": string(body)}
	})
	origRoot := webshareQuotaAPIRoot
	webshareQuotaAPIRoot = f.srv.URL + "/api/v2/"
	defer func() { webshareQuotaAPIRoot = origRoot }()
	acct := newWebshareQuotaAccount("legacy", "key-legacy", quotaTiming())
	if acct == nil {
		t.Fatal("account not built for a loopback test root")
	}
	if plans, err := acct.fetchPlans(context.Background()); err == nil {
		t.Errorf("fetchPlans followed a link to another origin: %v", plans)
	}
}

func TestWebshareQuotaIsOffUnlessConfigured(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) { f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)} })
	withWebshareDirectBaseURL(t, f.srv.URL)
	origRoot := webshareQuotaAPIRoot
	webshareQuotaAPIRoot = f.srv.URL + "/api/v2/"
	t.Cleanup(func() { webshareQuotaAPIRoot = origRoot })
	// A Config built by hand, without WebshareQuotaPoll, polls nothing.
	sup := NewFromConfig(Config{Supplier: "webshare_multi", WebsharePoolsFile: writePoolConfig(t, poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))})
	m := sup.(*webshareMultiSupplier)
	t.Cleanup(m.Close)
	time.Sleep(200 * time.Millisecond)
	if n := f.apiHits(); n != 0 {
		t.Errorf("%d account API requests with WebshareQuotaPoll off, want none", n)
	}
	if bw := bandwidthOf(m, "legacy-dc"); bw != (WebshareBandwidth{}) {
		t.Errorf("reading %+v with quota polling off, want the zero value", bw)
	}
}

func TestEnvConfigWebshareQuotaPoll(t *testing.T) {
	for value, want := range map[string]bool{
		"": true, "on": true, "1": true, "true": true, "yes": true, "anything": true,
		"off": false, "OFF": false, " false ": false, "0": false, "no": false, "disabled": false,
	} {
		t.Setenv("WEBSHARE_QUOTA_POLL", value)
		if got := EnvConfig().WebshareQuotaPoll; got != want {
			t.Errorf("WEBSHARE_QUOTA_POLL=%q: WebshareQuotaPoll = %v, want %v", value, got, want)
		}
	}
	if (Config{}).WebshareQuotaPoll {
		t.Error("the zero Config polls quota; a hand-built Config must keep it off")
	}
}

func TestWebshareQuotaCloseStopsPolling(t *testing.T) {
	f := newQuotaFake(t)
	f.set(func(f *quotaFake) {
		f.plans = []map[string]any{quotaPlan(13462661, "active", 5000)}
		f.used["13462661"] = 100.0
	})
	timing := quotaTiming()
	timing.AccountInterval = 30 * time.Millisecond
	m := startQuotaSupplier(t, f, timing, poolConfig(t, t.TempDir(), "legacy-dc", "legacy", PoolClassDC, "13462661", 0))
	quotaEventually(t, "polling", func() bool { return len(f.asked()) >= 3 })
	m.Close()
	time.Sleep(100 * time.Millisecond) // lets a request that was in flight finish
	settled := f.apiHits()
	time.Sleep(300 * time.Millisecond)
	if got := f.apiHits(); got != settled {
		t.Errorf("account API requests went from %d to %d after Close", settled, got)
	}
}

// TestWebshareQuotaBandwidthRules pins what a reading withholds, with fixed clocks and no server.
func TestWebshareQuotaBandwidthRules(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	timing := quotaTiming()
	timing.SampleStaleAfter, timing.PlanStaleAfter = 6*time.Minute, 30*time.Minute
	active := websharePlanInfo{status: "active", limitGB: 3204}
	fresh := &webshareUsedSample{bytes: 2.2e9, at: now.Add(-20 * time.Second)}

	cases := []struct {
		name       string
		plan       websharePlanInfo
		missing    bool
		plansAt    time.Time
		sample     *webshareUsedSample
		termStart  time.Time
		wantKnown  bool
		wantSample bool
		wantAge    float64
	}{
		{name: "fresh and active", plan: active, plansAt: now.Add(-time.Minute), sample: fresh, wantKnown: true, wantSample: true, wantAge: 20},
		{name: "cancelled", plan: websharePlanInfo{status: "cancelled", limitGB: 3204}, plansAt: now, sample: fresh},
		{name: "not in the listing", missing: true, plansAt: now, sample: fresh},
		{name: "limit zero", plan: websharePlanInfo{status: "active"}, plansAt: now, sample: fresh},
		{name: "listing older than three account polls", plan: active, plansAt: now.Add(-31 * time.Minute), sample: fresh},
		{name: "no sample yet", plan: active, plansAt: now},
		{name: "sample at the threshold", plan: active, plansAt: now, sample: &webshareUsedSample{bytes: 1, at: now.Add(-6 * time.Minute)}, wantKnown: true, wantSample: true, wantAge: 360},
		{name: "sample older than a few polls", plan: active, plansAt: now, sample: &webshareUsedSample{bytes: 1, at: now.Add(-7 * time.Minute)}, wantSample: true, wantAge: 420},
		{name: "sample from before the term started", plan: active, plansAt: now, sample: fresh, termStart: now.Add(-10 * time.Second), wantSample: true, wantAge: 20},
		{name: "sample after the term started", plan: active, plansAt: now, sample: fresh, termStart: now.Add(-time.Hour), wantKnown: true, wantSample: true, wantAge: 20},
		{name: "a term start in the future is not this term's", plan: active, plansAt: now, sample: fresh, termStart: now.Add(24 * time.Hour), wantKnown: true, wantSample: true, wantAge: 20},
		{name: "clock behind the sample", plan: active, plansAt: now, sample: &webshareUsedSample{bytes: 1, at: now.Add(time.Second)}, wantKnown: true, wantSample: true, wantAge: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acct := &webshareQuotaAccount{}
			st := &webshareAccountState{plans: map[string]websharePlanInfo{}, plansAt: tc.plansAt, termStart: tc.termStart}
			if !tc.missing {
				st.plans["15142612"] = tc.plan
			}
			acct.state.Store(st)
			q := &webshareQuotaPool{planID: "15142612", acct: acct, timing: timing}
			if tc.sample != nil {
				q.sample.Store(tc.sample)
			}
			bw := q.bandwidth(now)
			if bw.Known != tc.wantKnown || bw.HasSample != tc.wantSample || bw.SampleAgeSeconds != tc.wantAge {
				t.Fatalf("bandwidth = known %v sample %v age %v, want known %v sample %v age %v", bw.Known, bw.HasSample, bw.SampleAgeSeconds, tc.wantKnown, tc.wantSample, tc.wantAge)
			}
			if tc.wantKnown {
				if bw.UsedBytes != tc.sample.bytes || bw.LimitBytes != 3204<<30 {
					t.Errorf("used %v limit %v, want %v and 3204 x 2^30", bw.UsedBytes, bw.LimitBytes, tc.sample.bytes)
				}
			} else if bw.UsedBytes != 0 || bw.LimitBytes != 0 {
				t.Errorf("withheld reading carries used %v limit %v", bw.UsedBytes, bw.LimitBytes)
			}
		})
	}

	t.Run("no account reading yet", func(t *testing.T) {
		q := &webshareQuotaPool{planID: "1", acct: &webshareQuotaAccount{}, timing: timing}
		if bw := q.bandwidth(now); bw != (WebshareBandwidth{}) {
			t.Errorf("bandwidth = %+v, want the zero value", bw)
		}
	})
}

func TestParseWebshareTime(t *testing.T) {
	for in, want := range map[string]time.Time{
		"":                                 {},
		"2026-12-01T00:00:00Z":             time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-01T00:00:00.123456+02:00": time.Date(2026, 11, 30, 22, 0, 0, 123456000, time.UTC),
		"2026-12-01T00:00:00":              time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-01":                       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	} {
		got, err := parseWebshareTime(in)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseWebshareTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := parseWebshareTime("last tuesday"); err == nil {
		t.Error("parseWebshareTime accepted a date it cannot read")
	}
}

func TestWebshareQuotaTimingDefaults(t *testing.T) {
	d := webshareQuotaDefaultTiming
	fastest := time.Duration(float64(d.StatsInterval) * (1 - d.StatsJitter)).Round(time.Second)
	slowest := time.Duration(float64(d.StatsInterval) * (1 + d.StatsJitter)).Round(time.Second)
	if fastest != 60*time.Second || slowest != 120*time.Second {
		t.Errorf("aggregate polls every %v to %v, want 60 s to 120 s", fastest, slowest)
	}
	if d.AccountInterval != 10*time.Minute {
		t.Errorf("account interval %v, want 10 minutes", d.AccountInterval)
	}
	if d.SampleStaleAfter < 3*slowest || d.SampleStaleAfter > 6*slowest {
		t.Errorf("a sample is stale after %v, want a few polls (3 to 6 of the slowest)", d.SampleStaleAfter)
	}
	if d.PlanStaleAfter < 2*d.AccountInterval {
		t.Errorf("a plan listing is stale after %v, want at least two account polls", d.PlanStaleAfter)
	}
	if webshareBytesPerGB != 1<<30 {
		t.Errorf("GB = %v bytes, want 2^30", webshareBytesPerGB)
	}
}
