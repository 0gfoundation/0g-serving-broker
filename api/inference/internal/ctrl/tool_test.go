package ctrl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	return f.sealToolRequestOf(t, toolPlainRequest)
}

func (f *e2eeTestFixture) sealToolRequestOf(t *testing.T, plain string) []byte {
	t.Helper()
	var req wire.Request
	if err := json.Unmarshal([]byte(plain), &req); err != nil {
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
	return f.sealedToolCtxOf(t, toolPlainRequest)
}

func (f *e2eeTestFixture) sealedToolCtxOf(t *testing.T, plain string) (*gin.Context, *httptest.ResponseRecorder, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
	body, err := unsealOn(f.c, ctx, f.sealToolRequestOf(t, plain))
	if err != nil {
		t.Fatalf("unseal: %v", err)
	}
	if !f.c.AcceptTool(ctx, body) {
		t.Fatalf("the sealed request was refused: %s", rec.Body)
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
			tool, units, frame, err := checkToolResponse("web-search", []byte(tt.resp))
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
	if _, _, _, err := checkToolResponse("file-parse", []byte(toolPlainResult)); err == nil {
		t.Error("a result of another tool was accepted")
	}
	if _, _, _, err := checkToolResponse("", []byte(toolPlainResult)); err == nil {
		t.Error("a result for a request that named no tool was accepted")
	}
	if _, _, _, err := checkToolResponse("other", []byte(`{"tool":"other","output":{},"usage":{"units":1}}`)); err == nil {
		t.Error("a tool with no known unit limit was accepted")
	}
}

func TestCheckToolResponseUnitLimits(t *testing.T) {
	for tool, limit := range map[string]int64{"web-search": 1, "web-fetch": 1, "file-parse": 200} {
		for units, ok := range map[int64]bool{0: true, limit: true, limit + 1: false} {
			resp := fmt.Sprintf(`{"tool":%q,"output":{},"usage":{"units":%d}}`, tool, units)
			if _, got, _, err := checkToolResponse(tool, []byte(resp)); ok != (err == nil) || ok && got != units {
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
			ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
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
				// An unknown tool is the provider's: the router chose it by its
				// listing (contract 10). A malformed name is the caller's.
				want := monitor.FailureSourceClient
				if tt.refusal == errUnknownTool {
					want = monitor.FailureSourceUpstream
				}
				if got := ctx.GetString(monitor.CtxKeyFailureSource); got != want || rec.Header().Get(monitor.FailureSourceHeader) != want {
					t.Errorf("failure source = %q, header %q, want %q", got, rec.Header().Get(monitor.FailureSourceHeader), want)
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
		ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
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
		{"unknown tool", 404, body("unknown_tool"), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"busy", 429, body("tool_busy"), toolError{429, "The tool is busy. Try again later.", "rate_limit_error", "tool_busy"}, monitor.FailureSourceUpstream},
		{"429 without a known code", 429, body("rate_limited"), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"backend failed", 502, body("tool_backend_failed"), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"unknown code", 400, body(toolMarker), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"not JSON", 500, toolMarker, errToolBackendFailed, monitor.FailureSourceUpstream},
		{"empty", 503, "", errToolBackendFailed, monitor.FailureSourceUpstream},
		// A code is taken only under the status the tool server reports it with.
		{"500 with a caller's code", 500, body("invalid_tool_input"), errToolBackendFailed, monitor.FailureSourceUpstream},
		{"400 with tool_busy", 400, body("tool_busy"), errToolBackendFailed, monitor.FailureSourceUpstream},
		// Only the first 64 KiB is read for the code; past that the body is not JSON.
		{"code past the read bound", 400, `{"error":{"pad":"` + strings.Repeat("a", maxToolErrorBody) + `","code":"invalid_tool_input"}}`, errToolBackendFailed, monitor.FailureSourceUpstream},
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
			// On the response itself, with no metrics middleware in the chain.
			if got := rec.Header().Get(monitor.FailureSourceHeader); got != tt.source {
				t.Errorf("%s = %q, want %q", monitor.FailureSourceHeader, got, tt.source)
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
		// A hang-up is answered and logged once, at Warn, so no error comes back
		// for the proxy to log again.
		if err := f.c.failToolTransport(ctx, &url.Error{Op: "Post", Err: cause}); (err == nil) != (want == monitor.FailureSourceClient) {
			t.Errorf("%v: err = %v", cause, err)
		}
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
// does, and ignores the context: the request row records the requested id as
// sent, not what billing resolves it to.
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
		want             toolError
		message          string // the literal text the caller reads
	}{
		{"named", ToolRoute, `{"tool":"web-search","input":"x","_e2ee":{}}`, false, toolError{}, ""},
		// A `model` added to an envelope that names its tool is what makes it
		// fail to open: an e2ee error, not the caller's format (contract 3.1).
		{"named, with model too", ToolRoute, `{"tool":"web-search","model":"web-search","input":"x","_e2ee":{}}`, false, toolError{}, ""},
		{"missing", ToolRoute, unnamed, true, errToolNameInvalid, "The tool field must name a tool."},
		{"null", ToolRoute, `{"tool":null,"_e2ee":{}}`, true, errToolNameInvalid, "The tool field must name a tool."},
		{"empty", ToolRoute, `{"tool":"","_e2ee":{}}`, true, errToolNameInvalid, "The tool field must name a tool."},
		{"not a string", ToolRoute, `{"tool":1,"_e2ee":{}}`, true, errToolNameInvalid, "The tool field must name a tool."},
		{"named by model, as before v2", ToolRoute, `{"model":"web-search","_e2ee":{}}`, true, errToolModelField, "Name the tool with the tool field, not model."},
		{"not sealed", ToolRoute, `{"input":"_e2ee"}`, false, toolError{}, ""},
		// Not JSON (a multipart form with an _e2ee part): the e2ee error answers it.
		{"not JSON", ToolRoute, "--b\r\nContent-Disposition: form-data; name=\"_e2ee\"\r\n\r\n{}\r\n--b--\r\n", false, toolError{}, ""},
		{"another route", "/chat/completions", unnamed, false, toolError{}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			if got := c.RefuseUnnamedSealedTool(ctx, tt.path, []byte(tt.body)); got != tt.refused {
				t.Fatalf("refused = %t, want %t", got, tt.refused)
			}
			if !tt.refused {
				if rec.Body.Len() != 0 {
					t.Errorf("wrote %s, want nothing", rec.Body)
				}
				return
			}
			wantToolError(t, rec, tt.want)
			if source, _ := ctx.Get(monitor.CtxKeyFailureSource); source != monitor.FailureSourceClient {
				t.Errorf("failure source = %v, want %q", source, monitor.FailureSourceClient)
			}
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"invalid_tool_input"`) || !strings.Contains(rec.Body.String(), tt.message) {
				t.Errorf("answered %d %s, want 400 invalid_tool_input saying %q", rec.Code, rec.Body, tt.message)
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

// On a tool service a key_id that is not 8 bytes of base64url is malformed, not a
// stale key: it must not read as the 409 the gateway re-seals on. A well-formed
// foreign key_id is still the mismatch, and other services keep the mismatch.
func TestVerifyEncKeyID_MalformedOnToolService(t *testing.T) {
	foreign := base64.RawURLEncoding.EncodeToString([]byte("12345678"))
	for _, tt := range []struct {
		name         string
		svcType      string
		keyID        string
		wantMismatch bool
	}{
		{"tool, not base64url", constant.ServiceTypeTool, "!!!!!!!!!!!", false},
		{"tool, 7 bytes", constant.ServiceTypeTool, base64.RawURLEncoding.EncodeToString([]byte("1234567")), false},
		{"tool, padded", constant.ServiceTypeTool, foreign + "=", false},
		{"tool, 9 bytes", constant.ServiceTypeTool, base64.RawURLEncoding.EncodeToString([]byte("123456789")), false},
		{"tool, 32 bytes", constant.ServiceTypeTool, base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), false},
		{"tool, foreign key", constant.ServiceTypeTool, foreign, true},
		{"tool, empty", constant.ServiceTypeTool, "", false},
		{"chatbot, not base64url", constant.ServiceTypeChatbot, "!!!!!!!!!!!", true},
		{"chatbot, empty", constant.ServiceTypeChatbot, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := newToolFixture(t)
			f.c.Service.Type = tt.svcType
			err := f.c.verifyEncKeyID(tt.keyID)
			if err == nil || errors.Is(err, ErrE2EEKeyMismatch) != tt.wantMismatch {
				t.Errorf("err = %v, want mismatch %v", err, tt.wantMismatch)
			}
		})
	}
	// The current key is accepted however it is spelled, and a stale one is named
	// in its canonical form, not as sent.
	f, _ := newToolFixture(t)
	current := base64.RawURLEncoding.EncodeToString(f.c.teeService.KeyID)
	// The last character carries 2 bits past the 8 bytes; the protocol's decoder,
	// like the broker's, ignores them.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	trailing := current[:10] + string(alphabet[strings.IndexByte(alphabet, current[10])^1])
	for _, spelled := range []string{current, current[:5] + "\r\n" + current[5:], trailing} {
		if err := f.c.verifyEncKeyID(spelled); err != nil {
			t.Errorf("current key spelled %q: %v", spelled, err)
		}
	}
	// Other services still compare the string as sent.
	f.c.Service.Type = constant.ServiceTypeChatbot
	if err := f.c.verifyEncKeyID(current[:5] + "\n" + current[5:]); !errors.Is(err, ErrE2EEKeyMismatch) {
		t.Errorf("chatbot, current key with a newline: err = %v, want the mismatch", err)
	}
	f.c.Service.Type = constant.ServiceTypeTool
	err := f.c.verifyEncKeyID(foreign[:5] + strings.Repeat("\n", 1000) + foreign[5:])
	if !errors.Is(err, ErrE2EEKeyMismatch) || len(err.Error()) > 200 || !strings.Contains(err.Error(), `"`+foreign+`"`) {
		t.Errorf("stale key with newlines: err = %v", err)
	}
}

// Unsealing a ~14 MiB sealed tool request (an 8 MiB file) allocates about 4
// times its body, 1.5 of them in protocol code. The test measures that share by
// making the same protocol calls the broker makes, in the same order (keep them in
// step with MaybeUnsealRequest and openSealedEnvelope), and caps
// only what the broker allocates on top, so a protocol bump that allocates more
// does not fail it. The cap catches any extra broker allocation over about half the body:
// one more copy of the body or of the decoded input. It counts what is allocated,
// not what is held at once. A build with the race detector, or with gcflags that
// include -N or -l (as debuggers use), keeps copies the compiler otherwise
// removes, so the test skips there.
func TestUnsealToolRequest_AllocationCap(t *testing.T) {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if (s.Key == "-race" && s.Value == "true") || (s.Key == "-gcflags" && disablesOptimization(s.Value)) {
				t.Skipf("built with %s=%s, which allocates differently", s.Key, s.Value)
			}
		}
	}
	f, _ := newToolFixture(t)
	data := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 8<<20))
	in, err := json.Marshal(map[string]string{"filename": "a.pdf", "file_data": data})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := wire.SealRequestFor(wire.ProfileTool, f.encPub, wire.Request{"tool": json.RawMessage(`"file-parse"`), "input": in}, nil, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatal(err)
	}
	body := mustRaw(t, sealed)
	var env wire.Request
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)

	allocated := func(fn func() error) uint64 {
		t.Helper()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := fn(); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	protocol := allocated(func() error {
		if _, err := wire.NewResponseSealer(f.clientEphPub); err != nil {
			return err
		}
		opened, _, err := wire.OpenRequestForWithBinding(wire.ProfileTool, f.c.teeService.EncPrivateKey, env)
		if err != nil {
			return err
		}
		_, _, err = wire.TakeResponseBind(wire.ProfileTool, opened)
		return err
	})
	total := allocated(func() error { _, err := unsealOn(f.c, ctx, body); return err })
	n := float64(len(body))
	broker := float64(total) - float64(protocol)
	t.Logf("allocated %.2fx the body: %.2fx in the protocol, %.2fx in the broker", float64(total)/n, float64(protocol)/n, broker/n)
	if broker > 3*n {
		t.Errorf("the broker allocated %.2fx the body on top of the protocol's %.2fx; the cap is 3x", broker/n, float64(protocol)/n)
	}
	// What a concurrent file upload holds is the whole: a protocol bump that
	// copies the decoded ciphertext (about 0.75x the body) once more shows here.
	if float64(total) > 4.5*n {
		t.Errorf("unsealing allocated %.2fx the body; the cap is 4.5x", float64(total)/n)
	}
}

// A tool request's `_e2ee` members other than key_id, signer_addr and
// client_eph_pub are not decoded before the protocol's 16 KiB bound: a
// sealed_fields of millions of "" (about 33x the body once decoded) is refused
// by that bound, having cost little more than the body itself.
func TestUnsealToolRequest_HugeSealedFieldsIsRefusedCheaply(t *testing.T) {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if (s.Key == "-race" && s.Value == "true") || (s.Key == "-gcflags" && disablesOptimization(s.Value)) {
				t.Skipf("built with %s=%s, which allocates differently", s.Key, s.Value)
			}
		}
	}
	f, _ := newToolFixture(t)
	var env map[string]json.RawMessage
	if err := json.Unmarshal(f.sealToolRequest(t), &env); err != nil {
		t.Fatal(err)
	}
	var e2ee map[string]json.RawMessage
	if err := json.Unmarshal(env["_e2ee"], &e2ee); err != nil {
		t.Fatal(err)
	}
	huge := make([]byte, 0, 24<<20)
	huge = append(huge, '[')
	for len(huge) < 24<<20 {
		huge = append(huge, `"",`...)
	}
	huge = append(huge, `""]`...)
	e2ee["sealed_fields"] = huge
	env["_e2ee"] = mustRaw(t, e2ee)
	body := mustRaw(t, env)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := unsealOn(f.c, ctx, body)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "outside its ciphertext") {
		t.Fatalf("err = %v, want the protocol's size refusal", err)
	}
	if got := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(body)); got > 3 {
		t.Errorf("refusing allocated %.2fx the body; `_e2ee` was decoded before the bound", got)
	}
}

func TestToolMembersOverBound(t *testing.T) {
	members := func(n int, member string) []byte {
		b := []byte{'{'}
		for i := 0; i < n; i++ {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, member...)
		}
		return append(b, '}')
	}
	for _, tt := range []struct {
		name string
		body []byte
		want bool
	}{
		{"at the limit", members(maxToolCleartextMembers, `"":0`), false},
		{"one over", members(maxToolCleartextMembers+1, `"":0`), true},
		{"commas in a nested value", []byte(`{"a":[` + strings.Repeat("0,", 2*maxToolCleartextMembers) + `0],"b":{"c":1,"d":2}}`), false},
		{"commas in a string", []byte(`{"a":"` + strings.Repeat(",", 2*maxToolCleartextMembers) + `"}`), false},
		{"escaped quote in a string", []byte(`{"a":"\",` + strings.Repeat(",", 2*maxToolCleartextMembers) + `"}`), false},
		// An escaped backslash does not escape the quote after it.
		{"escaped backslash before a quote", append([]byte(`{"a":"\\",`), members(maxToolCleartextMembers, `"":0`)[1:]...), true},
		// Counted as sent: the protocol keeps only the last of repeated names.
		{"repeated names", members(maxToolCleartextMembers+1, `"a":0`), true},
		{"empty", []byte(`{}`), false},
		// Not a valid object, however many commas: no envelope, left to the
		// decoder, which returns it unsealed.
		{"invalid JSON over the bound", members(maxToolCleartextMembers+1, `"":`), false},
		{"an array over the bound", []byte("[" + strings.Repeat("0,", maxToolCleartextMembers+1) + "0]"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := toolMembersOverBound(tt.body); got != tt.want {
				t.Errorf("toolMembersOverBound = %t, want %t", got, tt.want)
			}
		})
	}
}

// Over the member count, a body that is not a JSON object is returned unsealed,
// as the decoder would find (the proxy then answers it encryption_required);
// an object is refused as an envelope.
func TestUnsealToolRequest_ManyMembersNotAnObject(t *testing.T) {
	f, _ := newToolFixture(t)
	for _, tt := range []struct {
		name   string
		body   string
		sealed bool
	}{
		{"an object", `{"_e2ee":{},"a":0` + strings.Repeat(`,"":0`, maxToolCleartextMembers+1) + `}`, true},
		{"an object after whitespace", " \n\t{\"_e2ee\":{},\"a\":0" + strings.Repeat(`,"":0`, maxToolCleartextMembers+1) + `}`, true},
		{"an array", `["_e2ee"` + strings.Repeat(",0", maxToolCleartextMembers+1) + `]`, false},
		{"not JSON", `{"_e2ee":{}` + strings.Repeat(",", maxToolCleartextMembers+1) + `}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
			got, err := unsealOn(f.c, ctx, []byte(tt.body))
			if tt.sealed {
				if err == nil || !strings.Contains(err.Error(), "top-level members") {
					t.Fatalf("err = %v, want the member-count refusal", err)
				}
				// Contract 3.1: refused 400 before the key checks, also by a
				// broker without its enc key.
				keyed := f.c.teeService
				keyless := *keyed
				keyless.EncPrivateKey = nil
				f.c.teeService = &keyless
				defer func() { f.c.teeService = keyed }()
				if _, err := unsealOn(f.c, ctx, []byte(tt.body)); err == nil || errors.Is(err, ErrE2EEKeyUnavailable) || !strings.Contains(err.Error(), "top-level members") {
					t.Fatalf("keyless broker: err = %v, want the member-count refusal", err)
				}
				return
			}
			if err != nil || string(got) != tt.body || ctx.GetBool(CtxKeyE2EESealed) {
				t.Fatalf("got %d bytes, err %v; want the body back unsealed", len(got), err)
			}
		})
	}
}

// A sealed tool request with millions of tiny top-level members is refused
// before it is decoded (some 19x the body as a map), and on that refusal
// RefuseUnnamedSealedTool does not decode it either.
func TestUnsealToolRequest_ManyMembersIsRefusedCheaply(t *testing.T) {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if (s.Key == "-race" && s.Value == "true") || (s.Key == "-gcflags" && disablesOptimization(s.Value)) {
				t.Skipf("built with %s=%s, which allocates differently", s.Key, s.Value)
			}
		}
	}
	f, _ := newToolFixture(t)
	sealed := f.sealToolRequest(t)
	body := make([]byte, 0, 24<<20)
	body = append(body, sealed[:len(sealed)-1]...)
	for i := 0; len(body) < 24<<20; i++ {
		body = append(body, ',', '"')
		body = strconv.AppendInt(body, int64(i), 36)
		body = append(body, `":0`...)
	}
	body = append(body, '}')

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := unsealOn(f.c, ctx, body)
	refused := f.c.RefuseUnnamedSealedTool(ctx, ToolRoute, body)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "top-level members") {
		t.Fatalf("err = %v, want the member-count refusal", err)
	}
	if refused {
		t.Errorf("RefuseUnnamedSealedTool answered %s, want it left to the e2ee error", rec.Body)
	}
	if got := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(body)); got > 0.5 {
		t.Errorf("refusing allocated %.2fx the body; it was decoded first", got)
	}
}

