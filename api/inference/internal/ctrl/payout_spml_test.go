package ctrl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/tee"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// decodeCovered is DecodeCovered for test rows that are known to be well-formed.
func decodeCovered(s string) []db.CoveredEntry {
	entries, err := db.DecodeCovered(s)
	if err != nil {
		panic(err)
	}
	return entries
}

func TestEncodeDecodeCovered(t *testing.T) {
	if got := db.EncodeCovered(nil); got != "[]" {
		t.Fatalf("EncodeCovered(nil) = %q, want []", got)
	}
	entries := []db.CoveredEntry{{Hash: "0xaaa", Fee: "10", Cut: "1"}, {Hash: "0xbbb", Fee: "20"}}
	round := decodeCovered(db.EncodeCovered(entries))
	if len(round) != 2 || round[0] != entries[0] || round[1] != entries[1] {
		t.Fatalf("round trip = %v", round)
	}
	// Rows written before the fee was stored: a bare array of hashes.
	legacy := decodeCovered(`["0xaaa","0xbbb"]`)
	if len(legacy) != 2 || legacy[0].Hash != "0xaaa" || legacy[0].Fee != "" || legacy[1].Hash != "0xbbb" {
		t.Fatalf("legacy decode = %v", legacy)
	}
	if got, err := db.DecodeCovered(""); got != nil || err != nil {
		t.Fatalf("DecodeCovered empty = %v, %v; want nil, nil", got, err)
	}
	// A corrupt row is an error, not an empty set: the caller must not accrue
	// onto it or invoice it (review comment on PR #547, spml_payout.go:258).
	if got, err := db.DecodeCovered("not json"); err == nil || got != nil {
		t.Fatalf("DecodeCovered garbage = %v, %v; want error", got, err)
	}
}

func TestInvoiceRequestShape(t *testing.T) {
	// The wire shape the spml's POST /v1/payout/invoice expects
	// (pipeline/verifier_node/serve_verifier.py InvoiceRequest).
	cut := "42"
	req := invoiceRequest{
		Epoch:    7,
		Provider: "0xProvider",
		Invoices: []invoiceItem{{
			NodeID:     "node_0",
			Cumulative: "1000",
			Covered:    coveredHashes([]db.CoveredEntry{{Hash: "0xh1", Fee: "500"}, {Hash: "0xh2", Fee: "600"}}),
			Fees:       coveredFees([]db.CoveredEntry{{Hash: "0xh1", Fee: "500"}, {Hash: "0xh2", Fee: "600"}}),
		}},
		Cut:    &cut,
		CutBps: 1000,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"epoch", "provider", "invoices", "cut", "cut_bps"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("invoice JSON missing %q: %s", key, raw)
		}
	}
	inv := decoded["invoices"].([]interface{})[0].(map[string]interface{})
	for _, key := range []string{"node_id", "cumulative", "covered", "fees"} {
		if _, ok := inv[key]; !ok {
			t.Fatalf("invoice item missing %q: %s", key, raw)
		}
	}
	// covered stays a plain hash array on the wire; the node share of each
	// hash travels in the parallel fees list (decimal strings) so the spml
	// can check the amount per hash.
	if c := inv["covered"].([]interface{}); len(c) != 2 || c[0] != "0xh1" {
		t.Fatalf("covered = %v, want bare hashes", c)
	}
	if f := inv["fees"].([]interface{}); len(f) != 2 || f[0] != "500" || f[1] != "600" {
		t.Fatalf("fees = %v, want [500 600]", f)
	}
	// a pre-fee row in the set: no fees at all (whole-node check on the spml)
	if f := coveredFees([]db.CoveredEntry{{Hash: "0xh1", Fee: "500"}, {Hash: "0xh2"}}); f != nil {
		t.Fatalf("fees with a fee-less entry = %v, want nil", f)
	}
}

