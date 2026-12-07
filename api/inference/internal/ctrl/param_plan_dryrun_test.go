package ctrl

// The rules and the planning are tested in the shared library. These tests
// cover what the broker adds: which row it names for itself, what the log line
// says and (above all) what it must never say, and that the dry run is wired
// into the forward path without changing the request.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	paramnorm "github.com/0gfoundation/0g-param-normalization"
	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/config"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
)

const (
	planTestAddress = "0x2161583F7Ba3A01C011987e418f8cE957649348c"
	planTestModel   = "row-model"
)

// planTestRules is a small bundle for one chat row, keyed by address like the
// library's built-in broker rows.
func planTestRules(t *testing.T) *paramnorm.Ruleset {
	t.Helper()
	rs, err := paramnorm.ParseRules([]byte(`{"schema":1,"version":7,"env":"any","families":[],"rows":[
	  {"address":"` + strings.ToLower(planTestAddress) + `","model":"` + planTestModel + `","endpoint":"chat","params":{
	    "stop":"supported",
	    "tools":{"function":"supported"},
	    "tool_choice":{"auto":"supported","function":"ignored","required":"rejected"},
	    "verbosity":"ignored",
	    "reasoning_effort":{"low":"supported","medium":"translate:level:low"},
	    "max_tokens":{"limits":{"max":32768}}
	  }}]}`))
	if err != nil {
		t.Fatalf("test rules do not parse: %v", err)
	}
	return rs
}

func planTestKey() paramnorm.RowKey {
	return paramnorm.RowKey{Model: planTestModel, Address: planTestAddress}
}

const planTestTools = `"tools":[{"type":"function","function":{"name":"lookup_tool_name","parameters":{"type":"object"}}}]`

func TestParamPlanLine(t *testing.T) {
	rs := planTestRules(t)
	msg := `"model":"row-model","messages":[{"role":"user","content":"hi"}]`
	cases := []struct {
		name   string
		body   string
		ep     paramnorm.Endpoint
		key    paramnorm.RowKey
		sealed bool
		silent bool
		want   []string
	}{
		{name: "every value forwarded as sent says nothing",
			body: `{` + msg + `,"stop":["x"],"temperature":0.5,` + planTestTools + `,"tool_choice":"auto"}`, silent: true},
		{name: "a value the rule says is ignored avoids the row",
			body: `{` + msg + `,` + planTestTools + `,"tool_choice":{"type":"function","function":{"name":"lookup_tool_name"}}}`,
			want: []string{"servable=false", "tool_choice(function)=avoid:ignored", "endpoint=chat", `model="row-model"`, "sealed=false", "rules=v7"}},
		{name: "a value the rule says is refused avoids the row",
			body: `{` + msg + `,` + planTestTools + `,"tool_choice":"required"}`,
			want: []string{"servable=false", "tool_choice(required)=avoid:rejected"}},
		{name: "a droppable value the row ignores would be dropped, and the row still serves",
			body: `{` + msg + `,"verbosity":"low"}`,
			want: []string{"servable=true", "verbosity(present)=drop"}},
		{name: "a translation is named",
			body: `{` + msg + `,"reasoning_effort":"medium"}`,
			want: []string{"servable=true", "reasoning_effort(medium)=rewrite:level:low"}},
		{name: "a value no rule covers",
			body: `{` + msg + `,"response_format":{"type":"json_object"}}`,
			want: []string{"servable=false", "response_format(json_object)=avoid:no_rule"}},
		{name: "a spelling the tables do not know",
			body: `{` + msg + `,"reasoning_effort":"LOW"}`,
			want: []string{"servable=false", "reasoning_effort(?)=avoid:unreadable"}},
		{name: "an output cap above the row's is cut to it",
			body: `{` + msg + `,"max_tokens":100000}`,
			want: []string{"servable=true", "truncate_to=32768"}},
		{name: "unknown body fields are counted",
			body: `{` + msg + `,"zz_first":1,"zz_second":2}`,
			want: []string{"unknown_fields=2", "servable=true"}},
		{name: "the sealed mark is carried",
			body: `{` + msg + `,"verbosity":"low"}`, sealed: true,
			want: []string{"sealed=true"}},
		{name: "rules for chat say nothing about messages",
			body: `{"model":"row-model","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup_tool_name","input_schema":{"type":"object"}}]}`,
			ep:   paramnorm.EndpointMessages,
			want: []string{"endpoint=messages", "tools(function)=avoid:no_rule"}},
		{name: "a broker the rules do not name",
			body: `{` + msg + `,` + planTestTools + `}`,
			key:  paramnorm.RowKey{Model: planTestModel, Address: "0x00000000000000000000000000000000000000Aa"},
			want: []string{"tools(function)=avoid:no_rule"}},
		{name: "a key that cannot name rules is the caller's to report",
			body: `{` + msg + `,` + planTestTools + `}`,
			key:  paramnorm.RowKey{Model: planTestModel}, silent: true},
		{name: "unknown fields alone still make a line, with nothing to change",
			body: `{` + msg + `,"zz_first":1}`,
			want: []string{"unknown_fields=1", "would=[]"}},
		{name: "a body that is not an object is someone else's answer", body: `[1,2]`, silent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep, key := tc.ep, tc.key
			if ep == "" {
				ep = paramnorm.EndpointChat
			}
			if key == (paramnorm.RowKey{}) {
				key = planTestKey()
			}
			line, ok := paramPlanLine(rs, []byte(tc.body), ep, key, key.Model, tc.sealed)
			if tc.silent {
				if ok {
					t.Fatalf("want no line, got %q", line)
				}
				return
			}
			if !ok {
				t.Fatalf("want a line containing %v, got none", tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(line, w) {
					t.Errorf("line %q lacks %q", line, w)
				}
			}
		})
	}
}

