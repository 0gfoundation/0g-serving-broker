package ctrl

import (
	"strings"
	"sync"

	paramnorm "github.com/0gfoundation/0g-param-normalization"

	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// Parameter rules, carried out.
//
// The dry run (param_plan_dryrun.go) counts what the shared library's rules
// would do with a request on this broker's row. normalizeParams carries them
// out, through the library's NormalizeWithRules: on a row the built-in rules
// name, a value the rules drop (one the row ignores, and that is safe to
// leave out) is removed, a value they translate is rewritten (a reasoning
// level the row does not have to the one it has, a thinking-off switch the
// engine ignores to the one it reads), and the output cap is the rules' limit
// for the row (K26: the rules are the one copy of what the row accepts and of
// its levels and cap; how thinking is written still comes from the config; the
// switch is still enforceMaxCompletionTokens). Nothing is refused: a value
// the rules say the row cannot serve is forwarded as it came, as before. On a
// row the rules do not name, everything comes from the model's config, as
// before, with one change that reaches every row through the library:
// reasoning_effort "minimal" is the lowest level of thinking, so it now turns
// thinking on (it used to turn it off): at the upstream's default depth on an
// on/off row, at the shallowest declared level on a row with levels.
//
// The router leaves this to the broker for every request that reaches a
// broker row, sealed or not: the broker is the only place that sees a sealed
// request whole, and one place doing it keeps the two kinds the same.
//
// It runs on the body the broker forwards (after stream_options injection,
// engine-control stripping and the model rewrite). The rules name the fields
// they act on; with the built-in rules those are verbosity,
// parallel_tool_calls (on /messages also the switch inside tool_choice),
// seed, reasoning_effort, and thinking turned off with thinking.type, none
// of which the broker's earlier steps set. (Top-level enable_thinking is
// ignored by the rules: a self-hosted broker has removed it by then.)
// (An operator's stripBodyFields and injectBodyFields run later and win, as
// they always have: what is recorded here is then about a value that did not reach the upstream.)
// (A self-hosted broker has already removed verbosity by then: it is not on
// the engine-control allowlist. The rule only acts on a broker that forwards
// it.)
//
// Only explicit verdicts act. A value no rule covers is forwarded as it came,
// and so is the whole request when any value in it is one the library cannot
// read (reasoning_effort "LOW", n as a string, an unknown tool type, a cap in
// another surface's spelling): the upstream may read such a body differently
// from the library.
//
// There is no switch, and no failure in the rules fails the request: an error
// or a panic there is counted and the body goes on as it came (the library
// recovers; the config's translations still run, with the rules' cap, or the
// config's if finding the row's rules is what panicked).
//
// What is recorded is a counter, broker_param_rules_applied_total
// (monitor/param_plan.go): each change, by endpoint, whether the request
// arrived sealed, the bounded model label, the parameter's name and the
// action. For a request that arrived sealed the name is left out, as in the
// dry run's counters. A name is never one the client chose: one that is not
// in the library's table is counted as "<container>.*" or "other".
//
// This step logs nothing per request, sealed or not, for the dry run's reason: a
// line per changed request can be joined by time to the request it is about,
// and would tell whoever reads the logs (the provider) which parameter that
// request set. What a given request becomes can be worked out instead: the
// rules are the library's built-in ones and NormalizeWithRules is
// deterministic. docs/design/param-rules-apply.md lists what the counter says
// about a sealed request.

var paramRulesPanicOnce, paramRulesApplyErrorOnce sync.Once

// builtinRulesForRow returns the built-in rules, or nil (the row is then
// handled from its config alone) when they do not parse: compiled-in data
// the library tests, so not expected; said once per process.
func (c *Ctrl) builtinRulesForRow() *paramnorm.Ruleset {
	rs, err := paramnorm.BuiltinRuleset()
	if err != nil {
		paramRulesApplyErrorOnce.Do(func() {
			c.logger.Errorf("param rules are not carried out: built-in rules do not parse: %v", err)
		})
		return nil
	}
	return rs
}

// recordParamRules counts what the rules part of NormalizeWithRules did with
// one request on row key. surface is the request's API surface.
func (c *Ctrl) recordParamRules(res paramnorm.RulesResult, key paramnorm.RowKey, surface string, sealed bool) {
	switch res.Rules {
	case paramnorm.RulesNone:
		return
	case paramnorm.RulesFailed:
		if res.RulesPanicked {
			c.metrics.RecordParamPlanError(monitor.ParamPlanErrorApplyPanic)
			// The library keeps nothing of what it recovered: it may quote
			// the body.
			paramRulesPanicOnce.Do(func() {
				c.logger.Errorf("param rules panicked; the request is forwarded without them; said once, counted in broker_param_plan_errors_total")
			})
			return
		}
		// Counted, and nothing else: the error's message is not trusted to
		// be free of the body.
		c.metrics.RecordParamPlanError(monitor.ParamPlanErrorApply)
		return
	}
	ep, ok := paramPlanEndpoint(surface)
	if !ok {
		return
	}
	applied := monitor.ParamRulesApplied{
		Endpoint: string(ep),
		// The label, not key.Model: on a wildcard deployment the resolved
		// model is the client's own string.
		Model:  c.boundedModelLabel(key.Model, true),
		Sealed: sealed,
	}
	switch res.Rules {
	case paramnorm.RulesTooLarge:
		// Counted, whatever it carries, so that the share of requests the
		// rules never saw is visible. The size is the forwarded body's: one
		// the dry run planned can be over the limit here after
		// stream_options was added.
		applied.Changes = []monitor.ParamRuleChange{{Action: monitor.ParamRuleTooLarge}}
		c.metrics.RecordParamRulesApplied(applied)
		return
	case paramnorm.RulesUnreadable:
		applied.Changes = append(applied.Changes, monitor.ParamRuleChange{Action: monitor.ParamRuleUnreadable})
	}
	// One increment per series: once per name and action, and for a request
	// that arrived sealed (whose names are not recorded) once per action, so
	// that the size of a step does not say how many parameters were behind
	// it. A thinking object written off can also carry any number of members
	// the library does not know, all named thinking.*.
	seen := make(map[monitor.ParamRuleChange]struct{}, len(res.RuleSkipped)+len(res.RuleChanges))
	count := func(param, action string) {
		change := monitor.ParamRuleChange{Param: ruleParamName(param), Action: action}
		if applied.Sealed {
			change.Param = ""
		}
		if _, dup := seen[change]; dup {
			return
		}
		seen[change] = struct{}{}
		applied.Changes = append(applied.Changes, change)
	}
	for _, d := range res.RuleSkipped {
		count(d.Param, monitor.ParamRuleSkipped)
	}
	for _, ch := range res.RuleChanges {
		if ch.Action == paramnorm.ActionTranslated {
			count(ch.Param, monitor.ParamRuleRewrite)
		} else {
			count(ch.Param, monitor.ParamRuleDrop)
		}
	}
	if len(applied.Changes) > 0 {
		c.metrics.RecordParamRulesApplied(applied)
	}
}

var ruleCatalog = sync.OnceValue(func() (c struct{ params, containers map[string]struct{} }) {
	params, _, containers := paramnorm.Catalog()
	c.params = make(map[string]struct{}, len(params))
	for name := range params {
		c.params[name] = struct{}{}
	}
	c.containers = make(map[string]struct{}, len(containers))
	for _, name := range containers {
		c.containers[name] = struct{}{}
	}
	return c
})

// ruleParamName is the parameter name to put in a metric label:
// param itself when it is in the library's table, and otherwise a name that
// cannot carry the client's text. Apply reports a member it removed along
// with its container (a thinking object written off) under the key the client
// sent, which may be anything: that becomes "<container>.*".
func ruleParamName(param string) string {
	cat := ruleCatalog()
	if _, ok := cat.params[param]; ok {
		return param
	}
	if head, _, nested := strings.Cut(param, "."); nested {
		_, isParam := cat.params[head]
		_, isContainer := cat.containers[head]
		if isParam || isContainer {
			return head + ".*"
		}
	}
	return "other"
}
