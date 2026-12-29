//go:build integration

package integration_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"
	gormlogger "gorm.io/gorm/logger"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/contract"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// syncBuffer is a log sink that request goroutines may share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// toolEnv is a broker serving a fake tool server. marker is unique to the test and
// is part of the query and of everything the tool server sends.
type toolEnv struct {
	*testEnv
	marker string
	logs   *syncBuffer
	mu     sync.Mutex // guards calls when the tool server runs calls side by side
	calls  []*http.Request
	// reply is the tool server's answer; nil means a valid result.
	reply func(w http.ResponseWriter)
	// replyTo, when set, answers instead of reply and is given the request body.
	replyTo func(w http.ResponseWriter, body []byte)
}

func setupToolEnv(t *testing.T, whitelisted bool) *toolEnv {
	t.Helper()
	return setupToolsEnv(t, whitelisted)
}

// setupToolsEnv is setupToolEnv with several tools on the broker.
func setupToolsEnv(t *testing.T, whitelisted bool, tools ...string) *toolEnv {
	t.Helper()
	return setupToolsEnvWith(t, whitelisted, nil, tools...)
}

// setupToolsEnvWith is setupToolsEnv with opt applied to the broker's config last.
func setupToolsEnvWith(t *testing.T, whitelisted bool, opt func(*config.Config), tools ...string) *toolEnv {
	t.Helper()
	te := &toolEnv{marker: fmt.Sprintf("marker%d", time.Now().UnixNano()), logs: &syncBuffer{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		te.mu.Lock()
		te.calls = append(te.calls, r)
		te.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/tools/run" || !strings.Contains(string(body), te.marker) || strings.Contains(string(body), "_e2ee") {
			t.Errorf("tool server got %s %s, want the opened request on /tools/run", r.URL.Path, body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Debug", te.marker)
		w.Header().Set("ZG-Res-Key", te.marker)
		if te.replyTo != nil {
			te.replyTo(w, body)
			return
		}
		if te.reply != nil {
			te.reply(w)
			return
		}
		_, _ = io.WriteString(w, te.result("web-search", "1"))
	}))
	t.Cleanup(server.Close)

	// GORM prints failed SQL, values included, through a logger of its own.
	gormDefault := gormlogger.Default
	gormlogger.Default = gormlogger.New(log.New(te.logs, "", 0), gormlogger.Config{LogLevel: gormlogger.Info})
	t.Cleanup(func() { gormlogger.Default = gormDefault })

	// The whitelist is read at construction, before setup has made up its own user.
	routerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	routerAddr := crypto.PubkeyToAddress(routerKey.PublicKey).Hex()
	te.testEnv = setupSealedTestEnv(t, func(cfg *config.Config) {
		cfg.Whitelist = config.WhitelistConfig{Enabled: true, UserAddresses: []string{routerAddr}}
		cfg.Service = config.Service{
			Type: constant.ServiceTypeTool, ModelType: "web-search", TargetURL: server.URL,
			ProviderType: constant.ProviderTypeDecentralized, InputPrice: "0", OutputPrice: "0",
		}
		for _, tool := range tools {
			cfg.Service.ModelPricing = append(cfg.Service.ModelPricing, config.ModelPricingEntry{Model: tool, InputPrice: "0", OutputPrice: "0"})
		}
		if err := cfg.Service.BuildModelPricingMap(); err != nil {
			t.Fatal(err)
		}
		cfg.UserUsageStats.Enabled = true
		cfg.Monitor.Enable = true
		if opt != nil {
			opt(cfg)
		}
	})
	if whitelisted {
		seedTestUser(t, te.testEnv, routerKey)
		te.privateKey, te.userAddr = routerKey, routerAddr
	}
	te.logger.InnerLogger().SetOutput(te.logs)
	t.Cleanup(te.ctrl.ShutdownToolUsage) // before the database goes
	return te
}

func (te *toolEnv) result(tool, units string) string {
	return `{"tool":"` + tool + `","output":{"sent_query":"` + te.marker + `","redactions":[],"results":[{"url":"https://` +
		te.marker + `.example"}]},"usage":{"units":` + units + `},"debug":"` + te.marker + `"}`
}

