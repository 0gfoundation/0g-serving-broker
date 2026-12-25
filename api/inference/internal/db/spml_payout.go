package db

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// SPML payout accrual (docs/spml-design §4 step 9).
//
// Invariant: a settled request row is deleted in the same transaction that
// folds its fee into its node's spml_payout cumulative. The row is the only
// durable record of "node X earned fee Y for hash H" — the on-chain settlement
// is final and says nothing about nodes — so accrual and deletion must stand or
// fall together. Both delete sites go through deleteSettledTx: the broker's own
// settlement round (AccumulateAndDeleteRequests) and the event process's
// on-chain reconciliation (DeleteSettledRequestsByHashes), which is what cleans
// up after a broker that died between the receipt and the accrual.

// CoveredEntry is one settled request awaiting the spml's acknowledgement:
// its hash, the node's share of its fee and the spml's cut of it. Both parts
// are kept so an entry the spml says it will never vouch for can be
// un-accrued exactly — from the node's row and from the cut row — and the
// whole fee stays in the pool.
//
// Bps is the cut rate the split was made at. The invoice declares it to the
// spml, which recomputes the node share from its own token counts at that
// rate, so it has to be the rate of the accrual, not whatever the config says
// when the invoice is (re)sent: after a rate change a retry at the new rate
// reads as an amount mismatch and would un-accrue the node's earned share.
// Empty on entries stored before the rate was kept: the invoice recovers it
// from the stored fee and cut (ctrl entryBps).
type CoveredEntry struct {
	Hash string `json:"h"`
	Fee  string `json:"f,omitempty"`
	Cut  string `json:"c,omitempty"`
	Bps  string `json:"b,omitempty"`
}

// EncodeCovered serialises pending covered entries for SpmlPayout.PendingCovered.
func EncodeCovered(entries []CoveredEntry) string {
	if len(entries) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(entries)
	return string(b)
}

// DecodeCovered parses PendingCovered. Rows written before the fee was stored
// hold a plain array of hash strings; those decode with an empty Fee. A value
// that is not a JSON array is an error, never an empty set: the column is
// only ever written by EncodeCovered, and reading a corrupt row as "nothing
// pending" would silently forget which hashes its cumulative is for.
func DecodeCovered(s string) ([]CoveredEntry, error) {
	if s == "" {
		return nil, nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("pending_covered is not a JSON array: %w", err)
	}
	out := make([]CoveredEntry, 0, len(raw))
	for _, r := range raw {
		var e CoveredEntry
		if err := json.Unmarshal(r, &e); err == nil && e.Hash != "" {
			out = append(out, e)
			continue
		}
		var h string
		if err := json.Unmarshal(r, &h); err == nil && h != "" {
			out = append(out, CoveredEntry{Hash: h})
		}
	}
	return out, nil
}

// PayableFee decides whether a settled request's fee goes onto its node's
// cumulative. nil fee = not invoiced, with the reason:
//   - unparseable fee: nothing sensible to add;
//   - no node attribution (header lost + settlement check didn't fill it):
//     nobody can be invoiced for it. The settlement gate holds such a row
//     until a check names the node or the row ages out
//     (ctrl.holdUnattributed), so only an aged-out one arrives here;
//   - verdict REJECT: settled (REJECT is advisory until the LDD thresholds
//     are calibrated) but NOT payable — the spml's ledger refuses a REJECT
//     hash, and refuses the whole invoice with it (seen live 2026-09-10);
//   - verdict UNVERIFIED_LOST: the spml has no record of the request, so its
//     ledger would refuse the hash the same way;
//   - verdict VOID: the settlement gate deletes these rows unsettled, so
//     none should arrive here. Refused anyway: a request the spml says did
//     not happen must not be paid for if some path ever does settle one.
//
// In every case the money reaches the pool and stays there — the design's
// loss ceiling. Pure, so the rule is testable without a database.
func PayableFee(req *model.Request) (*big.Int, string) {
	fee, ok := new(big.Int).SetString(req.Fee, 10)
	if !ok {
		return nil, fmt.Sprintf("unparseable fee %q", req.Fee)
	}
	if req.Node == "" {
		return nil, fmt.Sprintf("no node attribution; fee %s stays unattributed in the pool", req.Fee)
	}
	switch req.Verdict {
	case constant.SpmlVerdictReject:
		return nil, fmt.Sprintf("REJECT'd by the spml on node %s; fee %s stays in the pool", req.Node, req.Fee)
	case constant.SpmlVerdictUnverifiedLost:
		return nil, fmt.Sprintf("audit record lost by the spml for node %s; fee %s stays in the pool", req.Node, req.Fee)
	case constant.SpmlVerdictVoid:
		return nil, fmt.Sprintf("VOID'd by the spml on node %s; fee %s stays in the pool", req.Node, req.Fee)
	}
	return fee, ""
}

