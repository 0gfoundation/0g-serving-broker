package ctrl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ethereum/go-ethereum/common"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// SPML payout (docs/spml-design §4 steps 9-10): the broker owns the money —
// each successful on-chain settlement folds every settled request's fee into
// its serving node's cumulative, and the broker then sends the amounts to the
// spml (POST /v1/payout/invoice). The spml validates each covered request
// against ITS OWN ledger and answers with signed PayoutVouchers, which it also
// pushes to the GPUs; the broker only needs the ok/fail per node.
//
// Fault model: the accrual happens in the same DB transaction that deletes
// the settled request rows (db.deleteSettledTx), on both delete paths — the
// broker's own round and the event process's on-chain reconciliation. So a
// crash between the receipt and the accrual, or a failed write, can never lose
// a fee: the rows survive until they are accrued. The invoice is sent after;
// a failed invoice is retried on the next settlement cycle (the spml's
// invoice endpoint is idempotent per epoch).

type invoiceItem struct {
	NodeID     string   `json:"node_id"`
	Cumulative string   `json:"cumulative"`
	Covered    []string `json:"covered"`
	// Fees: the node's share of each covered hash, parallel to Covered, so
	// the spml can check the amount per hash (and refuse per hash) instead
	// of refusing the whole invoice on one price drift.
	Fees []string `json:"fees"`
}

type invoiceRequest struct {
	Epoch    int64         `json:"epoch"`
	Provider string        `json:"provider"`
	Invoices []invoiceItem `json:"invoices"`
	Cut      *string       `json:"cut,omitempty"`
	// CutBps is the rate the node shares above were computed with, so the
	// spml can recompute each share from its own token counts. It is
	// bounded by the on-chain cut cap on the spml's side.
	CutBps int64 `json:"cut_bps"`
}

type invoiceResult struct {
	NodeID   string   `json:"node_id"`
	OK       bool     `json:"ok"`
	Failures []string `json:"failures"`
	// Voucher: only the payee is read here (to list it on-chain); the voucher
	// itself reaches the node from the spml or through the relay.
	Voucher *voucherRef `json:"voucher,omitempty"`
	// Acknowledged: the hashes had a zero node share, so the spml recorded
	// them and signed nothing; Voucher is then the node's earlier one, if any.
	Acknowledged bool `json:"acknowledged,omitempty"`
}

// voucherRef is the part of an issued voucher the broker reads: its payee.
type voucherRef struct {
	Node string `json:"node"`
}

type invoiceResponse struct {
	OK      bool            `json:"ok"`
	Epoch   int64           `json:"epoch"`
	Results []invoiceResult `json:"results"`
	Cut     *invoiceResult  `json:"cut"`
}

// settleSpmlPayout runs after a round's settled rows were deleted (and their
// fees accrued): it invoices the spml for whatever is not yet acknowledged.
// Never fails the settlement — invoice problems are logged and retried next
// cycle.
func (c *Ctrl) settleSpmlPayout(ctx context.Context) {
	if !c.spmlPayoutEnabled {
		return
	}
	states, err := c.loadPayoutStates()
	if err != nil {
		c.logger.Errorf("Payout: cannot load payout state, skipping this cycle's invoice: %v", err)
		return
	}
	c.invoiceSpml(ctx, states)
}

// spmlInvoiceMaxHashes caps the covered hashes of one invoice request. The
// spml answers with up to one failure line per hash — and a chain-check
// refusal repeats its list for every node in the request — so an unbounded
// batch could outgrow invoiceResponseLimit, and then every node in it would
// be re-sent and re-refused forever. Bounded batches keep one node's backlog
// from holding up anyone else's payout. A var so tests can shrink it.
var spmlInvoiceMaxHashes = 2000

// spmlInvoiceMaxNodes caps the nodes of one invoice request: a chain-check
// refusal repeats its failure list (up to one line per hash) in every node's
// result, so the answer grows with nodes x hashes. 50 x 2000 lines of ~130 B
// stays under invoiceResponseLimit.
var spmlInvoiceMaxNodes = 50