func (te *toolEnv) seal(t *testing.T) sealedClient {
	t.Helper()
	return te.sealTool(t, "web-search", `{"query":"`+te.marker+`"}`)
}

func (te *toolEnv) sealTool(t *testing.T, tool, input string) sealedClient {
	t.Helper()
	return sealFor(t, te.testEnv, wire.ProfileTool, wire.Request{
		"tool":  json.RawMessage(`"` + tool + `"`),
		"input": json.RawMessage(input),
	}, nil)
}

func hourlyUnits(t *testing.T, env *testEnv) (requests, units int64) {
	t.Helper()
	return hourlyToolUnits(t, env, "web-search")
}

func hourlyToolUnits(t *testing.T, env *testEnv, tool string) (requests, units int64) {
	t.Helper()
	env.ctrl.FlushToolUsageForTest() // a tool service writes its usage in the background
	rows, err := env.db.SumHourlyUsageByModel("", time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ServiceType != constant.ServiceTypeTool || r.Model != tool {
			continue
		}
		if r.Unit != "units" || r.InputCount != 0 {
			t.Errorf("tool usage row = %+v", r)
		}
		requests += r.RequestCount
		units += r.OutputCount
	}
	return requests, units
}

// wantNoTrace checks that the marker is in no log line, no metric and no column of any
// table.
func (te *toolEnv) wantNoTrace(t *testing.T) {
	t.Helper()
	if logs := te.logs.String(); !strings.Contains(logs, "Proxy: ") || !strings.Contains(logs, "SELECT") {
		t.Error("the broker's or GORM's log was not captured, so the check proves nothing")
	}
	te.wantNoTraceLeft(t)
}