// The line is written to logs the provider can read, for requests whose body
// the provider must not see. Whatever the request holds (in a value, in a key,
// in a spelling the tables do not know), none of it may appear.
func TestParamPlanLine_CarriesNoRequestContent(t *testing.T) {
	rs := planTestRules(t)
	secrets := []string{"SECRET-PROMPT", "SECRET-STOP", "secret_tool", "SECRET-SCHEMA", "secret_key_name", "SECRET-EFFORT",
		"SECRET-CHOICE", "SECRET-TIER", "secret_user", "SECRET-BIAS", "secret-format-type", "secret_kwarg"}
	bodies := []string{
		`{"model":"row-model","messages":[{"role":"user","content":"SECRET-PROMPT"}],
		  "stop":["SECRET-STOP"],"user":"secret_user","secret_key_name":"SECRET-PROMPT",
		  "tools":[{"type":"function","function":{"name":"secret_tool","parameters":{"type":"object"}}}],
		  "tool_choice":{"type":"function","function":{"name":"secret_tool"}},
		  "response_format":{"type":"json_schema","json_schema":{"name":"SECRET-SCHEMA","strict":true,"schema":{"type":"object","properties":{"secret_key_name":{"type":"string"}}}}},
		  "reasoning_effort":"SECRET-EFFORT","service_tier":"SECRET-TIER","logit_bias":{"SECRET-BIAS":1},
		  "chat_template_kwargs":{"secret_kwarg":"SECRET-PROMPT"},"verbosity":"SECRET-EFFORT","max_tokens":100000}`,
		`{"model":"row-model","messages":[{"role":"user","content":"SECRET-PROMPT"}],
		  "tool_choice":"SECRET-CHOICE","tools":[{"type":"secret_tool"}],
		  "response_format":{"type":"secret-format-type"},"thinking":{"type":"SECRET-EFFORT","secret_key_name":1},
		  "Reasoning_Effort":"SECRET-EFFORT","n":"SECRET-TIER","enable_thinking":"SECRET-CHOICE"}`,
		// not JSON at all, and JSON cut short: no line at all (the library
		// answers both as "not an object")
		`SECRET-PROMPT`,
		`{"model":"row-model","messages":[{"role":"user","content":"SECRET-PROMPT`,
	}
	said := 0
	for _, ep := range []paramnorm.Endpoint{paramnorm.EndpointChat, paramnorm.EndpointMessages} {
		for i, body := range bodies {
			line, ok := paramPlanLine(rs, []byte(body), ep, planTestKey(), planTestModel, true)
			if ok {
				said++
			}
			for _, s := range secrets {
				if strings.Contains(strings.ToLower(line), strings.ToLower(s)) {
					t.Errorf("%s body %d: line %q carries request content %q", ep, i, line, s)
				}
			}
		}
	}
	if said < 4 {
		t.Fatalf("only %d of the bodies produced a line: the test is not exercising the renderer", said)
	}
}

