package monitor

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

// Parameter rules dry run (internal/ctrl/param_plan_dryrun.go): what following
// the shared library's parameter rules would do with the chat requests this
// broker serves. Counters, not a log line per request: the question is how
// many, and a line per request can be joined by time to the request it is
// about.
//
// Every label value is bounded: endpoint is chat or messages; model is a
// bounded label (a configured model id or "*"); param, class and outcome are
// words from the library's fixed tables, never free text from a request (for
// a parameter with a fixed set of values, the class is the value).
//
// For a request that arrived sealed, param and class are left empty and only
// the outcome is counted. /metrics is read by the configured reader, and the
// difference between two scrapes can be one request: with param and class the
// counters would say, for that one sealed request, which parameters it set and
// the class of each. Holding sealed counts back and releasing them in batches
// does not fix that: a batch is split apart again by anything else visible per
// request that goes with a parameter (the model, the endpoint, an upstream 4xx
// for a value the rules say the row refuses).
//
// The outcome is not free of the parameter either. A row's rules are few, so
// on one model and endpoint an outcome can have a single value behind it
// (with the built-in rules, rewrite:level:low on glm-5.3 chat is
// reasoning_effort "medium"). docs/design/param-rules-dry-run.md lists those
// cells; what is left is narrower than param and class, not nothing.

// ParamPlanValue is one parameter value the rules would not forward as sent.
type ParamPlanValue struct {
	Param   string
	Class   string
	Outcome string
}

// ParamPlanRequest is what the dry run concluded for one request.
type ParamPlanRequest struct {
	Endpoint      string
	Model         string
	Sealed        bool
	Servable      bool
	UnknownFields bool // the body carries a field the library's table does not know
	Truncated     bool // the output cap would be cut to the rules' limit for the row
	Values        []ParamPlanValue
}

// Kinds for RecordParamPlanError.
const (
	ParamPlanErrorPlan  = "plan"
	ParamPlanErrorPanic = "panic"
	// Carrying the rules out (internal/ctrl/param_rules_apply.go).
	ParamPlanErrorApply      = "apply"
	ParamPlanErrorApplyPanic = "apply_panic"
)

// Actions for ParamRuleChange.
const (
	ParamRuleDrop    = "drop"    // the value was removed
	ParamRuleRewrite = "rewrite" // the value was translated
	// ParamRuleSkipped: a translation the rules name was not carried out,
	// and the value went as it came.
	ParamRuleSkipped = "skipped"
	// ParamRuleUnreadable: the rules would have changed the request, and a
	// value the library cannot read stopped all of it. No parameter.
	ParamRuleUnreadable = "unreadable"
	// ParamRuleTooLarge: the body is over the size that is planned, on a
	// row the rules may name. No parameter.
	ParamRuleTooLarge = "too_large"
)

// ParamRuleChange is one thing carrying the rules out did, or did not do,
// with a request.
type ParamRuleChange struct {
	Param  string
	Action string
}

// ParamRulesApplied is what carrying the rules out did with one request.
type ParamRulesApplied struct {
	Endpoint string
	Model    string
	Sealed   bool
	Changes  []ParamRuleChange
}

type paramPlanMetrics struct {
	values   *prometheus.CounterVec
	requests *prometheus.CounterVec
	errors   *prometheus.CounterVec
	applied  *prometheus.CounterVec
}

