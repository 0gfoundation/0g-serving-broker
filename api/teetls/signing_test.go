package teetls

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestRouterProof(t *testing.T) {
	l := newLab(t, false)

	v := l.cfg.Vendors["alpha"]
	v.PluginModels = []string{"tts-1"}
	l.cfg.Vendors["alpha"] = v
	l.cfg.PluginAccessEnv = "TEST_ROUTER_BEARER"
	secret := "Bearer " + strings.Repeat("x", 32)
	t.Setenv(l.cfg.PluginAccessEnv, strings.TrimPrefix(secret, "Bearer "))
	key, err := crypto.GenerateKey()
	must(t, err)
	signer := &tee.TeeService{ProviderSigner: key, Address: crypto.PubkeyToAddress(key.PublicKey)}
	handler := l.shell.WithPluginRoutes(http.NotFoundHandler(), signer)
	call := func(method, target, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	path := "/teetls/alpha/v1/audio/speech"
	raw := `{"model":"tts-1","input":"hello","voice":"alloy"}`
	if call("POST", path, "", raw).Code != 401 || call("POST", path, secret, `{"_e2ee":{}}`).Code != 400 {
		t.Fatal("auth or seal")
	}
	w := call("POST", path, secret, raw)
	if w.Code != 200 || w.Body.String() != "mock-audio" {
		t.Fatal(w.Code, w.Body.String())
	}
	target := "/teetls/signature/" + w.Header().Get("ZG-Res-Key")
	if call("GET", target, "", "").Code != 401 {
		t.Fatal("signature visible")
	}
	proof := call("GET", target, secret, "")
	data, err := io.ReadAll(proof.Body)
	must(t, err)
	var sig struct{ Text, Signature string }
	must(t, json.Unmarshal(data, &sig))
	parts := []string{digest([]byte(raw)), digest(w.Body.Bytes()), "centralized", "alpha", l.fp["alpha"]}
	if strings.Join(parts, ":") != sig.Text {
		t.Fatal(sig.Text)
	}
	b, err := hexutil.Decode(sig.Signature)
	must(t, err)
	if len(b) != 65 {
		t.Fatal("signature size")
	}
	b[64] -= 27
	for i := -1; i < len(parts); i++ {
		altered := append([]string{}, parts...)
		if i >= 0 {
			altered[i] += "0"
		}
		pub, err := crypto.SigToPub(accounts.TextHash([]byte(strings.Join(altered, ":"))), b)
		valid := err == nil && crypto.PubkeyToAddress(*pub) == signer.Address
		if valid != (i == -1) {
			t.Fatalf("signature validation field %d", i)
		}
	}
}
