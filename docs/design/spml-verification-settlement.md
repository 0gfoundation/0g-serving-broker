# Spml (Immaculate/LDD) Verification — Settlement Integration

This document describes how the broker integrates the **Spml verifiable-inference
verdict** into settlement, so that inferences which fail verification are not
billed to the user. It covers the trust model, the request-time and
settlement-time flows, the data model, configuration, behavior, and how to test
it.

> **Scope — read this first.** This document covers the **Tier-1** integration
> only (landed 2026-08): the broker reads a per-request verdict the verifier
> emits and excludes `REJECT`'d requests from the TEE-signed settlement batch.
> *That step* needed no smart-contract change and no GPU-node change — the
> broker only consumes the `ZG-Verdict` response header the Spml pipeline
> already produces.
>
> **It is no longer the whole picture.** Since 2026-08-24 this same branch also
> carries the **SPML payout** work: pool-funded settlement, EIP-712 payout
> vouchers, the voucher relay, attested TLS with public-key pinning, the
> attestation gate, and signed invoice / settlement-check requests. That work
> *does* change the contract (`api/libs/0g-serving-contract` tracks the
> `spml-spml-payout` branch) and *does* change the GPU node. None of it is
> described below.
>
> - **Specification**: the Spml repo's `docs/spml-design.md` — §4 the money
>   path, §5 the three communication layers, §7 attestation gating.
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
the reference model. A request is judged `PASS` or `REJECT` by a tail-probability
test; sampled-out requests are `UNVERIFIED`.

The verifier node speaks the OpenAI chat-completions API and returns, per
request, a `ZG-Verdict` response header (`PASS` / `REJECT` / `UNVERIFIED`). The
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
  commitment. It is *upstream of the verdict* and never talks to the broker.
- **Verifier (CPU-B, in TDX)** — the trust root and auditor. Recomputes the
  sampled subset in FP32, decides `PASS`/`REJECT`, and sets `ZG-Verdict`.
- **Broker** — points its `targetUrl` at the verifier, records the verdict per
  request, and filters `REJECT`'d requests out of settlement.
- **Contract** — unchanged. It verifies the broker's TEE signature over
  `(RequestsHash, TotalFee, …)`; because `REJECT`'d requests are removed *before*
  signing, the fee and hash naturally cover only the verified subset.

### Known assumption: the provider audits itself (today)

In the current deployment **one operator runs all three services**: the
untrusted GPU node, the verifier that audits it, and the broker that settles.
The auditor and the audited party share an operator, so the integrity of the
whole scheme rests on the verifier actually running the published code inside
TDX — that attestation is the *only* thing separating "independent audit" from
"the provider grading its own homework". Two consequences:

- The verdict-authentication mechanism (§3) pins the verifier's signing key,
  which proves the verdict came from *that key holder* — it does not yet prove
  the key holder is an attested TDX verifier. Binding the verdict key to the
  verifier's TDX attestation (e.g. via the existing `TargetTeeAddress` /
  attestation path) is the natural next step; until then, the pubkey pin is an
  operator-managed trust anchor.
- The target end-state is a **neutral verifier tier**: verifiers operated
  independently of providers (shared/rotating, or network-operated), so the
  audit is adversarial by construction rather than by attestation alone.

Until either lands, read every guarantee in this document with that assumption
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
    B->>B: verify Ed25519 sig over "spml-verdict-v1|verdict|hash"
    B->>DB: recordSpmlVerdict → UpdateRequestVerdict(hash, verdict)
    B->>DB: bill: UpdateRequestWithAccurateTokens(hash, fees…)
    B-->>U: sanitized response