// A tool service quotes none of the caller's envelope in an error, since it runs
// before the protocol bounds the cleartext: not a signer_addr that is not its own,
// and not a member it does not decode there (v), which the bound then refuses.
// Other services keep quoting.
func TestCheckSealedEnvelope_ToolEchoesNothing(t *testing.T) {
	huge := strings.Repeat("\x01", 1<<20)
	for _, tt := range []struct {
		name  string
		field string
		value json.RawMessage
		// Whether the decoder's error, which other services relay, quotes it.
		othersQuote bool
	}{
		{"signer_addr", "signer_addr", mustRaw(t, huge), true},
		{"overflowing v", "v", json.RawMessage(strings.Repeat("9", 1<<20)), true},
		{"key_id a number", "key_id", json.RawMessage(strings.Repeat("9", 1<<20)), false},
	} {
		for _, svc := range []string{constant.ServiceTypeTool, constant.ServiceTypeChatbot} {
			t.Run(tt.name+"/"+svc, func(t *testing.T) {
				f, _ := newToolFixture(t)
				f.c.Service.Type = svc
				var env wire.Request
				if err := json.Unmarshal(f.sealToolRequest(t), &env); err != nil {
					t.Fatal(err)
				}
				var meta map[string]json.RawMessage
				if err := json.Unmarshal(env["_e2ee"], &meta); err != nil {
					t.Fatal(err)
				}
				meta[tt.field] = tt.value
				env["_e2ee"] = mustRaw(t, meta)
				_, err := f.c.checkSealedEnvelope(env)
				if tt.field == "v" && svc == constant.ServiceTypeTool {
					// Not decoded before the bound on a tool service: the
					// protocol's size check refuses it, quoting only sizes.
					if err != nil {
						t.Fatalf("checkSealedEnvelope: %v, want v left to the protocol", err)
					}
					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+ToolRoute, nil)
					_, err = unsealOn(f.c, ctx, mustRaw(t, env))
					if err == nil || !strings.Contains(err.Error(), "outside its ciphertext") {
						t.Fatalf("err = %v, want the protocol's size refusal", err)
					}
				}
				if err == nil {
					t.Fatal("accepted")
				}
				if tt.field == "key_id" && svc == constant.ServiceTypeTool && err.Error() != `sealed request has a malformed "_e2ee" envelope` {
					t.Errorf("err = %q, want the fixed malformed-envelope text", err)
				}
				if short := len(err.Error()) < 200; short != (svc == constant.ServiceTypeTool || !tt.othersQuote) {
					t.Errorf("error is %d bytes; a tool service quotes nothing, others still quote", len(err.Error()))
				}
			})
		}
	}
}

