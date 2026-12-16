package ctrl

import (
	stderrors "errors"
	"fmt"
	"sync"

	paramnorm "github.com/0gfoundation/0g-param-normalization"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/inference/config"
)

// The request-parameter handling for a chat request (output-token cap,
// max_tokens ↔ max_completion_tokens, reasoning_effort → the native thinking
// control, request profile) lives in the shared library
// github.com/0gfoundation/0g-param-normalization, which the router also uses.
// The broker's part is resolving which model entry a request targets and
// mapping its config onto the library's switches.

// paramRow builds the library's view of the entry a request resolved to. model
// is the resolved canonical id (CtxKeyResolvedModel), NOT the body's "model"
// field, which ValidateModelAllowlist may have rewritten to the upstream id;
// identity is the router-named upstream (config.UpstreamIdentityHeader). An
// empty model selects the service-level ModelInfo.
//
// The row is never nil: the request profile comes from the pricing entry or the
// service (RequestProfileFor), not from ModelInfo, so it applies to an entry
// that has no ModelInfo. A row with no ModelInfo fields is a no-op for the cap
// and both translations.
func (c *Ctrl) paramRow(model, identity string) *paramnorm.Row {
	row := &paramnorm.Row{RequestProfile: c.Service.RequestProfileFor(model, identity)}
	if mi := c.Service.EffectiveModelInfoFor(model, identity); mi != nil {
		row.SupportedParameters = mi.SupportedParameters
		row.SupportedFormats = mi.SupportedFormats
		row.ReasoningEffortLevels = mi.ReasoningEffortLevels
		row.ThinkingTypes = mi.ThinkingTypes
		row.MaxCompletionTokens = mi.MaxCompletionTokens
		row.ContextLength = mi.ContextLength
	}
	return row
}

// paramOptions maps the service's switches onto the library's:
//   - the translations (max_tokens rename, reasoning) always run;
//   - the output-token cap runs only with enforceMaxCompletionTokens (its
//     value is the smaller of the config's and the rules' on a row they
//     name, see normalizeParams);
//   - the request profile runs when one is configured: applied with
//     requestProfileEnforce, otherwise computed and logged only.
func (c *Ctrl) paramOptions(row *paramnorm.Row) paramnorm.Options {
	// The row's rules (built-in) are always carried out where they hold
	// something for the row (K26); see normalizeParams.
	opts := paramnorm.Options{Translate: paramnorm.On, Rules: paramnorm.On}
	// The cap needs a spelling the upstream accepts. Config load checks that
	// for every model with a modelInfo; a model without one has no cap from
	// config, but on a row the rules name it would get theirs, under a
	// guessed spelling. Not then.
	if c.Service.EnforceMaxCompletionTokens && declaresCapSpelling(row) {
		opts.CapOutput = paramnorm.On
	}
	if row.RequestProfile != "" {
		opts.Drop = paramnorm.DryRun
		if c.Service.RequestProfileEnforce {
			opts.Drop = paramnorm.On
		}
	}
	return opts
}

// normalizeWithRulesFn is paramnorm.NormalizeWithRules; a test replaces it
// to make the rules part fail.
var normalizeWithRulesFn = paramnorm.NormalizeWithRules

// normalizeParams rewrites a chat request body for the entry it resolved to,
// through the shared library's NormalizeWithRules (see param_rules_apply.go):
//   - on a row the library's built-in rules name, the rules' drops and
//     translations first, and the output cap the smaller of the rules' limit
//     for the row on this surface and the entry's maxCompletionTokens (K26:
//     the rules are the one copy of what the row accepts, its reasoning
//     levels included, and of the most it can output; the config can lower
//     that to protect the engine, never raise it; how thinking is written for
//     the engine still comes from the config);
//   - on a row they do not name (a model not yet public, a third-party
//     provider), the cap from the entry's maxCompletionTokens, as before.
//
// Then, on both, the library's fixed order from the entry's config: cap,
// then the max_tokens rename (so a request that carried no cap gets one
// under whichever name this upstream accepts), then reasoning (how thinking
// is written for this engine), then the request profile (so it judges what
// is actually forwarded). surface is the API surface the request arrived on
// (apiFormatForPath); sealed says it arrived sealed (for the counters only).
// See docs/design/request-translation.md, docs/design/reasoning-translation.md
// and docs/design/param-rules-apply.md.
func (c *Ctrl) normalizeParams(body []byte, model, identity, surface string, sealed bool) ([]byte, error) {
	row := c.paramRow(model, identity)
	key := c.paramRowKey(model, identity)
	opts := c.paramOptions(row)
	res, err := normalizeWithRulesFn(paramnorm.Request{Body: body, Format: surface}, c.builtinRulesForRow(), key, row, opts)
	if err != nil {
		// The request is refused: nothing of it is forwarded, so no change
		// the rules made is counted. What the rules part itself ran into (a
		// failure, too_large, unreadable) still is.
		res.RuleChanges, res.RuleSkipped = nil, nil
		c.recordParamRules(res, key, surface, sealed)
		var se *paramnorm.StepError
		if stderrors.As(err, &se) {
			return nil, errors.Wrap(err, stepErrorPrefix[se.Step])
		}
		return nil, err
	}
	c.recordParamRules(res, key, surface, sealed)
	c.noteRulesMatch(res, key, surface)
	// Whichever of the two caps was the lower. Not on a request the rules part
	// failed on with the config's cap used: reading the rules' limit may be
	// what failed, and nothing here would recover it. A later request says it.
	rulesRead := res.Rules != paramnorm.RulesNone && res.Rules != paramnorm.RulesFailed
	if opts.CapOutput == paramnorm.On && (res.CapFromRules || rulesRead) {
		c.noteCapMismatch(row, key, surface)
	}
	c.logParamChanges(res.Result, row.RequestProfile, model)
	return res.Body, nil
}

