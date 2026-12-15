package teetls

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestRouterProof(t *testing.T) {
	l := newLab(t, false)

	l.cfg.MaxCachedProofs = 1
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
	hits := l.hits["alpha"].Load()
	if call("POST", path, secret, raw).Code != 503 || l.hits["alpha"].Load() != hits {
		t.Fatal("dispatched with full cache")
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

func TestReconciliation(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/usage/token/" && r.Header.Get("Authorization") == "Bearer line-alpha" {
			fmt.Fprint(w, `{"code":true,"data":{"name":"alpha","private":123}}`)
			return
		}
		if r.URL.Path != "/api/log/" || r.Header.Get("Authorization") != "Bearer admin" || r.URL.Query().Get("token_name") != "alpha" {
			w.WriteHeader(403)
			return
		}
		name := "alpha"
		if r.URL.Query().Get("request_id") == "wrong" {
			name = "beta"
		}
		fmt.Fprintf(w, `{"success":true,"data":{"items":[{"token_name":%q}]}}`, name)
	}))
	defer mock.Close()
	l := newLab(t, false)
	l.cfg.NewAPI = mock.URL
	checkLogs(t, l, "Bearer admin", false)
}

func TestNewAPIReconcile(t *testing.T) {
	admin := os.Getenv("TEETLS_TEST_ADMIN")
	if admin == "" || os.Getenv("TEETLS_P1") != "1" {
		t.Skip("isolated New API admin required")
	}
	checkLogs(t, newLab(t, true), "Bearer "+admin, true)
}

func checkLogs(t *testing.T, l *lab, admin string, live bool) {
	v := l.cfg.Vendors["alpha"]
	v.PluginModels = []string{"tts-1"}
	l.cfg.Vendors["alpha"] = v
	p := &pluginHandler{shell: l.shell, secret: "line"}
	check := func(path, auth string, status int) string {
		req := httptest.NewRequest("GET", "/teetls/alpha/api/"+path, nil)
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: %d want %d", path, w.Code, status)
		}
		return w.Body.String()
	}
	check("usage/token/", "", 401)
	name := check("usage/token/", "Bearer line", 200)
	if !strings.Contains(name, `"name":"alpha"`) || strings.Contains(name, "private") {
		t.Fatal("invalid token metadata")
	}
	byID := "log/?type=2&p=1&page_size=10&request_id="
	check(byID+"test", admin, 200)
	if !live {
		check(byID+"wrong", admin, 502)
	}
	query := fmt.Sprintf("log/?type=2&p=1&page_size=100&token_name=alpha&start_timestamp=%d&end_timestamp=%d", time.Now().Unix()-3600, time.Now().Unix()+30)
	data := check(query, admin, 200)
	if live && !strings.Contains(data, `"token_name":"alpha"`) {
		t.Fatal("no recorded alpha usage")
	}
	check(strings.Replace(query, "p=1", "p=2", 1), admin, 200)
	check(query+"&p=2", admin, 400)
	check(strings.Replace(query, "alpha", "beta", 1), admin, 400)
	check(query, "", 401)
}
