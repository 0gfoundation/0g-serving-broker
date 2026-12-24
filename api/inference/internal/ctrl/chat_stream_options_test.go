package ctrl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

func TestChatStreamOptions(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m"})
	const withStats = `{"include_usage":[],"continuous_usage_stats":true}`
	for _, opts := range []string{
		"", "null", "[]", `"value"`, "{}", withStats,
		`{"include_usage":false}`, `{"include_usage":null}`, `{"include_usage":"false"}`,
		`{"include_usage":0}`, `{"include_usage":true}`,
	} {
		t.Run(opts, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			body := `{"model":"m","messages":[],"stream":true`
			if opts != "" {
				body += `,"stream_options":` + opts
			}
			req, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid/v1/chat/completions", []byte(body+"}"), "chatbot")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = req.Body.Close() }()
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Options map[string]any `json:"stream_options"`
			}
			if err := json.Unmarshal(raw, &got); err != nil || got.Options["include_usage"] != true {
				t.Fatalf("options in %s: %v", raw, err)
			}
			if opts == withStats && got.Options["continuous_usage_stats"] != true {
				t.Fatal("lost continuous_usage_stats")
			}
		})
	}
}

func TestChatStreamControls(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m"})
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, body := range []string{
			`{"stream":1}`, `{"stream":"true"}`, `{"stream":"yes"}`, `{"stream":0}`, `{"stream":[]}`,
			`{"stream":true,"stream":false}`, `{"stream":false,"\u0073tream":true}`,
			`{"stream_options":null,"stream_\u006fptions":{}}`,
			`{"stream":true,"stream_options":{"include_usage":false,"include_\u0075sage":true}}`,
			`{"model":"m","model":"m"}`, `{"model":"ft-test-adapter","Model":null,"messages":[]}`,
			`{"Model":"m"}`, `{"model":"m","messages":[{"value":1e400}]}`, `{"model":"other","stream":true,"seed":1e400}`,
		} {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", path, nil)
			if _, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid"+path, []byte(body), "chatbot"); err == nil || !ctx.GetBool("ignoreError") {
				t.Errorf("%s expected client error for %s", path, body)
			}
		}
	}
}

func TestChatStreamBytes(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m"})
	const prefix = `{ "model":"m", "seed":9007199254740993,"messages":[{"role":"user","content":"<>&"}]`
	for _, suffix := range []string{`}`, `,"stream":null}`, `,"stream":false,"stream_options":{"include_usage":false}}`, `,"stream":true,"stream_options":{ "include_usage":true }}`} {
		body := prefix + suffix
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
		req, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid", []byte(body), "chatbot")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil || string(raw) != body {
			t.Errorf("got %s %v", raw, err)
		}
	}
}

func TestChatStreamOptionLiterals(t *testing.T) {
	const messages = `"messages":[{"content":"你好 \"include_usage\":false","include_usage":false}],"tools":[{"z":2,"a":1,"include_usage":false}],"seed":9007199254740993,"other":1.0e3`
	for _, value := range []string{"false", "0", "null", `{"include_usage":false}`, `"文字"`, `"` + strings.Repeat("x", 65536) + `"`} {
		for _, key := range []string{`"include_usage"`, `"include\u005fusage"`} {
			for _, first := range []bool{true, false} {
				body := func(v string) string {
					opts := `"stream_\u006fptions":{"z":"<>&",` + key + " \n:\t " + v + " \r\n,\"a\":2}"
					if first {
						return `{"stream":true,` + opts + "," + messages + "}"
					}
					return `{` + messages + `,"stream":true,` + opts + "}"
				}
				raw, err := (&Ctrl{}).EnsureStreamOptions([]byte(body(value)), config.APIFormatOpenAI)
				if err != nil || string(raw) != body("true") || len(raw)-len(body(value)) != 4-len(value) {
					t.Fatalf("value length %d, first %v, key %s: %v", len(value), first, key, err)
				}
			}
		}
	}
}

func TestChatStreamOutputCap(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m", EnforceMaxCompletionTokens: true, ModelInfo: &config.ModelInfo{ContextLength: 2048, MaxCompletionTokens: 1024, SupportedParameters: []string{"max_tokens"}}})
	for _, opt := range []string{"{}", "null", `{"include_usage":false}`} {
		text, padding := strings.Repeat("<x>", 400), ""
		if strings.Contains(opt, "false") {
			text, padding = strings.Repeat("x", 1200), strings.Repeat(" ", 2100)
		}
		body := `{"model":"m","messages":[{"role":"user","content":"` + text + `"}],"stream":true,` + padding + `"stream_options":` + opt + `}`
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/v1/proxy/chat/completions", nil)
		req, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid", []byte(body), "chatbot")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil || strings.Contains(string(raw), `"max_tokens"`) || !strings.Contains(string(raw), `"include_usage":true`) {
			t.Errorf("unexpected cap or usage for %s: %v", opt, err)
		}
		if padding != "" && len(raw) != len(body)-1 {
			t.Errorf("expected only the one-byte change from false to true")
		}
	}
}

