package ctrl

// The rules and Apply are tested in the shared library. These tests cover what
// the broker adds: that the rules are carried out on the forward path for this
// broker's own row, what that changes with the built-in rules, what is counted
// (names, never values), that nothing is logged per request, and that no
// failure reaches the request.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	paramnorm "github.com/0gfoundation/0g-param-normalization"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

const applyMsg = `"messages":[{"role":"user","content":"hi"}]`

// appliedSeries reads broker_param_rules_applied_total and
// broker_param_plan_errors_total out of reg, sorted.
func appliedSeries(t *testing.T, reg *prometheus.Registry) []string {
	t.Helper()
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []string
	for _, f := range fams {
		if f.GetName() != "broker_param_rules_applied_total" && f.GetName() != "broker_param_plan_errors_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			out = append(out, fmt.Sprintf("%s{%s} %g", strings.TrimPrefix(f.GetName(), "broker_param_"), planLabels(m), m.GetCounter().GetValue()))
		}
	}
	sort.Strings(out)
	return out
}

// appliedLines is every line logged, whatever it says: carrying the rules out
// logs nothing per request.
func appliedLines(l *captureLogger) []string { return l.all() }

// rowCtrl is a broker for one built-in row.
func rowCtrl(t *testing.T, model, address string, sealed bool, path string, body []byte) (*Ctrl, *captureLogger, *gin.Context, *prometheus.Registry) {
	t.Helper()
	c := newChatbotTestCtrl(t, config.Service{Type: "chatbot", ModelType: model})
	c.contract = &providercontract.ProviderContract{ProviderAddress: address}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	reg := prometheus.NewRegistry()
	c.SetMetrics(monitor.NewMetrics("apply-test", address, reg))
	return c, logs, planTestCtx(sealed, path, body), reg
}

func forwardBody(t *testing.T, c *Ctrl, ctx *gin.Context, path string, body []byte) map[string]json.RawMessage {
	t.Helper()
	req, err := c.PrepareHTTPRequest(ctx, "http://upstream.invalid"+path, body, "chatbot")
	if err != nil {
		t.Fatalf("PrepareHTTPRequest: %v", err)
	}
	out, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read forwarded body: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("forwarded body is not an object: %v (%s)", err, out)
	}
	return m
}

// The forward path carries out the row's rules: the dropped value is gone, the
// level is translated, the broker's own fields and everything else are as
// before; each change is counted with its name, and nothing is logged for
// it.
func TestPrepareHTTPRequest_AppliesParamRules(t *testing.T) {
	const model, address = "glm-5.3", "0xD179F4526064846dE9a9E9D93683AF75CB72E503"
	body := []byte(`{"model":"glm-5.3","stream":true,` + applyMsg + `,"reasoning_effort":"medium","parallel_tool_calls":false,"temperature":0.25,"stop":["zzstop"]}`)
	sent := bytes.Clone(body)
	c, logs, ctx, reg := rowCtrl(t, model, address, false, "/v1/chat/completions", body)
	got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
	if !bytes.Equal(body, sent) {
		t.Fatalf("the client's body was modified in place")
	}
	if _, ok := got["parallel_tool_calls"]; ok {
		t.Errorf("parallel_tool_calls was forwarded: %s", got["parallel_tool_calls"])
	}
	if string(got["reasoning_effort"]) != `"low"` {
		t.Errorf("reasoning_effort = %s, want \"low\"", got["reasoning_effort"])
	}
	for k, want := range map[string]string{"temperature": `0.25`, "stop": `["zzstop"]`, "stream": `true`, "model": `"glm-5.3"`} {
		if string(got[k]) != want {
			t.Errorf("%s = %s, want %s", k, got[k], want)
		}
	}
	if !strings.Contains(string(got["stream_options"]), "include_usage") {
		t.Errorf("the broker's stream_options is gone: %s", got["stream_options"])
	}
	want := []string{
		`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3,param=parallel_tool_calls,sealed=false} 1`,
		`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3,param=reasoning_effort,sealed=false} 1`,
	}
	if s := appliedSeries(t, reg); strings.Join(s, "\n") != strings.Join(want, "\n") {
		t.Errorf("series = %q, want %q", s, want)
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("carrying the rules out logged %q", l)
	}
	for _, l := range logs.all() {
		for _, v := range []string{"reasoning_effort", "parallel_tool_calls", "medium", "zzstop", "0.25", `"hi"`, "false,"} {
			if strings.Contains(l, v) {
				t.Errorf("a log line names a changed parameter or carries a value from the request (%q): %q", v, l)
			}
		}
	}

	// The same request through a broker the rules do not name is forwarded
	// with both values as sent: the difference above is the rules'.
	plain, plainLogs, ctx2, plainReg := rowCtrl(t, model, "0x00000000000000000000000000000000000000Aa", false, "/v1/chat/completions", body)
	was := forwardBody(t, plain, ctx2, "/v1/chat/completions", body)
	if string(was["parallel_tool_calls"]) != `false` || string(was["reasoning_effort"]) != `"medium"` {
		t.Fatalf("without rules: %s / %s", was["parallel_tool_calls"], was["reasoning_effort"])
	}
	delete(was, "parallel_tool_calls")
	delete(was, "reasoning_effort")
	delete(got, "reasoning_effort")
	if a, b := fmt.Sprint(len(got), string(got["messages"]), string(got["stream_options"])), fmt.Sprint(len(was), string(was["messages"]), string(was["stream_options"])); a != b {
		t.Errorf("the rest of the body differs: %s vs %s", a, b)
	}
	if s, l := appliedSeries(t, plainReg), appliedLines(plainLogs); len(s) != 0 || len(l) != 0 {
		t.Errorf("without rules: series %q, lines %q", s, l)
	}
}

// On a multi-model broker the row is the one the request's model resolved to,
// not the service's default: a model the rules name is rewritten, another on
// the same broker is not.
func TestPrepareHTTPRequest_AppliesParamRulesForTheResolvedModel(t *testing.T) {
	svc := config.Service{Type: "chatbot", ModelType: "other-model", ModelPricing: []config.ModelPricingEntry{
		{Model: "other-model"}, {Model: "glm-5.3-flash"},
	}}
	if err := svc.BuildModelPricingMap(); err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]string{"glm-5.3-flash": `"high"`, "other-model": `"xhigh"`} {
		body := []byte(`{"model":"` + model + `",` + applyMsg + `,"reasoning_effort":"xhigh"}`)
		c := newChatbotTestCtrl(t, svc)
		c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
		reg := prometheus.NewRegistry()
		c.SetMetrics(monitor.NewMetrics("apply-test", planTestAddress, reg))
		got := forwardBody(t, c, planTestCtx(false, "/v1/chat/completions", body), "/v1/chat/completions", body)
		if string(got["reasoning_effort"]) != want {
			t.Errorf("%s: reasoning_effort = %s, want %s", model, got["reasoning_effort"], want)
		}
		s := appliedSeries(t, reg)
		if model == "other-model" && len(s) != 0 {
			t.Errorf("other-model: series %q", s)
		}
		if model == "glm-5.3-flash" && (len(s) != 1 || s[0] != `rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=reasoning_effort,sealed=false} 1`) {
			t.Errorf("glm-5.3-flash: series %q", s)
		}
	}
}

// A self-hosted broker forwards only the fields on its allowlist
// (engine_controls.go), and verbosity is not one: it is gone before the rules
// run, so the rule that drops it has nothing to do there and reports nothing.
func TestPrepareHTTPRequest_SelfHostedStripsVerbosityBeforeTheRules(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"verbosity":"low"}`)
	c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	if !c.Service.IsSelfHosted() {
		t.Skip("the test broker is not self-hosted")
	}
	got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
	if _, ok := got["verbosity"]; ok {
		t.Fatalf("verbosity forwarded")
	}
	if s, l := appliedSeries(t, reg), appliedLines(logs); len(s) != 0 || len(l) != 0 {
		t.Errorf("series %q, lines %q", s, l)
	}
}

// A sealed request is rewritten the same way. Its counters carry no parameter
// name, and nothing at all is logged for it.
func TestApplyParamRules_Sealed(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"reasoning_effort":"xhigh","verbosity":"high"}`)
	c, logs, ctx, reg := planTestCtrl(t, true, "/v1/chat/completions", body)
	out := c.normalizeForTest(ctx, body, "")
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["verbosity"]; ok || string(got["reasoning_effort"]) != `"high"` {
		t.Fatalf("sealed request not rewritten: %s", out)
	}
	want := []string{
		`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3-flash,param=,sealed=true} 1`,
		`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=,sealed=true} 1`,
	}
	if s := appliedSeries(t, reg); strings.Join(s, "\n") != strings.Join(want, "\n") {
		t.Errorf("series = %q, want %q", s, want)
	}
	if l := logs.all(); len(l) != 0 {
		t.Errorf("a changed sealed request logged %q", l)
	}
}

