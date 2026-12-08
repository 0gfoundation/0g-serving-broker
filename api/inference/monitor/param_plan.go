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
	Truncated     bool // the output cap would be cut to the row's
	Values        []ParamPlanValue
}

// Kinds for RecordParamPlanError.
const (
	ParamPlanErrorPlan  = "plan"
	ParamPlanErrorPanic = "panic"
)

type paramPlanMetrics struct {
	values   *prometheus.CounterVec
	requests *prometheus.CounterVec
	errors   *prometheus.CounterVec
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
			Help:        "Parameter rules dry run: chat and messages requests planned, by endpoint, whether the request arrived sealed, model, whether this row would serve it with the rules carried out (servable), whether it carries a body field the library's table does not know (has_unknown_fields) and whether its output cap would be cut to the row's (truncated). The denominator for broker_param_plan_total.",
			ConstLabels: constLabels,
		}, []string{"endpoint", "sealed", "model", "servable", "has_unknown_fields", "truncated"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "broker_param_plan_errors_total",
			Help:        "Parameter rules dry run: requests it could not plan, by kind (plan: the library returned an unexpected error; panic). The request itself is unaffected.",
			ConstLabels: constLabels,
		}, []string{"kind"}),
	}
	reg.MustRegister(p.values, p.requests, p.errors)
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

// RecordParamPlanError counts a request the dry run could not plan. kind is one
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