// SplitFee divides one settled fee between the serving node and the spml's
// cut, in integer basis points, so the spml can recompute the node's share
// exactly from its own token counts and the on-chain price. The two parts
// always sum to the fee: the pool holds exactly the fee, so a cut added on top
// of a full node share could never be funded (seen live 2026-09-11).
func SplitFee(fee *big.Int, cutBps int64) (node, cut *big.Int) {
	cut = new(big.Int).Mul(fee, big.NewInt(cutBps))
	cut.Div(cut, big.NewInt(10000))
	node = new(big.Int).Sub(fee, cut)
	return node, cut
}

// SpmlPayoutOptions turns accrual on for a settled-row deletion. nil = the
// provider has no SPML payout (teeml), rows are simply deleted.
type SpmlPayoutOptions struct {
	// CutBps is the spml's cut of each settled fee (config spml.payout.verifierCutBps).
	CutBps int64
	// Logf, when set, receives one line per settled request that is not
	// invoiced and why (Warnf-style).
	Logf func(format string, args ...any)
}

func (o *SpmlPayoutOptions) logf(format string, args ...any) {
	if o != nil && o.Logf != nil {
		o.Logf(format, args...)
	}
}

// ListSpmlPayouts returns every node's payout state.
func (d *DB) ListSpmlPayouts() ([]model.SpmlPayout, error) {
	var rows []model.SpmlPayout
	err := d.db.Model(&model.SpmlPayout{}).Find(&rows).Error
	return rows, err
}

// UpsertSpmlPayout writes a node's full payout state (cumulative, epoch,
// pending covered entries, invoiced flag).
func (d *DB) UpsertSpmlPayout(row model.SpmlPayout) error {
	return upsertSpmlPayoutTx(d.db, row)
}

func upsertSpmlPayoutTx(tx *gorm.DB, row model.SpmlPayout) error {
	now := time.Now()
	row.UpdatedAt = &now
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "node"}},
		UpdateAll: true,
	}).Create(&row).Error
}