```

`recordSpmlVerdict` is a no-op when the integration is disabled, for whitelisted
(unbilled) traffic, or when no `ZG-Verdict` header is present (**fail-open**).

**Non-blocking verdicts.** The verifier answers immediately: a sampled request
carries `ZG-Verdict: PENDING` (its LDD recompute is queued in a background
worker), an unsampled one `UNVERIFIED`. The final `PASS`/`REJECT` is fetched by
the settlement gate from the verifier's `POST /v1/settlement/check` (§5), so
clients never wait on the FP32 recompute. The verifier's legacy blocking mode
(`--sync-verify`) still puts the final verdict in the response header, and
`force_verify` traffic (dashboard samples, dataset-test overrides) always
verifies inline.

### Verdict authentication

The verdict decides settlement, so it must not remain an unauthenticated
plaintext header — otherwise whatever sits at `targetUrl` (a misconfigured
upstream, an interposed proxy, a non-TDX process posing as the verifier)
controls who gets paid. When `spml.verifierPubkey` is configured, the broker
only acts on a verdict whose `ZG-Verdict-Sig` (Ed25519, base64) verifies over

```
"spml-verdict-v1" + "|" + verdict + "|" + RequestHash
```

The broker sends `RequestHash` upstream as `ZG-Request-Hash` and the verifier
folds it into the signed payload, making every signature **single-use**: a
`PASS` captured from one response cannot be replayed onto another request, and
a `REJECT` cannot be rewritten to `PASS` without breaking the signature. The
domain prefix separates verdict signatures from the GPU node's commitment
signatures (`spml-commitment-v1`).

Two failure modes, chosen by `spml.strictVerdict`:

- **strict off (default)**: an unauthenticated verdict is *ignored* (logged;
  the request settles under fail-open). Protects revenue, but a
  header-stripping attacker can still launder a REJECT — acceptable only under
  Tier-1's detection-not-deterrence posture (§10).
- **strict on**: a missing/unverifiable verdict is recorded as `INVALID_SIG`
  and the request is **excluded from settlement** like a REJECT. Stripping the
  header now costs the request's revenue instead of laundering it.

Relevant code: [`recordSpmlVerdict` / `verifySpmlVerdictSig`](../../api/inference/internal/ctrl/chatbot.go),
[`UpdateRequestVerdict`](../../api/inference/internal/db/request.go); verifier-side
signer: `_sign_verdict` in `pipeline/verifier_node/serve_verifier.py` (0g-assay
repo; key via `--verdict-key` / `$SPML_VERDICT_KEY`, pubkey surfaced on the
verifier's `/health` as `verdict_pubkey`).

---

## 4. When is a request verified? (randomized sampling)

Verification is decided **per request, inline and synchronously, inside the
verifier** — not by the broker, and (in the current implementation) not deferred
to settlement. The broker never samples; it only reads whatever `ZG-Verdict`
comes back.

For every request the verifier always **generates** (it needs the text and the
commitment). It then samples whether to pay for the expensive part — the **FP32
LDD recompute**:

```mermaid
flowchart TD
    A[request arrives at verifier] --> B[build prompt]
    B --> C[GPU /generate: text + top-K commitment]
    C --> D{_should_verify?}
    D -- "sampled in (prob = rate)" --> E[decode commitment]
    E --> F[ldd.verify: FP32 recompute under verify_lock]
    F --> G{tail test}
    G -- pass --> H[verdict = PASS]
    G -- fail --> I[verdict = REJECT]
    D -- "sampled out" --> J[skip recompute - fast path]
    J --> K[verdict = UNVERIFIED]
    H --> L[respond with ZG-Verdict header]
    I --> L
    K --> L
