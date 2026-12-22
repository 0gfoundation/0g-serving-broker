# Rejection Observability Design

This document describes how the broker makes **rejected requests** observable — the
classified Prometheus counter, the bounded rejection summary log, and the recommended
production log level. It exists because of a real incident where a provider saw
sustained 15–30 RPS with near-zero revenue and there was **no way to diagnose it from
logs or dashboards**: requests were dying silently at the billing gate.

## The problem it solves

A request can be rejected at several points before it ever reaches the upstream model:

```
POST /chat/completions
  │
  ├─ global concurrency cap        → reject (global_concurrency)
  │     runs FIRST, as middleware, before the session is even validated,
  │     so it resolves no user address and attributes to none
  ├─ engine saturation (overloadGuard) → reject (backend_overloaded)
  │     POST only, same pre-session position; reads the engine's own
  │     queue / KV gauges instead of counting requests
  ├─ per-user RPM limit            → reject (rate_limit)
  ├─ per-user TPM limit            → reject (tpm_limit)
  ├─ per-user IPM limit            → reject (ipm_limit)
  ├─ per-user concurrency limit    → reject (concurrency)
  ├─ model-mismatch block          → reject (model_mismatch)
  ├─ model past its retirement date → reject (model_expired)
  ├─ billing / balance gate ───────┐
  │     ├─ account not on contract → reject (account_not_exist)
  │     ├─ provider not acknowledged → reject (not_acknowledged)
  │     └─ locked balance below reserve → reject (insufficient_balance)
  │
  ▼
  upstream model (billable)
```

Before this change, the billing-gate rejections were **completely silent**:
`ValidateRequestWithEstimatedFee` sets `ignoreError` on the user-caused paths, and
`handleBrokerError` skips logging whenever `ignoreError` is set. So a flood of
underfunded requests produced **no log line and no metric** — the "high RPS, zero
revenue" funnel was invisible. Meanwhile the rate-limit gate had the opposite problem:
it logged **one warning per rejected request**, which under a sustained flood is an
unbounded, disk-filling log-amplification vector (one incident produced a 191 MB /
1.17 M-line log for a single provider in one day).

## Metric: `broker_requests_rejected_total`

A single counter, labeled only by a **bounded** `reason`:

```
broker_requests_rejected_total{reason="rate_limit"}
broker_requests_rejected_total{reason="tpm_limit"}
broker_requests_rejected_total{reason="ipm_limit"}
broker_requests_rejected_total{reason="concurrency"}        # per-user concurrency cap
broker_requests_rejected_total{reason="global_concurrency"} # broker-wide maxGlobalConcurrent cap
broker_requests_rejected_total{reason="backend_overloaded"} # overloadGuard: engine queue / KV saturated
broker_requests_rejected_total{reason="signature_concurrency"} # signature fetches forwarded to a remote TEE
broker_requests_rejected_total{reason="signature_peer_concurrency"} # the same, per direct peer IP (429, off by default)
broker_requests_rejected_total{reason="model_expired"}      # model past its retirement date
broker_requests_rejected_total{reason="model_mismatch"}
broker_requests_rejected_total{reason="insufficient_balance"}
broker_requests_rejected_total{reason="not_acknowledged"}
broker_requests_rejected_total{reason="account_not_exist"}
broker_requests_rejected_total{reason="upstream_error"}   # unclassified server-side validation failure
```

> `account_not_exist` is recorded whenever the contract account lookup
> (`GetUserAccount`) fails. That lookup logs the underlying error at `error`
> level in the contract layer regardless of `ignoreError`, so a genuine
> RPC/node outage is never silent — but it does count under `account_not_exist`
> rather than a transport-error reason. A sustained spike there with healthy
> chain RPC means real not-yet-funded accounts; correlate with the contract-layer
> error log to rule out an RPC outage.

The counter is incremented **even when `ignoreError` suppresses the per-request log**,
so observability is decoupled from HTTP-error verbosity. With it, "high RPS + zero
revenue" becomes immediately obvious as `reason="insufficient_balance"` climbing while
`broker_requests_total` stays flat:

```promql
sum by (reason) (rate(broker_requests_rejected_total[5m]))
```

> **Naming.** The metric follows the existing `broker_*` family
> (`broker_requests_total`, `broker_requests_errors_total`) so it sits alongside them
> on existing dashboards. Issue #542 referenced it as `inference_request_rejected_total`;
> the `broker_` prefix was chosen for consistency.

### Capacity shedding is NOT a broker fault