// UpdateSpmlPayoutIfUnchanged writes next over the row only if it still
// reads as prev (cumulative, epoch, pending set). The invoice path loads the
// state, talks to the spml, then writes the answer back; the event process's
// reconciliation can accrue into the same row in between, and a plain upsert
// of the stale snapshot would silently drop that accrual (cumulative back
// down, new pending hashes gone, request rows already deleted). Returns false
// when the row moved: the caller leaves it and re-invoices next round — the
// spml answers "already covered" for what it has vouched and the broker
// reconciles.
//
// cutDrop is the spml's cut of the hashes next no longer carries (the ones
// the spml refused for good): it comes off the verifier-cut row in the same
// transaction, so a refused hash's node share and cut are taken back together
// or not at all. Both rows are locked by one `node IN (...)` statement, the
// same shape accrueSpmlPayoutTx uses, so the two never acquire them in
// opposite orders (the event process does not retry a reconcile that lost a
// deadlock: its cursor moves on and the pending row expires). A cut row that
// cannot absorb the drop (only reachable by a hand edit: accrual writes the
// entry's cut and the cut row in one tx) fails the whole write, so the hash
// stays pending and the next invoice repeats the refusal with an Error.
//
// A write that lowers the node's cumulative or takes a cut back leaves a
// spml_writeoff row in the same transaction, with note as its explanation.
func (d *DB) UpdateSpmlPayoutIfUnchanged(prev, next model.SpmlPayout, cutDrop *big.Int, note string) (bool, error) {
	drop := cutDrop != nil && cutDrop.Sign() > 0
	nodes := []string{prev.Node}
	if drop {
		nodes = append(nodes, model.VerifierCutNode)
	}
	now := time.Now()
	var ok bool
	err := d.db.Transaction(func(tx *gorm.DB) error {
		var locked []model.SpmlPayout
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("node IN ?", nodes).Find(&locked).Error; err != nil {
			return err
		}
		res := tx.Model(&model.SpmlPayout{}).
			Where("node = ? AND cumulative = ? AND epoch = ? AND pending_covered = ?", prev.Node, prev.Cumulative, prev.Epoch, prev.PendingCovered).
			Updates(map[string]interface{}{"cumulative": next.Cumulative, "epoch": next.Epoch, "pending_covered": next.PendingCovered, "invoiced": next.Invoiced, "updated_at": &now})
		if res.Error != nil {
			return res.Error
		}
		ok = res.RowsAffected == 1
		if !ok {
			return nil
		}
		if w := writeoff(prev, next, cutDrop, note, &now); w != nil {
			if err := tx.Create(w).Error; err != nil {
				return err
			}
		}
		if !drop {
			return nil
		}
		var cut *model.SpmlPayout
		for i := range locked {
			if locked[i].Node == model.VerifierCutNode {
				cut = &locked[i]
			}
		}
		if cut == nil {
			return fmt.Errorf("verifier cut row missing; cannot un-accrue %s", cutDrop)
		}
		cum, numeric := new(big.Int).SetString(cut.Cumulative, 10)
		if !numeric {
			return fmt.Errorf("verifier cut cumulative %q is not a number", cut.Cumulative)
		}
		if cum.Cmp(cutDrop) < 0 {
			return fmt.Errorf("verifier cut cumulative %s is below the %s to un-accrue", cut.Cumulative, cutDrop)
		}
		return tx.Model(&model.SpmlPayout{}).Where("node = ?", model.VerifierCutNode).
			Updates(map[string]interface{}{"cumulative": cum.Sub(cum, cutDrop).String(), "updated_at": &now}).Error
	})
	return ok && err == nil, err
}

// writeoff is the record of what a write takes away, nil when it takes
// nothing (cumulative not lowered, no cut returned).
func writeoff(prev, next model.SpmlPayout, cutDrop *big.Int, note string, now *time.Time) *model.SpmlWriteoff {
	amount := big.NewInt(0)
	if a, ok := new(big.Int).SetString(prev.Cumulative, 10); ok {
		if b, ok := new(big.Int).SetString(next.Cumulative, 10); ok {
			amount.Sub(a, b)
		}
	}
	if cutDrop == nil {
		cutDrop = big.NewInt(0)
	}
	if amount.Sign() <= 0 && cutDrop.Sign() <= 0 {
		return nil
	}
	kept := map[string]bool{}
	after, _ := DecodeCovered(next.PendingCovered)
	for _, e := range after {
		kept[e.Hash] = true
	}
	gone := []string{}
	before, _ := DecodeCovered(prev.PendingCovered)
	for _, e := range before {
		if !kept[e.Hash] {
			gone = append(gone, e.Hash)
		}
	}
	hashes, _ := json.Marshal(gone)
	return &model.SpmlWriteoff{Node: prev.Node, Amount: amount.String(), Cut: cutDrop.String(),
		Hashes: string(hashes), Note: note, CreatedAt: now}
}

// DeleteSettledRequestsByHashes deletes settled request rows by hash, accruing
// their fees first when opt is set. Idempotent: rows already deleted (by the
// other delete site) are neither found nor accrued again.
func (d *DB) DeleteSettledRequestsByHashes(requestHashes []string, opt *SpmlPayoutOptions) error {
	if len(requestHashes) == 0 {
		return nil
	}
	return d.db.Transaction(func(tx *gorm.DB) error {
		return deleteSettledTx(tx, requestHashes, opt)
	})
}