// wantNoTraceLeft is wantNoTrace without its check that the logs were captured,
// for requests refused before the broker logs anything.
func (te *toolEnv) wantNoTraceLeft(t *testing.T) {
	t.Helper()
	for _, line := range strings.Split(te.logs.String(), "\n") {
		if strings.Contains(line, te.marker) {
			t.Errorf("content in a log line: %s", line)
		}
	}

	families, err := te.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if metrics := fmt.Sprint(families); !strings.Contains(metrics, "broker_requests_total") {
		t.Error("no request was counted, so the check of the metrics proves nothing")
	} else if strings.Contains(metrics, te.marker) {
		t.Errorf("content in a metric: %s", metrics)
	}

	conn, err := sql.Open("mysql", sharedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tables := queryStrings(t, conn, "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()")
	if len(tables) == 0 {
		t.Fatal("no tables to check")
	}
	for _, table := range tables {
		for _, cell := range queryStrings(t, conn, "SELECT * FROM `"+table+"`") {
			if strings.Contains(cell, te.marker) {
				t.Errorf("content in table %s: %s", table, cell)
			}
		}
	}
}

// queryStrings returns every cell of the result as text.
func queryStrings(t *testing.T, conn *sql.DB, query string) []string {
	t.Helper()
	rows, err := conn.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		cells := make([]sql.RawBytes, len(cols))
		dest := make([]any, len(cols))
		for i := range cells {
			dest[i] = &cells[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, c := range cells {
			out = append(out, string(c))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func recoverSigner(text string, sig []byte) (string, error) {
	sig = bytes.Clone(sig)
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	pub, err := crypto.SigToPub(accounts.TextHash([]byte(text)), sig)
	if err != nil {
		return "", err
	}
	return crypto.PubkeyToAddress(*pub).Hex(), nil
}

func TestTool_SealedRequestEndToEnd(t *testing.T) {
	te := setupToolEnv(t, true)
	beforeReq, beforeUnits := hourlyUnits(t, te.testEnv)

	sc := te.seal(t)
	w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", sc)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}

	// The tool server learns nothing about the caller.
	if len(te.calls) != 1 {
		t.Fatalf("tool server called %d times, want 1", len(te.calls))
	}
	for k, v := range te.calls[0].Header {
		switch k {
		case "Content-Type", "Accept":
		case "Accept-Encoding", "Content-Length", "User-Agent": // the broker's HTTP client's own
		default:
			t.Errorf("tool server got header %s: %v", k, v)
		}
		if strings.Contains(strings.ToLower(strings.Join(v, " ")), strings.ToLower(te.userAddr)) {
			t.Errorf("header %s carries the wallet address", k)
		}
	}

	// Nothing the tool server sent leaves in the clear, headers included.
	if strings.Contains(w.Body.String(), te.marker) || strings.Contains(fmt.Sprint(w.Header()), te.marker) {
		t.Errorf("content left in the clear: %v %s", w.Header(), w.Body)
	}

	var frame wire.Response
	if err := json.Unmarshal(w.Body.Bytes(), &frame); err != nil {
		t.Fatal(err)
	}
	opened, err := wire.OpenResponseFor(wire.ProfileTool, sc.ephPriv, frame)
	if err != nil {
		t.Fatalf("client cannot open the response: %v", err)
	}
	if !strings.Contains(string(opened["output"]), te.marker) || string(opened["usage"]) != `{"units":1}` || string(opened["tool"]) != `"web-search"` {
		t.Errorf("opened response = %v", opened)
	}

	// The router refuses a tool response that frees anything but its trace (contract
	// 3.2), so the frame the broker signs declares exactly that.
	var sealedMeta wire.E2EE
	if err := json.Unmarshal(frame["_e2ee"], &sealedMeta); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sealedMeta.UnboundFields, []string{"x_0g_trace"}) {
		t.Errorf("unbound_fields = %q, want [x_0g_trace]", sealedMeta.UnboundFields)
	}

	// The signature is served by the broker itself and verifies.
	sigW := httptest.NewRecorder()
	te.engine.ServeHTTP(sigW, httptest.NewRequest("GET", "/v1/proxy/signature/"+w.Header().Get("ZG-Res-Key"), nil))
	var sig proof.ChatSignature
	if err := json.Unmarshal(sigW.Body.Bytes(), &sig); err != nil || sigW.Code != http.StatusOK {
		t.Fatalf("signature: %d %s (%v)", sigW.Code, sigW.Body, err)
	}
	var reqEnv map[string]json.RawMessage
	if err := json.Unmarshal(sc.envelope, &reqEnv); err != nil {
		t.Fatal(err)
	}
	if err := sig.VerifyE2EE(reqEnv, frame, te.teeSigner, recoverSigner); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}

	// The router's and gateway's key-free check passes on what the broker signed,
	// with the router's trace added too, and fails on a frame naming another tool.
	traced := wire.Response{"x_0g_trace": json.RawMessage(`{"id":"r"}`)}
	for k, v := range frame {
		traced[k] = v
	}
	for name, resp := range map[string]wire.Response{"as signed": frame, "with a trace": traced} {
		if err := wire.MatchToolResponse(reqEnv, resp); err != nil {
			t.Errorf("MatchToolResponse %s: %v", name, err)
		}
	}
	traced["tool"] = json.RawMessage(`"web-fetch"`)
	if wire.MatchToolResponse(reqEnv, traced) == nil {
		t.Error("MatchToolResponse accepts a frame naming another tool")
	}

	// Changing either signed field breaks both the signature and the client's open;
	// x_0g_trace is the router's to add.
	for field, value := range map[string]string{"tool": `"other"`, "usage": `{"units":0}`, "x_0g_trace": `{"id":"r"}`} {
		changed := wire.Response{}
		for k, v := range frame {
			changed[k] = v
		}
		changed[field] = json.RawMessage(value)
		sigErr := sig.VerifyE2EE(reqEnv, changed, te.teeSigner, recoverSigner)
		_, openErr := wire.OpenResponseFor(wire.ProfileTool, sc.ephPriv, changed)
		if mayChange := field == "x_0g_trace"; mayChange != (sigErr == nil) || mayChange != (openErr == nil) {
			t.Errorf("%s changed: verify = %v, open = %v", field, sigErr, openErr)
		}
	}

	afterReq, afterUnits := hourlyUnits(t, te.testEnv)
	if afterReq-beforeReq != 1 || afterUnits-beforeUnits != 1 {
		t.Errorf("recorded %d requests, %d units, want 1 and 1", afterReq-beforeReq, afterUnits-beforeUnits)
	}
	if rows := filterUserRequests(t, te.testEnv); len(rows) != 0 {
		t.Errorf("a whitelisted call created request rows: %+v", rows)
	}
	te.wantNoTrace(t)
}

func TestTool_FailuresReturnNoResult(t *testing.T) {
	respond := func(status int, body func(te *toolEnv) string) func(*toolEnv) func(http.ResponseWriter) {
		return func(te *toolEnv) func(http.ResponseWriter) {
			return func(w http.ResponseWriter) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body(te))
			}
		}
	}
	toolErr := func(code string) func(te *toolEnv) string {
		return func(te *toolEnv) string { return `{"error":{"message":"` + te.marker + `","code":"` + code + `"}}` }
	}
	for _, tt := range []struct {
		name   string
		reply  func(*toolEnv) func(http.ResponseWriter)
		status int
		code   string
	}{
		{"units missing", respond(200, func(te *toolEnv) string { return `{"tool":"web-search","output":"` + te.marker + `"}` }), 502, "tool_backend_failed"},
		{"units over the limit", respond(200, func(te *toolEnv) string { return te.result("web-search", "2") }), 502, "tool_backend_failed"},
		{"another tool", respond(200, func(te *toolEnv) string { return te.result("other", "1") }), 502, "tool_backend_failed"},
		{"output missing", respond(200, func(*toolEnv) string { return `{"tool":"web-search","usage":{"units":1}}` }), 502, "tool_backend_failed"},
		{"invalid input", respond(400, toolErr("invalid_tool_input")), 400, "invalid_tool_input"},
		{"empty after redaction", respond(400, toolErr("query_empty_after_redaction")), 400, "query_empty_after_redaction"},
		{"unknown tool", respond(404, toolErr("unknown_tool")), 502, "tool_backend_failed"},
		{"backend failed", respond(502, toolErr("tool_backend_failed")), 502, "tool_backend_failed"},
		{"unexpected error", respond(500, func(te *toolEnv) string { return te.marker }), 502, "tool_backend_failed"},
		{"malformed trailer", func(te *toolEnv) func(http.ResponseWriter) {
			return func(w http.ResponseWriter) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n"+te.marker+"\r\n\r\n")
				_ = conn.Close()
			}
		}, 502, "tool_backend_failed"},
		{"malformed HTTP", func(te *toolEnv) func(http.ResponseWriter) {
			return func(w http.ResponseWriter) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.WriteString(conn, te.marker+"\r\n\r\n")
				_ = conn.Close()
			}
		}, 502, "tool_backend_failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			te := setupToolEnv(t, true)
			te.reply = tt.reply(te)
			before, _ := hourlyUnits(t, te.testEnv)
			w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", te.seal(t))
			te.wantError(t, w, tt.status, tt.code)
			if after, _ := hourlyUnits(t, te.testEnv); after != before {
				t.Error("a failed call was recorded as usage")
			}
			te.wantNoTrace(t)
		})
	}
}

