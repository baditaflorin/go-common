package proxysupplier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Bandwidth quota of a Webshare plan.
//
// A webshare_multi pool is one plan of one Webshare account. Webshare meters
// bandwidth per plan for the whole account (every service and replica that
// uses the plan's proxies), so a caller's own socket counters see only a
// fraction of it. The quota is read from the account API instead:
//
//	GET /api/v2/stats/aggregate/?plan_id=<id>   bandwidth_total, bytes, current renewal term
//	GET /api/v2/subscription/plan/              per plan: status, bandwidth_limit (GB)
//	GET /api/v2/subscription/                   start_date, end_date of the term
//
// Traps found against the live API on 2026-12-09, each one handled below:
//
//   - /stats/aggregate/ silently ACCEPTS a cancelled or unknown plan_id and answers with
//     another plan's figures. Its number is therefore trusted only while the plan listing
//     says the configured plan_id is status "active" (and it is not polled otherwise).
//   - Plan ids change when a plan is re-customised, so a configured id can go stale
//     without any error: the listing then no longer has it, or has it cancelled.
//   - No timestamp parameter is ever sent: the aggregate answers for the current term, and
//     a window before the subscription's start_date is a request error.
//
// Nothing is guessed: the readings are withheld (WebshareBandwidth.Known is false)
// instead of being exported as zero.

const (
	// webshareBytesPerGB converts the plan listing's bandwidth_limit to bytes. Webshare does
	// not say whether its "GB" is 1e9 or 2^30 bytes; 1e9 is used (a GiB reading would make
	// every limit 7.4% larger) and the metric help says so.
	webshareBytesPerGB = 1e9

	webshareQuotaMaxBodyBytes = 1 << 20
	webshareQuotaMaxPlanPages = 5
	// webshareQuotaStatusActive is the plan status that makes a bandwidth reading usable.
	webshareQuotaStatusActive = "active"
)

// webshareQuotaTiming is the polling cadence. A pool's aggregate is read every
// StatsInterval +/- StatsJitter (60 to 120 s by default), an account's plan listing and
// subscription every AccountInterval +/- AccountJitter. The reading is withheld once the sample is
// older than SampleStaleAfter (four nominal polls) or the plan listing older than PlanStaleAfter
// (three account polls).
type webshareQuotaTiming struct {
	StatsInterval    time.Duration
	StatsJitter      float64
	AccountInterval  time.Duration
	AccountJitter    float64
	FirstPollSpread  time.Duration // the first poll comes after a random part of this, so replicas started together spread out
	AccountRetryBase time.Duration // first retry of a failed plan listing; doubles up to AccountInterval
	SampleStaleAfter time.Duration
	PlanStaleAfter   time.Duration
	RateLimitFloor   time.Duration // least wait after a 429, also without a Retry-After
}

// webshareQuotaDefaultTiming is a var so tests can shrink it. A supplier copies it when its pollers
// start, so a test restoring it never races a running poller.
var webshareQuotaDefaultTiming = webshareQuotaTiming{
	StatsInterval:    90 * time.Second,
	StatsJitter:      1.0 / 3.0,
	AccountInterval:  10 * time.Minute,
	AccountJitter:    0.1,
	FirstPollSpread:  5 * time.Second,
	AccountRetryBase: 30 * time.Second,
	SampleStaleAfter: 6 * time.Minute,
	PlanStaleAfter:   30 * time.Minute,
	RateLimitFloor:   time.Minute,
}

// webshareQuotaAPIRoot is a var so internal tests can point it at an httptest server.
var webshareQuotaAPIRoot = "https://proxy.webshare.io/api/v2/"

// WebshareBandwidth is the bandwidth quota reading of a pool's plan. The zero value means no
// reading: quota polling is off, nothing has been read yet, or what was read cannot be trusted.
type WebshareBandwidth struct {
	// Known says UsedBytes and LimitBytes can be relied on: the plan is listed as active, its
	// limit is above zero, the aggregate sample is recent and was taken inside the current term.
	// When false both are zero and must not be read as "nothing used" or "no limit".
	Known bool
	// UsedBytes is bandwidth_total of /stats/aggregate/: bytes used in the current renewal term by
	// the whole plan, whichever service used them.
	UsedBytes float64
	// LimitBytes is the plan's bandwidth_limit in bytes, taking Webshare's GB as 1e9 bytes.
	LimitBytes float64
	// HasSample says SampleAgeSeconds is meaningful: a sample exists and the plan is active with a
	// limit. It stays true while polls fail (the age keeps growing) after Known has turned false.
	HasSample        bool
	SampleAgeSeconds float64
	// TermStart and TermEnd are the subscription's start_date and end_date as last read; zero when
	// not read. They are informational, except that a sample older than TermStart is never Known
	// (it belongs to the previous term).
	TermStart time.Time
	TermEnd   time.Time
}