// invoiceSpml sends every un-acknowledged node cumulative to the verifier,
// marks the acknowledged ones, then invoices the verifier's own cut for the
// requests that are now acknowledged. Also called standalone to retry.
func (c *Ctrl) invoiceSpml(ctx context.Context, states map[string]model.SpmlPayout) {
	if c.spmlVerifierURL == "" {
		c.logger.Warnf("Payout: spml.verifierUrl not set; vouchers cannot be requested")
		return
	}
	// Phase-2 gate 2: an unattested spml gets no cumulative disclosure and
	// no basis to issue vouchers. State is already persisted (fault model
	// above) — the invoice retries next cycle.
	if c.spmlAttestor != nil {
		if blocked, why := c.spmlAttestor.blockSettlement(); blocked {
			c.logger.Errorf("Payout: invoice SKIPPED: %s", why)
			return
		}
	}
	if !c.spmlPayeesSwept.Load() {
		c.sweepSpmlPayees(ctx)
	}

	for _, req := range c.buildInvoiceBatches(states) {
		resp, err := c.postInvoice(ctx, req)
		if err != nil {
			nodes := make([]string, len(req.Invoices))
			for i, it := range req.Invoices {
				nodes[i] = it.NodeID
			}
			c.logger.Warnf("Payout: invoice for %v to %s failed (will retry next settlement): %v", nodes, c.spmlVerifierURL, err)
			continue
		}
		unexplained := c.applyInvoiceResults(ctx, req, resp, states)
		if len(req.Invoices) < 2 {
			continue
		}
		// The spml's chain check refuses a request as a whole and repeats
		// its failures for every node in it, and the batches are the same
		// every round: one node the broker cannot reconcile would hold up
		// everyone batched with it. Send each node that got such a shared
		// refusal again alone, so only the node it is about stays refused.
		// (A refusal only one node got is about that node; alone it would
		// get the same answer.) Every refused node counts, also one whose
		// row the refusal did change: with two nodes in a request, the node
		// the refusal is about is reconciled and the other is the one left
		// to ask about again.
		shared := map[string]int{}
		for _, r := range resp.Results {
			if !r.OK {
				shared[strings.Join(r.Failures, "\n")]++
			}
		}
		for _, r := range resp.Results {
			if unexplained[r.NodeID] && shared[strings.Join(r.Failures, "\n")] < 2 {
				delete(unexplained, r.NodeID)
			}
		}
		for _, it := range req.Invoices {
			if !unexplained[it.NodeID] {
				continue
			}
			alone := invoiceRequest{Epoch: req.Epoch, Provider: req.Provider, CutBps: req.CutBps, Invoices: []invoiceItem{it}}
			resp, err := c.postInvoice(ctx, alone)
			if err != nil {
				c.logger.Warnf("Payout: invoice for %s alone to %s failed (will retry next settlement): %v", it.NodeID, c.spmlVerifierURL, err)
				continue
			}
			c.applyInvoiceResults(ctx, alone, resp, states)
		}
	}
	c.invoiceSpmlCut(ctx)
}

// buildInvoiceBatches turns the un-acknowledged node rows into invoice
// requests. Each node contributes one chunk per round: the longest prefix of
// its pending entries that were accrued at one cut rate, at most
// spmlInvoiceMaxHashes long, with the cumulative that prefix brings it to (the
// row's cumulative less the fees of the entries left for later). A request
// declares a single cut_bps, so chunks are grouped by rate, and a request
// holds at most spmlInvoiceMaxHashes hashes. Rows whose entries predate the
// stored fee cannot be split and go whole, at the configured rate, as before.
//
// ponytail: one chunk per node per round, so a backlog drains at
// spmlInvoiceMaxHashes per settlement interval; loop within the round if a
// spml outage ever leaves a backlog that has to clear faster.
func (c *Ctrl) buildInvoiceBatches(states map[string]model.SpmlPayout) []invoiceRequest {
	nodes := make([]string, 0, len(states))
	for node := range states {
		nodes = append(nodes, node)
	}
	sort.Strings(nodes)

	var batches []invoiceRequest
	open := map[int64]int{} // cut rate -> index of the batch still taking chunks
	hashes := map[int]int{} // batch index -> covered hashes in it
	for _, node := range nodes {
		st := states[node]
		if st.Invoiced || node == model.VerifierCutNode {
			continue
		}
		entries, err := db.DecodeCovered(st.PendingCovered)
		if err != nil {
			c.logger.Errorf("Payout: node %s NOT invoiced, its pending set is unreadable (operator action needed): %v", node, err)
			continue
		}
		item, bps, err := nodeChunk(st, entries, c.spmlVerifierCutBps, spmlInvoiceMaxHashes)
		if err != nil {
			c.logger.Errorf("Payout: node %s NOT invoiced (operator action needed): %v", node, err)
			continue
		}
		b, ok := open[bps]
		if !ok || hashes[b]+len(item.Covered) > spmlInvoiceMaxHashes || len(batches[b].Invoices) >= spmlInvoiceMaxNodes {
			batches = append(batches, invoiceRequest{Provider: c.ProviderAddress(), CutBps: bps})
			b = len(batches) - 1
			open[bps] = b
		}
		batches[b].Invoices = append(batches[b].Invoices, item)
		hashes[b] += len(item.Covered)
		if st.Epoch > batches[b].Epoch {
			batches[b].Epoch = st.Epoch
		}
	}
	return batches
}