// The spml's refusal carries its own reconciliation data: it names every
// hash it has already issued a voucher for, and every hash it has no record
// of. Without acting on those a node's payouts deadlock forever — each later
// cycle appends new hashes to the same pending set and is refused for the old
// ones.
func TestFailedHashes(t *testing.T) {
	failures := []string{
		"0xaaa: already covered by an earlier voucher",
		"0xbbb: not in my ledger (never verified here)",
		"0xccc: already covered by an earlier voucher",
		"0xddd: verdict REJECT is not payable",
		"0xfff: amount mismatch (got 10, expected 12: price 1/2)", // a reason may itself contain ": "
		"cumulative 100 not above already-issued 100",             // not a per-hash failure
		"amount mismatch: node=n0 delta=1 expected=2",             // whole-node form: not a hash
	}
	if got := failedHashes(failures, "already covered"); len(got) != 2 || got[0] != "0xaaa" || got[1] != "0xccc" {
		t.Fatalf("already covered = %v", got)
	}
	if got := failedHashes(failures, "not in my ledger"); len(got) != 1 || got[0] != "0xbbb" {
		t.Fatalf("not in my ledger = %v", got)
	}
	if got := failedHashes(failures, "amount mismatch"); len(got) != 1 || got[0] != "0xfff" {
		t.Fatalf("amount mismatch = %v", got)
	}
	if got := failedHashes(nil, "already covered"); len(got) != 0 {
		t.Errorf("got %v, want none", got)
	}
}