func (te *toolEnv) wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body struct {
		Error struct{ Message, Type, Code string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body, err)
	}
	if w.Code != status || body.Error.Code != code || body.Error.Message == "" || body.Error.Type == "" {
		t.Errorf("answered %d %s, want %d %s", w.Code, w.Body, status, code)
	}
	if strings.Contains(w.Body.String()+fmt.Sprint(w.Header()), te.marker) {
		t.Errorf("the error carries content: %v %s", w.Header(), w.Body)
	}
	if h := w.Header().Get("ZG-Res-Key"); h != "" {
		t.Errorf("a failed call left ZG-Res-Key %q", h)
	}
}

// A request in the clear never reaches the tool server, on any route.
func TestTool_UnsealedRequestIsRefused(t *testing.T) {
	te := setupToolEnv(t, true)
	for _, path := range []string{"/v1/proxy/tools/run", "/v1/proxy/v1/tools/run", "/v1/proxy/chat/completions", "/v1/proxy/images/generations"} {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"tool":"web-search","input":{"query":"`+te.marker+`"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", createAuthHeader(t, te.privateKey, te.providerAddr))
		w := httptest.NewRecorder()
		te.engine.ServeHTTP(w, req)
		te.wantError(t, w, http.StatusBadRequest, "encryption_required")
	}
	if len(te.calls) != 0 {
		t.Errorf("the tool server was called %d times", len(te.calls))
	}

	// Routes that are not billed: a tool service proxies none of them, even for a
	// whitelisted caller with a valid session; without a session the caller gate
	// refuses them first.
	for _, path := range []string{"/v1/proxy/attestation/report", "/v1/proxy/videos/x", "/v1/proxy/signature/x"} {
		for _, session := range []bool{true, false} {
			req := httptest.NewRequest("POST", path, strings.NewReader(`{"input":"`+te.marker+`"}`))
			want := http.StatusBadRequest
			if session {
				req.Header.Set("Authorization", createAuthHeader(t, te.privateKey, te.providerAddr))
				want = http.StatusNotFound
			}
			w := httptest.NewRecorder()
			te.engine.ServeHTTP(w, req)
			if w.Code != want {
				t.Errorf("%s (session %t) answered %d %s, want %d", path, session, w.Code, w.Body, want)
			}
		}
	}
	if len(te.calls) != 0 {
		t.Errorf("the tool server was called %d times", len(te.calls))
	}
	te.wantNoTrace(t)
}

// An account outside the whitelist is refused 403 tool_caller_not_allowed even
// when funded and acknowledged: a tool is priced 0, so the broker serves only the
// router. It is refused before its body is read, so nothing of it can be logged;
// nothing reaches the tool server, no row is written and nothing is counted.
func TestTool_NonWhitelistedAccount(t *testing.T) {
	for _, tt := range []struct {
		name    string
		account *contract.Account // nil = funded and acknowledged
	}{
		{name: "funded and acknowledged"},
		{name: "not acknowledged", account: &contract.Account{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			te := setupToolsEnv(t, false, "web-search", "web-fetch", "file-parse")
			if tt.account != nil {
				te.ctrl.SeedContractAccountCache(te.userAddr, tt.account)
			}
			beforeReq, beforeUnits := hourlyUnits(t, te.testEnv)
			before := rejectedTotal(t, te.testEnv, monitor.RejectionNotWhitelisted)
			for tool, input := range toolInputs {
				req := sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, tool, fmt.Sprintf(input, te.marker)))
				body := &countingBody{r: req.Body}
				req.Body = body
				w := httptest.NewRecorder()
				te.engine.ServeHTTP(w, req)
				te.wantError(t, w, http.StatusForbidden, "tool_caller_not_allowed")
				if body.n != 0 {
					t.Errorf("%s: %d bytes of the body were read before the refusal", tool, body.n)
				}
				if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceClient {
					t.Errorf("%s: %s = %q, want %q", tool, monitor.FailureSourceHeader, got, monitor.FailureSourceClient)
				}
			}
			if len(te.calls) != 0 {
				t.Errorf("the tool server was called %d times", len(te.calls))
			}
			if got := rejectedTotal(t, te.testEnv, monitor.RejectionNotWhitelisted) - before; got != float64(len(toolInputs)) {
				t.Errorf("recorded %v not_whitelisted rejections, want %d", got, len(toolInputs))
			}
			afterReq, afterUnits := hourlyUnits(t, te.testEnv)
			if afterReq != beforeReq || afterUnits != beforeUnits {
				t.Errorf("counted %d requests, %d units", afterReq-beforeReq, afterUnits-beforeUnits)
			}
			if rows := filterUserRequests(t, te.testEnv); len(rows) != 0 {
				t.Errorf("request rows written: %+v", rows)
			}
			te.wantNoTraceLeft(t)
		})
	}
}

