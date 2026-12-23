# Named Webshare proxy pools

`PROXY_SUPPLIER=webshare_multi` configures independent Webshare account-plan
catalogs. Set `WEBSHARE_POOLS_FILE` to a JSON file readable by the service. API
keys must be stored in separate key files and referenced by absolute path; the
JSON schema rejects inline or unknown fields.

```json
{
  "pools": [
    {
      "id": "dc-legacy",
      "account_id": "legacy-account",
      "class": "dc",
      "plan_id": "123456",
      "api_key_file": "/run/secrets/webshare-legacy.key"
    },
    {
      "id": "dc-quality",
      "account_id": "quality-account",
      "class": "dc",
      "plan_id": "789012",
      "api_key_file": "/run/secrets/webshare-quality.key"
    },
    {
      "id": "isp",
      "account_id": "quality-account",
      "class": "residential",
      "plan_id": "345678",
      "api_key_file": "/run/secrets/webshare-isp.key"
    }
  ]
}
```

The IDs above are examples only. `plan_id` is a positive decimal integer encoded
as a JSON string. Each account-plan pair must be unique. A pool may use a
positive `weight` to override its default share. With no override, the default
weight is the number of eligible catalog entries; this is a balancing weight,
not a billing or provider-quota measurement. At most 32 pools are accepted.

The compatibility `Supplier.ProxyURL()` path selects only `class: "dc"` pools.
It combines eligible DC pools using smooth weighted round robin and fails
closed when no DC address is available. Consumers that own policy and retry
budgets can type-assert `WebsharePoolSelector`, select a class or named pool,
and report the result against the exact `WebshareSelection`. Residential
selection is always explicit and should be made only by the consumer's own
typed fallback policy. The shared supplier does not decide when a consumer may
use a more expensive pool, and the only request it sends again is one a proxy
refused with 402 (see "A spent plan (402)").

`WEBSHARE_DEFAULT_POOL_ID` is an optional process-level route pin for services
that need a named DC profile. It must match a configured `class: "dc"` pool;
an unknown ID or a residential ID makes the supplier unavailable and fails
closed. When unset, the existing capacity-weighted DC selection is unchanged.
This setting does not enable browser-level residential egress or request-level
pool switching. `proxysupplier_webshare_pool_default` identifies a pinned
default pool without exposing plan IDs, key paths, or proxy credentials.

`HTTPClientForSelection` pins an HTTP client to the exact selected proxy entry.
Build a client for each selection/attempt; do not reuse it for another selection
from the same pool. It accepts a custom dial function and redirect policy so
consumers can preserve a request byte meter and destination allowlist. Close
idle connections when discarding it. Catalog pagination is constrained to the
same HTTPS origin and path, same `plan_id`, and bounded page, entry, and
response sizes.

`WebsharePools` and `WebsharePoolsSnapshot` expose only bounded pool labels and
health. Keys, key paths, plan IDs, and proxy URLs are excluded. `Close` stops
all catalog refresh goroutines created by the multi-pool supplier.

## Bandwidth quota gauges

Webshare meters bandwidth per plan for the whole account: every service and
replica that uses the plan's proxies counts against it, so a service's own
socket counters see only a fraction of what is used. The pool gauges therefore
come from the account API, and a router can weight pools by what is left.

Quota polling is **on** when the supplier is built from the environment
(`proxysupplier.New()` / `EnvConfig()`) and off when `WEBSHARE_QUOTA_POLL` is
`off`, `false`, `0`, `no` or `disabled`. A hand-built `Config` leaves it off
unless `WebshareQuotaPoll` is set. It is read-only, changes no selection unless
a pool priority or reserve is configured, and exports through the same path as the other `proxysupplier_webshare_pool_*`
gauges: the supplier `NewFromConfig` returns for `webshare_multi`. A
`RouteRouter` builds private suppliers that nothing exports (they do not poll
quota), and a single `webshare_direct` supplier has no pool identity to label
a series with.

| Call | Cadence | Reads |
| --- | --- | --- |
| `GET /api/v2/stats/aggregate/?plan_id=<id>` | per pool, every 60 to 120 s (90 s, +/- a third) | `bandwidth_total`: bytes used in the current renewal term |
| `GET /api/v2/subscription/plan/` | per account (API key), every ~10 min | per plan `status` and `bandwidth_limit` (GB) |
| `GET /api/v2/subscription/` | per account, with the plan listing | `start_date`, `end_date` of the term |