func TestChatStreamDefaultOptions(t *testing.T) {
	for _, options := range []string{`{}`, `null`, `[]`, `"x"`} {
		body := `{"tools":[{"z":"<x>","a":1}],"stream":true,"stream_options":` + options + "}"
		raw, err := (&Ctrl{}).EnsureStreamOptions([]byte(body), config.APIFormatOpenAI)
		if err != nil || string(raw) != `{"stream":true,"stream_options":{"include_usage":true},"tools":[{"a":1,"z":"\u003cx\u003e"}]}` {
			t.Fatalf("got %s, %v", raw, err)
		}
	}
}

func TestChatStreamVideoModel(t *testing.T) {
	if name := ExtractModelName([]byte(`{"model":"premium-4k","model":null,"prompt":"test","seconds":5}`), "application/json"); name != "premium-4k" {
		t.Fatal(name)
	}
}

func TestChatUsageObservations(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	c := newChatbotTestCtrl(t, config.Service{})
	c.SetMetrics(monitor.NewMetrics("test", "0x0000000000000000000000000000000000000001", prometheus.NewRegistry()))
	for _, tc := range []struct {
		body         string
		disconnected bool
		outcome      string
	}{
		{"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"x\"}}]}\n\ndata: [DONE]\n", false, "complete"},
		{`data: {"choices":[{"delta":{"tool_calls":[{}]}}]}`, true, "client_disconnected"},
		{`data: {"delta":{"thinking":"x"}}`, false, "upstream_interrupted"},
	} {
		c.observeChat(ctx, &chatObservation{processed: true, body: []byte(tc.body), disconnected: tc.disconnected})
		for _, reason := range []string{"missing_input", "zero_counts"} {
			if n := testutil.ToFloat64(c.metrics.ChatUsageAnomalies.WithLabelValues(reason, tc.outcome, "")); n != 1 {
				t.Errorf("%s %s = %v", reason, tc.outcome, n)
			}
		}
	}
	for _, body := range []string{"data: [DONE]", "event:message_stop"} {
		c.observeChat(ctx, &chatObservation{processed: true, body: []byte(body)})
	}
	if n := testutil.ToFloat64(c.metrics.ChatUsageAnomalies.WithLabelValues("missing_input", "complete", "")); n != 3 {
		t.Fatal(n)
	}
}

func TestChatUsageCompletedStream(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{})
	c.SetMetrics(monitor.NewMetrics("test", "0x0000000000000000000000000000000000000001", prometheus.NewRegistry()))
	c.reconciliationDB = &mockReconciliationDB{}
	for _, stream := range []string{"false", "true"} {
		ctx, _ := gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool)})
		ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
		body := `{"choices":[],"usage":{"completion_tokens":31,"total_tokens":31}}`
		if stream == "true" {
			body = "data: " + body + "\n\ndata: [DONE]\n\n"
		}
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
		if err := c.handleChatbotResponse(ctx, resp, model.User{}, "1", []byte(`{"stream":`+stream+`}`), whitelistReq()); err != nil {
			t.Fatal(err)
		}
	}
	if n := testutil.ToFloat64(c.metrics.ChatUsageAnomalies.WithLabelValues("missing_input", "complete", "")); n != 1 {
		t.Fatal(n)
	}
	if n := testutil.ToFloat64(c.metrics.ChatUsageAnomalies.WithLabelValues("zero_counts", "complete", "")); n != 0 {
		t.Fatal(n)
	}
}

func TestChatStreamUsageFrame(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m"})
	db := &mockReconciliationDB{}
	c.reconciliationDB = db
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: w, closed: make(chan bool)})
	ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	body, err := c.EnsureStreamOptions([]byte(`{"model":"m","stream":true,"stream_options":{"include_usage":false}}`), config.APIFormatOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	const frame = `data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":31,"total_tokens":43}}`
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(frame + "\n\ndata: [DONE]\n\n"))}
	if err := c.handleChatbotResponse(ctx, resp, model.User{}, "1", body, whitelistReq()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.Body.String(), `"prompt_tokens":12`) || !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Fatalf("stream: %s", w.Body.String())
	}
	if len(db.calls) != 1 || db.calls[0].InputCount != 12 || db.calls[0].OutputCount != 31 {
		t.Fatalf("usage: %+v", db.calls)
	}
}

