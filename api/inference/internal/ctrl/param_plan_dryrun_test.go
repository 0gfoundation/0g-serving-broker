package ctrl

// The rules and the planning are tested in the shared library. These tests
// cover what the broker adds: which row it names for itself, what is counted
// and (above all) what must never reach a label or a log, and that the dry run
// is wired into the forward path without changing the request.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	paramnorm "github.com/0gfoundation/0g-param-normalization"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/sirupsen/logrus"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/config"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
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

func planValues(r monitor.ParamPlanRequest) []string {
	var out []string
	for _, v := range r.Values {
		out = append(out, fmt.Sprintf("%s(%s)=%s", v.Param, v.Class, v.Outcome))
	}
	sort.Strings(out)
	return out
}

func TestParamPlanCount(t *testing.T) {
	rs := planTestRules(t)
	msg := `"model":"row-model","messages":[{"role":"user","content":"hi"}]`
	type want struct {
		servable, unknown, truncated bool
		values                       []string
	}
	cases := []struct {
		name      string
		body      string
		ep        paramnorm.Endpoint
		key       paramnorm.RowKey
		unplanned bool
		want      want
	}{
		{name: "every value forwarded as sent is a request with nothing to change",
			body: `{` + msg + `,"stop":["x"],"temperature":0.5,` + planTestTools + `,"tool_choice":"auto"}`,
			want: want{servable: true}},
		{name: "a value the rule says is ignored avoids the row",
			body: `{` + msg + `,` + planTestTools + `,"tool_choice":{"type":"function","function":{"name":"lookup_tool_name"}}}`,
			want: want{values: []string{"tool_choice(function)=avoid:ignored"}}},
		{name: "a value the rule says is refused avoids the row",
			body: `{` + msg + `,` + planTestTools + `,"tool_choice":"required"}`,
			want: want{values: []string{"tool_choice(required)=avoid:rejected"}}},
		{name: "a droppable value the row ignores would be dropped, and the row still serves",
			body: `{` + msg + `,"verbosity":"low"}`,
			want: want{servable: true, values: []string{"verbosity(present)=drop"}}},
		{name: "a translation is named",
			body: `{` + msg + `,"reasoning_effort":"medium"}`,
			want: want{servable: true, values: []string{"reasoning_effort(medium)=rewrite:level:low"}}},
		{name: "a value no rule covers",
			body: `{` + msg + `,"response_format":{"type":"json_object"}}`,
			want: want{values: []string{"response_format(json_object)=avoid:no_rule"}}},
		{name: "a spelling the tables do not know",
			body: `{` + msg + `,"reasoning_effort":"LOW"}`,
			want: want{values: []string{"reasoning_effort(?)=avoid:unreadable"}}},
		{name: "an output cap above the row's is cut to it",
			body: `{` + msg + `,"max_tokens":100000}`,
			want: want{servable: true, truncated: true}},
		{name: "unknown body fields are noted, not named",
			body: `{` + msg + `,"zz_first":1,"zz_second":2}`,
			want: want{servable: true, unknown: true}},
		{name: "rules for chat say nothing about messages",
			body: `{"model":"row-model","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup_tool_name","input_schema":{"type":"object"}}]}`,
			ep:   paramnorm.EndpointMessages,
			want: want{values: []string{"tools(function)=avoid:no_rule"}}},
		{name: "a broker the rules do not name",
			body: `{` + msg + `,` + planTestTools + `}`,
			key:  paramnorm.RowKey{Model: planTestModel, Address: "0x00000000000000000000000000000000000000Aa"},
			want: want{values: []string{"tools(function)=avoid:no_rule"}}},
		{name: "a key that cannot name rules is the caller's to report",
			body: `{` + msg + `,` + planTestTools + `}`,
			key:  paramnorm.RowKey{Model: planTestModel}, unplanned: true},
		{name: "a body that is not an object is someone else's answer", body: `[1,2]`, unplanned: true},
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
			got, planned, err := paramPlanCount(rs, []byte(tc.body), ep, key)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if planned == tc.unplanned {
				t.Fatalf("planned = %t, want %t (%+v)", planned, !tc.unplanned, got)
			}
			if tc.unplanned {
				return
			}
			if got.Endpoint != string(ep) {
				t.Errorf("endpoint = %q, want %q", got.Endpoint, ep)
			}
			if got.Servable != tc.want.servable || got.UnknownFields != tc.want.unknown || got.Truncated != tc.want.truncated {
				t.Errorf("servable/unknown/truncated = %t/%t/%t, want %t/%t/%t", got.Servable, got.UnknownFields, got.Truncated,
					tc.want.servable, tc.want.unknown, tc.want.truncated)
			}
			if g, w := planValues(got), tc.want.values; strings.Join(g, " ") != strings.Join(w, " ") {
				t.Errorf("values = %v, want %v", g, w)
			}
		})
	}
}