func TestLogWord(t *testing.T) {
	for in, want := range map[string]string{
		"reasoning_effort": "reasoning_effort", "level:low": "level:low", "thinking.type": "thinking.type", "?": "?",
		"json_schema_strict": "json_schema_strict", "": "?", "has space": "?", `quote"d`: "?", "new\nline": "?",
		strings.Repeat("a", 65): "?", "naïve": "?",
	} {
		if got := logWord(in); got != want {
			t.Errorf("logWord(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParamRowKey(t *testing.T) {
	c := &Ctrl{
		Service:  config.Service{Type: "chatbot", ModelType: "Chain-Model"},
		contract: &providercontract.ProviderContract{ProviderAddress: planTestAddress},
	}
	if got, want := c.paramRowKey("", ""), (paramnorm.RowKey{Model: "Chain-Model", Address: planTestAddress}); got != want {
		t.Errorf("single-model, no resolved model: key = %+v, want %+v", got, want)
	}
	if got := c.paramRowKey("other", ""); got.Model != "other" {
		t.Errorf("resolved model: key model = %q, want it used as given", got.Model)
	}
	// A self-hosted broker publishes no identity in /models whatever its
	// configuration says, and its rules are written under the empty identity:
	// a key carrying the configured one would miss them all.
	c.Service.ProviderIdentity = "zhipu"
	if got := c.paramRowKey("", ""); got.Identity != "" {
		t.Errorf("self-hosted with providerIdentity configured: key identity = %q, want none", got.Identity)
	}
	for _, typ := range []string{"centralized", "standard"} {
		c.Service.ProviderType = typ
		if got := c.paramRowKey("", ""); got.Identity != "zhipu" {
			t.Errorf("%s provider: key identity = %q, want the published zhipu", typ, got.Identity)
		}
	}
	// No contract (a Ctrl built for a test or a tool): no address, no panic.
	if got := (&Ctrl{Service: config.Service{ModelType: "m"}}).paramRowKey("", ""); got.Address != "" || got.Model != "m" {
		t.Errorf("no contract: key = %+v", got)
	}
}

// The built-in rules are what the dry run reads in production: they must
// parse, and name rows by address so a broker finds its own.
func TestBuiltinParamRulesNameBrokerRows(t *testing.T) {
	rs, err := builtinParamRules()
	if err != nil {
		t.Fatalf("built-in rules: %v", err)
	}
	// glm-5.3-flash's Foundation broker, as the library's built-in rules name it.
	key := paramnorm.RowKey{Model: "glm-5.3-flash", Address: planTestAddress}
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stop":["x"]}`)
	plan, err := paramnorm.Plan(rs, body, paramnorm.EndpointChat, []paramnorm.RowKey{key}, paramnorm.PlanOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var stop *paramnorm.Decision
	for i, d := range plan.Rows[0].Decisions {
		if d.Param == "stop" {
			stop = &plan.Rows[0].Decisions[i]
		}
	}
	if stop == nil || stop.Status.Kind == paramnorm.StatusUnknown {
		t.Fatalf("the built-in rules have no answer for stop on %+v: the broker's row key no longer matches them (decision %+v)", key, stop)
	}
}

// captureLogger records Infof and Errorf lines; everything else goes to the
// embedded logger.
type captureLogger struct {
	log.Logger
	mu    sync.Mutex
	lines []string
}

func (l *captureLogger) Infof(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, "INFO "+fmt.Sprintf(format, args...))
}

func (l *captureLogger) Errorf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, "ERROR "+fmt.Sprintf(format, args...))
}

func (l *captureLogger) Warnf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, "WARN "+fmt.Sprintf(format, args...))
}

func (l *captureLogger) planLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.lines {
		if strings.Contains(s, "param plan dry run") {
			out = append(out, s)
		}
	}
	return out
}

func planTestCtrl(t *testing.T, sealed bool, path string, body []byte) (*Ctrl, *captureLogger, *gin.Context) {
	t.Helper()
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "glm-5.3-flash"})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if sealed {
		ctx.Set(CtxKeyE2EESealed, true)
	}
	return c, logs, ctx
}

