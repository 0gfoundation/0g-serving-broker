package ctrl

import (
	stderrors "errors"
	"sync"

	paramnorm "github.com/0gfoundation/0g-param-normalization"
	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// Parameter rules, dry run.
//
// The shared library's rules say, per row and per parameter value, whether the
// row serves the value as sent, refuses it, ignores it, or serves it after a
// translation. The router plans over a request's candidate rows with them; the
// broker is one row, and here it plans for itself and COUNTS what following
// the rules would do with the request. Nothing else: the body is not changed
// and the request is not refused. The rules' drops and translations are
// carried out right after it, by the library's NormalizeWithRules called
// from normalizeParams (counted in param_rules_apply.go).
//
// It runs in the broker because this is the only place that sees the whole
// request. A sealed request reaches the router with its sealed fields replaced
// by placeholders and pinned to this provider, so the router's own dry run
// skips it; here it has been opened and merged.
//
// What is counted (monitor/param_plan.go): each planned request, and each
// value the rules would not forward as sent, labelled with this row's model as
// a bounded label (a configured model id or "*", never the client's own
// string: see boundedModelLabel), the API surface, whether the request arrived
// sealed, the parameter's name, the value's class and the outcome. Name, class
// and outcome come from the library's fixed tables (classify.go,
// rules_catalog.go), never from the request: a class is a word such as
// "present", "function" or "json_schema_strict", or "?" for a spelling the
// table does not know. Body fields the table does not know are client-chosen
// names, so only whether there are any is counted. For a request that arrived
// sealed, the parameter's name and the value's class are left out and only the
// outcome is counted (monitor/param_plan.go says why).
//
// The dry run logs nothing per request. A line per request, however well scrubbed,
// can be joined by time to the request it is about, and would tell whoever
// reads the logs which parameters one sealed request set. Three things are
// logged, each once per process: the built-in rules failing to parse, rule
// data being unable to name this broker's row, and a panic in the dry run
// (its Go type only).
//
// The rules are the ones compiled into the library (paramnorm.BuiltinRules):
// they hold the public 0G Foundation broker rows, keyed by address: six for
// chat (glm-5.3-flash at two addresses), and four for /messages
// (0GM-1.0-35B-A3B, glm-5.3, both glm-5.3-flash rows). A broker they do not
// name, and the other rows on /messages, has no rules: its requests carrying
// a value of a kind that needs a rule (tools, response_format, a reasoning
// level, ...) count as servable="false" with outcome avoid:no_rule. That is
// the rules' coverage, not a fault of the broker.

// paramPlanMaxBody is the largest body the dry run reads. Planning parses the
// body once more; a larger request is skipped rather than parsed twice for a
// count.
const paramPlanMaxBody = 1 << 20

// builtinParamRules is the library's built-in rules, parsed once per process
// by the library and shared with carrying them out (builtinRulesForRow). They
// are compiled-in data and the library tests that they parse; an error here is
// reported once and the dry run stays off.
var builtinParamRules = paramnorm.BuiltinRuleset

// paramPlanEndpoint maps the API surface a request arrived on to the library's
// endpoint. Only the two chat surfaces have parameter rules.
func paramPlanEndpoint(surface string) (paramnorm.Endpoint, bool) {
	switch surface {
	case config.APIFormatOpenAI:
		return paramnorm.EndpointChat, true
	case config.APIFormatAnthropic:
		return paramnorm.EndpointMessages, true
	}
	return "", false
}

// paramRowKey names this broker's row for model as rule data names it
// (paramnorm.RowKey): the identity the entry publishes, the broker's own model
// name, and the provider's on-chain address. model is the resolved id
// (CtxKeyResolvedModel); empty means the service's single model.
//
// Only a forwarding provider (centralized or standard) publishes an identity
// in /models, so only it has one here: a self-hosted broker with
// providerIdentity set in its configuration publishes none, the router stores
// none for it, and its rules are written by address under the empty identity.
func (c *Ctrl) paramRowKey(model, identity string) paramnorm.RowKey {
	if model == "" {
		model = c.Service.ModelType
	}
	key := paramnorm.RowKey{Model: model}
	if c.Service.IsForwarder() {
		key.Identity = c.Service.EffectiveProviderIdentityFor(model, identity)
	}
	if c.contract != nil {
		key.Address = c.contract.ProviderAddress
	}
	return key
}

// paramPlanDryRun counts what the parameter rules would do with body on this
// row. body is the request as the client sent it (opened and merged when it
// arrived sealed), before any broker rewrite. It never fails the request: an
// error or a panic in planning is counted and the request goes on.
func (c *Ctrl) paramPlanDryRun(ctx *gin.Context, body []byte, model string) {
	if !c.metrics.ParamPlanEnabled() {
		return // monitoring is off: the counts would go nowhere
	}
	defer func() {
		if r := recover(); r != nil {
			c.metrics.RecordParamPlanError(monitor.ParamPlanErrorPanic)
			// A bug, so it is also said, once. The value recovered may quote
			// the body: its type only.
			paramPlanPanicOnce.Do(func() {
				c.logger.Errorf("param plan dry run panicked (%T); requests are unaffected; said once, counted in broker_param_plan_errors_total", r)
			})
		}
	}()
	ep, ok := paramPlanEndpoint(apiFormatForPath(ctx.Request.URL.Path))
	if !ok || len(body) == 0 || len(body) > paramPlanMaxBody {
		return
	}
	rs, err := builtinParamRules()
	if err != nil {
		paramRulesErrorOnce.Do(func() { c.logger.Errorf("param plan dry run is off: built-in rules do not parse: %v", err) })
		return
	}
	key := c.paramRowKey(model, resolvedIdentity(ctx))
	// The label, not key.Model: on a wildcard deployment the resolved model is
	// the client's own string.
	label := c.boundedModelLabel(key.Model, true)
	if !key.Valid() {
		// Rule data cannot name this row: nothing can be planned for it. Two
		// causes. The deployment's (no published identity and no on-chain
		// address rule data accepts) holds for every request, so it is said
		// once. The request's (on a wildcard entry the model is the client's
		// own string, and one with a space, '*' or non-ASCII names no row) is
		// skipped silently: the deployment is fine, and a client must not be
		// able to spend the one warning.
		if deployment := (paramnorm.RowKey{Identity: key.Identity, Model: "m", Address: key.Address}); !deployment.Valid() {
			paramRowKeyOnce.Do(func() {
				c.logger.Warnf("param plan dry run: not planned: rule data cannot name this row (it needs a published identity rule data accepts, or an on-chain address); said once")
			})
		}
		return
	}
	sealed, _ := ctx.Get(CtxKeyE2EESealed)
	req, planned, err := paramPlanCountFn(rs, body, ep, key)
	if err != nil {
		// Counted, and nothing else: the error's message is not trusted to
		// be free of the body.
		c.metrics.RecordParamPlanError(monitor.ParamPlanErrorPlan)
		return
	}
	if !planned {
		return
	}
	req.Model = label
	req.Sealed = sealed == true
	c.metrics.RecordParamPlan(req)
}

var (
	paramRulesErrorOnce sync.Once
	paramRowKeyOnce     sync.Once
	paramPlanPanicOnce  sync.Once

	// paramPlanCountFn is paramPlanCount; a test replaces it to make planning
	// fail or panic with a value that quotes the request.
	paramPlanCountFn = paramPlanCount
)

// paramPlanCount plans body for the one row key and returns what to count. It
// reports false when nothing can be said (a body that is not a JSON object,
// which other code answers; a key rule data cannot name, which the caller
// reports), and an error for one the library is not expected to return.
//
// For each value the row would not forward as sent, the outcome names what
// would happen instead:
//
//	drop                  removed
//	rewrite:<translation> the rule names a translation for the value. The
//	                      library's Apply carries out those whose result is
//	                      certain (a level to another level, ...) and leaves
//	                      the rest as sent
//	avoid:rejected        a rule says the row refuses the value
//	avoid:ignored         a rule says the value has no effect on the row
//	avoid:translate       the rule's translation is one that is not carried
//	                      out, so the value would arrive as sent
//	avoid:no_rule         no rule covers the value, and its kind is one that
//	                      is refused when unknown
//	avoid:unreadable      a spelling the tables do not know (class "?")
//	avoid:limits          the value does not fit the row's limits
//
// Servable false means at least one value is avoided: with the rules carried
// out, this row would not serve the request.
func paramPlanCount(rs *paramnorm.Ruleset, body []byte, ep paramnorm.Endpoint, key paramnorm.RowKey) (monitor.ParamPlanRequest, bool, error) {
	plan, err := paramnorm.Plan(rs, body, ep, []paramnorm.RowKey{key}, paramnorm.PlanOptions{})
	var reject *paramnorm.RejectError
	switch {
	case err == nil, stderrors.As(err, &reject):
		// A RejectError is the plan's verdict for a single row that is not
		// servable; the row's decisions say why.
	case stderrors.Is(err, paramnorm.ErrNotObject), stderrors.Is(err, paramnorm.ErrNoValidRows):
		// Not an object (which covers every JSON error): other code answers
		// the request. No valid row: the caller checks the key first.
		return monitor.ParamPlanRequest{}, false, nil
	default:
		// No other error is reachable with the library version in use
		// (ErrEndpoint needs an endpoint paramPlanEndpoint never gives).
		// Should a later one add one, it is counted; its message is not
		// trusted to be free of the body and goes nowhere.
		return monitor.ParamPlanRequest{}, false, err
	}
	if len(plan.Rows) != 1 {
		return monitor.ParamPlanRequest{}, false, nil
	}
	row := plan.Rows[0]
	req := monitor.ParamPlanRequest{
		Endpoint:      string(ep),
		Servable:      row.Servable,
		UnknownFields: len(plan.Classification.Unknown) > 0,
		Truncated:     row.TruncateTo > 0,
	}
	for _, d := range row.Decisions {
		what := paramPlanOutcome(d)
		if what == "" {
			continue
		}
		req.Values = append(req.Values, monitor.ParamPlanValue{Param: tableWord(d.Param), Class: tableWord(d.Class), Outcome: what})
	}
	return req, true, nil
}

// tableWord returns s when it has the shape of a word from the library's
// tables (a parameter name, a class, a translation name: at most 64 bytes of
// ASCII letters, digits and . _ : ? -), and "?" otherwise. It bounds shape and
// length only; it does not prove the string came from the tables. What keeps
// request content out of the label values, and their number bounded, is that
// the library takes these strings from its fixed tables (checked for v0.5.0:
// revisit on a library upgrade); this only stops free text should that ever
// change.
func tableWord(s string) string {
	if s == "" || len(s) > 64 {
		return "?"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == ':', c == '?', c == '-':
		default:
			return "?"
		}
	}
	return s
}

// paramPlanOutcome is the outcome label for one decision: "" for a value
// forwarded as sent.
func paramPlanOutcome(d paramnorm.Decision) string {
	switch d.Do {
	case paramnorm.Drop:
		return "drop"
	case paramnorm.Rewrite:
		return "rewrite:" + tableWord(d.Translation)
	case paramnorm.Avoid:
		switch {
		case d.NoRule:
			return "avoid:no_rule"
		case d.Class == paramnorm.ClassUnknown:
			return "avoid:unreadable"
		case d.Status.Kind == paramnorm.StatusRejected:
			return "avoid:rejected"
		case d.Status.Kind == paramnorm.StatusIgnored:
			return "avoid:ignored"
		case d.Status.Kind == paramnorm.StatusTranslate:
			return "avoid:translate"
		default:
			return "avoid:limits"
		}
	}
	return ""
}
