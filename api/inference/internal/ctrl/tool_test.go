package ctrl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// toolMarker stands for the caller's content. It must reach the tool server and the
// client that opens the response, and nothing else.
const toolMarker = "MARKER-7f3a91"

const (
	toolPlainRequest = `{"tool":"web-search","input":{"query":"` + toolMarker + `"}}`
	toolPlainResult  = `{"tool":"web-search","output":{"sent_query":"` + toolMarker + `","redactions":[],"results":[]},"usage":{"units":1}}`
)

func newToolFixture(t *testing.T) (*e2eeTestFixture, *mockReconciliationDB) {
	t.Helper()
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search", ProviderType: constant.ProviderTypeDecentralized}
	recon := &mockReconciliationDB{}
	f.c.reconciliationDB = recon
	return f, recon
}

func (f *e2eeTestFixture) sealToolRequest(t *testing.T) []byte {
	t.Helper()
	var req wire.Request
	if err := json.Unmarshal([]byte(toolPlainRequest), &req); err != nil {
		t.Fatal(err)
	}
	sealed, err := wire.SealRequestFor(wire.ProfileTool, f.encPub, req, nil, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatalf("SealRequestFor(tool): %v", err)
	}
	return mustRaw(t, sealed)
}

// sealedToolCtx is a context as it stands after the proxy opened a sealed request.
func (f *e2eeTestFixture) sealedToolCtx(t *testing.T) (*gin.Context, *httptest.ResponseRecorder, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+toolRoute, nil)
	body, err := unsealOn(f.c, ctx, f.sealToolRequest(t))
	if err != nil {
		t.Fatalf("unseal: %v", err)
	}
	return ctx, rec, body
}

func toolHTTPResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func wantToolError(t *testing.T, rec *httptest.ResponseRecorder, want toolError) {
	t.Helper()
	var got struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("error body is not JSON: %v (%s)", err, rec.Body)
	}
	if rec.Code != want.status || len(got.Error) != 3 || got.Error["code"] != want.Code || got.Error["type"] != want.Type || got.Error["message"] != want.Message {
		t.Errorf("answered %d %s, want %d %+v", rec.Code, rec.Body, want.status, want)
	}
	if h := rec.Header().Get("ZG-Res-Key"); h != "" {
		t.Errorf("a failed call left ZG-Res-Key %q", h)
	}
	if strings.Contains(rec.Body.String(), toolMarker) {
		t.Errorf("the error carries content: %s", rec.Body)
	}
}

func TestUnsealToolRequestIsScopedToToolsRun(t *testing.T) {
	for path, ok := range map[string]bool{
		"/tools/run":          true,
		"/v1/tools/run":       true,
		"/chat/completions":   false,
		"/attestation/report": false,
		"/signature/x":        false,
	} {
		t.Run(path, func(t *testing.T) {
			f, _ := newToolFixture(t)
			out, err := unsealOn(f.c, newEmbeddingGinCtx(constant.ServicePrefix+path), f.sealToolRequest(t))
			if ok != (err == nil) {
				t.Fatalf("err = %v, want opened = %t", err, ok)
			}
			if ok != strings.Contains(string(out), toolMarker) {
				t.Errorf("opened body = %s", out)
			}
		})
	}
}

func TestResponseUnboundFields(t *testing.T) {
	for _, p := range []wire.Profile{wire.ProfileChat, wire.ProfileAnthropic, wire.ProfileImage, wire.ProfileSpeech, wire.ProfileEmbedding, wire.ProfileDecisions} {
		if got := responseUnboundFields(p); !slices.Equal(got, []string{"model", "x_0g_trace"}) {
			t.Errorf("%s: %v", p, got)
		}
	}
	if got := responseUnboundFields(wire.ProfileTool); !slices.Equal(got, []string{"x_0g_trace"}) {
		t.Errorf("tool: %v", got)
	}
}