// The forward path runs the dry run, on the body the client sent, for this
// broker's own row, and forwards exactly what it forwarded before.
func TestPrepareHTTPRequest_ParamPlanDryRunLogsAndChangesNothing(t *testing.T) {
	// tool_choice naming a function: the built-in rules say glm-5.3-flash's
	// broker ignores it. guided_json is an engine-control field the broker
	// strips before forwarding: the dry run reads the body as the client sent
	// it, so the field is still there to count (unknown_fields=1); reading the
	// body after the broker's rewrites would count none.
	body := []byte(`{"model":"glm-5.3-flash","stream":true,"messages":[{"role":"user","content":"hi"}],` +
		`"guided_json":{"type":"object"},` +
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],` +
		`"tool_choice":{"type":"function","function":{"name":"f"}}}`)
	sent := bytes.Clone(body)

	forward := func(c *Ctrl, ctx *gin.Context) []byte {
		t.Helper()
		req, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid/v1/chat/completions", body, "chatbot")
		if err != nil {
			t.Fatalf("PrepareHTTPRequest: %v", err)
		}
		out, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("read forwarded body: %v", err)
		}
		return out
	}

	c, logs, ctx := planTestCtrl(t, true, "/v1/chat/completions", body)
	got := forward(c, ctx)
	if !bytes.Equal(body, sent) {
		t.Fatalf("the client's body was modified in place")
	}
	lines := logs.planLines()
	if len(lines) != 1 {
		t.Fatalf("want one dry run line, got %d: %q", len(lines), lines)
	}
	for _, w := range []string{"INFO ", "endpoint=chat", `model="glm-5.3-flash"`, "sealed=true", "servable=false",
		"tool_choice(function)=avoid:ignored", "unknown_fields=1"} {
		if !strings.Contains(lines[0], w) {
			t.Errorf("line %q lacks %q", lines[0], w)
		}
	}

	if bytes.Contains(got, []byte("guided_json")) {
		t.Fatalf("the engine-control field was forwarded: the test no longer tells the client's body from the rewritten one")
	}

	// The same request through a broker whose row rule data cannot name (no
	// address: nothing is planned) forwards the same bytes.
	plain, _, ctx2 := planTestCtrl(t, false, "/v1/chat/completions", body)
	plain.contract = nil
	if want := forward(plain, ctx2); !bytes.Equal(got, want) {
		t.Fatalf("the dry run changed the forwarded body:\n got %s\nwant %s", got, want)
	}
}

// Nothing to say, nothing logged; and a surface without parameter rules is not planned.
func TestParamPlanDryRun_Quiet(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stop":["x"]}`)
	c, logs, ctx := planTestCtrl(t, false, "/v1/chat/completions", body)
	c.paramPlanDryRun(ctx, body, "")
	if l := logs.planLines(); len(l) != 0 {
		t.Fatalf("want no line for a request the rules forward as sent, got %q", l)
	}

	loud := []byte(`{"model":"glm-5.3-flash","input":"hi","tool_choice":"required","tools":[{"type":"function","function":{"name":"f"}}]}`)
	for _, path := range []string{"/v1/embeddings", "/v1/responses", "/v1/models"} {
		c, logs, ctx := planTestCtrl(t, false, path, loud)
		c.paramPlanDryRun(ctx, loud, "")
		if l := logs.planLines(); len(l) != 0 {
			t.Fatalf("%s: want no plan, got %q", path, l)
		}
	}

	big := append([]byte(`{"model":"glm-5.3-flash","tool_choice":"required","messages":[{"role":"user","content":"`),
		append(bytes.Repeat([]byte("a"), paramPlanMaxBody), []byte(`"}]}`)...)...)
	c, logs, ctx = planTestCtrl(t, false, "/v1/chat/completions", big)
	c.paramPlanDryRun(ctx, big, "")
	if l := logs.planLines(); len(l) != 0 {
		t.Fatalf("want a body over the limit skipped, got %d lines", len(l))
	}
}

// A panic in the dry run must not reach the request, and what it logs must not
// quote the request.
func TestParamPlanDryRun_PanicDoesNotEscape(t *testing.T) {
	c, logs, _ := planTestCtrl(t, false, "/v1/chat/completions", nil)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder()) // no Request: reading its path panics
	c.paramPlanDryRun(ctx, []byte(`{"messages":[{"role":"user","content":"SECRET-PROMPT"}]}`), "")
	lines := logs.planLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "ERROR ") || !strings.Contains(lines[0], "panicked") {
		t.Fatalf("want one ERROR line about the panic, got %q", lines)
	}
	if strings.Contains(lines[0], "SECRET") {
		t.Fatalf("the panic line quotes the request: %q", lines[0])
	}
}