// countingBody counts the bytes read from a request body.
type countingBody struct {
	r io.ReadCloser
	n int
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += n
	return n, err
}

func (b *countingBody) Close() error { return b.r.Close() }

// The whitelist gate runs before the per-user rate limit: a caller outside it is
// refused 403 every time, never 429.
func TestTool_NonWhitelistedRefusedBeforePerUserGates(t *testing.T) {
	te := setupToolsEnvWith(t, false, func(cfg *config.Config) {
		cfg.ConcurrencyLimit.PerUserRPM = 1
		cfg.ConcurrencyLimit.PerUserBurst = 1
	}, "web-search")
	before := rejectedTotal(t, te.testEnv, monitor.RejectionRateLimit)
	for i := 0; i < 3; i++ {
		w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", te.seal(t))
		te.wantError(t, w, http.StatusForbidden, "tool_caller_not_allowed")
	}
	if got := rejectedTotal(t, te.testEnv, monitor.RejectionRateLimit) - before; got != 0 {
		t.Errorf("recorded %v rate_limit rejections, want 0", got)
	}
	if len(te.calls) != 0 {
		t.Errorf("the tool server was called %d times", len(te.calls))
	}
}

var toolInputs = map[string]string{
	"web-search": `{"query":"%s"}`,
	"web-fetch":  `{"url":"https://%s.example","max_chars":20000}`,
	"file-parse": `{"filename":"%s.pdf","file_data":"JVBERi0="}`,
}

