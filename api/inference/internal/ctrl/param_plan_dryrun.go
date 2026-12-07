package ctrl

import (
	stderrors "errors"
	"fmt"
	"strings"
	"sync"

	paramnorm "github.com/0gfoundation/0g-param-normalization"
	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/inference/config"
)

// Parameter rules, dry run.
//
// The shared library's rules say, per row and per parameter value, whether the
// row serves the value as sent, refuses it, ignores it, or serves it after a
// translation. The router plans over a request's candidate rows with them; the
// broker is one row, and here it plans for itself and LOGS what following the
// rules would do with the request. Nothing else: the body is not changed and
// the request is not refused. Carrying the rules out is a later change.
//
// It runs in the broker because this is the only place that sees the whole
// request. A sealed request reaches the router with its sealed fields replaced
// by placeholders and pinned to this provider, so the router's own dry run
// skips it; here it has been opened and merged.
//
// What is logged: this row's model as a bounded label (a configured model id
// or "*", never the client's own string: see boundedModelLabel), the API
// surface, whether the request arrived sealed, and for each value the rules
// would not forward as sent, the parameter's name and the value's class. Both
// come from the library's fixed tables (classify.go, rules_catalog.go), never
// from the request: a class is a word such as "present", "function" or
// "json_schema_strict", or "?" for a spelling the table does not know. Body
// fields the table does not know are client-chosen names, so only their count
// is logged. Logs are readable by the provider (see logsafe.go). For a sealed
// request the line adds to them: which known parameters the request set and
// each one's class, how many values and unknown fields it carries, and
// whether its output cap is above the row's (truncate_to).
//
// The rules are the ones compiled into the library (paramnorm.BuiltinRules):
// they hold the public 0G Foundation broker rows, keyed by address: five for
// chat, and two of them (0GM-1.0-35B-A3B, glm-5.3-flash) for /messages. A
// broker they do not name, and the other rows on /messages, has no rules: it
// logs a line (servable=false, avoid:no_rule) for each request carrying a
// value of a kind that needs a rule (tools, response_format, a reasoning
// level, ...). That is the rules' coverage, not a fault of the broker.

// paramPlanMaxBody is the largest body the dry run reads. Planning parses the
// body once more; a larger request is skipped rather than parsed twice for a
// log line.
const paramPlanMaxBody = 1 << 20

// builtinParamRules parses the library's built-in rules once. They are
// compiled-in data and the library tests that they parse; an error here is
// reported once and the dry run stays off.
var builtinParamRules = sync.OnceValues(func() (*paramnorm.Ruleset, error) {
	return paramnorm.ParseRules(paramnorm.BuiltinRules())
})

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

// paramPlanDryRun logs what the parameter rules would do with body on this
// row. body is the request as the client sent it (opened and merged when it
// arrived sealed), before any broker rewrite. It never fails the request: an
// error or a panic in planning is logged and the request goes on.
func (c *Ctrl) paramPlanDryRun(ctx *gin.Context, body []byte, model string) {
	defer func() {
		if r := recover(); r != nil {
			// The value recovered may quote the body: log its type only.
			c.logger.Errorf("param plan dry run panicked (%T); request unaffected", r)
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
				c.logger.Warnf("param plan dry run: nothing is planned on this broker: rule data cannot name its row (it needs a published identity or an on-chain address); said once")
			})
		}
		return
	}
	sealed, _ := ctx.Get(CtxKeyE2EESealed)
	if line, ok := paramPlanLine(rs, body, ep, key, label, sealed == true); ok {
		c.logger.Infof("%s", line)
	}
}

var (
	paramRulesErrorOnce sync.Once
	paramRowKeyOnce     sync.Once
)