// nodeChunk is one node's invoice item for this round and the cut rate its
// entries were accrued at (see buildInvoiceBatches).
func nodeChunk(st model.SpmlPayout, entries []db.CoveredEntry, configBps int64, max int) (invoiceItem, int64, error) {
	if len(entries) == 0 || coveredFees(entries) == nil {
		return invoiceItem{NodeID: st.Node, Cumulative: st.Cumulative, Covered: coveredHashes(entries), Fees: coveredFees(entries)}, configBps, nil
	}
	bps, err := entryBps(entries[0], configBps, configBps)
	if err != nil {
		return invoiceItem{}, 0, err
	}
	n := 1
	for n < len(entries) && n < max {
		b, err := entryBps(entries[n], configBps, bps)
		if err != nil {
			return invoiceItem{}, 0, err
		}
		if b != bps {
			break
		}
		n++
	}
	cum, ok := new(big.Int).SetString(st.Cumulative, 10)
	if !ok {
		return invoiceItem{}, 0, fmt.Errorf("cumulative %q is not a number", st.Cumulative)
	}
	for _, e := range entries[n:] {
		fee, _ := new(big.Int).SetString(e.Fee, 10) // coveredFees checked every entry has one
		if fee == nil {
			return invoiceItem{}, 0, fmt.Errorf("pending fee %q of %s is not a number", e.Fee, e.Hash)
		}
		cum.Sub(cum, fee)
	}
	if cum.Sign() < 0 {
		return invoiceItem{}, 0, fmt.Errorf("cumulative %s is below its pending fees", st.Cumulative)
	}
	chunk := entries[:n]
	return invoiceItem{NodeID: st.Node, Cumulative: cum.String(), Covered: coveredHashes(chunk), Fees: coveredFees(chunk)}, bps, nil
}

// entryBps is the cut rate an entry was accrued at. Entries stored before the
// rate was kept carry their node fee and cut but no rate, and the configured
// rate may have changed since: invoiced at today's rate they would be refused
// as an amount mismatch and the node's earned fee un-accrued. Their rate is
// recovered from the split itself instead. Integer division lets several
// rates give the same split, and any of them makes the spml compute the same
// node share, so prefer (the configured rate, or the rate of the chunk being
// built, so such entries stay in one chunk) is taken when it fits and the
// smallest fitting rate otherwise. An entry with no cut stored has nothing to
// recover the rate from and goes at the configured rate, as it always did;
// reconcileRefusal never writes such an entry off on an amount mismatch.
func entryBps(e db.CoveredEntry, configBps, prefer int64) (int64, error) {
	if e.Bps != "" {
		b, err := strconv.ParseInt(e.Bps, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("pending entry %s has cut rate %q: %w", e.Hash, e.Bps, err)
		}
		return b, nil
	}
	fee, cut, ok := storedSplit(e)
	if !ok {
		return configBps, nil
	}
	total := new(big.Int).Add(fee, cut)
	fits := func(b int64) bool {
		if b < 0 || b > 10000 {
			return false
		}
		_, c := db.SplitFee(total, b)
		return c.Cmp(cut) == 0
	}
	if fits(prefer) {
		return prefer, nil
	}
	if total.Sign() > 0 {
		// smallest b with floor(total*b/10000) == cut is ceil(cut*10000/total)
		b := new(big.Int).Mul(cut, big.NewInt(10000))
		b.Add(b, new(big.Int).Sub(total, big.NewInt(1))).Div(b, total)
		if b.IsInt64() && fits(b.Int64()) {
			return b.Int64(), nil
		}
	}
	return 0, fmt.Errorf("pending entry %s (fee %s, cut %s) matches no cut rate", e.Hash, e.Fee, e.Cut)
}

// storedSplit is an entry's node fee and cut, when both were stored.
func storedSplit(e db.CoveredEntry) (fee, cut *big.Int, ok bool) {
	fee, okF := new(big.Int).SetString(e.Fee, 10)
	cut, okC := new(big.Int).SetString(e.Cut, 10)
	if !okF || !okC || fee.Sign() < 0 || cut.Sign() < 0 {
		return nil, nil, false
	}
	return fee, cut, true
}