// One broker offers three tools: each has its own unit limit, and its usage is counted
// under its own name.
func TestTool_SeveralToolsOnOneBroker(t *testing.T) {
	for _, tt := range []struct {
		tool, replyTool, units string
		status                 int
	}{
		{"web-search", "web-search", "1", 200},
		{"web-fetch", "web-fetch", "1", 200},
		{"web-fetch", "web-fetch", "0", 200},
		{"web-fetch", "web-fetch", "2", 502},
		{"web-fetch", "web-search", "1", 502},
		{"file-parse", "file-parse", "200", 200},
		{"file-parse", "file-parse", "0", 200},
		{"file-parse", "file-parse", "201", 502},
		{"file-parse", "web-fetch", "1", 502},
	} {
		{
			t.Run(fmt.Sprintf("%s answered by %s, %s units", tt.tool, tt.replyTool, tt.units), func(t *testing.T) {
				te := setupToolsEnv(t, true, "web-search", "web-fetch", "file-parse")
				te.reply = func(w http.ResponseWriter) { _, _ = io.WriteString(w, te.result(tt.replyTool, tt.units)) }
				before := map[string][2]int64{}
				for tool := range toolInputs {
					r, u := hourlyToolUnits(t, te.testEnv, tool)
					before[tool] = [2]int64{r, u}
				}

				sc := te.sealTool(t, tt.tool, fmt.Sprintf(toolInputs[tt.tool], te.marker))
				w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", sc)
				if tt.status == 200 {
					var frame wire.Response
					if err := json.Unmarshal(w.Body.Bytes(), &frame); err != nil || w.Code != 200 {
						t.Fatalf("answered %d %s (%v)", w.Code, w.Body, err)
					}
					opened, err := wire.OpenResponseFor(wire.ProfileTool, sc.ephPriv, frame)
					if err != nil || string(opened["tool"]) != `"`+tt.tool+`"` || string(opened["usage"]) != `{"units":`+tt.units+`}` {
						t.Errorf("opened %v (%v)", opened, err)
					}
					var reqEnv wire.Request
					if err := json.Unmarshal(sc.envelope, &reqEnv); err != nil {
						t.Fatal(err)
					}
					if err := wire.MatchToolResponse(reqEnv, frame); err != nil {
						t.Errorf("MatchToolResponse: %v", err)
					}
				} else {
					te.wantError(t, w, tt.status, "tool_backend_failed")
				}

				for tool, b := range before {
					r, u := hourlyToolUnits(t, te.testEnv, tool)
					got := fmt.Sprintf("%d requests, %d units", r-b[0], u-b[1])
					want := "0 requests, 0 units"
					if tool == tt.tool && tt.status == 200 {
						want = "1 requests, " + tt.units + " units"
					}
					if got != want {
						t.Errorf("%s: recorded %s, want %s", tool, got, want)
					}
				}
				te.wantNoTrace(t)
			})
		}
	}
}