// disablesOptimization reports whether gcflags turn off optimization or inlining
// (-N, -l), as a debugger's build does, for any package pattern.
func disablesOptimization(gcflags string) bool {
	for _, f := range strings.Fields(gcflags) {
		if !strings.HasPrefix(f, "-") { // pattern=flag
			_, f, _ = strings.Cut(f, "=")
		}
		if f == "-N" || f == "-l" {
			return true
		}
	}
	return false
}

func TestDisablesOptimization(t *testing.T) {
	for in, want := range map[string]bool{"all=-N -l": true, "-N -l": true, "all=-l": true, "-N": true, "-m=0": false, "-lang=go1.25": false, "-l=4": false, "all=-d=checkptr": false, "": false} {
		if got := disablesOptimization(in); got != want {
			t.Errorf("disablesOptimization(%q) = %v, want %v", in, got, want)
		}
	}
}

// A sealed tool request on another route is refused without quoting the path,
// which the caller chose.
func TestMaybeUnsealRequest_ToolOffRouteEchoesNoPath(t *testing.T) {
	f, _ := newToolFixture(t)
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	path := constant.ServicePrefix + "/chat/completions" + strings.Repeat("/x", 4096)
	ctx.Request = httptest.NewRequest("POST", path, nil)
	_, err := f.c.MaybeUnsealRequest(ctx, "/chat/completions", f.sealToolRequest(t))
	if err == nil || !strings.Contains(err.Error(), "only accepted on "+ToolRoute) || strings.Contains(err.Error(), "/x/x") {
		t.Fatalf("err = %.300v", err)
	}
}