// webshareUsedSample is one /stats/aggregate/ answer.
type webshareUsedSample struct {
	bytes float64
	at    time.Time
}

// websharePlanInfo is what the plan listing says about one plan.
type websharePlanInfo struct {
	status  string  // lower-cased
	limitGB float64 // 0 when absent or null
}

// webshareAccountState is one immutable reading of an account's plan listing and subscription.
type webshareAccountState struct {
	plans     map[string]websharePlanInfo
	plansAt   time.Time
	termStart time.Time
	termEnd   time.Time
}

// webshareQuotaAccount is the part of the quota reading that belongs to a Webshare account (one
// API key) rather than to a plan: the plan listing and the subscription. Every pool of the account
// shares one, so two plans on one account cost one listing and one subscription call per interval.
// It has no goroutine of its own: the pools' pollers refresh it on demand (refreshIfDue).
type webshareQuotaAccount struct {
	label  string // the configured account id: a label, not a secret
	apiKey string
	root   *url.URL
	client *http.Client
	timing webshareQuotaTiming
	rand01 func() float64 // nil uses math/rand/v2

	// sem is a one-slot semaphore so that waiting for a refresh in progress can be abandoned when the
	// poller's context ends; the fields below it are guarded by it.
	sem     chan struct{}
	fails   int // consecutive failed plan listings
	subFail int // consecutive failed subscription reads

	nextAttempt  atomic.Int64 // UnixNano; no refresh before it
	blockedUntil atomic.Int64 // UnixNano; no API call for this account before it (429 or Retry-After)
	state        atomic.Pointer[webshareAccountState]
}