```

- **Sampled in** → slow path: FP32 recompute. Because the reference fork uses a
  process-global verification log, these run serialized behind a lock.
- **Sampled out** → fast path: the commitment is not even decoded; the response
  returns as soon as the GPU finishes. **This latency gap is the point of
  sampling.**
- The verdict is available in the response header immediately, which is what
  makes the broker's inline capture (§3) possible.

### Sampling strategies

Controlled by two verifier settings, `SPML_VERIFY_SAMPLE_RATE` (0..1) and
`SPML_SAMPLE_STRATEGY`:

| `rate`        | behavior                                              |
|---------------|------------------------------------------------------|
| `>= 1.0`      | verify every request (default in the demo config)    |
| `<= 0.0`      | verify nothing                                        |
| `0 < rate < 1`| sample per `SPML_SAMPLE_STRATEGY` below              |

| Strategy        | Rule                                              | Use |
|-----------------|---------------------------------------------------|-----|
| `random` (default) | independent coin flip `rand() < rate` per request | **Production.** Unpredictable to the provider — the paper *requires* audit selection be indistinguishable, else a provider could cheat only on requests it knows are unaudited. |
| `deterministic` | accumulator: `acc += rate`, fire when `acc >= 1.0` (exact 1-in-N stride) | **Load-test only.** Predictable, so unsafe in production; exists to make the sampled fraction easy to verify. (Note: float accumulation makes `0.1` fire slightly late — see the verifier docstring.) |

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
| Extra needs | none | in-memory verdict store keyed by `ZG-Request-Hash` + the settlement check (§5) |

The sampling math is identical either way; the only difference is **when** the
recompute cost is paid and where the final verdict is read. The async mode is
what makes verification invisible to client latency; the settlement gate (§5)
is what makes it still bite at billing time.

---

## 5. Settlement-time flow (verdict enforcement)

Settlement is already batch-based. The addition is a **gate** immediately after
the unprocessed requests are listed and before they are grouped into a
TEE-signed batch: the broker asks the verifier once for the batch's final
verdicts (resolving the `PENDING` ones from the async audit path), then
decides whether the batch settles at all.

```mermaid
flowchart TD
    A[SettleFeesWithTEE] --> B[db.ListRequest: unprocessed, not settling]
    B --> C{spml.enabled?}
    C -- no --> E[group by user]
    C -- yes --> D[gateSettlementWithSpml]
    D --> D0[POST verifier /v1/settlement/check with batch hashes]
    D0 --> D1[authenticate + merge verdicts, persist changes]
    D1 --> X{any REJECT / INVALID_SIG?}
    X -- yes --> V[VOID the whole batch: delete all rows, charge nothing]
    X -- no --> P[park PENDING via skip_until, 5 min]
    P --> E
    E --> F[createUserSettlement: RequestsHash + TotalFee + TEE EIP-712 signature]
    F --> G[PreviewSettlementResults]
    G --> H[contract.SettleFeesWithTEE batch]
    H --> I[processOutcomes: delete settled rows]