The global cap's 503 is attributed `source="broker"` in
`broker_request_failures_total`, because `resolveFailureSource` keeps every 5xx
out of the client bucket. That is correct as attribution — the broker, not the
caller or the upstream, produced the response — but it is misleading as an
alert: `maxGlobalConcurrent` is a configured ceiling, so a provider whose traffic
doubles sheds correctly and pages an on-call engineer who finds nothing broken.

Exclude it explicitly. Before this reason existed the shed was
indistinguishable from a genuine internal 5xx (both `code=""`), so this is the
first time the exclusion is expressible:

```promql
# broker faults, excluding deliberate capacity shedding
rate(broker_request_failures_total{source="broker", code!~"global_concurrency|signature_concurrency"}[5m])

# capacity pressure, tracked on its own
rate(broker_requests_rejected_total{reason=~"global_concurrency|signature_concurrency|backend_overloaded"}[5m])
```

`signature_concurrency` is the same kind of 503. A signature fetch
(`GET /signature/<id>`, no body) does not take a global slot: the response it
verifies has already completed. The broker answers it from its signature cache,
or, on a decentralized TargetSeparated provider whose remote TEE signs, forwards
it upstream; only that forward takes a slot, of a separate cap
(`concurrencyLimit.maxSignatureForwardConcurrent`, default 32), so a cached
fetch never hits it. Sustained, it means lookups are waiting on a slow remote TEE
(a slot is held until the upstream answers or `signatureForwardTimeout`,
default 8s, passes), or someone unauthenticated is requesting signatures for ids
the broker does not hold, which can crowd out genuine forwarded lookups.
`maxSignatureForwardPerIP` (off by default) bounds one direct peer's share; past
it the fetch gets 429 under `signature_peer_concurrency`, charged to the caller.
It keys on the TCP peer (an IPv6 peer by its /64), so behind a proxy all callers
share one key, and the router, which calls from a few egress IPs, needs a value
above its own concurrent lookups per IP.

`backend_overloaded` is a 429 recorded under `source="upstream"`, not `broker`: the
engine is full and the caller did nothing wrong. It therefore does count toward
upstream-failure alerts, deliberately — a saturated engine is exactly what those
should page on. Sustained `backend_overloaded` means the engine itself is full
(queue or KV cache), typically from a few very long requests rather than many —
look at the engine's running/queue/KV panels, not at the broker's concurrency caps.

The guard also exports two gauges, registered only when it is enabled and
monitoring is on (a box without the guard exports neither, so a sustained
`up == 0` never means "not configured"; right after start it reads 0 until the
first scrape lands, which is immediate):

```promql
# enabled but unable to read the engine — it is admitting everything, unprotected
broker_overload_guard_up == 0            # alert when sustained for a few minutes

# currently shedding
broker_overload_guard_shedding == 1
```

`up` drops to 0 on any failed scrape: sglang started without `--enable-metrics`,
a wrong port, or a gauge renamed by an engine upgrade.

Sustained `global_concurrency` means raise the cap or add capacity, not debug the
broker. Note it counts unauthenticated traffic too — the cap runs before session
validation.

### Why `reason` is the only label

`reason` is sourced exclusively from a fixed constant set (`monitor.Rejection*`), so
cardinality is bounded. A per-user label is deliberately **not** used — user addresses
are unbounded and would explode series count. Top offenders are surfaced through the
aggregated log instead (below).

## Bounded rejection summary log

Per-event rejection logging is replaced by a periodic aggregator
(`api/inference/internal/proxy/rejection.go`). Every `rejectionFlushInterval` (60s) it
emits **at most one line per reason** that saw activity:

```
request rejections [insufficient_balance]: 189231 in last 1m0s across 3 user(s); top: 0x4870…a4E9=189000, ...
```

Properties:

- **Bounded volume** — one line per reason per interval, independent of request rate.
  A flood can no longer fill the disk through the log path.
- **Bounded memory** — distinct addresses tracked per reason are capped
  (`maxRejectionUsersPerReason`); the excess is folded into a `(+N from untracked addrs)`
  overflow tally rather than growing the map.
- **Truncated addresses** — full addresses never reach the log (per CLAUDE.md guidance).
- **Final flush on shutdown** — `Proxy.Close()` stops the aggregator after one last flush.

## Recommended production log level

Run mainnet at **`level: info`** (the built-in default). At `level: debug` the proxy
emits ~3+ verbose lines per request (`Proxy: method=...`, `ReadAll success`, full
`request saved` struct, signature lines) — even for silently-rejected requests — which
is what amplified the incident log to 191 MB/day. The classified counter plus the
aggregated summary above provide the diagnosis that `debug` was being abused for, at a
tiny fraction of the volume. Reserve `debug` for short, targeted investigations.