// applyInvoiceResults records the spml's answer to one invoice request. It
// returns the nodes whose refusal it could not act on and that are worth
// asking about again alone; their rows are untouched.
func (c *Ctrl) applyInvoiceResults(ctx context.Context, req invoiceRequest, resp *invoiceResponse, states map[string]model.SpmlPayout) map[string]bool {
	unexplained := map[string]bool{}
	sent := make(map[string]int, len(req.Invoices))
	for _, it := range req.Invoices {
		sent[it.NodeID] = len(it.Covered)
	}
	for _, r := range resp.Results {
		st, ok := states[r.NodeID]
		n, inReq := sent[r.NodeID]
		if !ok || !inReq {
			continue
		}
		if r.OK {
			c.listSpmlPayee(ctx, r.NodeID, r.Voucher)
			entries, err := db.DecodeCovered(st.PendingCovered)
			if err != nil || n > len(entries) {
				continue // the batch was built from this same snapshot; cannot happen
			}
			next := st
			next.PendingCovered = db.EncodeCovered(entries[n:])
			next.Invoiced = len(entries) == n
			if !c.markPayout(r.NodeID, st, next, nil, "") {
				continue
			}
			what := "voucher issued"
			if r.Acknowledged {
				what = "zero-share hash(es) recorded by the spml, no new voucher"
			}
			c.logger.Infof("Payout: %s for node %s (%d hash(es), %d left for the next invoice) epoch=%d", what, r.NodeID, n, len(entries)-n, req.Epoch)
			continue
		}
		if len(failedHashes(r.Failures, "already covered")) > 0 {
			// The spml recorded these hashes and its response never reached
			// us. If it signed a voucher for them, listSpmlPayee above never
			// ran for it: sweep again next round (every settlement round,
			// traffic or not) so its payee is listed. (Zero-share hashes are
			// recorded without a voucher; the sweep then finds nothing new.)
			c.spmlPayeesSwept.Store(false)
		}
		next, cutDrop, note := reconcileRefusal(st, r.Failures)
		if note == "" {
			next, cutDrop, note = resplitAboveCap(st, r.Failures, c.spmlVerifierCutBps)
		}
		if note == "" {
			// A disagreement we cannot explain: leave everything pending so
			// nothing is lost, and let an operator look.
			c.logger.Errorf("Payout: spml REFUSED invoice for node %s: %v", r.NodeID, r.Failures)
			// "unavailable" is the spml failing closed on its chain RPC:
			// asking again for each node alone would get the same answer.
			if !strings.Contains(strings.Join(r.Failures, "\n"), "unavailable") {
				unexplained[r.NodeID] = true
			}
			continue
		}
		if next.Cumulative == st.Cumulative && next.PendingCovered == st.PendingCovered && next.Invoiced == st.Invoiced && cutDrop.Sign() == 0 {
			// Nothing of this node's changed: the failures name another
			// node's hashes (a chain-check refusal is repeated for every
			// node), or entries kept for an operator.
			c.logger.Warnf("Payout: spml refused invoice for node %s over nothing the broker can settle for it: %s", r.NodeID, note)
			unexplained[r.NodeID] = true
			continue
		}
		c.logger.Warnf("Payout: node %s: %s (cut %s off the verifier row)", r.NodeID, note, cutDrop)
		// The cut of every un-accrued hash comes off the cut row in the same
		// transaction, so the whole fee stays in the pool rather than the
		// spml keeping a cut of a request it refused for good.
		c.markPayout(r.NodeID, st, next, cutDrop, note)
	}
	return unexplained
}

// invoiceSpmlCut asks for the verifier's cut voucher, after the node results
// are recorded. The cut row accrues with every settled request, but a cut
// voucher is final — the spml's ledger only goes up, and a refusal can only
// lower the row, never the voucher — so the cut invoiced is only what belongs
// to requests the spml has accepted: the row less the cut of every hash still
// pending on any node. A hash refused later leaves the pending set and the
// cut row together, so it never reaches a cut voucher.
func (c *Ctrl) invoiceSpmlCut(ctx context.Context) {
	states, err := c.loadPayoutStates()
	if err != nil {
		c.logger.Errorf("Payout: cannot reload payout state, verifier cut not invoiced this round: %v", err)
		return
	}
	cutState, ok := states[model.VerifierCutNode]
	if !ok || cutState.Invoiced {
		return
	}
	accepted, held, err := acceptedCut(states)
	if err != nil {
		c.logger.Errorf("Payout: verifier cut NOT invoiced (operator action needed): %v", err)
		return
	}
	if accepted.Sign() <= 0 {
		return
	}
	cut := accepted.String()
	// cut_bps 0: no node shares to recompute here, and the rate the cut was
	// earned at may sit above a cap lowered since.
	req := invoiceRequest{Epoch: cutState.Epoch, Provider: c.ProviderAddress(), Invoices: []invoiceItem{}, Cut: &cut}
	resp, err := c.postInvoice(ctx, req)
	if err != nil {
		c.logger.Warnf("Payout: verifier cut invoice to %s failed (will retry next settlement): %v", c.spmlVerifierURL, err)
		return
	}
	if resp.Cut == nil || !resp.Cut.OK {
		var why []string
		if resp.Cut != nil {
			why = resp.Cut.Failures
		}
		c.logger.Warnf("Payout: spml refused the verifier cut invoice (cumulative=%s): %v", cut, why)
		return
	}
	if held.Sign() > 0 {
		return // the rest is invoiced once the pending hashes are settled either way
	}
	next := cutState
	next.Invoiced = true
	c.markPayout(cutState.Node, cutState, next, nil, "")
}