// The counts are read by the metrics reader, for requests whose body nobody
// outside the enclave may see. Whatever the request holds (in a value, in a
// key, in a spelling the tables do not know), none of it may become a label.
func TestParamPlanCount_CarriesNoRequestContent(t *testing.T) {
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
		// not JSON at all, and JSON cut short: nothing is counted (the library
		// answers both as "not an object")
		`SECRET-PROMPT`,
		`{"model":"row-model","messages":[{"role":"user","content":"SECRET-PROMPT`,
	}
	values := 0
	for _, ep := range []paramnorm.Endpoint{paramnorm.EndpointChat, paramnorm.EndpointMessages} {
		for i, body := range bodies {
			got, _, err := paramPlanCount(rs, []byte(body), ep, planTestKey())
			if err != nil {
				t.Fatalf("%s body %d: %v", ep, i, err)
			}
			values += len(got.Values)
			all := strings.ToLower(fmt.Sprintf("%+v", got))
			for _, s := range secrets {
				if strings.Contains(all, strings.ToLower(s)) {
					t.Errorf("%s body %d: %+v carries request content %q", ep, i, got, s)
				}
			}
		}
	}
	if values < 8 {
		t.Fatalf("only %d values counted over all bodies: the test is not exercising the labels", values)
	}
}

func TestTableWord(t *testing.T) {
	for in, want := range map[string]string{
		"reasoning_effort": "reasoning_effort", "level:low": "level:low", "thinking.type": "thinking.type", "?": "?",
		"json_schema_strict": "json_schema_strict", "": "?", "has space": "?", `quote"d`: "?", "new\nline": "?",
		strings.Repeat("a", 65): "?", "naïve": "?",
	} {
		if got := tableWord(in); got != want {
			t.Errorf("tableWord(%q) = %q, want %q", in, got, want)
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

// captureLogger records the lines written at debug, info, warning and error
// level, by any of the logger's spellings, and through WithFields; the rest
// (fatal, panic) goes to the embedded logger.
type captureLogger struct {
	log.Logger
	mu    sync.Mutex
	lines []string
}

func (l *captureLogger) Debugf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, "DEBUG "+fmt.Sprintf(format, args...))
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

func (l *captureLogger) add(level string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+" "+fmt.Sprint(args...))
}

func (l *captureLogger) Debug(args ...interface{})   { l.add("DEBUG", args...) }
func (l *captureLogger) Debugln(args ...interface{}) { l.add("DEBUG", args...) }
func (l *captureLogger) Info(args ...interface{})    { l.add("INFO", args...) }
func (l *captureLogger) Infoln(args ...interface{})  { l.add("INFO", args...) }
func (l *captureLogger) Print(args ...interface{})   { l.add("INFO", args...) }
func (l *captureLogger) Println(args ...interface{}) { l.add("INFO", args...) }
func (l *captureLogger) Printf(format string, args ...interface{}) {
	l.add("INFO", fmt.Sprintf(format, args...))
}
func (l *captureLogger) Warn(args ...interface{})      { l.add("WARN", args...) }
func (l *captureLogger) Warnln(args ...interface{})    { l.add("WARN", args...) }
func (l *captureLogger) Warning(args ...interface{})   { l.add("WARN", args...) }
func (l *captureLogger) Warningln(args ...interface{}) { l.add("WARN", args...) }
func (l *captureLogger) Warningf(format string, args ...interface{}) {
	l.add("WARN", fmt.Sprintf(format, args...))
}
func (l *captureLogger) Error(args ...interface{})   { l.add("ERROR", args...) }
func (l *captureLogger) Errorln(args ...interface{}) { l.add("ERROR", args...) }

// WithFields keeps capturing: a line written with fields is still a line.
func (l *captureLogger) WithFields(logrus.Fields) log.Logger { return l }

// all returns every captured line but the once-per-model line saying whether
// the built-in rules name the row (rulesMatchLine; it is about the
// deployment, not a request).
func (l *captureLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.lines {
		if !onceOnlyRulesLine.MatchString(s) {
			out = append(out, s)
		}
	}
	return out
}

// raw returns every captured line.
func (l *captureLogger) raw() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

const rulesMatchLine = "param rules: model "

// onceOnlyRulesLine matches the lines noteRulesMatch writes once per model and
// surface, and nothing else: all() leaves them out, so a "logs nothing per
// request" check still sees any other line, including one with the same
// prefix.
var onceOnlyRulesLine = regexp.MustCompile(`^INFO param rules: model "[^"]*" \((chat|messages)\)(: models admitted through the wildcard entry are matched by their own names; not reported| on this broker's row is named by the built-in rules: (true|false))$`)

func (l *captureLogger) planLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.lines {
		if strings.Contains(s, "param plan") {
			out = append(out, s)
		}
	}
	return out
}

