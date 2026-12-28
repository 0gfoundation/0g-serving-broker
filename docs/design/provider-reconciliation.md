# Broker ↔ Provider Reconciliation Design

This document describes how the broker exposes its own billing ledger — as a usage report
per upstream, period, and timezone — so an operator can reconcile it against the **upstream
provider's** billing statement, the missing edge in the system's accounting triangle. It
exists so that a divergence between "what the broker billed users for" and "what the
upstream actually served / charged us for" becomes a measurable number instead of an
invisible leak. The broker produces the numbers; the operator does the comparison.

## The problem it solves

Around inference billing, the system maintains **three independent ledgers that should
agree**:

| Ledger | Kept by | Authoritative on | Status before this design |
|--------|---------|------------------|---------------------------|
| **① Upstream ledger** | The upstream engine / vendor (e.g. MiniMax, Ali, a decentralized TEE GPU) | What was actually computed / what the vendor charges | Not in this repo — obtained out-of-band |
| **② Broker ledger** | This repo: per-request `input_count`/`output_count`, `input_fee`/`output_fee`/`fee`, TEE signatures | What was billed to users, at what price | `request` / `daily_stat` / `user_daily_stat` |
| **③ On-chain ledger** | The settlement contract: 0G actually deducted | What settled on-chain | `pending_settlement` + `TEESettlementResult` events |

The **② ↔ ③** edge is already reconciled: `internal/event/reconciliation_processor.go`
scans on-chain `TEESettlementResult` events and matches them against `pending_settlement`
records, expiring stale ones (see `model/pending_settlement.go`). That is
broker-vs-chain reconciliation.

This design adds the **① ↔ ②** edge: broker-vs-provider. With it, the triangle closes —
any single edge that fails to balance localizes the fault to "the upstream over/under-counted",
"the broker's pricing/counting has a bug", or "billed traffic never reached the chain".

### Why this matters even when token counts look "same-source"

In the TeeTLS scenario the broker derives `input_count`/`output_count` from the `usage`
field the upstream returns in each response (`internal/ctrl/chatbot.go`). One might argue
the upstream's daily statement and the broker's counts share an origin and must be equal.
They do not, for two reasons:

1. **Independent aggregation paths.** The upstream's daily invoice is produced by its own
   billing subsystem, at a different time, from a different pipeline than the per-response
   `usage` field. Divergence between them is a real signal.
2. **The broker drops rows.** `request` rows are **deleted at settlement**
   (`ctrl/settlement_tee.go` → `AccumulateAndDeleteRequests`) and zero-output rows are
   pruned after an hour. If the broker crashes after the upstream call succeeded but before
   the request row is persisted, the broker never bills that request — yet the upstream
   still counts it and charges us. That is a **cost leak** (we paid the vendor, we never
   charged the user), and it is exactly what ① ↔ ② reconciliation surfaces.

## Constraints that shape the design

These are hard constraints from how provider statements actually arrive, not assumptions:

- **Manual and periodic.** The upstream statement is not an API. An operator (Admin)
  periodically requests it from the vendor. Reconciliation is therefore **Admin-driven**,
  not an automatic background poller.
- **Heterogeneous across vendors.** Different upstreams expose different fields. MiniMax
  provides input / output / total tokens. Another vendor may provide only a total cost, or
  only request counts. The design must **not** grow per-vendor parsing code.
- **Coarse granularity.** A vendor statement is typically a **daily** total, not a
  per-request log. Reconciliation cannot rely on matching individual `request_hash`es
  against the upstream.
- **Foreign day boundaries.** The vendor's "day" is defined in the vendor's timezone.
  MiniMax bills on a **China-timezone (UTC+8) daily** boundary. The broker's existing
  `daily_stat` is bucketed in **UTC**, so a naive same-date comparison compares different
  sets of requests at the edges.
