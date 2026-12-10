package monitor

import (
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const paramPlanTestAddress = "0x1234567890abcdef1234567890abcdef12345678"

var paramPlanTestValues = []ParamPlanValue{
	{Param: "tool_choice", Class: "function", Outcome: "avoid:ignored"},
	{Param: "response_format", Class: "json_object", Outcome: "avoid:ignored"},
	{Param: "reasoning_effort", Class: "medium", Outcome: "rewrite:level:low"},
}

// A request that arrived sealed is counted by outcome alone: its parameter
// names and value classes are not exported, in any series.
func TestRecordParamPlan_SealedCountsOutcomeOnly(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics("t", paramPlanTestAddress, reg)
	m.RecordParamPlan(ParamPlanRequest{Endpoint: "chat", Model: "m", Sealed: true, Values: paramPlanTestValues})

	if n := testutil.ToFloat64(m.paramPlan.values.WithLabelValues("chat", "true", "m", "", "", "avoid:ignored")); n != 2 {
		t.Errorf("sealed avoid:ignored = %v, want both values counted under the outcome", n)
	}
	if n := testutil.ToFloat64(m.paramPlan.values.WithLabelValues("chat", "true", "m", "", "", "rewrite:level:low")); n != 1 {
		t.Errorf("sealed rewrite:level:low = %v, want 1", n)
	}
	if n := testutil.ToFloat64(m.paramPlan.requests.WithLabelValues("chat", "true", "m", "false", "false", "false")); n != 1 {
		t.Errorf("sealed requests = %v, want 1", n)
	}
	fams, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				if (l.GetName() == "param" || l.GetName() == "class") && l.GetValue() != "" {
					t.Errorf("%s exports %s=%q for a sealed request", f.GetName(), l.GetName(), l.GetValue())
				}
			}
		}
	}
}

// A request that did not arrive sealed keeps the parameter and the class.
func TestRecordParamPlan_UnsealedKeepsParamAndClass(t *testing.T) {
	m := NewMetrics("t", paramPlanTestAddress, prometheus.NewRegistry())
	m.RecordParamPlan(ParamPlanRequest{Endpoint: "messages", Model: "m", Servable: true, UnknownFields: true, Truncated: true, Values: paramPlanTestValues})
	for _, v := range paramPlanTestValues {
		if n := testutil.ToFloat64(m.paramPlan.values.WithLabelValues("messages", "false", "m", v.Param, v.Class, v.Outcome)); n != 1 {
			t.Errorf("%+v = %v, want 1", v, n)
		}
	}
	if n := testutil.ToFloat64(m.paramPlan.requests.WithLabelValues("messages", "false", "m", "true", "true", "true")); n != 1 {
		t.Errorf("requests = %v, want 1", n)
	}
}

func TestRecordParamPlan_Concurrent(t *testing.T) {
	m := NewMetrics("t", paramPlanTestAddress, prometheus.NewRegistry())
	const workers, each = 8, 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(sealed bool) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				m.RecordParamPlan(ParamPlanRequest{Endpoint: "chat", Model: "m", Sealed: sealed, Values: paramPlanTestValues[:1]})
			}
		}(w%2 == 0)
	}
	wg.Wait()
	for _, sealed := range []string{"true", "false"} {
		if n := testutil.ToFloat64(m.paramPlan.requests.WithLabelValues("chat", sealed, "m", "false", "false", "false")); n != workers/2*each {
			t.Errorf("sealed=%s requests = %v, want %d", sealed, n, workers/2*each)
		}
	}
}

// Two instances in one process register side by side and count apart.
func TestRecordParamPlan_PerInstance(t *testing.T) {
	reg := prometheus.NewRegistry()
	a := NewMetrics("a", paramPlanTestAddress, reg)
	b := NewMetrics("b", "0xabcdefabcdefabcdefabcdefabcdefabcdefabcd", reg)
	a.RecordParamPlan(ParamPlanRequest{Endpoint: "chat", Model: "m", Servable: true})
	if n := testutil.CollectAndCount(b.paramPlan.requests); n != 0 {
		t.Fatalf("instance b exported %d series for instance a's request", n)
	}
	if n := testutil.ToFloat64(a.paramPlan.requests.WithLabelValues("chat", "false", "m", "true", "false", "false")); n != 1 {
		t.Fatalf("instance a requests = %v, want 1", n)
	}
}

func TestRecordParamPlan_NilSafe(t *testing.T) {
	var m *Metrics
	m.RecordParamPlan(ParamPlanRequest{})
	m.RecordParamPlanError(ParamPlanErrorPanic)
	if m.ParamPlanEnabled() {
		t.Fatal("a nil Metrics reports the dry run enabled")
	}
}

// RecordParamRulesApplied leaves the parameter's name out for a request that
// arrived sealed, whatever its caller passes.
func TestRecordParamRulesApplied_SealedLeavesParamOut(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics("t", paramPlanTestAddress, reg)
	m.RecordParamRulesApplied(ParamRulesApplied{Endpoint: "chat", Model: "m", Sealed: true, Changes: []ParamRuleChange{{Param: "seed", Action: "drop"}}})
	m.RecordParamRulesApplied(ParamRulesApplied{Endpoint: "chat", Model: "m", Changes: []ParamRuleChange{{Param: "seed", Action: "drop"}}})
	if n := testutil.ToFloat64(m.paramPlan.applied.WithLabelValues("chat", "true", "m", "", "drop")); n != 1 {
		t.Errorf("sealed drop = %v, want 1 with no param", n)
	}
	if n := testutil.ToFloat64(m.paramPlan.applied.WithLabelValues("chat", "false", "m", "seed", "drop")); n != 1 {
		t.Errorf("unsealed drop = %v, want 1 with the param", n)
	}
	if n := testutil.CollectAndCount(m.paramPlan.applied); n != 2 {
		t.Errorf("%d series, want 2", n)
	}
}