// Providers can share a serving URL and a registry in one broker process.
func TestChatUsageProviderInstances(t *testing.T) {
	reg := prometheus.NewRegistry()
	const first = "0x0000000000000000000000000000000000000001"
	const second = "0x0000000000000000000000000000000000000002"
	for _, addr := range []string{first, second} {
		c := newChatbotTestCtrl(t, config.Service{ModelType: "default"})
		c.SetMetrics(monitor.NewMetrics("https://test.example", addr, reg))
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Set(monitor.CtxKeyMetricModel, "chat")
		c.observeChat(ctx, &chatObservation{processed: true})
		if addr == second {
			ctx.Set(monitor.CtxKeyMetricModel, "other")
			c.observeChat(ctx, &chatObservation{processed: true, whitelisted: true})
		}
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{first + "/chat": true, second + "/chat": true, second + "/other": true}
	for _, family := range families {
		if family.GetName() != "broker_chat_usage_anomalies_total" {
			continue
		}
		for _, m := range family.Metric {
			labels := map[string]string{}
			for _, l := range m.Label {
				labels[l.GetName()] = l.GetValue()
			}
			key := labels["provider_address"] + "/" + labels["model"]
			if !want[key] || m.GetCounter().GetValue() != 1 {
				t.Errorf("unexpected series %v", m)
			}
			delete(want, key)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing series %v", want)
	}
}

func TestChatStreamFieldNames(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m"})
	for _, fields := range []string{
		`"stream":false,"Stream":true`, `"stream":false,"ſtream":true`, `"Stream":true`, `"\u017ftream":true`,
		`"MODEL":"m"`, `"Model":"m","model":"m"`, `"Stream_Options":{}`, `"stream_optionſ":{}`,
		`"stream":true,"stream_options":{"include_usage":true,"INCLUDE_USAGE":false}`,
		`"stream_options":{"include_uſage":false}`, `"stream_options":{"\u0049nclude_usage":true}`,
	} {
		for _, content := range []string{"Hi", `\u0048i`} {
			body := `{` + fields + `,"messages":[{"role":"user","content":"` + content + `"}]}`
			for _, format := range []string{config.APIFormatOpenAI, config.APIFormatAnthropic} {
				if _, err := c.EnsureStreamOptions([]byte(body), format); err == nil {
					t.Errorf("accepted %s on %s", body, format)
				}
			}
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/proxy/chat/completions", nil)
			if _, err := c.MaybeUnsealRequest(ctx, "/chat/completions", []byte(`{"_e2ee":{},`+body[1:])); err == nil || !strings.Contains(err.Error(), "chat control") {
				t.Errorf("expected control error for %s, got %v", body, err)
			}
		}
	}
}

func TestChatStreamRoutes(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "m"})
	for _, path := range []string{"/chat/completions", "/v1/chat/completions", "/messages", "/v1/messages", "/v1/v1/messages", "/signature/messages", "/embeddings"} {
		for _, method := range []string{"POST", "GET"} {
			for _, body := range []string{"", `{"stream":1}`} {
				if method == "GET" && body != "" {
					continue
				}
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest(method, "/v1/proxy"+path+"///?q=1", nil)
				_, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid"+path, []byte(body), "chatbot")
				reject := method == "POST" && path != "/signature/messages" && path != "/embeddings"
				if (err != nil) != reject || (reject && !ctx.GetBool("ignoreError")) {
					t.Errorf("%s %s %q: %v", method, path, body, err)
				}
			}
		}
	}
}

func TestChatStreamSealedControls(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot"})
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/proxy/chat/completions", nil)
	for _, members := range []string{
		`"stream_options":{},"stream_options":{}`,
		`"stream_options":{},"stream_\u006fptions":[]`,
		`"STREAM_OPTIONS":null,"stream_options":{}`,
		`"stream_options":{},"ſtream_options":{}`,
		`"stream_options":{"include_usage":true,"include_usage":false}`,
		`"stream_options":{"include_usage":true,"include\u005fusage":false}`,
		`"stream_options":{"INCLUDE_USAGE":false,"include_usage":true}`,
		`"stream_options":{"include_usage":true,"include_uſage":false}`,
		`"stream_options":{"include_u\u017fage":false}`,
	} {
		body := `{"stream":true,` + members + `}`
		if _, err := c.MaybeUnsealRequest(ctx, "/chat/completions", []byte(`{"_e2ee":{},`+body[1:])); err == nil || (!strings.Contains(err.Error(), "chat control") && !strings.Contains(err.Error(), "repeated include_usage")) {
			t.Errorf("envelope %s: %v", body, err)
		}
		if _, err := c.EnsureStreamOptions([]byte(body), config.APIFormatOpenAI); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestChatStreamSealedOptionAllocations(t *testing.T) {
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot"})
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/proxy/chat/completions", nil)
	body := []byte(`{"_e2ee":{},"stream_options":{"include\u005fusage":true,"meta":{"INCLUDE_USAGE":"\\\"}["},"values":[` + strings.Repeat("1,", 16384) + `0],` + strings.Repeat(`"\u0061":0,`, 4096) + `"last":0}}`)
	var err error
	n := testing.AllocsPerRun(3, func() { _, err = c.MaybeUnsealRequest(ctx, "/chat/completions", body) })
	if err == nil || !strings.Contains(err.Error(), "enc key is not available") {
		t.Fatalf("expected envelope validation: %v", err)
	}
	if n > 100 {
		t.Fatalf("unexpected allocations per request: %.0f", n)
	}
}