func newWebshareQuotaAccount(label, apiKey string, timing webshareQuotaTiming) *webshareQuotaAccount {
	root, err := url.Parse(webshareQuotaAPIRoot)
	if err != nil || !allowedWebshareCatalogURL(root) || root.RawQuery != "" {
		return nil
	}
	if !strings.HasSuffix(root.Path, "/") {
		root.Path += "/"
	}
	return &webshareQuotaAccount{
		label: label, apiKey: apiKey, root: root, timing: timing,
		client: &http.Client{
			Timeout: webshareDirectDefaultHTTPTimeout,
			// An API answer is never a redirect. Following one would send the API key somewhere
			// the plan listing does not say it goes.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		sem: make(chan struct{}, 1),
	}
}

func (a *webshareQuotaAccount) random() float64 {
	if a.rand01 != nil {
		return a.rand01()
	}
	return rand.Float64()
}

func (a *webshareQuotaAccount) endpoint(path string) string {
	u := *a.root
	u.Path += path
	return u.String()
}

// getJSON reads one API answer into out. The error text never carries the URL, a header or the body:
// transport errors and undecodable bodies are fixed strings, an HTTP error is a *webshareAPIError.
func (a *webshareQuotaAccount) getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return errors.New("proxysupplier: Webshare quota request invalid")
	}
	req.Header.Set("Authorization", "Token "+a.apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return errors.New("proxysupplier: Webshare quota request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &webshareAPIError{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, webshareQuotaMaxBodyBytes+1))
	if err != nil {
		return errors.New("proxysupplier: Webshare quota response unreadable")
	}
	if len(body) > webshareQuotaMaxBodyBytes {
		return errors.New("proxysupplier: Webshare quota response exceeds byte limit")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errors.New("proxysupplier: Webshare quota response undecodable")
	}
	return nil
}

// noteAPIError turns a 429 (or any answer with a Retry-After) into a pause for the whole account:
// Webshare limits requests per key, so every pool of the account waits.
func (a *webshareQuotaAccount) noteAPIError(err error, now time.Time) {
	var apiErr *webshareAPIError
	if !errors.As(err, &apiErr) {
		return
	}
	wait := min(apiErr.RetryAfter, webshareDirectMaxRetryAfter)
	if apiErr.Status == http.StatusTooManyRequests {
		wait = max(wait, a.timing.RateLimitFloor)
	}
	if wait <= 0 {
		return
	}
	until := now.Add(wait).UnixNano()
	for {
		cur := a.blockedUntil.Load()
		if cur >= until || a.blockedUntil.CompareAndSwap(cur, until) {
			return
		}
	}
}

// blockedFor is how long the account must still stay quiet after a 429.
func (a *webshareQuotaAccount) blockedFor(now time.Time) time.Duration {
	return max(time.Duration(a.blockedUntil.Load()-now.UnixNano()), 0)
}

func (a *webshareQuotaAccount) jittered(d time.Duration, jitter float64) time.Duration {
	return time.Duration(float64(d) * (1 + jitter*(2*a.random()-1)))
}

type websharePlanListResponse struct {
	Next    string                `json:"next"`
	Results []websharePlanListRow `json:"results"`
}

type websharePlanListRow struct {
	// ID is read raw (a number, or a string holding one) so that a row with an id this code cannot
	// use is skipped instead of failing the whole listing.
	ID             json.RawMessage `json:"id"`
	Status         string          `json:"status"`
	BandwidthLimit *float64        `json:"bandwidth_limit"`
}

// fetchPlans reads GET /subscription/plan/ (following its pagination, bounded and on the same
// origin and path) into plan id -> status and limit.
func (a *webshareQuotaAccount) fetchPlans(ctx context.Context) (map[string]websharePlanInfo, error) {
	first := a.endpoint("subscription/plan/")
	plans := make(map[string]websharePlanInfo)
	current := first
	for page := 0; current != ""; page++ {
		if page >= webshareQuotaMaxPlanPages {
			return nil, errors.New("proxysupplier: Webshare plan listing exceeds page limit")
		}
		var resp websharePlanListResponse
		if err := a.getJSON(ctx, current, &resp); err != nil {
			return nil, err
		}
		for _, row := range resp.Results {
			id := strings.Trim(strings.TrimSpace(string(row.ID)), `"`)
			if !validWebsharePlanID(id) {
				continue
			}
			info := websharePlanInfo{status: strings.ToLower(strings.TrimSpace(row.Status))}
			if row.BandwidthLimit != nil && !math.IsNaN(*row.BandwidthLimit) && !math.IsInf(*row.BandwidthLimit, 0) && *row.BandwidthLimit > 0 {
				info.limitGB = *row.BandwidthLimit
			}
			plans[id] = info
		}
		next, err := safeWebshareNextURL(first, current, resp.Next, "")
		if err != nil {
			return nil, err
		}
		current = next
	}
	return plans, nil
}

type webshareSubscriptionResponse struct {
	StartDate string `json:"start_date"`
	EndDate   string `json:"end_date"`
}

// fetchTerm reads GET /subscription/ for the term's start_date and end_date. A date the answer
// does not have stays zero; one it has and cannot be read is an error.
func (a *webshareQuotaAccount) fetchTerm(ctx context.Context) (start, end time.Time, err error) {
	var resp webshareSubscriptionResponse
	if err = a.getJSON(ctx, a.endpoint("subscription/"), &resp); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if start, err = parseWebshareTime(resp.StartDate); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if end, err = parseWebshareTime(resp.EndDate); err != nil {
		return time.Time{}, time.Time{}, err
	}
	return start, end, nil
}

func parseWebshareTime(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("proxysupplier: Webshare subscription date unreadable")
}

// refreshIfDue reads the plan listing and the subscription when they are due and the account is not
// paused by a 429. Callers (one per pool of the account) wait for a refresh in progress instead of
// repeating it, and give up when ctx ends. Failures are logged once per streak and never returned:
// the last reading stays and ages.
func (a *webshareQuotaAccount) refreshIfDue(ctx context.Context) {
	select {
	case a.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-a.sem }()

	now := time.Now()
	if now.UnixNano() < a.nextAttempt.Load() || a.blockedFor(now) > 0 || ctx.Err() != nil {
		return
	}

	plans, err := a.fetchPlans(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		a.noteAPIError(err, now)
		a.fails++
		if a.fails == 1 {
			log.Printf("proxysupplier: webshare quota: plan listing of account %q failed, keeping the last reading: %v", a.label, err)
		}
		backoff := a.timing.AccountRetryBase
		for i := 1; i < a.fails && backoff < a.timing.AccountInterval; i++ {
			backoff *= 2
		}
		backoff = min(backoff, a.timing.AccountInterval)
		wait := max(backoff/2+time.Duration(float64(backoff/2)*a.random()), a.blockedFor(now))
		a.nextAttempt.Store(now.Add(wait).UnixNano())
		return
	}
	if a.fails > 0 {
		log.Printf("proxysupplier: webshare quota: plan listing of account %q recovered after %d failed attempts", a.label, a.fails)
		a.fails = 0
	}

	next := &webshareAccountState{plans: plans, plansAt: time.Now()}
	if prev := a.state.Load(); prev != nil {
		next.termStart, next.termEnd = prev.termStart, prev.termEnd
	}
	start, end, terr := a.fetchTerm(ctx)
	switch {
	case terr == nil:
		next.termStart, next.termEnd = start, end
		if a.subFail > 0 {
			log.Printf("proxysupplier: webshare quota: subscription of account %q recovered after %d failed attempts", a.label, a.subFail)
			a.subFail = 0
		}
	case ctx.Err() != nil:
		return
	default:
		// The subscription only dates the term. Without it the plan listing and the samples still
		// stand; the failure is logged once per streak.
		a.noteAPIError(terr, now)
		a.subFail++
		if a.subFail == 1 {
			log.Printf("proxysupplier: webshare quota: subscription of account %q failed, keeping the last term dates: %v", a.label, terr)
		}
	}
	a.state.Store(next)
	a.nextAttempt.Store(now.Add(max(a.jittered(a.timing.AccountInterval, a.timing.AccountJitter), a.blockedFor(now))).UnixNano())
}

type webshareStatsResponse struct {
	BandwidthTotal *float64 `json:"bandwidth_total"`
}

// fetchUsed reads bandwidth_total (bytes) of GET /stats/aggregate/?plan_id=<id>. The caller must
// already know the plan is active: the endpoint answers any plan id, with another plan's figures.
func (a *webshareQuotaAccount) fetchUsed(ctx context.Context, planID string) (float64, error) {
	q := url.Values{}
	q.Set("plan_id", planID)
	var resp webshareStatsResponse
	if err := a.getJSON(ctx, a.endpoint("stats/aggregate/")+"?"+q.Encode(), &resp); err != nil {
		return 0, err
	}
	v := resp.BandwidthTotal
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, errors.New("proxysupplier: Webshare aggregate has no usable bandwidth_total")
	}
	return *v, nil
}

