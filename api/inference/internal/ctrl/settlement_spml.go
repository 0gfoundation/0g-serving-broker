package ctrl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// spmlVerdictResult is one request's entry in the verifier's settlement-check
// response (POST {spml.verifierUrl}/v1/settlement/check).
type spmlVerdictResult struct {
	Verdict string `json:"verdict"`
	NodeID  string `json:"node_id"`
	// Sig is the verifier's secp256k1 EIP-191 signature over
	// "spml-verdict-v1|<verdict>|<requestHash>" (0x hex). Here only final
	// verdicts (PASS/REJECT/UNVERIFIED/VOID) are signed; PENDING/UNKNOWN are
	// transient and arrive unsigned. (The ZG-Verdict response header is
	// different: there PENDING is signed too, see recordSpmlVerdict.)
	Sig string `json:"sig"`
}

// spmlCheckResponse is the verifier's settlement-check payload. Summary and
// the advisory settle/cheat flags are informational — the broker re-derives
// the decision from the (authenticated) per-request verdicts.
type spmlCheckResponse struct {
	Results       map[string]spmlVerdictResult `json:"results"`
	CheatDetected bool                         `json:"cheat_detected"`
	Settle        bool                         `json:"settle"`
}

// gateSettlementWithSpml is the pre-settlement Spml gate. The verifier
// answers requests non-blockingly (ZG-Verdict: PENDING) and audits in the
// background, so right before settling the broker asks it once for the
// batch's final verdicts and then decides:
//
//   - VOID (the spml says the request did not happen) and strict-mode
//     INVALID_SIG → exactly those requests are voided: deleted unsettled, the
//     user not charged, the node not paid. The rest of the batch settles;
//   - REJECT → with spml.rejectGatesSettlement on, voided the same way. Off
//     (the default, while the LDD thresholds are uncalibrated) it is
//     advisory: the request settles — the user IS charged — and only the
//     node's payout is withheld (db.PayableFee);
//   - PENDING audits → those requests are parked (skip_until) and re-gated
//     on a later cycle, the rest of the batch settles. In strict mode a
//     request the spml has no record of (UNKNOWN) is parked the same way,
//     and voided once it is older than spml.pendingMaxAgeSeconds;
//   - otherwise (PASS / UNVERIFIED / UNVERIFIED_LOST / no verdict) → settle
//     normally.
//
// Verdicts fetched from the verifier are authenticated with
// spml.verifierAddress when configured, exactly like the response-header
// path. If the verifier is unreachable the gate falls back to the verdicts
// recorded from response headers. A request without one settles (fail-open)
// outside strict mode; in strict mode it is parked for the round like a
// PENDING one, since strict mode settles nothing unaudited. The same goes for
// a request a successful answer omits, or gives an empty or unrecognized
// verdict.
//
// With payout on, a request that would settle and be paid out but has no
// node attribution (the ZG-Node write failed and no settlement check has
// filled it in) is parked the same way, in either mode: settling it deletes
// the row, and its fee would stay in the pool with nobody to invoice for it.
// The next successful check backfills the node. Past spml.pendingMaxAgeSeconds
// it settles unattributed (see holdUnattributed).
// No-op when the Spml integration is disabled.
func (c *Ctrl) gateSettlementWithSpml(ctx context.Context, reqs []model.Request) []model.Request {
	if !c.spmlVerdictFilter || len(reqs) == 0 {
		return reqs
	}
	var expiredHashes []string
	var cutoff time.Time // zero: the age-out is off
	if c.spmlPendingMaxAge > 0 {
		cutoff = time.Now().Add(-c.spmlPendingMaxAge)
	}

	if c.spmlVerifierURL != "" {
		results, err := c.fetchSpmlVerdicts(ctx, requestHashes(reqs))
		if err != nil {
			c.logger.Warnf("Spml: settlement check against %s failed (falling back to recorded verdicts): %v",
				c.spmlVerifierURL, err)
		} else {
			reqs = backfillNodes(reqs, results, c.db.UpdateRequestNode, c.logger.Warnf)
			var changed map[string]string
			changed, expiredHashes = resolveSpmlVerdicts(reqs, results, c.spmlVerifierAddress, c.spmlStrictVerdict, cutoff)
			for hash, verdict := range changed {
				if err := c.db.UpdateRequestVerdict(hash, verdict); err != nil {
					c.logger.Warnf("Spml: failed to record verdict %q for request %s: %v", verdict, hash, err)
				}
			}
			isExpired := make(map[string]bool, len(expiredHashes))
			for _, hash := range expiredHashes {
				isExpired[hash] = true
			}
			if c.spmlStrictVerdict {
				// An aged-out request leaves the round here: it is neither
				// settled nor parked again, only deleted below. The others the
				// spml has no record of are parked like a running audit, but
				// are not one: say so, since only the age-out ends it.
				kept := make([]model.Request, 0, len(reqs))
				var unknown []string
				for _, req := range reqs {
					if isExpired[req.RequestHash] {
						continue
					}
					kept = append(kept, req)
					if req.Verdict == constant.SpmlVerdictPending && results[req.RequestHash].Verdict == constant.SpmlVerdictUnknown {
						unknown = append(unknown, req.RequestHash)
					}
				}
				reqs = kept
				if len(unknown) > 0 {
					c.logger.Warnf("Spml: %d PENDING request(s) %v have no audit record at the spml (it answers UNKNOWN); strict mode keeps them parked, and voids each once it is older than spml.pendingMaxAgeSeconds (%v; 0 = never)",
						len(unknown), unknown, c.spmlPendingMaxAge)
				}
			}
		}
	}

	if c.spmlStrictVerdict {
		// Strict mode settles nothing unaudited, whatever left the row without
		// a verdict: the check failed, or answered and omitted the hash, or
		// gave it an empty or unrecognized verdict. Parked for this round only:
		// nothing is written, the next check decides.
		var unaudited []string
		for i := range reqs {
			if v := reqs[i].Verdict; v != constant.SpmlVerdictPending && !isFinalSpmlVerdict(v) {
				reqs[i].Verdict = constant.SpmlVerdictPending
				unaudited = append(unaudited, reqs[i].RequestHash)
			}
		}
		if len(unaudited) > 0 {
			c.logger.Warnf("Spml: %d request(s) %v have no verdict recorded and the settlement check gave none; strict mode parks them until it does",
				len(unaudited), unaudited)
		}
	}

	settleable, rejected, pendingHashes, invalidSigHashes, voidHashes := partitionSpmlRequests(reqs)
	rejectHashes := requestHashes(rejected)
	if c.spmlPayoutEnabled {
		var held, aged []string
		settleable, held, aged = holdUnattributed(settleable, cutoff)
		if len(held) > 0 {
			c.logger.Warnf("Spml: %d payable request(s) %v have no node attribution; parking them until a settlement check names the node (settling now would leave the fee in the pool unpaid)",
				len(held), held)
			pendingHashes = append(pendingHashes, held...)
		}
		if len(aged) > 0 {
			c.logger.Warnf("Spml: %d request(s) %v older than spml.pendingMaxAgeSeconds (%v) and still without node attribution; settling them unattributed — the user is charged, the fee stays in the pool, no node is paid",
				len(aged), aged, c.spmlPendingMaxAge)
		}
	}

	// Void exactly the implicated requests, not the batch they arrived in.
	//
	// This used to delete every unsettled row on any cheat — across all users
	// and all nodes, and the unsettled list is not even the settlement batch,
	// so one REJECT could void an arbitrarily large backlog. That handed any
	// single node a way to zero the provider's revenue indefinitely at no cost
	// to itself: cheat once per cycle. spml-design.md §4 step 9 always
	// specified "non-cheat requests only".
	void := append([]string{}, invalidSigHashes...)
	void = append(void, voidHashes...)
	void = append(void, expiredHashes...)

	// A REJECT is a threshold judgement and the thresholds are uncalibrated,
	// so by default it is recorded and surfaced but does not withhold the
	// user's payment (config spml.rejectGatesSettlement). INVALID_SIG is a
	// signature failure and VOID a request that did not happen — no
	// calibration involved — so both always withhold.
	if len(rejectHashes) > 0 {
		if c.spmlRejectGates {
			void = append(void, rejectHashes...)
			c.logger.Warnf("Spml: CHEAT — voiding %d REJECT'd request(s) %v (the remaining %d in this batch still settle)",
				len(rejectHashes), rejectHashes, len(reqs)-len(rejectHashes))
		} else {
			// Advisory: they settle like any other request. Leaving them out
			// of both `void` and `settleable` would park them forever.
			settleable = append(settleable, rejected...)
			c.logger.Warnf("Spml: %d REJECT'd request(s) %v — ADVISORY ONLY, still settling: the LDD thresholds are uncalibrated (set spml.rejectGatesSettlement once the calibration ceremony has been run)",
				len(rejectHashes), rejectHashes)
		}
	}
	if len(invalidSigHashes) > 0 {
		c.logger.Warnf("Spml: %d request(s) with missing/bad verdict signature %v; voiding those",
			len(invalidSigHashes), invalidSigHashes)
	}
	if len(voidHashes) > 0 {
		c.logger.Warnf("Spml: %d request(s) the spml answered VOID for %v (commitment failed binding, or the stream failed after its PENDING header); voiding those — deleted unsettled, user not charged, node not paid",
			len(voidHashes), voidHashes)
	}
	if len(expiredHashes) > 0 {
		c.logger.Warnf("Spml: %d request(s) %v older than spml.pendingMaxAgeSeconds (%v) and still without an audit record at the spml (UNKNOWN); voiding those — deleted unsettled, user not charged, node not paid",
			len(expiredHashes), expiredHashes, c.spmlPendingMaxAge)
	}

	if len(void) > 0 {
		if err := c.db.DeleteRequestsByHashes(void); err != nil {
			// Deletion failed: the rows survive and are re-gated next cycle.
			// They are not in `settleable` either way, so nothing is charged
			// for them now.
			c.logger.Errorf("Spml: failed to void %d request(s): %v", len(void), err)
		}
	}

	if len(pendingHashes) > 0 {
		c.logger.Infof("Spml: %d request(s) with audits still pending; parking them for %v and settling the remaining %d",
			len(pendingHashes), constant.SpmlPendingRetryDelay, len(settleable))
		if err := c.markRequestsWithSkipUntil(pendingHashes, constant.SpmlPendingRetryDelay); err != nil {
			c.logger.Warnf("Spml: failed to park pending requests: %v", err)
		}
	}
	return settleable
}