func TestPrepareHTTPRequestForwardsOnlyAllowedToolHeaders(t *testing.T) {
	f, _ := newToolFixture(t)
	ctx := newGinCtx()
	for k, v := range map[string]string{
		"Content-Type": "application/json", "Accept": "application/json",
		"Authorization": "Bearer app-sk-x", "Address": "0xabc", "X-Forwarded-For": "1.2.3.4",
		"User-Agent": "someone", "Cookie": "a=b", "X-Request-Id": "r1", "Vllm-Proxy": "true",
	} {
		ctx.Request.Header.Set(k, v)
	}
	req, err := f.c.PrepareHTTPRequest(ctx, "http://tool-server:8080/tools/run?q="+toolMarker, []byte(`{"tool":"web-search","input":{"query":"q"},"user":"0xabc"}`), constant.ServiceTypeTool)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := io.ReadAll(req.Body); err != nil || string(body) != `{"input":{"query":"q"},"tool":"web-search"}` {
		t.Errorf("forwarded body = %s (%v), want tool and input only", body, err)
	}
	for k := range req.Header {
		// Accept-Encoding is the broker's own.
		if k != "Content-Type" && k != "Accept" && k != "Accept-Encoding" {
			t.Errorf("forwarded %s: %v", k, req.Header[k])
		}
	}
	if req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Accept") != "application/json" {
		t.Errorf("an allowed header is missing: %v", req.Header)
	}
	if req.URL.RawQuery != "" {
		t.Errorf("the query string was forwarded: %s", req.URL.RawQuery)
	}
}