// Nothing is logged for a request the rules change, sealed or not: only the
// counter moves.
func TestApplyParamRules_LogsNothingPerRequest(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"reasoning_effort":"xhigh","verbosity":"high"}`)
		c, logs, ctx, reg := planTestCtrl(t, sealed, "/v1/chat/completions", body)
		if out := c.normalizeForTest(ctx, body, ""); bytes.Equal(out, body) {
			t.Fatalf("sealed=%t: not rewritten: %s", sealed, out)
		}
		if s := appliedSeries(t, reg); len(s) != 2 {
			t.Errorf("sealed=%t: series %q", sealed, s)
		}
		if l := logs.all(); len(l) != 0 {
			t.Errorf("sealed=%t: logged %q", sealed, l)
		}
	}
}

// What the built-in rules change on each Foundation row, pinned: a library
// upgrade that changes it fails here, and docs/design/param-rules-apply.md
// must be re-read with it.
func TestApplyParamRules_BuiltinRows(t *testing.T) {
	rs, err := paramnorm.BuiltinRuleset()
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Rows []struct{ Model, Address, Endpoint string }
	}
	if err := json.Unmarshal(paramnorm.BuiltinRules(), &raw); err != nil {
		t.Fatal(err)
	}
	fragments := []string{
		`"stream":true,"stream_options":{"include_usage":true}`, `"verbosity":"low"`,
		`"parallel_tool_calls":false`, `"parallel_tool_calls":true`, `"seed":7`,
		`"reasoning_effort":"none"`, `"reasoning_effort":"minimal"`, `"reasoning_effort":"low"`, `"reasoning_effort":"medium"`,
		`"reasoning_effort":"high"`, `"reasoning_effort":"xhigh"`, `"reasoning_effort":"max"`,
		`"enable_thinking":false`, `"enable_thinking":true`, `"thinking":{"type":"disabled"}`,
		`"thinking":{"type":"enabled","budget_tokens":2000}`, `"thinking":{"type":"enabled","display":"updates"}`, `"thinking":{"type":"adaptive"}`,
		`"chat_template_kwargs":{"enable_thinking":false}`, `"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"medium"}`,
		`"n":2`, `"logprobs":true,"top_logprobs":3`, `"response_format":{"type":"json_object"}`, `"stop":["x"]`, `"stop_sequences":["x"]`,
		`"top_k":5`, `"temperature":0.3,"top_p":0.9`, `"frequency_penalty":0.1,"presence_penalty":0.1`, `"logit_bias":{"1":2}`,
		`"user":"u","metadata":{"a":"b"}`, `"max_tokens":100`, `"max_completion_tokens":100`, `"max_tokens":999999`,
		`"service_tier":"auto"`, `"prompt_cache_key":"k"`, `"store":true`, `"lora_adapter_name":"ft-x"`, `"output_config":{"effort":"medium"}`,
		`"tools":[{"type":"function","function":{"name":"f","parameters":{}}}],"tool_choice":"required"`,
		`"tools":[{"name":"f","input_schema":{}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}`,
	}
	want := map[string][]string{
		"0GM-1.0-35B-A3B 0xf4fb…b250 chat": {
			`"parallel_tool_calls":false => dropped parallel_tool_calls`,
			`"thinking":{"type":"disabled"} => translated thinking.type disabled->chat_template_kwargs:off`,
			`"verbosity":"low" => dropped verbosity`,
		},
		"0GM-1.0-35B-A3B-SIA 0x15ad…eabe chat": {
			`"seed":7 => dropped seed`,
			`"thinking":{"type":"disabled"} => translated thinking.type disabled->chat_template_kwargs:off`,
			`"verbosity":"low" => dropped verbosity`,
		},
		"Unlimited-OCR 0x54ac…bb4a chat": {
			`"verbosity":"low" => dropped verbosity`,
		},
		"glm-5.3 0xd179…e503 chat": {
			`"parallel_tool_calls":false => dropped parallel_tool_calls`,
			`"reasoning_effort":"medium" => translated reasoning_effort medium->low`,
			`"reasoning_effort":"minimal" => translated reasoning_effort minimal->low`,
			`"reasoning_effort":"xhigh" => translated reasoning_effort xhigh->high`,
			`"verbosity":"low" => dropped verbosity`,
		},
		"glm-5.3-flash 0x2161…348c chat": {
			`"reasoning_effort":"medium" => translated reasoning_effort medium->low`,
			`"reasoning_effort":"minimal" => translated reasoning_effort minimal->low`,
			`"reasoning_effort":"xhigh" => translated reasoning_effort xhigh->high`,
			`"verbosity":"low" => dropped verbosity`,
		},
		// The second glm-5.3-flash row (library v0.5.0) changes the same values
		// as the first.
		"glm-5.3-flash 0xd14b…150e chat": {
			`"reasoning_effort":"medium" => translated reasoning_effort medium->low`,
			`"reasoning_effort":"minimal" => translated reasoning_effort minimal->low`,
			`"reasoning_effort":"xhigh" => translated reasoning_effort xhigh->high`,
			`"verbosity":"low" => dropped verbosity`,
		},
		"0GM-1.0-35B-A3B 0xf4fb…b250 messages": {
			`"parallel_tool_calls":false => dropped parallel_tool_calls`,
			`"tools":[{"name":"f","input_schema":{}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true} => dropped parallel_tool_calls`,
		},
		"glm-5.3-flash 0x2161…348c messages": nil,
		"glm-5.3-flash 0xd14b…150e messages": nil,
		"glm-5.3 0xd179…e503 messages":       nil,
	}
	seen := map[string]bool{}
	for _, r := range raw.Rows {
		// By address: a model with two rows (glm-5.3-flash) is two entries.
		name := r.Model + " " + shortAddress(strings.ToLower(r.Address)) + " " + r.Endpoint
		seen[name] = true
		var got []string
		for _, f := range fragments {
			body := []byte(`{"model":"` + r.Model + `",` + applyMsg + `,` + f + `}`)
			// The rules part alone: no Row, no config step.
			format := config.APIFormatOpenAI
			if r.Endpoint == "messages" {
				format = config.APIFormatAnthropic
			}
			res, err := paramnorm.NormalizeWithRules(paramnorm.Request{Body: body, Format: format}, rs, paramnorm.RowKey{Model: r.Model, Address: r.Address}, nil, paramnorm.Options{Rules: paramnorm.On})
			if err != nil || res.Rules != paramnorm.RulesPlanned || len(res.RuleSkipped) != 0 {
				t.Errorf("%s %s: err=%v outcome=%s skipped=%v", name, f, err, res.Rules, res.RuleSkipped)
			}
			for _, ch := range res.RuleChanges {
				s := f + " => " + string(ch.Action) + " " + ch.Param
				if ch.Action == paramnorm.ActionTranslated {
					s += " " + ch.From + "->" + ch.To
				}
				got = append(got, s)
			}
			if len(res.RuleChanges) == 0 && !bytes.Equal(res.Body, body) {
				t.Errorf("%s %s: no change reported, body differs", name, f)
			}
		}
		sort.Strings(got)
		w, listed := want[name]
		if !listed {
			t.Errorf("built-in row %s is not listed in this test", name)
		}
		if strings.Join(got, "\n") != strings.Join(w, "\n") {
			t.Errorf("%s:\n got %q\nwant %q", name, got, w)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("row %s is no longer in the built-in rules", name)
		}
	}
}

// A request the rules leave alone is forwarded byte for byte as a broker with
// no rules for its row forwards it, with nothing counted and nothing logged.
func TestApplyParamRules_UnchangedRequestIsUntouched(t *testing.T) {
	for _, body := range []string{
		`{"model":"glm-5.3-flash",` + applyMsg + `,"temperature":0.5,"reasoning_effort":"high"}`,
		// a value the rules say the row ignores but do not drop: forwarded
		`{"model":"glm-5.3-flash",` + applyMsg + `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"f"}}}`,
		// a value no rule covers
		`{"model":"glm-5.3-flash",` + applyMsg + `,"response_format":{"type":"json_object"},"zz_unknown":1}`,
	} {
		c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", []byte(body))
		if out := c.normalizeForTest(ctx, []byte(body), ""); string(out) != body {
			t.Errorf("body changed:\n got %s\nwant %s", out, body)
		}
		if s := appliedSeries(t, reg); len(s) != 0 {
			t.Errorf("counted %q for %s", s, body)
		}
		if l := appliedLines(logs); len(l) != 0 {
			t.Errorf("logged %q for %s", l, body)
		}
	}
}

// Nothing is refused: a request carrying a value the rules say the row cannot
// serve still gets the row's drops and translations, and that value goes as it
// came.
func TestApplyParamRules_AvoidedValueDoesNotStopTheRest(t *testing.T) {
	const model, address = "glm-5.3", "0xD179F4526064846dE9a9E9D93683AF75CB72E503"
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"parallel_tool_calls":false,"reasoning_effort":"xhigh","web_search_options":{"search_context_size":"low"}}`)
	rs, _ := builtinParamRules()
	plan, err := paramnorm.Plan(rs, body, paramnorm.EndpointChat, []paramnorm.RowKey{{Model: model, Address: address}}, paramnorm.PlanOptions{})
	var reject *paramnorm.RejectError
	if !errors.As(err, &reject) || len(plan.Rows) != 1 || plan.Rows[0].Servable {
		t.Fatalf("the request is meant to be one the row does not serve (err %v)", err)
	}
	c, _, ctx, _ := rowCtrl(t, model, address, false, "/v1/chat/completions", body)
	var got map[string]json.RawMessage
	if err := json.Unmarshal(c.normalizeForTest(ctx, body, ""), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["parallel_tool_calls"]; ok || string(got["reasoning_effort"]) != `"high"` {
		t.Errorf("drops and translations not carried out: %v", got)
	}
	if string(got["web_search_options"]) != `{"search_context_size":"low"}` {
		t.Errorf("an avoided value was changed: %s", got["web_search_options"])
	}
}

// A broker the built-in rules do not name changes nothing, whatever the
// request carries, and its body is not planned at all: neither a body over
// the limit nor a planning failure is counted for it.
func TestApplyParamRules_RowWithoutRules(t *testing.T) {
	planned := 0
	hookRules(t, func(req paramnorm.Request, rs *paramnorm.Ruleset, key paramnorm.RowKey, row *paramnorm.Row, opts paramnorm.Options) (paramnorm.RulesResult, error) {
		res, err := paramnorm.NormalizeWithRules(req, rs, key, row, opts)
		if res.Rules != paramnorm.RulesNone {
			planned++
		}
		return res, err
	})
	big := append([]byte(`{"model":"some-model","verbosity":"low","messages":[{"role":"user","content":"`),
		append(bytes.Repeat([]byte("a"), paramPlanMaxBody), []byte(`"}]}`)...)...)
	bc, _, bctx, breg := rowCtrl(t, "some-model", "0x00000000000000000000000000000000000000Aa", false, "/v1/chat/completions", big)
	if out := bc.normalizeMustForward(t, bctx, big, ""); !bytes.Equal(out, big) {
		t.Fatalf("rewritten")
	}
	if s := appliedSeries(t, breg); len(s) != 0 || planned != 0 {
		t.Fatalf("a row the rules cannot name: series %q, planned %d times", s, planned)
	}
	// A model the rules do name, at another address, has no rules: not
	// planned either (the library checks the row, address included).
	other := []byte(`{"model":"glm-5.3",` + applyMsg + `,"reasoning_effort":"medium"}`)
	oc, _, octx, oreg := rowCtrl(t, "glm-5.3", "0x00000000000000000000000000000000000000Aa", false, "/v1/chat/completions", other)
	if out := oc.normalizeMustForward(t, octx, other, ""); !bytes.Equal(out, other) || planned != 0 {
		t.Fatalf("same model at another address: out %s, planned %d", out, planned)
	}
	if s := appliedSeries(t, oreg); len(s) != 0 {
		t.Fatalf("series %q", s)
	}

	body := []byte(`{"model":"some-model",` + applyMsg + `,"verbosity":"low","seed":1,"parallel_tool_calls":false,"reasoning_effort":"medium"}`)
	c, logs, ctx, reg := rowCtrl(t, "some-model", "0x00000000000000000000000000000000000000Aa", false, "/v1/chat/completions", body)
	if out := c.normalizeMustForward(t, ctx, body, ""); !bytes.Equal(out, body) {
		t.Fatalf("a row without rules was rewritten: %s", out)
	}
	if s, l := appliedSeries(t, reg), appliedLines(logs); len(s) != 0 || len(l) != 0 {
		t.Fatalf("series %q, lines %q", s, l)
	}
}

// What is left alone: surfaces without rules, a body that is not an object, a
// body over the limit (counted on a row the rules may name), and a request with a value the library cannot
// read (counted, nothing changed, not even the drop).
func TestApplyParamRules_WhatIsNotRewritten(t *testing.T) {
	loud := []byte(`{"model":"glm-5.3-flash","input":"hi","verbosity":"low","reasoning_effort":"medium"}`)
	for _, path := range []string{"/v1/embeddings", "/v1/responses", "/v1/models"} {
		c, logs, ctx, reg := planTestCtrl(t, false, path, loud)
		if out := c.normalizeForTest(ctx, loud, ""); !bytes.Equal(out, loud) {
			t.Errorf("%s: rewritten: %s", path, out)
		}
		if s, l := appliedSeries(t, reg), appliedLines(logs); len(s) != 0 || len(l) != 0 {
			t.Errorf("%s: series %q, lines %q", path, s, l)
		}
	}
	for _, body := range []string{`[{"verbosity":"low"}]`, `"verbosity"`, `{"verbosity":`, `null`, ``} {
		c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", []byte(body))
		if out := c.normalizeForTest(ctx, []byte(body), ""); string(out) != body {
			t.Errorf("%q: rewritten: %s", body, out)
		}
		if s, l := appliedSeries(t, reg), appliedLines(logs); len(s) != 0 || len(l) != 0 {
			t.Errorf("%q: series %q, lines %q", body, s, l)
		}
	}

	// One byte over the limit, sealed: forwarded as it came and counted.
	big := append([]byte(`{"model":"glm-5.3-flash","reasoning_effort":"xhigh","messages":[{"role":"user","content":"`), bytes.Repeat([]byte("a"), paramPlanMaxBody)...)
	big = append(big[:paramPlanMaxBody-3], []byte(`"}]}`)...)
	if len(big) != paramPlanMaxBody+1 {
		t.Fatalf("test body is %d bytes", len(big))
	}
	c, logs, ctx, reg := planTestCtrl(t, true, "/v1/chat/completions", big)
	if out := c.normalizeForTest(ctx, big, ""); !bytes.Equal(out, big) {
		t.Errorf("a body over the limit was rewritten")
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=too_large,endpoint=chat,model=glm-5.3-flash,param=,sealed=true} 1` {
		t.Errorf("too large: series %q", s)
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("too large: logged %q", l)
	}
	// Unsealed, it is counted the same way: no parameter name.
	c, logs, ctx, reg = planTestCtrl(t, false, "/v1/chat/completions", big)
	if out := c.normalizeForTest(ctx, big, ""); !bytes.Equal(out, big) {
		t.Errorf("a body over the limit was rewritten")
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=too_large,endpoint=chat,model=glm-5.3-flash,param=,sealed=false} 1` {
		t.Errorf("too large, unsealed: series %q", s)
	}
	// A body of exactly the limit is planned.
	fits := append([]byte(`{"model":"glm-5.3-flash","reasoning_effort":"xhigh","messages":[{"role":"user","content":"`), bytes.Repeat([]byte("a"), paramPlanMaxBody)...)
	fits = append(fits[:paramPlanMaxBody-4], []byte(`"}]}`)...)
	c, logs, ctx, _ = planTestCtrl(t, false, "/v1/chat/completions", fits)
	if out := c.normalizeForTest(ctx, fits, ""); len(fits) != paramPlanMaxBody || !bytes.Contains(out, []byte(`"reasoning_effort":"high"`)) {
		t.Errorf("a body of exactly the limit (%d bytes) was not rewritten", len(fits))
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("too large: logged %q", l)
	}

	odd := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"reasoning_effort":"MEDIUM","verbosity":"low"}`)
	c, logs, ctx, reg = planTestCtrl(t, false, "/v1/chat/completions", odd)
	if out := c.normalizeForTest(ctx, odd, ""); !bytes.Equal(out, odd) {
		t.Errorf("a request with an unreadable value was rewritten: %s", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=unreadable,endpoint=chat,model=glm-5.3-flash,param=,sealed=false} 1` {
		t.Errorf("unreadable: series %q", s)
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("unreadable: logged %q", l)
	}
}

