//go:build integration

package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// A sealed request still naming its tool by `model` is refused before anything
// runs or is counted (contract 3.1).
func TestTool_ModelFieldIsRefused(t *testing.T) {
	for _, req := range []wire.Request{
		{"tool": json.RawMessage(`"web-search"`), "model": json.RawMessage(`"web-search"`), "input": json.RawMessage(`{"query":"q"}`)},
		{"tool": json.RawMessage(`"web-search"`), "model": json.RawMessage(`"file-parse"`), "input": json.RawMessage(`{"query":"q"}`)},
	} {
		te := setupToolsEnv(t, true, "web-search", "file-parse")
		reqs, units := hourlyUnits(t, te.testEnv)
		req["input"] = json.RawMessage(`{"query":"` + te.marker + `"}`)
		w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", sealFor(t, te.testEnv, wire.ProfileTool, req, nil))
		te.wantError(t, w, http.StatusBadRequest, "invalid_tool_input")
		if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceClient {
			t.Errorf("failure source %q, want client", got)
		}
		te.wantNothingRan(t, reqs, units)
	}
}

// The tool server gets the tool by `tool`, and nothing but `tool` and `input`.
func TestTool_ToolServerGetsToolField(t *testing.T) {
	te := setupToolsEnv(t, true, "web-search", "web-fetch")
	var got map[string]json.RawMessage
	te.replyTo = func(w http.ResponseWriter, body []byte) {
		_ = json.Unmarshal(body, &got)
		_, _ = io.WriteString(w, te.result("web-fetch", "1"))
	}
	w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "web-fetch", `{"url":"https://`+te.marker+`.example"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("answered %d %s", w.Code, w.Body)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"input", "tool"}) || string(got["tool"]) != `"web-fetch"` {
		t.Errorf("the tool server got fields %v, tool %s; want input and tool, tool web-fetch", keys, got["tool"])
	}
}

// rewriteEnvelope changes a sealed tool request after sealing, as a router could.
func rewriteEnvelope(t *testing.T, sc sealedClient, change func(env map[string]json.RawMessage)) sealedClient {
	t.Helper()
	var env map[string]json.RawMessage
	if err := json.Unmarshal(sc.envelope, &env); err != nil {
		t.Fatal(err)
	}
	change(env)
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	sc.envelope = raw
	return sc
}

// wantNothingRan checks that a refused call reached no tool server and counted nothing.
func (te *toolEnv) wantNothingRan(t *testing.T, reqs, units int64) {
	t.Helper()
	te.mu.Lock()
	if n := len(te.calls); n != 0 {
		t.Errorf("the tool server got %d calls, want none", n)
	}
	te.mu.Unlock()
	if r, u := hourlyUnits(t, te.testEnv); r != reqs || u != units {
		t.Errorf("usage moved from %d requests, %d units to %d, %d", reqs, units, r, u)
	}
}

// A sealed request naming no tool is malformed: 400 invalid_tool_input, never
// 404 unknown_tool, which pauses the provider at the router (contract 3.1).
func TestTool_UnnamedSealedRequestIsInvalidInput(t *testing.T) {
	for name, change := range map[string]func(map[string]json.RawMessage){
		"missing":      func(env map[string]json.RawMessage) { delete(env, "tool") },
		"empty":        func(env map[string]json.RawMessage) { env["tool"] = json.RawMessage(`""`) },
		"null":         func(env map[string]json.RawMessage) { env["tool"] = json.RawMessage(`null`) },
		"not a string": func(env map[string]json.RawMessage) { env["tool"] = json.RawMessage(`1`) },
	} {
		t.Run(name, func(t *testing.T) {
			te := setupToolEnv(t, true)
			reqs, units := hourlyUnits(t, te.testEnv)
			w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", rewriteEnvelope(t, te.seal(t), change))
			te.wantError(t, w, http.StatusBadRequest, "invalid_tool_input")
			if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceClient {
				t.Errorf("failure source %q, want client", got)
			}
			te.wantNothingRan(t, reqs, units)
		})
	}
}

// The request's tool is bound: a router cannot send a sealed input to another
// tool, nor free the field to do so.
func TestTool_RequestToolIsBound(t *testing.T) {
	for name, change := range map[string]func(map[string]json.RawMessage){
		"tool rewritten": func(env map[string]json.RawMessage) { env["tool"] = json.RawMessage(`"file-parse"`) },
		"tool unbound": func(env map[string]json.RawMessage) {
			var e map[string]json.RawMessage
			_ = json.Unmarshal(env["_e2ee"], &e)
			e["unbound_fields"] = json.RawMessage(`["x_0g_trace","tool"]`)
			env["_e2ee"], _ = json.Marshal(e)
		},
		// A key differing only in case could be read as the real one by a
		// case-insensitive decoder, so the protocol refuses it.
		"tool unbound by a key in another case": func(env map[string]json.RawMessage) {
			var e map[string]json.RawMessage
			_ = json.Unmarshal(env["_e2ee"], &e)
			e["Unbound_fields"] = json.RawMessage(`["x_0g_trace","tool"]`)
			env["_e2ee"], _ = json.Marshal(e)
		},
		// Some repeated members are read differently by different parts of the
		// protocol (SPEC §7.8), so it refuses any member given twice, whatever
		// the values: even an identical copy.
		"_e2ee member repeated": func(env map[string]json.RawMessage) {
			var e map[string]json.RawMessage
			_ = json.Unmarshal(env["_e2ee"], &e)
			raw := bytes.TrimSuffix(bytes.TrimSpace(env["_e2ee"]), []byte("}"))
			env["_e2ee"] = append(append(raw, `,"key_id":`...), append(e["key_id"], '}')...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			te := setupToolsEnv(t, true, "web-search", "file-parse")
			reqs, units := hourlyUnits(t, te.testEnv)
			w := postSealed(t, te.testEnv, "/v1/proxy/tools/run", rewriteEnvelope(t, te.seal(t), change))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"e2ee: `) {
				t.Errorf("answered %d %s, want a 400 e2ee refusal", w.Code, w.Body)
			}
			te.wantNothingRan(t, reqs, units)
		})
	}
}