func TestReconcileRefusal(t *testing.T) {
	pending := db.EncodeCovered([]db.CoveredEntry{
		{Hash: "h1", Fee: "100", Cut: "10"}, {Hash: "h2", Fee: "200", Cut: "20"}, {Hash: "h3", Fee: "300", Cut: "30"}, {Hash: "h4", Fee: "400", Cut: "40"},
	})
	st := model.SpmlPayout{Node: "node_0", Cumulative: "1000", PendingCovered: pending}

	t.Run("un-accrued hashes return their cut too; landed ones do not", func(t *testing.T) {
		got, cutDrop, note := reconcileRefusal(st, []string{
			"h1: already covered by an earlier voucher",
			"h2: not in my ledger",
			"h3: verdict REJECT is not payable",
		})
		if note == "" || got.Cumulative != "500" || cutDrop.String() != "50" {
			t.Fatalf("got cumulative %s cutDrop %s note %q; want 500 / 50", got.Cumulative, cutDrop, note)
		}
		// The note is the only record of the write-off: it has to say how
		// much came off and for which requests (h1 landed, so it is not one).
		if !strings.Contains(note, "un-accrued 500 from the node's cumulative for [h2 h3]") {
			t.Fatalf("note %q does not name the un-accrued amount and hashes", note)
		}
	})

	t.Run("the hashes named in the note are bounded", func(t *testing.T) {
		var entries []db.CoveredEntry
		var failures []string
		for i := 0; i < unaccruedHashesLogged+5; i++ {
			h := fmt.Sprintf("x%02d", i)
			entries = append(entries, db.CoveredEntry{Hash: h, Fee: "10", Cut: "1"})
			failures = append(failures, h+": not in my ledger")
		}
		many := model.SpmlPayout{Node: "node_0", Cumulative: "1000", PendingCovered: db.EncodeCovered(entries)}
		got, _, note := reconcileRefusal(many, failures)
		if got.Cumulative != "750" {
			t.Fatalf("cumulative %s, want 750", got.Cumulative)
		}
		if !strings.Contains(note, "un-accrued 250 from") || !strings.Contains(note, "x19] and 5 more") || strings.Contains(note, "x20") {
			t.Fatalf("note %q: want the amount, the first %d hashes and a count of the rest", note, unaccruedHashesLogged)
		}
	})

	t.Run("nothing un-accrued -> zero cut drop, never nil", func(t *testing.T) {
		if _, cutDrop, _ := reconcileRefusal(st, []string{"h1: audit still pending"}); cutDrop == nil || cutDrop.Sign() != 0 {
			t.Fatalf("cutDrop = %v, want 0", cutDrop)
		}
	})

	t.Run("unexplained refusal leaves everything pending", func(t *testing.T) {
		got, _, note := reconcileRefusal(st, []string{"h1: duplicated in covered[]", "cumulative 5 not above already-issued 9"})
		if note != "" || got != st {
			t.Fatalf("got %+v note %q, want untouched", got, note)
		}
	})

	t.Run("audit still pending: transient, nothing dropped or un-accrued", func(t *testing.T) {
		got, _, note := reconcileRefusal(st, []string{"h1: audit still pending"})
		if note != "" || got != st {
			t.Fatalf("got %+v note %q, want untouched", got, note)
		}
	})

	t.Run("REJECT or misattributed on the spml's side: un-accrue like lost", func(t *testing.T) {
		got, _, note := reconcileRefusal(st, []string{
			"h1: verdict REJECT is not payable",
			"h2: attributed to node_1, not node_0",
		})
		if note == "" || got.Cumulative != "700" || got.Invoiced {
			t.Fatalf("got %+v note %q, want cumulative 700", got, note)
		}
		if rem := coveredHashes(decodeCovered(got.PendingCovered)); len(rem) != 2 || rem[0] != "h3" {
			t.Fatalf("remaining = %v", rem)
		}
	})

	t.Run("per-hash amount mismatch: un-accrue that hash only", func(t *testing.T) {
		got, _, note := reconcileRefusal(st, []string{"h2: amount mismatch (got 200, expected 180)"})
		if note == "" || got.Cumulative != "800" || got.Invoiced {
			t.Fatalf("got %+v note %q, want cumulative 800", got, note)
		}
		if rem := coveredHashes(decodeCovered(got.PendingCovered)); len(rem) != 3 || rem[0] != "h1" || rem[1] != "h3" {
			t.Fatalf("remaining = %v, want [h1 h3 h4]", rem)
		}
	})

	t.Run("landed invoice: drop hashes, keep cumulative", func(t *testing.T) {
		got, _, note := reconcileRefusal(st, []string{
			"h1: already covered by an earlier voucher",
			"h2: already covered by an earlier voucher",
		})
		if note == "" || got.Cumulative != "1000" || got.Invoiced {
			t.Fatalf("got %+v note %q", got, note)
		}
		if rem := coveredHashes(decodeCovered(got.PendingCovered)); len(rem) != 2 || rem[0] != "h3" || rem[1] != "h4" {
			t.Fatalf("remaining = %v, want [h3 h4] in order", rem)
		}
	})

	t.Run("lost by the spml: drop hash AND un-accrue its fee", func(t *testing.T) {
		got, _, note := reconcileRefusal(st, []string{"h3: not in my ledger (never verified here)"})
		if note == "" || got.Cumulative != "700" || got.Invoiced {
			t.Fatalf("got %+v note %q, want cumulative 700", got, note)
		}
		if rem := coveredHashes(decodeCovered(got.PendingCovered)); len(rem) != 3 || rem[2] != "h4" {
			t.Fatalf("remaining = %v", rem)
		}
	})

	t.Run("everything accounted for -> invoiced, nothing to ask", func(t *testing.T) {
		got, _, _ := reconcileRefusal(st, []string{
			"h1: already covered by an earlier voucher",
			"h2: already covered by an earlier voucher",
			"h3: not in my ledger",
			"h4: not in my ledger",
		})
		if !got.Invoiced || got.Cumulative != "300" || len(decodeCovered(got.PendingCovered)) != 0 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("lost hash stored without a fee is kept for an operator", func(t *testing.T) {
		old := model.SpmlPayout{Node: "node_0", Cumulative: "1000", PendingCovered: `["h1","h2"]`}
		got, _, note := reconcileRefusal(old, []string{"h1: not in my ledger"})
		if got.Cumulative != "1000" || len(decodeCovered(got.PendingCovered)) != 2 || !strings.Contains(note, "operator") {
			t.Fatalf("got %+v note %q", got, note)
		}
	})
}

// A REJECT'd or audit-lost request settles but must not be invoiced: the
// spml refuses the hash and the whole invoice with it, wedging the node.
// The spml's amount check refuses a hash whose entry has no token counts as
// "<hash>: no token data recorded". That line matched none of the un-accrue
// prefixes, so the hash stayed pending and was refused again every cycle,
// with every later hash of the node's chunk behind it. The spml says it only
// of a final entry; a request still in flight reads "audit still pending",
// which must go on leaving the row untouched, as must the whole-invoice
// refusal of a pool seen withdrawn.
func TestReconcileRefusalNoTokenData(t *testing.T) {
	pending := db.EncodeCovered([]db.CoveredEntry{
		{Hash: "h1", Fee: "100", Cut: "10"}, {Hash: "h2", Fee: "200", Cut: "20"}, {Hash: "h3", Fee: "300", Cut: "30"},
	})
	st := model.SpmlPayout{Node: "node_0", Cumulative: "600", PendingCovered: pending}

	got, cutDrop, note := reconcileRefusal(st, []string{"h2: no token data recorded"})
	if got.Cumulative != "400" || cutDrop.String() != "20" {
		t.Fatalf("cumulative %s cutDrop %s note %q; want 400 / 20", got.Cumulative, cutDrop, note)
	}
	left, err := db.DecodeCovered(got.PendingCovered)
	if err != nil || len(left) != 2 || left[0].Hash != "h1" || left[1].Hash != "h3" {
		t.Fatalf("pending after = %v (%v); want h1, h3", left, err)
	}
	if !strings.Contains(note, "un-accrued 200 from the node's cumulative for [h2]") {
		t.Fatalf("note %q does not name the write-off", note)
	}

	for _, transient := range []string{
		"h2: audit still pending",
		"the pool's on-chain deposited fell from 140 at block 7 to 0 at block 9, which is how a pool withdrawal shows, and that forgives every voucher not redeemed by then. The ledger still carries them, so nothing is signed or re-signed until the operator has checked the chain, rebased the ledger and cleared the latch (POST /payout/pool-withdrawn/clear)",
		"the pool's on-chain deposited read 0 at block 8, below the highest seen; nothing is signed until the next reading confirms or drops that (retry next cycle)",
	} {
		got, cutDrop, note := reconcileRefusal(st, []string{transient})
		if note != "" || got.Cumulative != "600" || got.PendingCovered != pending || cutDrop.Sign() != 0 {
			t.Fatalf("%q changed the row: cumulative %s note %q", transient, got.Cumulative, note)
		}
	}
}

func TestPayableFeeSkipsRejectLostAndUnattributed(t *testing.T) {
	cases := []struct {
		name    string
		req     model.Request
		payable bool
		reason  string
	}{
		{"pass", model.Request{Fee: "4600", Node: "node_0", Verdict: constant.SpmlVerdictPass}, true, ""},
		{"unverified", model.Request{Fee: "4600", Node: "node_0", Verdict: "UNVERIFIED"}, true, ""},
		{"no verdict", model.Request{Fee: "4600", Node: "node_0"}, true, ""},
		{"reject", model.Request{Fee: "6000", Node: "node_0", Verdict: constant.SpmlVerdictReject}, false, "REJECT"},
		{"lost", model.Request{Fee: "6000", Node: "node_0", Verdict: constant.SpmlVerdictUnverifiedLost}, false, "lost"},
		{"void", model.Request{Fee: "6000", Node: "node_0", Verdict: constant.SpmlVerdictVoid}, false, "VOID"},
		{"no node", model.Request{Fee: "4600", Verdict: constant.SpmlVerdictPass}, false, "no node attribution"},
		{"bad fee", model.Request{Fee: "x", Node: "node_0"}, false, "unparseable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fee, why := db.PayableFee(&tc.req)
			if (fee != nil) != tc.payable {
				t.Fatalf("payable=%v, want %v (%s)", fee != nil, tc.payable, why)
			}
			if tc.payable && fee.String() != tc.req.Fee {
				t.Fatalf("fee %s", fee)
			}
			if !tc.payable && !strings.Contains(why, tc.reason) {
				t.Fatalf("reason %q lacks %q", why, tc.reason)
			}
		})
	}
}

// The node share and the cut must always sum to the fee: the pool holds
// exactly the fee. 10% of 1000 is 100/900; 10% of 7 rounds down to 0/7.
func TestSplitFeeSumsToFee(t *testing.T) {
	for _, tc := range []struct{ fee, bps, node, cut int64 }{
		{1000, 1000, 900, 100},
		{7, 1000, 7, 0},
		{45000, 0, 45000, 0},
		{1000, 10000, 0, 1000},
	} {
		node, cut := db.SplitFee(big.NewInt(tc.fee), tc.bps)
		if node.Int64() != tc.node || cut.Int64() != tc.cut {
			t.Fatalf("SplitFee(%d, %d) = %s/%s, want %d/%d", tc.fee, tc.bps, node, cut, tc.node, tc.cut)
		}
		if new(big.Int).Add(node, cut).Int64() != tc.fee {
			t.Fatalf("SplitFee(%d, %d) does not sum to the fee", tc.fee, tc.bps)
		}
	}
}

// A payee is listed once per address, never without a usable address, and a
// failed listing marks the payees for a sweep.
func TestListSpmlPayee(t *testing.T) {
	const payee = "0x00000000000000000000000000000000000000aa"
	var calls []common.Address
	fail := true
	c := &Ctrl{logger: testLogger()}
	c.spmlPayeesSwept.Store(true)
	c.ensureSpmlNode = func(_ context.Context, node common.Address) (bool, error) {
		calls = append(calls, node)
		if fail {
			return false, errors.New("rpc down")
		}
		return true, nil
	}
	ctx := context.Background()
	c.listSpmlPayee(ctx, "node_2", nil)                       // no voucher
	c.listSpmlPayee(ctx, "node_1", &voucherRef{Node: "nope"}) // unusable
	c.listSpmlPayee(ctx, "node_0", &voucherRef{Node: payee})  // fails
	if c.spmlPayeesSwept.Load() {
		t.Fatal("a failed listing must schedule a sweep")
	}
	fail = false
	c.listSpmlPayee(ctx, "node_0", &voucherRef{Node: payee}) // retried
	c.listSpmlPayee(ctx, "node_0", &voucherRef{Node: payee}) // cached
	if len(calls) != 2 || calls[0] != common.HexToAddress(payee) {
		t.Fatalf("chain asked %v, want the payee twice (one failure, one success)", calls)
	}
}

// Review item 1 (PR #547, 2026-12-02): a payee whose listing failed after its
// voucher was issued is retried on the next round even if the node never gets
// another request — and after a restart, which forgets the failure. The sweep
// lists only this provider's payees, skips the cut, and stops once all are listed.
func TestSweepSpmlPayeesRetriesWithoutTraffic(t *testing.T) {
	const (
		provider = "0x00000000000000000000000000000000000000f1"
		payee    = "0x00000000000000000000000000000000000000aa"
		other    = "0x00000000000000000000000000000000000000bb"
	)
	var fetches int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		if r.Header.Get("ZG-Body-Sig") == "" {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"signer":"0x1","nodes":{
			"node_0":{"cumulative":10,"voucher":{"node":"` + payee + `","provider":"` + provider + `"}},
			"node_x":{"cumulative":10,"voucher":{"node":"` + other + `","provider":"0x00000000000000000000000000000000000000f2"}},
			"__verifier__":{"cumulative":1,"voucher":{"node":"` + other + `","provider":"` + provider + `"}},
			"node_9":{"cumulative":0,"voucher":null}}}`))
	}))
	defer srv.Close()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c := &Ctrl{logger: testLogger(), httpClient: srv.Client(), spmlVerifierURL: srv.URL,
		teeService: &tee.TeeService{ProviderSigner: priv},
		contract:   &providercontract.ProviderContract{ProviderAddress: provider}}
	var calls []common.Address
	fail := true
	c.ensureSpmlNode = func(_ context.Context, node common.Address) (bool, error) {
		calls = append(calls, node)
		if fail {
			return false, errors.New("rpc down")
		}
		return true, nil
	}
	ctx := context.Background()
	round := func() { // what invoiceSpml does first every round
		if !c.spmlPayeesSwept.Load() {
			c.sweepSpmlPayees(ctx)
		}
	}
	round() // fresh process: sweep, listing fails
	fail = false
	round() // next round, no traffic: swept again, listed
	round() // all listed: no more fetches
	if fetches != 2 || !c.spmlPayeesSwept.Load() {
		t.Fatalf("fetches=%d swept=%v, want 2 / true", fetches, c.spmlPayeesSwept.Load())
	}
	if len(calls) != 2 || calls[0] != common.HexToAddress(payee) || calls[1] != common.HexToAddress(payee) {
		t.Fatalf("chain asked %v, want only this provider's node payee, twice", calls)
	}
}

// Review items 3 and 4 (PR #547, 2026-12-02): entries are invoiced at the rate
// they were accrued at, and a request never holds more than
// spmlInvoiceMaxHashes hashes; a node's chunk carries the cumulative of just
// the hashes it covers.
func TestBuildInvoiceBatches(t *testing.T) {
	defer func(n int) { spmlInvoiceMaxHashes = n }(spmlInvoiceMaxHashes)
	spmlInvoiceMaxHashes = 2
	c := &Ctrl{logger: testLogger(), spmlVerifierCutBps: 0,
		contract: &providercontract.ProviderContract{ProviderAddress: "0xp"}}
	e := func(h, fee, bps string) db.CoveredEntry {
		return db.CoveredEntry{Hash: h, Fee: fee, Cut: "0", Bps: bps}
	}
	states := map[string]model.SpmlPayout{
		// earned at 10%, then the rate went to 0 with these still pending
		"a":                   {Node: "a", Cumulative: "1000", Epoch: 3, PendingCovered: db.EncodeCovered([]db.CoveredEntry{e("a1", "90", "1000"), e("a2", "90", "1000"), e("a3", "90", "1000"), e("a4", "100", "")})},
		"b":                   {Node: "b", Cumulative: "500", Epoch: 5, PendingCovered: db.EncodeCovered([]db.CoveredEntry{e("b1", "100", "0")})},
		"c":                   {Node: "c", Cumulative: "70", Epoch: 9, PendingCovered: db.EncodeCovered([]db.CoveredEntry{e("c1", "70", "0")})},
		"d":                   {Node: "d", Cumulative: "5", Invoiced: true, PendingCovered: "[]"},
		model.VerifierCutNode: {Node: model.VerifierCutNode, Cumulative: "30", PendingCovered: "[]"},
	}
	got := c.buildInvoiceBatches(states)
	type flat struct {
		bps   int64
		epoch int64
		items []invoiceItem
	}
	var have []flat
	for _, r := range got {
		have = append(have, flat{r.CutBps, r.Epoch, r.Invoices})
	}
	want := []flat{
		// a: first two 10% entries; cumulative = 1000 - 90 - 100
		{1000, 3, []invoiceItem{{NodeID: "a", Cumulative: "810", Covered: []string{"a1", "a2"}, Fees: []string{"90", "90"}}}},
		{0, 9, []invoiceItem{
			{NodeID: "b", Cumulative: "500", Covered: []string{"b1"}, Fees: []string{"100"}},
			{NodeID: "c", Cumulative: "70", Covered: []string{"c1"}, Fees: []string{"70"}},
		}},
	}
	if !reflect.DeepEqual(have, want) {
		t.Fatalf("batches\n got %+v\nwant %+v", have, want)
	}

	// After a's first chunk is acknowledged, the rest goes at its own rates.
	states["a"] = model.SpmlPayout{Node: "a", Cumulative: "1000", PendingCovered: db.EncodeCovered([]db.CoveredEntry{e("a3", "90", "1000"), e("a4", "100", "")})}
	item, bps, err := nodeChunk(states["a"], decodeCovered(states["a"].PendingCovered), 0, 2)
	if err != nil || bps != 1000 || item.Cumulative != "900" || !reflect.DeepEqual(item.Covered, []string{"a3"}) {
		t.Fatalf("a's second chunk = %+v bps %d err %v, want a3 at 1000 bps, cumulative 900", item, bps, err)
	}
	item, bps, err = nodeChunk(states["a"], decodeCovered(states["a"].PendingCovered)[1:], 0, 2)
	if err != nil || bps != 0 || item.Cumulative != "1000" {
		t.Fatalf("a's legacy entry = %+v bps %d err %v, want the configured rate", item, bps, err)
	}
}

// Review item 2 (PR #547, 2026-12-02): the cut voucher only covers requests the
// spml has accepted — the cut of every hash still pending on any node is held
// back — and an entry whose cut is unknown holds back everything.
func TestAcceptedCut(t *testing.T) {
	states := map[string]model.SpmlPayout{
		model.VerifierCutNode: {Node: model.VerifierCutNode, Cumulative: "150"},
		"n0":                  {Node: "n0", PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h1", Fee: "900", Cut: "100"}})},
		"n1":                  {Node: "n1", PendingCovered: "[]", Invoiced: true},
	}
	accepted, held, err := acceptedCut(states)
	if err != nil || accepted.String() != "50" || held.String() != "100" {
		t.Fatalf("accepted %v held %v err %v, want 50 / 100", accepted, held, err)
	}
	states["n1"] = model.SpmlPayout{Node: "n1", PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h2", Fee: "1"}})}
	if _, _, err := acceptedCut(states); err == nil {
		t.Fatal("an entry without a stored cut must hold the cut back")
	}
}

// Owner lowered the on-chain cut cap below the rate pending entries were
// earned at: the spml refuses them at that rate forever, so they are re-split
// at the cap and the cut difference moves to the node (independent review of
// 9e9c3f66, 2026-12-04).
func TestResplitAboveCap(t *testing.T) {
	st := model.SpmlPayout{Node: "n", Cumulative: "1000", PendingCovered: db.EncodeCovered([]db.CoveredEntry{
		{Hash: "h1", Fee: "950", Cut: "50", Bps: "500"}, // gross 1000 at 5%
		{Hash: "h2", Fee: "50", Cut: "0", Bps: "0"},     // already at the cap
		{Hash: "h3", Bps: "500"},                        // no fee stored: operator
	})}
	refusal := []string{"cut_bps 500 exceeds on-chain cut cap 100"}
	got, cutDrop, note := resplitAboveCap(st, refusal, 0)
	// gross 1000 at 1%: node 990, cut 10 -> 40 moves from the cut row to the node
	if note == "" || got.Cumulative != "1040" || cutDrop.String() != "40" {
		t.Fatalf("got cumulative %s cutDrop %s note %q; want 1040 / 40", got.Cumulative, cutDrop, note)
	}
	want := []db.CoveredEntry{{Hash: "h1", Fee: "990", Cut: "10", Bps: "100"}, {Hash: "h2", Fee: "50", Cut: "0", Bps: "0"}, {Hash: "h3", Bps: "500"}}
	if e := decodeCovered(got.PendingCovered); !reflect.DeepEqual(e, want) {
		t.Fatalf("entries %+v, want %+v", e, want)
	}
	if _, _, note := resplitAboveCap(st, []string{"h1: audit still pending"}, 0); note != "" {
		t.Fatalf("not a cap refusal, got note %q", note)
	}
}

func TestBuildInvoiceBatchesCapsNodes(t *testing.T) {
	defer func(n int) { spmlInvoiceMaxNodes = n }(spmlInvoiceMaxNodes)
	spmlInvoiceMaxNodes = 2
	c := &Ctrl{logger: testLogger(), contract: &providercontract.ProviderContract{ProviderAddress: "0xp"}}
	states := map[string]model.SpmlPayout{}
	for _, n := range []string{"a", "b", "c"} {
		states[n] = model.SpmlPayout{Node: n, Cumulative: "1", PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: n + "1", Fee: "1", Cut: "0", Bps: "0"}})}
	}
	if got := c.buildInvoiceBatches(states); len(got) != 2 || len(got[0].Invoices) != 2 || len(got[1].Invoices) != 1 {
		t.Fatalf("batches %+v, want 2 nodes then 1", got)
	}
}

// Re-review of 54092714 (PR #547, 2026-12-07), finding 2: an entry stored
// without its cut rate is invoiced at the rate its fee/cut split was made at,
// not at whatever is configured now.
func TestEntryBpsRecoversStoredSplit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		e              db.CoveredEntry
		config, prefer int64
		want           int64
		wantErr        bool
	}{
		{"stored rate wins", db.CoveredEntry{Hash: "h", Fee: "90", Cut: "10", Bps: "500"}, 0, 0, 500, false},
		{"old 90/10 split, rate now 0", db.CoveredEntry{Hash: "h", Fee: "90", Cut: "10"}, 0, 0, 1000, false},
		{"old 100/0 split, rate now 10%", db.CoveredEntry{Hash: "h", Fee: "100", Cut: "0"}, 1000, 1000, 0, false},
		{"configured rate still fits", db.CoveredEntry{Hash: "h", Fee: "90", Cut: "10"}, 1000, 1000, 1000, false},
		{"small fee: several rates fit, the chunk's is kept", db.CoveredEntry{Hash: "h", Fee: "14", Cut: "1"}, 0, 1000, 1000, false},
		{"small fee, no hint: smallest fitting rate", db.CoveredEntry{Hash: "h", Fee: "14", Cut: "1"}, 0, 0, 667, false},
		{"zero fee fits any rate", db.CoveredEntry{Hash: "h", Fee: "0", Cut: "0"}, 300, 300, 300, false},
		{"no cut stored: configured rate, as before", db.CoveredEntry{Hash: "h", Fee: "90"}, 250, 1000, 250, false},
		{"a split no whole rate gives: left for an operator", db.CoveredEntry{Hash: "h", Fee: "999999", Cut: "1"}, 0, 0, 0, true},
	} {
		got, err := entryBps(tc.e, tc.config, tc.prefer)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%s: got %d, %v; want %d (error %v)", tc.name, got, err, tc.want, tc.wantErr)
		}
		if err == nil && tc.e.Cut != "" && tc.e.Bps == "" {
			fee, cut, _ := storedSplit(tc.e)
			if _, c := db.SplitFee(new(big.Int).Add(fee, cut), got); c.Cmp(cut) != 0 {
				t.Errorf("%s: rate %d does not reproduce the stored split", tc.name, got)
			}
		}
	}

	// A node whose entries all predate the stored rate goes out as one chunk
	// at their own rate, with the fees it earned.
	st := model.SpmlPayout{Node: "n", Cumulative: "914"}
	item, bps, err := nodeChunk(st, []db.CoveredEntry{{Hash: "h1", Fee: "900", Cut: "100"}, {Hash: "h2", Fee: "14", Cut: "1"}}, 0, 10)
	if err != nil || bps != 1000 || item.Cumulative != "914" || !reflect.DeepEqual(item.Fees, []string{"900", "14"}) {
		t.Fatalf("chunk %+v at %d bps, %v; want both entries at 1000 bps", item, bps, err)
	}
}

// An amount mismatch on an entry stored with neither rate nor cut may come
// from the rate the broker guessed, so the earned fee is not written off.
func TestReconcileRefusalKeepsMismatchOfUnknownRate(t *testing.T) {
	st := model.SpmlPayout{Node: "n", Cumulative: "290", PendingCovered: db.EncodeCovered([]db.CoveredEntry{
		{Hash: "h1", Fee: "90"},                      // rate unknown
		{Hash: "h2", Fee: "100", Cut: "0", Bps: "0"}, // rate known: a real disagreement
		{Hash: "h3", Fee: "100"},                     // rate unknown, but lost for good
	})}
	got, cutDrop, note := reconcileRefusal(st, []string{
		"h1: amount mismatch (got 90, expected 100)",
		"h2: amount mismatch (got 100, expected 80)",
		"h3: not in my ledger",
	})
	if got.Cumulative != "90" || cutDrop.Sign() != 0 || got.Invoiced || !strings.Contains(note, "operator action needed") {
		t.Fatalf("got cumulative %s cutDrop %s invoiced %v note %q; want 90 with h1 kept", got.Cumulative, cutDrop, got.Invoiced, note)
	}
	if e := decodeCovered(got.PendingCovered); !reflect.DeepEqual(e, []db.CoveredEntry{{Hash: "h1", Fee: "90"}}) {
		t.Fatalf("pending %+v, want only h1", e)
	}
}