// paramPlanLine plans body for the one row key and renders the log line, with
// label as the model shown. It reports false when there is nothing to say
// (every value forwarded as sent and no body field the tables do not know)
// or nothing can be said (a body that is not a JSON object, which other code
// answers; a key rule data cannot name, which the caller reports).
//
// A line with an empty would=[] is one for unknown fields (the rules change
// nothing for them today; the count is what a later, stricter mode would
// refuse) or for an output cap that would be cut (truncate_to).
//
// The line names, for each value the row would not forward as sent, what would
// happen instead:
//
//	drop                  removed, and the client told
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
// servable=false means at least one value is avoided: with the rules carried
// out, this row would not serve the request.
func paramPlanLine(rs *paramnorm.Ruleset, body []byte, ep paramnorm.Endpoint, key paramnorm.RowKey, label string, sealed bool) (string, bool) {
	plan, err := paramnorm.Plan(rs, body, ep, []paramnorm.RowKey{key}, paramnorm.PlanOptions{})
	var reject *paramnorm.RejectError
	switch {
	case err == nil, stderrors.As(err, &reject):
		// A RejectError is the plan's verdict for a single row that is not
		// servable; the row's decisions say why.
	case stderrors.Is(err, paramnorm.ErrNotObject), stderrors.Is(err, paramnorm.ErrNoValidRows):
		// Not an object (which covers every JSON error): other code answers
		// the request. No valid row: the caller checks the key first.
		return "", false
	default:
		// No other error is reachable with the library version in use
		// (ErrEndpoint needs an endpoint paramPlanEndpoint never gives).
		// Should a later one add one, its message is not trusted to be free
		// of the body: name its type only.
		return fmt.Sprintf("param plan dry run: endpoint=%s model=%q sealed=%t planning failed (%T)", ep, logModel(label), sealed, err), true
	}
	if len(plan.Rows) != 1 {
		return "", false
	}
	row := plan.Rows[0]
	var would []string
	for _, d := range row.Decisions {
		var what string
		switch d.Do {
		case paramnorm.Forward:
			continue
		case paramnorm.Drop:
			what = "drop"
		case paramnorm.Rewrite:
			what = "rewrite:" + logWord(d.Translation)
		case paramnorm.Avoid:
			switch {
			case d.NoRule:
				what = "avoid:no_rule"
			case d.Class == paramnorm.ClassUnknown:
				what = "avoid:unreadable"
			case d.Status.Kind == paramnorm.StatusRejected:
				what = "avoid:rejected"
			case d.Status.Kind == paramnorm.StatusIgnored:
				what = "avoid:ignored"
			case d.Status.Kind == paramnorm.StatusTranslate:
				what = "avoid:translate"
			default:
				what = "avoid:limits"
			}
		default:
			what = logWord(string(d.Do))
		}
		would = append(would, fmt.Sprintf("%s(%s)=%s", logWord(d.Param), logWord(d.Class), what))
	}
	unknown := len(plan.Classification.Unknown)
	if len(would) == 0 && unknown == 0 && row.TruncateTo == 0 {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "param plan dry run: endpoint=%s model=%q sealed=%t rules=v%d servable=%t values=%d unknown_fields=%d",
		ep, logModel(label), sealed, rs.Version(), row.Servable, len(plan.Classification.Values), unknown)
	if row.TruncateTo > 0 {
		fmt.Fprintf(&b, " truncate_to=%d", row.TruncateTo)
	}
	fmt.Fprintf(&b, " would=[%s]", strings.Join(would, " "))
	return b.String(), true
}

// logWord returns s when it has the shape of a word from the library's tables
// (a parameter name, a class, a translation name: at most 64 bytes of ASCII
// letters, digits and . _ : ? -), and "?" otherwise. It bounds shape and
// length only; it does not prove the string came from the tables. What keeps
// request content out of the line is that the library takes these strings
// from its fixed tables (checked for v0.3.1: revisit on a library upgrade);
// this only stops free text, quotes and line breaks should that ever change.
func logWord(s string) string {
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

// logModel bounds an operator-set name (a model label) for a log line.
func logModel(s string) string {
	return truncateForLog([]byte(s), 96)
}