// A tool call waits for the tool server no longer than the broker's own bound, even
// when providerHttp allows more, and ends as soon as the caller hangs up. Either way
// the slot the call holds is freed.
func TestToolCallIsBoundedAndFollowsTheCaller(t *testing.T) {
	release := make(chan struct{})
	toolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer toolServer.Close()
	defer close(release)

	for _, tt := range []struct {
		name    string
		hangUp  bool
		source  string
		timeout time.Duration
	}{
		{"tool server hangs", false, monitor.FailureSourceUpstream, 100 * time.Millisecond},
		{"caller hangs up", true, monitor.FailureSourceClient, time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := newToolFixture(t)
			// As providerHttp would set it: longer than the call may take.
			f.c.SetHTTPClient(&http.Client{Timeout: 5 * time.Second})
			f.c.toolTimeout = tt.timeout
			ctx, rec, body := f.sealedToolCtx(t)
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx.Request = ctx.Request.WithContext(reqCtx)
			if tt.hangUp {
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			upReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, toolServer.URL+ToolRoute, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}

			start := time.Now()
			err = f.c.ProcessHTTPRequest(ctx, constant.ServiceTypeTool, upReq, model.Request{IsWhitelisted: true}, "0", false)
			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("the call took %v", took)
			}
			// A hang-up is answered and logged in place, so it returns no error
			// for the proxy to log again; a timeout returns one.
			if (err == nil) != tt.hangUp {
				t.Fatalf("err = %v", err)
			}
			wantToolError(t, rec, errToolBackendFailed)
			if got := ctx.GetString(monitor.CtxKeyFailureSource); got != tt.source {
				t.Errorf("failure source = %q, want %q", got, tt.source)
			}
		})
	}
}