// holdUnattributed takes out of a round's settleable rows those that would be
// paid out but name no node: the accrual skips a row without one
// (db.PayableFee) and the settled row is then deleted, so the node's fee
// would be lost with nothing left to retry. A held row is parked and re-gated;
// backfillNodes fills its node from the next settlement check that answers.
// A row created before cutoff is kept instead and reported in aged: a node the
// spml never names does not come back, and holding the row forever would hold
// the user's fee with it. A zero cutoff, or a row without a creation time,
// never ages out. Rows that are not payable anyway (REJECT, UNVERIFIED_LOST,
// zero or unparseable fee) are not held. Pure.
func holdUnattributed(settleable []model.Request, cutoff time.Time) (keep []model.Request, held, aged []string) {
	keep = make([]model.Request, 0, len(settleable))
	for _, req := range settleable {
		if req.Node == "" {
			probe := req
			probe.Node = "?"
			if fee, _ := db.PayableFee(&probe); fee != nil && fee.Sign() > 0 {
				if cutoff.IsZero() || req.CreatedAt == nil || !req.CreatedAt.Before(cutoff) {
					held = append(held, req.RequestHash)
					continue
				}
				aged = append(aged, req.RequestHash)
			}
		}
		keep = append(keep, req)
	}
	return keep, held, aged
}