// acceptedCut splits the cut row into the part the spml may vouch for and the
// part held back for hashes still pending. Pure, so the rule is testable
// without a database. An entry without a stored cut (stored before cuts were
// kept) or an unreadable pending set holds the whole cut back: what it owes is
// unknown.
func acceptedCut(states map[string]model.SpmlPayout) (accepted, held *big.Int, err error) {
	total, ok := new(big.Int).SetString(states[model.VerifierCutNode].Cumulative, 10)
	if !ok {
		return nil, nil, fmt.Errorf("verifier cut cumulative %q is not a number", states[model.VerifierCutNode].Cumulative)
	}
	held = big.NewInt(0)
	for node, st := range states {
		if node == model.VerifierCutNode {
			continue
		}
		entries, err := db.DecodeCovered(st.PendingCovered)
		if err != nil {
			return nil, nil, fmt.Errorf("node %s pending set unreadable: %w", node, err)
		}
		for _, e := range entries {
			cut, ok := new(big.Int).SetString(e.Cut, 10)
			if !ok {
				return nil, nil, fmt.Errorf("node %s pending hash %s has no stored cut", node, e.Hash)
			}
			held.Add(held, cut)
		}
	}
	return new(big.Int).Sub(total, held), held, nil
}

// listSpmlPayee puts the address a voucher pays on the provider's on-chain
// payee list the first time the spml names it: claim() pays only listed
// addresses. The broker takes the address from the spml as is, so the list is
// a record of who this provider was asked to pay, not a second check on the
// spml; what guards the pool is the voucher signature. Never fails the round:
// a failed listing clears spmlPayeesSwept, so every following round sweeps
// the spml's voucher list and retries it — with or without new traffic for
// that node, whose last voucher would otherwise stay unclaimable.
func (c *Ctrl) listSpmlPayee(ctx context.Context, nodeID string, voucher *voucherRef) {
	if voucher == nil {
		return
	}
	if !common.IsHexAddress(voucher.Node) {
		c.logger.Errorf("Payout: node %s: voucher names no usable payee address (%q), not listed", nodeID, voucher.Node)
		return
	}
	c.ensurePayee(ctx, nodeID, common.HexToAddress(voucher.Node))
}

// ensurePayee lists node unless this process already knows it is listed.
// Reports whether it is listed now.
func (c *Ctrl) ensurePayee(ctx context.Context, nodeID string, node common.Address) bool {
	if _, done := c.spmlPayees.Load(node); done {
		return true
	}
	ensure := c.ensureSpmlNode
	if ensure == nil {
		if c.contract == nil || c.contract.Contract == nil {
			return true // no chain to list on (tests, local stacks)
		}
		ensure = c.contract.EnsureSpmlNode
	}
	sent, err := ensure(ctx, node)
	if err != nil {
		c.spmlPayeesSwept.Store(false)
		c.logger.Errorf("Payout: node %s: payee %s NOT listed on-chain, its claims revert until it is (retried next round): %v", nodeID, node.Hex(), err)
		return false
	}
	c.spmlPayees.Store(node, struct{}{})
	if sent {
		c.logger.Infof("Payout: node %s: payee %s listed on-chain (allowSpmlNode)", nodeID, node.Hex())
	}
	return true
}

// sweepSpmlPayees lists every payee the spml has issued this provider a
// voucher for. It runs on a fresh process (the in-memory record of listed
// payees is gone, and a listing that failed before the restart is otherwise
// never retried) and after any failed listing, until one sweep finds them all
// listed: one isSpmlNode read per payee per process, a transaction only for
// the missing ones.
func (c *Ctrl) sweepSpmlPayees(ctx context.Context) {
	parsed, err := c.fetchSpmlVouchers(ctx, nil)
	if err != nil {
		c.logger.Warnf("Payout: cannot read the spml's vouchers to check payee listings (retried next round): %v", err)
		return
	}
	provider := common.HexToAddress(c.ProviderAddress())
	all := true
	for nodeID, state := range parsed.Nodes {
		if nodeID == model.VerifierCutNode {
			continue // the cut pays the spml signer, which claim() does not list
		}
		var v struct {
			Provider string `json:"provider"`
		}
		if json.Unmarshal(state.Voucher, &v) != nil || common.HexToAddress(v.Provider) != provider {
			continue // no voucher, or one out of another provider's pool
		}
		payee, ok := voucherPayee(state.Voucher)
		if !ok {
			continue
		}
		if !c.ensurePayee(ctx, nodeID, payee) {
			all = false
		}
	}
	if all {
		c.spmlPayeesSwept.Store(true)
	}
}