// planSeries reads the dry run's counters out of reg as "name{labels} value"
// lines, without the const labels, sorted.
func planSeries(t *testing.T, reg *prometheus.Registry) []string {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []string
	for _, f := range fams {
		if !strings.HasPrefix(f.GetName(), "broker_param_plan") {
			continue
		}
		for _, m := range f.GetMetric() {
			out = append(out, fmt.Sprintf("%s{%s} %g", strings.TrimPrefix(f.GetName(), "broker_param_plan"), planLabels(m), m.GetCounter().GetValue()))
		}
	}
	sort.Strings(out)
	return out
}

func planLabels(m *dto.Metric) string {
	var parts []string
	for _, l := range m.GetLabel() {
		if l.GetName() == "server" || l.GetName() == "provider_address" {
			continue
		}
		parts = append(parts, l.GetName()+"="+l.GetValue())
	}
	return strings.Join(parts, ",")
}

func hasSeries(series []string, want string) bool {
	for _, s := range series {
		if s == want {
			return true
		}
	}
	return false
}

// planTestCtrl is a broker for glm-5.3-flash's Foundation row with its own
// metrics registry.
func planTestCtrl(t *testing.T, sealed bool, path string, body []byte) (*Ctrl, *captureLogger, *gin.Context, *prometheus.Registry) {
	t.Helper()
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: "glm-5.3-flash"})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	reg := prometheus.NewRegistry()
	c.SetMetrics(monitor.NewMetrics("plan-test", planTestAddress, reg))
	return c, logs, planTestCtx(sealed, path, body), reg
}

func planTestCtx(sealed bool, path string, body []byte) *gin.Context {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if sealed {
		ctx.Set(CtxKeyE2EESealed, true)
	}
	return ctx
}