```

Decision rule (per settlement batch):

- **cheating detected** (any `REJECT`, or strict-mode `INVALID_SIG`) → the
  **entire batch is voided**: every request in it is deleted unsettled and
  nothing is charged this cycle. The verifier retains the per-request /
  per-node audit records; the broker logs the flagged hashes as evidence.
- **audits still pending** → those requests are parked with a short
  `skip_until` (`SpmlPendingRetryDelay`, 5 min) and re-gated on a later
  cycle; the rest of the batch settles normally.
- **otherwise** (`PASS` / `UNVERIFIED` / no verdict) → settle normally
  (fail-open).

The settlement-check results are authenticated exactly like the header path:
each final verdict carries an Ed25519 signature over
`"spml-verdict-v1|verdict|hash"` and is only acted on if it verifies against
`spml.verifierPubkey`. `PENDING`/`UNKNOWN` are transient, arrive unsigned,
and can only defer — never decide — payment. If the verifier is unreachable
the gate falls back to the header-recorded verdicts.

Relevant code:
[`gateSettlementWithSpml` / `resolveSpmlVerdicts` / `partitionSpmlRequests`](../../api/inference/internal/ctrl/settlement_spml.go);
verifier-side: `settlement_check` in `pipeline/verifier_node/serve_verifier.py`
(0g-assay repo).

---

## 6. Data model

A single nullable column is added to `request`:

| Column   | Type           | Meaning                                              |
|----------|----------------|------------------------------------------------------|
| `verdict`| `varchar(16)`  | `PASS` / `REJECT` / `UNVERIFIED` / `PENDING` (async audit in flight) / `INVALID_SIG` (strict mode), or `''` if unrecorded |

Migration: `add-verdict-to-request`
([migrate.go](../../api/inference/internal/db/migrate.go)). The column defaults to
`''`, so existing rows and the disabled path are unaffected.

### Upgrading with pending payout rows

`spml_payout.pending_covered` holds, per node, the settled requests the spml has not
acknowledged yet. Its entry format grew over time, and an upgrade keeps whatever is
pending, so a newer broker can meet all three:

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
node stays pending and its payee is not listed until the spml is upgraded.

A hash whose node share is zero (a zero gross fee, or a 100% cut) leaves the node's cumulative
where it is. From 0g-spml `84f39d7` on the spml checks such a hash like any other (verdict,
amount, the declared cut rate against the on-chain cap) and then records it as covered
without signing a voucher; the broker clears it on that `ok`. `c49196f` skipped those checks
when the node already held a voucher at that cumulative: it answered with that voucher, as
if the hash were a replay. So run a 100% cut only against `84f39d7` or later (at a lower
rate a positive fee always has a positive node share and `c49196f` checks it). Hashes
`c49196f` answered that way were never recorded and are not re-checked after the upgrade.

With amounts enforced (`SPML_PAYOUT_ENFORCE_AMOUNT=1`), an spml older than `44bc6de` refuses a
hash it has no record of as `no token data recorded`, which the broker cannot act on, so the
node's later hashes wait behind it. From `44bc6de` on the refusal reads `not in my ledger`, as
it always did without enforcement, and the broker un-accrues the hash: its node share and
cut come off the rows and the fee stays in the pool. The rest of that node's invoice is
sent again in the next round, not the same one. (A hash whose record exists but lacks
token counts is still refused as `no token data recorded` and stays for an operator.)

Two things follow for operating these spml versions:

- **The spml must keep its state.** The payout ledger (`SPML_PAYOUT_STORE`) and the verdict
  store (`SPML_VERDICT_STORE`) both live under `/state`, and a move to another machine or a
  tapp reset has to carry both over. Without the verdict store the spml has no record of
  any hash it verified before the move and has not yet covered: the ones pending in the
  broker's rows, and the ones served but not yet settled, which are in no row yet. From
  `44bc6de` on each such hash is un-accrued when it is invoiced (up to 2,000 per node per
  settlement round); an older spml holds its node on `no token data recorded` instead.
  Node rows that all read `invoiced` do not show that no such hash is left. Without the
  ledger, any spml version refuses the later work of every node that already holds a
  voucher with `delta N is not the sum of fees M`, which the broker cannot act on.
- **From `84f39d7` on, rolling back to `c49196f` or older can hold a node.** A node whose
  only work so far had a zero share has a ledger entry with no voucher. The older spml
  refuses that node's next all-zero invoice with `cumulative 0 not above already-issued 0`,
  which the broker cannot act on; the node waits until an invoice of it carries a positive
  share, or the spml is rolled forward again.

A provider with a single node needs no broker upgrade for either spml change, in either
order: the broker acts on the spml's answers as before. A provider with more than one node
should run a broker at `1f1f8dd8` or later, and upgrade the broker before the spml. When
the spml's chain check refuses a request, every node in it that was not answered from the
ledger gets the same lines. If the lines name hashes the broker can reconcile (an unknown
hash from spml `44bc6de` on, an amount mismatch with any spml), an older broker reconciles
those nodes and does not ask again alone about a single node left with that refusal: that
node is paid a round later, and not at all while another node brings such a hash every
round. With the older spml an unknown hash holds only its own node, which is why the spml
goes second.

Do not lower `spmlVerifierCutCapBps` while an spml older than `c49196f` is still answering:
it sends a replay to the cap check, and the broker then re-splits hashes whose voucher was
already signed.

The broker reads the spml's voucher list in pages (`limit`, `after`) and one payee's row
for the relay (`payee`). An spml that predates those parameters ignores them and answers
with the whole list, which the broker reads as a single page of at most 4 MiB.

---

## 7. Configuration & usage

The feature is **off by default**. Enable it in the inference broker config:

```yaml
# config.yaml
spml:
  enabled: true          # record ZG-Verdict and gate settlement on the verdicts
  # Verifier base URL for the pre-settlement verdict check
  # (POST {verifierUrl}/v1/settlement/check). Required to resolve PENDING
  # verdicts from the verifier's non-blocking mode; empty = decide on
  # header-recorded verdicts only (legacy synchronous verifier).
  verifierUrl: "http://verifier:8200"
  # How long (ms) the verifier may hold the settlement check waiting for
  # in-flight audits before answering. 0 = answer immediately; pending
  # requests are then parked and retried next cycle.
  settlementCheckWaitMs: 10000
  # Ed25519 pubkey (64 hex chars) the verifier signs verdicts with; read it off
  # the verifier's /health ("verdict_pubkey"). When set, a verdict is only
  # acted on if ZG-Verdict-Sig verifies (see §3, Verdict authentication).
  verifierPubkey: "c3e3…"
  # strict mode: missing/unverifiable verdict -> INVALID_SIG, excluded from
  # settlement (requires verifierPubkey). Default false (fail-open).
  strictVerdict: false