// markPayout writes the spml's answer back only if the row still reads as
// the snapshot the invoice was built from. A row that moved meanwhile (the
// event process accrued into it during the POST) is left alone and
// re-invoiced next round; overwriting it would drop that accrual.
func (c *Ctrl) markPayout(node string, prev, next model.SpmlPayout, cutDrop *big.Int, note string) bool {
	ok, err := c.db.UpdateSpmlPayoutIfUnchanged(prev, next, cutDrop, note)
	if err != nil {
		c.logger.Errorf("Payout: failed to record spml answer for node %s (cut to un-accrue %s): %v", node, cutDrop, err)
		return false
	}
	if !ok {
		c.logger.Warnf("Payout: node %s accrued during the invoice; answer not recorded, re-invoicing next round", node)
	}
	return ok
}

// reconcileRefusal acts on the two refusals the spml's per-hash failures
// explain by themselves; anything else returns an empty note and the state
// untouched. Pure, so the money rules are testable without a database.
//
//   - "already covered by an earlier voucher": our previous invoice DID land,
//     we just never saw the response. Drop exactly those hashes and keep the
//     cumulative — it is what landed. Re-sending them forever would deadlock
//     the node: every later cycle appends new hashes to the same pending set
//     and is refused for the old ones.
//   - "not in my ledger": the spml has no record of the request (its bounded
//     verdict store evicted it, or it was UNKNOWN at settlement and recorded
//     before UNVERIFIED_LOST existed). It can never validate that hash, so the
//     node would be wedged forever. Un-accrue it: drop the hash AND subtract
//     its node share from the cumulative; the fee stays in the pool, the
//     design's loss ceiling. An entry stored without its fee (pre-fee rows)
//     cannot be un-accrued exactly and is left for an operator.
//   - "verdict REJECT is not payable" / "attributed to X, not Y": the spml's
//     record disagrees with what the broker settled (a dropped verdict header
//     plus a settlement check that fell back to recorded verdicts). Same
//     answer as above — the spml will never vouch for that hash for this
//     node, so un-accrue it rather than wedge the node; the fee stays in the
//     pool. The spml's cut of the same hash is returned alongside so the
//     caller takes it off the cut row as well — a REJECT'd or lost request
//     earns nobody anything.
//   - "amount mismatch (got X, expected Y)": the spml recomputed this hash's
//     share from its own token counts and the price in effect and disagrees
//     with ours. It will never agree on that hash, so un-accrue it the same
//     way (the fee stays in the pool) instead of wedging every other hash
//     and node behind it. The exception is an entry stored with neither its
//     cut rate nor its cut: the rate it was invoiced at is a guess, so the
//     mismatch may be the broker's and the entry stays for an operator.
//   - "no token data recorded": the spml holds a final, payable entry for the
//     hash that carries no token counts, so with its amount check enforced
//     it can never recompute the share and never vouches for it; the line
//     matched no prefix here, and the one hash held the node's whole chunk
//     behind it for good. Un-accrue it like a mismatch. The spml reserves
//     these words for an entry that is final: a stream still in flight is
//     answered "audit still pending" and a VOID "verdict VOID is not
//     payable" (ChainGuard.check in payout.py), so the hash of a request
//     that can still complete is never written off on this line.
//
// With nothing left pending the cumulative is fully acknowledged, so the
// node is marked invoiced and asks for nothing until new work accrues.
//
// An un-accrual is a write-off nothing can reverse, and the note is the only
// record of it (the caller logs it), so it names what was written off: the
// amount taken off the node's cumulative and the hashes it was earned on —
// the first unaccruedHashesLogged of them, with a count of the rest, so one
// refusal over a large backlog cannot produce an unbounded log line.
const unaccruedHashesLogged = 20

