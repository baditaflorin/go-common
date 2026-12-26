# Observability: which package emits what

go-common has several packages that put a runtime signal where an operator or
another program can read it. They share a vocabulary (most of them say
"metrics") but not a job. This page says which one to use, and what
`server.New` has already switched on for you.

It was written against v0.102.71 and checked against the code, not against the
package comments. Where the two disagree the code wins, and the disagreement is
listed under [Known limits](#known-limits).

## Start here

| I want to... | Use | What I have to do |
| --- | --- | --- |
| Chart request rate, errors and latency of my service | [`promx`](../promx/) | Nothing. `server.New` records every request; scrape `GET /metrics`. |
| Add a counter or gauge of my own | [`promx`](../promx/) | Register it on `promx.Registry()` **after** `server.New` returned (see [Known limits](#known-limits)). |
| See where one slow request spent its time | [`reqstats`](../reqstats/) | Read the `Server-Timing` / `X-Request-Stats` response headers; add phases with `defer reqstats.From(ctx).Phase("name")()`. |
| Follow one request across services | [`telemetry`](../telemetry/) | Propagation is always on; spans are exported only once an OTLP endpoint or the fleet vault credential is configured. |
| Search logs by service, version, trace id | [`logx`](../logx/) | `LOG_FORMAT=json` or `server.WithStructuredLogs()`. Off by default. |
| Find a leak or a CPU hot spot in one live process | [`obs`](../obs/) | Call `obs.Init()` in `main` (loopback pprof; before v0.102.74 it had to come after `server.New`, see [Known limits](#known-limits)). For continuous profiles use [`profiling`](../profiling/), see [profiling.md](profiling.md). |
| Know which services call which | [`graph`](../graph/) | `GRAPH_ENABLED=true` plus a collector URL and writer key. Off by default. |
| See what environment a process is really running with | [`env`](../env/) registry | The start-up check already logs problems; `/debug/config` on the `obs` debug server lists declared variables, redacted; [ENV.md](ENV.md) lists them all. |
| Read a snapshot with `curl`, with no Prometheus | [`metrics`](../metrics/) | Nothing; `GET /metrics/json` (behind whatever auth the service installed). See [the `metrics` question](#is-metrics-superseded-by-promx). |

The packages measure different things. `promx` and `metrics` are aggregates over
all requests; `reqstats` is one request, in that request's response; `telemetry`
is one request's path through several services; `graph` is the topology; `logx`
and the access log are events. Pick by the question, not by the word "metrics".

## What `server.New` wires

The request path, outermost first (from `Server.Handler` in
`server/server_server.go` and the middleware list in `server/server.go`):

1. `telemetry.HTTPMiddleware`: extracts `traceparent`, starts a server span. It
   skips `/health`, `/healthz`, `/readyz`, `/livez`, `/metrics`, `/metrics/json`,
   `/version` and `/selftest`.
2. `wrapDefaults`: answers `GET /metrics` (the `promx` registry) and `GET /selftest`
   itself unless you registered your own route for them. These two never enter
   the chain below, so no auth applies and nothing below counts them.
3. `fetchSourceMiddleware`: not a signal, but a `400` for a bad `?source=` is
   returned here, before anything below sees the request.
4. The default chain, in slice order: `reqstats`, `RequestID`, `Logging` (the
   access log), the body limit, `metrics`, `promx` HTTP. Your own middleware
   (for example `WithKeystoreAuth`) comes next, so a `401` is still counted by
   all of the above. `graph.Middleware` is last: it only sees requests that got
   through your middleware.
5. The mux, with `/health`, `/readyz`, `/version`, `/metrics/json`, `/capabilities`
   and `/schema` registered.

At construction, once: `runtimetune.Apply`, `egress.InstallDefaultTransport` (the
fleet-direct proxy rule for plain HTTP clients, see [ENV.md](ENV.md)), the environment
check (it only logs), `graph.Init`, `telemetry.Init`, `promx.AutoWire` (creates the collector sets and
installs the process-wide observers listed below), and structured logs if asked.
In `Start()`: `profiling.StartFromEnv`, and on shutdown a flush of `graph` and
`telemetry`.

| Signal | Default in `server.New` | Switch |
| --- | --- | --- |
| `promx` HTTP collectors, `/metrics` | **on**, always | none (your own `/metrics` route replaces the endpoint) |
| `metrics` JSON, `/metrics/json` | **on**, always | none |
| `reqstats` headers | **on** | `server.WithoutRequestStats()` |
| Access log (`middleware.Logging`) | **on**, plain JSON on stdout | `LOG_SKIP_PATHS` demotes prefixes to DEBUG; no off switch |
| `telemetry` propagation and middleware | **on** | none; `OTEL_DISABLED=true` stops export only |
| `telemetry` span export | **on only if configured**: `OTEL_EXPORTER_OTLP_ENDPOINT`, or a vault key / ingestion token file, which defaults the endpoint to the fleet's OpenObserve. Root sampling 0.1. | `OTEL_DISABLED=true`, `OTEL_SAMPLE_RATE` |
| `graph` middleware | installed; **records only if** `GRAPH_ENABLED=true`, collector URL and writer key are all set | unset `GRAPH_ENABLED` |
| `logx` structured logs | **off** | `LOG_FORMAT=json` / `server.WithStructuredLogs()` turn it on; `LOG_LEVEL` |
| `env` start-up check | **on** (logs problems, never stops the service) | none |
| `profiling` (Pyroscope) | **off** until `PYROSCOPE_SERVER_ADDRESS` is set | unset the variable |
| `obs` debug server (pprof, `/metrics` mirror, `/debug/config`) | **off**: `server.New` never starts it (`server/obs_optin_test.go` guards this) | call `obs.Init()`; `DEBUG_ADDR=off` or `OBS_DISABLE=1` disable it again |

`promx.AutoWire` also installs process-wide observers, and `server.New` sets the
`safehttp` egress observer, so these emit with no further wiring: `safehttp`
egress and backoff, `degraded`, `response.Envelope`, `fleetfetch`,
`circuitbreaker`, `workpool`, `loadshed`, `backoffcoord` and `policyeval`.
`WithKeystoreAuth` attaches the auth collectors. The cgroup (`go_container_*`) and
`graph` sender counters are read when `/metrics` is scraped. All of these are
event-driven or scrape-time, so they add nothing to a request that does not use
the primitive.

## Decision matrix

| Package | What it emits, and where | Read by | In `server.New` | Use it when |
| --- | --- | --- | --- | --- |
| [`promx`](../promx/) | Prometheus text (OpenMetrics when the scraper asks) at `GET /metrics` on the service port, **unauthenticated**. `http_requests_total{service,method,route,status}`, `http_request_duration_seconds`, `http_response_size_bytes`, `http_requests_in_flight`; Go runtime and process collectors; `build_info`; `go_container_*` ([cgroup-resource-metrics.md](cgroup-resource-metrics.md)); the primitive families above. A sampled request adds a `trace_id` exemplar to the duration histogram. | A Prometheus scraper | Always on | You want anything aggregated over time: rate, error ratio, latency quantiles, saturation, alerts. This is the default answer for every service. |
| [`metrics`](../metrics/) | JSON at `GET /metrics/json`, through the middleware chain, so behind whatever auth middleware the service installed (`WithKeystoreAuth` does not exempt it): totals, errors, status counts, per-path counts (at most 1000 paths, then `_other`), average and p50/p95/p99 over the last 10,000 requests, five coarse latency buckets, goroutines and heap, `last_request`. | A person or script with `curl` and a credential. No reader in this repository. | Always on (`Server.Stats`) | Almost never for new work. See [below](#is-metrics-superseded-by-promx). |
| [`reqstats`](../reqstats/) | `Server-Timing` and `X-Request-Stats` (JSON: service, version, `ok`, `total_ms` to the first byte, `bytes.in` from `Content-Length`, `bytes.out` only if the handler reports it, named phases, an `approx.proc_cpu_ms`, optional `render` and nested `upstream`) on every response that goes through the chain, error responses included. | The caller: `curl`, devtools, a calling service (`SetUpstream` nests the callee's header), cost attribution ([ADR-0001](adr/0001-per-request-resource-stats.md)). | On; `WithoutRequestStats()` | You need the cost of one request, not of all requests. `approx` is a process-wide `getrusage` delta and over-attributes under concurrency: a hint, never a bill. `WithHeapDelta` (a stop-the-world per request) is not reachable through `server.New`. |
| Service identity ([`server`](../server/identity.go)) | `X-Service-Name` (`Config.AppName`) and `X-Service-Version` (`Config.Version`) on every response `Server.Handler` sends, error responses, the keystore gate's 401/403, 404s, `/health` and the default `/selftest` included. The server's values win: a handler cannot replace or remove them, so a relay (the fetch cache) names itself, never the service whose answer it replays. | The caller: DomainScope records the release that produced each enrichment row from them when the body names none. | Always on; no off switch | You need to know which release answered. Both values are already public at `/health`. |
| Access log: [`middleware.Logging`](../middleware/) | One `request_completed` line per request on stdout: request id, method, path (no query), remote address, status, duration, bytes; a per-request logger reachable with `middleware.LoggerFromContext`. | The log aggregator reading container stdout | On | Always there. Quiet probe noise with `LOG_SKIP_PATHS=/health,/readyz,/metrics`. |
| [`logx`](../logx/) | Makes slog JSON the process logger, and by `slog.SetDefault` also the standard `log` package: service, version, node, `trace_id` and `span_id` inside a traced request, credentials redacted. | The log aggregator | Off; opt in | You want every log line structured and correlated with traces, and you accept the cost below. |
| [`telemetry`](../telemetry/) | W3C `traceparent` propagation, an inbound server span and an outbound client span (`safehttp`, `meshclient`), exported over OTLP/HTTP. Spans carry method and status only: no URL, query, headers or body. | An OTLP backend (the fleet's OpenObserve) | Propagation always; export when configured | You want to follow a request across services or see a slow dependency. Keep span names and attributes low-cardinality, see its package doc. |
| [`graph`](../graph/) | One event per inbound request that reaches it (caller `unknown` unless verified) and per outbound call, batched to the fleet graph collector; paths are templated (`/{id}`, `/{uuid}`, `/{token}`). | The graph collector, which aggregates it into a service-to-service map | Installed; records only when enabled | You want topology, not performance. Its volume is evidence of an edge, not a request count. |
| [`obs`](../obs/) | A loopback-only HTTP server (default `127.0.0.1:6060`): `/debug/pprof/*`, a `/metrics` mirror of the `promx` registry, `/debug/config` (declared environment variables, redacted). | An operator on the host or over a tunnel | Never started | A live process is leaking, spinning or misconfigured and you need a profile now. No per-request cost. |
| [`profiling`](../profiling/) | Continuous CPU, allocation and goroutine profiles pushed to Pyroscope; no listener ([profiling.md](profiling.md)). | A Pyroscope server | Started in `Start()` if configured | You want profiles over time and across deploys rather than one on demand. |
| [`env`](../env/) registry | A start-up log line per problem (unparsable value, removed variable still set, likely typo); the redacted list at `/debug/config`; [ENV.md](ENV.md). | An operator | Check runs on every start | You own environment variables: declare them with `env.Declare`. |

Two rules fall out of the matrix. Aggregates go through `promx`; per-request
detail goes through `reqstats` and `telemetry`; do not add a third surface for
either. And the only default a service can switch off is `reqstats`: everything
else on the default path has no off switch (the cost is in the next section).

## What it costs per request

The numbers are medians of five runs on one shared build host (AMD Ryzen 9 3900,
the container limited to 8 CPUs, Go 1.25, load average 3 to 5), around a handler
that writes two bytes, through `httptest.NewRecorder`. Time is noisy on a shared
host (the `promx` layer ranged from 0.85 to 1.16 microseconds across runs);
allocations are exact and are what `scripts/bench-gate.sh` gates.

The benchmarks that are in the repository, which you can run yourself with
`go test -run '^$' -bench . -benchmem ./server ./promx ./reqstats ./middleware`:

| Benchmark | Time | Bytes | Allocs |
| --- | --- | --- | --- |
| `server.BenchmarkServerRequest` (the whole default stack) | 10.1 us | 5,873 | 79 |
| `promx.BenchmarkHTTPMiddleware` | 0.64 us | 243 | 6 |
| `reqstats.BenchmarkMiddleware` | 3.6 us | 2,289 | 19 |
| `middleware.BenchmarkRequestID` | 1.0 us | 1,360 | 13 |
| `middleware.BenchmarkChainRequestIDLoggingMetrics` (output discarded) | 5.0 us | 2,954 | 36 |

The per-layer split below was measured with a throwaway harness that wraps each
middleware alone around the same handler (it is not in the repository). Each row
is the extra cost over the bare handler (0.26 us, 6 allocations, 274 bytes):

| Layer | On by default | Extra time | Extra allocs | Extra bytes |
| --- | --- | --- | --- | --- |
| Access log, output discarded | yes | 3.1 us | 22 | 1.5 KB |
| Access log through `logx` | no | 8.3 us (5.2 us more than plain) | 23 | 1.7 KB |
| `reqstats` | yes | 4.0 us | 15 | 2.1 KB |
| `reqstats` with `WithHeapDelta` | no, not reachable via `server.New` | 49 us | 15 | 2.1 KB |
| `telemetry` middleware, no provider installed | yes | 1.6 us | 23 | 1.2 KB |
| `telemetry` middleware, sampled span, no exporter | when sampled (10% of roots by default) | 2.5 us | 25 | 1.7 KB |
| `RequestID` | yes | 1.3 us | 9 | 1.2 KB |
| `promx` HTTP | yes | 0.8 us | 2 | 36 B |
| `metrics` JSON | yes | 0.24 us | 1 | 32 B |
| `graph`, disabled | yes | 0.24 us | 1 | 128 B |
| Service identity headers (`BenchmarkIdentityMiddleware`, its own writer, Go 1.26) | yes | about 0.16 to 0.19 us | 1 | 96 B |
| `graph`, enabled | no | about 1.5 us (noisy) | 10 | 0.4 KB |

What this says:

- The default stack costs about 10 microseconds and 79 allocations per request
  around a handler that does nothing. For a handler that takes a millisecond that
  is 1%; it only matters for very cheap, very hot endpoints.
- The biggest defaults are the access log, `reqstats` and `telemetry`. Switching
  `reqstats` off (`WithoutRequestStats`) took the full stack from 10.9 to 6.5
  microseconds and from 77 to 65 allocations in the same harness. Its cost is two
  `getrusage` calls, a JSON marshal and two header writes per request (read from
  the code, not profiled).
- `promx` and `metrics` together cost about one microsecond. The duplication
  between them is not a performance problem.
- `telemetry` costs 23 allocations even when nothing is exported, because the
  middleware still extracts context, starts a non-recording span and wraps the
  writer. That is the price of keeping propagation on.
- Turning on `logx` more than doubles the access-log line (3.3 to 8.5 us). The
  redaction patterns run on every string attribute; this was not profiled.
- The output write of the access log (a `write` to stdout per request) is not in
  these numbers.
- `obs`, `profiling` and the `env` registry have no per-request hook. `profiling`
  samples continuously in the background; its overhead was not measured here.
- `GET /metrics/json` is more expensive than it looks: a snapshot copies and
  sorts up to 10,000 samples and calls `runtime.ReadMemStats` (about 120
  microseconds and 160 KB per call with a full window). Do not poll it every
  second from many places.

## Is `metrics` superseded by `promx`?

**Not deprecated.** `promx` records the same facts, but not all of them, and
nothing can show that no consumer reads the JSON.

Where `server` uses `metrics.Stats` (this is all of it; no other package in the
repository does):

1. `server.New` creates `metrics.New()`, exposes it as the exported field
   `Server.Stats`, and installs `middleware.Metrics(stats)` (itself exported API
   that takes a `*metrics.Stats`) in the default chain.
2. `GET /metrics/json` returns `stats.Snapshot()` as JSON.

What `promx` gives for each field of that JSON:

| `/metrics/json` field | In `promx` |
| --- | --- |
| `total_requests`, `total_errors` | `sum(http_requests_total)`, and the same with `status=~"4..\|5.."` |
| `status_counts` | `http_requests_total` by `status` |
| `path_stats` | `http_requests_total` by `route` (cap 512, `_other` beyond it; the JSON caps at 1000) |
| `latency.avg_duration` | `http_request_duration_seconds_sum / _count` |
| `latency.buckets` (<10ms, <100ms, <500ms, <1s, >1s) | the `le="0.01"`, `0.1`, `0.5`, `1` buckets (default buckets include all four; `le` is inclusive, the JSON's bound is not) |
| `latency.p50`, `p95`, `p99` | `histogram_quantile`, interpolated inside the default buckets rather than exact over the last 10,000 requests |
| `system.goroutines`, `heap_alloc`, `stack_in_use` | `go_goroutines`, `go_memstats_heap_alloc_bytes`, `go_memstats_stack_inuse_bytes` |
| `start_time`, `uptime` | `process_start_time_seconds` |
| `last_request` | **nothing**. There is no last-request timestamp in `promx`. |
| the JSON itself | **nothing**. `promx` serves Prometheus text; there is no scraper-free structured view. |

Checked on a running `server.New` handler: every `promx` name in the table is
present in `/metrics`. `promx` also has things the JSON lacks: response sizes,
in-flight requests, per-method breakdown, exemplars.

Who depends on the JSON: of the 18 local repositories that import go-common
(see the census below), none imports `metrics` and none uses `Server.Stats`. In
a search of every local clone (source, configuration and Markdown files under
1 MB), the string `/metrics/json` appears only in copies of go-common's own
package table and in one service that does not import go-common and serves a
different JSON of its own at that path. No script, configuration or dashboard
reads it. That is a lower bound: it says nothing about the other services, the
operators' habits, or tooling outside these clones.

So the two conditions for deprecating are not met: `promx` does not cover
`last_request`, exact percentiles or a scraper-free JSON view, and the absence of
readers is not established. Keeping `metrics` costs a fraction of a microsecond
per request and an endpoint that has no HTTP-level test in the repository. To
decide, measure rather than guess: count `GET /metrics/json` in the fleet's access logs (the access log
records `path`) over a week. If it is zero apart from checks by hand, and the
team accepts losing `last_request` (or adds a `last_request` gauge to `promx`,
which is additive), add this to the `metrics` package comment, with removal not
before two minor releases later, as [api-policy.md](api-policy.md) requires:

```go
// Deprecated: use promx (GET /metrics). Removal no earlier than v0.104.0.
```

Removing the package would also remove `Server.Stats` and `middleware.Metrics`,
which is BREAKING.

## Usage census

Counts of distinct repositories, found by searching the local clones of the
fleet, that import each package directly in non-test code. Dated and worktree
copies of one service count once. **This is a lower bound**: the fleet has about
110 services and not all are cloned; 46 clone directories collapse to 18
repositories that import go-common at all. Switches that are environment
variables (`LOG_FORMAT`, `GRAPH_ENABLED`, `OTEL_*`, `PYROSCOPE_SERVER_ADDRESS`,
`DEBUG_ADDR`) live in deployment configuration, which the census does not read.

| Package | Repositories importing it directly |
| --- | --- |
| `server` | 12 (11 call `server.New`, 3 call `server.Run` or `RunTier`) |
| `env` | 9 (none uses the `env.Declare` registry) |
| `telemetry` | 5 |
| `graph` | 5 |
| `middleware` | 4 |
| `promx` | 2 (both use `promx.Registry()` or `NewEgressCollectors` for their own metrics) |
| `metrics` | 0 |
| `reqstats` | 0 |
| `obs` | 0 |
| `profiling` | 0 |
| `logx` | 0 (new in v0.102.71) |

None of the repositories that import `server` uses an observability option
(`server.WithoutRequestStats`, `server.WithStructuredLogs`, `promx.WithRouteFunc`,
`WithRouteLimit`) or calls `reqstats`, `obs.Init` or `profiling.StartFromEnv`
itself. They take what `server.New` gives them, which is why the defaults above
matter more than the options.

## Signals and result types

[outcomes.md](outcomes.md) says which type carries the answer of one call. The
signals here are the aggregate view of the same facts, and they connect like this:

| Result type | How it shows up as a signal |
| --- | --- |
| `errors` (status and code) | The status in `http_requests_total{status}`, `X-Request-Stats` `ok` (false on 5xx) and the access log. The stable `code` is only in the body. |
| `degraded` tokens | `fleet_degraded_total{primitive,suffix}` (automatic through `promx.AutoWire`), plus the `degraded` list in the response envelope. `meshclient` in fail-open mode appends them for you. |
| `meshresult` | No automatic counter. Log it or count it yourself on `promx.Registry()`. |
| `resilience` (breaker, load shed, retries) | The `circuitbreaker` and `loadshed` families, through `AutoWire`. |

Keep any label or span attribute you add low-cardinality: a status, a primitive
name, an outcome; never an id, a URL or a user. For a metric label, [Series
budgets](#series-budgets) says how to prove it.

## Series budgets

Every label multiplies the series a metric holds, and a histogram holds a series
per bucket (plus `+Inf`, `_sum` and `_count`) for each combination. One label that
takes its value from a request, a URL or a header makes a metric as large as an
attacker cares to make it: that took the fleet's Prometheus down twice in October
2026 (the `method` label of the HTTP metrics, then `host` on the egress and
fleetfetch histograms; 19 out-of-memory kills in the second). This table is the
most series each `promx` metric can hold in one process, **under hostile input**.
It is a ceiling, not what a service shows on an ordinary day (a crawler measured 219
egress series in total, against the 2,448 of the first row below).

The number is the product of the distinct values each label can take, times the
series one combination costs, as measured by driving hostile values through the
collector: `promxtest.AssertBounded` (see [`testhelpers/promxtest`](../testhelpers/promxtest/))
sends many distinct hosts, methods, paths, schemes, statuses and user agents, values
over 256 bytes and over 1 MiB, unicode and values that are not valid UTF-8, and fails
when a probe panics, when the series grow with the input, or when a label value is
longer than 256 bytes. `TestSeriesBudgets` and `TestCollectorsAreBounded` in
[`promx`](../promx/) then compare each metric with its row here, exactly: a metric
without a row, a row without a metric, a number that is not the ceiling, and a labels
column that is not the metric's labels all fail the build. A change that raises a
ceiling has to say so in this table, where the review sees it.

Three kinds of label, and what each needs:

- **Request-derived** (the process does not choose the value): `route`, `method` and
  `status` of the HTTP metrics; `host` and `scheme` of the egress, fleetfetch,
  backoff, backoffcoord and ratecoord metrics; `primitive` and `suffix` of
  `fleet_degraded_total`, whose tokens may carry a host. Bound it with
  [`promx.BoundedLabel`](../promx/boundedlabel.go) (the top N values that recur, or
  the first N, and `_other` for the rest; it also turns away values that are not
  valid UTF-8, which client_golang panics on, and values over 256 bytes), or map it
  onto a short fixed list with a `switch`, as `method`, `scheme` and `status` do. Add
  hostile probes to the collector's case in `promx/harness_test.go`.
- **One of a closed list** (`outcome`, `result`, `phase`, `source`, `reason`): use
  every value on the list in the case's probe, so that the row counts them all.
- **A name the service declares once at start-up** (`pool`, `gate`, `dep`, `check`,
  `upstream`, `ruleset`, `rule`): configuration, not input. Its rows assume 16 names;
  each name beyond that costs one more combination. Keep the names constants:
  building one from input (`"fetch-" + host`) is the bug this table exists to catch.

A new collector comes with a harness case (`TestEveryCollectorHasAHarnessCase` reads
the package source and fails without one) and rows here. The standard `go_*` and
`process_*` runtime collectors are client_golang's, constant per process, and have no
rows.

All rows together come to 497,220; the three HTTP histogram and counter rows alone
are 483,160 of that, because `route` is capped per label, not per
`(method, route)` pair: 514 routes by 10 methods is 5,140 pairs, each costing 14 and
12 series in the histograms.

| Metric | Labels besides `service` | Budget | How the labels are bounded |
| --- | --- | --- | --- |
| `http_requests_total` | method, route, status | 349,520 | 10 methods (nine standard and `OTHER`) x 514 routes (512 first-come, `_other`, `_unknown`) x 68 statuses (the registered codes, a class such as `4xx`, `_other`) |
| `http_request_duration_seconds` | method, route | 71,960 | 10 x 514 x 14 series per histogram |
| `http_response_size_bytes` | method, route | 61,680 | 10 x 514 x 12 |
| `http_requests_in_flight` | - | 1 | no label |
| `safehttp_egress_requests_total` | host, outcome, scheme, via_proxy | 2,448 | 34 hosts (32 heavy hitters, `_other`, `_unknown`) x 9 outcomes x 4 schemes (`http`, `https`, `_other`, `_unknown`) x 2 |
| `safehttp_egress_duration_seconds` | via_proxy | 28 | 2 x 14; no `host` since 0.105.0 |
| `safehttp_egress_response_bytes_total` | channel, host | 102 | 34 hosts x 3 channels |
| `safehttp_egress_blocked_total` | reason | 6 | the six reasons of `blockReason` |
| `fleet_fetch_total` | host, result | 272 | 34 hosts x 8 results |
| `fleet_fetch_duration_seconds` | result | 104 | 8 x 13 |
| `fleet_fetch_cache_age_seconds` | - | 11 | one histogram; no `host` since 0.105.0 |
| `safehttp_backoff_consults_total` | host, outcome | 774 | 258 hosts (256 first-come, `_other`, `_unknown`) x 3 outcomes |
| `safehttp_backoff_consult_latency_seconds` | - | 10 | one histogram |
| `safehttp_backoff_waited_seconds` | host | 2,838 | 258 hosts x 11: the largest host-labelled histogram left |
| `backoffcoord_consults_total` | host, outcome | 774 | 258 hosts x 3 |
| `backoffcoord_consult_latency_seconds` | - | 10 | one histogram |
| `backoffcoord_wait_seconds` | host | 2,838 | 258 hosts x 11 |
| `ratecoord_decisions_total` | host, outcome | 774 | 258 hosts x 3 outcomes |
| `ratecoord_fallback_total` | - | 1 | no label |
| `ratecoord_wait_seconds` | fellback | 24 | 2 x 12 |
| `fleet_degraded_total` | primitive, suffix | 1,122 | 66 primitives (64, `_other`, `_unknown`) x 17 suffixes (16 and `_other`; an empty one is `_none`) |
| `apikey_auth_total` | result, source | 40 | 5 results x 8 sources (`spiffe-mtls` and `spiffe-jwt` appear only when `SPIFFEAUTH_MODE` is set) |
| `apikey_keystore_call_duration_seconds` | result | 70 | 5 x 14 |
| `apikey_keystore_inner_duration_seconds` | result | 70 | 5 x 14 |
| `spiffe_verify_failures_total` | source, reason | 27 | 2 sources (`spiffe-mtls`, `spiffe-jwt`) and `other` x 9 fixed reasons (`spiffeauth.Reason*`, anything else is `other`); no series until `SPIFFEAUTH_MODE` is set |
| `spiffe_apikey_fallback_total` | principal, reason | 5,120 | at most 512 principals (the operator's peer-map values, then `_other`) x 10 reasons; a service has as many principals as callers with a mapping, 354 for the fetch cache; no series until `SPIFFEAUTH_MODE` is set |
| `apikey_cache_total` | result | 5 | 5 results |
| `apikey_cache_stale_age_seconds` | - | 13 | one histogram |
| `apikey_admin_total` | op, result | 25 | 5 ops x 5 results |
| `apikey_admin_duration_seconds` | op | 70 | 5 x 14 |
| `fleet_selftest_check_pass` | check | 16 | 16 declared checks |
| `fleet_selftest_check_runs_total` | check, result | 32 | 16 checks x 2 |
| `fleet_selftest_runs_total` | result | 2 | pass, fail |
| `fleet_selftest_run_duration_seconds` | - | 12 | one histogram |
| `fleet_dep_probe_ok` | dep | 16 | 16 declared dependencies |
| `fleet_dep_probe_runs_total` | dep, result | 32 | 16 x 2 |
| `fleet_dep_probe_latency_seconds` | dep | 224 | 16 x 14 |
| `policyeval_evaluations_total` | outcome, ruleset | 51 | 17 rulesets (16 and `_unlabeled`) x 3 outcomes |
| `policyeval_rule_fires_total` | rule, ruleset | 272 | 17 rulesets x 16 rules |
| `policyeval_errors_total` | ruleset | 17 | 17 rulesets |
| `fleet_envelope_emitted_total` | schema_version | 8 | 8 schema versions |
| `fleet_envelope_warnings_total` | reason | 4 | 4 warnings |
| `fleet_circuit_state` | upstream | 16 | 16 declared upstreams |
| `fleet_circuit_transitions_total` | from, reason, to, upstream | 720 | 16 x 3 x 3 x 5 reasons (fewer transitions exist) |
| `fleet_circuit_trips_total` | upstream | 16 | 16 |
| `pool_inflight` | pool | 16 | 16 declared pools |
| `pool_queue_depth` | pool | 16 | 16 |
| `pool_phase_total` | phase, pool | 80 | 16 x 5 phases |
| `loadshed_in_flight` | gate | 16 | 16 declared gates |
| `loadshed_admitted_total` | gate | 16 | 16 |
| `loadshed_shed_total` | gate | 16 | 16 |
| `proxysupplier_webshare_direct_refresh_total` | result | 2 | ok, error |
| `proxysupplier_webshare_direct_*` | - | 1 | the other five, read at scrape time |
| `proxysupplier_webshare_pool_default` | pool, account, class | 1 | one pinned default pool |
| `proxysupplier_webshare_pool_size` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `proxysupplier_webshare_pool_eligible` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `proxysupplier_webshare_pool_in_cooldown` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `proxysupplier_webshare_pool_refresh_total` | pool, account, class, result | 4,096 | 32 pools x 32 account labels x 2 classes x 2 results |
| `proxysupplier_webshare_pool_refresh_consecutive_failures` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `proxysupplier_webshare_pool_last_refresh_age_seconds` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `proxysupplier_webshare_pool_bandwidth_used_bytes` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes; a series exists only while the plan's quota reading is trusted |
| `proxysupplier_webshare_pool_bandwidth_limit_bytes` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes; a series exists only while the plan's quota reading is trusted |
| `proxysupplier_webshare_pool_bandwidth_sample_age_seconds` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes; a series exists only while a sample exists and the plan is active with a limit |
| `proxysupplier_webshare_pool_spent` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `proxysupplier_webshare_pool_below_reserve` | pool, account, class | 2,048 | at most 32 configured pools, 32 account labels, and 2 classes |
| `go_container_*` | - | 1 | twenty cgroup gauges and counters, read at scrape time |
| `fleet_graph_*` | - | 1 | six sender counters, read at scrape time |
| `fleet_safehttp_trace_admitted_total` | - | 1 | bounded sender admissions |
| `fleet_safehttp_trace_dropped_total` | - | 1 | sender full/stopped |
| `fleet_safehttp_trace_terminal_total` | outcome | 5 | five fixed terminal outcomes |
| `fleet_safehttp_trace_in_flight` | - | 1 | current sender occupancy |
| `fleet_credential_expiry_timestamp_seconds` | credential | 17 | 16 credential names (first-come, from `credfile.Open`) and `_other`; only credentials loaded from a file |
| `fleet_credential_reload_total` | credential, result | 34 | 17 x 2 results (`ok`, `error`) |
| `fleet_credential_reload_errors_total` | credential, reason | 136 | 17 x 8 reasons (the `credfile.Reason*` list) |
| `fleet_credential_stale_use_total` | credential | 17 | 17 |
| `build_info` | built_at, git_sha, go_common_version, go_version, version | 1 | constant for the life of the process |

## Known limits

Found against v0.102.71 while writing this page and listed so that an author is
not surprised. An item says when a later release fixed it; the rest are still true.

Wiring order:

- `obs.Init()` before `server.New` left the debug server's `/metrics` mirror
  empty for the life of the process: it captured the registry that existed when
  it started, and `promx.Init` had not run. `server.Run` calls `New` and `Start`
  itself, so the right order could only be had from a custom `server.Option`
  (options run after the collectors are wired). pprof was not affected.
  **Fixed in v0.102.74:** the mirror looks the registry up on every scrape, so
  `obs.Init()` can come before or after `server.New`.
- `promx.Registry()` and `promx.Handler()` before `promx.Init` hand back a
  throwaway registry. Anything you register on it is never served. Register
  after `server.New` returns.
- Calling `promx.NewHTTPCollectors(nil)` (or another constructor `AutoWire` already
  ran) on the shared registry after `server.New` panics with "duplicate metrics
  collector registration attempted".
- The default `/metrics` serves the private `promx` registry, not
  `prometheus.DefaultRegisterer`: metrics a service registers with `promauto`
  or the default registry do not appear on it.
- Two `server.New` in one process share the `promx` collectors but each has its
  own `metrics.Stats`, so the Prometheus and JSON views stop agreeing.

Label cardinality (`promx` `http_*`):

- The `route` label is the raw `r.URL.Path`, capped at 512 distinct values (and,
  since v0.107.0, a path that is not valid UTF-8 or is over 256 bytes is `_other`
  and never named: `GET /%ff` made the middleware panic after the handler had run,
  and a 1 MiB path would have been kept for the life of the process); the
  first 512 seen keep their own series, everything later is `_other` for the
  life of the process. `server.New` offered no way to change this:
  `AutoWire` takes no options, `HTTPCollectors` has no setter, and
  `WithRouteFunc` / `WithRouteLimit` only work on a collector you build
  yourself. The comment on `Server.PromHTTPCollectors` suggested otherwise.
  **Since v0.102.74** `server.WithPromRoute(fn, limit)` sets the route function
  and the limit for one server, and the comment points to it. The default is
  unchanged (the raw path, 512), so a service with parameterised paths has to
  opt in.
- The `method` label was `r.Method` with no cap, and Go's server accepts any
  token as a method. A probe sending 300 distinct methods to one path created 300
  new series sets; after about 900 requests the scrape was 2.0 MB and 22,000
  lines (about 27 lines per method-and-route pair). Reachable by anyone who can
  reach the port, before your auth middleware runs. **Fixed in v0.102.74:** a
  method other than GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS, CONNECT and
  TRACE is labelled `OTHER`.
- Because `/metrics` is unauthenticated, an identifier or token embedded in a
  request path becomes a label value readable there. `graph` templates paths
  (`/{id}`, `/{uuid}`, `/{token}`) and `promx` does not. `WithPromRoute` is the
  way to return a template instead.
- `fleet_degraded_total{primitive,suffix}` comes from whatever string is passed
  to `degraded.Sink.Append`. **Since v0.107.0** a process names at most 64
  primitives and 16 suffixes and counts the rest under `_other`; it was uncapped.
  The `host` labels of the backoff, backoffcoord and ratecoord metrics are capped at
  256 first-come values (the old egress rule, see v0.105.0 for why it fits a host
  label badly; the two `..._wait_seconds` histograms are the largest host-labelled
  families left, see [Series budgets](#series-budgets)), and `pool`, `gate`, `dep`,
  `check`, `ruleset`, `upstream` come from names in code: keep them constants.
- The `status` label was the response code as written, anything from 100 to 999,
  and a handler that relays an upstream's status writes whatever the upstream sent.
  **Since v0.107.0** a code nobody registered is its class (`499` is `4xx`, which a
  `status=~"4.."` matcher still selects) and one outside 100-599 is `_other`.
- The `scheme` label of `safehttp_egress_requests_total` was the scheme of the URL
  the caller handed to the client, so a service that fetches the URLs its users send
  could be made to mint one series set per invented scheme. **Since v0.107.0** it is
  `http`, `https` or `_other`.
- The metrics' cardinality is checked by tests, not by a linter: a lint rule on
  `WithLabelValues(` (forbidigo, tried with the pinned golangci-lint) matches the
  call and cannot see its arguments, so it flags `WithLabelValues("const")` as much as
  `WithLabelValues(r.URL.Path)`, which is not a rule anyone keeps.

Overlap and blind spots:

- Every request is counted by both `metrics` and `promx`, by design.
- `promx` and `metrics` count probe traffic (`/health`, `/readyz`,
  `/metrics/json`). `telemetry` and `graph` each keep their own list of probe
  paths and the lists differ: with graph emission on, `/readyz`, `/metrics/json`
  and `/schema` each produced a graph event, although the `graph` package says
  probes are excluded.
- A call that the fetch-cache delegate answers is counted in the `safehttp`
  egress family (`channel="cache_hit"`) and in the `fleetfetch` family. Do not
  add the two.
- Requests rejected by `fetchSourceMiddleware`, and the built-in `/metrics` and
  `/selftest`, never reach the access log, `reqstats`, `metrics` or `promx`.

Other:

- `reqstats` puts the service id and version in a header of every response that
  goes through the chain, error responses included. `bytes.out` is zero unless the
  handler sets `Content-Length` or calls `SetBytesOut`.
- Importing `obs` links `net/http/pprof`, whose `init` registers handlers on
  `http.DefaultServeMux`. A service that serves the default mux on a public
  listener must not import `obs`. (Go's behaviour; not tested here.)
- Only `egress`, `graph`, `runtimetune` and `LOG_FORMAT` / `LOG_LEVEL` are declared in the
  `env` registry. `DEBUG_ADDR`, `OBS_DISABLE`, `OTEL_*`, `PYROSCOPE_*` and
  `LOG_SKIP_PATHS` are not, so neither the start-up check nor `/debug/config`
  knows about them and a typo in one is silent.
- The package comment of `promx` said `telemetry.Init` calls `AutoWire`. It does
  not; only `server.New` (or a direct call) does. **Fixed in v0.102.74** (the
  comment).
