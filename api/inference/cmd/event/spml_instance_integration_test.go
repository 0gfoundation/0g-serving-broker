//go:build integration

package event

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	brokerlog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/contract"
	database "github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/internal/instancetest"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The event process of a spml provider, built from its config file.
//
// First round: of four requests only the audited one is settled. The VOID one
// and the one whose audit record is gone past spml.pendingMaxAgeSeconds are
// deleted unsettled, the one the check does not answer for waits (strict mode).
// The settled fee is credited to the node, less the cut, and invoiced.
//
// Then a settlement whose send got no answer, though the chain mined it: it is
// neither sent again nor credited until reconciliation has confirmed it, and
// then it is credited once.
func TestSPMLInstanceSettlesCreditsAndRecovers(t *testing.T) {
	verdictKey, verdictAddr := newKey(t)
	verdicts := map[string]string{"paid": constant.SpmlVerdictPass, "void": constant.SpmlVerdictVoid,
		"aged": constant.SpmlVerdictUnknown, "late": constant.SpmlVerdictPass} // "unanswered" is left out
	var mu sync.Mutex
	invoiced := map[string]string{} // hash -> the node share it was invoiced at
	spml := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"signer":"0x1","nodes":{}}`)) // the voucher list
			return
		}
		var body struct {
			Hashes   []string `json:"request_hashes"`
			Invoices []struct {
				NodeID  string   `json:"node_id"`
				Covered []string `json:"covered"`
				Fees    []string `json:"fees"`
			} `json:"invoices"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/settlement/check") {
			results := map[string]map[string]string{}
			for _, h := range body.Hashes {
				v, ok := verdicts[h]
				if !ok {
					continue
				}
				sig, err := crypto.Sign(accounts.TextHash([]byte(constant.SpmlVerdictDomain+"|"+v+"|"+h)), verdictKey)
				if err != nil {
					t.Error(err)
				}
				results[h] = map[string]string{"verdict": v, "sig": hexutil.Encode(sig)}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
			return
		}
		results := []map[string]any{}
		mu.Lock()
		for _, inv := range body.Invoices {
			for i, h := range inv.Covered {
				invoiced[h] = inv.Fees[i]
			}
			results = append(results, map[string]any{"node_id": inv.NodeID, "ok": true})
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "results": results, "cut": map[string]any{"ok": true}})
	}))
	t.Cleanup(spml.Close)

	chain := instancetest.NewChain(t)
	key, wallet := newKey(t)
	_, user := newKey(t)
	path := filepath.Join(t.TempDir(), "spml.yaml")
	yaml := eventYAML(chain, key, "https://spml.provider.test", "chatbot", common.HexToAddress("0xff"), zg(100))
	yaml = strings.Replace(yaml, "service:\n", "service:\n  providerType: \"spml\"\n  verifiability: \"TeeML\"\n", 1)
	writeFile(t, path, yaml+fmt.Sprintf(`spml:
  verifierUrl: %q
  verifierAddress: %q
  strictVerdict: true
  pendingMaxAgeSeconds: 3600
  payout:
    enabled: true
    verifierCutBps: 1000
`, spml.URL, verdictAddr.Hex()))
	t.Setenv("DATABASE_DSN", sharedDSN)
	conf, err := config.LoadInstanceConfig(path, "spml")
	if err != nil {
		t.Fatal(err)
	}

	// The broker's half.
	chain.SetService(contract.Service{Provider: wallet, ServiceType: "chatbot", Url: conf.Service.ServingURL, OutputPrice: zg(4), Model: "m"})
	chain.SetAccount(user, wallet, zg(1000))
	if err := database.EnsureDatabase(conf.Database.DSN); err != nil {
		t.Fatal(err)
	}
	d, err := database.NewDB(conf)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := d.MigrateSPML(); err != nil {
		t.Fatal(err)
	}
	balance := zg(1000).String()
	if err := d.CreateUserAccounts([]model.User{{User: user.Hex(), LockBalance: &balance, LastBalanceCheckTime: model.PtrOf(time.Now().UTC())}}); err != nil {
		t.Fatal(err)
	}
	fee := zg(10)
	share := new(big.Int).Sub(fee, zg(1)) // less the 10% cut
	seed := func(hash, verdict string, age time.Duration) {
		t.Helper()
		created := time.Now().Add(-age)
		if err := d.CreateRequest(model.Request{Model: model.Model{CreatedAt: &created}, UserAddress: user.Hex(), Nonce: hash, RequestHash: hash, ServiceName: "chatbot",
			InputFee: "0", OutputFee: fee.String(), Fee: fee.String(), InputCount: 10, OutputCount: 2, Node: "node_0", Verdict: verdict}); err != nil {
			t.Fatal(err)
		}
	}
	seed("paid", constant.SpmlVerdictPending, 0)
	seed("void", constant.SpmlVerdictPending, 0)
	seed("aged", constant.SpmlVerdictPending, 2*time.Hour)
	seed("unanswered", "", 0)

	row := func(hash string) *model.Request {
		t.Helper()
		rows, err := d.GetRequestsByHashes([]string{hash})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return nil
		}
		return &rows[0]
	}
	credited := func() string {
		t.Helper()
		rows, err := d.ListSpmlPayouts()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Node == "node_0" {
				return r.Cumulative
			}
		}
		return "0"
	}
	invoicedAt := func(hash string) string {
		mu.Lock()
		defer mu.Unlock()
		return invoiced[hash]
	}
	state := func() string {
		return fmt.Sprintf("settlements %+v; credited %s; late %+v; invoiced at: paid %q late %q", chain.Settlements(), credited(), row("late"), invoicedAt("paid"), invoicedAt("late"))
	}

	teeKey, teeAddr := newKey(t)
	logger, err := brokerlog.GetLogger(&commonconfig.LoggerConfig{Format: "text", Level: "error"})
	if err != nil {
		t.Fatal(err)
	}
	mgr := &captureManager{}
	addInstance(mgr, "spml", conf, &tee.TeeService{ProviderSigner: teeKey, Address: teeAddr}, logger)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, r := range mgr.runnables {
		wg.Add(1)
		go func(r manager.Runnable) {
			defer wg.Done()
			_ = r.Start(ctx)
		}(r)
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	waitFor(t, "the audited request settled and invoiced", func() bool { return row("paid") == nil && invoicedAt("paid") != "" }, state)
	if s := chain.Settlements(); len(s) != 1 || len(s[0].Items) != 1 || s[0].Items[0].TotalFee.Cmp(fee) != 0 {
		t.Fatalf("settlements %+v, want one of %s for the audited request alone", s, fee)
	}
	if got := credited(); got != share.String() || invoicedAt("paid") != got {
		t.Fatalf("credited %s, invoiced at %s, want %s", got, invoicedAt("paid"), share)
	}
	if r := row("unanswered"); r == nil {
		t.Error("the request the check did not answer for is gone, want it waiting")
	}
	for _, h := range []string{"void", "aged"} {
		if r := row(h); r != nil {
			t.Errorf("%s is still there (verdict %q), want it deleted unsettled", h, r.Verdict)
		}
	}

	chain.LoseNextSendReply()
	seed("late", constant.SpmlVerdictPending, 0)
	waitFor(t, "the second settlement", func() bool { return len(chain.Settlements()) >= 2 }, state)
	time.Sleep(3 * time.Second) // about ten settlement rounds
	if r := row("late"); len(chain.Settlements()) != 2 || r == nil || !r.Settling || credited() != share.String() {
		t.Fatalf("before the confirmation: %s; want two settlements, the row reserved and nothing credited for it", state())
	}
	chain.Mine(20)
	twice := new(big.Int).Mul(share, big.NewInt(2)).String()
	waitFor(t, "the second settlement confirmed", func() bool { return row("late") == nil }, state)
	if got := credited(); got != twice || len(chain.Settlements()) != 2 {
		t.Fatalf("after the confirmation: %s; want %s credited by two settlements", state(), twice)
	}
}