// The bound is the contract's: above the slowest tool, below the router's wait.
func TestToolServerTimeout(t *testing.T) {
	if toolServerTimeout != 50*time.Second {
		t.Errorf("toolServerTimeout = %v, want 50s", toolServerTimeout)
	}
}

// canceledBody is a reply body whose read ends because the caller hung up.
type canceledBody struct{}

func (canceledBody) Read([]byte) (int, error) { return 0, context.Canceled }
func (canceledBody) Close() error             { return nil }

// A router that hangs up while a reply is read is the caller's fault, whether the
// reply is an error or a result.
func TestToolReplyReadCanceledIsTheCallers(t *testing.T) {
	for name, handle := range map[string]func(f *e2eeTestFixture, ctx *gin.Context, body []byte, resp *http.Response) error{
		"error reply": func(f *e2eeTestFixture, ctx *gin.Context, _ []byte, resp *http.Response) error {
			return f.c.handleToolServiceError(ctx, resp)
		},
		"result": func(f *e2eeTestFixture, ctx *gin.Context, body []byte, resp *http.Response) error {
			return f.c.handleToolResponse(ctx, resp, body, model.Request{IsWhitelisted: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newToolFixture(t)
			ctx, rec, body := f.sealedToolCtx(t)
			resp := &http.Response{StatusCode: 429, Header: http.Header{}, Body: canceledBody{}}
			if name == "result" {
				resp.StatusCode = 200
			}
			// Answered and logged in place: no error comes back to be logged again.
			if err := handle(f, ctx, body, resp); err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			wantToolError(t, rec, errToolBackendFailed)
			if got := rec.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceClient {
				t.Errorf("%s = %q, want client", monitor.FailureSourceHeader, got)
			}
		})
	}
}

// A result over maxToolResponseBody is refused as the tool server's fault, without
// being read past the bound.
func TestHandleToolResponseRefusesAnOversizedResult(t *testing.T) {
	f, recon := newToolFixture(t)
	ctx, rec, body := f.sealedToolCtx(t)
	result := strings.Replace(toolPlainResult, `"results":[]`, `"results":[],"pad":"`+strings.Repeat("a", 2*maxToolResponseBody)+`"`, 1)
	read := &countingReader{r: strings.NewReader(result)}
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(read)}
	err := f.c.handleToolResponse(ctx, resp, body, model.Request{IsWhitelisted: true})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("over %d bytes", maxToolResponseBody)) {
		t.Fatalf("err = %v, want the size refusal", err)
	}
	if read.n > maxToolResponseBody+1 {
		t.Errorf("read %d bytes of the result, past the bound %d", read.n, maxToolResponseBody)
	}
	wantToolError(t, rec, errToolBackendFailed)
	if got := rec.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceUpstream {
		t.Errorf("%s = %q, want upstream", monitor.FailureSourceHeader, got)
	}
	if len(recon.calls) != 0 {
		t.Errorf("recorded %d usage rows", len(recon.calls))
	}
}

