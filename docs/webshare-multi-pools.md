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
typed fallback policy. The shared supplier does not retry requests or decide
when a consumer may use a more expensive pool.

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
unless `WebshareQuotaPoll` is set. It is read-only, changes no selection and
exports through the same path as the other `proxysupplier_webshare_pool_*`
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
| `proxysupplier_webshare_pool_bandwidth_limit_bytes` | `bandwidth_limit` x 1e9 |
| `proxysupplier_webshare_pool_bandwidth_sample_age_seconds` | seconds since the used sample was read |

`bandwidth_limit` is in GB. Whether Webshare means 1e9 or 2^30 bytes is
unconfirmed; the limit is taken as **GB = 1e9 bytes** (a GiB reading would make
every limit 7.4% larger, so remaining quota is slightly understated, never
overstated). The metric help says so.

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
- Not confirmed: what `bandwidth_total` does at the cap, what it reads right
  after the term rolls over, and whether Webshare's GB is 1e9 or 2^30 bytes.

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
