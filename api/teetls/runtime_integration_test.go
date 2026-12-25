package teetls

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/common/config"
	applog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
	"github.com/stretchr/testify/require"
)

func runtimeRequest(h *Line, method, path, version, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("If-Match", `"`+version+`"`)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func billed(body []byte, id string, quota int) bool {
	var page struct {
		Success bool
		Data    struct {
			Items []struct {
				ID    string `json:"request_id"`
				Quota *int
			}
		}
	}
	if json.Unmarshal(body, &page) != nil || !page.Success || len(page.Data.Items) != 1 {
		return false
	}
	row := page.Data.Items[0]
	return row.ID == id && row.Quota != nil && *row.Quota == quota
}

// Only invoked by tests/local/runtime.sh on an internal Docker network.
func TestRuntimeNewAPI(t *testing.T) {
	if os.Getenv("TEETLS_RUNTIME_TEST") != "1" {
		t.Skip("isolated relay required")
	}
	var deny, offline atomic.Bool
	var height atomic.Uint64
	height.Store(1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		var in struct {
			ID     int
			Method string
			Params []json.RawMessage
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		var result any
		switch in.Method {
		case "eth_chainId":
			result = "0x1"
		case "eth_getBlockByNumber":
			result = map[string]string{"number": fmt.Sprintf("0x%x", height.Load()), "timestamp": fmt.Sprintf("0x%x", time.Now().Add(-time.Hour).Unix())}
		case "eth_call":
			var call map[string]string
			json.Unmarshal(in.Params[0], &call)
			n := (len(call["data"]) - 10 - 128) / 64
			flag := 1
			if deny.Load() {
				flag = 0
			}
			result = fmt.Sprintf("0x%064x%064x", 32, n) + strings.Repeat(fmt.Sprintf("%064x", flag), n)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": in.ID, "result": result})
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	x509.SetFallbackRoots(roots)
	require.NoError(t, os.WriteFile("/tmp/lines.json", []byte(`{"alpha":"a","beta":"b"}`), 0600))
	lab := newLab(t, true)
	cfg, err := CheckProfile("/etc/teetls/line.json")
	require.NoError(t, err)
	cfg.Socket = lab.cfg.Socket
	cfg.VendorRegistry = &allowlist.Config{ChainID: 1, Address: "0x" + strings.Repeat("1", 40), RPCs: []string{srv.URL}}
	cfg.runtimeGrants = map[string]chatGrant{"alpha": {"alpha", "https://alpha.test", UpstreamAuth{"bearer", "TEETLS_UPSTREAM_ALPHA_KEY"}}}
	lab.e.config = cfg
	token := strings.Repeat("T", 32)
	t.Setenv("TEETLS_RUNTIME", "1")
	t.Setenv(AdminEnv, token)
	t.Setenv("TEETLS_LINE_TOKEN", lineSecret)
	t.Setenv("TEETLS_READ_TOKEN", strings.Repeat("R", 32))
	boot := func() *Line {
		require.NoError(t, BootRuntime(cfg))
		for _, k := range []string{"NEWAPI_LINE_TOKEN", "NEWAPI_READ_TOKEN"} {
			value, err := credentials.Read("/tokens/" + k)
			require.NoError(t, err)
			t.Setenv(k, value)
		}
		logger, err := applog.GetLogger(&config.LoggerConfig{Level: "error", Format: applog.TextLogFormat})
		require.NoError(t, err)
		signer, err := tee.NewTeeService(tee.Mock, logger)
		require.NoError(t, err)
		require.NoError(t, signer.SyncQuote(t.Context(), false))
		h, err := NewLine(t.Context(), cfg, signer)
		require.NoError(t, err)
		return h
	}
	h := boot()
	edit := func(method, path, body string, want int) {
		w := runtimeRequest(h, method, "/internal/"+path, h.operator.current.Version, token, body)
		require.Equal(t, want, w.Code, path+" "+w.Body.String())
	}
	const vendor = `{"identity":"beta","origin":"https://beta.test","auth_type":"bearer","api_key":"runtime-vendor-beta","enabled":true}`
	const model = `{"channel":"beta","upstream_model":"gpt-4o","pricing":{"ratio":2,"completion":3},"enabled":true,"capabilities":["tools"]}`
	rejected := func(status int, code string) {
		t.Helper()
		reply := runtimeRequest(h, "PUT", "/internal/vendors/beta", h.operator.current.Version, token, vendor)
		require.Equal(t, status, reply.Code)
		require.JSONEq(t, fmt.Sprintf(`{"error":%q,"catalog_repair_pending":false}`, code), reply.Body.String())
	}
	offline.Store(true)
	rejected(503, "registry_unavailable")
	require.NotContains(t, h.operator.current.Vendors, "beta")
	offline.Store(false)
	deny.Store(true)
	rejected(422, "route_not_admitted")
	require.NotContains(t, h.operator.current.Vendors, "beta")
	deny.Store(false)
	edit("PUT", "vendors/beta?dry_run=true", vendor, 200)
	require.NotContains(t, h.operator.current.Vendors, "beta")
	edit("PUT", "vendors/beta", strings.Replace(vendor, "runtime-vendor-beta", "unpublished-test-key", 1), 200)
	require.NotContains(t, lab.e.runtime.Load().upstreamKeys, "beta")
	edit("PUT", "vendors/beta", vendor, 200)
	require.NotContains(t, lab.e.runtime.Load().upstreamKeys, "beta")
	edit("PUT", "models/gpt-4o@beta", model, 200)
	require.Equal(t, "runtime-vendor-beta", lab.e.runtime.Load().upstreamKeys["beta"])
	edit("PUT", "models/gpt-4o@beta", strings.Replace(model, "ratio\":2", "ratio\":3", 1), 200)
	edit("GET", "config", "", 200)
	require.Equal(t, 3.0, h.operator.current.Models["gpt-4o@beta"].Pricing.Ratio)
	w := invoke(h, "/api/pricing", "", "", "")
	require.Contains(t, w.Body.String(), "gpt-4o@beta")
	require.Contains(t, w.Body.String(), "cap:tools")
	chat := func(alias string, stream bool) string {
		vendor := strings.Split(alias, "@")[1]
		result := invoke(h, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"ok"}]}`, alias, stream), lineSecret, vendor)
		require.Equal(t, 200, result.Code, result.Body.String())
		require.Contains(t, result.Body.String(), vendor+"-ok")
		signedText(t, h, result.Header().Get("ZG-Res-Key"))
		requestID := result.Header().Get("X-Oneapi-Request-Id")
		require.NotEmpty(t, requestID)
		return requestID
	}
	checkBill := func(id string, quota int) {
		require.Eventually(t, func() bool {
			r := invoke(h, "/api/log/?type=2&p=1&page_size=10&request_id="+id, "", strings.Repeat("R", 32), "")
			return r.Code == 200 && billed(r.Body.Bytes(), id, quota)
		}, 5*time.Second, 200*time.Millisecond)
	}
	noKey := strings.Replace(vendor, `"api_key":"runtime-vendor-beta",`, "", 1)
	off := strings.Replace(noKey, "true", "false", 1)
	edit("PUT", "vendors/beta", strings.Replace(strings.Replace(vendor, "true", "false", 1), "runtime-vendor-beta", "json", 1), 422)
	edit("PUT", "vendors/beta", off, 200)
	require.NotContains(t, lab.e.runtime.Load().upstreamKeys, "beta")
	chat("gpt-4o@alpha", false)
	edit("PUT", "vendors/beta", noKey, 200)
	require.Equal(t, "runtime-vendor-beta", lab.e.runtime.Load().upstreamKeys["beta"])
	// A different channel's key must never suppress Alpha's JSON or SSE replies.
	for _, media := range []string{"application/json", "text/event-stream"} {
		edit("PUT", "vendors/beta", strings.Replace(vendor, "runtime-vendor-beta", media, 1), 200)
		chat("gpt-4o@alpha", media == "text/event-stream")
	}
	edit("PUT", "vendors/beta", vendor, 200)
	// Hold real requests after Shell registered the evidence but before
	// New API dispatch. Each mutation must finish while the request is held.
	inFlight := func(channel string, stream bool, change func(), succeeds bool) {
		t.Helper()
		client := h.snapshot().shell.client
		base := client.Transport
		entered, resume := make(chan struct{}), make(chan struct{})
		client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
			close(entered)
			select {
			case <-resume:
			case <-time.After(8 * time.Second):
				return nil, fmt.Errorf("edit blocked on inference")
			}
			return base.RoundTrip(r)
		})
		hits := lab.hits[channel].Load()
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- invoke(h, "/v1/chat/completions", fmt.Sprintf(`{"model":"gpt-4o@%s","stream":%t,"messages":[{"role":"user","content":"ok"}]}`, channel, stream), lineSecret, channel)
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("request never reached relay")
		}
		change()
		close(resume)
		got := <-result
		client.Transport = base
		if !succeeds {
			require.NotEqual(t, 200, got.Code)
			require.Equal(t, hits, lab.hits[channel].Load())
			return
		}
		require.Equal(t, 200, got.Code, got.Body.String())
		require.Contains(t, got.Body.String(), channel+"-ok")
		require.Equal(t, hits+1, lab.hits[channel].Load())
		signedText(t, h, got.Header().Get("ZG-Res-Key"))
	}
	inFlight("alpha", false, func() {
		edit("PUT", "vendors/beta", off, 200)
		edit("PUT", "vendors/beta", noKey, 200)
	}, true)
	inFlight("beta", true, func() {
		edit("PUT", "models/sibling@beta", model, 200)
	}, true)
	inFlight("beta", false, func() {
		edit("PUT", "models/sibling@beta", strings.Replace(model, "gpt-4o", "other", 1), 200)
	}, true)
	edit("PUT", "models/sibling@beta", strings.Replace(model, "true", "false", 1), 200)
	edit("DELETE", "models/sibling@beta", "", 200)
	inFlight("beta", false, func() {
		edit("PUT", "vendors/beta", strings.Replace(vendor, "runtime-vendor-beta", "rotated-vendor-key", 1), 200)
	}, false)
	edit("PUT", "vendors/beta", vendor, 200)
	// Clear the only mapping and restore it without replacing the channel.
	same := strings.Replace(strings.Replace(model, "gpt-4o", "gpt-4o@beta", 1), `"ratio":2`, `"ratio":3`, 1)
	edit("PUT", "models/gpt-4o@beta", same, 200)
	chat("gpt-4o@beta", false)
	edit("PUT", "models/gpt-4o@beta", strings.Replace(model, `"ratio":2`, `"ratio":3`, 1), 200)
	// A hidden alias must not extend the mapping of an existing model.
	edit("PUT", "models/alias@beta", strings.Replace(model, "gpt-4o", "future@beta", 1), 200)
	chat("alias@beta", false)
	edit("PUT", "models/future@beta", strings.Replace(model, "true", "false", 1), 400)
	chat("alias@beta", false)
	edit("PUT", "models/alias@beta", strings.Replace(model, "gpt-4o", "alias@beta", 1), 200)
	chat("alias@beta", false) // clear one mapping
	edit("PUT", "models/alias@beta", strings.Replace(model, "true", "false", 1), 200)
	edit("DELETE", "models/alias@beta", "", 200)
	// Reject commit after a real New API channel update. Both mappings
	// and the previous independent price must survive.
	before := lab.e.runtime.Load()
	relay := h.operator.call
	h.operator.call = func(socket, op string, in, out any) error {
		if op == "runtime/commit" {
			// Simulate the live watcher advancing after prepare. Let the
			// real Egress socket reject the stale candidate.
			before.registryHeight.Store(height.Add(1))
			err := relay(socket, op, in, out)
			require.ErrorContains(t, err, "409")
			return err
		}
		return relay(socket, op, in, out)
	}
	edit("PUT", "models/gpt-4o@beta", strings.Replace(strings.Replace(model, "gpt-4o", "other", 1), `"ratio":2`, `"ratio":3`, 1), 503)
	h.operator.call = relay
	require.Same(t, before, lab.e.runtime.Load())
	require.False(t, h.operator.catalogDirty)
	id := chat("gpt-4o@beta", false)
	checkBill(id, 48)
	// Fail both the commit and the first repair. The next healthy status
	// tick must restore the prior model without another admin mutation.
	blockRepair := false
	h.operator.call = func(socket, op string, in, out any) error {
		if op == "runtime/commit" {
			blockRepair = true
			return fmt.Errorf("commit refused")
		}
		if op == "apply" && blockRepair {
			return fmt.Errorf("temporarily unavailable")
		}
		return relay(socket, op, in, out)
	}
	edit("PUT", "models/gpt-4o@beta", strings.Replace(strings.Replace(model, "gpt-4o", "other", 1), `"ratio":2`, `"ratio":3`, 1), 503)
	require.True(t, h.operator.catalogDirty)
	h.operator.call = relay
	require.False(t, h.runtimeLost())
	require.False(t, h.operator.catalogDirty)
	chat("gpt-4o@beta", true)
	edit("PUT", "models/gpt-4o@beta", model, 200)
	edit("PUT", "models/gpt-4o@beta", strings.Replace(model, "tools", "response_format", 1), 200)
	w = invoke(h, "/api/pricing", "", "", "")
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "cap:response_format")
	require.NotContains(t, w.Body.String(), "cap:tools")
	edit("PUT", "models/alias@beta", model, 200)
	chat("alias@beta", false)
	edit("DELETE", "models/alias@beta", "", 409)
	edit("PUT", "models/alias@beta", strings.Replace(model, "true", "false", 1), 200)
	edit("DELETE", "models/alias@beta", "", 200)
	require.Contains(t, invoke(h, "/api/pricing", "", "", "").Body.String(), "gpt-4o@beta")
	edit("PUT", "models/gpt-4o@beta", strings.Replace(model, "true", "false", 1), 200)
	require.NotContains(t, invoke(h, "/api/pricing", "", "", "").Body.String(), "gpt-4o@beta")
	require.NotContains(t, invoke(h, "/v1/models", "", lineSecret, "").Body.String(), "gpt-4o@beta")
	require.Equal(t, 403, invoke(h, "/v1/chat/completions", `{"model":"gpt-4o@beta","messages":[{"role":"user","content":"ok"}]}`, lineSecret, "beta").Code)
	edit("PUT", "models/gpt-4o@beta", model, 200)
	checkBill(chat("gpt-4o@beta", false), 32)
	// Drop the acknowledgement AFTER New API accepted a new completion ratio.
	// The public price, actual quota and inference must remain live.
	original := h.operator.call
	h.operator.call = func(socket, op string, in, out any) error {
		if op != "price" {
			t.Fatalf("unexpected operation %s", op)
		}
		require.NoError(t, original(socket, op, in, out))
		return fmt.Errorf("lost reply")
	}
	changed := strings.Replace(model, `"completion":3`, `"completion":5`, 1)
	edit("PUT", "models/gpt-4o@beta", changed, 503)
	h.operator.call = original
	require.Contains(t, h.operator.unconfirmed, "gpt-4o@beta")
	require.Contains(t, invoke(h, "/api/pricing", "", "", "").Body.String(), `"completion_ratio":5`)
	checkBill(chat("gpt-4o@beta", false), 40)
	chat("gpt-4o@alpha", false)
	edit("PUT", "models/gpt-4o@beta", changed, 200)
	require.Empty(t, h.operator.unconfirmed)
	edit("PUT", "models/gpt-4o@beta", model, 200)
	edit("DELETE", "vendors/beta", "", 409)
	edit("PUT", "models/gpt-4o@beta", strings.Replace(model, "true", "false", 1), 200)
	edit("DELETE", "models/gpt-4o@beta", "", 200)
	edit("DELETE", "vendors/beta", "", 200)
	require.NotContains(t, lab.e.runtime.Load().upstreamKeys, "beta")
	edit("PUT", "vendors/beta", vendor, 200)
	edit("PUT", "models/gpt-4o@beta?dry_run=true", strings.Replace(model, "ratio\":2", "ratio\":3", 1), 200)
	edit("DELETE", "vendors/beta", "", 200)
	edit("PUT", "vendors/beta", vendor, 200)
	edit("PUT", "models/gpt-4o@beta", model, 200)
	// Keep the public identity and alias count unchanged while switching
	// the actual destination. The mock replies identify the physical host.
	second := strings.ReplaceAll(vendor, "beta", "alpha")
	second = strings.Replace(second, `"identity":"alpha"`, `"identity":"beta"`, 1)
	edit("PUT", "vendors/alternate", second, 200)
	edit("PUT", "models/gpt-4o@beta", strings.Replace(model, "beta", "alternate", 1), 200)
	moved := invoke(h, "/v1/chat/completions", `{"model":"gpt-4o@beta","messages":[{"role":"user","content":"ok"}]}`, lineSecret, "beta")
	require.Equal(t, 200, moved.Code, moved.Body.String())
	require.Contains(t, moved.Body.String(), "alpha-ok")
	signedText(t, h, moved.Header().Get("ZG-Res-Key"))
	edit("PUT", "models/gpt-4o@beta", model, 200)
	chat("gpt-4o@beta", false)
	edit("DELETE", "vendors/alternate", "", 200)
	// Two simultaneous revocations must not prevent sequential removal.
	deny.Store(true)
	disabled := strings.Replace(strings.Replace(vendor, `"api_key":"runtime-vendor-beta",`, "", 1), "true", "false", 1)
	edit("PUT", "vendors/beta", disabled, 200)
	_, ok := lab.e.runtime.Load().activeVendor("alpha")
	require.False(t, ok)
	edit("PUT", "vendors/beta", vendor, 422)
	edit("PUT", "vendors/alpha", strings.ReplaceAll(disabled, "beta", "alpha"), 200)
	deny.Store(false)
	h = boot()
	require.NotContains(t, lab.e.runtime.Load().upstreamKeys, "beta")
	require.Empty(t, h.operator.current.Vendors["beta"].Origin)
	edit("PUT", "vendors/beta", vendor, 200)
	checkBill(id, 48)
	w = invoke(h, "/api/pricing", "", "", "")
	require.NotContains(t, w.Body.String(), "gpt-4o@beta")
	require.Contains(t, w.Body.String(), "gpt-4o@alpha")
}

func TestRuntimeIndependentReadsDuringUpdate(t *testing.T) {
	h, _ := setupLineFixture(t, false, false)
	h.readKey = runtimeSecret
	h.proofs["ready"] = cachedProof{body: []byte("{}"), expires: time.Now().Add(time.Minute), pending: true}
	a := &runtimeAdmin{}
	h.operator = a
	a.edits.Lock()
	defer a.edits.Unlock()
	for _, path := range []string{"/v1/signature/ready", "/v1/quote?legacy=false", "/v1/e2ee/pubkey", "/internal/drain-status"} {
		result := make(chan int, 1)
		go func() { result <- runtimeRequest(h, "GET", path, "", runtimeSecret, "").Code }()
		select {
		case code := <-result:
			require.Equal(t, 200, code, path)
		case <-time.After(time.Second):
			t.Fatalf("%s blocked by route edit", path)
		}
	}
	require.False(t, h.proofs["ready"].pending)
}

func TestRuntimeCommitHeightFloor(t *testing.T) {
	base := &Egress{}
	generation := func(version string) *routeGeneration {
		e := &Egress{config: &Config{}}
		e.registryHeight.Store(41)
		e.routes.Store(&activeRoutes{height: 41})
		return &routeGeneration{handler: e, config: RuntimeConfig{Version: version}, cancel: func() {}}
	}
	live, next := generation("live"), generation("next")
	base.runtime.Store(live.handler)
	control := routeControl{base: base, live: live, pending: next}
	mux := http.NewServeMux()
	control.register(t.Context(), mux)
	commit := func() int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/runtime/commit", strings.NewReader(`{"Config":{"version":"next"}}`)))
		return w.Code
	}
	// The live watcher advanced after prepare, before commit.
	live.handler.registryHeight.Store(42)
	live.handler.routes.Store(&activeRoutes{height: 42})
	require.Equal(t, 409, commit())
	require.Same(t, live.handler, base.runtime.Load())
	next.handler.registryHeight.Store(42)
	next.handler.routes.Store(&activeRoutes{height: 42})
	require.Equal(t, 204, commit())
	require.Same(t, next.handler, base.runtime.Load())
}

// Hold response delivery open, then stall the control plane. Neither may
// prevent the next valid POST from reading its body before ReadTimeout.
func TestRuntimeSlowEditDoesNotBlockInference(t *testing.T) {
	h, _ := setupLineFixture(t, false, false)
	preparing, finish := make(chan struct{}), make(chan struct{})
	h.operator = managementFixture(t, func(socket, op string, in, out any) error {
		if op == "runtime/prepare" {
			close(preparing)
			<-finish
		}
		return errInvalidRuntime
	}).operator
	a := h.operator
	a.current.Vendors["alpha"] = RuntimeVendor{"alpha", "https://alpha.test", "bearer", true}
	var m RuntimeModel
	require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(runtimeModelBody, "beta", "alpha")), &m))
	a.current.Models["model@alpha"] = m
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = 500 * time.Millisecond
	srv.Start()
	defer srv.Close()
	w := &pausedWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(w.release) })
	unblock := sync.OnceFunc(func() { close(finish) })
	defer release()
	defer unblock()
	const path = "/v1/chat/completions"
	stream := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"start"}]}`))
	stream.Header.Set("Authorization", "Bearer "+lineSecret)
	stream.Header.Set("Content-Type", "application/json")
	delivered := make(chan struct{})
	go func() { defer close(delivered); h.ServeHTTP(w, stream) }()
	select {
	case <-w.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no stream")
	}
	edit := make(chan int, 1)
	go func() {
		edit <- runtimeRequest(h, "PUT", "/internal/vendors/beta", "v1", runtimeSecret, runtimeVendorBody).Code
	}()
	select {
	case <-preparing:
	case <-time.After(3 * time.Second):
		t.Fatal("edit waited for existing stream")
	}
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"` + strings.Repeat("x", 32768) + `"}]}`
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+lineSecret)
	req.Header.Set("Content-Type", "application/json")
	response, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, 200, response.StatusCode)
	unblock()
	require.Equal(t, 422, <-edit)
	release()
	<-delivered
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "[DONE]")
	signedText(t, h, w.Header().Get("ZG-Res-Key"))
}
