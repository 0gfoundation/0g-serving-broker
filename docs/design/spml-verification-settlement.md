# Spml (Immaculate/LDD) Verification — Settlement Integration

This document describes how the broker integrates the **Spml verifiable-inference
verdict** into settlement, so that inferences which fail verification are not
billed to the user. It covers the trust model, the request-time and
settlement-time flows, the data model, configuration, behavior, and how to test
it.

> **Scope — read this first.** This document covers the **verdict gate**: the
> broker reads a per-request verdict the verifier emits and gates each
> request's settlement on it (§5), so a voided request never enters the
> TEE-signed settlement batch. The gate needs no smart-contract change and no
> GPU-node change.
>
> The branch also carries the **SPML payout** work: pool-funded settlement,
> EIP-712 payout vouchers, the voucher relay, attested TLS with public-key
> pinning, the attestation gate, and signed invoice / settlement-check
> requests. That work *does* change the contract (`api/libs/0g-serving-contract`
> is pinned at `4fdacff`, the merge of 0g-serving-contract #53) and *does*
> change the GPU node. Parts of it are described below, where the gate depends
> on them: what a verdict means for the node's payout (§5, §7, §10), the payout
> tables and what to watch when upgrading with pending payout rows (§6), and
> the attestation gate's configuration and its `verdict_key` check (§2, §7).
> The full design is in the specification below, and "unchanged" /
> "untouched" in §2 and §8 speak of the verdict gate only.
>
> - **Specification**: the Spml repo's `docs/spml-design.md` — §3 the end-to-end
>   flow, §4 vouchers, §5 the three communication layers, §7 attestation gating.
> - **Implementation here**: `internal/ctrl/{payout_spml,payout_relay,
>   attestation_spml,tls_pin,spml_sign,settlement_spml}.go`,
>   `internal/handler/payout.go`, `internal/db/spml_payout.go`,
>   `model/spml_payout.go`.
> - **Live rollout record**: the Spml repo's `docs/archive/spml-testnet-changelog.md` (current state: `docs/spml-deploy.md`).

---

## 1. Background

The Spml pipeline (based on the *Immaculate* paper) audits an untrusted GPU
provider by recomputing a sampled subset of inferences in FP32 and measuring the
**Logit-Distance-Distribution (LDD)** between the provider's committed logits and
the reference model. A request is judged `PASS` or `REJECT` by tail-probability
tests (a commitment that fails its integrity checks is a `REJECT` without them);
sampled-out requests are `UNVERIFIED`; a streamed request that failed after
its first token is `VOID` (§3).

The verifier node speaks the OpenAI chat-completions API and returns, per
request, a `ZG-Verdict` response header: `PENDING` or `UNVERIFIED`, and
`PASS` / `REJECT` only in its blocking mode; the final `PASS` / `REJECT` / `VOID`
comes from its settlement check (§3). The
broker already proxies through this verifier as its inference target. This
integration makes the broker **act on that verdict at settlement time**.

---

## 2. Topology & trust model

```mermaid
flowchart LR
    User[User / SDK] -->|chat request + signed headers| Broker
    Broker -->|proxy to targetUrl| Verifier[Spml Verifier CPU-B in TDX]
    Verifier -->|generate + commitment| GPU[GPU node vLLM, untrusted]
    GPU -->|text + top-K commitment| Verifier
    Verifier -->|FP32 LDD recompute, sets ZG-Verdict| Verifier
    Verifier -->|response + ZG-Verdict| Broker
    Broker -->|sanitized response| User
    Broker <-->|settlement tx| Contract[(InferenceServing contract)]

    classDef trusted fill:#e7f5e7,stroke:#3a3;
    classDef untrusted fill:#fde8e8,stroke:#c33;
    class Verifier,Broker trusted;
    class GPU untrusted;
```

- **GPU node** — untrusted prover. Produces text plus a per-token top-K logit
  commitment. It is *upstream of the verdict*; on the inference path it never talks to the
  broker (for its payout it fetches a voucher from the broker's relay, §8).
- **Verifier (CPU-B, in TDX)** — the trust root and auditor. Recomputes the
  sampled subset in FP32, decides `PASS`/`REJECT`, and sets `ZG-Verdict`.
- **Broker** — points its `targetUrl` at the verifier, records the verdict per
  request, and gates each request's settlement on it (§5).
- **Contract** — unchanged by the verdict gate (the payout work changes it,
  see the scope note). It verifies the broker's TEE signature over
  `(RequestsHash, TotalFee, …)`; because voided requests are removed *before*
  signing, the fee and hash naturally cover only the requests that settle.

### Known assumption: the provider audits itself (today)

In the current deployment **one operator runs all three services**: the
untrusted GPU node, the verifier that audits it, and the broker that settles.
The auditor and the audited party share an operator, so the integrity of the
whole scheme rests on the verifier actually running the published code inside
TDX — that attestation is the *only* thing separating "independent audit" from
"the provider grading its own homework". Two consequences:

- The verdict-authentication mechanism (§3) pins the verifier's signing key,
  which proves the verdict came from *that key holder*. That the key holder is
  the attested verifier is checked indirectly: with the attestation gate on,
  each poll reads `verdict_address` from the verifier's `/health` on the TLS
  key the attestation covers and requires it to equal `spml.verifierAddress`
  (check `verdict_key` of the scan statement). Another address, or none,
  fails the gate at once like any other check; a `/health` that could not be
  read, with nothing else wrong, is a poll that could not observe (§7). This trusts the attested image to report its own key: the
  address is not in the quote or in the tappscan record, whose attested
  runtime data holds only the tapp signer, the TLS key and a nonce. On chain,
  `spmlSigner` is still set by the contract owner.
- The target end-state is a **neutral verifier tier**: verifiers operated
  independently of providers (shared/rotating, or network-operated), so the
  audit is adversarial by construction rather than by attestation alone.

Until the neutral verifier tier exists, read every guarantee in this document with that assumption
attached.

---

## 3. Request-time flow (verdict capture)

The broker captures the verdict as the response streams back, keyed by the
request's primary key (`RequestHash`). The row already exists at this point
(`CreateRequest` runs before the upstream call).

```mermaid
sequenceDiagram
    autonumber
    participant U as User
    participant B as Broker (proxy + ctrl)
    participant V as Verifier
    participant DB as Broker DB

    U->>B: POST /v1/chat/completions
    B->>DB: CreateRequest (RequestHash = nonce, fee = 0)
    B->>V: forward request (targetUrl) + header ZG-Request-Hash
    V-->>B: 200 OK + headers ZG-Verdict (PENDING/UNVERIFIED), ZG-Verdict-Sig
    Note over V: sampled requests audit in the background (non-blocking)
    Note over B: handleChargingResponse / handleChargingStreamResponse
    B->>B: recover secp256k1 signer of "spml-verdict-v1|verdict|hash", compare with spml.verifierAddress
    B->>DB: recordSpmlVerdict → UpdateRequestVerdict(hash, verdict)
    B->>DB: bill: UpdateRequestWithAccurateTokens(hash, fees…)
    B-->>U: sanitized response
```

`recordSpmlVerdict` is a no-op when the integration is disabled and for
whitelisted (unbilled) traffic. It runs for a 200 response only. A 200 with no
`ZG-Verdict` header records nothing outside strict mode (**fail-open**) and
`INVALID_SIG` in strict mode. A non-200 from the verifier goes to the error
path (`handleServiceError`) before any verdict is recorded, in strict mode
too, and the request is not billed.

**Non-blocking verdicts.** The verifier answers immediately: a sampled request
carries `ZG-Verdict: PENDING` (its LDD recompute is queued in a background
worker), an unsampled one `UNVERIFIED`. Both are signed. The final
`PASS`/`REJECT`/`VOID` is fetched by the settlement gate from the verifier's
`POST /v1/settlement/check` (§5), so clients never wait on the FP32 recompute.
`VOID` is the verifier's final verdict for a stream that failed, not a
judgement of the node's work. Only a streamed request gets it, and (from
spml `6cc3571`) only for a failure after its first forwarded token, when the
response head with the signed `PENDING`/`UNVERIFIED` header is out: the
commitment failed binding (wrong prompt, output not matching what was
streamed, stopped early without an end-of-sequence token), the GPU call
failed or timed out, the verifier itself failed to finish the request, or a
verifier restart cut the stream (the restarted verifier resolves it to
`VOID`). A failure before the first token is answered like a failed
non-streamed request: a plain 502/503/504 (500 when the failure is the
verifier's own) with no verdict header, and nothing recorded. While a stream is in flight the settlement check answers `PENDING`
for it. `VOID` means the request did not happen as far as money is concerned,
once the broker has read it: the row is deleted unsettled. In practice it reaches the
broker only through the settlement check. In a round where that check does not reach the verifier
the gate falls back to the verdict recorded from the response header (§5), so a
stream whose header said `UNVERIFIED` settles in that round although the
verifier holds a `VOID` for it; one whose header said `PENDING` stays parked.
The verifier's legacy blocking mode
(`--sync-verify`) still puts the final verdict in the response header, and
`force_verify` traffic (dashboard samples, dataset-test overrides; honoured
on the verifier's operator surface only) verifies inline. Neither is available
for a streamed request, which is refused with 400.

### Verdict authentication

The verdict decides settlement, so it must not remain an unauthenticated
plaintext header — otherwise whatever sits at `targetUrl` (a misconfigured
upstream, an interposed proxy, a non-TDX process posing as the verifier)
controls who gets paid. The broker only acts on a verdict whose
`ZG-Verdict-Sig` — a secp256k1 EIP-191 signature, 0x-hex, 65 bytes — recovers
to `spml.verifierAddress` (required under `providerType: spml`) over

```
"spml-verdict-v1" + "|" + verdict + "|" + RequestHash
```

The broker sends `RequestHash` upstream as `ZG-Request-Hash` and the verifier
folds it into the signed payload, making every signature **single-use**: a
`PASS` captured from one response cannot be replayed onto another request, and
a `REJECT` cannot be rewritten to `PASS` without breaking the signature. The
domain prefix separates verdict signatures from the GPU node's commitment
signatures (`spml-commitment-v1`).

In a response header every verdict is signed, `PENDING` included, and the
header path checks whichever one arrives. Two failure modes, chosen by
`spml.strictVerdict`:

- **strict off (default)**: an unauthenticated verdict is *ignored* (logged;
  the request settles under fail-open). Protects revenue. Stripping the header alone launders nothing, since
  the settlement check fills in a row with no recorded verdict (§5); an
  attacker who also makes that check fail can still launder a REJECT — acceptable only under
  the gate's detection-not-deterrence posture (§10).
- **strict on**: a missing/unverifiable verdict — an unsigned `PENDING` too —
  is recorded as `INVALID_SIG`, and the request is **voided** at settlement
  (deleted unsettled, §5) whatever `spml.rejectGatesSettlement` says, unless
  the settlement check supplies a correctly signed final verdict for it first.
  Stripping the header now costs the request's revenue instead of laundering
  it.

Relevant code: [`recordSpmlVerdict` / `verifySpmlVerdictSig`](../../api/inference/internal/ctrl/spml_hooks.go),
[`UpdateRequestVerdict`](../../api/inference/internal/db/request.go); verifier-side
signer: `_sign_verdict` in `pipeline/verifier_node/serve_verifier.py` (0g-spml
repo; key via `--verdict-key` / `$SPML_VERDICT_KEY`, its address surfaced on the
verifier's `/health` as `verdict_address`).

---

## 4. When is a request verified? (randomized sampling)

Whether a request is verified is decided **per request, inside the verifier,
when the request arrives** — not by the broker. By default the recompute
itself runs after the response, in a background worker: the header says
`PENDING` and the broker reads the final verdict at settlement (§5). With
`--sync-verify` the recompute runs inline, before the response. The broker
never samples; it only reads the `ZG-Verdict` header and the settlement check.

For every request the verifier always **generates** (it needs the text and the
commitment). Whether to pay for the expensive part — the **FP32 LDD
recompute** — is sampled before the node is called, because a streamed
response sends its verdict header with the first token. The default
(asynchronous) flow:

```mermaid
flowchart TD
    A[request arrives at verifier] --> B[build prompt, pick node]
    B --> D{_should_verify?}
    D -- "sampled in (prob = rate, or forced)" --> P[header verdict = PENDING]
    D -- "sampled out" --> K[header verdict = UNVERIFIED]
    P --> C[GPU /generate: text + top-K commitment]
    K --> C
    C --> E[decode commitment, bind it to this request]
    E --> L[respond with signed ZG-Verdict header]
    L -- "PENDING only" --> F[background worker: ldd.verify, FP32 recompute under _verify_lock]
    F --> G{integrity checks + tail tests}
    G -- pass --> H[final verdict = PASS]
    G -- fail --> I[final verdict = REJECT]
    H --> S[read by the broker at /v1/settlement/check]
    I --> S
```

- **Every request**, sampled or not: the commitment is decoded and bound to
  the request (its prompt ids must be the prompt the verifier sent, its output
  ids must fit `max_tokens` and end-of-sequence), and the bill is counted from
  the committed ids. (A streamed response's header leaves with the first
  token, before the commitment exists; a binding failure after that is a
  `VOID`, §3.)
- **Sampled in** → the header says `PENDING`; the FP32 recompute is queued and
  runs after the response, one at a time behind a lock (`_verify_lock`). Its
  `PASS` or `REJECT` is what the settlement check returns. An audit that
  never ran to a judgement ends `UNVERIFIED` instead: the verifier restarted
  while it was queued (§10), or ran out of memory on it. Any other error
  raised by the audit is a `REJECT`.
- **Sampled out** → no recompute: the header says `UNVERIFIED`, and that is
  the final verdict.
- Neither path waits for the recompute, so the header never carries `PASS` or
  `REJECT` in this mode (one exception: a non-streamed request that re-uses the
  hash of one that ended `REJECT` or `VOID` gets that verdict in its header; a
  streamed one still gets a signed `PENDING` / `UNVERIFIED` head. The broker
  sends a fresh hash per request). With `--sync-verify`, and for `force_verify`
  requests, the recompute runs inline and the header carries the final
  verdict; only there does a sampled request return later than an unsampled
  one (table below).

### Sampling strategies

Controlled by two verifier settings, `SPML_VERIFY_SAMPLE_RATE` (0..1) and
`SPML_SAMPLE_STRATEGY`:

| `rate`        | behavior                                              |
|---------------|------------------------------------------------------|
| `>= 1.0`      | verify every request (default in the demo config)    |
| `<= 0.0`      | sample nothing (probes of quarantined or probation nodes and operator `force_verify` requests are still audited) |
| `0 < rate < 1`| sample per `SPML_SAMPLE_STRATEGY` below              |

| Strategy        | Rule                                              | Use |
|-----------------|---------------------------------------------------|-----|
| `random` (default) | independent coin flip `rand() < rate` per request | **Production.** Unpredictable to the provider — the paper *requires* audit selection be indistinguishable, else a provider could cheat only on requests it knows are unaudited. |
| `deterministic` | accumulator: `acc += rate`, fire when `acc >= 1.0` (exact 1-in-N stride) | **Load-test only.** Predictable, so unsafe in production; exists to make the sampled fraction easy to verify. |

### Why a small sample suffices (N vs α)

To detect a provider cheating on an `α` fraction of requests, with per-request
detection rate `p`, at confidence `η` (evasion probability), the number of
audited queries is

```
N = log(η) / log(1 - α·p)
```

`N` depends only on `α` and `η` — **not on total traffic volume**. E.g. α=0.1,
p=1%, η=5% → N ≈ 3,000 audited queries for 95% overall detection. So even at
billions of requests/day, a small fixed `rate` over enough traffic catches a
cheater with high probability, and the proving cost amortizes to negligible.
This is the "randomized auditing reduces proving cost" result.

### Inline vs asynchronous sampling

| | **Inline (`--sync-verify`)** | **Asynchronous (default)** |
|---|---|---|
| When recompute runs | during the request | right after the response, in a background worker |
| Hot-path latency | sampled requests pay FP32 cost | none — every response returns at GPU speed |
| Verdict availability | immediately, in `ZG-Verdict` header | header says `PENDING`; final verdict via `POST /v1/settlement/check` |
| Extra needs | none | verdict store keyed by `ZG-Request-Hash` (in memory, backed by the durable log `SPML_VERDICT_STORE`) + the settlement check (§5) |

The sampling math is identical either way; the only difference is **when** the
recompute cost is paid and where the final verdict is read. The async mode is
what makes verification invisible to client latency; the settlement gate (§5)
is what makes it still bite at billing time.

---

## 5. Settlement-time flow (verdict enforcement)

Settlement is already batch-based. The addition is a **gate** immediately after
the unprocessed requests are listed and before they are grouped into a
TEE-signed batch: the broker asks the verifier for the final verdicts of all of
them, 2000 hashes a request (one failed request fails the whole check) (resolving the `PENDING` ones from the async audit path), then
decides, request by request, which of them settle.

```mermaid
flowchart TD
    A[SettleFeesWithTEE] --> B[db.ListRequest: unprocessed, not settling]
    B --> C{providerType spml?}
    C -- no --> E[group by user]
    C -- yes --> D[gateSettlementWithSpml]
    D --> D0[POST verifier /v1/settlement/check with the listed hashes, 2000 a request]
    D0 --> D1[authenticate + merge verdicts, persist changes]
    D1 --> X[partition by verdict, per request]
    X -- "VOID / INVALID_SIG / aged-out / REJECT with rejectGatesSettlement" --> V[delete those rows unsettled: not charged, not paid]
    X -- PENDING --> P[park via skip_until, 5 min]
    X -- "everything else, advisory REJECT included" --> E
    E --> F[createUserSettlement: RequestsHash + TotalFee + TEE EIP-712 signature]
    F --> G[PreviewSettlementResults]
    G --> H[contract.SettleFeesWithTEE batch]
    H --> I[processOutcomes: delete settled rows]
```

Decision rule (per request — a voided request never takes the rest of the
batch with it; "voided" means the row is deleted unsettled, so the user is not
charged and the node is not paid):

- **`VOID`**, and strict-mode **`INVALID_SIG`** → voided, always. Neither is a
  threshold judgement, so `spml.rejectGatesSettlement` does not apply. Logged
  as `Spml: N request(s) the spml answered VOID for […] …; voiding those` and
  `Spml: N request(s) with missing/bad verdict signature […]; voiding those`.
- **`REJECT`** → depends on `spml.rejectGatesSettlement`. **Off (the
  default)**, because the LDD thresholds are uncalibrated, it is advisory: the
  request settles like any other — the user *is* charged — and only the payout
  is withheld (its fee stays in the pool instead of accruing to the node,
  since the spml will not vouch for a `REJECT` hash). Logged as `Spml: N
  REJECT'd request(s) […] — ADVISORY ONLY, still settling: …`. **On**, the
  request is voided: `Spml: CHEAT — voiding N REJECT'd request(s) […] (the
  remaining M in this batch still settle)`. Either way the verifier retains
  the per-request / per-node audit records and the broker logs the flagged
  hashes.
- **audits still pending** → those requests are parked with a short
  `skip_until` (`SpmlPendingRetryDelay`, 5 min) and re-gated on a later
  cycle; the rest of the batch settles normally. A request the check keeps
  answering `PENDING` for is parked for as long as its audit runs.
- **`UNKNOWN`** (the verifier has no record of the hash: no entry was ever
  written for it — the verifier died before the request finished, or its
  `/state` was lost — or the entry was trimmed from its durable verdict log,
  which is cut to the newest 1M entries (`SPML_VERDICT_LOG_KEEP`) at each start;
  with that log on, as it is by default, a restart alone, or
  eviction from the in-memory store, no longer causes it, see §10 for the spml
  versions) → outside strict mode a request recorded `PENDING`
  becomes `UNVERIFIED_LOST` and settles, not paid out to the node. In strict
  mode a request still waiting for its audit does not settle unaudited: it
  stays `PENDING` and is parked
  (one whose header verdict was never recorded becomes `PENDING` here too),
  with a warning that names it, until it is older than
  `spml.pendingMaxAgeSeconds` (default 24h, measured from the request row's
  `created_at`; 0 = never). (A request whose header already carried a signed
  final verdict keeps it: `UNKNOWN` never replaces a final verdict, so an
  unsampled request recorded `UNVERIFIED` still settles.) Then it is voided — the record will not come back,
  and until the row goes its fee counts against the user's unsettled total:
  `Spml: N request(s) […] older than spml.pendingMaxAgeSeconds (24h0m0s) and
  still without an audit record at the spml (UNKNOWN); voiding those …`.
- **otherwise** (`PASS` / `UNVERIFIED` / `UNVERIFIED_LOST` / no verdict
  outside strict mode) → settle normally (fail-open).

The final verdicts in the settlement-check results are authenticated exactly
like the header path: each (`PASS` / `REJECT` / `UNVERIFIED` / `VOID`) carries
a secp256k1 signature over `"spml-verdict-v1|verdict|hash"` and is only acted
on if it recovers to `spml.verifierAddress`; one that does not is ignored, or
in strict mode recorded as `INVALID_SIG`. Unlike in a response header,
`PENDING` and `UNKNOWN` arrive unsigned here: they are transient and can only
defer — never decide — payment, and neither can replace a final verdict
already recorded. If the verifier is unreachable the gate falls back to the
header-recorded verdicts; in strict mode a request with none recorded is
parked for that round instead of settling.

Relevant code:
[`gateSettlementWithSpml` / `resolveSpmlVerdicts` / `partitionSpmlRequests`](../../api/inference/internal/ctrl/settlement_spml.go);
verifier-side: `settlement_check` in `pipeline/verifier_node/serve_verifier.py`
(0g-spml repo).

---

## 6. Data model

Two columns are added to `request`, both `not null default ''`:

| Column   | Type           | Meaning                                              |
|----------|----------------|------------------------------------------------------|
| `verdict`| `varchar(16)`  | `PASS` / `REJECT` / `UNVERIFIED` / `VOID` / `PENDING` (async audit in flight) / `INVALID_SIG` (strict mode) / `UNVERIFIED_LOST` (audit record lost, non-strict), or `''` if unrecorded |
| `node`   | `varchar(64)`  | the GPU node that served the request (payout attribution), or `''` |

Migrations: `add-verdict-to-request` and `add-node-to-request`
([migrate.go](../../api/inference/internal/db/migrate.go)). Both columns default to
`''`, so existing rows and the disabled path are unaffected.

Payout accrual lives in two more tables, created only under `providerType: spml`:
`spml_payout` (one row per node plus the spml's cut row: cumulative owed and the
pending hashes) and, from `edce8feb`, `spml_writeoff`. Every time a refusal
changes what a node or the spml is owed, the transaction that changes it writes
one `spml_writeoff` row: `node`, `amount` (off the node), `cut` (off the spml's row),
`hashes` (JSON array of every hash that left the node's pending set in that write, the
ones the spml said had already landed included) and `note` (the broker's summary of
what it did: how many hashes had landed, how many were un-accrued and for how much;
the spml's own refusal line is not stored). Two cases write a row: an un-accrual
(§6 below), and a re-split at a lowered cut cap, whose row has a negative `amount`
(the node gains what the cut loses) and no hashes. Un-accrual cannot be undone, and
a node can read neither TEE's log (the broker's is served only to the provider wallet,
`GET /v1/logs`), so this table is the durable record of what a node lost and why. No
endpoint serves it: it is read from the database.
(The general migration list also still creates an unused `assay_payout` table on every
broker, whatever its provider type.)

### Upgrading with pending payout rows

`spml_payout.pending_covered` holds, per node, the settled requests the spml has not
acknowledged yet. Its entry format grew over time, and an upgrade keeps whatever is
pending, so a newer broker can meet all three:

(That holds for a broker that already has a `spml_payout` table. One that accrued under the
earlier table name, `assay_payout`, starts with an empty `spml_payout`: nothing carries the rows
over, so rename the table before the first start on this code or what was pending stays behind.)

| Entry | Written by | How it is invoiced now |
|---|---|---|
| hash, fee, cut, rate (`h`,`f`,`c`,`b`) | 9e9c3f66 and later | At its stored rate, at most 2,000 hashes per request. |
| hash, fee, cut | before 9e9c3f66, once fee and cut were stored | At the rate recovered from the fee/cut split, so a later change of `spml.payout.verifierCutBps` does not re-price it. Same 2,000-hash limit. |
| hash only, or hash and fee | earlier still | Hash only: the node's whole pending list goes out in one request at the configured rate, **outside the 2,000-hash limit**. Hash and fee: at the configured rate, and an `amount mismatch` on it is kept pending for an operator, not written off. |

Before upgrading a broker that may still hold rows of the last kind, let its payout
drain: keep the old broker running with the spml reachable until every node row reads
`invoiced = 1` with an empty `pending_covered`, and do not change
`spml.payout.verifierCutBps` in between. A broker whose pending entries all carry a fee
and a cut needs no such step.

### Lost invoice responses need a matching spml

When the response to an invoice is lost, the spml has already recorded the invoice (and
signed its voucher, if it carried one) and the broker re-sends it. The spml has to answer that replay from its ledger: the same
voucher again for the same cumulative, or `already covered` for the hashes its ledger
already covers (when new work was appended, or when the node has no voucher to return). The spml does so from 0g-spml `c49196f` on. An
older spml refuses
both forms with `delta N is not the sum of fees M`, which the broker cannot act on: the
node stays pending until the spml is upgraded.

A hash whose node share is zero (a zero gross fee, or a 100% cut) leaves the node's cumulative
where it is. From 0g-spml `84f39d7` on the spml checks such a hash like any other (verdict,
amount, the declared cut rate against the on-chain cap) and then records it as covered
without signing a voucher; the broker clears it on that `ok`. `c49196f` skipped those checks
when the node already held a voucher at that cumulative: it answered with that voucher, as
if the hash were a replay. So run a 100% cut only against `84f39d7` or later (at a lower
rate a positive fee always has a positive node share and `c49196f` checks it). Hashes
`c49196f` answered that way were never recorded and are not re-checked after the upgrade.

With amounts enforced (`SPML_PAYOUT_ENFORCE_AMOUNT=1`), an spml older than `44bc6de` refuses a
hash it has no record of as `no token data recorded`, which a broker up to `62362de2` cannot act
on, so the node's later hashes wait behind it. From `44bc6de` on the refusal reads `not in my ledger`, as
it always did without enforcement, and the broker un-accrues the hash: its node share and
cut come off the rows and the fee stays in the pool (an entry stored without a fee is kept
for an operator instead). Deploy `3b461bc` or later for this: `44bc6de` up to it could
also give that answer for a verified hash that left the spml's in-memory verdict store
while the invoice was being checked. The rest of that node's invoice is
sent again in the next round, not the same one.

A hash whose record exists but carries no token counts gets one of three answers from an
spml from `9c38e4c`, still with amounts enforced:

| Refusal line | The spml's entry | What the broker does |
|---|---|---|
| `<hash>: audit still pending` | `PENDING`: a stream still in flight, whose counts come when it ends | changes nothing and logs the refusal (`Payout: spml REFUSED invoice …`); the hash stays pending and the node's chunk is invoiced again next round |
| `<hash>: verdict X is not payable` | final and not payable (the `VOID` a restart makes of an open stream) | un-accrues the hash, as for a `REJECT` |
| `<hash>: no token data recorded` | final and payable, recorded without counts; that never changes | a broker from `067f43d6` un-accrues the hash, like an amount mismatch; an older broker cannot act on the line and the rest of the node's chunk waits behind the hash |

An spml up to `aee800f` answers `no token data recorded` in all three cases, so against
such an spml the newer broker un-accrues on that line whatever the entry is. The second
row is also what ends a rollback: an spml older than `6cc3571` rewrites the marker of a
stream that was open at its start as a payable `UNVERIFIED` without counts, and the spml
from `9c38e4c` makes that entry `VOID` again at its next start.

The un-accrue prefixes are in `reconcileRefusal`: `not in my ledger`, `verdict `,
`attributed to `, `amount mismatch`, `no token data recorded`; `already covered` clears the
hash as paid. A rate above the on-chain cut cap is re-split at the cap (`resplitAboveCap`).
Any other line leaves the row as it is. That includes the two whole-invoice
refusals of an spml from `9c38e4c` that has read its pool's on-chain `deposited` below the
highest value it had seen: `the pool's on-chain deposited fell from … to …, which is how a
pool withdrawal shows, …` (read twice; the spml refuses every invoice until that latch is
cleared on its operator port, which a deployment without access to that port cannot do: the
Spml repo's `docs/spml-deploy.md` §5) and `the pool's on-chain deposited read … below the highest seen; nothing
is signed until the next reading confirms or drops that (retry next cycle)` (read once).
The broker logs `Payout: spml REFUSED invoice for node …` and invoices again next round.
When two or more nodes of the refused request got the same lines, the
broker first sends each of them whose row the refusal left unchanged again alone in the
same round (`payout_spml.go`, from `fe4e58ac`); against the latched refusal each
node is refused again; against the read-once one the re-send is the next reading, which
either latches the fall or drops it, and in the second case the node is invoiced normally. A refusal that says `unavailable` (the spml failing closed on its
chain RPC) is not re-sent alone.

Two things follow for operating these spml versions:

- **The spml must keep its state.** The payout ledger (`SPML_PAYOUT_STORE`) and the verdict
  store (`SPML_VERDICT_STORE`) both live under `/state`, and a move to another machine or a
  tapp reset has to carry both over. Without the verdict store, a hash pending in the
  broker's rows is one the spml has no record of: with amounts enforced it is un-accrued
  when invoiced from `44bc6de` on (up to 2,000 per node per settlement round), and before
  that holds its node on `no token data recorded` unless the broker un-accrues on those
  words (above). Without the ledger, any spml version
  refuses the later work of every node that already holds a voucher with
  `delta N is not the sum of fees M`, which the broker cannot act on.
- **From `84f39d7` on, rolling back to `c49196f` or older can hold a node.** A node whose
  only work so far had a zero share has a ledger entry with no voucher. The older spml
  refuses that node's next all-zero invoice with `cumulative 0 not above already-issued 0`,
  which the broker cannot act on; the node waits until an invoice of it carries a positive
  share, or the spml is rolled forward again.

`VOID` needs the broker first. An spml from `ee0d2a9` on answers `VOID` for a stream that
failed binding or whose node call failed; a broker older than `7d2983d9` does not know the
word and leaves the request parked `PENDING` (a stream that failed binding used to read
`REJECT` and settle as advisory, so for that case the old broker with the new spml is a
step back). Upgrade the broker to `7d2983d9` or later before the spml. `6cc3571` narrows
and extends this: `ee0d2a9` sends a stream's response head before it calls the node, so a
node failure at any point of a stream is a `VOID`; from `6cc3571` the head goes out with
the first token, a failure before it is a plain 5xx (§3) with nothing recorded, and a
stream that a verifier restart cut is resolved to `VOID` at the next start. The first
settlement round of a `7d2983d9` broker also voids every strict `PENDING` request the spml has
answered `UNKNOWN` for and that is already older than `spml.pendingMaxAgeSeconds`; set
the key to 0 first if those should be kept.

For the two lost-response changes above, a provider with a single node needs no broker
upgrade, in either
order: the broker acts on the spml's answers as before. A provider with more than one node
should run a broker at `1f1f8dd8` or later, and upgrade the broker before the spml. When
the spml's chain check refuses a request, every node in it that was not answered from the
ledger gets the same lines. If the lines name hashes the broker can reconcile (an unknown
hash from spml `44bc6de` on, an amount mismatch with any spml), an older broker reconciles
those nodes and does not ask again alone about a single node left with that refusal: that
node is paid a round later, and not at all while another node brings such a hash every
round.

Do not lower `spmlVerifierCutCapBps` while an spml older than `c49196f` is still answering:
it sends a replay to the cap check, and the broker then re-splits hashes whose voucher was
already signed.

The broker reads the spml's voucher list in pages (`limit`, `after`) and one payee's row
for the relay (`payee`). An spml that predates those parameters ignores them and answers
with the whole list, which the broker reads as a single page of at most 4 MiB.

The settlement check is sent in requests of at most 2000 hashes (from `edce8feb`), as
invoices already are, so a backlog of any size stays under the check's own 4 MiB answer cap. The
relay route `GET /v1/payout/voucher` remembers its answer per payee for 30 s (a "no voucher" answer too; 3 s for a
failed fetch) and callers for one payee share one fetch (from `418ce8e5`): the route is
public and each miss is a signed fetch at the spml.

---

## 7. Configuration & usage

The integration has no `enabled` flag: it runs when — and only when — the
service's `providerType` is `spml`, and is inert for every other provider type.
The keys under `spml:` (defaults shown, except the two a spml provider must
set):

```yaml
# config.yaml
service:
  providerType: "spml"   # the switch
  targetUrl: "http://verifier:8200/v1"
spml:
  # Verifier base URL for the pre-settlement verdict check
  # (POST {verifierUrl}/v1/settlement/check), which resolves the PENDING
  # verdicts of the verifier's non-blocking mode. Required.
  verifierUrl: "http://verifier:8200"
  # The verifier's secp256k1 signing address (20-byte hex); read it off the
  # verifier's /health ("verdict_address"). A verdict is only acted on if
  # ZG-Verdict-Sig recovers to it (see §3, Verdict authentication). Required.
  verifierAddress: "0x99ba…"
  # How long (ms) the verifier may hold the settlement check waiting for
  # in-flight audits before answering. 0 = answer immediately; pending
  # requests are then parked and retried next cycle.
  settlementCheckWaitMs: 0
  # strict mode: a missing/unverifiable verdict -> INVALID_SIG, voided at
  # settlement; a request still waiting for its audit (PENDING, or no
  # verdict recorded) never settles on an UNKNOWN. false = fail-open.
  strictVerdict: false
  # Whether a REJECT withholds settlement. false = advisory while the LDD
  # thresholds are uncalibrated: the request settles (the user is charged) and
  # only the node's payout is withheld. true = the request is voided.
  # INVALID_SIG and VOID are voided either way.
  rejectGatesSettlement: false
  # strict mode only: a request the verifier has no audit record of (UNKNOWN)
  # is parked, then voided once it is older than this. 0 = park it forever.
  pendingMaxAgeSeconds: 86400
  # 0x-hex sha256 of the verifier's TLS SubjectPublicKeyInfo. Required with an
  # https verifierUrl unless attestation.enabled supplies the pin.
  verifierKeyPin: ""
  payout:
    enabled: false       # accrue settled fees per node and invoice the verifier
    verifierCutBps: 0    # the spml's cut of each settled fee, 0..10000
  attestation:
    enabled: false       # re-attest the verifier from tappscan's record
    # with enabled: appId, registry, rpcUrl, tappscan.url, tappscan.pubkeyPin
    # and expected.image are required; requireTcb defaults to ["UpToDate"],
    # allowAdvisories to none, maxAgeSeconds to 3600, interval to 10m,
    # tappscan.maxAgeSeconds to 21600, onFail to "block-settlement".
    # interval as a bare number is seconds (from 418ce8e5; it was read as
    # nanoseconds and polled tappscan without pause).
```

From `418ce8e5` a poll that could not observe (tappscan, the registry or the verifier's TLS
port unreachable; also a `/health` whose verdict address could not be read
while every other check passed) keeps the last verification that passed, and its TLS pin, until
`maxAgeSeconds` after that verification; a poll that observed everything and found a
mismatch drops it at once. Malformed `verifierAddress`, `verifierKeyPin`,
`attestation.onFail`, `tappscan.pubkeyPin` and URLs are refused when the config is
validated instead of at boot.

Set `providerHttp.totalTimeout` at or above the spml's node deadline (`SPML_GPU_DEADLINE_S`,
3600 s). With the broker's default of 15 minutes a longer stream is cut and billed on an
estimate while the spml records the full token count; where the spml enforces amounts
(`SPML_PAYOUT_ENFORCE_AMOUNT=1`, as the deployed composes set) the invoice for that hash
is then refused as an amount mismatch and the node's fee is written off.

An unknown key under `spml:` (the removed `enabled`, a misspelling) is ignored
and reported at load, not acted on. Missing `verifierUrl` or `verifierAddress`,
a negative `pendingMaxAgeSeconds`, or an https `verifierUrl` with no pin refuse
the config.

Wiring: `cfg.Spml.*` → `Ctrl.spmlVerdictFilter` / `spmlVerifierAddress` /
`spmlStrictVerdict` / `spmlRejectGates` / `spmlPendingMaxAge`
([config.go](../../api/inference/config/config.go),
[spml_hooks.go](../../api/inference/internal/ctrl/spml_hooks.go),
[ctrl.go](../../api/inference/internal/ctrl/ctrl.go)). A malformed address
is refused when the config is validated, so the broker does not start rather
than silently downgrading to trusting unauthenticated verdicts.

Prerequisite: the broker's service `targetUrl` must point at the Spml verifier
(which emits `ZG-Verdict` and `ZG-Verdict-Sig`). Give the verifier its key with
`--verdict-key`: without it verdicts are unsigned and `/health` shows no
`verdict_address`.

### Behavior matrix

The effective verdict per request is the settlement-check result when
available, else the header-recorded one. "Voided" is per request: that row is
deleted unsettled (user not charged, node not paid) and the rest of the batch
settles.

| verdict | sig | `providerType` not `spml` | `spml`, `strictVerdict` off | `spml`, `strictVerdict` on |
|--------------|-----|-----------------|--------------------|-------------------|
| `PASS`       | valid   | settled | settled | settled |
| `UNVERIFIED` | valid   | settled | settled (fail-open) | settled (fail-open) |
| `PENDING`    | header: valid; check: unsigned | settled | parked, re-gated later | parked, re-gated later — never aged out |
| `UNKNOWN` (check only), row `PENDING` | — | settled | settled as `UNVERIFIED_LOST` (fail-open, not paid out) | parked; **voided** once older than `pendingMaxAgeSeconds` |
| `UNKNOWN` (check only), row has no verdict | — | settled | settled (fail-open) | recorded `PENDING` and parked; **voided** once older than `pendingMaxAgeSeconds` |
| `REJECT`, `rejectGatesSettlement` off | valid | settled | settled — user charged, **not paid out** to the node | settled — user charged, **not paid out** to the node |
| `REJECT`, `rejectGatesSettlement` on | valid | settled | **voided** | **voided** |
| `VOID`       | valid   | settled | **voided** | **voided** |
| header absent, or any header verdict (`PENDING` included) | bad/missing | settled | ignored → settled unless the check decides otherwise | `INVALID_SIG` → **voided**, unless the check supplies a signed final verdict |
| any final from the check | bad/missing | settled | ignored: the recorded verdict stands | `INVALID_SIG` → **voided** |

Fail-open is intentional outside strict mode: a missing verdict never blocks
revenue. Strict mode inverts that for unauthenticated responses so signature
stripping cannot launder a `REJECT`, and for audit records the verifier has
lost. Voiding is always per request. It used to take the whole batch, which
let a single node zero the provider's revenue at no cost to itself by cheating
once per cycle.

---

## 8. What is *not* changed

This section is about the verdict gate of §3–§5. The payout work on the same
branch (scope note at the top) does change the first two.

- **Smart contract** — untouched by the gate: voided requests are removed
  before signing. The payout work changes it (settlement into a per-provider
  pool, payout vouchers, `claim`).
- **GPU node** — untouched by the gate. It is upstream of the verdict, and the
  broker never calls it. The payout work changes it: the node signs its
  commitments with its payout key and fetches its voucher through the
  broker's relay (`GET /v1/payout/voucher`).
- **Verifier** — emits `ZG-Verdict` as before (now `PENDING`/`UNVERIFIED` in
  its default non-blocking mode, with the final verdicts served by
  `POST /v1/settlement/check`); to support verdict authentication (§3) it
  additionally signs each verdict (`ZG-Verdict-Sig`) with the key from
  `--verdict-key`. An older verifier without signing does not work under
  `providerType: spml`, which requires `spml.verifierAddress`: its verdicts
  are ignored, or in strict mode recorded as `INVALID_SIG`. `--sync-verify`
  restores the fully synchronous header-only flow.
- **Existing settlement paths** — inert unless `providerType` is `spml`.

---

## 9. Testing

### 9.1 Unit tests (no infrastructure)

```bash
cd api
go test ./inference/internal/ctrl/ -run 'Spml|Rejected|Verdict' -v
```

Covers ([settlement_spml_test.go](../../api/inference/internal/ctrl/settlement_spml_test.go)):

- `TestPartitionSpmlRequests` — `REJECT`, `INVALID_SIG` and `VOID` each in
  their own bucket, `PENDING` ⇒ pending, `PASS`/`UNVERIFIED`/empty ⇒
  settleable, order preserved.
- `TestGateSettlementWithSpmlDisabled` — disabled ⇒ passthrough, no DB/HTTP access.
- `TestGateSettlementWithSpmlAllPass` — enabled, no rejects ⇒ keep all, no DB access.
- `TestResolveSpmlVerdicts` — settlement-check merge rules: signed finals
  adopted, unsigned finals ignored (strict ⇒ `INVALID_SIG`), `PENDING`
  adopted unsigned, `UNKNOWN` downgrades a stuck `PENDING` to
  `UNVERIFIED_LOST` — settles fail-open but is not paid out, since the spml
  cannot validate a hash it has no record of (strict ⇒ stays parked),
  replayed signatures rejected, `VOID` adopted only when signed.
- `TestResolveSpmlVerdictsAgesOutUnknownInStrictMode` — the strict-mode
  age-out: younger than the age stays parked, older is voided, a `PENDING`
  answer never ages out, non-strict unchanged.
- `TestGateSettlementRejectIsAdvisoryByDefault` — a `REJECT` settles with
  `rejectGatesSettlement` off.

With a database (`-tags integration`,
[settlement_spml_gate_integration_test.go](../../api/inference/internal/ctrl/settlement_spml_gate_integration_test.go)):
`TestGateVoidsVoidAndInvalidSigButSettlesAdvisoryReject` and
`TestGateAgesOutPendingTheSpmlLostInStrictMode` run the gate against real rows
and a stand-in settlement check.
- `TestVerifySpmlVerdictSig` — signature payload/replay rules (shared with
  the header path).

### 9.2 Manual end-to-end (broker + verifier + GPU)

1. Start the Spml GPU node and verifier (Spml pipeline repo):
   ```bash
   # GPU node (vLLM commitment server)
   python pipeline/gpu_node/serve_gpu.py --model Qwen/Qwen3-0.6B --port 8100 --no-sign
   # Verifier (OpenAI front, emits ZG-Verdict); the key file must exist
   openssl rand -hex 32 > verdict.key
   python pipeline/verifier_node/serve_verifier.py \
       --model Qwen/Qwen3-0.6B --gpu-url http://GPU_HOST:8100 --port 8200 \
       --verdict-key verdict.key --no-require-signed-requests \
       --verdict-store '' --rejects-store ''
   ```
   `--no-sign` on the node is for this local run only: `--gpu-url` gives the
   verifier no signer address for the node, and a signed commitment it cannot
   pin ends every audit in `REJECT` (the deployed way is `--nodes` with each
   node's `payout_address`).
   `--verdict-key` is what signs the verdicts; its address goes in
   `spml.verifierAddress`. Without it every verdict arrives unsigned (ignored,
   or `INVALID_SIG` in strict mode). `--no-require-signed-requests` is for
   this local run only: by default the verifier checks the broker's
   `ZG-Body-Sig` against the provider's on-chain signer (`--payout-rpc`), and
   with no chain configured it answers 401 to every settlement check, so a
   `PENDING` row would never resolve. A deployment keeps the default.
   `--verdict-store ''` and `--rejects-store ''` keep verdicts in memory only.
   Their defaults are `/state/verdicts.jsonl` and `/state/rejects.json`; on a
   machine without a writable `/state` the verifier fails at start on the
   first and cannot persist a `REJECT`/`VOID` to the second. Name two local
   files instead to keep verdicts across a restart. The payout ledger
   (`--payout-store`) and the reputation store are in memory unless named.
2. Configure the broker with `service.providerType: spml`, the service
   `targetUrl: http://VERIFIER_HOST:8200/v1`, and `spml.verifierUrl` /
   `spml.verifierAddress` (§7). Start the broker.
3. Confirm verdict capture: send a normal chat request through the broker, then
   inspect the DB row:
   ```sql
   SELECT request_hash, fee, verdict FROM request ORDER BY created_at DESC LIMIT 5;
   ```
   You should see `verdict = 'PENDING'` until the next settlement check
   resolves it to `'PASS'` (or `'UNVERIFIED'` if the verifier sampled the
   request out). These settle normally.
4. Force a `REJECT` to prove exclusion. The verifier returns `REJECT` when the
   LDD tail exceeds threshold; to exercise the broker deterministically without a
   real cheating GPU, either:
   - point the broker at a stub upstream that returns a fixed
     `ZG-Verdict: REJECT` header alongside a valid OpenAI body, signed in
     `ZG-Verdict-Sig` with the key behind `spml.verifierAddress` (an unsigned
     one is ignored, or `INVALID_SIG` in strict mode), **or**
   - lower the verifier's `--tvp-token-threshold` and `--tail-fraction-threshold`
     (both must stay above 0) so benign traffic trips `REJECT`.
5. Send a request that yields `REJECT`, then trigger settlement (wait for the
   settlement interval; there is no endpoint that triggers it). Verify:
   - with `spml.rejectGatesSettlement` off (the default): the settlement log
     shows `Spml: 1 REJECT'd request(s) […] — ADVISORY ONLY, still settling`,
     the row settles with the rest of the batch, and with payout on its fee is
     not accrued to the node;
   - with it on: the log shows `Spml: CHEAT — voiding 1 REJECT'd request(s)
     […] (the remaining N in this batch still settle)`, that one row is
     deleted unsettled (not charged), and the other rows of the batch settle
     in the same cycle.

### 9.3 Quick header check

The verifier sets the header on every 200 response (a refusal, or a failure
before the first token, carries none); confirm with curl directly
against the verifier:

```bash
curl -si http://VERIFIER_HOST:8200/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"hi"}],"max_tokens":8}' | grep -i zg-verdict
# -> ZG-Verdict: PENDING   (async default; UNVERIFIED if sampled out,
#                           PASS/REJECT only with --sync-verify)
```

And the settlement check (this unsigned call is answered only by a verifier
started with `--no-require-signed-requests`, as in §9.2; a deployed one
answers 401):

```bash
curl -s http://VERIFIER_HOST:8200/v1/settlement/check \
  -H 'Content-Type: application/json' \
  -d '{"request_hashes":["<hash>"],"wait_ms":5000}' | jq
# -> {"results":{"<hash>":{"verdict":"PASS","node_id":"node_0","sig":"…"}},
#     "summary":{…},"cheat_detected":false,"settle":true}
```

---

## 10. Limitations & future work

- **Economics: only the detected request is withheld.** A detected `REJECT`
  costs what was earned on that one request: the node's payout while
  `spml.rejectGatesSettlement` is off (the default — the user is still
  charged, and the fee stays in the pool), the whole charge once it is on.
  With sampling at rate *r*, a node cheating on fraction *f* of its traffic
  therefore forfeits only ≈ *r·f* of its revenue, so withholding alone does
  not deter; it removes the upside of the requests that were caught, and the
  audit record is the evidence. What is still missing on-chain: penalties
  beyond the withheld request (stake slashing, eviction, retroactive
  clawback).
- **Voiding punishes the request, not the batch.** An earlier version voided
  the whole settlement batch on any `REJECT`: sustained cheating then
  forfeited ≈ all revenue, but honest users' and honest nodes' requests went
  uncharged with it, and one node could zero the provider's revenue by
  cheating once per cycle. The decision rule lives in
  `gateSettlementWithSpml`.
- **A `REJECT` is advisory until the thresholds are calibrated.** With
  `spml.rejectGatesSettlement` off, a user is charged for a request the audit
  rejected. That is deliberate while a `REJECT` can be a false positive; turn
  the key on once the calibration ceremony has been run.
- **Verdict store is bounded.** What the settlement check can answer depends
  on the spml version. Up to `c49196f` it reads only the newest 20k verdicts
  held in memory (plus every `REJECT`), so a hash that fell off answers
  `UNKNOWN`. From `ee0d2a9` it also reads the durable verdict log (the newest
  1M) and keeps `VOID` like `REJECT`, so `UNKNOWN` means the verifier has no
  record: `/state` was lost, or the verifier died while a non-streamed request
  or a stream before its first token was in flight (nothing is written for
  those until they finish). From `6cc3571` a stream that was past its first
  token when the verifier died answers `VOID` after the restart, not
  `UNKNOWN`. In strict mode
  an `UNKNOWN` request stays parked and is voided once older than
  `spml.pendingMaxAgeSeconds` (§5). Otherwise the broker records it
  as `UNVERIFIED_LOST`: the request settles fail-open (non-strict) but its
  fee stays in the pool rather than accruing to the node, because the spml's
  invoice validator refuses a hash it has no ledger entry for and would wedge
  that node's payouts for good. A hash the spml reports as "not in my
  ledger" at invoice time is likewise un-accrued (hash and fee dropped from
  the node's pending set) instead of being re-sent forever.
- **Payout accrual is transactional with the delete.** A settled row's fee is
  folded into its node's cumulative in the same DB transaction that deletes
  the row, on both delete paths (the broker's round and the event process's
  on-chain reconciliation). A broker that dies between the receipt and the
  accrual, or a failed write, therefore cannot lose a node's earnings: the
  rows stay until they are accrued.
- **Sampling.** With verifier sampling enabled, most requests return
  `UNVERIFIED` and settle under fail-open. This matches the paper's randomized
  auditing: detection probability depends on the cheating fraction, not on
  verifying every request. See §4 for the timing, strategies, and the N-vs-α
  argument.
- **Audits waiting at a verifier restart are not re-run.** The verifier
  answers first and audits afterwards; the broker parks a `PENDING` row and
  reads the final verdict from `/v1/settlement/check` (§5). Verdicts are kept
  on disk, but the commitment of an audit still waiting in the queue is held
  in memory only. A verifier restart therefore turns each such `PENDING` into
  `UNVERIFIED`, which settles without having been audited.
- **Node attribution & penalties.** Attributing a `REJECT` to a specific GPU
  node for routing de-weighting or stake slashing is a verifier-side
  concern. The broker's part is recording the node on each row and withholding
  that node's payout for a non-payable verdict (§5, §6).