// The forward path runs the dry run, on the body the client sent, for this
// broker's own row, logs nothing, and forwards exactly what it forwarded
// before.
func TestPrepareHTTPRequest_ParamPlanDryRunCountsAndChangesNothing(t *testing.T) {
	// tool_choice naming a function: the built-in rules say glm-5.3-flash's
	// broker ignores it. guided_json is an engine-control field the broker
	// strips before forwarding: the dry run reads the body as the client sent
	// it, so the field is still there (has_unknown_fields=true); reading the
	// body after the broker's rewrites would find none.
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

	c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	got := forward(c, ctx)
	if !bytes.Equal(body, sent) {
		t.Fatalf("the client's body was modified in place")
	}
	series := planSeries(t, reg)
	for _, w := range []string{
		`_requests_total{endpoint=chat,has_unknown_fields=true,model=glm-5.3-flash,sealed=false,servable=false,truncated=false} 1`,
		`_total{class=function,endpoint=chat,model=glm-5.3-flash,outcome=avoid:ignored,param=tool_choice,sealed=false} 1`,
	} {
		if !hasSeries(series, w) {
			t.Errorf("series %q lack %q", series, w)
		}
	}
	for _, l := range logs.all() {
		if strings.Contains(l, "param") || strings.Contains(l, "tool_choice") || strings.Contains(l, "avoid") {
			t.Fatalf("the dry run logged for a request: %q", l)
		}
	}
	if bytes.Contains(got, []byte("guided_json")) {
		t.Fatalf("the engine-control field was forwarded: the test no longer tells the client's body from the rewritten one")
	}

	// The same request through a broker with monitoring off (nothing is
	// planned) forwards the same bytes.
	plain, _, ctx2, _ := planTestCtrl(t, false, "/v1/chat/completions", body)
	plain.SetMetrics(nil)
	if want := forward(plain, ctx2); !bytes.Equal(got, want) {
		t.Fatalf("the dry run changed the forwarded body:\n got %s\nwant %s", got, want)
	}
}

// A request that arrived sealed is counted by outcome alone: which parameter
// and which class would let a reader of the metrics say what one sealed
// request set. The same body unsealed keeps both.
func TestParamPlanDryRun_SealedCountsOutcomeOnly(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"medium",` +
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],` +
		`"tool_choice":{"type":"function","function":{"name":"f"}}}`)
	c, logs, _, reg := planTestCtrl(t, true, "/v1/chat/completions", body)
	c.paramPlanDryRun(planTestCtx(true, "/v1/chat/completions", body), body, "")
	want := []string{
		`_requests_total{endpoint=chat,has_unknown_fields=false,model=glm-5.3-flash,sealed=true,servable=false,truncated=false} 1`,
		`_total{class=,endpoint=chat,model=glm-5.3-flash,outcome=avoid:ignored,param=,sealed=true} 1`,
		`_total{class=,endpoint=chat,model=glm-5.3-flash,outcome=rewrite:level:low,param=,sealed=true} 1`,
	}
	if series := planSeries(t, reg); strings.Join(series, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sealed request: got %q, want %q", series, want)
	}

	c.paramPlanDryRun(planTestCtx(false, "/v1/chat/completions", body), body, "")
	series := planSeries(t, reg)
	for _, w := range []string{
		`_total{class=function,endpoint=chat,model=glm-5.3-flash,outcome=avoid:ignored,param=tool_choice,sealed=false} 1`,
		`_total{class=medium,endpoint=chat,model=glm-5.3-flash,outcome=rewrite:level:low,param=reasoning_effort,sealed=false} 1`,
	} {
		if !hasSeries(series, w) {
			t.Errorf("unsealed request: series %q lack %q", series, w)
		}
	}
	for _, s := range series {
		if strings.Contains(s, "sealed=true") && !strings.Contains(s, "class=,") && strings.HasPrefix(s, "_total{") {
			t.Errorf("a sealed series carries a class: %q", s)
		}
		if strings.Contains(s, "sealed=true") && !strings.Contains(s, "param=,") && strings.HasPrefix(s, "_total{") {
			t.Errorf("a sealed series carries a parameter: %q", s)
		}
	}
	if l := logs.all(); len(l) != 0 {
		t.Fatalf("the dry run logged for requests: %q", l)
	}
}