func newParamPlanMetrics(constLabels prometheus.Labels, reg prometheus.Registerer) *paramPlanMetrics {
	p := &paramPlanMetrics{
		values: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "broker_param_plan_total",
			Help:        "Parameter rules dry run: parameter values the rules would not forward as sent, by endpoint (chat|messages), whether the request arrived sealed, model, parameter, value class and outcome (drop, rewrite:<translation>, avoid:no_rule|unreadable|rejected|ignored|translate|limits). One increment per such value; nothing is changed or refused. For a request that arrived sealed, param and class are empty: only the outcome is counted (see docs/design/param-rules-dry-run.md).",
			ConstLabels: constLabels,
		}, []string{"endpoint", "sealed", "model", "param", "class", "outcome"}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "broker_param_plan_requests_total",
			Help:        "Parameter rules dry run: chat and messages requests planned, by endpoint, whether the request arrived sealed, model, whether this row would serve it with the rules carried out (servable), whether it carries a body field the library's table does not know (has_unknown_fields) and whether its output cap would be cut to the rules' limit for the row (truncated; a lower maxCompletionTokens in the config is not seen). The denominator for broker_param_plan_total.",
			ConstLabels: constLabels,
		}, []string{"endpoint", "sealed", "model", "servable", "has_unknown_fields", "truncated"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "broker_param_plan_errors_total",
			Help:        "Parameter rules: requests the dry run could not plan (plan: the library returned an unexpected error; panic) and requests whose rules could not be carried out (apply; apply_panic), by kind. The failing step leaves the request as that step got it (the config's steps after it still run); the request is not failed.",
			ConstLabels: constLabels,
		}, []string{"kind"}),
		applied: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "broker_param_rules_applied_total",
			Help:        "Parameter rules carried out: what was done to chat and messages requests before the config's steps (for a request the config's steps refuse, drop, rewrite and skipped are not counted, since nothing of it is forwarded, but too_large and unreadable are; a request refused after those steps, by the engine or the upstream, is counted in full), by endpoint (chat|messages), whether the request arrived sealed, model, parameter and action (drop: the value was removed; rewrite: it was translated; skipped: a translation was not carried out and the value went as it came; unreadable: a value the library cannot read stopped every change; too_large: the body is over the size that is planned, on a row the rules name). One increment per parameter and action (for a request that arrived sealed, one per action however many parameters). skipped and unreadable are about this step only: the later translations still run. param is empty for a request that arrived sealed, and for unreadable and too_large (see docs/design/param-rules-apply.md).",
			ConstLabels: constLabels,
		}, []string{"endpoint", "sealed", "model", "param", "action"}),
	}
	reg.MustRegister(p.values, p.requests, p.errors, p.applied)
	return p
}

// RecordParamPlan counts one planned request. For a request that arrived
// sealed the values are counted by outcome alone: param and class are left
// empty. No-op when monitoring is disabled.
func (m *Metrics) RecordParamPlan(r ParamPlanRequest) {
	if m == nil || m.paramPlan == nil {
		return
	}
	p := m.paramPlan
	sealed := strconv.FormatBool(r.Sealed)
	p.requests.WithLabelValues(r.Endpoint, sealed, r.Model,
		strconv.FormatBool(r.Servable), strconv.FormatBool(r.UnknownFields), strconv.FormatBool(r.Truncated)).Inc()
	for _, v := range r.Values {
		if r.Sealed {
			v.Param, v.Class = "", ""
		}
		p.values.WithLabelValues(r.Endpoint, sealed, r.Model, v.Param, v.Class, v.Outcome).Inc()
	}
}

// RecordParamRulesApplied counts what carrying the rules out did with one
// request. For a request that arrived sealed the parameter's name is left
// empty, as RecordParamPlan does. No-op when monitoring is disabled.
func (m *Metrics) RecordParamRulesApplied(r ParamRulesApplied) {
	if m == nil || m.paramPlan == nil {
		return
	}
	sealed := strconv.FormatBool(r.Sealed)
	for _, ch := range r.Changes {
		if r.Sealed {
			ch.Param = ""
		}
		m.paramPlan.applied.WithLabelValues(r.Endpoint, sealed, r.Model, ch.Param, ch.Action).Inc()
	}
}

// RecordParamPlanError counts a request the dry run could not plan, or whose
// rules could not be carried out. kind is one
// of the ParamPlanError* constants. No-op when monitoring is disabled.
func (m *Metrics) RecordParamPlanError(kind string) {
	if m == nil || m.paramPlan == nil {
		return
	}
	m.paramPlan.errors.WithLabelValues(kind).Inc()
}

// ParamPlanEnabled reports whether the dry run's counts go anywhere. With
// monitoring disabled they do not, and the caller skips the planning.
func (m *Metrics) ParamPlanEnabled() bool {
	return m != nil && m.paramPlan != nil
}
