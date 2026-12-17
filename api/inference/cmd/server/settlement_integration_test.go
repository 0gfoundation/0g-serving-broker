//go:build integration

package server

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	brokerlog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	cfg "github.com/0glabs/0g-serving-broker/inference/config"
	database "github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/internal/instancetest"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// settlementHarness is one chatbot provider on a fake chain, with its own
// database, that a test can start as many times as it needs.
type settlementHarness struct {
	chain    *instancetest.Chain
	provider common.Address
	db       *database.DB
	start    func() *instance
}

// newSettlementHarness has started the provider once, which registers its
// service and syncs the accounts of users, and has shut it down again.
func newSettlementHarness(t *testing.T, name string, users ...common.Address) *settlementHarness {
	t.Helper()
	chain := instancetest.NewChain(t)
	wallet, provider := newKey(t)
	for _, user := range users {
		chain.SetAccount(user, provider, new(big.Int).Mul(big.NewInt(10), oneZG))
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","model":"m","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
	}))
	t.Cleanup(upstream.Close)

	path := filepath.Join(t.TempDir(), name+".yaml")
	writeFile(t, path, providerYAML(chain, wallet, "https://"+name+".provider.test", upstream.URL, "chatbot", "m", chatOutputPrice)+
		"userUsageStats:\n  enabled: true\n")
	t.Setenv("DATABASE_DSN", sharedDSN)
	config, err := cfg.LoadInstanceConfig(path, name)
	if err != nil {
		t.Fatal(err)
	}
	teeKey, teeAddr := newKey(t)
	logger, err := brokerlog.GetLogger(&commonconfig.LoggerConfig{Format: "text", Level: "info"})
	if err != nil {
		t.Fatal(err)
	}
	h := &settlementHarness{chain: chain, provider: provider, start: func() *instance {
		return startInstance(context.Background(), name, config, &tee.TeeService{ProviderSigner: teeKey, Address: teeAddr}, logger)
	}}
	h.start().shutdown()
	if h.db, err = database.NewDB(config); err != nil {
		t.Fatal(err)
	}
	return h
}