func TestTool_NewToolErrorsAndRefusals(t *testing.T) {
	te := setupToolsEnv(t, true, "web-search", "file-parse")
	input := fmt.Sprintf(toolInputs["file-parse"], te.marker)
	for code, status := range map[string]int{"unsupported_file_type": 400, "file_parse_failed": 400, "tool_busy": 429} {
		te.reply = func(w http.ResponseWriter) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"`+te.marker+`","type":"x","code":"`+code+`"}}`)
		}
		w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "file-parse", input))
		te.wantError(t, w, status, code)
		source := monitor.FailureSourceClient
		if status == http.StatusTooManyRequests {
			source = monitor.FailureSourceUpstream
		}
		if got := w.Header().Get(monitor.FailureSourceHeader); got != source {
			t.Errorf("%s: %s = %q, want %q", code, monitor.FailureSourceHeader, got, source)
		}
	}

	// Known, but not on this broker: the tool server must not see it.
	calls := len(te.calls)
	te.wantError(t, postSealed(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "web-fetch", `{"url":"`+te.marker+`"}`)), http.StatusNotFound, "unknown_tool")
	for _, tool := range []string{"web-fetch", "file-parse"} { // in the clear
		body := `{"tool":"` + tool + `","input":` + fmt.Sprintf(toolInputs[tool], te.marker) + `}`
		req := httptest.NewRequest("POST", "/v1/proxy/tools/run", strings.NewReader(body))
		req.Header.Set("Authorization", createAuthHeader(t, te.privateKey, te.providerAddr))
		w := httptest.NewRecorder()
		te.engine.ServeHTTP(w, req)
		te.wantError(t, w, http.StatusBadRequest, "encryption_required")
	}
	if len(te.calls) != calls {
		t.Errorf("the tool server was called for a refused request")
	}
	te.wantNoTrace(t)
}

// The largest sealed request of the contract, 16 MiB, passes and arrives whole.
func TestTool_LargestRequest(t *testing.T) {
	const limit = 16 << 20
	te := setupToolsEnv(t, true, "web-search", "file-parse")
	te.reply = func(w http.ResponseWriter) { _, _ = io.WriteString(w, te.result("file-parse", "200")) }
	// Sealing base64-encodes the input once more: 4 bytes for every 3.
	data := strings.Repeat("A", (limit-4096)/4*3)
	sc := te.sealTool(t, "file-parse", `{"filename":"`+te.marker+`","file_data":"`+data+`"}`)
	if n := len(sc.envelope); n > limit || n < limit-8192 {
		t.Fatalf("the sealed request is %d bytes, want just under %d", n, limit)
	}
	if w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", sc); w.Code != http.StatusOK {
		t.Fatalf("answered %d %s", w.Code, w.Body)
	}
	if n := te.calls[0].ContentLength; n < int64(len(data)) {
		t.Errorf("the tool server got %d bytes, want at least %d", n, len(data))
	}
	te.wantNoTrace(t)
}

// File parsing has its own cap: past it a file call gets 429 tool_busy without
// reaching the tool server, and searches and fetches still run. A finished call
// frees its slot.
func TestTool_FileParseCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		cap  int
	}{
		{"default", 8},
		{"configured", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := setupToolsEnvWith(t, true, func(cfg *config.Config) {
				if tc.name == "configured" {
					cfg.ConcurrencyLimit.MaxFileParseConcurrent = tc.cap
				}
			}, "web-search", "web-fetch", "file-parse")
			input := fmt.Sprintf(toolInputs["file-parse"], te.marker)

			// The first tc.cap file calls are held; any later one is answered at
			// once, so a broken cap fails the checks below instead of hanging.
			arrived := make(chan struct{}, tc.cap)
			release := make(chan struct{})
			var holding sync.Mutex
			held := 0
			te.replyTo = func(w http.ResponseWriter, body []byte) {
				var req struct {
					Tool string `json:"tool"`
				}
				_ = json.Unmarshal(body, &req)
				if req.Tool == "file-parse" {
					holding.Lock()
					hold := held < tc.cap
					if hold {
						held++
					}
					holding.Unlock()
					if hold {
						arrived <- struct{}{}
						<-release
					}
				}
				_, _ = io.WriteString(w, te.result(req.Tool, "1"))
			}

			holders := make([]*httptest.ResponseRecorder, tc.cap)
			var wg sync.WaitGroup
			for i := range holders {
				req := sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "file-parse", input))
				holders[i] = httptest.NewRecorder()
				wg.Add(1)
				go func(w *httptest.ResponseRecorder) {
					defer wg.Done()
					te.engine.ServeHTTP(w, req)
				}(holders[i])
			}
			released := false
			defer func() {
				if !released {
					close(release)
				}
				waitFor(t, &wg, "the held file calls")
			}()
			for range holders {
				select {
				case <-arrived:
				case <-time.After(10 * time.Second):
					t.Fatal("the file calls under the cap did not all reach the tool server")
				}
			}

			// serve runs one call against the full cap with a deadline: a call that
			// waited for a slot, rather than being refused or served at once, would
			// otherwise hang until the holders are released.
			serve := func(sc sealedClient) *httptest.ResponseRecorder {
				t.Helper()
				req := sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", sc)
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					te.engine.ServeHTTP(w, req)
				}()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					close(release)
					released = true
					<-done
					t.Fatal("a call waited while files filled the cap")
				}
				return w
			}

			te.mu.Lock()
			calls := len(te.calls)
			te.mu.Unlock()
			w := serve(te.sealTool(t, "file-parse", input))
			te.wantError(t, w, http.StatusTooManyRequests, "tool_busy")
			if !strings.Contains(w.Body.String(), `"type":"rate_limit_error"`) {
				t.Errorf("error type is not rate_limit_error: %s", w.Body)
			}
			if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceUpstream {
				t.Errorf("%s = %q, want %q", monitor.FailureSourceHeader, got, monitor.FailureSourceUpstream)
			}
			te.mu.Lock()
			if len(te.calls) != calls {
				t.Error("a file call over the cap reached the tool server")
			}
			te.mu.Unlock()
			if got := rejectedTotal(t, te.testEnv, monitor.RejectionToolConcurrency); got != 1 {
				t.Errorf("rejections under reason %q = %v, want 1", monitor.RejectionToolConcurrency, got)
			}
			// Labelled with the tool, like a tool_busy relayed from the tool server.
			if got := failureModel(t, te.testEnv, monitor.RejectionToolConcurrency); got != "file-parse" {
				t.Errorf("model label of the refusal = %q, want file-parse", got)
			}

			if w := serve(te.seal(t)); w.Code != http.StatusOK {
				t.Errorf("a search while files fill the cap: %d %s", w.Code, w.Body)
			}
			fetch := te.sealTool(t, "web-fetch", fmt.Sprintf(toolInputs["web-fetch"], te.marker))
			if w := serve(fetch); w.Code != http.StatusOK {
				t.Errorf("a fetch while files fill the cap: %d %s", w.Code, w.Body)
			}

			close(release)
			released = true
			waitFor(t, &wg, "the held file calls")
			for _, w := range holders {
				if w.Code != http.StatusOK {
					t.Errorf("a held file call: %d %s", w.Code, w.Body)
				}
			}
			if w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "file-parse", input)); w.Code != http.StatusOK {
				t.Errorf("a file call after the others finished: %d %s", w.Code, w.Body)
			}
			te.wantNoTrace(t)
		})
	}
}

// rejectedTotal is broker_requests_rejected_total for one reason.
func rejectedTotal(t *testing.T, env *testEnv, reason string) float64 {
	t.Helper()
	families, err := env.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "broker_requests_rejected_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "reason" && l.GetValue() == reason {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// failureModel is the model label of the broker_request_failures_total series
// with the given code.
func failureModel(t *testing.T, env *testEnv, code string) string {
	t.Helper()
	families, err := env.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "broker_request_failures_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["code"] == code {
				return labels["model"]
			}
		}
	}
	t.Fatalf("no broker_request_failures_total series with code %q", code)
	return ""
}

// waitFor waits for wg, and fails the test after 10s instead of hanging it.
func waitFor(t *testing.T, wg *sync.WaitGroup, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish", what)
	}
}