// backfillNodes fills node attribution from the settlement check for rows
// whose ZG-Node response header was lost (payout needs it), writing it
// through. A row whose write fails is held back from this round: the accrual
// re-reads the row from the DB when it deletes it, so settling it now would
// drop its fee into the pool unattributed. Held-back rows are re-gated next
// cycle. Pure apart from the two callbacks, so the rule is testable without a
// database.
func backfillNodes(reqs []model.Request, results map[string]spmlVerdictResult, write func(hash, node string) error, warnf func(string, ...interface{})) []model.Request {
	kept := make([]model.Request, 0, len(reqs))
	for _, req := range reqs {
		if req.Node == "" {
			if r, ok := results[req.RequestHash]; ok && r.NodeID != "" {
				if err := write(req.RequestHash, r.NodeID); err != nil {
					warnf("Spml: failed to backfill node %q for request %s; holding it for the next round: %v", r.NodeID, req.RequestHash, err)
					continue
				}
				req.Node = r.NodeID
			}
		}
		kept = append(kept, req)
	}
	return kept
}

// spmlCheckChunk is how many request hashes one settlement check carries. An
// answer is ~230 bytes a hash and is read through a 4 MiB cap, so every
// unsettled hash in one request stopped decoding past ~18k rows: the check
// failed each round from then on and the backlog that caused it never drained.
const spmlCheckChunk = 2000