// stepErrorPrefix labels a failed step as PrepareHTTPRequest always has.
var stepErrorPrefix = map[paramnorm.Step]string{
	paramnorm.StepCapOutput:      "cap max output tokens",
	paramnorm.StepMaxTokens:      "translate max tokens",
	paramnorm.StepReasoning:      "translate reasoning",
	paramnorm.StepRequestProfile: "apply request profile",
}

// logParamChanges writes the lines the broker has always logged for these
// rewrites: names; for a cap that found no room its size and the prompt's
// estimate; and for the request profile the values it dropped or would drop,
// which these lines have always quoted.
func (c *Ctrl) logParamChanges(res paramnorm.Result, profile, model string) {
	var dropped []string
	for _, ch := range res.Applied {
		switch {
		case ch.Step == paramnorm.StepCapOutput && ch.Action == paramnorm.ActionNotInjected:
			// Fail open, and say so. "Configured but never applied" is otherwise
			// indistinguishable from "applied and the client asked for less".
			c.logger.Infof("capMaxOutputTokens: no room for the %s-token cap alongside an estimated %s-token prompt; forwarding without one", ch.To, ch.From)
		case ch.Step == paramnorm.StepMaxTokens && ch.Action == paramnorm.ActionDropped:
			// The client sent both spellings; the supported one is forwarded.
			to := "max_tokens"
			if ch.Param == to {
				to = "max_completion_tokens"
			}
			c.logger.Infof("translateMaxTokens: request for model %q sent both %q and %q; forwarding %q and dropping unsupported %q", model, ch.Param, to, to, ch.Param)
		case ch.Step == paramnorm.StepRequestProfile:
			dropped = append(dropped, fmt.Sprintf("%s=%q", ch.Param, ch.From))
		}
	}
	if len(dropped) > 0 {
		c.logger.Infof("request profile %q dropped %v for model %q", profile, dropped, model)
	}
	var wouldDrop []string
	for _, ch := range res.Skipped {
		wouldDrop = append(wouldDrop, fmt.Sprintf("%s=%q", ch.Param, ch.From))
	}
	if len(wouldDrop) > 0 {
		c.logger.Infof("request profile %q would drop %v for model %q (log-only)", profile, wouldDrop, model)
	}
}

// capMismatchSeen holds the model and surface pairs whose configured cap
// differs from the rules' and has been logged.
var capMismatchSeen sync.Map

// noteCapMismatch logs, once per model and surface, a row whose configured
// maxCompletionTokens (what /v1/models advertises) differs from the rules'
// limit there; the lower of the two is enforced. It says nothing about a
// request.
func (c *Ctrl) noteCapMismatch(row *paramnorm.Row, key paramnorm.RowKey, surface string) {
	ep, ok := paramPlanEndpoint(surface)
	rs := c.builtinRulesForRow()
	if !ok || rs == nil || row == nil {
		return
	}
	l, ok := rs.Limits(key, ep, "max_tokens")
	if !ok || l.Max <= 0 || l.Max == row.MaxCompletionTokens {
		return
	}
	label := c.boundedModelLabel(key.Model, true)
	if label == config.ModelWildcard {
		// The row is the one the client's model string named: its cap would
		// say which (see noteRulesMatch).
		return
	}
	if _, seen := capMismatchSeen.LoadOrStore(label+"\x00"+surface, true); seen {
		return
	}
	enforced := l.Max
	if row.MaxCompletionTokens > 0 && row.MaxCompletionTokens < enforced {
		enforced = row.MaxCompletionTokens
	}
	c.logger.Warnf("model %q (%s): modelInfo.maxCompletionTokens %d (advertised) differs from the built-in rules' cap %d; enforcing the lower, %d", label, ep, row.MaxCompletionTokens, l.Max, enforced)
}

// declaresCapSpelling reports whether the row lists max_tokens or
// max_completion_tokens among its supported parameters.
func declaresCapSpelling(row *paramnorm.Row) bool {
	for _, p := range row.SupportedParameters {
		if p == "max_tokens" || p == "max_completion_tokens" {
			return true
		}
	}
	return false
}

// rulesMatchSeen holds the model and surface pairs whose match with the
// built-in rules has been logged.
var rulesMatchSeen sync.Map

// noteRulesMatch logs, once per model and surface, whether the built-in
// rules name this row: a broker whose model or address does not match them
// is otherwise handled from its config alone with nothing to show for it.
// It says nothing about a request.
func (c *Ctrl) noteRulesMatch(res paramnorm.RulesResult, key paramnorm.RowKey, surface string) {
	ep, ok := paramPlanEndpoint(surface)
	if !ok || c.builtinRulesForRow() == nil {
		return
	}
	label := c.boundedModelLabel(key.Model, true)
	if res.Rules == paramnorm.RulesFailed {
		return // whether the rules name the row is not known; said on a later request
	}
	if _, seen := rulesMatchSeen.LoadOrStore(label+"\x00"+surface, true); seen {
		return
	}
	// A row whose cap came from the rules is named even when its plan came
	// back without it (not reached with a valid key; kept consistent with
	// noteCapMismatch).
	named := res.Rules != paramnorm.RulesNone || res.CapFromRules
	if label == config.ModelWildcard {
		// Every model admitted through the wildcard entry shares this label,
		// and its own name is the client's string: whether the rules name
		// one is about that request, so it is not said.
		c.logger.Infof("param rules: model %q (%s): models admitted through the wildcard entry are matched by their own names; not reported", label, ep)
		return
	}
	c.logger.Infof("param rules: model %q (%s) on this broker's row is named by the built-in rules: %v", label, ep, named)
}