func TestCheckToolResponse(t *testing.T) {
	for _, tt := range []struct {
		name, resp string
		units      int64 // -1 = refused
	}{
		{"one unit", toolPlainResult, 1},
		{"no result found", `{"tool":"web-search","output":{},"usage":{"units":0}}`, 0},
		{"extra fields", `{"tool":"web-search","output":{},"usage":{"units":1,"debug":"` + toolMarker + `"},"debug":"` + toolMarker + `"}`, 1},
		{"not JSON", toolMarker, -1},
		{"null", `null`, -1},
		{"tool missing", `{"output":{},"usage":{"units":1}}`, -1},
		{"another tool", `{"tool":"file-parse","output":{},"usage":{"units":1}}`, -1},
		{"output missing", `{"tool":"web-search","usage":{"units":1}}`, -1},
		{"output null", `{"tool":"web-search","output":null,"usage":{"units":1}}`, -1},
		{"output a string", `{"tool":"web-search","output":"","usage":{"units":1}}`, -1},
		{"output an array", `{"tool":"web-search","output":[],"usage":{"units":1}}`, -1},
		{"usage missing", `{"tool":"web-search","output":{}}`, -1},
		{"units missing", `{"tool":"web-search","output":{},"usage":{}}`, -1},
		{"units null", `{"tool":"web-search","output":{},"usage":{"units":null}}`, -1},
		{"units negative", `{"tool":"web-search","output":{},"usage":{"units":-1}}`, -1},
		{"units over the limit", `{"tool":"web-search","output":{},"usage":{"units":2}}`, -1},
		{"units fractional", `{"tool":"web-search","output":{},"usage":{"units":0.5}}`, -1},
		{"units a string", `{"tool":"web-search","output":{},"usage":{"units":"1"}}`, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool, units, frame, err := checkToolResponse([]byte(toolPlainRequest), []byte(tt.resp))
			if tt.units < 0 {
				if err == nil {
					t.Fatalf("accepted: %s", frame)
				}
				if strings.Contains(err.Error(), toolMarker) {
					t.Errorf("the error quotes the response: %v", err)
				}
				return
			}
			if err != nil || tool != "web-search" || units != tt.units {
				t.Fatalf("got %q, %d, %v", tool, units, err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(frame, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != 3 || strings.Contains(string(frame), "debug") {
				t.Errorf("the frame keeps fields outside the contract: %s", frame)
			}
		})
	}

	// A known tool, but not the one requested.
	if _, _, _, err := checkToolResponse([]byte(`{"tool":"file-parse"}`), []byte(toolPlainResult)); err == nil {
		t.Error("a result of another tool was accepted")
	}
	if _, _, _, err := checkToolResponse([]byte(`{"tool":"other"}`), []byte(`{"tool":"other","output":{},"usage":{"units":1}}`)); err == nil {
		t.Error("a tool with no known unit limit was accepted")
	}
}

func TestCheckToolResponseUnitLimits(t *testing.T) {
	for tool, limit := range map[string]int64{"web-search": 1, "web-fetch": 1, "file-parse": 200} {
		for units, ok := range map[int64]bool{0: true, limit: true, limit + 1: false} {
			resp := fmt.Sprintf(`{"tool":%q,"output":{},"usage":{"units":%d}}`, tool, units)
			if _, got, _, err := checkToolResponse([]byte(fmt.Sprintf(`{"tool":%q}`, tool)), []byte(resp)); ok != (err == nil) || ok && got != units {
				t.Errorf("%s, %d units: got %d, %v; want accepted = %t", tool, units, got, err, ok)
			}
		}
	}
}

func TestAcceptTool(t *testing.T) {
	multi := config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search", ModelPricing: []config.ModelPricingEntry{{Model: "web-search"}, {Model: "file-parse"}}}
	if err := multi.BuildModelPricingMap(); err != nil {
		t.Fatal(err)
	}
	single := config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search"}
	for _, tt := range []struct {
		name    string
		svc     config.Service
		body    string
		tool    string    // "" = refused
		refusal toolError // when refused
	}{
		{"default tool", multi, `{"tool":"web-search"}`, "web-search", toolError{}},
		{"second tool", multi, `{"tool":"file-parse"}`, "file-parse", toolError{}},
		{"known but not offered", multi, `{"tool":"web-fetch"}`, "", errUnknownTool},
		{"unknown", multi, `{"tool":"` + toolMarker + `"}`, "", errUnknownTool},
		{"no tool named", multi, `{"input":{}}`, "", errToolNameInvalid},
		{"empty", multi, `{"tool":""}`, "", errToolNameInvalid},
		{"null", multi, `{"tool":null}`, "", errToolNameInvalid},
		{"not a string", multi, `{"tool":1}`, "", errToolNameInvalid},
		{"not an object", multi, `[]`, "", errToolNameInvalid},
		// Only the exact key is the tool: it is the one the protocol binds and
		// the only one the tool server gets.
		{"another spelling of the key", multi, `{"Tool":"web-search"}`, "", errToolNameInvalid},
		{"two spellings of the key", multi, `{"tool":"file-parse","TOOL":"web-search"}`, "file-parse", toolError{}},
		// `model` is the field `tool` replaced (contract 3.1).
		{"named by model", multi, `{"model":"web-search"}`, "", errToolModelField},
		{"tool and model", multi, `{"tool":"web-search","model":"web-search"}`, "", errToolModelField},
		{"single tool", single, `{"tool":"web-search"}`, "web-search", toolError{}},
		{"single tool, another asked", single, `{"tool":"file-parse"}`, "", errUnknownTool},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := newToolFixture(t)
			f.c.Service = tt.svc
			gin.SetMode(gin.TestMode)
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+toolRoute, nil)
			if got := f.c.AcceptTool(ctx, []byte(tt.body)); got != (tt.tool != "") {
				t.Fatalf("accepted = %t", got)
			}
			if got := ctx.GetString(CtxKeyResolvedModel); got != tt.tool {
				t.Errorf("resolved %q, want %q", got, tt.tool)
			}
			if got := f.c.RequestedModel(ctx, []byte(tt.body)); got != tt.tool {
				t.Errorf("requested model %q, want %q", got, tt.tool)
			}
			if tt.tool == "" {
				wantToolError(t, rec, tt.refusal)
				if got := ctx.GetString(monitor.CtxKeyFailureSource); got != monitor.FailureSourceClient {
					t.Errorf("failure source = %q, want the client", got)
				}
			}
		})
	}
}

