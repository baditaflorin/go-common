package proxysupplier

import (
	"cmp"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Which webshare_multi pool serves a request.
//
// The pools of a class are tried in three bands: first those with quota left above their reserve
// (or without a trusted reading), then those at or below their reserve, and last those whose proxy
// recently answered 402 (plan spent). No band is ever refused outright, so a wrong usage figure
// cannot stop all traffic. Within the first two bands the lowest priority number goes first and
// equal priorities share by weight. Without any priority or reserve, and with no 402 seen, all
// pools are one band and one priority: plain weighted round-robin.

// The variables EnvConfig reads into Config.WebsharePoolPriority and Config.WebsharePoolReserveGB,
// each "pool=number,pool=number". They are environment variables and not fields of the pools file
// because WEBSHARE_POOLS_FILE is parsed strictly: a new field in it would make every service built
// with an older go-common that reads the same file fail closed.
const (
	EnvWebsharePoolPriority  = "WEBSHARE_POOL_PRIORITY"
	EnvWebsharePoolReserveGB = "WEBSHARE_POOL_RESERVE_GB"
)

const (
	webshareMaxPriority  = 1_000_000
	webshareMaxReserveGB = 1e9
)

// webshareSpentRetry is how long a pool whose proxy answered 402 stays a last resort before it
// takes its normal place again. A plan that is still spent refuses the next request too (which is
// retried on another pool) and waits again; a renewed one simply works. A var so tests can shrink
// it.
var webshareSpentRetry = 5 * time.Minute

// WebshareSpentFailover is implemented by the webshare_multi supplier for a caller that sends the
// requests itself (egressproxy) and sees the proxy answer 402: the pool's plan cannot be used now.
type WebshareSpentFailover interface {
	// MarkSelectionSpent makes the selection's pool a last resort until it works again.
	MarkSelectionSpent(selection WebshareSelection)
	// SelectDefaultPoolExcluding is SelectDefaultPool without the named pools, for sending the
	// refused request again. It never replaces a pinned default pool with another one.
	SelectDefaultPoolExcluding(poolIDs ...string) (WebshareSelection, error)
}

var _ WebshareSpentFailover = (*webshareMultiSupplier)(nil)

// MarkSelectionSpent implements WebshareSpentFailover. A selection of another supplier is ignored.
func (s *webshareMultiSupplier) MarkSelectionSpent(selection WebshareSelection) {
	if s == nil || selection.owner != s || selection.pool == nil {
		return
	}
	p := selection.pool
	now := time.Now()
	// The generation goes first: from here on a success of a selection made before this refusal
	// no longer ends the mark.
	p.spentGen.Add(1)
	previous := p.spentUntil.Swap(now.Add(webshareSpentRetry).UnixNano())
	if previous == 0 || now.UnixNano() >= previous {
		log.Printf("proxysupplier: webshare: the proxy of pool %q answered 402 (plan out of bandwidth or unusable); it is a last resort for %s", p.ID, webshareSpentRetry)
	}
}

// clearSpent ends the mark after a success of a selection made after the latest refusal.
func (p *webshareNamedPool) clearSpent(selectedGen uint64) {
	until := p.spentUntil.Load()
	if until == 0 || p.spentGen.Load() != selectedGen {
		return
	}
	if p.spentUntil.CompareAndSwap(until, 0) {
		log.Printf("proxysupplier: webshare: pool %q works again", p.ID)
	}
}

func (p *webshareNamedPool) spent(now time.Time) bool {
	until := p.spentUntil.Load()
	return until != 0 && now.UnixNano() < until
}

// belowReserve reports whether the plan's quota reading says no more than the pool's reserve is
// left. An unknown reading (quota polling off, stale, plan not listed) is never below.
func (p *webshareNamedPool) belowReserve(now time.Time) bool {
	bw := p.supplier.bandwidthSnapshot(now)
	return bw.Known && bw.LimitBytes-bw.UsedBytes <= p.reserveBytes
}

// SelectDefaultPoolExcluding implements WebshareSpentFailover.
func (s *webshareMultiSupplier) SelectDefaultPoolExcluding(poolIDs ...string) (WebshareSelection, error) {
	if s.defaultPoolID != "" {
		if slices.Contains(poolIDs, s.defaultPoolID) {
			return WebshareSelection{}, ErrProxyUnavailable
		}
		return s.SelectPoolID(s.defaultPoolID)
	}
	return s.SelectPool(PoolClassDC, poolIDs...)
}

// hasDefaultPoolExcluding reports whether SelectDefaultPoolExcluding would find a pool, without
// taking a round-robin step or a pacing token.
func (s *webshareMultiSupplier) hasDefaultPoolExcluding(poolIDs []string) bool {
	for _, p := range s.pools {
		if s.defaultPoolID != "" {
			if p.ID != s.defaultPoolID {
				continue
			}
		} else if p.Class != PoolClassDC {
			continue
		}
		if !slices.Contains(poolIDs, p.ID) && p.supplier.eligibleCount() > 0 {
			return true
		}
	}
	return false
}

// webshareCandidate is a pool that could serve the request being selected.
type webshareCandidate struct {
	pool   *webshareNamedPool
	weight int
	band   int
	rank   int64 // order within the band: the priority, or for a spent pool how long it may still wait
}

const (
	webshareBandReady   = iota // quota left above the reserve, or no trusted reading
	webshareBandReserve        // no more than the reserve is left
	webshareBandSpent          // the proxy answered 402 less than webshareSpentRetry ago
)

func (s *webshareMultiSupplier) candidate(p *webshareNamedPool, weight int, now time.Time) webshareCandidate {
	c := webshareCandidate{pool: p, weight: weight, rank: int64(p.priority)}
	switch {
	case p.spent(now):
		// The pool refused longest ago goes first, so that while every pool is spent the
		// requests take turns probing them.
		c.band, c.rank = webshareBandSpent, p.spentUntil.Load()
	case s.gated && p.belowReserve(now):
		c.band = webshareBandReserve
	}
	return c
}

// orderCandidates sorts candidates by band and rank and lets smooth weighted round-robin choose
// which of the best (same band, same rank) pools is first. It returns the pools to try in order
// and how many of them are not spent.
func (s *webshareMultiSupplier) orderCandidates(candidates []webshareCandidate) (pools []*webshareNamedPool, usable int) {
	slices.SortStableFunc(candidates, func(a, b webshareCandidate) int {
		return cmp.Or(cmp.Compare(a.band, b.band), cmp.Compare(a.rank, b.rank))
	})
	best, total := 0, 0
	for best < len(candidates) && candidates[best].band == candidates[0].band && candidates[best].rank == candidates[0].rank {
		total += candidates[best].weight
		best++
	}
	// Smooth weighted round-robin avoids long runs from one account while keeping the long-run
	// share proportional to the weights.
	s.mu.Lock()
	if s.current == nil {
		s.current = make(map[string]int, len(s.pools))
	}
	chosen := 0
	for i := range best {
		id := candidates[i].pool.ID
		s.current[id] += candidates[i].weight
		if s.current[id] > s.current[candidates[chosen].pool.ID] {
			chosen = i
		}
	}
	s.current[candidates[chosen].pool.ID] -= total
	s.mu.Unlock()

	pools = make([]*webshareNamedPool, 0, len(candidates))
	for step := range best {
		pools = append(pools, candidates[(chosen+step)%best].pool)
	}
	for _, c := range candidates[best:] {
		pools = append(pools, c.pool)
	}
	for usable < len(candidates) && candidates[usable].band != webshareBandSpent {
		usable++
	}
	return pools, usable
}

// setPoolPolicy applies the priority and reserve settings. It runs before the supplier is shared,
// so the fields it writes are read without a lock afterwards.
func (s *webshareMultiSupplier) setPoolPolicy(prioritySpec, reserveSpec string) {
	if prioritySpec == "" && reserveSpec == "" {
		return
	}
	known := make(map[string]bool, len(s.pools))
	for _, p := range s.pools {
		known[p.ID] = true
	}
	priority := parseWebsharePoolSettings(EnvWebsharePoolPriority, prioritySpec, known, func(v float64) bool {
		return v >= 0 && v <= webshareMaxPriority && v == math.Trunc(v)
	})
	reserve := parseWebsharePoolSettings(EnvWebsharePoolReserveGB, reserveSpec, known, func(v float64) bool {
		return v >= 0 && v <= webshareMaxReserveGB
	})
	unranked := false
	for _, p := range s.pools {
		rank, ranked := priority[p.ID]
		p.priority = int(rank)
		p.reserveBytes = reserve[p.ID] * webshareBytesPerGB
		unranked = unranked || (p.Class == PoolClassDC && !ranked)
	}
	s.gated = len(priority)+len(reserve) > 0
	if len(priority) > 0 && unranked {
		log.Printf("proxysupplier: %s does not name every DC pool; a pool without a priority has priority 0, the most preferred", EnvWebsharePoolPriority)
	}
	if s.gated && s.defaultPoolID != "" {
		log.Printf("proxysupplier: pool priority and reserve have no effect on the default route while it is pinned to pool %q", s.defaultPoolID)
	}
}

// parseWebsharePoolSettings reads "pool=number,pool=number". An entry that cannot be used is
// logged and skipped: a typo in a routing preference must not stop all traffic.
func parseWebsharePoolSettings(name, spec string, known map[string]bool, valid func(float64) bool) map[string]float64 {
	out := make(map[string]float64)
	for i, entry := range strings.Split(spec, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		id, text, _ := strings.Cut(entry, "=")
		id = strings.TrimSpace(id)
		v, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		switch {
		case err != nil || !valid(v):
			log.Printf("proxysupplier: %s: entry %d ignored, want pool=number in range", name, i+1)
		case !known[id]:
			log.Printf("proxysupplier: %s: entry %d ignored, no configured pool has that id", name, i+1)
		default:
			out[id] = v
		}
	}
	return out
}