// webshareQuotaPool is the quota reading of one pool (one plan). Its poller reads the plan's
// aggregate and asks the account for the plan listing; the pool's webshareDirectSupplier owns it
// and Close stops it.
type webshareQuotaPool struct {
	label  string // the pool id, a configured label
	planID string
	acct   *webshareQuotaAccount
	timing webshareQuotaTiming
	rand01 func() float64 // nil uses math/rand/v2

	sample atomic.Pointer[webshareUsedSample]

	// Only the poller goroutine touches these.
	streak string // what the current logged problem is, "" when none
	fails  int
}

func (q *webshareQuotaPool) random() float64 {
	if q.rand01 != nil {
		return q.rand01()
	}
	return rand.Float64()
}

func (q *webshareQuotaPool) statsDelay() time.Duration {
	return time.Duration(float64(q.timing.StatsInterval) * (1 + q.timing.StatsJitter*(2*q.random()-1)))
}

// problem records one failed or unusable poll and logs it when it starts a new streak.
func (q *webshareQuotaPool) problem(kind, msg string, err error) {
	q.fails++
	if q.streak == kind {
		return
	}
	q.streak = kind
	if err != nil {
		log.Printf("proxysupplier: webshare quota: %s for pool %q: %v", msg, q.label, err)
		return
	}
	log.Printf("proxysupplier: webshare quota: %s for pool %q", msg, q.label)
}

func (q *webshareQuotaPool) recovered() {
	if q.streak != "" {
		log.Printf("proxysupplier: webshare quota: pool %q recovered after %d polls", q.label, q.fails)
	}
	q.streak, q.fails = "", 0
}