// The rules are carried out with monitoring off too: the counts go nowhere,
// the request is still rewritten.
func TestApplyParamRules_WithoutMonitoring(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"reasoning_effort":"xhigh"}`)
	c, logs, ctx, _ := planTestCtrl(t, false, "/v1/chat/completions", body)
	c.SetMetrics(nil)
	got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
	if string(got["reasoning_effort"]) != `"high"` {
		t.Fatalf("reasoning_effort = %s with monitoring off, want \"high\"", got["reasoning_effort"])
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("logged %q", l)
	}
}

// A panic or an error while carrying the rules out must not reach the
// request: the library leaves the body as it came and reports it. This test
// stubs NormalizeWithRules, so it checks only the broker's side (counted every
// time, a panic said once and nothing of the value, an error's message going
// nowhere); the recovery itself, including that a panic keeps the rules' cap,
// is the library's (TestNormalizeWithRulesFailure,
// TestNormalizeWithRulesPanicOutsidePlan, TestNormalizeWithRulesApplyFails),
// to rerun on each library upgrade.
func TestApplyParamRules_FailuresDoNotReachTheRequest(t *testing.T) {
	paramRulesPanicOnce = sync.Once{}
	t.Cleanup(func() { paramRulesPanicOnce = sync.Once{} })
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"verbosity":"low","user":"zzsecret"}`)

	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: req.Body}, Rules: paramnorm.RulesFailed, RulesPanicked: true}, nil
	})
	c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	for i := 0; i < 2; i++ {
		if out := c.normalizeMustForward(t, ctx, body, ""); !bytes.Equal(out, body) {
			t.Fatalf("after a panic the body is not the one that came: %s", out)
		}
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `plan_errors_total{kind=apply_panic} 2` {
		t.Errorf("panic: series %q", s)
	}
	if l := appliedLines(logs); len(l) != 1 || l[0] != "ERROR param rules panicked; the request is forwarded without them; said once, counted in broker_param_plan_errors_total" {
		t.Errorf("panic: want one line and nothing of the value, got %q", l)
	}

	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: req.Body}, Rules: paramnorm.RulesFailed, RulesErr: errors.New("bad " + string(body))}, nil
	})
	c, logs2, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	if out := c.normalizeMustForward(t, ctx, body, ""); !bytes.Equal(out, body) {
		t.Fatalf("after an error the body is not the one that came: %s", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `plan_errors_total{kind=apply} 1` {
		t.Errorf("error: series %q", s)
	}
	if l := logs2.all(); len(l) != 0 {
		t.Errorf("an error logged %q", l)
	}
	for _, l := range logs.all() {
		if strings.Contains(l, "zzsecret") || strings.Contains(l, "verbosity") {
			t.Errorf("a failure line quotes the request: %q", l)
		}
	}
}

// A name Apply reports that is not in the library's table (a member of a
// thinking object the client made up) never reaches a label.
func TestRuleParamName(t *testing.T) {
	for in, want := range map[string]string{
		"verbosity":              "verbosity",
		"reasoning_effort":       "reasoning_effort",
		"thinking.budget_tokens": "thinking.budget_tokens",
		"thinking.zz made up":    "thinking.*",
		"verbosity.zz made up":   "verbosity.*",
		"zz_made_up":             "other",
		"zz.made.up":             "other",
		"":                       "other",
	} {
		if got := ruleParamName(in); got != want {
			t.Errorf("ruleParamName(%q) = %q, want %q", in, got, want)
		}
	}
}

// With no change reported, the body that goes on is the one that came, byte
// for byte, whatever body the library hands back alongside.
func TestApplyParamRules_NoChangeForwardsTheBodyAsItCame(t *testing.T) {
	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: req.Body}, Rules: paramnorm.RulesPlanned, RuleSkipped: []paramnorm.Decision{{Value: paramnorm.Value{Param: "reasoning_effort"}}}}, nil
	})
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `}`)
	c, _, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	if out := c.normalizeForTest(ctx, body, ""); !bytes.Equal(out, body) {
		t.Fatalf("out = %s, want the body as it came", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=skipped,endpoint=chat,model=glm-5.3-flash,param=reasoning_effort,sealed=false} 1` {
		t.Errorf("series %q", s)
	}
}

// A change Apply reports under a key the client chose reaches neither a label
// nor a log under that key, and repeats of one name are counted once.
func TestApplyParamRules_ClientChosenNamesAreNotRecorded(t *testing.T) {
	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: []byte(`{"ok":true}`)}, Rules: paramnorm.RulesPlanned, RuleChanges: []paramnorm.Change{
			{Param: "thinking.type", Action: paramnorm.ActionTranslated, From: "disabled", To: "enable_thinking:off"},
			{Param: "thinking.zzclient one", Action: paramnorm.ActionDropped, From: "present"},
			{Param: "thinking.zzclient two", Action: paramnorm.ActionDropped, From: "present"},
			{Param: "zzclient", Action: paramnorm.ActionDropped, From: "present"},
		}, RuleSkipped: []paramnorm.Decision{{Value: paramnorm.Value{Param: "zzclient skipped", Class: "zzclass"}}}}, nil
	})
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `}`)
	c, logs, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	if out := c.normalizeForTest(ctx, body, ""); string(out) != `{"ok":true}` {
		t.Fatalf("out = %s", out)
	}
	want := []string{
		`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3-flash,param=other,sealed=false} 1`,
		`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3-flash,param=thinking.*,sealed=false} 1`,
		`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=thinking.type,sealed=false} 1`,
		`rules_applied_total{action=skipped,endpoint=chat,model=glm-5.3-flash,param=other,sealed=false} 1`,
	}
	if s := appliedSeries(t, reg); strings.Join(s, "\n") != strings.Join(want, "\n") {
		t.Errorf("series = %q, want %q", s, want)
	}
	if l := logs.all(); len(l) != 0 {
		t.Errorf("logged %q", l)
	}
	for _, s := range appliedSeries(t, reg) {
		if strings.Contains(s, "zz") || strings.Contains(s, "enable_thinking") || strings.Contains(s, "disabled") {
			t.Errorf("client text or a value reached %q", s)
		}
	}
}

// On a wildcard entry the model is the client's own string. One that spells a
// built-in row's model is rewritten as that row; the label says "*", never
// the string.
func TestApplyParamRules_WildcardModelIsNotNamed(t *testing.T) {
	c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: nil})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	reg := prometheus.NewRegistry()
	c.SetMetrics(monitor.NewMetrics("apply-test", planTestAddress, reg))
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"verbosity":"low"}`)
	if out := c.normalizeForTest(planTestCtx(false, "/v1/chat/completions", body), body, "glm-5.3-flash"); bytes.Contains(out, []byte("verbosity")) {
		t.Fatalf("not rewritten: %s", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=drop,endpoint=chat,model=*,param=verbosity,sealed=false} 1` {
		t.Errorf("series %q", s)
	}
	if l := logs.all(); len(l) != 0 {
		t.Errorf("logged %q", l)
	}
}

// The rule's level translation runs before the broker's own reasoning
// translation (normalizeParams). What reaches the upstream, against what
// reached it before the rules were carried out:
//
//   - a row that declares its chat template's levels, request carrying only
//     reasoning_effort: the broker's translation maps the rule's level onto
//     the declared ones. The result is the same as before whenever the rule's
//     level and the client's map onto the same declared level; checked here
//     for every subset of the ladder against that statement. On low/high/max
//     (glm-5.3, glm-5.3-flash) it is the same for every level;
//   - the client set the native switch itself (chat_template_kwargs), or the
//     row declares no native switch: the broker's translation does not run,
//     and the top-level reasoning_effort, which went as sent, now goes as the
//     rule's level.
func TestApplyParamRules_ThenReasoningTranslation(t *testing.T) {
	forward := func(params, declared []string, extra, effort string, rules bool) string {
		t.Helper()
		body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + extra + `,"reasoning_effort":"` + effort + `"}`)
		c, _, ctx, _ := planTestCtrl(t, false, "/v1/chat/completions", body)
		c.Service.ModelInfo = &config.ModelInfo{SupportedParameters: params, ReasoningEffortLevels: declared}
		if !rules {
			c.contract = &providercontract.ProviderContract{ProviderAddress: "0x00000000000000000000000000000000000000Aa"}
		}
		got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
		return string(got["chat_template_kwargs"]) + "|" + string(got["reasoning_effort"])
	}
	native := []string{"chat_template_kwargs", "reasoning_effort", "max_tokens"}
	glm := []string{"low", "high", "max"}
	for effort, want := range map[string]string{
		"minimal": `{"enable_thinking":true,"reasoning_effort":"low"}|`,
		"medium":  `{"enable_thinking":true,"reasoning_effort":"low"}|`,
		"xhigh":   `{"enable_thinking":true,"reasoning_effort":"high"}|`,
	} {
		if got := forward(native, glm, "", effort, true); got != want {
			t.Errorf("%s on low/high/max = %s, want %s", effort, got, want)
		}
	}

	// resolve is the config's mapping of a level onto the declared ones (rows
	// the rules do not name): the deepest declared level not above it, else
	// the shallowest declared.
	ladder := paramnorm.ReasoningEffortLadder
	resolve := func(level string, declared []string) string {
		want, _ := paramnorm.ReasoningEffortRank(level)
		below, shallowest := -1, len(ladder)
		for _, d := range declared {
			r, _ := paramnorm.ReasoningEffortRank(d)
			if r <= want && r > below {
				below = r
			}
			if r < shallowest {
				shallowest = r
			}
		}
		switch {
		case below >= 0:
			return ladder[below]
		case shallowest < len(ladder):
			return ladder[shallowest]
		}
		return ""
	}
	ruleLevel := map[string]string{"minimal": "low", "medium": "low", "xhigh": "high"}
	differing := 0
	for mask := 0; mask < 1<<len(ladder); mask++ {
		var declared []string
		for i, l := range ladder {
			if mask&(1<<i) != 0 {
				declared = append(declared, l)
			}
		}
		for _, effort := range append([]string{"none"}, ladder...) {
			with, without := forward(native, declared, "", effort, true), forward(native, declared, "", effort, false)
			// Without rules: the config maps the client's level onto the
			// declared ones.
			if lv := resolve(effort, declared); effort != "none" && len(declared) > 0 &&
				without != `{"enable_thinking":true,"reasoning_effort":"`+lv+`"}|` {
				t.Errorf("declared %v, effort %s, without rules: %s, want level %s", declared, effort, without, lv)
			}
			// With rules (K26, A'): the rules' level, whatever is declared;
			// a config with no levels writes on/off only, and "none" is
			// the config's off either way.
			if effort == "none" || len(declared) == 0 {
				if with != without {
					t.Errorf("declared %v, effort %s: with rules %s, without %s", declared, effort, with, without)
				}
				continue
			}
			to := effort
			if r, ok := ruleLevel[effort]; ok {
				to = r
			}
			if want := `{"enable_thinking":true,"reasoning_effort":"` + to + `"}|`; with != want {
				t.Errorf("declared %v, effort %s, with rules: %s, want %s", declared, effort, with, want)
			}
			if with != without {
				differing++
			}
		}
	}
	if differing == 0 {
		t.Errorf("no declared set differs: the check above compares nothing")
	}

	// The client set the native switch itself: the broker's translation
	// leaves the request alone, and the rule's level is what goes.
	const explicit = `,"chat_template_kwargs":{"enable_thinking":true}`
	if with, without := forward(native, glm, explicit, "medium", true), forward(native, glm, explicit, "medium", false); with != `{"enable_thinking":true}|"low"` || without != `{"enable_thinking":true}|"medium"` {
		t.Errorf("explicit native switch: with rules %s, without %s", with, without)
	}
	// A row that declares no native switch: only the rule acts.
	if with, without := forward([]string{"reasoning_effort"}, nil, "", "xhigh", true), forward([]string{"reasoning_effort"}, nil, "", "xhigh", false); with != `|"high"` || without != `|"xhigh"` {
		t.Errorf("no native switch: with rules %s, without %s", with, without)
	}
}

// A translation the library does not carry out, with the real rules: the
// request sets the level twice (top level and in chat_template_kwargs). The
// level goes as sent and is counted skipped; sealed, without its name. A
// value the library cannot read on a sealed request is counted the same way
// as on an unsealed one.
func TestApplyParamRules_SkippedAndUnreadableSealed(t *testing.T) {
	const model, address = "glm-5.3", "0xD179F4526064846dE9a9E9D93683AF75CB72E503"
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"reasoning_effort":"medium","chat_template_kwargs":{"reasoning_effort":"medium"},"parallel_tool_calls":false}`)
	c, logs, ctx, reg := rowCtrl(t, model, address, true, "/v1/chat/completions", body)
	var got map[string]json.RawMessage
	if err := json.Unmarshal(c.normalizeForTest(ctx, body, ""), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["parallel_tool_calls"]; ok || string(got["reasoning_effort"]) != `"medium"` {
		t.Errorf("want the drop made and the level as sent: %v", got)
	}
	want := []string{
		`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3,param=,sealed=true} 1`,
		`rules_applied_total{action=skipped,endpoint=chat,model=glm-5.3,param=,sealed=true} 1`,
	}
	if s := appliedSeries(t, reg); strings.Join(s, "\n") != strings.Join(want, "\n") {
		t.Errorf("series = %q, want %q", s, want)
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("lines = %q", l)
	}

	odd := []byte(`{"model":"glm-5.3",` + applyMsg + `,"reasoning_effort":"MEDIUM","parallel_tool_calls":false}`)
	c, logs, ctx, reg = rowCtrl(t, model, address, true, "/v1/chat/completions", odd)
	if out := c.normalizeForTest(ctx, odd, ""); !bytes.Equal(out, odd) {
		t.Errorf("rewritten: %s", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=unreadable,endpoint=chat,model=glm-5.3,param=,sealed=true} 1` {
		t.Errorf("unreadable sealed: series %q", s)
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("unreadable sealed: logged %q", l)
	}
}

// /v1/messages on 0GM-1.0-35B-A3B: parallel tool calls turned off are dropped
// in the spelling the surface uses.
func TestApplyParamRules_MessagesSurface(t *testing.T) {
	const model, address = "0GM-1.0-35B-A3B", "0xf4FB8d2bD856e672b5f9848b0eD235A20079B250"
	body := []byte(`{"model":"` + model + `","max_tokens":10,` + applyMsg + `,"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`)
	c, logs, ctx, reg := rowCtrl(t, model, address, false, "/v1/messages", body)
	out := c.normalizeForTest(ctx, body, "")
	if bytes.Contains(out, []byte("disable_parallel_tool_use")) || !bytes.Contains(out, []byte(`"tool_choice":{"type":"auto"}`)) {
		t.Fatalf("messages body = %s", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=drop,endpoint=messages,model=`+model+`,param=parallel_tool_calls,sealed=false} 1` {
		t.Errorf("series %q", s)
	}
	if l := appliedLines(logs); len(l) != 0 {
		t.Errorf("lines %q", l)
	}
}

// On /messages the switch can sit inside tool_choice, which the gateway seals
// by default. A sealed request is rewritten like any other, counted without a
// name, and nothing is logged for it.
func TestApplyParamRules_MessagesSurfaceSealed(t *testing.T) {
	const model, address = "0GM-1.0-35B-A3B", "0xf4FB8d2bD856e672b5f9848b0eD235A20079B250"
	body := []byte(`{"model":"` + model + `","max_tokens":10,` + applyMsg + `,"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`)
	c, logs, ctx, reg := rowCtrl(t, model, address, true, "/v1/messages", body)
	if out := c.normalizeForTest(ctx, body, ""); bytes.Contains(out, []byte("disable_parallel_tool_use")) {
		t.Fatalf("messages body = %s", out)
	}
	if s := appliedSeries(t, reg); len(s) != 1 || s[0] != `rules_applied_total{action=drop,endpoint=messages,model=`+model+`,param=,sealed=true} 1` {
		t.Errorf("series %q", s)
	}
	if l := logs.all(); len(l) != 0 {
		t.Errorf("logged %q", l)
	}
}

// One increment per series. A sealed request's names are not recorded, so two
// drops in it move the nameless drop series once, not twice: the size of the
// step must not say how many parameters were behind it. Skipped translations
// are counted once per name as well.
func TestApplyParamRules_OneIncrementPerSeries(t *testing.T) {
	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: []byte(`{"ok":true}`)}, Rules: paramnorm.RulesPlanned, RuleChanges: []paramnorm.Change{
			{Param: "verbosity", Action: paramnorm.ActionDropped},
			{Param: "parallel_tool_calls", Action: paramnorm.ActionDropped},
			{Param: "reasoning_effort", Action: paramnorm.ActionTranslated},
		}, RuleSkipped: []paramnorm.Decision{
			{Value: paramnorm.Value{Param: "seed"}}, {Value: paramnorm.Value{Param: "seed"}}, {Value: paramnorm.Value{Param: "stop"}},
		}}, nil
	})
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `}`)
	for sealed, want := range map[bool][]string{
		true: {
			`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3-flash,param=,sealed=true} 1`,
			`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=,sealed=true} 1`,
			`rules_applied_total{action=skipped,endpoint=chat,model=glm-5.3-flash,param=,sealed=true} 1`,
		},
		false: {
			`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3-flash,param=parallel_tool_calls,sealed=false} 1`,
			`rules_applied_total{action=drop,endpoint=chat,model=glm-5.3-flash,param=verbosity,sealed=false} 1`,
			`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=reasoning_effort,sealed=false} 1`,
			`rules_applied_total{action=skipped,endpoint=chat,model=glm-5.3-flash,param=seed,sealed=false} 1`,
			`rules_applied_total{action=skipped,endpoint=chat,model=glm-5.3-flash,param=stop,sealed=false} 1`,
		},
	} {
		c, _, ctx, reg := planTestCtrl(t, sealed, "/v1/chat/completions", body)
		c.normalizeForTest(ctx, body, "")
		if s := appliedSeries(t, reg); strings.Join(s, "\n") != strings.Join(want, "\n") {
			t.Errorf("sealed=%t: series = %q, want %q", sealed, s, want)
		}
	}
}