// fetchSpmlVerdicts asks the verifier for the final verdicts of the given
// request hashes, spmlCheckChunk at a time. Any chunk failing fails the
// whole check, as one request did: the caller's fallback is all or nothing.
func (c *Ctrl) fetchSpmlVerdicts(ctx context.Context, hashes []string) (map[string]spmlVerdictResult, error) {
	out := make(map[string]spmlVerdictResult, len(hashes))
	for len(hashes) > 0 {
		n := min(len(hashes), spmlCheckChunk)
		part, err := c.fetchSpmlVerdictsChunk(ctx, hashes[:n])
		if err != nil {
			return nil, err
		}
		for h, v := range part {
			out[h] = v
		}
		hashes = hashes[n:]
	}
	return out, nil
}

// fetchSpmlVerdictsChunk is one settlement-check request, holding up to
// spmlCheckWaitMs for in-flight audits.
func (c *Ctrl) fetchSpmlVerdictsChunk(ctx context.Context, hashes []string) (map[string]spmlVerdictResult, error) {
	body, err := json.Marshal(map[string]interface{}{
		"request_hashes": hashes,
		"wait_ms":        c.spmlCheckWaitMs,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.spmlVerifierURL+"/v1/settlement/check", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Fail closed, same reasoning as the invoice path. The caller falls back
	// to the verdicts already recorded on each request, which is strictly
	// safer than asking the spml a question we cannot authenticate.
	if err := c.signSpmlBody(req, body); err != nil {
		return nil, fmt.Errorf("refusing to send an unsigned settlement check: %w", err)
	}

	resp, err := c.spmlDo(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("settlement check returned %d: %s", resp.StatusCode, snippet)
	}
	var parsed spmlCheckResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed); err != nil {
		return nil, err
	}
	return parsed.Results, nil
}

// isFinalSpmlVerdict reports whether a verdict is a decision rather than a
// placeholder. PENDING (audit still running) and UNKNOWN (verifier has no
// record) are placeholders; INVALID_SIG is final, recorded locally when strict
// mode rejects a response's verdict; VOID is final, signed by the verifier.
func isFinalSpmlVerdict(v string) bool {
	switch v {
	case constant.SpmlVerdictPass, constant.SpmlVerdictReject,
		constant.SpmlVerdictUnverified, constant.SpmlVerdictVoid,
		constant.SpmlVerdictInvalidSig, constant.SpmlVerdictUnverifiedLost:
		return true
	}
	return false
}

// resolveSpmlVerdicts merges the verifier's settlement-check results into the
// requests' verdicts (in place) and returns the {hash: verdict} changes to
// persist, plus the hashes of the requests that aged out. Pure over its inputs
// (the clock comes in as pendingCutoff) so the merge rules are unit-testable:
//
//   - final verdicts (PASS/REJECT/UNVERIFIED/VOID): adopted — but when signer
//     is set, only with a valid signature; an unauthenticated final verdict
//     is ignored (fail-open) or, in strict mode, recorded as INVALID_SIG;
//   - PENDING: adopted as-is (non-final, only defers settlement — it never
//     needs authentication because it can't decide who gets paid);
//   - UNKNOWN (verifier has no record, e.g. restart): outside strict mode a
//     request stuck in PENDING is downgraded to UNVERIFIED_LOST (the audit
//     evidence is gone; settles like an unsampled request but is not paid
//     out, since the spml cannot validate the hash). In strict mode nothing
//     settles unaudited: a PENDING request stays PENDING and keeps being
//     parked, and so does one with no recorded verdict at all (the write of
//     its response-header verdict failed) — it becomes PENDING here. Parking
//     is bounded: a request created before pendingCutoff is returned in
//     expired instead, for the caller to void, since a record the spml has
//     lost never comes back and the fee would otherwise count against the
//     user's balance for good. A zero pendingCutoff, or a row without a
//     creation time, never expires;
//   - absent from results, or an empty or unrecognized verdict: left
//     untouched (in strict mode the gate then parks a row with no verdict).
//
// Only an UNKNOWN answer ages a request out. One the spml answers PENDING for
// has an audit running and stays parked however old it is.
func resolveSpmlVerdicts(reqs []model.Request, results map[string]spmlVerdictResult, signer *common.Address, strict bool, pendingCutoff time.Time) (changed map[string]string, expired []string) {
	changed = make(map[string]string)
	for i := range reqs {
		req := &reqs[i]
		r, ok := results[req.RequestHash]
		if !ok || r.Verdict == "" {
			continue
		}

		// A final verdict is a decision already made and authenticated; a
		// non-final one carries no information that can undo it. Letting
		// PENDING or UNKNOWN land on top of a REJECT laundered it into a
		// payable request: REJECT -> PENDING (parked, unsigned, unauthenticated)
		// -> on a later cycle the verifier answers UNKNOWN (restart, or its
		// in-memory store evicted the entry) -> UNVERIFIED -> settles.
		if isFinalSpmlVerdict(req.Verdict) && !isFinalSpmlVerdict(r.Verdict) {
			continue
		}

		var verdict string
		switch r.Verdict {
		case constant.SpmlVerdictPending:
			verdict = constant.SpmlVerdictPending
		case constant.SpmlVerdictUnknown:
			if req.Verdict != constant.SpmlVerdictPending && !(strict && !isFinalSpmlVerdict(req.Verdict)) {
				continue
			}
			if !strict {
				// Settles, but is not payable: the spml cannot validate a hash
				// it has no record of (db.PayableFee).
				verdict = constant.SpmlVerdictUnverifiedLost
				break
			}
			if !pendingCutoff.IsZero() && req.CreatedAt != nil && req.CreatedAt.Before(pendingCutoff) {
				expired = append(expired, req.RequestHash)
				continue
			}
			verdict = constant.SpmlVerdictPending
		case constant.SpmlVerdictPass, constant.SpmlVerdictReject, constant.SpmlVerdictUnverified, constant.SpmlVerdictVoid:
			if signer != nil && !verifySpmlVerdictSig(*signer, r.Verdict, req.RequestHash, r.Sig) {
				if !strict {
					continue
				}
				verdict = constant.SpmlVerdictInvalidSig
			} else {
				verdict = r.Verdict
			}
		default:
			// Unrecognized verdict value: never let it into the DB.
			continue
		}

		if verdict != req.Verdict {
			req.Verdict = verdict
			changed[req.RequestHash] = verdict
		}
	}
	return changed, expired
}

func requestHashes(reqs []model.Request) []string {
	hashes := make([]string, len(reqs))
	for i, req := range reqs {
		hashes[i] = req.RequestHash
	}
	return hashes
}

// partitionSpmlRequests splits reqs by their effective verdict, preserving
// order: settleable (PASS, UNVERIFIED, UNVERIFIED_LOST, or no verdict), pending
// (audit still running), rejected (the LDD threshold verdict), invalid-sig
// (strict-mode signature failures), and void (the spml's VOID). Rejected is
// kept apart from the last two because only it is a calibration judgement —
// see gateSettlementWithSpml; those two are always withheld, and are kept
// apart from each other only so each gets its own log line. Pure (no DB); the
// side effects live in gateSettlementWithSpml.
func partitionSpmlRequests(reqs []model.Request) (settleable, rejected []model.Request, pendingHashes, invalidSigHashes, voidHashes []string) {
	for _, req := range reqs {
		switch req.Verdict {
		case constant.SpmlVerdictReject:
			rejected = append(rejected, req)
		case constant.SpmlVerdictInvalidSig:
			invalidSigHashes = append(invalidSigHashes, req.RequestHash)
		case constant.SpmlVerdictVoid:
			voidHashes = append(voidHashes, req.RequestHash)
		case constant.SpmlVerdictPending:
			pendingHashes = append(pendingHashes, req.RequestHash)
		default:
			settleable = append(settleable, req)
		}
	}
	return settleable, rejected, pendingHashes, invalidSigHashes, voidHashes
}