- **Multiple upstreams per broker (planned).** Today one broker fronts one upstream, but a
  broker will route to **several vendors at once** (e.g. MiniMax *and* Ali), and **the same
  model may be routed to more than one vendor** (failover / load-balancing). Each vendor
  issues its own statement, so the broker must know, per request, **which vendor actually
  served it**.

## Design principles

### 1. Report-only: the broker emits its numbers, the operator compares

The broker does **not** take the vendor's statement as input, does **not** parse any
vendor-specific format, and does **not** judge a pass/fail tolerance. It answers one
question — *"for upstream X, over period [start, end] in timezone Z, what usage did the
broker record?"* — and returns its own totals plus a per-model breakdown. The operator
compares that against the vendor's statement themselves.

This keeps the broker side free of any per-vendor knowledge: the only per-vendor facts are
*request parameters* — the `upstream` label, the period, and the timezone. Adding a new
vendor is a new query, never a code change. (An earlier design had the broker ingest the
statement and compute a per-dimension diff with a tolerance band; that was dropped —
operators only wanted the report, and a broker-side tolerance verdict is redundant when a
human does the comparison.)

### 2. The broker must retain finer granularity than the reconciliation granularity

If the broker only stores UTC *daily* totals, it can never re-slice them into a UTC+8 day,
and every reconciliation against a foreign-timezone statement produces spurious
edge mismatches. The broker therefore records **hourly UTC** aggregates, from which any
whole-hour-offset timezone's daily boundary can be reconstructed exactly (see
[Timezones](#timezones-and-boundary-handling)).

### 3. `upstream` is a first-class, per-request dimension, stamped at routing time

Because the same model may be routed to different vendors, `model` alone cannot attribute
usage to a vendor. Each request records the **billing counterparty that actually served
it**, decided at the moment the broker selects and dispatches to a backend (the proxy
layer) — **not** inferred from static config, which would be wrong under failover or
dynamic routing (the intended target ≠ the served target).

## Data model

Two new server-set columns on `model.Request` (`Upstream` and `Unit`). Both are stamped by
the broker, never client-supplied, so — like the existing `ModelName` — they do not appear
in the generated `Bind()` and require no `model/gen` regeneration.

### `Request.Upstream` (new field)

A new column on `model.Request`, populated in the proxy/dispatch path with the vendor label
of the backend that served the request. Immutable once set. Population by scenario:

| Scenario | `upstream` value |
|----------|------------------|
| TeeML (decentralized GPU) | `self` (no external vendor; reconciled against the engine's own logs) |
| TeeTLS, single upstream (today) | seeded from `service.providerIdentity` (e.g. `minimax`) — required and validated for centralized providers (`config.go`) |
| Multi-upstream (planned) | a per-target vendor label from the routing config, stamped at dispatch |

`providerIdentity` exists for forwarders — centralized (the real vendor, e.g. `minimax`)
and standard (a neutral operator label; the upstream itself stays hidden) — and is empty
for decentralized ones, so it is **not** used as the reconciliation key directly — it merely *seeds*
`upstream` in the single-centralized-upstream case. The reconciliation schema and logic are
identical across all three scenarios; only the field's population source changes when
multi-upstream routing lands. **No schema or query change is needed when that happens.**

### `Request.Unit` (new field)

A new column on `model.Request` recording the authoritative billing unit (`tokens` /
`seconds` / `images` / `units`) for that request's `InputCount`/`OutputCount`. Stamped at the point the
response processor decides the unit and sets the counts — in particular the `isDurationBilled`
branch in `ctrl/speech_to_text.go`, since STT splits between seconds (whisper) and tokens
(gpt-4o-transcribe) by response shape, so the unit cannot be inferred from `service_type`
alone. Carried into the `hourly_usage_stat` key at settlement.

### `hourly_usage_stat` (new table)

The retained aggregate that reconciliation reads. It mirrors `daily_stat`'s role (a
non-user-scoped rollup written inside the settlement transaction) but at hourly resolution
and with the `upstream`, `model`, and `unit` dimensions added:

| Field | Type | Notes |
|-------|------|-------|
| `hour` | DATETIME (UTC, truncated to the hour) | Part of primary key; bucketed by the request's `created_at`, **not** settlement time (see below) |
| `upstream` | VARCHAR | Part of primary key; vendor label from `Request.Upstream` |
| `model` | VARCHAR | Part of primary key; the served model |
| `unit` | VARCHAR | Part of primary key; the authoritative billing unit for the count columns (`tokens` / `seconds` / `images` / `units`) |
| `rate_class` | VARCHAR | Part of primary key; the mutually-exclusive, whole-request price class within a `unit` (chatbot input-length tier `tier:<=32000`, video resolution `res:1080p`). Populated in Phase 2 (was reserved-empty in Phase 1); `""` when the request carries no price class (untiered chatbot, per-image, whisper seconds). Being in the PK from the start avoided a primary-key-altering migration. See [the cost dimension](#cost-dimension-reconciliation-a-generic-rate_class-dimension--raw-base-unit). |
| `is_whitelisted` | BOOL | Part of primary key; whitelisted traffic is counted here (it hits the upstream) but tagged so settlement-side views still exclude it — see [Definitional alignment](#whitelisted-traffic-must-be-counted-even-though-it-is-not-billed) |
| `service_type` | VARCHAR | Informational context (`chatbot` / `speech-to-text` / `text-to-image` / …) |
| `request_count` | BIGINT | Always recorded (unit-agnostic) |
| `input_count` | BIGINT | Raw, same semantics as `Request.InputCount` for the row's `unit` |
| `output_count` | BIGINT | Raw, same semantics as `Request.OutputCount` for the row's `unit` |
| `cached_input_tokens` | BIGINT | Optional sub-category; cache-**read** input tokens (`0` when not reported / not applicable) |
| `cache_write_input_tokens` | BIGINT | Optional sub-category; cache-**write** / cache-creation input tokens (`0` when not applicable) |

Primary key: `(hour, upstream, model, unit, rate_class, is_whitelisted)`. Row cardinality
stays tiny (a day is ≤ a few dozen rows per model), so a retention pruner analogous to
`user_daily_stat`'s trims old rows. Further sub-category columns (e.g.
`reasoning_output_tokens`) are added when the corresponding usage detail is parsed.

It is written in the same atomic path that already accumulates `daily_stat` /
`user_daily_stat` and deletes settled requests
(`db.AccumulateAndDeleteRequests`), so the hourly rollup survives request deletion and never
double-counts.

**Bucket by `created_at`, not settlement time.** `daily_stat` attributes usage to the
*settlement* day (`UTC_DATE()` at the moment of settlement). Reconciliation must instead
attribute usage to when the request actually happened, because that is how a provider
statement buckets it. So the hourly rollup groups each request by `req.CreatedAt.UTC()`
truncated to the hour — computed per request in Go during the accumulation loop — rather than
by the single settlement date the sibling `daily_stat` upsert uses.

**`unit` is authoritative and per-request, not inferred from `service_type`.** The
`input_count`/`output_count` columns carry whatever unit the request was billed in, and that
unit is **not** a function of `service_type`: within `speech-to-text`, whisper responses
(`{"type":"duration","seconds":N}`) are billed by **seconds** while gpt-4o-transcribe
responses (`{"type":"tokens","input_tokens":N,…}`) are billed by **tokens** — the
`isDurationBilled` branch in `ctrl/speech_to_text.go` decides per response. So the unit is
stamped on the `Request` at the exact point that branch runs and `InputCount`/`OutputCount`
are set, then carried into the rollup key. This keeps the aggregate faithful and avoids the
lossy token-column skip `daily_stat` makes for STT (#530):

| `service_type` | `unit` | `input_count` | `output_count` |
|----------------|--------|---------------|----------------|
| chatbot | `tokens` | input tokens | output tokens |
| speech-to-text (whisper) | `seconds` | seconds | 0 |
| speech-to-text (gpt-4o-transcribe) | `tokens` | input tokens | output tokens |
| text-to-image / image-editing | `images` | 0 | image count |
| video-generation | `seconds` | 0 | raw output seconds (resolution carried in `rate_class`) |
| embedding | `tokens` | input tokens | 0 |
| decisions | `tokens` | input tokens | output tokens |
| tool | `units` | 0 | the tool's own count (`usage.units`), 0 included |

A tool service writes these rows in the background: each call adds its count to a row in
memory, and every 5 s the rows are written (one upsert per tool and hour). Every caller of a
tool service is the router, so every call is whitelisted, and a call that waited on the table
would hold its slot, and the router's kept-alive connection, for as long as the database is
slow.

- Each write takes one connection and pings it before it sends the upsert. A row whose write
  certainly did not count stays in memory and is added into the next write: no connection
  could be had or the one taken did not answer the ping (MySQL down or restarting, a
  connection broken during its handshake or dead in the pool), the server refused the
  upsert (a MySQL error: it is one autocommit statement, so nothing of it applied), or the
  driver never sent it (`driver.ErrBadConn`).
- Any other failure came after the upsert was sent (the connection broke during it, or the
  protocol went out of step), so the row may or may not have been counted. It is dropped
  rather than risk counting it twice. The write has no client timeout, which would leave the
  outcome unknown as well.
- A write waiting over 30 s on the database (a locked table holds it for as long as the lock
  is held) is logged and counted as `outcome="stalled"`; its rows stay in memory.
- At shutdown the writes, the one in progress and a last one, get 5 s in all. With the
  server's 30 s that needs the broker container's `stop_grace_period` at 40 s (Docker's
  default is 10 s), for one tool service per process: instances shut down one after another,
  so each further tool service adds 5 s. Rows not yet tried when that ends were not written;
  the row a write was still on may or may not have been; usage added after it is not written.
  All are dropped.

Every dropped row is logged with its hour, upstream, tool and counts. With `monitor.enable`
(and a `metricsReader` to read it), `broker_tool_usage_write_failures_total` counts them as
`outcome="dropped"`, writes kept for the next one as `outcome="retried"` (the signal of a
database that refuses writes; a row refused for good, say the table is missing, is retried
every 5 s and counted each time) and stalled writes as `outcome="stalled"`; all three are
exported at 0 from the start. Normally the table lags the calls by up to 5 s. While writes
fail or wait, the summed rows stay in memory, a handful an hour, and a crash or kill in that
time loses them unlogged; shutdown's own drops are logged, but the metric dies with the
process. Other service types write each request's row as it ends, as before.

Reconciliation interprets the counts from `unit`: a `tokens` statement (MiniMax) is compared
token-for-token, an `images` statement against `output_count`, a `seconds` statement against
`input_count` (converted to the vendor's unit, e.g. minutes). The "compare only the fields
present" logic is unchanged; only the unit interpretation is keyed off `unit`.

## Timezones and boundary handling

The core rule: **reconcile from hourly UTC buckets, re-summed into the boundary the vendor
declares.** Three mechanisms compose:

1. **Ask and record the vendor's boundary.** The statement's timezone and period are Admin
   inputs (`timezone`, `periodStart`, `periodEnd`). This is free and mandatory — a wrong
   timezone silently biases every comparison.
2. **Re-bucket, don't pre-commit.** Because the broker keeps hourly UTC buckets, it sums the
   exact set of hours that fall inside the vendor's day. A whole-hour-offset timezone maps
   to a whole number of hour buckets, so the reconstruction is **exact**.
3. **Report over the whole statement period.** Requesting an entire billing period (a week,
   a month) rather than isolated single days confines boundary ambiguity to the two edge
   hours; over a long period their weight is negligible, so the residual clock-skew / sub-hour
   noise the operator sees when comparing is tiny.

### Worked example: MiniMax (UTC+8, daily)

MiniMax's "2026-06-29" is the UTC half-open interval `[2026-06-28T16:00Z, 2026-06-29T16:00Z)`.
The broker sums its hourly buckets over exactly those 24 hours. China observes **no DST** and
is a **whole-hour** offset, so the reconstruction has **zero boundary error** — this is the
clean case the hourly-UTC store is designed to exploit.

### Edge cases

- **DST-observing vendor timezones.** A local "day" is 23 or 25 hours twice a year; summing
  the correct set of hour buckets still reconstructs it exactly.
- **Half-hour / 45-minute zones** (UTC+5:30, UTC+5:45). Hour buckets cannot split a partial
  hour, leaving **≤ 1 hour** of boundary slippage per period edge — a small edge in the
  reported numbers the operator accounts for. If a vendor bills in such a zone and tighter
  precision is needed, 30-minute buckets can be adopted without changing the report logic.

## Report construction

Given an optional `upstream`, plus `periodStart`, `periodEnd`, and `timezone`:

1. Convert `[periodStart, periodEnd]` in `timezone` to a UTC hour range (`reconciliationWindowUTC`).
2. Query `hourly_usage_stat` for rows where `hour` is in that range, filtered to `upstream`
   **when one was requested** (omitted → all upstreams); returns per-`(upstream, model, unit,
   service_type)` sums.
3. Group by upstream (sorted by name for a deterministic response). Within each upstream,
   aggregate into `totalsByUnit` (counts summed across models, keyed by billing unit) plus a
   `totalRequests`, and pass the per-model rows through as `perModel` for drill-down.

The response is the broker's own numbers only, grouped under `upstreams` (one entry when a
specific upstream was requested, one per upstream otherwise). The operator compares each
upstream's per-unit totals against that vendor's statement (a token statement against
`totalsByUnit["tokens"]`, an image statement against `["images"]`, etc.).

**Cost / money is out of scope for the report.** The rollup stores usage counts, not fees,
so a currency comparison (vendor cost in USD vs broker fee in 0G) is not produced here; see
the cost-dimension open question for the deferred `rate_class` approach.

## Definitional alignment: what counts as a token / a request

Most reconciliation gaps are not lost data — they are the two sides *counting different
things*. These definitional mismatches are systematic (they recur every period) and must be
handled explicitly, not absorbed as noise.

### Whitelisted traffic must be counted, even though it is not billed

Whitelisted users (internal services, monitoring) bypass billing and **never create a
`request` row** (`proxy.go`; see `user_daily_stat.go`). But that traffic still hits the
upstream and still appears on the upstream's statement. If the rollup only sees billable
requests, every reconciliation shows a **persistent, unexplained shortfall equal to the
whitelisted volume** — and the vendor cannot subtract it for us (it cannot tell which of our
calls were whitelisted).

Therefore the hourly rollup **must count whitelisted traffic too**, tagged with an
`is_whitelisted` flag so reconciliation can include it against the vendor total while
everything else (settlement, `daily_stat`) continues to exclude it. Consequence: the hourly
counter cannot be written *only* inside `AccumulateAndDeleteRequests` (which runs for
billable, settled requests). Whitelisted requests need a separate increment into
`hourly_usage_stat` at response completion, since they are deleted from no table because they
were never inserted into one.

Two consistency details on that increment:

- **Bucket by receive time, not completion time.** The whitelisted request carries no
  persisted `created_at`, so the proxy stamps a receive timestamp on it and the increment
  buckets by that hour — matching the `created_at` bucketing of billable rows. Otherwise a
  slow request that crosses an hour boundary would land in a different hour on the
  whitelisted vs the billed path, making the broker's own data internally inconsistent.
- **Count the request even without parseable usage.** If the upstream response carries no
  usable usage (malformed / partial / a service with no billable seconds), the request is
  still recorded with `request_count = 1` and zero counts — because whitelisted traffic has
  no other capture, so dropping it would make it permanently invisible, which is exactly the
  leak this is meant to catch. (This means the request-count dimension includes requests the
  broker merely *saw*; a vendor that excludes failed requests may differ — the "what counts
  as a request" caveat below.)

### Token sub-categories: cache, reasoning, audio

`InputCount` collapses what vendors report — and price — as **three disjoint input buckets**.
Anthropic (via the LiteLLM path, `chatbot_litellm.go`) reports `input_tokens` (fresh, excludes
cache), `cache_creation_input_tokens` (cache **write**, itself split by TTL into 5-minute and
1-hour buckets), and `cache_read_input_tokens` (cache **read**). The broker sums all three into
`PromptTokens`/`InputCount`, and surfaces the sub-categories on `Usage`: `PromptTokensDetails
.CachedTokens` (read, earns the discount from #522) and `CacheWriteTokens` / `CacheWrite1hTokens`
(write, billed at a per-TTL premium via #568/#573). Reconciliation records both cache
sub-categories from these fields — but the single `InputCount` still hides them, so both remain
reconciliation-relevant, for two reasons:

- **Token-definition alignment.** A vendor statement itemizes fresh / cache-read / cache-write
  separately. Comparing the broker's collapsed `InputCount` against any single itemized bucket
  leaves a definitional gap — not a bug.
- **Cost / margin.** The three buckets carry three different vendor rates (fresh 1×, read a
  discount, write a premium), so the cost dimension cannot be reconstructed from a single
  input number.

The rollup therefore records `cached_input_tokens` (read) and `cache_write_input_tokens`
(write, the sum of the 5-minute + 1-hour TTL tiers); the fresh bucket is derivable as
`input_count − read − write`. `reasoning_output_tokens` is added likewise once thinking models
are served and `completion_tokens_details` is parsed (see #529).

### What counts as a "request"

Errored / zero-output requests (the broker prunes zero-output rows after an hour), upstream
retries (the broker may count one where the vendor counts the retried attempts), and
client-disconnect (the broker bills the completed response) are all points where "one
request" can mean different things on the two sides. For each, either align the definition
with the vendor or note it as expected edge noise — but decide deliberately rather than
discovering the gap during a comparison. STT second-rounding (`billableSeconds`) and
broker-vs-vendor timestamp skew are small enough to ignore.

## Output

The endpoint returns a single JSON **usage report** (`ctrl.ReconciliationReport`): the
window it resolved (`windowStartUtc`/`windowEndUtc`) and an `upstreams` array (sorted by
name). Each entry has `totalRequests`, `totalsByUnit` (counts summed across models, keyed by
billing unit — `requestCount`, `inputCount`, `outputCount`, `cachedInputTokens`,
`cacheWriteInputTokens`), and `perModel` (the per-`(model, unit, service_type)` breakdown).
No verdict, no vendor numbers — the operator compares each upstream against its statement.

Prometheus metrics / a bounded summary log for automated drift alerting are **Phase 2** —
they only make sense once the broker itself compares, which the report-only design
deliberately does not do.

## Admin endpoint

```
GET /v1/admin/reconciliation?upstream=minimax&start=2026-06-29&end=2026-06-29&timezone=%2B08:00
Authorization: Bearer app-sk-<token>
```

Query params: `upstream` (optional — omit for all upstreams), `start` / `end` (required,
`YYYY-MM-DD` inclusive, in `timezone`), `timezone` (optional fixed offset like `+08:00`;
defaults to UTC). Reuses the
same admin authentication and whitelist gate as `/v1/admin/usage/daily`
(`internal/handler/usage_stats.go`). Read-only against `hourly_usage_stat` — it never
mutates billing state.

## Assumptions and limitations

- **Reconciliation is per-broker, not fleet-level.** Vendor billing is **per API key, and
  each broker instance uses its own account/key**. So although one vendor is fronted by
  multiple on-chain provider addresses (production `/v1/models` shows `provider_name: "Aliyun"`
  under seven distinct addresses), each of those brokers has its own Aliyun sub-account and its
  own statement — there is no shared account to aggregate. Reconciliation therefore stays on
  each broker: the per-broker `/v1/admin/reconciliation` endpoint reconciles that broker's
  `hourly_usage_stat` against the statement for **its** key. No central aggregation layer is
  needed. Two operational consequences: (1) the Admin must feed each broker the statement for
  *its own* key — pasting another broker's statement will look wildly off; and (2) the
  `upstream` label (e.g. `aliyun`) is not globally unique to a key — it is the broker instance
  that pins the key, so any cross-broker report rollup must distinguish by provider address,
  not by `upstream` name alone. The clean 1:1 (key ↔ broker ↔ statement) holds only while that
  key is not also consumed elsewhere; external use of the same key still shows as an
  irreducible broker-side shortfall.
- **Reconcile on the upstream model id, not `canonical_id` or the user-requested model.** A
  vendor statement itemizes by *its own* model name (OpenRouter bills `zai-org/GLM-5-FP8`,
  Aliyun bills `glm-5`), whereas `canonical_id` collapses distinct upstream models into one
  (`glm-5`) and `Request.ModelName` holds the client-requested id (possibly an alias, and
  rewritten by `UpstreamModel` before dispatch). The rollup's `model` dimension must therefore
  be the identifier actually sent upstream, or per-model lineup against the statement fails and
  same-canonical/different-upstream models collide.
- **Tiered and cache pricing make cost non-linear in tokens.** Many models price by
  input-length tier (`TieredPricingConfig`: the base price is multiplied by the tier whose
  `maxInputTokens ≥ prompt_tokens`, *before* cache billing), and cache read/write carry their
  own rates (including Anthropic's 5-minute vs 1-hour cache-write premiums, `cache_write` /
  `cache_write_1h`). So the cost dimension cannot multiply
  aggregate tokens by a single price — the effective rate is per-request. Either stamp the
  applied effective price/tier on each `Request`, or bucket tokens by tier in the rollup.
- **Currency mismatch on cost.** As above, `cost` is a margin check, not a hard balance.
- **Coarse granularity.** With daily vendor statements, reconciliation resolves to the
  period, not the individual request. If per-request drill-down is ever required, a retained
  per-request billing log (keyed by `request_hash`, not deleted at settlement) can be added
  as a later phase — the aggregate design does not preclude it.
- **STT dimension.** Reconciled by request count (and, later, duration), not tokens.

## Phased rollout

- **Phase 1 — hourly store + Admin usage-report endpoint.** Add `Request.Upstream` /
  `Request.Unit` / cache sub-category fields, the `hourly_usage_stat` table (written in the
  settlement accumulation path, plus the whitelisted-traffic increment), and the
  `GET /v1/admin/reconciliation` endpoint that returns the broker's usage for an upstream
  over a period/timezone. This is the whole value: the operator compares that report against
  the upstream statement (the ① ↔ ② check).

  > A broker-internal self-check (recompute each request's `fee` from its counts × price;
  > compare accrued revenue to `confirmed` `pending_settlement` totals) was considered as a
  > zero-dependency add-on but **dropped**: the fee recomputation is near-circular (same code,
  > same counts, same price → always equal, unless it re-prices against a different source),
  > and the revenue-vs-settled check overlaps the existing `reconciliation_processor` (② ↔ ③).
  > The only sliver of unique value — a continuous *cached-price vs on-chain-price* consistency
  > check that does not wait for a statement — can be added later as a tiny standalone check if
  > price-cache drift proves to be a real risk.
- **Phase 2 — the cost (`rate_class`) dimension ✅ implemented; multi-upstream stamping still
  gated.** The `rate_class` dimension (see below) is now populated and grouped in the report.
  The remaining Phase 2 item — stamping `Request.Upstream` from the routing layer when
  multi-upstream routing lands — is unchanged: no reconciliation-schema change, only how
  `upstream` is populated. (A persisted `reconciliation_report` trend table and
  Prometheus/summary-log observability were considered and **dropped**: the operator runs the
  report on demand and compares it against the vendor statement by hand, so a persisted time
  series and usage metrics add infrastructure without changing that workflow.)

## Cost-dimension reconciliation: a generic `rate_class` dimension + raw base unit ✅ implemented

The hourly rollup records usage counts, not fees. To reconcile against a **tiered** vendor
statement — where the same base unit is billed at a different effective rate depending on a
mutually-exclusive, whole-request attribute — the report groups usage by that attribute
(`rate_class`) so each class lines up against a statement line. Consistent with the report-only
model, the broker does no money math: it emits counts grouped by `rate_class`, and the operator
compares. Two pricing wrinkles share the same shape, and one mechanism covers both:

| Case | base unit | attribute that changes the rate | `rate_class` value |
|------|-----------|---------------------------------|--------------------|
| Chatbot tiered pricing (`TieredPricingConfig`) | token | input-length tier (0–32k / 32k+ …) | `tier:<=32000`, `tier:unbounded` |
| Video generation | **second** | resolution (1024² / 1080p …) | `res:1080p` |

`rate_class` is the mutually-exclusive, whole-request price class within a unit — **not** the
coexisting token sub-categories (cache read/write live in their own columns, since one request
has all of them at once; likewise a future realtime request's audio-vs-text tokens are
columns/units, not `rate_class`).

How it is populated (`Request.RateClass`, server-set at billing time, then carried into the
hourly rollup and grouped in the report):
- **Chatbot tiered**: `input_count` is already raw tokens. The applied input-length tier is
  stamped from `matchedTierRateClass`, which mirrors the `getTierMultipliers` match billing uses
  exactly, so the reconciliation label can never drift from the billed tier. Whitelisted chatbot
  traffic is stamped the same way (unbilled by the broker but still billed by the vendor at the
  tiered rate). Untiered models leave it `""`.
- **Video**: the rollup now stores **raw seconds** (from `resolveVideoBilling`) with resolution
  as `rate_class` (`res:<size>`), and the unit reverted from the old resolution-weighted
  `video_units` to `seconds`. The resolution-weighted amount survives only as the fee (billing
  is unchanged) and the output-count metric — it is no longer the stored reconciliation count,
  which had folded resolution in and lost the raw seconds.
- **Cache-write TTL** (5m vs 1h) is a coexisting sub-category, not a `rate_class`; if per-TTL
  cost matters, split `cache_write_input_tokens` into two columns rather than using
  `rate_class`.

The usage-dimension report is unaffected (tier/resolution change only the price, never the
token/second counts) — the `rate_class` grouping is purely additive.

## Open questions / future work

### Other

- Whether to add a 30-minute bucket resolution if a UTC+5:30/+5:45 vendor is onboarded.
- A retained per-request billing log (keeping request-level detail instead of deleting at
  settlement) was considered as an alternative source of truth — it would also give
  arbitrary-range/timezone queries and `request_hash` drill-down. **Deferred**: at ~100k
  requests/day and growing, even a bounded/partitioned raw table is far heavier than the
  hourly rollup, and the raw-detail/drill-down need is currently weak. The hourly aggregate is
  the chosen primary; revisit only if request-level drill-down becomes a real requirement.
- Whether to auto-ingest common vendor statement formats (CSV) via a generic
  column-mapping config — still no per-vendor code, only per-vendor data mapping.