Pools that share an API key share one account reading: two plans on one account
cost one plan listing and one subscription call per interval. The pollers have
no goroutine per account; the pools' pollers refresh it on demand.

| Metric (labels `service, pool, account, class`) | Meaning |
| --- | --- |
| `proxysupplier_webshare_pool_bandwidth_used_bytes` | `bandwidth_total`, bytes, whole plan, current term |
| `proxysupplier_webshare_pool_bandwidth_limit_bytes` | `bandwidth_limit` x 2^30 |
| `proxysupplier_webshare_pool_bandwidth_sample_age_seconds` | seconds since the used sample was read |

`bandwidth_limit` is in GB, and Webshare's **GB is 2^30 bytes**, as its own
dashboard counts. Up to go-common 0.143.x it was taken as 1e9 bytes, which read
every limit about 7% low. The metric help says so.

A series is **absent, never zero**, when the reading cannot be trusted. Used and
limit are absent while the plan is not `status: active` (or is not in the
listing), while its `bandwidth_limit` is 0 or null (and the plan's aggregate is
then not polled), while the sample is older than 6 minutes (about four polls),
while the plan listing is older than 30 minutes, and for a sample taken before
the subscription's `start_date` (the previous term's figure; a start in the
future is ignored). The sample age is absent until the first sample and while
the plan is not active or has no limit, but it is **kept** while polls fail, so
`sample_age_seconds > 600` alerts on a poller that is stuck after used and limit
have gone. In Go the same reading is `WebsharePoolState.Bandwidth`
(`WebshareBandwidth`; `Known` says used and limit may be used, and the term
dates are carried for information).

Aggregate across replicas with `max by (pool)`, as for the catalog gauges: every
replica reads the same account figure, and the replica that polled last has the
highest used. Remaining quota, for the pools that have a trusted reading (the
others drop out of the subtraction):

```promql
max by (pool) (proxysupplier_webshare_pool_bandwidth_limit_bytes)
  - max by (pool) (proxysupplier_webshare_pool_bandwidth_used_bytes)
```

An API error is not fatal. A failed poll keeps the last sample and lets the age
grow; each streak of failures is logged once (and its recovery once), naming the
pool and never a key or plan id. A 429, or any answer with `Retry-After`, pauses
every call of that account for at least 60 s (the header's value up to 5 min).
Redirects are never followed: a redirect would carry the API key away from
the Webshare origin.

Traps, found against the live API on 2026-12-09, and what the code does about each:

- `/stats/aggregate/` **silently accepts a cancelled or unknown `plan_id`** and
  answers with another plan's figures (`/stats/?plan_id=` answers 403
  `plan_permission_denied` for such an id instead). A figure is therefore trusted
  only while the plan listing says the configured id is `active`, and the
  aggregate of any other plan is never requested. A plan that was cancelled less
  than one account interval ago can still be read for up to ~10 minutes.
- **Plan ids change when a plan is re-customised** (the quality account's two
  plans got new ids that day). The configured id then goes `cancelled` or
  vanishes from the listing without any error: the series disappear and the log
  says the plan is not usable. Update `plan_id` in `WEBSHARE_POOLS_FILE`.
- `/stats/aggregate/` is called **without timestamps**: it answers for the
  current term, and a window that starts before the subscription's `start_date`
  is a request error.
- Documented limits are 240 requests/min (60/min for proxy-list endpoints). No
  rate-limit headers and no 429 were seen in about 60 calls, and the data is
  about 15 s fresh. One replica with three pools on two accounts sends about 2
  aggregate calls and 0.4 account calls a minute; five replicas of that is about
  12 a minute on top of their catalog refreshes. The proxy-list endpoint did return a 429 on
  2026-10-17 (see the refresh retry notes in `supplier_webshare_direct.go`).
- Not confirmed: what `bandwidth_total` does at the cap and what it reads right
  after the term rolls over.

## Choosing pools by remaining bandwidth

Two variables rank the pools. Both are unset by default, and then selection is
the weighted round-robin described above.

```sh
WEBSHARE_POOL_PRIORITY=dc-legacy=1,dc-quality=2   # lowest number first
WEBSHARE_POOL_RESERVE_GB=dc-legacy=100            # GB of 2^30 bytes to keep
```

The same settings are `Config.WebsharePoolPriority` and
`Config.WebsharePoolReserveGB`. They are **not** fields of the pools file: that
file is parsed strictly, so a new field would make every service built with an
older go-common that reads the same file fail closed.