// A row the rules cannot name (no provider address) and a wildcard entry
// asked for a model no built-in row has are forwarded untouched, and nothing
// is logged: on the wildcard entry the model is the client's own string.
func TestApplyParamRules_UnnamedRowsLogNothing(t *testing.T) {
	body := []byte(`{"model":"zzclient-model",` + applyMsg + `,"verbosity":"low"}`)
	c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: nil})
	c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	if out := c.normalizeMustForward(t, planTestCtx(false, "/v1/chat/completions", body), body, "zzclient-model"); !bytes.Equal(out, body) {
		t.Fatalf("rewritten: %s", out)
	}
	c.contract = &providercontract.ProviderContract{}
	flash := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"verbosity":"low"}`)
	if out := c.normalizeMustForward(t, planTestCtx(false, "/v1/chat/completions", flash), flash, "glm-5.3-flash"); !bytes.Equal(out, flash) {
		t.Fatalf("a row without an address was rewritten: %s", out)
	}
	if l := logs.all(); len(l) != 0 {
		t.Errorf("logged %q", l)
	}
}

// normalizeForTest runs normalizeParams on the request in ctx as the forward
// path does (identity, surface and sealed from ctx). On an error it returns
// the body as it came.
func (c *Ctrl) normalizeForTest(ctx *gin.Context, body []byte, model string) []byte {
	sealed, _ := ctx.Get(CtxKeyE2EESealed)
	out, err := c.normalizeParams(body, model, resolvedIdentity(ctx), apiFormatForPath(ctx.Request.URL.Path), sealed == true)
	if err != nil {
		return body
	}
	return out
}

// normalizeMustForward is normalizeForTest for a request that must not be
// refused: an error fails the test instead of reading as "the body as it came".
func (c *Ctrl) normalizeMustForward(t *testing.T, ctx *gin.Context, body []byte, model string) []byte {
	t.Helper()
	sealed, _ := ctx.Get(CtxKeyE2EESealed)
	out, err := c.normalizeParams(body, model, resolvedIdentity(ctx), apiFormatForPath(ctx.Request.URL.Path), sealed == true)
	if err != nil {
		t.Fatalf("the request was refused: %v", err)
	}
	return out
}

// hookRules replaces NormalizeWithRules for the test.
func hookRules(t *testing.T, f func(paramnorm.Request, *paramnorm.Ruleset, paramnorm.RowKey, *paramnorm.Row, paramnorm.Options) (paramnorm.RulesResult, error)) {
	t.Helper()
	orig := normalizeWithRulesFn
	t.Cleanup(func() { normalizeWithRulesFn = orig })
	normalizeWithRulesFn = f
}

// K26: on a row the built-in rules name, the output cap is the smaller of
// the rules' limit for the row on that surface and the model's
// maxCompletionTokens; the switch is still enforceMaxCompletionTokens. A row the rules do not name,
// and a named row on a surface the rules give no cap for, keep the config's.
func TestPrepareHTTPRequest_OutputCapFromRules(t *testing.T) {
	const sia = "0x15aDd680050Ecd0B25eb7d480e7BB1f48594Eabe"
	const ocr = "0x54aCA19a4CA09B1F9b5b710531FE5717E1C8bB4a"
	for _, tc := range []struct {
		name, model, address, path string
		enforce                    bool
		configCap                  int
		in, want                   string
	}{
		{"config cap below the rules': the config's", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", true, 4096, `100000`, `4096`},
		{"config cap below the rules', a value between the two", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", true, 4096, `5000`, `4096`},
		{"config cap below the rules', none sent: the config's is injected", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", true, 4096, ``, `4096`},
		{"rules cap below the config's", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", true, 65536, `100000`, `8192`},
		{"under the rules cap: as sent", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", true, 65536, `5000`, `5000`},
		{"switch off: no cap", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", false, 4096, `100000`, `100000`},
		{"row the rules do not name: the config's", "0GM-1.0-35B-A3B-SIA", "0x00000000000000000000000000000000000000Aa", "/v1/chat/completions", true, 4096, `100000`, `4096`},
		{"no rule row for the surface: the config's", "Unlimited-OCR", ocr, "/v1/messages", true, 4096, `100000`, `4096`},
		{"no cap sent: the rules' is injected", "0GM-1.0-35B-A3B-SIA", sia, "/v1/chat/completions", true, 65536, ``, `8192`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"` + tc.model + `",` + applyMsg + `,"max_tokens":` + tc.in + `}`)
			if tc.in == "" {
				body = []byte(`{"model":"` + tc.model + `",` + applyMsg + `}`)
			}
			c, _, ctx, _ := rowCtrl(t, tc.model, tc.address, false, tc.path, body)
			c.Service.EnforceMaxCompletionTokens = tc.enforce
			c.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: tc.configCap, SupportedParameters: []string{"max_tokens"}}
			got := forwardBody(t, c, ctx, tc.path, body)
			if string(got["max_tokens"]) != tc.want {
				t.Errorf("max_tokens = %s, want %s", got["max_tokens"], tc.want)
			}
		})
	}
}