func TestHandleToolResponse(t *testing.T) {
	for _, units := range []string{"1", "0"} {
		t.Run(units+" units", func(t *testing.T) {
			f, recon := newToolFixture(t)
			ctx, rec, body := f.sealedToolCtx(t)
			result := strings.Replace(toolPlainResult, `"units":1`, `"units":`+units, 1)
			if err := f.c.handleToolResponse(ctx, toolHTTPResponse(200, result), body, model.Request{IsWhitelisted: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.c.GetChatSignature(rec.Header().Get("ZG-Res-Key")); err != nil {
				t.Errorf("ZG-Res-Key does not resolve to a signature: %v", err)
			}
			if strings.Contains(rec.Body.String(), toolMarker) {
				t.Fatalf("the result left in the clear: %s", rec.Body)
			}
			if len(recon.calls) != 1 {
				t.Fatalf("recorded %d usage rows, want 1", len(recon.calls))
			}
			row := recon.calls[0]
			if row.Unit != "units" || row.InputCount != 0 || row.OutputCount != int64(units[0]-'0') || row.Model != "web-search" || row.RequestCount != 1 {
				t.Errorf("usage row = %+v", row)
			}
		})
	}
}

// Whatever goes wrong, the caller gets a fixed error, no result and no handle, and
// nothing is recorded.
func TestHandleToolResponseFailsClosed(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result string
		breakC func(*Ctrl)
	}{
		{name: "invalid units", result: strings.Replace(toolPlainResult, `"units":1`, `"units":2`, 1)},
		{name: "another tool", result: strings.Replace(toolPlainResult, `web-search`, `other`, 1)},
		{name: "signer unavailable", result: toolPlainResult, breakC: func(c *Ctrl) { c.teeService.ProviderSigner = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, recon := newToolFixture(t)
			ctx, rec, body := f.sealedToolCtx(t)
			if tt.breakC != nil {
				tt.breakC(f.c)
			}
			err := f.c.handleToolResponse(ctx, toolHTTPResponse(200, tt.result), body, model.Request{IsWhitelisted: true})
			if err == nil || strings.Contains(err.Error(), toolMarker) {
				t.Errorf("err = %v", err)
			}
			wantToolError(t, rec, errToolBackendFailed)
			if len(recon.calls) != 0 {
				t.Errorf("recorded usage for a failed call: %+v", recon.calls)
			}
		})
	}

	t.Run("request not sealed", func(t *testing.T) {
		f, recon := newToolFixture(t)
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+toolRoute, nil)
		if err := f.c.handleToolResponse(ctx, toolHTTPResponse(200, toolPlainResult), []byte(toolPlainRequest), model.Request{IsWhitelisted: true}); err == nil {
			t.Error("want an error")
		}
		wantToolError(t, rec, errToolEncryptionRequired)
		if len(recon.calls) != 0 {
			t.Errorf("recorded usage: %+v", recon.calls)
		}
	})
}

func TestHandleToolServiceError(t *testing.T) {
	body := func(code string) string {
		return `{"error":{"message":"` + toolMarker + `","type":"` + toolMarker + `","code":"` + code + `"}}`
	}
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   toolError
		source string
	}{
		{"invalid input", 400, body("invalid_tool_input"), toolServerErrors["invalid_tool_input"], monitor.FailureSourceClient},
		{"empty query", 400, body("query_empty_after_redaction"), toolServerErrors["query_empty_after_redaction"], monitor.FailureSourceClient},
		{"unsupported file", 400, body("unsupported_file_type"), toolServerErrors["unsupported_file_type"], monitor.FailureSourceClient},
		{"unreadable file", 400, body("file_parse_failed"), toolServerErrors["file_parse_failed"], monitor.FailureSourceClient},
		{"unknown tool", 404, body("unknown_tool"), toolServerErrors["unknown_tool"], monitor.FailureSourceClient},
		{"busy", 429, body("tool_busy"), toolError{429, "The tool is busy. Try again later.", "rate_limit_error", "tool_busy"}, monitor.FailureSourceUpstream},
		{"429 without a known code", 429, body("rate_limited"), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"backend failed", 502, body("tool_backend_failed"), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"unknown code", 400, body(toolMarker), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"not JSON", 500, toolMarker, errToolBackendFailed, monitor.FailureSourceUpstream},
		{"empty", 503, "", errToolBackendFailed, monitor.FailureSourceUpstream},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := newToolFixture(t)
			ctx, rec, _ := f.sealedToolCtx(t)
			if err := f.c.handleToolServiceError(ctx, toolHTTPResponse(tt.status, tt.body)); err != nil {
				t.Fatal(err)
			}
			wantToolError(t, rec, tt.want)
			if got := ctx.GetString(monitor.CtxKeyFailureSource); got != tt.source {
				t.Errorf("failure source = %q, want %q", got, tt.source)
			}
			if got := ctx.GetBool("ignoreError"); got != (tt.want.status < 500) {
				t.Errorf("ignoreError = %t for status %d", got, tt.want.status)
			}
		})
	}
}

func TestFailToolTransportDropsTheCause(t *testing.T) {
	f, _ := newToolFixture(t)
	ctx, rec, _ := f.sealedToolCtx(t)
	err := f.c.failToolTransport(ctx, errors.New(`malformed HTTP response "`+toolMarker+`"`))
	if err == nil || strings.Contains(err.Error(), toolMarker) {
		t.Errorf("err = %v", err)
	}
	wantToolError(t, rec, errToolBackendFailed)
}