func reconcileRefusal(st model.SpmlPayout, failures []string) (next model.SpmlPayout, cutDrop *big.Int, note string) {
	cutDrop = big.NewInt(0)
	landed := failedHashes(failures, "already covered")
	var lost []string
	for _, prefix := range []string{"not in my ledger", "verdict ", "attributed to ", "amount mismatch", "no token data recorded"} {
		lost = append(lost, failedHashes(failures, prefix)...)
	}
	if len(landed) == 0 && len(lost) == 0 {
		return st, cutDrop, ""
	}
	cum, ok := new(big.Int).SetString(st.Cumulative, 10)
	if !ok {
		return st, cutDrop, ""
	}
	entries, err := db.DecodeCovered(st.PendingCovered)
	if err != nil {
		return st, cutDrop, "" // unreadable pending set: touch nothing, the invoice path already flagged it
	}
	drop := make(map[string]bool, len(landed)+len(lost))
	for _, h := range landed {
		drop[h] = true
	}
	mismatch := failedHashes(failures, "amount mismatch")
	var unaccrued, unknownFee, unknownRate int
	unaccruedFee := big.NewInt(0)
	var unaccruedHashes []string
	for _, h := range lost {
		drop[h] = true
	}
	var remaining []db.CoveredEntry
	for _, e := range entries {
		if !drop[e.Hash] {
			remaining = append(remaining, e)
			continue
		}
		if !contains(lost, e.Hash) {
			continue // landed: money already counted on the spml's side
		}
		fee, ok := new(big.Int).SetString(e.Fee, 10)
		if !ok || e.Fee == "" {
			unknownFee++
			remaining = append(remaining, e) // cannot un-accrue exactly; keep for an operator
			continue
		}
		if _, _, known := storedSplit(e); e.Bps == "" && !known && contains(mismatch, e.Hash) {
			// Stored with neither rate nor cut, so it was invoiced at a rate
			// that may not be the one it was earned at: the mismatch can be
			// ours, and the fee is earned. Keep it for an operator.
			unknownRate++
			remaining = append(remaining, e)
			continue
		}
		cum.Sub(cum, fee)
		if c, ok := new(big.Int).SetString(e.Cut, 10); ok {
			cutDrop.Add(cutDrop, c) // entries stored before the cut was kept have none to return
		}
		unaccrued++
		unaccruedFee.Add(unaccruedFee, fee)
		if len(unaccruedHashes) < unaccruedHashesLogged {
			unaccruedHashes = append(unaccruedHashes, e.Hash)
		}
	}
	st.Cumulative = cum.String()
	st.PendingCovered = db.EncodeCovered(remaining)
	if len(remaining) == 0 {
		st.Invoiced = true
	}
	note = fmt.Sprintf("%d hash(es) already covered by an earlier voucher (lost response), %d un-accrued as lost by the spml, %d left pending",
		len(landed), unaccrued, len(remaining))
	if unaccrued > 0 {
		note += fmt.Sprintf("; un-accrued %s from the node's cumulative for %v", unaccruedFee, unaccruedHashes)
		if more := unaccrued - len(unaccruedHashes); more > 0 {
			note += fmt.Sprintf(" and %d more", more)
		}
	}
	if unknownFee > 0 {
		note += fmt.Sprintf(" (%d lost hash(es) stored without a fee cannot be un-accrued — operator action needed)", unknownFee)
	}
	if unknownRate > 0 {
		note += fmt.Sprintf(" (%d amount mismatch(es) on hash(es) stored without their cut rate kept pending — operator action needed)", unknownRate)
	}
	return st, cutDrop, note
}

// resplitAboveCap answers the spml's "cut_bps N exceeds on-chain cut cap M":
// the owner lowered the cap below the rate pending entries were accrued at, so
// they would be refused at that rate forever and hold up the node's later
// entries behind them. Their cut was never vouched (acceptedCut holds it back
// while they are pending), so each such entry is split again at the cap and
// the difference moves from the cut row to the node's cumulative — the fee
// still sums to the same, and the node keeps its whole earned share. Entries
// stored without a fee and cut cannot be re-split and stay for an operator.
func resplitAboveCap(st model.SpmlPayout, failures []string, configBps int64) (next model.SpmlPayout, cutDrop *big.Int, note string) {
	cutDrop = big.NewInt(0)
	capBps := int64(-1)
	for _, f := range failures {
		var n, m int64
		if _, err := fmt.Sscanf(f, "cut_bps %d exceeds on-chain cut cap %d", &n, &m); err == nil {
			capBps = m
		}
	}
	cum, ok := new(big.Int).SetString(st.Cumulative, 10)
	entries, err := db.DecodeCovered(st.PendingCovered)
	if capBps < 0 || !ok || err != nil {
		return st, cutDrop, ""
	}
	var moved, stuck int
	for i, e := range entries {
		b, err := entryBps(e, configBps, configBps)
		if err != nil || b <= capBps {
			continue
		}
		fee, okF := new(big.Int).SetString(e.Fee, 10)
		cut, okC := new(big.Int).SetString(e.Cut, 10)
		if !okF || !okC {
			stuck++
			continue
		}
		node, newCut := db.SplitFee(new(big.Int).Add(fee, cut), capBps)
		delta := new(big.Int).Sub(node, fee)
		cum.Add(cum, delta)
		cutDrop.Add(cutDrop, delta)
		entries[i] = db.CoveredEntry{Hash: e.Hash, Fee: node.String(), Cut: newCut.String(), Bps: strconv.FormatInt(capBps, 10)}
		moved++
	}
	if moved == 0 {
		return st, cutDrop, ""
	}
	st.Cumulative = cum.String()
	st.PendingCovered = db.EncodeCovered(entries)
	note = fmt.Sprintf("on-chain cut cap is %d bps: %d pending hash(es) re-split at the cap, their cut moved to the node; lower spml.payout.verifierCutBps to match", capBps, moved)
	if stuck > 0 {
		note += fmt.Sprintf(" (%d stored without fee/cut cannot be re-split — operator action needed)", stuck)
	}
	return st, cutDrop, note
}