// On /messages the plan uses the messages endpoint (Anthropic spellings).
func TestParamPlanDryRun_MessagesSurface(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","max_tokens":10,"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`)
	c, logs, ctx := planTestCtrl(t, false, "/v1/messages", body)
	c.paramPlanDryRun(ctx, body, "")
	lines := logs.planLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "endpoint=messages") || !strings.Contains(lines[0], "tool_choice(required)=") {
		t.Fatalf("want one line planned as messages (tool_choice any is class required there), got %q", lines)
	}
}

// The built-in rules cover this row on /messages too (library v0.3.1): a named
// tool is judged by its rule there, not reported as having none.
func TestParamPlanDryRun_MessagesBuiltinRules(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","max_tokens":10,"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"f"}}`)
	c, logs, ctx := planTestCtrl(t, false, "/v1/messages", body)
	c.paramPlanDryRun(ctx, body, "")
	lines := logs.planLines()
	if len(lines) != 1 {
		t.Fatalf("want one line, got %q", lines)
	}
	if !strings.Contains(lines[0], "endpoint=messages") || !strings.Contains(lines[0], "tool_choice(function)=avoid:ignored") ||
		strings.Contains(lines[0], "tool_choice(function)=avoid:no_rule") || strings.Contains(lines[0], "tools(function)=avoid") {
		t.Fatalf("want the named tool avoided by its messages rule and tools served, got %q", lines[0])
	}
}

// On a wildcard deployment the resolved model is the client's own string. It
// names the row for the lookup, and must not be what the line prints.
func TestParamPlanDryRun_WildcardModelIsNotLogged(t *testing.T) {
	c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: nil})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	body := []byte(`{"model":"SECRET-client-model","messages":[{"role":"user","content":"hi"}],"tool_choice":"required",` +
		`"tools":[{"type":"function","function":{"name":"f"}}]}`)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.paramPlanDryRun(ctx, body, "SECRET-client-model")
	lines := logs.planLines()
	if len(lines) != 1 || !strings.Contains(lines[0], `model="*"`) {
		t.Fatalf("want one line labelled with the wildcard, got %q", lines)
	}
	if strings.Contains(lines[0], "SECRET") {
		t.Fatalf("the line prints the client's model string: %q", lines[0])
	}
}

// A row rule data cannot name is a property of the deployment: said once, at
// WARN, not on every request, and nothing is planned for it.
func TestParamPlanDryRun_UnnameableRowSaidOnce(t *testing.T) {
	paramRowKeyOnce = sync.Once{}
	t.Cleanup(func() { paramRowKeyOnce = sync.Once{} })
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"tool_choice":"required",` +
		`"tools":[{"type":"function","function":{"name":"f"}}]}`)
	c, logs, ctx := planTestCtrl(t, false, "/v1/chat/completions", body)
	c.contract = nil // self-hosted, no address: no identity and nothing else to name the row by
	c.paramPlanDryRun(ctx, body, "")
	c.paramPlanDryRun(ctx, body, "")
	lines := logs.planLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "WARN ") || !strings.Contains(lines[0], "cannot name its row") {
		t.Fatalf("want one WARN line for two requests, got %q", lines)
	}
}

// On a wildcard entry a client's model string can be one no row is named by.
// That is the request's doing, not the deployment's: nothing is planned,
// nothing is logged, and the one deployment warning is not spent.
func TestParamPlanDryRun_UnnameableModelIsSilent(t *testing.T) {
	paramRowKeyOnce = sync.Once{}
	t.Cleanup(func() { paramRowKeyOnce = sync.Once{} })
	c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: nil})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	for _, m := range []string{"has space", "a*b", "mod\u00e8le"} {
		body := []byte(`{"model":"` + m + `","messages":[{"role":"user","content":"hi"}],"tool_choice":"required"}`)
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.paramPlanDryRun(ctx, body, strings.ReplaceAll(m, "\\u00e8", "è"))
	}
	if lines := logs.planLines(); len(lines) != 0 {
		t.Fatalf("want nothing logged for a model string that names no row, got %q", lines)
	}
	fired := true
	paramRowKeyOnce.Do(func() { fired = false })
	if fired {
		t.Fatalf("a client's model string spent the deployment warning")
	}
}
