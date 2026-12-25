//go:build integration

package ctrl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The attestation gate from the config down: a spml whose attested identity
// names another verdict signer than spml.verifierAddress gets neither its
// verdicts acted on nor an invoice, and nothing is deleted. With the configured
// signer the same round does both.
func TestAttestationGatesSettlementAndInvoices(t *testing.T) {
	for _, tc := range []struct {
		name, signer string
		blocked      bool
	}{
		{"configured signer", fxVerdict, false},
		{"another signer", "0x" + strings.Repeat("11", 20), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newOutageRig(t)
			rig.signer = tc.signer
			c := setupPayoutReviewCtrl(t, replayProvider, 0)
			c.videoJobOwnerDB = c.db

			cfg := &config.Config{}
			cfg.Spml.VerifierURL = rig.spmlURL
			cfg.Spml.VerifierAddress = fxVerdict
			cfg.Spml.Payout.Enabled = true
			cfg.Spml.Attestation = rig.cfg
			cfg.Spml.Attestation.Enabled = true
			setup := newSPMLSetup(cfg, c.teeService, c.logger)
			setup.apply(c, cfg, c.logger)
			c.hooks = setup.hooks
			for deadline := time.Now().Add(20 * time.Second); setup.attestor.current().checkedAt.IsZero(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the attestation loop did not poll")
				}
			}

			// The settlement and payout routes, on a server of their own: what is
			// under test is whether they are called.
			var checks, invoices int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet:
					_, _ = w.Write([]byte(`{"signer":"0x1","nodes":{}}`))
				case strings.HasSuffix(r.URL.Path, "/settlement/check"):
					checks++
					_ = json.NewEncoder(w).Encode(spmlCheckResponse{Results: map[string]spmlVerdictResult{}})
				default:
					invoices++
					_ = json.NewEncoder(w).Encode(invoiceResponse{OK: true, Results: []invoiceResult{{NodeID: "node_0", OK: true}}})
				}
			}))
			defer srv.Close()
			c.httpClient, c.spmlVerifierURL = srv.Client(), srv.URL

			if err := c.db.CreateRequest(model.Request{UserAddress: "0xuser", Nonce: "void", RequestHash: "void", Fee: "100", InputFee: "0", OutputFee: "100",
				OutputCount: 1, Node: "node_0", Verdict: constant.SpmlVerdictVoid}); err != nil {
				t.Fatal(err)
			}
			if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: "node_0", Cumulative: "7", Epoch: 1,
				PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h", Fee: "7", Cut: "0", Bps: "0"}})}); err != nil {
				t.Fatal(err)
			}

			if blocked, why := c.SettlementBlocked(); blocked != tc.blocked || tc.blocked && !strings.Contains(why, "verdict_key") {
				t.Errorf("settlement blocked = %v (%s), want %v", blocked, why, tc.blocked)
			}
			if err := c.SettleFeesWithTEE(context.Background()); err != nil {
				t.Fatal(err)
			}
			c.settleSpmlPayout(context.Background()) // the invoice path has its own gate
			rows, err := c.db.GetRequestsByHashes([]string{"void"})
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if tc.blocked {
				want = 0
			}
			if checks != want || invoices != want || len(rows) != 1-want {
				t.Errorf("%d settlement checks, %d invoices, %d rows left; want %d, %d, %d", checks, invoices, len(rows), want, want, 1-want)
			}
		})
	}
}
