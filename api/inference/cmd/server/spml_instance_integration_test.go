//go:build integration

package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	brokerlog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	cfg "github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	database "github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/internal/instancetest"
)

// clientConn is a client's side of a response: connected, or already closed.
type clientConn struct {
	*httptest.ResponseRecorder
	closed bool
}

func (c clientConn) CloseNotify() <-chan bool {
	ch := make(chan bool, 1)
	if c.closed {
		ch <- true
	}
	return ch
}

func (c clientConn) Write(b []byte) (int, error) {
	if c.closed {
		return 0, syscall.EPIPE
	}
	return c.ResponseRecorder.Write(b)
}

func (c clientConn) WriteString(s string) (int, error) { return c.Write([]byte(s)) }

// A spml provider started from its config file, serving a stream over the whole
// path: the payout tables exist, the spml is reached on its pinned self-signed
// certificate, it gets the body signed by the TEE key and the request hash, and
// the verdict, node and full usage it answers with are on the request's row,
// with and without a client still there to read the stream.
func TestSPMLInstanceServesAndBillsAStream(t *testing.T) {
	teeKey, teeAddr := newKey(t)
	verdictKey, verdictAddr := newKey(t)

	var served atomic.Int32
	spml := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"signer":"0x1","nodes":{}}`)) // the voucher list
			return
		}
		body, _ := io.ReadAll(r.Body)
		sig, err := hexutil.Decode(r.Header.Get("ZG-Body-Sig"))
		if err != nil || len(sig) != 65 {
			http.Error(w, "unsigned body", http.StatusUnauthorized)
			return
		}
		sig[64] -= 27
		pub, err := crypto.SigToPub(accounts.TextHash(crypto.Keccak256(body)), sig)
		if err != nil || crypto.PubkeyToAddress(*pub) != teeAddr {
			http.Error(w, "body signed by another key", http.StatusUnauthorized)
			return
		}
		hash := r.Header.Get(constant.HeaderZGRequestHash)
		vsig, err := crypto.Sign(accounts.TextHash([]byte(constant.SpmlVerdictDomain+"|"+constant.SpmlVerdictPending+"|"+hash)), verdictKey)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(constant.HeaderZGNode, "node_0")
		w.Header().Set(constant.HeaderZGVerdict, constant.SpmlVerdictPending)
		w.Header().Set(constant.HeaderZGVerdictSig, hexutil.Encode(vsig))
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":60,\"completion_tokens\":40,\"total_tokens\":100}}\n\ndata: [DONE]\n\n")
		served.Add(1)
	}))
	t.Cleanup(spml.Close)
	pin := sha256.Sum256(spml.Certificate().RawSubjectPublicKeyInfo)

	chain := instancetest.NewChain(t)
	wallet, provider := newKey(t)
	userKey, user := newKey(t)
	chain.SetAccount(user, provider, new(big.Int).Mul(big.NewInt(1000), oneZG))

	price := big.NewInt(3)
	path := filepath.Join(t.TempDir(), "spml.yaml")
	yaml := providerYAML(chain, wallet, "https://spml.provider.test", spml.URL, "chatbot", "m", price)
	yaml = strings.Replace(yaml, "service:\n", "service:\n  providerType: \"spml\"\n  verifiability: \"TeeML\"\n", 1)
	writeFile(t, path, yaml+fmt.Sprintf(`spml:
  verifierUrl: %q
  verifierAddress: %q
  verifierKeyPin: %q
  strictVerdict: true
  payout:
    enabled: true
`, spml.URL, verdictAddr.Hex(), hex.EncodeToString(pin[:])))
	t.Setenv("DATABASE_DSN", sharedDSN)
	config, err := cfg.LoadInstanceConfig(path, "spml")
	if err != nil {
		t.Fatal(err)
	}
	logger, err := brokerlog.GetLogger(&commonconfig.LoggerConfig{Format: "text", Level: "error"})
	if err != nil {
		t.Fatal(err)
	}
	inst := startInstance(context.Background(), "spml", config, &tee.TeeService{ProviderSigner: teeKey, Address: teeAddr}, logger)
	t.Cleanup(inst.shutdown)

	db, err := database.NewDB(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ListSpmlPayouts(); err != nil {
		t.Errorf("payout state after the start: %v", err)
	}

	connected := httptest.NewRecorder()
	for i, w := range []http.ResponseWriter{clientConn{connected, false}, clientConn{httptest.NewRecorder(), true}} {
		req := httptest.NewRequest(http.MethodPost, "/v1/proxy/chat/completions",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"Hi"}],"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader(t, userKey, provider))
		inst.engine.ServeHTTP(w, req)
		if n := int(served.Load()); n != i+1 {
			t.Fatalf("request %d: the spml has served %d; the client got %d %s", i, n, connected.Code, connected.Body)
		}
	}
	if connected.Code != http.StatusOK || !strings.Contains(connected.Body.String(), "[DONE]") {
		t.Errorf("connected client got %d %s", connected.Code, connected.Body)
	}

	rows := unprocessedRequests(t, db, user)
	if len(rows) != 2 {
		t.Fatalf("%d request rows, want 2", len(rows))
	}
	for _, r := range rows {
		if r.Fee != "120" || r.InputCount != 60 || r.OutputCount != 40 || r.Verdict != constant.SpmlVerdictPending || r.Node != "node_0" {
			t.Errorf("row: fee %s, %d+%d tokens, verdict %q, node %q; want 120, 60+40, PENDING, node_0", r.Fee, r.InputCount, r.OutputCount, r.Verdict, r.Node)
		}
	}
}