func TestFailToolTransportAttributesACallerHangUpToTheCaller(t *testing.T) {
	for want, cause := range map[string]error{
		monitor.FailureSourceClient:   context.Canceled,
		monitor.FailureSourceUpstream: context.DeadlineExceeded,
	} {
		f, _ := newToolFixture(t)
		ctx, _, _ := f.sealedToolCtx(t)
		_ = f.c.failToolTransport(ctx, &url.Error{Op: "Post", Err: cause})
		if got := ctx.GetString(monitor.CtxKeyFailureSource); got != want {
			t.Errorf("%v: failure source = %q, want %q", cause, got, want)
		}
		if got := ctx.GetBool("ignoreError"); got != (want == monitor.FailureSourceClient) {
			t.Errorf("%v: ignoreError = %t", cause, got)
		}
	}
}

func TestToolBillingUnit(t *testing.T) {
	if got := constant.DefaultBillingUnitForService(constant.ServiceTypeTool); got != "units" {
		t.Errorf("default unit = %q, want units", got)
	}
}

func TestToolServiceRefusesAsyncJobs(t *testing.T) {
	f, _ := newToolFixture(t)
	for _, svcType := range []string{constant.ServiceTypeTextToImage, constant.ServiceTypeImageEditing} {
		if f.c.RefuseAsync(svcType, "application/json", []byte(toolPlainRequest)) == "" {
			t.Errorf("an async %s job was accepted", svcType)
		}
	}
}

// Off a tool service RequestedModel reads the body's model, as ExtractModelName
// does, and ignores the context: the resolved model is not set when it is read.
func TestRequestedModelOffToolService(t *testing.T) {
	c := &Ctrl{Service: config.Service{Type: constant.ServiceTypeChatbot, ModelType: "default-model"}}
	for _, tt := range []struct {
		name, contentType, body, want string
	}{
		{"JSON", "application/json", `{"model":"asked-model","messages":[]}`, "asked-model"},
		{"no model", "application/json", `{"messages":[]}`, ""},
		{"multipart", "multipart/form-data; boundary=b", "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nasked-model\r\n--b--\r\n", "asked-model"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/proxy/chat/completions", nil)
			ctx.Request.Header.Set("Content-Type", tt.contentType)
			ctx.Set(CtxKeyResolvedModel, "resolved-model")
			if got := c.RequestedModel(ctx, []byte(tt.body)); got != tt.want {
				t.Errorf("RequestedModel = %q, want %q", got, tt.want)
			}
		})
	}
}

// The check, run once opening has failed, applies to sealed envelopes on /tools/run only.
func TestRefuseUnnamedSealedTool(t *testing.T) {
	c := &Ctrl{Service: config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search"}}
	unnamed := `{"input":"x","_e2ee":{}}`
	for _, tt := range []struct {
		name, path, body string
		refused          bool
	}{
		{"named", toolRoute, `{"tool":"web-search","input":"x","_e2ee":{}}`, false},
		{"missing", toolRoute, unnamed, true},
		{"null", toolRoute, `{"tool":null,"_e2ee":{}}`, true},
		{"empty", toolRoute, `{"tool":"","_e2ee":{}}`, true},
		{"not a string", toolRoute, `{"tool":1,"_e2ee":{}}`, true},
		{"not sealed", toolRoute, `{"input":"_e2ee"}`, false},
		{"another route", "/chat/completions", unnamed, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			if got := c.RefuseUnnamedSealedTool(ctx, tt.path, []byte(tt.body)); got != tt.refused {
				t.Fatalf("refused = %t, want %t", got, tt.refused)
			}
			if tt.refused {
				wantToolError(t, rec, errToolNameInvalid)
			}
		})
	}
}