// A request the rules forward as sent is counted in the denominator only; a
// surface without parameter rules, and a body over the limit, are not planned.
func TestParamPlanDryRun_WhatIsNotPlanned(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stop":["x"]}`)
	c, _, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	c.paramPlanDryRun(ctx, body, "")
	series := planSeries(t, reg)
	if len(series) != 1 || series[0] != `_requests_total{endpoint=chat,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=false} 1` {
		t.Fatalf("want the request counted once and no value, got %q", series)
	}

	loud := []byte(`{"model":"glm-5.3-flash","input":"hi","tool_choice":"required","tools":[{"type":"function","function":{"name":"f"}}]}`)
	for _, path := range []string{"/v1/embeddings", "/v1/responses", "/v1/models"} {
		c, _, ctx, reg := planTestCtrl(t, false, path, loud)
		c.paramPlanDryRun(ctx, loud, "")
		if s := planSeries(t, reg); len(s) != 0 {
			t.Fatalf("%s: want no plan, got %q", path, s)
		}
	}

	big := append([]byte(`{"model":"glm-5.3-flash","tool_choice":"required","messages":[{"role":"user","content":"`),
		append(bytes.Repeat([]byte("a"), paramPlanMaxBody), []byte(`"}]}`)...)...)
	c, _, ctx, reg = planTestCtrl(t, false, "/v1/chat/completions", big)
	c.paramPlanDryRun(ctx, big, "")
	if s := planSeries(t, reg); len(s) != 0 {
		t.Fatalf("want a body over the limit skipped, got %q", s)
	}
}

// A panic in the dry run must not reach the request. It is counted every time
// and said once, and what is said names the panic's type, never its value:
// the value can quote the body.
func TestParamPlanDryRun_PanicDoesNotEscape(t *testing.T) {
	paramPlanPanicOnce = sync.Once{}
	orig := paramPlanCountFn
	t.Cleanup(func() { paramPlanPanicOnce = sync.Once{}; paramPlanCountFn = orig })
	paramPlanCountFn = func(_ *paramnorm.Ruleset, body []byte, _ paramnorm.Endpoint, _ paramnorm.RowKey) (monitor.ParamPlanRequest, bool, error) {
		panic("cannot plan: " + string(body))
	}
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"SECRET-PROMPT"}]}`)
	c, logs, _, reg := planTestCtrl(t, true, "/v1/chat/completions", body)
	for i := 0; i < 2; i++ {
		c.paramPlanDryRun(planTestCtx(true, "/v1/chat/completions", body), body, "")
	}
	if s := planSeries(t, reg); len(s) != 1 || s[0] != `_errors_total{kind=panic} 2` {
		t.Fatalf("want both panics counted, got %q", s)
	}
	lines := logs.all()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "ERROR ") || !strings.Contains(lines[0], "panicked") {
		t.Fatalf("want one ERROR line for two panics, got %q", lines)
	}
	if strings.Contains(lines[0], "SECRET") {
		t.Fatalf("the panic line quotes the request: %q", lines[0])
	}
}

// An error from planning is counted and nothing is logged: its message can
// quote the body.
func TestParamPlanDryRun_PlanErrorIsCountedNotLogged(t *testing.T) {
	orig := paramPlanCountFn
	t.Cleanup(func() { paramPlanCountFn = orig })
	paramPlanCountFn = func(_ *paramnorm.Ruleset, body []byte, _ paramnorm.Endpoint, _ paramnorm.RowKey) (monitor.ParamPlanRequest, bool, error) {
		return monitor.ParamPlanRequest{}, false, fmt.Errorf("bad body %s", body)
	}
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"SECRET-PROMPT"}]}`)
	c, logs, ctx, reg := planTestCtrl(t, true, "/v1/chat/completions", body)
	c.paramPlanDryRun(ctx, body, "")
	if s := planSeries(t, reg); len(s) != 1 || s[0] != `_errors_total{kind=plan} 1` {
		t.Fatalf("want the error counted, got %q", s)
	}
	if l := logs.all(); len(l) != 0 {
		t.Fatalf("a planning error was logged: %q", l)
	}
}

