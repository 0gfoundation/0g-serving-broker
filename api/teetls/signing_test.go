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
	handler := l.shell.WithPluginRoutes(http.NotFoundHandler(), signer, map[string]map[string]bool{"example.com": {"alpha": true}, "second.test": {"beta": true}})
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
	for _, host := range []string{"second.test", "unknown.test"} {
		base := "https://" + host
		if call("POST", base+path, secret, raw).Code != 404 ||
			call("GET", base+target, secret, "").Code != 404 ||
			call("GET", base+"/teetls/alpha/api/pricing", secret, "").Code != 404 ||
			l.hits["alpha"].Load() != hits {
			t.Fatal("plugin scope leaked to", host)
		}
	}
	proof := call("GET", "https://EXAMPLE.COM.:443"+target, secret, "")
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
		if r.URL.Path == "/api/usage/token/" && r.Header.Get("Authorization") == "Bearer line-alpha-router" {
			fmt.Fprint(w, `{"code":true,"data":{"name":"alpha-router","private":123}}`)
			return
		}
		if r.URL.Path != "/api/log/" || r.Header.Get("Authorization") != "Bearer admin" || r.URL.Query().Get("token_name") != "alpha-router" {
			w.WriteHeader(403)
			return
		}
		name := "alpha-router"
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
	key, err := crypto.GenerateKey()
	must(t, err)
	p := &pluginHandler{allowed: map[string]bool{"alpha": true}, shell: l.shell, secret: "line", signer: &tee.TeeService{ProviderSigner: key, Address: crypto.PubkeyToAddress(key.PublicKey)}, proofs: make(map[string]cachedProof)}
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
	if !strings.Contains(name, `"name":"alpha-router"`) || strings.Contains(name, "private") {
		t.Fatal("invalid token metadata")
	}
	byID := "log/?type=2&p=1&page_size=10&request_id="
	if live {
		checkLiveCharges(t, p, check, admin)
	} else {
		check(byID+"test", admin, 200)
	}
	if !live {
		check(byID+"wrong", admin, 502)
	}
	query := fmt.Sprintf("log/?type=2&p=1&page_size=100&token_name=alpha-router&start_timestamp=%d&end_timestamp=%d", time.Now().Unix()-3600, time.Now().Unix()+30)
	data := check(query, admin, 200)
	if live && !strings.Contains(data, `"token_name":"alpha-router"`) {
		t.Fatal("no recorded alpha usage")
	}
	check(strings.Replace(query, "p=1", "p=2", 1), admin, 200)
	check(query+"&p=2", admin, 400)
	check(strings.Replace(query, "alpha", "beta", 1), admin, 400)
	check(query, "", 401)
}

func checkLiveCharges(t *testing.T, p *pluginHandler, check func(string, string, int) string, admin string) {
	t.Helper()
	start := time.Now().Unix() - 1
	expected := map[string]bool{}
	var sample string
	for range 101 {
		req := httptest.NewRequest("POST", "/teetls/alpha/v1/audio/speech", strings.NewReader(`{"model":"tts-1","input":"hello","voice":"alloy"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer line")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		id := w.Header().Get("X-Oneapi-Request-Id")
		if w.Code != 200 || id == "" || expected[id] {
			t.Fatalf("invalid plugin charge response: %d after %d calls", w.Code, len(expected))
		}
		expected[id] = true
		sample = id
	}
	// An independently billed native call must not appear on either page.
	req := httptest.NewRequest("POST", "https://alpha.test/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"native"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.shell.Forward(req, "alpha", "gpt-4o", func(string) {})
	must(t, err)
	resp.Body.Close()
	native := resp.Header.Get("X-Oneapi-Request-Id")
	if resp.StatusCode != 200 || native == "" {
		t.Fatal("missing native control request")
	}
	type item struct {
		ID    string `json:"request_id"`
		Quota int64  `json:"quota"`
	}
	page := func(q string) []item {
		var logs struct{ Data struct{ Items []item } }
		must(t, json.Unmarshal([]byte(check("log/?type=2&"+q, admin, 200)), &logs))
		return logs.Data.Items
	}
	byID := "p=1&page_size=10&request_id="
	for deadline := time.Now().Add(10 * time.Second); ; {
		rows := page(byID + sample)
		if len(rows) == 1 && rows[0].ID == sample && rows[0].Quota > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing or incorrect request charge: %d rows", len(rows))
		}
		time.Sleep(250 * time.Millisecond)
	}
	if len(page(byID+native)) != 0 {
		t.Fatal("native request billed to Router line")
	}
	seen := make(map[string]bool)
	for n := 1; n <= 5; n++ {
		rows := page(fmt.Sprintf("p=%d&page_size=100&token_name=alpha-router&start_timestamp=%d&end_timestamp=%d", n, start, time.Now().Unix()+30))
		for _, r := range rows {
			if r.ID == native || seen[r.ID] || r.ID == "" || r.Quota <= 0 {
				t.Fatal("mixed, repeated, or invalid charge")
			}
			seen[r.ID] = true
			delete(expected, r.ID)
		}
		if len(rows) < 100 {
			break
		}
	}
	if len(expected) != 0 {
		t.Fatalf("missing %d charges", len(expected))
	}
}

func TestLinePricing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"data":[{"model_name":"a","enable_groups":["g","private"],"model_price":3,"supported_endpoint_types":["tts"]},{"model_name":"private","enable_groups":["g"],"supported_endpoint_types":["tts"]}],"group_ratio":{"g":1.2,"private":3},"supported_endpoint":{"tts":{"path":"/custom/v1/audio/speech","method":"POST"},"private":{}},"vendors":["private"]}`)
	}))
	defer server.Close()
	p := &pluginHandler{allowed: map[string]bool{"alpha": true}, shell: &Shell{client: server.Client(), config: &Config{NewAPI: server.URL, Vendors: map[string]Vendor{"alpha": {PluginModels: []string{"a"}, PluginGroup: "g", Operations: map[string]string{"/audio/speech": "/speech"}, PluginPaths: map[string]string{"/audio/speech": "/custom/v1/audio/speech"}}}}}}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("GET", "/teetls/alpha/api/pricing", nil))
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "private") || !strings.Contains(body, `"g":1.2`) || !strings.Contains(body, `"model_price":3`) || !strings.Contains(body, `"path":"/custom/v1/audio/speech"`) {
		t.Fatal(w.Code, body)
	}
}