// deleteSettledTx is the one place settled rows leave the request table. With
// opt set it locks the rows, folds their fees into spml_payout, then deletes
// them — all inside the caller's transaction, so a failure anywhere keeps the
// rows for the next attempt.
func deleteSettledTx(tx *gorm.DB, hashes []string, opt *SpmlPayoutOptions) error {
	if opt != nil {
		var rows []model.Request
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("request_hash IN ?", hashes).Find(&rows).Error; err != nil {
			return fmt.Errorf("lock settled requests: %w", err)
		}
		if err := accrueSpmlPayoutTx(tx, rows, opt); err != nil {
			return fmt.Errorf("accrue spml payout: %w", err)
		}
	}
	if err := tx.Where("request_hash IN ?", hashes).Delete(&model.Request{}).Error; err != nil {
		return fmt.Errorf("failed to delete requests: %w", err)
	}
	return nil
}

// accrueSpmlPayoutTx folds each payable row's fee into its node's cumulative
// (net of the spml's cut, which accrues under model.VerifierCutNode) and
// appends the hash to the node's pending covered entries.
func accrueSpmlPayoutTx(tx *gorm.DB, rows []model.Request, opt *SpmlPayoutOptions) error {
	sums := map[string]*big.Int{}
	covered := map[string][]CoveredEntry{}
	cutTotal := big.NewInt(0)
	for i := range rows {
		req := &rows[i]
		fee, why := PayableFee(req)
		if fee == nil {
			opt.logf("Payout: settled request %s not invoiced: %s", req.RequestHash, why)
			continue
		}
		share, cut := SplitFee(fee, opt.CutBps)
		if sums[req.Node] == nil {
			sums[req.Node] = big.NewInt(0)
		}
		sums[req.Node].Add(sums[req.Node], share)
		covered[req.Node] = append(covered[req.Node], CoveredEntry{Hash: req.RequestHash, Fee: share.String(), Cut: cut.String(), Bps: strconv.FormatInt(opt.CutBps, 10)})
		cutTotal.Add(cutTotal, cut)
	}
	if cutTotal.Sign() > 0 {
		sums[model.VerifierCutNode] = cutTotal
	}
	if len(sums) == 0 {
		return nil
	}

	// Lock the payout rows we are about to read-modify-write: the broker's
	// round and the event process's reconciliation may accrue different rows
	// of the same node concurrently.
	// ponytail: a node that does not exist yet cannot be row-locked; two
	// first-ever accruals for the same node in the same instant would last-
	// writer-win. Switch cumulative to a numeric column and add in SQL if that
	// is ever observed.
	nodes := make([]string, 0, len(sums))
	for node := range sums {
		nodes = append(nodes, node)
	}
	var existing []model.SpmlPayout
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("node IN ?", nodes).Find(&existing).Error; err != nil {
		return err
	}
	states := make(map[string]model.SpmlPayout, len(existing))
	for _, st := range existing {
		states[st.Node] = st
	}

	epoch := time.Now().Unix()
	for node, sum := range sums {
		st := states[node]
		cum, _ := new(big.Int).SetString(st.Cumulative, 10)
		if cum == nil {
			cum = big.NewInt(0)
		}
		cum.Add(cum, sum)
		st.Node = node
		st.Cumulative = cum.String()
		st.Epoch = epoch
		prev, err := DecodeCovered(st.PendingCovered)
		if err != nil {
			// The row's pending set is unreadable. The money is still accrued:
			// settled rows must leave the table exactly once, in this tx — a
			// delete that kept failing would let the pending settlement expire
			// and the same rows be settled on chain again. The column is left
			// as it is so the invoice path keeps skipping just this node (an
			// overwritten set would decode, and the spml would then refuse
			// the WHOLE invoice for delta ≠ sum of fees); the entries that are
			// not recorded go to the log for the operator to rebuild the set.
			opt.logf("Payout: node %s: pending set unreadable (%v); accrued %s but NOT recorded %s — rebuild pending_covered by hand (raw: %q)",
				node, err, sum, EncodeCovered(covered[node]), st.PendingCovered)
		} else {
			st.PendingCovered = EncodeCovered(append(prev, covered[node]...))
		}
		st.Invoiced = false
		if err := upsertSpmlPayoutTx(tx, st); err != nil {
			return fmt.Errorf("persist cumulative for node %s: %w", node, err)
		}
	}
	return nil
}