// With monitoring off the counts would go nowhere: nothing is planned, so a
// request that would make the dry run panic does not.
func TestParamPlanDryRun_OffWithoutMonitoring(t *testing.T) {
	paramPlanPanicOnce = sync.Once{}
	t.Cleanup(func() { paramPlanPanicOnce = sync.Once{} })
	c, logs, _, _ := planTestCtrl(t, false, "/v1/chat/completions", nil)
	c.SetMetrics(nil)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder()) // no Request: planning would panic on it
	c.paramPlanDryRun(ctx, []byte(`{"messages":[]}`), "")
	if l := logs.planLines(); len(l) != 0 {
		t.Fatalf("the dry run ran with monitoring off: %q", l)
	}
}

// On /messages the plan uses the messages endpoint (Anthropic spellings):
// tool_choice any is class required there.
func TestParamPlanDryRun_MessagesSurface(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","max_tokens":10,"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`)
	c, _, ctx, reg := planTestCtrl(t, false, "/v1/messages", body)
	c.paramPlanDryRun(ctx, body, "")
	found := false
	for _, s := range planSeries(t, reg) {
		if strings.HasPrefix(s, "_total{class=required,endpoint=messages,") && strings.Contains(s, "param=tool_choice,") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want tool_choice any counted as class required on messages, got %q", planSeries(t, reg))
	}
}

// The built-in rules cover this row on /messages too (since library v0.3.1):
// a named tool is judged by its rule there, not counted as having none, and
// tools are served.
func TestParamPlanDryRun_MessagesBuiltinRules(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","max_tokens":10,"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"f"}}`)
	c, _, ctx, reg := planTestCtrl(t, false, "/v1/messages", body)
	c.paramPlanDryRun(ctx, body, "")
	series := planSeries(t, reg)
	want := []string{
		`_requests_total{endpoint=messages,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=false,truncated=false} 1`,
		`_total{class=function,endpoint=messages,model=glm-5.3-flash,outcome=avoid:ignored,param=tool_choice,sealed=false} 1`,
	}
	if strings.Join(series, "\n") != strings.Join(want, "\n") {
		t.Fatalf("want the named tool avoided by its messages rule and nothing else, got %q", series)
	}
}

// On a wildcard deployment the resolved model is the client's own string. It
// names the row for the lookup, and must not become a label.
func TestParamPlanDryRun_WildcardModelIsNotALabel(t *testing.T) {
	c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: nil})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	reg := prometheus.NewRegistry()
	c.SetMetrics(monitor.NewMetrics("plan-test", planTestAddress, reg))
	body := []byte(`{"model":"SECRET-client-model","messages":[{"role":"user","content":"hi"}],"tool_choice":"required",` +
		`"tools":[{"type":"function","function":{"name":"f"}}]}`)
	c.paramPlanDryRun(planTestCtx(false, "/v1/chat/completions", body), body, "SECRET-client-model")
	series := planSeries(t, reg)
	if len(series) == 0 {
		t.Fatalf("nothing counted")
	}
	for _, s := range series {
		if !strings.Contains(s, "model=*,") {
			t.Errorf("series %q is not labelled with the wildcard", s)
		}
		if strings.Contains(s, "SECRET") {
			t.Errorf("series %q carries the client's model string", s)
		}
	}
}