Each selection picks the lowest priority number among the pools that have more
than their reserve left and have an eligible address. Equal priorities share by
weight. A pool that is not named has priority 0 (the most preferred), so name
every DC pool; the reserve defaults to 0.

- A pool with no more than its reserve left is used only when no pool above its
  reserve can serve. It is never refused: if every pool is below its reserve they
  are still used, in priority order. A wrong usage figure cannot stop traffic.
- A pool without a trusted reading (quota polling off, a stale sample, an
  unlimited plan, a plan that is not listed) counts as having quota left.
- The reserve needs quota polling. The reading is one to two minutes behind and
  every service shares the plan, so leave room for that in the reserve.
- With `WEBSHARE_DEFAULT_POOL_ID` set the default route stays on that pool,
  whatever its priority, reserve or state. `RouteRouter` and pinned
  `RouteSelection` routes have no ranking.
- An entry that cannot be used (unknown pool id, not a number, negative) is
  logged once at start and ignored; it does not stop the supplier.

`WebsharePoolState.BelowReserve` and
`proxysupplier_webshare_pool_below_reserve` say which pools are ranked down.

## A spent plan (402)

Webshare's proxy answers **402** when a plan is out of bandwidth or cannot be
used. This works with no configuration:

- The pool is marked spent and becomes a last resort for 5 minutes. After that it
  takes its normal place again: a plan that is still spent refuses the next
  request (which moves on) and is marked again; a renewed one simply works. A
  successful request made through the pool after the refusal ends the mark at
  once. No restart is needed.
- The refused request is sent again through the next pool, each pool at most
  once. When no pool is left the caller gets the proxy's 402.
- **CONNECT** (all HTTPS): the answer is always the proxy's own, and nothing of
  the request has left the process, so any method is retried. An `http.Client`
  from `HTTPClient` retries a request with a body only if `GetBody` can produce
  it again (`http.NewRequest` sets that for byte and string readers).
- **Plain HTTP**: a 402 counts only with the `X-Webshare-Error-Reason` header;
  otherwise it is the target's own answer and nothing happens. Only a body-less
  GET, HEAD or OPTIONS is sent again, but the pool is marked for any method. The
  header name is taken from Webshare's API documentation and has not been seen
  from the live proxy.
- `HTTPClientForSelection` stays on its selection: the pool is marked and the
  caller gets the refusal.

`egressproxy` does the same with this supplier. A caller that sends requests
itself uses `WebshareSpentFailover` (`MarkSelectionSpent`,
`SelectDefaultPoolExcluding`) and, for plain HTTP,
`IsWebsharePlanSpentResponse`. `WebsharePoolState.Spent` and
`proxysupplier_webshare_pool_spent` show the mark.

## Outcome kinds, ASN exclusion, pacing and capacity

Report results with an outcome kind when the caller can tell them apart:
`MarkSelectionOutcome(selection, proxysupplier.OutcomeChallenge)` for a bot
challenge, 403 or 429; `OutcomeTransport` for a dial, TLS, timeout or proxy
error; `OutcomeUpstream` for a 5xx or a body that cannot be parsed; `OutcomeOK`
for a usable answer. Every non-OK outcome cools the exit IP down; only
`OutcomeChallenge` counts against its ASN and /24, so a target outage cannot
quarantine a network. The bool `MarkSelectionResult` keeps counting false as a
network failure.

A retry that passes the ASN that just challenged it to
`SelectPoolExcludingASNs` gets another ASN whenever any other ASN has an
eligible IP in any pool of the class; the excluded ASN is only the last resort.

Per-ASN pacing is off unless configured. With
`WEBSHARE_PACING_PER_IP_RATE=0.0167` (one request per IP per minute; or
`Config.WebsharePacing`, or `proxysupplier.ConfigureWebsharePacing`), each ASN
may send `PerIPRate` x its IP count requests per second across every pool
(floored at `WEBSHARE_PACING_MIN_ASN_RATE`, bursts of `WEBSHARE_PACING_BURST`,
default 2). When every eligible ASN is out of tokens a selection returns a
`*PacedError` with `RetryAfter`; `proxysupplier.SelectWait(ctx, fn)` sleeps and
retries until ctx is done. Quarantined ASNs never slow the others down: pacing
is per ASN, and the healthy ASNs keep their own buckets.

`HealthyCapacity(poolID)` and `HealthyCapacityAll()` (`WebshareCapacityReporter`)
say how many non-quarantined ASNs still have an eligible IP, how many IPs that
is, and how soon a quarantined ASN probes again.