// K26: what the rules change on the thinking controls, through the forward
// path with each row's config (glm: levels low / high / max under
// chat_template_kwargs; 0GM: an on/off switch there).
func TestPrepareHTTPRequest_ThinkingFromRules(t *testing.T) {
	const glm, ogm, sia = "0xD179F4526064846dE9a9E9D93683AF75CB72E503", "0xf4FB8d2bD856e672b5f9848b0eD235A20079B250", "0x15aDd680050Ecd0B25eb7d480e7BB1f48594Eabe"
	native := []string{"chat_template_kwargs", "reasoning_effort", "max_tokens"}
	for _, tc := range []struct {
		name, model, address string
		levels               []string
		extra                string
		wantKwargs           string
		gone                 []string
		series               string
	}{
		{"glm minimal is low", "glm-5.3", glm, []string{"low", "high", "max"}, `"reasoning_effort":"minimal"`,
			`{"enable_thinking":true,"reasoning_effort":"low"}`, []string{"reasoning_effort"},
			`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3,param=reasoning_effort,sealed=SEALED} 1`},
		{"0GM thinking disabled", "0GM-1.0-35B-A3B", ogm, nil, `"thinking":{"type":"disabled"}`,
			`{"enable_thinking":false}`, []string{"thinking"},
			`rules_applied_total{action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.type,sealed=SEALED} 1`},
		// Known gap, recorded as ignored in the rules: a self-hosted broker
		// drops top-level enable_thinking (not on its field allowlist)
		// before the rules run, so it never turns thinking off.
		{"0GM top-level enable_thinking is dropped before the rules", "0GM-1.0-35B-A3B", ogm, nil, `"enable_thinking":false`,
			``, []string{"enable_thinking"}, ``},
		{"SIA thinking disabled", "0GM-1.0-35B-A3B-SIA", sia, nil, `"thinking":{"type":"disabled"}`,
			`{"enable_thinking":false}`, []string{"thinking"},
			`rules_applied_total{action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B-SIA,param=thinking.type,sealed=SEALED} 1`},
		// minimal on an on/off row: thinking off (library v0.4.1: off is
		// nearer the lowest level than the default depth on is; no rule, the
		// config's translation writes it).
		{"0GM minimal is off", "0GM-1.0-35B-A3B", ogm, nil, `"reasoning_effort":"minimal"`,
			`{"enable_thinking":false}`, []string{"reasoning_effort"}, ``},
		// ... but on beside a switch that asks for thinking.
		{"0GM minimal beside thinking enabled thinks", "0GM-1.0-35B-A3B", ogm, nil, `"reasoning_effort":"minimal","thinking":{"type":"enabled"}`,
			`{"enable_thinking":true}`, []string{"reasoning_effort"}, ``},
		{"0GM minimal beside thinking adaptive thinks", "0GM-1.0-35B-A3B", ogm, nil, `"reasoning_effort":"minimal","thinking":{"type":"adaptive"}`,
			`{"enable_thinking":true}`, []string{"reasoning_effort"}, ``},
		// ... and beside a switch the library does not read as off (a
		// change from v0.6.5, accepted 2026-12-15).
		{"0GM minimal beside a string switch thinks", "0GM-1.0-35B-A3B", ogm, nil, `"reasoning_effort":"minimal","chat_template_kwargs":{"thinking":"false"}`,
			`{"enable_thinking":true,"thinking":"false"}`, []string{"reasoning_effort"}, ``},
		// Off wins (library v0.4.1): thinking turned off beside a level, on a
		// row that translates the off: the level is dropped, the off written.
		{"0GM thinking disabled beside a level", "0GM-1.0-35B-A3B", ogm, nil, `"thinking":{"type":"disabled"},"reasoning_effort":"high"`,
			`{"enable_thinking":false}`, []string{"thinking", "reasoning_effort"},
			"rules_applied_total{action=drop,endpoint=chat,model=0GM-1.0-35B-A3B,param=reasoning_effort,sealed=SEALED} 1\n" +
				"rules_applied_total{action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.type,sealed=SEALED} 1"},
		{"SIA thinking disabled beside a level", "0GM-1.0-35B-A3B-SIA", sia, nil, `"thinking":{"type":"disabled"},"reasoning_effort":"low"`,
			`{"enable_thinking":false}`, []string{"thinking", "reasoning_effort"},
			"rules_applied_total{action=drop,endpoint=chat,model=0GM-1.0-35B-A3B-SIA,param=reasoning_effort,sealed=SEALED} 1\n" +
				"rules_applied_total{action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B-SIA,param=thinking.type,sealed=SEALED} 1"},
		{"0GM thinking disabled beside reasoning.effort", "0GM-1.0-35B-A3B", ogm, nil, `"thinking":{"type":"disabled"},"reasoning":{"effort":"high"}`,
			`{"enable_thinking":false}`, []string{"thinking", "reasoning"},
			"rules_applied_total{action=drop,endpoint=chat,model=0GM-1.0-35B-A3B,param=reasoning.effort,sealed=SEALED} 1\n" +
				"rules_applied_total{action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.type,sealed=SEALED} 1"},
		// ... not beside a switch that asks for thinking: nothing wins.
		{"0GM thinking disabled beside a level and a switch on", "0GM-1.0-35B-A3B", ogm, nil, `"thinking":{"type":"disabled"},"reasoning_effort":"high","chat_template_kwargs":{"thinking":true}`,
			`{"enable_thinking":true,"thinking":true}`, []string{"reasoning_effort"},
			`rules_applied_total{action=skipped,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.type,sealed=SEALED} 1`},
		// ... and not on a row the rules do not name (a second 0GM address is
		// left out of them on purpose): as before.
		{"0GM at an unnamed address, thinking disabled beside a level", "0GM-1.0-35B-A3B", "0x00000000000000000000000000000000000000Aa", nil, `"thinking":{"type":"disabled"},"reasoning_effort":"high"`,
			`{"enable_thinking":true}`, []string{"reasoning_effort"}, ``},
		{"0GM thinking disabled beside a template level", "0GM-1.0-35B-A3B", ogm, nil, `"thinking":{"type":"disabled"},"chat_template_kwargs":{"reasoning_effort":"high"}`,
			`{"enable_thinking":false}`, []string{"thinking"},
			"rules_applied_total{action=drop,endpoint=chat,model=0GM-1.0-35B-A3B,param=chat_template_kwargs.reasoning_effort,sealed=SEALED} 1\n" +
				"rules_applied_total{action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.type,sealed=SEALED} 1"},
	} {
		for _, sealed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s sealed=%t", tc.name, sealed), func(t *testing.T) {
				body := []byte(`{"model":"` + tc.model + `",` + applyMsg + `,` + tc.extra + `}`)
				c, logs, ctx, reg := rowCtrl(t, tc.model, tc.address, sealed, "/v1/chat/completions", body)
				c.Service.ModelInfo = &config.ModelInfo{SupportedParameters: native, ReasoningEffortLevels: tc.levels}
				got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
				if string(got["chat_template_kwargs"]) != tc.wantKwargs {
					t.Errorf("chat_template_kwargs = %s, want %s", got["chat_template_kwargs"], tc.wantKwargs)
				}
				for _, k := range tc.gone {
					if v, ok := got[k]; ok {
						t.Errorf("%s still forwarded: %s", k, v)
					}
				}
				want := strings.ReplaceAll(tc.series, "SEALED", fmt.Sprint(sealed))
				if sealed {
					want = regexp.MustCompile(`param=[^,]*,`).ReplaceAllString(want, "param=,")
				}
				if s := appliedSeries(t, reg); strings.Join(s, "\n") != want {
					t.Errorf("series = %q, want %q", s, want)
				}
				if l := appliedLines(logs); len(l) != 0 {
					t.Errorf("logged %q", l)
				}
			})
		}
	}
}

// A request Normalize refuses is not forwarded: what the rules changed in it
// is not counted (a failure in the rules part still is).
func TestNormalizeParams_RefusedRequestCountsNoChanges(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,"verbosity":"low"}`)
	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{
				Result:      paramnorm.Result{Body: req.Body},
				Rules:       paramnorm.RulesPlanned,
				RuleChanges: []paramnorm.Change{{Step: paramnorm.StepRules, Param: "verbosity", Action: paramnorm.ActionDropped}},
			},
			&paramnorm.StepError{Step: paramnorm.StepCapOutput, Err: errors.New("refused")}
	})
	c, _, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
	if _, err := c.normalizeParams(body, "", resolvedIdentity(ctx), apiFormatForPath(ctx.Request.URL.Path), false); err == nil {
		t.Fatal("want the step's error")
	}
	if s := appliedSeries(t, reg); len(s) != 0 {
		t.Errorf("a refused request counted %q", s)
	}
	// A failure in the rules part is still counted on a refused request.
	for _, c := range []struct {
		res  paramnorm.RulesResult
		want string
	}{
		{paramnorm.RulesResult{Rules: paramnorm.RulesFailed, RulesPanicked: true}, `plan_errors_total{kind=apply_panic} 1`},
		{paramnorm.RulesResult{Rules: paramnorm.RulesTooLarge}, `rules_applied_total{action=too_large,endpoint=chat,model=glm-5.3-flash,param=,sealed=false} 1`},
	} {
		c := c
		hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
			r := c.res
			r.Result = paramnorm.Result{Body: req.Body}
			return r, &paramnorm.StepError{Step: paramnorm.StepCapOutput, Err: errors.New("refused")}
		})
		ctrl, _, ctx, reg := planTestCtrl(t, false, "/v1/chat/completions", body)
		if _, err := ctrl.normalizeParams(body, "", resolvedIdentity(ctx), apiFormatForPath(ctx.Request.URL.Path), false); err == nil {
			t.Fatal("want the step's error")
		}
		if s := appliedSeries(t, reg); len(s) != 1 || s[0] != c.want {
			t.Errorf("refused, rules %q: series %q, want %q", c.res.Rules, s, c.want)
		}
	}
}

// The config steps' lines (written by logParamChanges) still come out of
// normalizeParams, from the library's result.
func TestNormalizeParams_LogsTheConfigSteps(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `}`)
	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: req.Body, Applied: []paramnorm.Change{
			{Step: paramnorm.StepCapOutput, Action: paramnorm.ActionNotInjected, From: "900", To: "32768"},
		}}}, nil
	})
	c, logs, ctx, _ := planTestCtrl(t, false, "/v1/chat/completions", body)
	c.normalizeForTest(ctx, body, "")
	found := false
	for _, l := range logs.all() {
		if strings.Contains(l, "capMaxOutputTokens: no room for the 32768-token cap") {
			found = true
		}
	}
	if !found {
		t.Errorf("no cap line in %q", logs.all())
	}
}

// K26 keeps rows the rules do not name on their config (third parties,
// models not yet public). The built-in rules hold row rules only: a family
// rule would reach every broker. A model no built-in row names is untouched
// by them, whatever it carries.
func TestBuiltinRules_LeaveUnnamedRows(t *testing.T) {
	rs, err := paramnorm.BuiltinRuleset()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"x",` + applyMsg + `,"verbosity":"low","parallel_tool_calls":false,"seed":1,"reasoning_effort":"minimal","thinking":{"type":"disabled"},"max_tokens":100000}`)
	for _, model := range []string{"some-unreleased-model", "gpt-4o", "claude-sonnet-4"} {
		res, err := paramnorm.NormalizeWithRules(paramnorm.Request{Body: body, Format: paramnorm.APIFormatOpenAI}, rs,
			paramnorm.RowKey{Model: model, Address: "0x1111111111111111111111111111111111111111"}, nil, paramnorm.Options{Rules: paramnorm.On})
		if err != nil || res.Rules != paramnorm.RulesNone || !bytes.Equal(res.Body, body) {
			t.Errorf("%s: rules %q, body %s, %v", model, res.Rules, res.Body, err)
		}
	}
}