// On a broker offering several tools, a call for one that is not service.model is
// checked against the tool it named, and answered.
func TestHandleToolResponseForASecondTool(t *testing.T) {
	f, recon := newToolFixture(t)
	f.c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "web-search"}, {Model: "web-fetch"}}
	if err := f.c.Service.BuildModelPricingMap(); err != nil {
		t.Fatal(err)
	}
	ctx, rec, body := f.sealedToolCtxOf(t, `{"tool":"web-fetch","input":{"url":"https://example.com/`+toolMarker+`"}}`)
	result := `{"tool":"web-fetch","output":{"text":"` + toolMarker + `"},"usage":{"units":1}}`
	if err := f.c.handleToolResponse(ctx, toolHTTPResponse(200, result), body, model.Request{IsWhitelisted: true}); err != nil {
		t.Fatalf("a web-fetch result on a web-search broker was refused: %v (%s)", err, rec.Body)
	}
	if rec.Code != http.StatusOK || len(recon.calls) != 1 {
		t.Errorf("answered %d with %d usage rows, want 200 and 1", rec.Code, len(recon.calls))
	}
}

// A valid result of exactly the bound is accepted: the bound is on the size, not
// one byte short of it.
func TestHandleToolResponseAcceptsAResultAtTheBound(t *testing.T) {
	f, recon := newToolFixture(t)
	ctx, _, body := f.sealedToolCtx(t)
	pad := maxToolResponseBody - len(toolPlainResult) - len(`,"pad":""`)
	result := strings.Replace(toolPlainResult, `"results":[]`, `"results":[],"pad":"`+strings.Repeat("a", pad)+`"`, 1)
	if len(result) != maxToolResponseBody {
		t.Fatalf("result is %d bytes", len(result))
	}
	if err := f.c.handleToolResponse(ctx, toolHTTPResponse(200, result), body, model.Request{IsWhitelisted: true}); err != nil {
		t.Fatalf("a result of exactly the bound was refused: %v", err)
	}
	if len(recon.calls) != 1 {
		t.Errorf("recorded %d usage rows, want 1", len(recon.calls))
	}
}

