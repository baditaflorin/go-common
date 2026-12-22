package proxysupplier

import (
	"errors"
	"maps"
	"testing"
	"time"
)

// policyMulti builds a supplier with one DC pool per id, each with one exit of its own.
func policyMulti(ids ...string) *webshareMultiSupplier {
	pools := make([]*webshareNamedPool, len(ids))
	for i, id := range ids {
		core := directSupplierForTest("key-"+id, "1")
		installEntries(core, testEntry("192.0.2.1", 9000+i, id))
		pools[i] = &webshareNamedPool{WebsharePoolConfig: WebsharePoolConfig{ID: id, AccountID: "acct-" + id, Class: PoolClassDC, Weight: 1}, supplier: core}
	}
	return testMulti(pools...)
}

func poolNamed(t *testing.T, m *webshareMultiSupplier, id string) *webshareNamedPool {
	t.Helper()
	for _, p := range m.pools {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no pool %q", id)
	return nil
}

// setQuota installs a fresh, trusted quota reading: an active plan of limitGB with usedGB used.
func setQuota(t *testing.T, m *webshareMultiSupplier, id string, limitGB, usedGB float64) {
	t.Helper()
	acct := &webshareQuotaAccount{}
	acct.state.Store(&webshareAccountState{plans: map[string]websharePlanInfo{"1": {status: webshareQuotaStatusActive, limitGB: limitGB}}, plansAt: time.Now()})
	q := &webshareQuotaPool{planID: "1", acct: acct, timing: webshareQuotaDefaultTiming}
	q.sample.Store(&webshareUsedSample{bytes: usedGB * webshareBytesPerGB, at: time.Now()})
	poolNamed(t, m, id).supplier.quota.Store(q)
}

// picks selects n times on the default route and counts the pools chosen.
func picks(t *testing.T, m *webshareMultiSupplier, n int) map[string]int {
	t.Helper()
	got := map[string]int{}
	for range n {
		sel, err := m.SelectDefaultPool()
		if err != nil {
			t.Fatalf("selection: %v (so far %v)", err, got)
		}
		got[sel.PoolID]++
	}
	return got
}

func wantPicks(t *testing.T, m *webshareMultiSupplier, n int, want map[string]int) {
	t.Helper()
	if got := picks(t, m, n); !maps.Equal(got, want) {
		t.Fatalf("picks = %v, want %v", got, want)
	}
}

func selectionOf(t *testing.T, m *webshareMultiSupplier, id string) WebshareSelection {
	t.Helper()
	sel, err := m.SelectPoolID(id)
	if err != nil {
		t.Fatal(err)
	}
	return sel
}

func stateOf(m *webshareMultiSupplier, id string) WebsharePoolState {
	for _, st := range m.WebsharePoolStates() {
		if st.PoolID == id {
			return st
		}
	}
	return WebsharePoolState{}
}

func TestPoolPolicyUnsetIgnoresTheQuota(t *testing.T) {
	m := policyMulti("legacy", "quality")
	setQuota(t, m, "legacy", 100, 100) // nothing left, but nobody configured a reserve
	m.setPoolPolicy("", "")
	wantPicks(t, m, 10, map[string]int{"legacy": 5, "quality": 5})
	if stateOf(m, "legacy").BelowReserve {
		t.Error("BelowReserve without any policy")
	}
}

func TestPoolPriorityLowestFirst(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("legacy=2,quality=1", "")
	wantPicks(t, m, 10, map[string]int{"quality": 10})
	// Not healthy (every exit cooling down): the next priority serves.
	m.MarkResult("192.0.2.1:9001", false)
	wantPicks(t, m, 10, map[string]int{"legacy": 10})
	m.MarkResult("192.0.2.1:9001", true)
	wantPicks(t, m, 10, map[string]int{"quality": 10})
}

func TestPoolEqualPrioritySharesByWeight(t *testing.T) {
	m := policyMulti("a", "b", "c")
	poolNamed(t, m, "a").Weight = 3
	m.setPoolPolicy("a=1, b=1 ,c=2", "")
	wantPicks(t, m, 40, map[string]int{"a": 30, "b": 10})
}

func TestPoolReserve(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("legacy=1,quality=2", "legacy=100")
	// No reading yet: a pool counts as having quota left.
	wantPicks(t, m, 4, map[string]int{"legacy": 4})

	setQuota(t, m, "legacy", 5000, 4899) // 101 GB left
	wantPicks(t, m, 4, map[string]int{"legacy": 4})
	setQuota(t, m, "legacy", 5000, 4900) // exactly the reserve is left
	wantPicks(t, m, 4, map[string]int{"quality": 4})
	if st := stateOf(m, "legacy"); !st.BelowReserve || st.Spent {
		t.Errorf("state = below %v spent %v", st.BelowReserve, st.Spent)
	}
	setQuota(t, m, "legacy", 5000, 3) // the plan renewed
	wantPicks(t, m, 4, map[string]int{"legacy": 4})
}

func TestEveryPoolBelowReserveIsStillUsed(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("legacy=1,quality=2", "legacy=100,quality=100")
	setQuota(t, m, "legacy", 5000, 5100)
	setQuota(t, m, "quality", 3204, 3200)
	wantPicks(t, m, 4, map[string]int{"legacy": 4})
}

func TestPoolReserveWithoutPriorityAndZeroReserve(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("", "quality=0")
	setQuota(t, m, "legacy", 10, 10) // nothing left, default reserve 0
	setQuota(t, m, "quality", 10, 9)
	wantPicks(t, m, 4, map[string]int{"quality": 4})
}

func TestPoolPolicyBadEntriesAreIgnored(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("legacy=1.5,quality=-1,other=3,nonsense,=4,quality=abc,quality=2000000", "legacy=NaN,quality=+Inf,legacy=-2")
	if m.gated {
		t.Fatal("a configuration with no usable entry switched the policy on")
	}
	m.setPoolPolicy("legacy=1.5,quality=3", "legacy=2.5")
	legacy, quality := poolNamed(t, m, "legacy"), poolNamed(t, m, "quality")
	if legacy.priority != 0 || quality.priority != 3 || legacy.reserveBytes != 2.5*(1<<30) || quality.reserveBytes != 0 {
		t.Fatalf("legacy %d/%v quality %d/%v", legacy.priority, legacy.reserveBytes, quality.priority, quality.reserveBytes)
	}
}

func TestSpentPoolIsLastAndComesBack(t *testing.T) {
	old := webshareSpentRetry
	webshareSpentRetry = 200 * time.Millisecond
	t.Cleanup(func() { webshareSpentRetry = old })

	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("legacy=1,quality=2", "")
	before := selectionOf(t, m, "legacy")
	m.MarkSelectionSpent(before)
	wantPicks(t, m, 4, map[string]int{"quality": 4})
	if !stateOf(m, "legacy").Spent {
		t.Error("state does not say the pool is spent")
	}
	// A success of a request that started before the refusal proves nothing.
	m.MarkSelectionResult(before, true)
	wantPicks(t, m, 4, map[string]int{"quality": 4})
	// A failure does not either.
	m.MarkSelectionResult(selectionOf(t, m, "legacy"), false)
	m.MarkResult("192.0.2.1:9000", true) // (end the exit's own cooldown)
	wantPicks(t, m, 4, map[string]int{"quality": 4})
	// A success made through the pool after the refusal does.
	m.MarkSelectionResult(selectionOf(t, m, "legacy"), true)
	wantPicks(t, m, 4, map[string]int{"legacy": 4})

	// Without any success it takes its place again by itself after a while.
	m.MarkSelectionSpent(selectionOf(t, m, "legacy"))
	wantPicks(t, m, 4, map[string]int{"quality": 4})
	time.Sleep(webshareSpentRetry + 20*time.Millisecond)
	wantPicks(t, m, 4, map[string]int{"legacy": 4})
}

func TestAllPoolsSpentAreStillTriedInTurn(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.MarkSelectionSpent(selectionOf(t, m, "quality"))
	time.Sleep(2 * time.Millisecond)
	m.MarkSelectionSpent(selectionOf(t, m, "legacy"))
	// The one refused longest ago is asked first.
	wantPicks(t, m, 3, map[string]int{"quality": 3})
	time.Sleep(2 * time.Millisecond)
	m.MarkSelectionSpent(selectionOf(t, m, "quality"))
	wantPicks(t, m, 3, map[string]int{"legacy": 3})
}

func TestSelectDefaultPoolExcluding(t *testing.T) {
	m := policyMulti("legacy", "quality")
	sel, err := m.SelectDefaultPoolExcluding("legacy")
	if err != nil || sel.PoolID != "quality" || !m.hasDefaultPoolExcluding([]string{"legacy"}) {
		t.Fatalf("sel %v err %v", sel, err)
	}
	if _, err := m.SelectDefaultPoolExcluding("legacy", "quality"); !errors.Is(err, ErrProxyUnavailable) || m.hasDefaultPoolExcluding([]string{"legacy", "quality"}) {
		t.Fatalf("err = %v with every pool excluded", err)
	}

	// A pinned default is honoured whatever its state and never swapped for another pool.
	m.defaultPoolID = "legacy"
	m.setPoolPolicy("quality=0,legacy=1", "")
	m.MarkSelectionSpent(selectionOf(t, m, "legacy"))
	wantPicks(t, m, 3, map[string]int{"legacy": 3})
	if _, err := m.SelectDefaultPoolExcluding("legacy"); !errors.Is(err, ErrProxyUnavailable) || m.hasDefaultPoolExcluding([]string{"legacy"}) {
		t.Fatalf("the pinned pool was replaced: %v", err)
	}
	if sel, err := m.SelectDefaultPoolExcluding("quality"); err != nil || sel.PoolID != "legacy" {
		t.Fatalf("sel %v err %v", sel, err)
	}
}

func TestMarkSelectionSpentIgnoresForeignSelections(t *testing.T) {
	m, other := policyMulti("legacy"), policyMulti("legacy")
	m.MarkSelectionSpent(selectionOf(t, other, "legacy"))
	m.MarkSelectionSpent(WebshareSelection{})
	if stateOf(m, "legacy").Spent || stateOf(other, "legacy").Spent {
		t.Fatal("a selection of another supplier marked a pool")
	}
}

// A preferred pool that only needs a pacing token is waited for: a spent one would refuse.
func TestPacedPoolIsNotPassedOverForASpentOne(t *testing.T) {
	m := policyMulti("legacy", "quality")
	m.setPoolPolicy("legacy=1,quality=2", "")
	clk := newFakeClock()
	h := newWebshareNetworkHealth()
	h.pacer.now = clk.Now
	legacy := supplierWithHealth(h, asnEntry("10.1.1.1", 100))
	quality := supplierWithHealth(h, asnEntry("10.2.1.1", 200))
	poolNamed(t, m, "legacy").supplier = legacy
	poolNamed(t, m, "quality").supplier = quality
	m.networkHealth = h
	m.MarkSelectionSpent(selectionOf(t, m, "quality"))
	m.SetWebsharePacing(WebsharePacing{PerIPRate: 1, Burst: 1})

	if sel, err := m.SelectDefaultPool(); err != nil || sel.PoolID != "legacy" {
		t.Fatalf("first: %v %v", sel, err)
	}
	if sel, err := m.SelectDefaultPool(); !errors.Is(err, ErrPaced) {
		t.Fatalf("second: %v %v, want a PacedError", sel, err)
	}
}

// The settings come from the environment, so the strictly parsed pools file stays as older
// releases know it, and the real quota poller moves the traffic and back.
func TestPoolPolicyFromEnvFollowsThePolledQuota(t *testing.T) {
	f := newQuotaFake(t)
	f.plans = []map[string]any{quotaPlan(1001, "active", 5000), quotaPlan(2002, "active", 3000)}
	f.used["1001"] = 4000 * float64(1<<30)
	f.used["2002"] = 10 * float64(1<<30)
	dir := t.TempDir()
	legacy := poolConfig(t, dir, "legacy-dc", "legacy", PoolClassDC, "1001", 0)
	quality := poolConfig(t, dir, "quality-dc", "quality", PoolClassDC, "2002", 0)

	t.Setenv(EnvWebsharePoolPriority, "legacy-dc=1,quality-dc=2")
	t.Setenv(EnvWebsharePoolReserveGB, "legacy-dc=500")
	env := EnvConfig()
	if env.WebsharePoolPriority != "legacy-dc=1,quality-dc=2" || env.WebsharePoolReserveGB != "legacy-dc=500" {
		t.Fatalf("EnvConfig = %q, %q", env.WebsharePoolPriority, env.WebsharePoolReserveGB)
	}

	withWebshareDirectBaseURL(t, f.srv.URL)
	origRoot, origTiming := webshareQuotaAPIRoot, webshareQuotaDefaultTiming
	webshareQuotaAPIRoot, webshareQuotaDefaultTiming = f.srv.URL+"/api/v2/", quotaTiming()
	t.Cleanup(func() { webshareQuotaAPIRoot, webshareQuotaDefaultTiming = origRoot, origTiming })
	env.Supplier, env.WebsharePoolsFile, env.WebshareDefaultPoolID, env.NoProxy = "webshare_multi", writePoolConfig(t, legacy, quality), "", ""
	m, ok := NewFromConfig(env).(*webshareMultiSupplier)
	if !ok {
		t.Fatal("no webshare_multi supplier")
	}
	t.Cleanup(m.Close)

	defaultPool := func() string {
		sel, err := m.SelectDefaultPool()
		if err != nil {
			return ""
		}
		return sel.PoolID
	}
	both := func() bool { return bandwidthOf(m, "legacy-dc").Known && bandwidthOf(m, "quality-dc").Known }
	quotaEventually(t, "readings and catalogs", func() bool { return both() && stateOf(m, "legacy-dc").Total > 0 && stateOf(m, "quality-dc").Total > 0 })
	if got := defaultPool(); got != "legacy-dc" {
		t.Fatalf("pool = %q, want the preferred one while 1000 GB are left", got)
	}
	f.set(func(f *quotaFake) { f.used["1001"] = 4600 * float64(1<<30) })
	quotaEventually(t, "traffic to leave the pool below its reserve", func() bool { return defaultPool() == "quality-dc" })
	f.set(func(f *quotaFake) { f.used["1001"] = 1 * float64(1<<30) })
	quotaEventually(t, "the renewed pool to come back", func() bool { return defaultPool() == "legacy-dc" })
}