// A row whose configured cap differs from the rules' is said once per model
// and surface; an equal one is not said.
func TestPrepareHTTPRequest_CapMismatchLoggedOnce(t *testing.T) {
	const sia = "0x15aDd680050Ecd0B25eb7d480e7BB1f48594Eabe"
	capMismatchSeen = sync.Map{}
	t.Cleanup(func() { capMismatchSeen = sync.Map{} })
	count := func(configCap, enforced int) int {
		body := []byte(`{"model":"0GM-1.0-35B-A3B-SIA",` + applyMsg + `,"max_tokens":100000}`)
		n := 0
		for i := 0; i < 2; i++ {
			c, logs, ctx, _ := rowCtrl(t, "0GM-1.0-35B-A3B-SIA", sia, false, "/v1/chat/completions", body)
			c.Service.EnforceMaxCompletionTokens = true
			c.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: configCap, SupportedParameters: []string{"max_tokens"}}
			forwardBody(t, c, ctx, "/v1/chat/completions", body)
			for _, l := range logs.all() {
				if strings.Contains(l, fmt.Sprintf("maxCompletionTokens %d (advertised) differs from the built-in rules' cap 8192; enforcing the lower, %d", configCap, enforced)) {
					n++
				}
			}
		}
		return n
	}
	if n := count(8192, 8192); n != 0 {
		t.Errorf("equal caps: %d lines", n)
	}
	if n := count(65536, 8192); n != 1 {
		t.Errorf("config above the rules: %d lines, want 1", n)
	}
	capMismatchSeen = sync.Map{}
	if n := count(4096, 4096); n != 1 {
		t.Errorf("config below the rules: %d lines, want 1", n)
	}
	// Nothing is capped with the switch off, so nothing is said.
	capMismatchSeen = sync.Map{}
	body0 := []byte(`{"model":"0GM-1.0-35B-A3B-SIA",` + applyMsg + `,"max_tokens":100000}`)
	c0, logs0, ctx0, _ := rowCtrl(t, "0GM-1.0-35B-A3B-SIA", sia, false, "/v1/chat/completions", body0)
	c0.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: 4096, SupportedParameters: []string{"max_tokens"}}
	forwardBody(t, c0, ctx0, "/v1/chat/completions", body0)
	for _, l := range logs0.all() {
		if strings.Contains(l, "differs from the built-in rules' cap") {
			t.Errorf("switch off: logged %q", l)
		}
	}
	// Per surface: glm-5.3 on /v1/messages is its own pair, checked against
	// the rules' messages cap.
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"max_tokens":100000}`)
	n := 0
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/messages"} {
		c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, path, body)
		c.Service.EnforceMaxCompletionTokens = true
		c.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: 4096, SupportedParameters: []string{"max_tokens"}, SupportedFormats: []string{config.APIFormatOpenAI, config.APIFormatAnthropic}}
		forwardBody(t, c, ctx, path, body)
		for _, l := range logs.all() {
			if strings.Contains(l, "differs from the built-in rules' cap 32768") {
				n++
			}
		}
	}
	if n != 2 {
		t.Errorf("glm chat + messages: %d lines, want 2 (one per surface)", n)
	}
}

// A request the rules part failed on, with the config's cap used, does not
// look the rules' limit up again (that may be what panicked), and does not
// use up the one line: the next request says it.
func TestNormalizeParams_CapMismatchNotReadAfterFailure(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	capMismatchSeen = sync.Map{}
	t.Cleanup(func() { capMismatchSeen = sync.Map{} })
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"max_tokens":100000}`)
	lines := func() int {
		c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", body)
		c.Service.EnforceMaxCompletionTokens = true
		c.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: 4096, SupportedParameters: []string{"max_tokens"}}
		c.normalizeForTest(ctx, body, "")
		n := 0
		for _, l := range logs.all() {
			if strings.Contains(l, "differs from the built-in rules' cap") {
				n++
			}
		}
		return n
	}
	orig := normalizeWithRulesFn
	hookRules(t, func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: req.Body}, Rules: paramnorm.RulesFailed, RulesPanicked: true}, nil
	})
	if n := lines(); n != 0 {
		t.Errorf("failed request: %d lines, want 0", n)
	}
	normalizeWithRulesFn = orig
	if n := lines(); n != 1 {
		t.Errorf("next request: %d lines, want 1", n)
	}
	// Failed after the rules' limit was read and used: said at once.
	capMismatchSeen = sync.Map{}
	normalizeWithRulesFn = func(req paramnorm.Request, _ *paramnorm.Ruleset, _ paramnorm.RowKey, _ *paramnorm.Row, _ paramnorm.Options) (paramnorm.RulesResult, error) {
		return paramnorm.RulesResult{Result: paramnorm.Result{Body: req.Body}, Rules: paramnorm.RulesFailed, CapFromRules: true}, nil
	}
	if n := lines(); n != 1 {
		t.Errorf("failed with the rules' cap used: %d lines, want 1", n)
	}
}

// A model with no modelInfo declares no max_tokens spelling: the rules' cap
// is not injected under a guessed one (config load cannot check it).
func TestPrepareHTTPRequest_NoModelInfoNoRulesCap(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `}`)
	c, _, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", body)
	c.Service.EnforceMaxCompletionTokens = true
	got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
	if _, ok := got["max_tokens"]; ok {
		t.Errorf("max_tokens injected: %s", got["max_tokens"])
	}
	if _, ok := got["max_completion_tokens"]; ok {
		t.Errorf("max_completion_tokens injected: %s", got["max_completion_tokens"])
	}
}

// Once per model and surface, whether the built-in rules name the row: yes on
// the 0G row's address, no elsewhere; said once, not per request.
func TestNormalizeParams_RulesMatchSaidOnce(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	rulesMatchSeen = sync.Map{}
	t.Cleanup(func() { rulesMatchSeen = sync.Map{} })
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `}`)
	lines := func(addr string) []string {
		var out []string
		for i := 0; i < 2; i++ {
			c, logs, ctx, _ := rowCtrl(t, "glm-5.3", addr, false, "/v1/chat/completions", body)
			c.normalizeForTest(ctx, body, "")
			for _, l := range logs.raw() {
				if strings.Contains(l, rulesMatchLine) {
					out = append(out, l)
				}
			}
		}
		return out
	}
	if l := lines(glm); len(l) != 1 || !strings.HasSuffix(l[0], "named by the built-in rules: true") {
		t.Errorf("0G row: %q", l)
	}
	// Said again for the other surface, once.
	var msgs []string
	for i := 0; i < 2; i++ {
		mb := []byte(`{"model":"glm-5.3","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
		c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/messages", mb)
		c.Service.ModelInfo = &config.ModelInfo{SupportedParameters: []string{"max_tokens"}, SupportedFormats: []string{config.APIFormatOpenAI, config.APIFormatAnthropic}}
		forwardBody(t, c, ctx, "/v1/messages", mb)
		for _, l := range logs.raw() {
			if strings.Contains(l, rulesMatchLine) {
				msgs = append(msgs, l)
			}
		}
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0], "(messages)") || !strings.HasSuffix(msgs[0], ": true") {
		t.Errorf("messages after chat: %q", msgs)
	}
	rulesMatchSeen = sync.Map{}
	if l := lines("0x1111111111111111111111111111111111111111"); len(l) != 1 || !strings.HasSuffix(l[0], "named by the built-in rules: false") {
		t.Errorf("another address: %q", l)
	}
}

// A thinking object turned off on 0GM is replaced whole: its other members
// are reported dropped beside the rewrite (the sealed table lists it).
func TestPrepareHTTPRequest_ThinkingOffDropsOtherMembers(t *testing.T) {
	const ogm = "0xf4fb8d2bd856e672b5f9848b0ed235a20079b250"
	for _, sealed := range []bool{false, true} {
		body := []byte(`{"model":"0GM-1.0-35B-A3B",` + applyMsg + `,"thinking":{"type":"disabled","budget_tokens":100}}`)
		c, _, ctx, reg := rowCtrl(t, "0GM-1.0-35B-A3B", ogm, sealed, "/v1/chat/completions", body)
		c.Service.ModelInfo = &config.ModelInfo{SupportedParameters: []string{"reasoning_effort", "chat_template_kwargs", "max_tokens"}}
		got := forwardBody(t, c, ctx, "/v1/chat/completions", body)
		if _, ok := got["thinking"]; ok || string(got["chat_template_kwargs"]) != `{"enable_thinking":false}` {
			t.Fatalf("sealed=%v: thinking %s, ctk %s", sealed, got["thinking"], got["chat_template_kwargs"])
		}
		s := strings.Join(appliedSeries(t, reg), "\n")
		drop, rewrite := `action=drop,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.budget_tokens,sealed=false} 1`, `action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B,param=thinking.type,sealed=false} 1`
		if sealed {
			drop, rewrite = `action=drop,endpoint=chat,model=0GM-1.0-35B-A3B,param=,sealed=true} 1`, `action=rewrite,endpoint=chat,model=0GM-1.0-35B-A3B,param=,sealed=true} 1`
		}
		if !strings.Contains(s, drop) || !strings.Contains(s, rewrite) {
			t.Errorf("sealed=%v: series\n%s", sealed, s)
		}
	}
}

// The rules' cap under either declared spelling, and on /v1/messages.
func TestPrepareHTTPRequest_RulesCapSpellingsAndMessages(t *testing.T) {
	const ogm = "0xf4fb8d2bd856e672b5f9848b0ed235a20079b250"
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	// 0GM declares max_completion_tokens only (its /v1/providers source).
	for _, tc := range []struct {
		configCap int
		want      string
	}{{65536, "32768"}, {4096, "4096"}} {
		body := []byte(`{"model":"0GM-1.0-35B-A3B",` + applyMsg + `,"max_completion_tokens":100000}`)
		c, _, ctx, _ := rowCtrl(t, "0GM-1.0-35B-A3B", ogm, false, "/v1/chat/completions", body)
		c.Service.EnforceMaxCompletionTokens = true
		c.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: tc.configCap, SupportedParameters: []string{"max_completion_tokens"}}
		if got := forwardBody(t, c, ctx, "/v1/chat/completions", body); string(got["max_completion_tokens"]) != tc.want {
			t.Errorf("max_completion_tokens only, config %d: %s, want %s", tc.configCap, got["max_completion_tokens"], tc.want)
		}
	}
	// glm-5.3 on /v1/messages: the rules' messages cap, on and off.
	for _, tc := range []struct {
		enforce   bool
		configCap int
		want      string
	}{{true, 65536, "32768"}, {true, 4096, "4096"}, {false, 4096, "100000"}} {
		body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"max_tokens":100000}`)
		c, _, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/messages", body)
		c.Service.EnforceMaxCompletionTokens = tc.enforce
		c.Service.ModelInfo = &config.ModelInfo{MaxCompletionTokens: tc.configCap, SupportedParameters: []string{"max_tokens"}, SupportedFormats: []string{config.APIFormatOpenAI, config.APIFormatAnthropic}}
		if got := forwardBody(t, c, ctx, "/v1/messages", body); string(got["max_tokens"]) != tc.want {
			t.Errorf("glm messages, enforce %v config %d: %s, want %s", tc.enforce, tc.configCap, got["max_tokens"], tc.want)
		}
	}
}

// A failure in the rules part says nothing about whether they name the row:
// nothing is logged and nothing is remembered, so the next request that gets
// through says it, once.
func TestNormalizeParams_RulesMatchNotSaidOnFailure(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	rulesMatchSeen = sync.Map{}
	t.Cleanup(func() { rulesMatchSeen = sync.Map{} })
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `}`)
	matchLines := func(logs *captureLogger) (out []string) {
		for _, l := range logs.raw() {
			if strings.Contains(l, rulesMatchLine) {
				out = append(out, l)
			}
		}
		return out
	}
	real := normalizeWithRulesFn
	hookRules(t, func(req paramnorm.Request, rs *paramnorm.Ruleset, key paramnorm.RowKey, row *paramnorm.Row, opts paramnorm.Options) (paramnorm.RulesResult, error) {
		res, err := real(req, rs, key, row, opts)
		res.Rules, res.RuleChanges, res.RuleSkipped = paramnorm.RulesFailed, nil, nil
		return res, err
	})
	for i := 0; i < 2; i++ {
		c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", body)
		c.normalizeForTest(ctx, body, "")
		if l := matchLines(logs); len(l) != 0 {
			t.Fatalf("failed rules part: logged %q", l)
		}
	}
	normalizeWithRulesFn = real
	c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", body)
	c.normalizeForTest(ctx, body, "")
	if l := matchLines(logs); len(l) != 1 || !strings.HasSuffix(l[0], "named by the built-in rules: true") {
		t.Errorf("first request after the failures: %q", l)
	}
}

// On a wildcard deployment every model admitted through the wildcard entry
// shares the label "*": one line says so, about the first, and never names
// the client's string.
func TestNormalizeParams_RulesMatchWildcardSaidOnce(t *testing.T) {
	rulesMatchSeen = sync.Map{}
	t.Cleanup(func() { rulesMatchSeen = sync.Map{} })
	var lines []string
	for _, m := range []string{"glm-5.3-flash", "client-chosen-name"} {
		c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: nil})
		c.contract = &providercontract.ProviderContract{ProviderAddress: planTestAddress}
		logs := &captureLogger{Logger: testLogger()}
		c.logger = logs
		body := []byte(`{"model":"` + m + `",` + applyMsg + `}`)
		c.normalizeForTest(planTestCtx(false, "/v1/chat/completions", body), body, m)
		for _, l := range logs.raw() {
			if strings.Contains(l, "param rules: model") {
				lines = append(lines, l)
			}
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "admitted through the wildcard entry") || !strings.HasSuffix(lines[0], "not reported") || strings.Contains(lines[0], "glm-5.3-flash") || strings.Contains(lines[0], "client-chosen-name") {
		t.Errorf("wildcard lines %q", lines)
	}
}