func TestFailedStreamNoSignature(t *testing.T) {
	for _, tc := range []struct{ op, data string }{
		{"/chat/completions", "data: {\"type\":\"error\"}\n\ndata: [DONE]\n\n"},
		{"/responses", "data: {\"type\":\"response.failed\"}\n\ndata: [DONE]\n"},
		{"/messages", "event: error\ndata: {}\n\ndata: {\"type\":\"message_stop\"}\n"},
		{"/chat/completions", "data: {\"error\":{}}\n\ndata: [DONE]\n"},
		{"/audio/transcriptions", "data: [DONE]\n"},
		{"/responses", "data: {\"type\":\"response.completed\"}\n\ndata: {\"type\":\"error\"}\n"},
	} {
		body := verifiedBody{ReadCloser: io.NopCloser(strings.NewReader(tc.data)), stream: streamDigest{operation: tc.op}, cancel: func() {}, finish: func(string, string) error { t.Fatal("accepted failed stream", tc); return nil }}
		if _, err := io.ReadAll(&body); err == nil {
			t.Fatal(tc)
		}
	}
}

func TestStreamDelimiter(t *testing.T) {
	for op, terminal := range map[string]string{"/chat/completions": "[DONE]", "/audio/transcriptions": `{"type":"transcript.text.done"}`, "/responses": `{"type":"response.completed"}`, "/messages": `{"type":"message_stop"}`} {
		for _, end := range []string{"", "\n", "\r\n", "\n\n", "\r\n\r\n"} {
			published := false
			data := "data: {}\n\ndata: " + terminal + end
			body := verifiedBody{ReadCloser: io.NopCloser(strings.NewReader(data)), stream: streamDigest{operation: op}, cancel: func() {}, finish: func(string, string) error { published = true; return nil }}
			_, err := io.ReadAll(&body)
			want := strings.Count(end, "\n") == 2
			if published != want || (err == nil) != want {
				t.Fatal(op, end, published, err)
			}
		}
	}
}

func TestLineChat(t *testing.T) {
	l := newLab(t, false)
	v := l.cfg.Vendors["alpha"]
	v.PluginModels = []string{"gpt-4o"}
	l.cfg.Vendors["alpha"] = v
	l.cfg.MaxCachedProofs = 4
	l.cfg.PluginAccessEnv = "TEST_CHAT_TOKEN"
	secret := strings.Repeat("y", 32)
	t.Setenv(l.cfg.PluginAccessEnv, secret)
	key, err := crypto.GenerateKey()
	must(t, err)
	h := l.shell.WithPluginRoutes(http.NotFoundHandler(), &tee.TeeService{ProviderSigner: key, Address: crypto.PubkeyToAddress(key.PublicKey)}, map[string]map[string]bool{"example.com": {"alpha": true}})
	for op, body := range map[string]string{"chat/completions": `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`, "responses": `{"model":"gpt-4o","input":"hello"}`} {
		req := httptest.NewRequest("POST", "/teetls/alpha/v1/"+op, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 || w.Header().Get("ZG-Res-Key") == "" {
			t.Fatal(op, w.Code, w.Body.String())
		}
	}
	req := httptest.NewRequest("POST", "/teetls/alpha/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hello","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 502 || w.Header().Get("ZG-Res-Key") != "" {
		t.Fatal(w.Code, w.Body.String())
	}
	catalog := []byte(`{"success":true,"data":[{"model_name":"gpt-4o","enable_groups":["all"],"supported_endpoint_types":["openai","anthropic","openai-response"]}],"group_ratio":{"teetls-alpha":1}}`)
	for _, want := range []string{`"supported_endpoint_types":["openai","openai-response"]`, `"data":[]`} {
		got, err := linePricing(catalog, "alpha", v)
		must(t, err)
		if !strings.Contains(string(got), want) {
			t.Fatal(string(got))
		}
		delete(v.Operations, "/chat/completions")
	}
}

func TestInvalidEventCannotReleaseTerminal(t *testing.T) {
	for _, prefix := range []string{"data:", "event: error", "data: invalid", " data: [DONE]", "\tdata: [DONE]", " event: message_stop"} {
		t.Run(prefix, func(t *testing.T) {
			body := verifiedBody{ReadCloser: io.NopCloser(strings.NewReader("data: {}\n\n" + prefix + "\n\ndata: [DONE]\n\n")), stream: streamDigest{operation: "/chat/completions"}, cancel: func() {}, finish: func(string, string) error { t.Fatal("unexpected publication"); return nil }}
			out, err := io.ReadAll(&body)
			if err == nil || string(out) != "data: {}\n\n" {
				t.Fatalf("released invalid stream %q: %v", out, err)
			}
		})
	}
}