// A row rule data cannot name is a property of the deployment: said once, at
// WARN, not on every request, and nothing is planned for it.
func TestParamPlanDryRun_UnnameableRowSaidOnce(t *testing.T) {
	paramRowKeyOnce = sync.Once{}
	t.Cleanup(func() { paramRowKeyOnce = sync.Once{} })
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"tool_choice":"required",` +
		`"tools":[{"type":"function","function":{"name":"f"}}]}`)
	c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	c.contract = nil // self-hosted, no address: no identity and nothing else to name the row by
	c.paramPlanDryRun(ctx, body, "")
	c.paramPlanDryRun(ctx, body, "")
	lines := logs.planLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "WARN ") || !strings.Contains(lines[0], "cannot name this row") {
		t.Fatalf("want one WARN line for two requests, got %q", lines)
	}
	if s := planSeries(t, reg); len(s) != 0 {
		t.Fatalf("want nothing counted for a row rule data cannot name, got %q", s)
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
	reg := prometheus.NewRegistry()
	c.SetMetrics(monitor.NewMetrics("plan-test", planTestAddress, reg))
	for _, m := range []string{"has space", "a*b", "mod\u00e8le"} {
		body := []byte(`{"model":"` + m + `","messages":[{"role":"user","content":"hi"}],"tool_choice":"required"}`)
		c.paramPlanDryRun(planTestCtx(false, "/v1/chat/completions", body), body, strings.ReplaceAll(m, "\\u00e8", "è"))
	}
	if lines := logs.planLines(); len(lines) != 0 {
		t.Fatalf("want nothing logged for a model string that names no row, got %q", lines)
	}
	if s := planSeries(t, reg); len(s) != 0 {
		t.Fatalf("want nothing counted for a model string that names no row, got %q", s)
	}
	fired := true
	paramRowKeyOnce.Do(func() { fired = false })
	if fired {
		t.Fatalf("a client's model string spent the deployment warning")
	}
}

// A body the library cannot plan (not a JSON object) is counted nowhere.
func TestParamPlanDryRun_UnplannableBodyIsNotCounted(t *testing.T) {
	for _, body := range []string{`[1,2]`, `"x"`, `{"model":`} {
		c, logs, ctx, reg := planTestCtrl(t, true, "/v1/chat/completions", []byte(body))
		c.paramPlanDryRun(ctx, []byte(body), "")
		if s := planSeries(t, reg); len(s) != 0 {
			t.Errorf("%s: counted %q", body, s)
		}
		if l := logs.all(); len(l) != 0 {
			t.Errorf("%s: logged %q", body, l)
		}
	}
}

// docs/design/param-rules-dry-run.md ("What the counters tell their reader")
// lists, for a sealed request, the (row, endpoint, outcome) cells with few
// values behind them: there the outcome alone says which parameter the
// request set. This pins that list, copied into want below, to the rule data:
// a library upgrade that changes which cells are small fails here. The test
// does not read the note: when want changes, update the note's table by hand.
func TestParamPlanOutcomeCellsMatchTheDesignNote(t *testing.T) {
	rs, err := paramnorm.ParseRules(paramnorm.BuiltinRules())
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		model, address string
		ep             paramnorm.Endpoint
	}
	rows := []row{
		{"0GM-1.0-35B-A3B", "0xf4fb8d2bd856e672b5f9848b0ed235a20079b250", paramnorm.EndpointChat},
		{"0GM-1.0-35B-A3B", "0xf4fb8d2bd856e672b5f9848b0ed235a20079b250", paramnorm.EndpointMessages},
		{"0GM-1.0-35B-A3B-SIA", "0x15add680050ecd0b25eb7d480e7bb1f48594eabe", paramnorm.EndpointChat},
		{"Unlimited-OCR", "0x54aca19a4ca09b1f9b5b710531fe5717e1c8bb4a", paramnorm.EndpointChat},
		{"glm-5.3", "0xd179f4526064846de9a9e9d93683af75cb72e503", paramnorm.EndpointChat},
		{"glm-5.3", "0xd179f4526064846de9a9e9d93683af75cb72e503", paramnorm.EndpointMessages},
		{"glm-5.3-flash", "0x2161583f7ba3a01c011987e418f8ce957649348c", paramnorm.EndpointChat},
		{"glm-5.3-flash", "0x2161583f7ba3a01c011987e418f8ce957649348c", paramnorm.EndpointMessages},
		{"glm-5.3-flash", "0xd14b937ad1c5d944124717bdc8d1c6e8d675150e", paramnorm.EndpointChat},
		{"glm-5.3-flash", "0xd14b937ad1c5d944124717bdc8d1c6e8d675150e", paramnorm.EndpointMessages},
	}
	// Every row the built-in rules carry must be in the list above: a row the
	// library adds is a new set of cells the note does not cover.
	var builtin struct {
		Rows []struct {
			Model    string `json:"model"`
			Address  string `json:"address"`
			Endpoint string `json:"endpoint"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(paramnorm.BuiltinRules(), &builtin); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, r := range rows {
		listed[r.model+" "+r.address+" "+string(r.ep)] = true
	}
	for _, r := range builtin.Rows {
		ep := r.Endpoint
		if ep == "" {
			ep = string(paramnorm.EndpointChat)
		}
		if !listed[r.Model+" "+strings.ToLower(r.Address)+" "+ep] {
			t.Errorf("built-in row %s %s on %s is not in this test or the design note's table", r.Model, r.Address, ep)
		}
	}
	params, _, _ := paramnorm.Catalog()
	got := map[string]int{}
	for _, r := range rows {
		rr := rs.ForRow(paramnorm.RowKey{Model: r.model, Address: r.address}, r.ep)
		for name, info := range params {
			for _, class := range info.Classes {
				out := paramPlanOutcome(paramnorm.Decide(rr, paramnorm.Value{Param: name, Class: class}, paramnorm.PlanOptions{}))
				if out == "" || out == "avoid:no_rule" {
					continue
				}
				// Counted by address: two rows of one model (glm-5.3-flash
				// has two) are two sets of cells, each pinned on its own.
				got[r.model+" "+shortAddress(r.address)+" "+string(r.ep)+" "+out]++
			}
		}
	}
	want := map[string]int{
		"0GM-1.0-35B-A3B 0xf4fb…b250 chat rewrite:chat_template_kwargs":     1,
		"0GM-1.0-35B-A3B 0xf4fb…b250 chat avoid:ignored":                    1,
		"0GM-1.0-35B-A3B 0xf4fb…b250 chat drop":                             2,
		"0GM-1.0-35B-A3B 0xf4fb…b250 messages drop":                         1,
		"0GM-1.0-35B-A3B-SIA 0x15ad…eabe chat avoid:ignored":                6,
		"0GM-1.0-35B-A3B-SIA 0x15ad…eabe chat rewrite:chat_template_kwargs": 1,
		"0GM-1.0-35B-A3B-SIA 0x15ad…eabe chat avoid:rejected":               1,
		"0GM-1.0-35B-A3B-SIA 0x15ad…eabe chat drop":                         2,
		"Unlimited-OCR 0x54ac…bb4a chat avoid:rejected":                     1,
		"Unlimited-OCR 0x54ac…bb4a chat drop":                               1,
		"glm-5.3 0xd179…e503 chat avoid:ignored":                            4,
		"glm-5.3 0xd179…e503 chat drop":                                     2,
		"glm-5.3 0xd179…e503 chat rewrite:level:low":                        2,
		"glm-5.3 0xd179…e503 chat rewrite:level:high":                       1,
		"glm-5.3-flash 0x2161…348c chat avoid:ignored":                      6,
		"glm-5.3-flash 0x2161…348c chat drop":                               1,
		"glm-5.3-flash 0x2161…348c chat rewrite:level:low":                  2,
		"glm-5.3-flash 0x2161…348c chat rewrite:level:high":                 1,
		"glm-5.3-flash 0x2161…348c messages avoid:ignored":                  1,
		"glm-5.3 0xd179…e503 messages avoid:ignored":                        1,
		"glm-5.3-flash 0x2161…348c messages avoid:rejected":                 1,
		// The second glm-5.3-flash row (library v0.5.0): its cells are the
		// first row's (it writes no seed or top_k, which the first row
		// supports: a value with no rule on a drop-class parameter is forwarded).
		"glm-5.3-flash 0xd14b…150e chat avoid:ignored":      6,
		"glm-5.3-flash 0xd14b…150e chat drop":               1,
		"glm-5.3-flash 0xd14b…150e chat rewrite:level:low":  2,
		"glm-5.3-flash 0xd14b…150e chat rewrite:level:high": 1,
		"glm-5.3-flash 0xd14b…150e messages avoid:ignored":  1,
		"glm-5.3-flash 0xd14b…150e messages avoid:rejected": 1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s: %d values behind it, the design note says %d", k, got[k], n)
		}
	}
	for k, n := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: %d values behind it, and the design note does not list the cell", k, n)
		}
	}
}