// spmlDo sends a request to the spml with the shared client but never
// follows a redirect: the verifier's answers decide which hashes get paid or
// un-accrued, and a 30x could hand that conversation to an unpinned host
// (same guard as the tappscan client).
func (c *Ctrl) spmlDo(req *http.Request) (*http.Response, error) {
	cl := *c.httpClient
	cl.CheckRedirect = refuseRedirects
	return cl.Do(req)
}

// invoiceResponseLimit bounds the spml's invoice answer (see postInvoice).
const invoiceResponseLimit = 16 << 20

// refuseRedirects is the CheckRedirect policy of the spml calls (spmlDo).
// Go's client otherwise follows up to ten redirects, keeps custom headers
// (our ZG-* signatures) across hosts, follows https→http, and turns a POST
// into a GET on a 303. The shared upstream client keeps the default: its
// SPML peer is SPKI-pinned on every connection, so a redirect there can only
// come from the pinned verifier itself, and its non-SPML callers (proxy,
// async, video polling) rely on auto-follow.
func refuseRedirects(*http.Request, []*http.Request) error {
	return errors.New("peer redirected; redirects are not followed")
}

// failedHashes picks out the request hashes whose failure text starts with
// prefix. The spml's failures are formatted "<hash>: <reason>" (payout.py
// validate), so the refusal itself carries the reconciliation data — no second
// round trip. Splitting on the FIRST ": " is safe because the hash is never
// client-chosen: it is the broker's own uuid4 nonce (proxy.go, async.go), so
// it cannot contain ": " while a reason may.
func failedHashes(failures []string, prefix string) []string {
	var out []string
	for _, f := range failures {
		hash, rest, found := strings.Cut(f, ": ")
		if found && strings.HasPrefix(rest, prefix) && hash != "" {
			out = append(out, hash)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// coveredFees is the node share per covered hash, or nil when any entry
// predates fee tracking: the spml then falls back to its whole-node check
// rather than choking on an empty amount.
func coveredFees(entries []db.CoveredEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		if e.Fee == "" {
			return nil
		}
		out[i] = e.Fee
	}
	return out
}

func coveredHashes(entries []db.CoveredEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Hash
	}
	return out
}

// RetrySpmlInvoices re-sends any cumulative the spml has not acknowledged
// (exposed for ops/testing; settlement calls the same path automatically).
func (c *Ctrl) RetrySpmlInvoices(ctx context.Context) error {
	if !c.spmlPayoutEnabled {
		return fmt.Errorf("spml payout disabled")
	}
	states, err := c.loadPayoutStates()
	if err != nil {
		return err
	}
	c.invoiceSpml(ctx, states)
	return nil
}

func (c *Ctrl) loadPayoutStates() (map[string]model.SpmlPayout, error) {
	rows, err := c.db.ListSpmlPayouts()
	if err != nil {
		return nil, err
	}
	states := make(map[string]model.SpmlPayout, len(rows))
	for _, row := range rows {
		states[row.Node] = row
	}
	return states, nil
}

func (c *Ctrl) postInvoice(ctx context.Context, req invoiceRequest) (*invoiceResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	url := c.spmlVerifierURL + constant.SpmlInvoicePath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// Fail closed: an unsigned invoice is either refused by the spml (a
	// wasted round trip) or — if its enforcement flag is ever off — accepted
	// unauthenticated, which is the thing signing exists to prevent. The
	// cumulative stays pending and the next settlement cycle retries.
	if err := c.signSpmlBody(httpReq, body); err != nil {
		return nil, fmt.Errorf("refusing to send an unsigned invoice: %w", err)
	}
	// The shared client, NOT http.DefaultClient: it carries the verifier's
	// TLS key pin — through the default client the invoice would bypass the
	// pin check entirely (settlement would work but invoicing would not).
	httpResp, err := c.spmlDo(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = httpResp.Body.Close() }()
	// The answer carries one failure line per refused hash, and the pending
	// set grows across every cycle the spml is down, so the bound has to be
	// generous: a truncated answer fails to parse and the same invoice is
	// re-sent — and re-truncated — forever. ~130 bytes per line gives ~130k
	// hashes under 16 MiB. Hitting it is reported as such, not as a JSON
	// parse error on a truncated body.
	// buildInvoiceBatches keeps a request to spmlInvoiceMaxHashes hashes, far
	// below this.
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, invoiceResponseLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > invoiceResponseLimit {
		return nil, fmt.Errorf("invoice response exceeds %d bytes; the pending set is too large for one invoice", invoiceResponseLimit)
	}
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s -> %d: %s", url, httpResp.StatusCode, raw)
	}
	var resp invoiceResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("bad invoice response: %w (%s)", err, raw)
	}
	return &resp, nil
}