// At startup a self-hosted broker says which of its models the built-in rules
// almost name: the model at another address, or in another letter case. A
// model the rules name exactly at this address, one they do not know, the
// wildcard entry and a forwarding broker say nothing.
func TestRulesNameMismatches(t *testing.T) {
	const glm = "0xD179F4526064846dE9a9E9D93683AF75CB72E503"
	const other = "0x1111111111111111111111111111111111111111"
	ctrl := func(addr string, svc config.Service) *Ctrl {
		if len(svc.ModelPricing) > 0 {
			if err := svc.BuildModelPricingMap(); err != nil {
				t.Fatalf("BuildModelPricingMap: %v", err)
			}
		}
		c := &Ctrl{Service: svc, logger: testLogger()}
		if addr != "" {
			c.contract = &providercontract.ProviderContract{ProviderAddress: addr}
		}
		return c
	}
	for _, tc := range []struct {
		name string
		c    *Ctrl
		want []string
	}{
		{"named exactly at this address", ctrl(glm, config.Service{Type: "chatbot", ModelType: "glm-5.3"}), nil},
		{"at another address", ctrl(other, config.Service{Type: "chatbot", ModelType: "glm-5.3"}), []string{`model "glm-5.3" is in the built-in rules at address 0xd179…e503, not this broker's 0x1111…1111`}},
		{"another letter case", ctrl(glm, config.Service{Type: "chatbot", ModelType: "GLM-5.3"}), []string{`model "GLM-5.3" is "glm-5.3" in the built-in rules`}},
		{"a model the rules do not know", ctrl(glm, config.Service{Type: "chatbot", ModelType: "some-model"}), nil},
		// glm-5.3-flash has two rows from library v0.5.0: either address is
		// named, and a third is told about both.
		{"glm-5.3-flash at its second row", ctrl("0xd14B937aD1C5d944124717BDc8d1c6e8D675150E", config.Service{Type: "chatbot", ModelType: "glm-5.3-flash"}), nil},
		{"glm-5.3-flash at its first row", ctrl(planTestAddress, config.Service{Type: "chatbot", ModelType: "glm-5.3-flash"}), nil},
		{"glm-5.3-flash elsewhere", ctrl(other, config.Service{Type: "chatbot", ModelType: "glm-5.3-flash"}), []string{
			`model "glm-5.3-flash" is in the built-in rules at address 0x2161…348c, not this broker's 0x1111…1111`,
			`model "glm-5.3-flash" is in the built-in rules at address 0xd14b…150e, not this broker's 0x1111…1111`}},
		{"no contract: the address is not compared", ctrl("", config.Service{Type: "chatbot", ModelType: "glm-5.3"}), nil},
		{"pricing entries and the wildcard", ctrl(other, config.Service{Type: "chatbot", ModelType: "some-model", ModelPricing: []config.ModelPricingEntry{{Model: "0GM-1.0-35B-A3B"}, {Model: config.ModelWildcard}}}),
			[]string{`model "0GM-1.0-35B-A3B" is in the built-in rules at address`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.c.rulesNameMismatches(builtinRuleRows())
			if len(got) != len(tc.want) {
				t.Fatalf("got %q, want %d lines like %q", got, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) || !strings.HasSuffix(got[i], "if this is a 0G row, the built-in rules do not name it") {
					t.Errorf("line %d: %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
	// A forwarding broker's rows are named by identity: nothing compared.
	fwd := ctrl(other, config.Service{Type: "chatbot", ModelType: "glm-5.3", ProviderType: constant.ProviderTypeCentralized})
	if !fwd.Service.IsForwarder() {
		t.Fatal("test config is not a forwarder")
	}
	if got := fwd.rulesNameMismatches(builtinRuleRows()); got != nil {
		t.Errorf("forwarder: %q", got)
	}
}

// New says the mismatches at startup.
func TestNew_WarnsRulesNameMismatches(t *testing.T) {
	logs := &captureLogger{Logger: testLogger()}
	cfg := &config.Config{}
	cfg.Service = config.Service{Type: "chatbot", ModelType: "GLM-5.3"}
	New(nil, nil, cfg, nil, nil, nil, logs)
	var warned []string
	for _, l := range logs.raw() {
		if strings.HasPrefix(l, "WARN ") && strings.Contains(l, "in the built-in rules") {
			warned = append(warned, l)
		}
	}
	if len(warned) != 1 || !strings.Contains(warned[0], `"GLM-5.3" is "glm-5.3"`) {
		t.Errorf("startup warnings %q", warned)
	}
}

// A surface with no parameter rules (here an image request on a chatbot row)
// says nothing about whether the rules name the row.
func TestNormalizeParams_RulesMatchNotSaidOffChatSurfaces(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	rulesMatchSeen = sync.Map{}
	t.Cleanup(func() { rulesMatchSeen = sync.Map{} })
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `}`)
	c, logs, _, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", body)
	c.noteRulesMatch(paramnorm.RulesResult{Rules: paramnorm.RulesNone}, c.paramRowKey("glm-5.3", ""), "not-a-chat-surface")
	for _, l := range logs.raw() {
		if strings.Contains(l, rulesMatchLine) {
			t.Errorf("logged %q", l)
		}
	}
}

// With rows written by hand: an address in checksum case matches this
// broker's, and a row named by identity (a forwarder's) is never compared.
func TestRulesNameMismatches_HandWrittenRows(t *testing.T) {
	const addr = "0xD179F4526064846dE9a9E9D93683AF75CB72E503"
	c := &Ctrl{Service: config.Service{Type: "chatbot", ModelType: "glm-5.3"}, logger: testLogger(),
		contract: &providercontract.ProviderContract{ProviderAddress: "0xd179f4526064846de9a9e9d93683af75cb72e503"}}
	if got := c.rulesNameMismatches([]builtinRuleRow{{Model: "glm-5.3", Address: addr}}); got != nil {
		t.Errorf("checksum-case address: %q", got)
	}
	if got := c.rulesNameMismatches([]builtinRuleRow{{Model: "glm-5.3", Address: "0x1111111111111111111111111111111111111111", Identity: "someone"}}); got != nil {
		t.Errorf("identity row: %q", got)
	}
	// The model also at another address: this broker's row is still named.
	if got := c.rulesNameMismatches([]builtinRuleRow{{Model: "glm-5.3", Address: "0x1111111111111111111111111111111111111111"}, {Model: "glm-5.3", Address: addr}}); got != nil {
		t.Errorf("model at two addresses, one this broker's: %q", got)
	}
	// An identity row at this address does not name this broker's own row:
	// the same model at another address is still said.
	if got := c.rulesNameMismatches([]builtinRuleRow{{Model: "glm-5.3", Address: addr, Identity: "someone"}, {Model: "glm-5.3", Address: "0x1111111111111111111111111111111111111111"}}); len(got) != 1 {
		t.Errorf("identity row here, plain row elsewhere: %q", got)
	}
}

// On a wildcard deployment the cap line is not written: its row is the one
// the client's model string named, and the cap would say which.
func TestNoteCapMismatch_NotOnWildcard(t *testing.T) {
	capMismatchSeen = sync.Map{}
	t.Cleanup(func() { capMismatchSeen = sync.Map{} })
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	c := newTestCtrlForReasoningMultiModel(t, nil, map[string][]string{config.ModelWildcard: {"max_tokens"}})
	c.contract = &providercontract.ProviderContract{ProviderAddress: glm}
	c.Service.EnforceMaxCompletionTokens = true
	logs := &captureLogger{Logger: testLogger()}
	c.logger = logs
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"max_tokens":100000}`)
	out := c.normalizeMustForward(t, planTestCtx(false, "/v1/chat/completions", body), body, "glm-5.3")
	if !bytes.Contains(out, []byte(`"max_tokens":32768`)) {
		t.Fatalf("the rules' cap was not applied, so the line is not reached: %s", out)
	}
	for _, l := range logs.raw() {
		if strings.Contains(l, "differs from the built-in rules' cap") {
			t.Errorf("logged %q", l)
		}
	}
}

// A first request the rules could not read whole (here one over the size they
// plan) still shows that they name the row: the line says true.
func TestNormalizeParams_RulesMatchFromTooLarge(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	rulesMatchSeen = sync.Map{}
	t.Cleanup(func() { rulesMatchSeen = sync.Map{} })
	big := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"` + strings.Repeat("a", paramnorm.MaxRulesBody) + `"}]}`)
	c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", big)
	c.normalizeMustForward(t, ctx, big, "")
	var lines []string
	for _, l := range logs.raw() {
		if strings.Contains(l, rulesMatchLine) {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || !strings.HasSuffix(lines[0], "named by the built-in rules: true") {
		t.Errorf("too large first: %q", lines)
	}
}

// Built-in rules that do not parse: said once, the row is handled from its
// config, and no rules-match line is written (whether they name it is not
// known).
func TestBuiltinRulesDoNotParse(t *testing.T) {
	const glm = "0xd179f4526064846de9a9e9d93683af75cb72e503"
	rulesMatchSeen = sync.Map{}
	orig := builtinParamRules
	t.Cleanup(func() { builtinParamRules = orig; rulesMatchSeen = sync.Map{}; paramRulesApplyErrorOnce = sync.Once{} })
	builtinParamRules = func() (*paramnorm.Ruleset, error) { return nil, errors.New("broken rules") }
	paramRulesApplyErrorOnce = sync.Once{}
	body := []byte(`{"model":"glm-5.3",` + applyMsg + `,"reasoning_effort":"medium"}`)
	var all []string
	for i := 0; i < 2; i++ {
		c, logs, ctx, _ := rowCtrl(t, "glm-5.3", glm, false, "/v1/chat/completions", body)
		c.normalizeMustForward(t, ctx, body, "")
		all = append(all, logs.raw()...)
	}
	var said, matched int
	for _, l := range all {
		if strings.Contains(l, "built-in rules do not parse") {
			said++
		}
		if strings.Contains(l, rulesMatchLine) {
			matched++
		}
	}
	if said != 1 || matched != 0 {
		t.Errorf("parse error said %d times, rules-match lines %d: %q", said, matched, all)
	}
}

func TestShortAddress(t *testing.T) {
	for in, want := range map[string]string{
		"0xd179f4526064846de9a9e9d93683af75cb72e503": "0xd179…e503",
		"0x1234567890":  "0x1234567890",
		"0x1234567890a": "0x1234…890a",
		"0x123":         "0x123",
		"":              "",
	} {
		if got := shortAddress(in); got != want {
			t.Errorf("shortAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

// The second glm-5.3-flash broker, 0xd14B…150E, is in the built-in rules from
// library v0.5.0. Each case goes through the forward path at that address and
// at one the rules do not name, which is how the row was handled before (the
// config's steps alone, nothing counted as a rule change).
func TestPrepareHTTPRequest_SecondFlashRow(t *testing.T) {
	const flash2 = "0xd14B937aD1C5d944124717BDc8d1c6e8D675150E"
	const unnamed = "0x00000000000000000000000000000000000000Aa"
	glmLevels := []string{"low", "high", "max"}
	for _, tc := range []struct {
		name, path      string
		levels          []string
		configCap       int // with enforceMaxCompletionTokens; 0: switch off
		extra, field    string
		named, unnamed  string // the field as forwarded at each address
		applied         string // broker_param_rules_applied_total at the named address
		plan, planNamed string // a dry-run series at the unnamed address, and at the named one
	}{
		{"a level the rules translate goes as the rules' level, not the config's", "/v1/chat/completions",
			[]string{"low", "medium", "high", "max"}, 0, `"reasoning_effort":"medium"`, "chat_template_kwargs",
			`{"enable_thinking":true,"reasoning_effort":"low"}`, `{"enable_thinking":true,"reasoning_effort":"medium"}`,
			`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=reasoning_effort,sealed=false} 1`,
			`_total{class=medium,endpoint=chat,model=glm-5.3-flash,outcome=avoid:no_rule,param=reasoning_effort,sealed=false} 1`,
			`_total{class=medium,endpoint=chat,model=glm-5.3-flash,outcome=rewrite:level:low,param=reasoning_effort,sealed=false} 1`},
		{"xhigh with the glm config: high either way, now counted", "/v1/chat/completions",
			glmLevels, 0, `"reasoning_effort":"xhigh"`, "chat_template_kwargs",
			`{"enable_thinking":true,"reasoning_effort":"high"}`, `{"enable_thinking":true,"reasoning_effort":"high"}`,
			`rules_applied_total{action=rewrite,endpoint=chat,model=glm-5.3-flash,param=reasoning_effort,sealed=false} 1`,
			`_total{class=xhigh,endpoint=chat,model=glm-5.3-flash,outcome=avoid:no_rule,param=reasoning_effort,sealed=false} 1`,
			`_total{class=xhigh,endpoint=chat,model=glm-5.3-flash,outcome=rewrite:level:high,param=reasoning_effort,sealed=false} 1`},
		{"thinking off, which the row ignores, is not refused or changed by the rules", "/v1/chat/completions",
			glmLevels, 0, `"chat_template_kwargs":{"enable_thinking":false}`, "chat_template_kwargs",
			`{"enable_thinking":false}`, `{"enable_thinking":false}`,
			``,
			`_total{class=false,endpoint=chat,model=glm-5.3-flash,outcome=avoid:no_rule,param=chat_template_kwargs.enable_thinking,sealed=false} 1`,
			`_total{class=false,endpoint=chat,model=glm-5.3-flash,outcome=avoid:ignored,param=chat_template_kwargs.enable_thinking,sealed=false} 1`},
		{"reasoning_effort none, which the row ignores, goes to the config's step as before", "/v1/chat/completions",
			glmLevels, 0, `"reasoning_effort":"none"`, "chat_template_kwargs",
			`{"enable_thinking":false}`, `{"enable_thinking":false}`,
			``,
			`_total{class=none,endpoint=chat,model=glm-5.3-flash,outcome=avoid:no_rule,param=reasoning_effort,sealed=false} 1`,
			`_total{class=none,endpoint=chat,model=glm-5.3-flash,outcome=avoid:ignored,param=reasoning_effort,sealed=false} 1`},
		{"output cap: the rules' limit below the config's", "/v1/chat/completions",
			glmLevels, 65536, `"max_tokens":100000`, "max_tokens",
			`32768`, `65536`,
			``,
			`_requests_total{endpoint=chat,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=false} 1`,
			`_requests_total{endpoint=chat,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=true} 1`},
		{"output cap: none sent, the rules' limit is injected", "/v1/chat/completions",
			glmLevels, 65536, `"stream":false`, "max_tokens",
			`32768`, `65536`,
			``,
			`_requests_total{endpoint=chat,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=false} 1`,
			`_requests_total{endpoint=chat,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=false} 1`},
		{"messages: thinking disabled, which the row refuses, is forwarded, not refused", "/v1/messages",
			nil, 0, `"max_tokens":100,"thinking":{"type":"disabled"}`, "thinking",
			`{"type":"disabled"}`, `{"type":"disabled"}`,
			``,
			`_total{class=disabled,endpoint=messages,model=glm-5.3-flash,outcome=avoid:no_rule,param=thinking.type,sealed=false} 1`,
			`_total{class=disabled,endpoint=messages,model=glm-5.3-flash,outcome=avoid:rejected,param=thinking.type,sealed=false} 1`},
		{"messages: output cap, the rules' limit below the config's", "/v1/messages",
			nil, 65536, `"max_tokens":100000`, "max_tokens",
			`32768`, `65536`,
			``,
			`_requests_total{endpoint=messages,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=false} 1`,
			`_requests_total{endpoint=messages,has_unknown_fields=false,model=glm-5.3-flash,sealed=false,servable=true,truncated=true} 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"glm-5.3-flash",` + applyMsg + `,` + tc.extra + `}`)
			for _, at := range []struct{ address, want, applied, plan string }{
				{flash2, tc.named, tc.applied, tc.planNamed},
				{unnamed, tc.unnamed, ``, tc.plan},
			} {
				c, logs, ctx, reg := rowCtrl(t, "glm-5.3-flash", at.address, false, tc.path, body)
				c.Service.ModelInfo = &config.ModelInfo{SupportedParameters: []string{"chat_template_kwargs", "reasoning_effort", "max_tokens"},
					ReasoningEffortLevels: tc.levels, MaxCompletionTokens: tc.configCap}
				c.Service.EnforceMaxCompletionTokens = tc.configCap > 0
				got := forwardBody(t, c, ctx, tc.path, body)
				if string(got[tc.field]) != at.want {
					t.Errorf("%s: %s = %s, want %s", shortAddress(at.address), tc.field, got[tc.field], at.want)
				}
				if s := appliedSeries(t, reg); strings.Join(s, "\n") != at.applied {
					t.Errorf("%s: rules series %q, want %q", shortAddress(at.address), s, at.applied)
				}
				if s := planSeries(t, reg); !hasSeries(s, at.plan) {
					t.Errorf("%s: dry-run series %q lack %q", shortAddress(at.address), s, at.plan)
				}
				// Nothing per request. The config's cap above the rules' is
				// said once per process, model and surface (noteCapMismatch),
				// so whether it shows here depends on the tests run before.
				for _, l := range appliedLines(logs) {
					if !strings.Contains(l, "differs from the built-in rules' cap") {
						t.Errorf("%s: logged %q", shortAddress(at.address), l)
					}
				}
			}
		})
	}
}

// Library v0.5.0 moved context_management, service_tier (flex, priority) and
// thinking.display (omitted included) to the drop class (K68, K69, K81). No
// built-in row has a rule for any of them, so the rules drop or rewrite none
// of them: what is forwarded is what was forwarded with v0.4.2, the body a row
// the rules do not name gets (a self-hosted broker's allowlist still removes
// service_tier and context_management before the rules run).
// What the move changes on the broker is the dry run: with no rule, a
// drop-class value is forwarded, where these were reject class and counted
// avoid:no_rule (servable=false). v0.5.0 also made the output formats' plain
// text drop class (K79); Classify leaves plain text out in both versions, so
// on the broker it changes nothing, and its fragments are controls here.
func TestParamRules_DropClassMovesLeaveBrokerRowsAlone(t *testing.T) {
	const unnamed = "0x00000000000000000000000000000000000000Aa"
	rs, err := paramnorm.BuiltinRuleset()
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Rows []struct{ Model, Address, Endpoint string }
	}
	if err := json.Unmarshal(paramnorm.BuiltinRules(), &raw); err != nil {
		t.Fatal(err)
	}
	moved := map[string]bool{"service_tier": true, "context_management": true, "thinking.display": true,
		"response_format": true, "output_config.format": true}
	fragments := []string{
		`"service_tier":"flex"`, `"service_tier":"priority"`,
		`"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}`,
		`"thinking":{"display":"omitted"}`, `"thinking":{"display":"summarized"}`,
		`"response_format":{"type":"text"}`, `"output_config":{"format":{"type":"text"}}`,
	}
	for _, r := range raw.Rows {
		ep, path, format := paramnorm.EndpointChat, "/v1/chat/completions", config.APIFormatOpenAI
		if r.Endpoint == "messages" {
			ep, path, format = paramnorm.EndpointMessages, "/v1/messages", config.APIFormatAnthropic
		}
		key := paramnorm.RowKey{Model: r.Model, Address: r.Address}
		for _, f := range fragments {
			name := r.Model + " " + shortAddress(r.Address) + " " + string(ep) + " " + f
			body := []byte(`{"model":"` + r.Model + `",` + applyMsg + `,"max_tokens":10,` + f + `}`)

			res, err := paramnorm.NormalizeWithRules(paramnorm.Request{Body: body, Format: format}, rs, key, nil, paramnorm.Options{Rules: paramnorm.On})
			if err != nil || len(res.RuleChanges) != 0 || len(res.RuleSkipped) != 0 || !bytes.Equal(res.Body, body) {
				t.Errorf("%s: the rules acted: err=%v changes=%v skipped=%v", name, err, res.RuleChanges, res.RuleSkipped)
			}

			// With v0.4.2 a reject-class value no rule covers left no row to
			// serve the request: Plan said so with an error.
			plan, err := paramnorm.Plan(rs, body, ep, []paramnorm.RowKey{key}, paramnorm.PlanOptions{})
			if err != nil {
				t.Errorf("%s: plan: %v", name, err)
				plan = paramnorm.PlanResult{Rows: []paramnorm.RowPlan{{}}}
			}
			for _, d := range plan.Rows[0].Decisions {
				if moved[d.Param] {
					if out := paramPlanOutcome(d); out != "" {
						t.Errorf("%s: %s %s counted %s, want forwarded and not counted", name, d.Param, d.Class, out)
					}
				}
			}

			// A self-hosted broker strips service_tier and
			// context_management (not on its allowlist) before the rules
			// run; a forwarding one hands them to the rules.
			for _, providerType := range []string{"", constant.ProviderTypeCentralized} {
				forward := func(address string) map[string]json.RawMessage {
					c, _, ctx, _ := rowCtrl(t, r.Model, address, false, path, body)
					c.Service.ProviderType = providerType
					return forwardBody(t, c, ctx, path, body)
				}
				named, other := forward(r.Address), forward(unnamed)
				if a, b := fmt.Sprint(named), fmt.Sprint(other); a != b {
					t.Errorf("%s %q: forwarded\n %s\nat an unnamed address\n %s", name, providerType, a, b)
				}
				top := strings.Trim(strings.SplitN(f, ":", 2)[0], `"`)
				_, ok := named[top]
				if providerType != "" && !ok {
					t.Errorf("%s %q: %s not forwarded: the comparison says nothing", name, providerType, top)
				}
				if stripped := top == "service_tier" || top == "context_management"; providerType == "" && stripped && ok {
					t.Errorf("%s self-hosted: %s forwarded, the allowlist no longer strips it", name, top)
				}
			}
		}
	}
}

// The drop-class move as the dry run counts it on the forward path: a request
// whose only value of note is a moved one is servable, and the moved value is
// not counted (with v0.4.2: avoid:no_rule, servable=false).
func TestPrepareHTTPRequest_DropClassMovesDryRun(t *testing.T) {
	for _, tc := range []struct {
		model, address, path, extra, param string
		truncated                          bool
	}{
		{"glm-5.3", "0xD179F4526064846dE9a9E9D93683AF75CB72E503", "/v1/messages", `"max_tokens":10,"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}`, "context_management", false},
		{"glm-5.3-flash", "0xd14B937aD1C5d944124717BDc8d1c6e8D675150E", "/v1/chat/completions", `"service_tier":"flex"`, "service_tier", false},
		{"0GM-1.0-35B-A3B", "0xf4FB8d2bD856e672b5f9848b0eD235A20079B250", "/v1/messages", `"max_tokens":10,"thinking":{"display":"omitted"}`, "thinking.display", false},
		// truncated is only said of a servable row: above the rules' cap,
		// such a request now counts truncated=true (v0.4.2: false).
		{"glm-5.3", "0xD179F4526064846dE9a9E9D93683AF75CB72E503", "/v1/chat/completions", `"max_tokens":100000,"service_tier":"flex"`, "service_tier", true},
	} {
		t.Run(fmt.Sprintf("%s %s %s truncated=%t", tc.model, tc.path, tc.param, tc.truncated), func(t *testing.T) {
			body := []byte(`{"model":"` + tc.model + `",` + applyMsg + `,` + tc.extra + `}`)
			c, _, ctx, reg := rowCtrl(t, tc.model, tc.address, false, tc.path, body)
			forwardBody(t, c, ctx, tc.path, body)
			series := planSeries(t, reg)
			ep := "chat"
			if tc.path == "/v1/messages" {
				ep = "messages"
			}
			want := `_requests_total{endpoint=` + ep + `,has_unknown_fields=false,model=` + tc.model + `,sealed=false,servable=true,truncated=` + fmt.Sprint(tc.truncated) + `} 1`
			if !hasSeries(series, want) {
				t.Errorf("series %q lack %q", series, want)
			}
			for _, s := range series {
				if strings.Contains(s, "param="+tc.param+",") {
					t.Errorf("%s counted: %q", tc.param, s)
				}
			}
		})
	}
}