// pollOnce is one round of the poller and returns how long to wait for the next.
func (q *webshareQuotaPool) pollOnce(ctx context.Context) time.Duration {
	normal := q.statsDelay()
	q.acct.refreshIfDue(ctx)
	if ctx.Err() != nil {
		return normal
	}
	now := time.Now()
	st := q.acct.state.Load()
	if st == nil {
		// No plan listing yet (the first read failed or is paused). The account logs that; look
		// again as soon as it will retry.
		wait := time.Duration(q.acct.nextAttempt.Load() - now.UnixNano())
		return min(max(wait, q.acct.blockedFor(now), 2*time.Second), normal)
	}
	plan, ok := st.plans[q.planID]
	switch {
	case !ok:
		q.problem("plan-missing", "the plan is not in the account's plan listing (plan ids change when a plan is re-customised); bandwidth readings withheld", nil)
		return normal
	case plan.status != webshareQuotaStatusActive:
		q.problem("plan-inactive", "the plan is not active ("+safeStatusText(plan.status)+"); bandwidth readings withheld and its aggregate not polled", nil)
		return normal
	case plan.limitGB <= 0:
		q.problem("plan-no-limit", "the plan has no bandwidth limit (0); bandwidth readings withheld", nil)
		return normal
	}
	if wait := q.acct.blockedFor(now); wait > 0 {
		return max(normal, wait)
	}
	used, err := q.acct.fetchUsed(ctx, q.planID)
	if ctx.Err() != nil {
		return normal
	}
	if err != nil {
		q.acct.noteAPIError(err, now)
		q.problem("poll-failed", "aggregate poll failed, keeping the last sample", err)
		return max(normal, q.acct.blockedFor(time.Now()))
	}
	q.sample.Store(&webshareUsedSample{bytes: used, at: time.Now()})
	q.recovered()
	return normal
}

// safeStatusText quotes a status the API sent, bounded, for a log line.
func safeStatusText(s string) string {
	if len(s) > 24 {
		s = s[:24]
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// loop polls until stop is closed.
func (q *webshareQuotaPool) loop(stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	timer := time.NewTimer(time.Duration(float64(q.timing.FirstPollSpread) * q.random()))
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-timer.C:
			timer.Reset(q.pollOnce(ctx))
		}
	}
}

// bandwidth is the pool's reading as of now. See WebshareBandwidth for what is withheld and why.
func (q *webshareQuotaPool) bandwidth(now time.Time) WebshareBandwidth {
	st := q.acct.state.Load()
	if st == nil {
		return WebshareBandwidth{}
	}
	out := WebshareBandwidth{TermStart: st.termStart, TermEnd: st.termEnd}
	plan, ok := st.plans[q.planID]
	if !ok || plan.status != webshareQuotaStatusActive || plan.limitGB <= 0 || now.Sub(st.plansAt) > q.timing.PlanStaleAfter {
		return WebshareBandwidth{TermStart: out.TermStart, TermEnd: out.TermEnd}
	}
	sample := q.sample.Load()
	if sample == nil {
		return out
	}
	age := now.Sub(sample.at)
	out.HasSample = true
	out.SampleAgeSeconds = max(age.Seconds(), 0)
	if age > q.timing.SampleStaleAfter {
		return out
	}
	// A sample taken before the current term began is the previous term's figure. start_date can
	// also be the subscription's first day, long ago, which never hides anything; a start in the
	// future cannot be the current term's and is ignored.
	if !st.termStart.IsZero() && !st.termStart.After(now) && sample.at.Before(st.termStart) {
		return out
	}
	out.Known = true
	out.UsedBytes = sample.bytes
	out.LimitBytes = plan.limitGB * webshareBytesPerGB
	return out
}

// startQuota starts the quota poller of this pool on acct (shared with the account's other pools).
// A second call is a no-op. Close stops the poller together with the catalog refresh.
func (s *webshareDirectSupplier) startQuota(label string, acct *webshareQuotaAccount, timing webshareQuotaTiming) {
	if s == nil || acct == nil || s.planID == "" {
		return
	}
	q := &webshareQuotaPool{label: label, planID: s.planID, acct: acct, timing: timing}
	if !s.quota.CompareAndSwap(nil, q) {
		return
	}
	go q.loop(s.stop)
}

// bandwidthSnapshot is the pool's WebshareBandwidth; the zero value when quota polling is off.
func (s *webshareDirectSupplier) bandwidthSnapshot(now time.Time) WebshareBandwidth {
	q := s.quota.Load()
	if q == nil {
		return WebshareBandwidth{}
	}
	return q.bandwidth(now)
}

// startQuotaPolling starts the quota pollers of every pool. The pools of one Webshare account (the
// same API key) share one account reading, so the plan listing and subscription are fetched once per
// account per interval, however many pools the account has. It is idempotent.
func (s *webshareMultiSupplier) startQuotaPolling() {
	if s == nil {
		return
	}
	timing := webshareQuotaDefaultTiming
	accounts := make(map[[sha256.Size]byte]*webshareQuotaAccount, len(s.pools))
	for _, p := range s.pools {
		key := sha256.Sum256([]byte(p.supplier.apiKey))
		acct, ok := accounts[key]
		if !ok {
			acct = newWebshareQuotaAccount(p.AccountID, p.supplier.apiKey, timing)
			accounts[key] = acct
		}
		p.supplier.startQuota(p.ID, acct, timing)
	}
}