```

Wiring: `cfg.Spml.*` → `Ctrl.spmlVerdictFilter` / `spmlVerifierPubkey` /
`spmlStrictVerdict` ([config.go](../../api/inference/config/config.go),
[ctrl.go](../../api/inference/internal/ctrl/ctrl.go)). A malformed pubkey — or
`strictVerdict` without a pubkey — panics at boot rather than silently
downgrading to trusting unauthenticated verdicts.

Prerequisite: the broker's service `targetUrl` must point at the Spml verifier
(which emits `ZG-Verdict` and, when signing is available, `ZG-Verdict-Sig`).
Pin the verifier's key with `--verdict-key` on the verifier so the pubkey
survives restarts.

### Behavior matrix

The effective verdict per request is the settlement-check result when
available, else the header-recorded one:

| verdict | sig | `enabled=false` | `enabled=true`, no pubkey | + `verifierPubkey` | + `strictVerdict` |
|--------------|-----|-----------------|---------------------------|--------------------|-------------------|
| `PASS`       | valid   | settled | settled | settled | settled |
| `UNVERIFIED` | valid   | settled | settled (fail-open) | settled (fail-open) | settled (fail-open) |
| `PENDING`    | —       | settled | parked, re-gated later | parked, re-gated later | parked, re-gated later |
| `UNKNOWN` (check only) | — | settled | settled as `UNVERIFIED_LOST` (fail-open, not paid out) | settled as `UNVERIFIED_LOST` (fail-open, not paid out) | stays parked |
| *(absent)*   | —       | settled | settled (fail-open) | settled (fail-open) | **batch voided** (`INVALID_SIG`) |
| `REJECT`     | valid   | settled | **batch voided** | **batch voided** | **batch voided** |
| any final    | bad/missing | settled | *(trusted as-is)* | ignored → settled | **batch voided** (`INVALID_SIG`) |

Fail-open is intentional in the default modes: a missing or non-`REJECT`
verdict never blocks revenue. Strict mode inverts that for unauthenticated
responses so signature stripping cannot launder a `REJECT`. "Batch voided"
means the *entire* settlement batch is discarded unsettled — cheating anywhere
in the cycle costs the provider the whole cycle's revenue, which is the
economic teeth behind sampling only a fraction of requests.

---

## 8. What is *not* changed

- **Smart contract** — untouched. `REJECT` exclusion happens before signing.
- **GPU node** — untouched. It is upstream of the verdict; the broker never
  contacts it.
- **Verifier** — emits `ZG-Verdict` as before (now `PENDING`/`UNVERIFIED` in
  its default non-blocking mode, with the final verdicts served by
  `POST /v1/settlement/check`); to support verdict authentication (§3) it
  additionally signs each verdict (`ZG-Verdict-Sig`) with the key from
  `--verdict-key`. An older verifier without signing still works in the
  no-pubkey / non-strict configurations, and `--sync-verify` restores the
  fully synchronous header-only flow.
- **Existing settlement paths** — inert when `spml.enabled=false`.

---

## 9. Testing

### 9.1 Unit tests (no infrastructure)

```bash
cd api
go test ./inference/internal/ctrl/ -run 'Spml|Rejected|Verdict' -v
```

Covers ([settlement_spml_test.go](../../api/inference/internal/ctrl/settlement_spml_test.go)):

- `TestPartitionSpmlRequests` — `REJECT`/`INVALID_SIG` ⇒ cheat, `PENDING` ⇒
  pending, `PASS`/`UNVERIFIED`/empty ⇒ settleable, order preserved.
- `TestGateSettlementWithSpmlDisabled` — disabled ⇒ passthrough, no DB/HTTP access.
- `TestGateSettlementWithSpmlAllPass` — enabled, no rejects ⇒ keep all, no DB access.
- `TestResolveSpmlVerdicts` — settlement-check merge rules: signed finals
  adopted, unsigned finals ignored (strict ⇒ `INVALID_SIG`), `PENDING`
  adopted unsigned, `UNKNOWN` downgrades a stuck `PENDING` to
  `UNVERIFIED_LOST` — settles fail-open but is not paid out, since the spml
  cannot validate a hash it has no record of (strict ⇒ stays parked),
  replayed signatures rejected.
- `TestVerifySpmlVerdictSig` — signature payload/replay rules (shared with
  the header path).

### 9.2 Manual end-to-end (broker + verifier + GPU)

1. Start the Spml GPU node and verifier (Spml pipeline repo):
   ```bash
   # GPU node (vLLM commitment server)
   python pipeline/gpu_node/serve_gpu.py --model Qwen/Qwen3-0.6B --port 8100
   # Verifier (OpenAI front, emits ZG-Verdict)
   python pipeline/verifier_node/serve_verifier.py \
       --model Qwen/Qwen3-0.6B --gpu-url http://GPU_HOST:8100 --port 8200
   ```
2. Configure the broker with `spml.enabled: true` and the service
   `targetUrl: http://VERIFIER_HOST:8200/v1`. Start the broker.