// addRequest stores a served, unpaid request costing one 0G.
func (h *settlementHarness) addRequest(t *testing.T, userAddress, hash string) {
	t.Helper()
	if err := h.db.CreateRequest(model.Request{
		UserAddress: userAddress, Nonce: hash, RequestHash: hash, ModelName: "m",
		InputFee: "0", OutputFee: oneZG.String(), Fee: oneZG.String(), InputCount: 10, OutputCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
}

func unsettledFee(t *testing.T, d *database.DB, userAddress string) *big.Int {
	t.Helper()
	fee, err := d.CalculateUnsettledFee(userAddress)
	if err != nil {
		t.Fatal(err)
	}
	return fee
}

// Requests stored under different letter cases of one address settle as one item
// for that wallet, in the same transaction as everyone else's.
func TestSettlementGroupsRequestsByWallet(t *testing.T) {
	_, user := newKey(t)
	_, other := newKey(t)
	h := newSettlementHarness(t, "grouping", user, other)
	h.addRequest(t, user.Hex(), "checksummed")
	h.addRequest(t, strings.ToLower(user.Hex()), "lower")
	h.addRequest(t, other.Hex(), "other")

	h.start().shutdown()

	settlements := h.chain.Settlements()
	if len(settlements) != 1 || len(settlements[0].Items) != 2 {
		t.Fatalf("settlements = %+v, want one transaction with one item per wallet", settlements)
	}
	want := map[common.Address]*big.Int{user: new(big.Int).Mul(big.NewInt(2), oneZG), other: oneZG}
	for _, item := range settlements[0].Items {
		if want[item.User] == nil || item.TotalFee.Cmp(want[item.User]) != 0 {
			t.Errorf("settled %s for %s, want %v", item.TotalFee, item.User, want[item.User])
		}
	}
	for _, u := range []common.Address{user, other} {
		if fee := unsettledFee(t, h.db, u.Hex()); fee.Sign() != 0 {
			t.Errorf("%s still owes %s after settlement", u, fee)
		}
	}
	// The per-wallet usage is one row per wallet as well.
	stats, _, err := h.db.ListUserDailyStat(time.Now().UTC().Format(time.DateOnly), 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[common.Address]int64{}
	for _, s := range stats {
		counts[common.HexToAddress(s.UserAddress)] += s.RequestCount
	}
	if len(stats) != 2 || counts[user] != 2 || counts[other] != 1 {
		t.Errorf("per-wallet usage = %+v, want 2 requests for %s and 1 for %s", stats, user, other)
	}
}

// Whatever case a session token writes the address in, requests are stored in
// checksummed form, and a user whose earlier rows are in another case keeps
// their account, their unsettled fees and one settlement for all of them.
func TestSessionAddressCaseIsOneUser(t *testing.T) {
	key, user := newKey(t)
	h := newSettlementHarness(t, "session", user)
	lower := strings.ToLower(user.Hex())
	h.addRequest(t, lower, "earlier")

	// Keep the earlier row out of this start's settlement: it is for the next one.
	h.chain.SetServiceAcknowledged(h.provider, false)
	inst := h.start()
	h.chain.SetServiceAcknowledged(h.provider, true)

	do := func(method, path, body, auth string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		inst.engine.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w
	}
	const chat = `{"model":"m","messages":[{"role":"user","content":"Hi"}],"stream":false}`
	auth := authHeaderAs(t, key, lower, h.provider)
	do(http.MethodPost, "/v1/proxy/chat/completions", chat, auth)
	do(http.MethodPost, "/v1/proxy/chat/completions", chat, auth) // from the session cache

	// Each chat is two completion tokens at half a 0G.
	var resp struct {
		UnsettledFee string `json:"unsettledFee"`
	}
	w := do(http.MethodGet, "/v1/user/"+lower+"/unsettledfee", "", auth)
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	total := new(big.Int).Mul(big.NewInt(3), oneZG)
	if resp.UnsettledFee != total.String() {
		t.Errorf("unsettled fee = %s, want %s with the earlier row counted", resp.UnsettledFee, total)
	}
	inst.shutdown()

	rows := unprocessedRequests(t, h.db, user)
	if len(rows) != 3 {
		t.Fatalf("%d unpaid requests, want 3: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.RequestHash != "earlier" && r.UserAddress != user.Hex() {
			t.Errorf("request stored for %q, want %q", r.UserAddress, user.Hex())
		}
	}
	accounts, err := h.db.ListUserAccount()
	if err != nil || len(accounts) != 1 {
		t.Errorf("accounts = %+v (%v), want the one existing account", accounts, err)
	}

	h.start().shutdown()
	settlements := h.chain.Settlements()
	if len(settlements) != 1 || len(settlements[0].Items) != 1 || settlements[0].Items[0].TotalFee.Cmp(total) != 0 {
		t.Fatalf("settlements = %+v, want one item of %s", settlements, total)
	}
}

// A service update resets the owner's acknowledgement. A broker that starts
// before it is renewed keeps the unpaid requests, and settles them afterwards.
func TestStartupSettlementWaitsForAcknowledgement(t *testing.T) {
	_, user := newKey(t)
	h := newSettlementHarness(t, "startup", user)
	h.addRequest(t, user.Hex(), "served")

	h.chain.SetServiceAcknowledged(h.provider, false)
	h.start().shutdown()
	if n := len(h.chain.Settlements()); n != 0 {
		t.Fatalf("%d settlements sent while not acknowledged", n)
	}
	if fee := unsettledFee(t, h.db, user.Hex()); fee.Cmp(oneZG) != 0 {
		t.Fatalf("unsettled fee = %s while not acknowledged, want %s", fee, oneZG)
	}
	// The unpaid fees do not make the periodic balance check start rounds meanwhile.
	atRisk, err := h.db.ListUsersWithUnsettledFees(&model.UserListOptions{MinUnsettledFee: model.PtrOf(int64(0))})
	if err != nil || len(atRisk) != 0 {
		t.Errorf("users the balance check would settle for = %+v (%v), want none", atRisk, err)
	}

	h.chain.SetServiceAcknowledged(h.provider, true)
	h.start().shutdown()
	settlements := h.chain.Settlements()
	if len(settlements) != 1 || len(settlements[0].Items) != 1 || settlements[0].Items[0].TotalFee.Cmp(oneZG) != 0 {
		t.Fatalf("settlements = %+v after the acknowledgement, want one item of %s", settlements, oneZG)
	}
	if fee := unsettledFee(t, h.db, user.Hex()); fee.Sign() != 0 {
		t.Errorf("unsettled fee = %s after settlement, want 0", fee)
	}
}