// On the tool profile the §8 binding hash, which canonicalizes the AAD without a
// limit, runs only once the envelope has opened; on the others it still runs first.
// An emptied ciphertext fails both, so the error says which ran first.
func TestOpenSealedEnvelope_BindingOrder(t *testing.T) {
	// Every other profile the broker opens (profileForRequest and the async path)
	// keeps the hash first. Its checks are never reached here, so a chat envelope
	// serves for all of them.
	for _, p := range []wire.Profile{wire.ProfileChat, wire.ProfileAnthropic, wire.ProfileEmbedding, wire.ProfileDecisions,
		wire.ProfileImage, wire.ProfileAsyncImage, wire.ProfileSpeech} {
		t.Run("hash first/"+string(p), func(t *testing.T) {
			testBindingFirst(t, p)
		})
	}
	for _, tt := range []struct {
		profile    wire.Profile
		sealed     func(f *e2eeTestFixture) []byte
		wantPrefix string
	}{
		{wire.ProfileTool, func(f *e2eeTestFixture) []byte { return f.sealToolRequest(t) }, "unseal request: "},
		{wire.ProfileChat, func(f *e2eeTestFixture) []byte { return f.sealRequest(t, f.signerAddr) }, "compute e2ee request binding: "},
	} {
		t.Run(string(tt.profile), func(t *testing.T) {
			f, _ := newToolFixture(t)
			var env wire.Request
			if err := json.Unmarshal(tt.sealed(f), &env); err != nil {
				t.Fatal(err)
			}
			e2ee, err := env.E2EE()
			if err != nil {
				t.Fatal(err)
			}

			// Well-formed: opens, and the hash is the envelope's binding hash.
			_, _, got, err := f.c.openSealedEnvelope(tt.profile, env, e2ee)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if want, _ := proof.FrameBindingHash(env); got != want {
				t.Errorf("binding hash = %x, want %x", got, want)
			}

			env["_e2ee"] = withoutCiphertext(t, env["_e2ee"])
			if _, _, _, err := f.c.openSealedEnvelope(tt.profile, env, e2ee); err == nil || !strings.HasPrefix(err.Error(), tt.wantPrefix) {
				t.Errorf("emptied ciphertext: err = %v, want prefix %q", err, tt.wantPrefix)
			}
		})
	}
}

func withoutCiphertext(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	meta["ciphertext"] = json.RawMessage(`""`)
	return mustRaw(t, meta)
}

func testBindingFirst(t *testing.T, p wire.Profile) {
	f, _ := newToolFixture(t)
	var env wire.Request
	if err := json.Unmarshal(f.sealRequest(t, f.signerAddr), &env); err != nil {
		t.Fatal(err)
	}
	e2ee, err := env.E2EE()
	if err != nil {
		t.Fatal(err)
	}
	env["_e2ee"] = withoutCiphertext(t, env["_e2ee"])
	if _, _, _, err := f.c.openSealedEnvelope(p, env, e2ee); err == nil || !strings.HasPrefix(err.Error(), "compute e2ee request binding: ") {
		t.Errorf("emptied ciphertext: err = %v, want the binding hash first", err)
	}
}

// A sealed tool request whose cleartext is over the tool profile's bound is refused
// by OpenRequestFor's size check, quickly and before the binding hash, which would
// canonicalize the whole object (seconds for one this wide). The error pins the
// refusal; the time pins that nothing canonicalized the object first, the broker
// (TestOpenSealedEnvelope_BindingOrder pins its order without timing) or the
// protocol.
func TestOpenSealedEnvelope_WideToolCleartextIsRefusedFirst(t *testing.T) {
	f, _ := newToolFixture(t)
	var env wire.Request
	if err := json.Unmarshal(f.sealToolRequest(t), &env); err != nil {
		t.Fatal(err)
	}
	e2ee, err := env.E2EE()
	if err != nil {
		t.Fatal(err)
	}
	var wide strings.Builder
	wide.WriteByte('{')
	for i := 0; i < 60000; i++ {
		if i > 0 {
			wide.WriteByte(',')
		}
		fmt.Fprintf(&wide, `"k%d":0`, i)
	}
	wide.WriteByte('}')
	env["wide"] = json.RawMessage(wide.String())

	start := time.Now()
	_, _, _, err = f.c.openSealedEnvelope(wire.ProfileTool, env, e2ee)
	took := time.Since(start)
	if err == nil || !strings.HasPrefix(err.Error(), "unseal request: ") || !strings.Contains(err.Error(), "outside its ciphertext") {
		t.Fatalf("err = %v, want the size refusal from opening", err)
	}
	if took > time.Second {
		t.Errorf("refusing took %v; the cleartext was canonicalized before the size check", took)
	}
}