3. Confirm verdict capture: send a normal chat request through the broker, then
   inspect the DB row:
   ```sql
   SELECT request_hash, fee, verdict FROM request ORDER BY created_at DESC LIMIT 5;
   ```
   You should see `verdict = 'PASS'` (or `'UNVERIFIED'` if the verifier is
   sampling). These settle normally.
4. Force a `REJECT` to prove exclusion. The verifier returns `REJECT` when the
   LDD tail exceeds threshold; to exercise the broker deterministically without a
   real cheating GPU, either:
   - point the broker at a stub upstream that returns a fixed
     `ZG-Verdict: REJECT` header alongside a valid OpenAI body, **or**
   - lower the verifier's `--tail-fraction-threshold` so benign traffic trips
     `REJECT`.
5. Send a request that yields `REJECT`, then trigger settlement (wait for the
   settlement interval or hit the settle endpoint). Verify:
   - the settlement log shows `Spml: CHEAT DETECTED … voiding the entire
     settlement batch`;
   - **no** settlement tx is executed for the cycle and **all** of the batch's
     rows are deleted unsettled (nothing charged);
   - on a later cycle with only `PASS`/`UNVERIFIED` rows, settlement executes
     and deletes them as usual.

### 9.3 Quick header check

The verifier sets the header on every response; confirm with curl directly
against the verifier:

```bash
curl -si http://VERIFIER_HOST:8200/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"hi"}],"max_tokens":8}' | grep -i zg-verdict
# -> ZG-Verdict: PENDING   (async default; UNVERIFIED if sampled out,
#                           PASS/REJECT only with --sync-verify)
```

And the settlement check:

```bash
curl -s http://VERIFIER_HOST:8200/v1/settlement/check \
  -H 'Content-Type: application/json' \
  -d '{"request_hashes":["<hash>"],"wait_ms":5000}' | jq
# -> {"results":{"<hash>":{"verdict":"PASS","node_id":"node_0","sig":"…"}},
#     "summary":{…},"cheat_detected":false,"settle":true}
```

---

## 10. Limitations & future work

- **Economics: batch voiding is the deterrent.** With sampling at rate *r*,
  a single detected `REJECT` voids the **whole settlement batch** — the
  provider loses the entire cycle's revenue, honest requests included. A
  provider cheating on fraction *f* of its traffic is caught in a batch of
  *n* requests with probability ≈ 1 − (1 − r·f)ⁿ, which approaches 1 fast for
  realistic batch sizes, so sustained cheating forfeits ≈ all revenue rather
  than ≈ (1 − r) of it. What is still missing on-chain: penalties beyond the
  withheld batch (stake slashing, eviction, retroactive clawback) — voiding
  only removes the upside, it doesn't cost the cheater anything they had.
- **Voiding punishes the batch, not the request.** Honest users' requests in
  a voided batch are also uncharged (they got their answers free); the
  provider eats that loss. If per-user rather than per-batch granularity is
  ever wanted, change the decision rule in `gateSettlementWithSpml`.
- **Verdict store is bounded.** The verifier keeps the newest 20k verdicts
  (durable across its restarts; only REJECTs are kept forever). A hash that
  fell off answers `UNKNOWN` at the settlement check; the broker records it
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
- **Tier-2 (deferred batch audit) — now largely built.** The broker forwards
  `RequestHash` upstream and calls the batch `/v1/settlement/check` at
  settlement time; the verifier audits asynchronously after responding. What
  remains of the original Tier-2 idea is persisting commitments so audits can
  be re-run (or deferred entirely) instead of the audit racing the settlement
  cycle in memory.
- **Node attribution & penalties.** Attributing a `REJECT` to a specific GPU
  node (for routing de-weighting or stake slashing) is a verifier-side concern
  and does not change the broker settlement path described here.
