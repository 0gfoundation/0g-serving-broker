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
  ├─ tool service only, in the same middleware, before any slot:
  │     caller outside the whitelist, by the address its token claims
  │                                → reject (not_whitelisted), 403 tool_caller_not_allowed,
  │     no session or an invalid one → 400 validate session (no reason),
  │     body unread; only a token signed by a whitelisted key goes on
  ├─ global concurrency cap        → reject (global_concurrency)
  │     runs FIRST, as middleware, before the session is even validated
  │     (except on a tool service, above), and attributes to no user. 503,
  │     but 429 tool_busy on a tool service. There a body over 1 MiB takes
  │     a file-parse slot here instead
  │     → reject (tool_concurrency), 429 tool_busy, body unread
  ├─ engine saturation (overloadGuard) → reject (backend_overloaded)
  │     POST only, same pre-session position (on a tool service, after the
  │     caller gate like the cap above); reads the engine's own
  │     queue / KV gauges instead of counting requests
  ├─ tool service, caller outside the whitelist: refused above. The
  │     handler keeps its own check as a second line, which the gate
  │     leaves nothing to catch → reject (not_whitelisted), 403 tool_caller_not_allowed
  ├─ per-user RPM limit            → reject (rate_limit)
  ├─ per-user TPM limit            → reject (tpm_limit)
  ├─ per-user IPM limit            → reject (ipm_limit)
  ├─ per-user concurrency limit    → reject (concurrency)
  ├─ tool service, file-parse cap  → reject (tool_concurrency), 429 tool_busy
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
broker_requests_rejected_total{reason="tool_concurrency"}   # tool service: maxFileParseConcurrent cap (429 tool_busy)
broker_requests_rejected_total{reason="not_whitelisted"}    # tool service: token claiming an address outside the whitelist, unverified (403 tool_caller_not_allowed); anyone can drive it, and so does a whitelist missing the router's wallet: tell them apart by the router's error_id=tool_provider_caller_not_allowed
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

On a tool service the global cap answers 429 `tool_busy` in the tool error
format instead, attributed `source="upstream"` like the file-parse cap, with no
model label (the body is unread): the 0G router marks a provider failed on any
503, but only throttles it on a 429. A signature fetch on a tool service takes no global
slot at all: the router fetches one for every call before it charges, and the
broker answers it from its cache.

Elsewhere, the global cap's 503 is attributed `source="broker"` in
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
rate(broker_request_failures_total{source="broker", code!="global_concurrency"}[5m])

# capacity pressure, tracked on its own
rate(broker_requests_rejected_total{reason=~"global_concurrency|backend_overloaded|tool_concurrency"}[5m])
```

`backend_overloaded` is a 429 recorded under `source="upstream"`, not `broker`: the
engine is full and the caller did nothing wrong. It therefore does count toward
upstream-failure alerts, deliberately — a saturated engine is exactly what those
should page on. Sustained `backend_overloaded` means the engine itself is full
(queue or KV cache), typically from a few very long requests rather than many —
look at the engine's running/queue/KV panels, not at the broker's concurrency caps.

`tool_concurrency` (a tool service with `maxFileParseConcurrent` file-parse calls
already in flight; a body over 1 MiB counts as one before it is read, and is
refused unread with no user attribution, labelled `file-parse` even on a tool
service that does not offer file parsing; every tool body, large or not, must
arrive within 5s plus its length at 1 MiB/s, else 408, charged to the caller) is likewise a 429 under `source="upstream"`: it answers exactly
as a full tool server does, so the router cannot tell the two apart. The metrics
can: the broker's own refusal has `code="tool_concurrency"`, a `tool_busy` relayed
from the tool server has none. It is deliberate shedding (searches and fetches
keep running), so keep it out of upstream-failure alerts and watch it with the
capacity query above:

On a tool service a full global cap is shed the same way (429 `tool_busy`,
`source="upstream"`, `code="global_concurrency"`), so exclude both codes:

```promql
# upstream faults, excluding the broker's own shedding
rate(broker_request_failures_total{source="upstream", code!~"tool_concurrency|global_concurrency"}[5m])
```

The overload guard also exports two gauges, registered only when it is enabled and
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