func TestMaxToolResponseBody(t *testing.T) {
	if maxToolResponseBody != 16<<20 {
		t.Errorf("maxToolResponseBody = %d, want 16 MiB", maxToolResponseBody)
	}
}

// deadlineRecorder answers every request at once and notes its context's deadline.
type deadlineRecorder struct{ left time.Duration }

func (d *deadlineRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	if deadline, ok := r.Context().Deadline(); ok {
		d.left = time.Until(deadline)
	}
	return toolHTTPResponse(503, ""), nil
}

// With no override, a tool call carries toolServerTimeout as its deadline.
func TestToolCallCarriesTheDefaultBound(t *testing.T) {
	f, _ := newToolFixture(t)
	rt := &deadlineRecorder{}
	f.c.SetHTTPClient(&http.Client{Transport: rt})
	ctx, _, body := f.sealedToolCtx(t)
	upReq, err := http.NewRequest(http.MethodPost, "http://tool-server"+ToolRoute, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.c.ProcessHTTPRequest(ctx, constant.ServiceTypeTool, upReq, model.Request{IsWhitelisted: true}, "0", false)
	if rt.left <= toolServerTimeout-5*time.Second || rt.left > toolServerTimeout {
		t.Errorf("the call had %v left, want about %v", rt.left, toolServerTimeout)
	}
}

// The tool server is sent tool and input, and nothing else the request carried.
func TestToolServerRequestKeepsOnlyToolAndInput(t *testing.T) {
	got, err := toolServerRequest([]byte(`{"tool":"web-search","input":{"query":"q"},"model":"m","user":"u","x_0g_trace":{"a":1},"_e2ee":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(got, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 || fields["tool"] == nil || fields["input"] == nil {
		t.Errorf("tool server request = %s, want only tool and input", got)
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// blockingReconciliationDB holds the usage write until released.
type blockingReconciliationDB struct {
	entered chan struct{}
	once    sync.Once
	release chan struct{}
}

func (d *blockingReconciliationDB) AccumulateHourlyUsage(model.HourlyUsageStat) error {
	d.once.Do(func() { close(d.entered) })
	<-d.release
	return nil
}

func (d *blockingReconciliationDB) AccumulateHourlyUsageOnLiveConn(r model.HourlyUsageStat) error {
	return d.AccumulateHourlyUsage(r)
}

// While the usage table is stuck, calls on one kept-alive connection are answered
// one after another without waiting on it: the handler only sums the usage, so it
// returns at once and net/http reads the next request.
func TestToolCallsDoNotWaitOnTheUsageTable(t *testing.T) {
	f, _ := newToolFixture(t)
	db := &blockingReconciliationDB{entered: make(chan struct{}), release: make(chan struct{})}
	f.c.reconciliationDB = db
	f.c.toolUsage = newToolUsage(db.AccumulateHourlyUsage, testLogger(), time.Hour)
	sealedReq := f.sealToolRequest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = r
		body, err := unsealOn(f.c, ctx, sealedReq)
		if err != nil || !f.c.AcceptTool(ctx, body) {
			t.Errorf("the sealed request was refused: %v", err)
			return
		}
		if err := f.c.handleToolResponse(ctx, toolHTTPResponse(200, toolPlainResult), body, model.Request{IsWhitelisted: true}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	defer close(db.release) // before srv.Close, which waits for the handlers

	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	call := func() (reused bool) {
		t.Helper()
		trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}
		req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), "POST", srv.URL+constant.ServicePrefix+ToolRoute, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("a call waited on the usage table: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return reused
	}

	call()
	// The response is sent before the handler adds the row: wait for it.
	for deadline := time.Now().Add(time.Second); f.c.toolUsage.pendingRows() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first call's usage was not added")
		}
	}
	go f.c.toolUsage.flushOnce() // the write of the first call's usage gets stuck
	select {
	case <-db.entered:
	case <-time.After(time.Second):
		t.Fatal("the usage was not written")
	}
	for i := 0; i < 3; i++ {
		if !call() {
			t.Error("the call did not reuse the connection, so the test proves nothing")
		}
	}
}

// A tool service drops an idle connection to the tool server before the tool
// server does (a minute); other service types keep main's 90s.
func TestToolServiceIdleConnTimeout(t *testing.T) {
	for svcType, want := range map[string]time.Duration{
		constant.ServiceTypeTool:    30 * time.Second,
		constant.ServiceTypeChatbot: 90 * time.Second,
	} {
		c := New(nil, nil, &config.Config{Service: config.Service{Type: svcType}}, nil, nil, nil, testLogger())
		tr, ok := c.httpClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s: the transport is %T", svcType, c.httpClient.Transport)
		}
		if tr.IdleConnTimeout != want {
			t.Errorf("%s: idle connection timeout %v, want %v", svcType, tr.IdleConnTimeout, want)
		}
	}
	// 0 would keep idle connections for ever.
	if toolIdleConnTimeout <= 0 || toolIdleConnTimeout >= time.Minute {
		t.Errorf("toolIdleConnTimeout = %v, want above 0 and under the tool server's minute", toolIdleConnTimeout)
	}
}
