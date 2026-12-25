package teetls

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const runtimeSecret = "runtime-test-operator-0123456789abcdef"
const runtimeVendorBody = `{"identity":"beta","origin":"https://beta.test","auth_type":"bearer","api_key":"synthetic-beta-key","enabled":true}`
const runtimeModelBody = `{"channel":"beta","upstream_model":"model","enabled":true,"pricing":{"ratio":2,"completion":3}}`

func managementFixture(t *testing.T, call controlCall) *Line {
	t.Helper()
	t.Setenv("RUNTIME_LINE", "line")
	cfg := &Config{ChatModels: map[string]map[string]string{}, Line: &LineConfig{TokenEnv: "RUNTIME_LINE", AccessEnv: "ACCESS", Group: "teetls"}}
	shell, err := NewShell(cfg)
	require.NoError(t, err)
	return &Line{pluginHandler: &pluginHandler{shell: shell}, operator: &runtimeAdmin{token: runtimeSecret, current: RuntimeConfig{"v1", map[string]RuntimeVendor{}, map[string]RuntimeModel{}}, call: call}}
}

func TestRuntimeManagement(t *testing.T) {
	var calls []string
	h := managementFixture(t, func(socket, op string, body, out any) error {
		calls = append(calls, op)
		if socket == configureSocket {
			b, _ := json.Marshal(body)
			require.NotContains(t, string(b), "synthetic-beta-key")
		}
		return nil
	})
	send := func(method, path, body string, code int) {
		t.Helper()
		r := runtimeRequest(h, method, "/internal/"+path, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, code, r.Code, path)
		require.NotContains(t, r.Body.String(), "synthetic-beta-key")
		if code == 200 {
			require.Equal(t, `"`+h.operator.current.Version+`"`, r.Header().Get("ETag"))
		}
	}
	for _, key := range []string{"", lineSecret, "read", "drain"} {
		require.Equal(t, 401, runtimeRequest(h, "GET", "/internal/config", "", key, "").Code)
		require.Equal(t, 401, runtimeRequest(h, "PUT", "/internal/vendors/beta", "v1", key, runtimeVendorBody).Code)
	}
	send("GET", "config", "", 200)
	send("PUT", "vendors/beta?dry_run=true", runtimeVendorBody, 200)
	require.Equal(t, []string{"runtime/prepare", "runtime/abort"}, calls)
	require.Empty(t, h.operator.current.Vendors)
	for _, bad := range []string{strings.Replace(runtimeVendorBody, "https", "http", 1), strings.Replace(runtimeVendorBody, "true", "null", 1), strings.Replace(runtimeVendorBody, "true", `true,"enabled":false`, 1), strings.Replace(runtimeVendorBody, "api_key", "key_env", 1), strings.Replace(runtimeVendorBody, `"synthetic-beta-key"`, "null", 1)} {
		send("PUT", "vendors/beta", bad, 400)
	}
	send("PUT", "vendors/beta", runtimeVendorBody, 200)
	send("GET", "config", "", 200)
	require.Equal(t, 412, runtimeRequest(h, "DELETE", "/internal/vendors/beta", "v1", runtimeSecret, "").Code)
	noKey := strings.Replace(runtimeVendorBody, `"api_key":"synthetic-beta-key",`, "", 1)
	send("PUT", "vendors/beta", strings.Replace(noKey, "beta.test", "other.test", 1), 400)
	send("PUT", "models/model@alpha", runtimeModelBody, 400)
	send("PUT", "models/model@beta", strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":0`, 1), 400)
	send("PUT", "models/model@beta", runtimeModelBody, 200)
	require.Len(t, h.snapshot().catalog, 1)
	send("PUT", "vendors/beta", strings.Replace(noKey, "true", "false", 1), 200)
	require.Empty(t, h.snapshot().catalog)
	send("PUT", "vendors/beta", noKey, 200)
	send("PUT", "models/model@beta", strings.Replace(runtimeModelBody, "true", "false", 1), 200)
	send("PUT", "models/model@beta", strings.Replace(strings.Replace(runtimeModelBody, "true", "false", 1), "2", "3", 1), 200)
	send("DELETE", "vendors/beta", "", 409)
	send("DELETE", "models/model@beta", "", 200)
	send("DELETE", "vendors/beta", "", 200)
	require.Empty(t, h.operator.current.Models)
	require.Empty(t, h.snapshot().catalog)
	send("DELETE", "vendors/beta", "", 404)
}

func TestRuntimeConcurrentEdits(t *testing.T) {
	h := managementFixture(t, func(string, string, any, any) error { return nil })
	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			done <- runtimeRequest(h, "PUT", "/internal/vendors/beta", "v1", runtimeSecret, runtimeVendorBody).Code
		}()
	}
	require.ElementsMatch(t, []int{200, 412}, []int{<-done, <-done})
}

func TestRuntimeDefaults(t *testing.T) {
	t.Setenv("TEETLS_RUNTIME", "")
	t.Setenv(AdminEnv, runtimeSecret)
	cfg := &Config{}
	require.NoError(t, BootRuntime(cfg))
	require.Nil(t, cfg.operator)
	t.Setenv("TEETLS_RUNTIME", "1")
	t.Setenv(AdminEnv, "")
	require.Error(t, BootRuntime(cfg))
}

func TestRuntimePriceFailureIsLocal(t *testing.T) {
	var ops []string
	fail := false
	h := managementFixture(t, func(socket, op string, in, out any) error {
		ops = append(ops, op)
		if fail && op == "price" {
			return errInvalidRuntime
		}
		return nil
	})
	a := h.operator
	send := func(path, body string, code int) {
		t.Helper()
		r := runtimeRequest(h, "PUT", "/internal/"+path, a.current.Version, runtimeSecret, body)
		require.Equal(t, code, r.Code)
	}
	send("vendors/beta", runtimeVendorBody, 200)
	send("models/model@beta", runtimeModelBody, 200)
	oldRevision := h.snapshot().shell.config.revision
	oldETag := a.current.Version
	oldShell := h.snapshot().shell
	ops = nil
	price := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":3`, 1)
	send("models/model@beta?dry_run=true", price, 200)
	require.Equal(t, oldETag, a.current.Version)
	require.Empty(t, ops)
	send("models/model@beta", strings.Replace(price, "true", "false", 1), 409)
	fail = true
	send("models/model@beta", price, 503)
	require.Equal(t, []string{"price"}, ops)
	require.NotEqual(t, oldETag, a.current.Version)
	require.Equal(t, 2.0, a.current.Models["model@beta"].Pricing.Ratio)
	require.Equal(t, 3.0, a.unconfirmed["model@beta"].Ratio)
	get := runtimeRequest(h, "GET", "/internal/config", "", runtimeSecret, "")
	require.Contains(t, get.Body.String(), "unconfirmed_prices")
	require.Equal(t, 412, runtimeRequest(h, "PUT", "/internal/models/model@beta", oldETag, runtimeSecret, price).Code)
	fail = false
	send("models/model@beta", runtimeModelBody, 200)
	require.Empty(t, a.unconfirmed)
	send("models/model@beta", price, 200)
	require.Equal(t, 3.0, a.current.Models["model@beta"].Pricing.Ratio)
	require.Equal(t, []string{"price", "price", "price"}, ops)
	require.Same(t, oldShell, h.snapshot().shell)
	require.Equal(t, oldRevision, h.snapshot().shell.config.revision)
}

func TestRuntimeNoRelayForKeysOrVisibility(t *testing.T) {
	var writes int
	h := managementFixture(t, func(socket, op string, in, out any) error {
		if socket == configureSocket {
			writes++
		}
		return nil
	})
	send := func(path, body string) {
		t.Helper()
		require.Equal(t, 200, runtimeRequest(h, "PUT", "/internal/"+path, h.operator.current.Version, runtimeSecret, body).Code)
	}
	send("vendors/beta", runtimeVendorBody)
	send("models/model@beta", runtimeModelBody)
	require.Equal(t, 1, writes)
	send("vendors/beta", strings.Replace(runtimeVendorBody, "synthetic-beta-key", "replacement-beta-key", 1))
	send("vendors/beta", strings.Replace(runtimeVendorBody, "true", "false", 1))
	send("vendors/beta", runtimeVendorBody)
	send("models/model@beta", strings.Replace(runtimeModelBody, "true", "false", 1))
	routes, err := h.operator.current.RelayRoutes()
	require.NoError(t, err)
	require.Contains(t, routes["beta"].Models, "model@beta")
	require.Empty(t, h.snapshot().catalog)
	send("models/model@beta", runtimeModelBody)
	require.Equal(t, 1, writes)
}

func TestRuntimeRecovery(t *testing.T) {
	for _, failure := range []string{"prepare", "apply", "commit", "lost_reply"} {
		t.Run(failure, func(t *testing.T) {
			var version string
			var ops []string
			h := managementFixture(t, func(socket, op string, in, out any) error {
				ops = append(ops, op)
				if op == "runtime/prepare" {
					version = in.(routeUpdate).Config.Version
				}
				if op == "runtime/status" && failure == "lost_reply" {
					*out.(*string) = version
				}
				if op == "runtime/"+failure || op == failure || failure == "lost_reply" && op == "runtime/commit" {
					return errInvalidRuntime
				}
				return nil
			})
			h.operator.current.Vendors["beta"] = RuntimeVendor{"beta", "https://beta.test", "bearer", true}
			result := runtimeRequest(h, "PUT", "/internal/models/model@beta", "v1", runtimeSecret, runtimeModelBody)
			if failure == "lost_reply" {
				require.Equal(t, 200, result.Code)
				require.Equal(t, version, h.operator.current.Version)
				return
			}
			if failure == "apply" {
				require.Equal(t, 503, result.Code)
				require.JSONEq(t, `{"error":"catalog_update_failed","catalog_repair_pending":true}`, result.Body.String())
			} else {
				require.Equal(t, 422, result.Code)
			}
			require.Equal(t, "v1", h.operator.current.Version)
			require.Empty(t, h.snapshot().catalog)
			if failure == "commit" {
				require.Equal(t, []string{"runtime/prepare", "apply", "runtime/commit", "runtime/abort", "runtime/status", "apply"}, ops)
			}
			if failure == "apply" {
				require.Equal(t, []string{"runtime/prepare", "apply", "runtime/abort", "apply"}, ops)
			}
		})
	}
}

func TestRuntimeCatalogRepairRetry(t *testing.T) {
	var writes int
	h := managementFixture(t, func(socket, op string, in, out any) error {
		if op == "apply" {
			writes++
			update := in.(RelayUpdate)
			require.Empty(t, update.NewAlias)
			if writes == 1 {
				require.Equal(t, "replacement", update.Models["model@beta"].Upstream)
			} else {
				require.Equal(t, "model", update.Models["model@beta"].Upstream)
			}
			if writes <= 3 {
				return errors.New("relay unavailable")
			}
		}
		return nil
	})
	h.operator.current.Vendors["beta"] = RuntimeVendor{"beta", "https://beta.test", "bearer", true}
	var model RuntimeModel
	require.NoError(t, json.Unmarshal([]byte(runtimeModelBody), &model))
	h.operator.current.Models["model@beta"] = model
	edit := func(body string) int {
		return runtimeRequest(h, "PUT", "/internal/models/model@beta", "v1", runtimeSecret, body).Code
	}
	require.Equal(t, 503, edit(strings.Replace(runtimeModelBody, `"model"`, `"replacement"`, 1)))
	require.True(t, h.operator.catalogDirty)
	require.Equal(t, 503, edit(runtimeModelBody))
	require.Equal(t, 200, edit(runtimeModelBody))
	require.False(t, h.operator.catalogDirty)
	require.Equal(t, 4, writes)
}

func TestRuntimeBaselinePricePending(t *testing.T) {
	var ops []string
	fail := true
	h := managementFixture(t, func(socket, op string, in, out any) error {
		ops = append(ops, op)
		if op == "price" && fail {
			return errors.New("no readback")
		}
		if op == "reset" {
			*out.(*bool) = false
		}
		return nil
	})
	a := h.operator
	a.current.Vendors["beta"] = RuntimeVendor{"beta", "https://beta.test", "bearer", true}
	var model RuntimeModel
	require.NoError(t, json.Unmarshal([]byte(runtimeModelBody), &model))
	a.current.Models["model@beta"] = model
	require.NoError(t, a.stage("sock", routeUpdate{Config: a.current}, "reset"))
	require.Contains(t, a.unconfirmed, "model@beta")
	changed := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":4`, 1)
	require.Equal(t, 503, runtimeRequest(h, "PUT", "/internal/models/model@beta", "v1", runtimeSecret, changed).Code)
	get := func() string {
		return runtimeRequest(h, "GET", "/internal/config", "", runtimeSecret, "").Body.String()
	}
	require.Contains(t, get(), `"unverified_baseline":{"model@beta":true}`)
	require.Equal(t, 2.0, a.current.Models["model@beta"].Pricing.Ratio)
	require.Equal(t, 4.0, a.unconfirmed["model@beta"].Ratio)
	fail = false
	require.Equal(t, 200, runtimeRequest(h, "PUT", "/internal/models/model@beta", a.current.Version, runtimeSecret, runtimeModelBody).Code)
	require.NotContains(t, get(), "unverified_baseline")
	require.Empty(t, a.unconfirmed)
	require.Equal(t, []string{"reset", "runtime/commit", "price", "price"}, ops)
}

func TestRuntimeEgressRestart(t *testing.T) {
	t.Setenv("TEETLS_RUNTIME", "1")
	t.Setenv("TEETLS_UPSTREAM_ONE_KEY", "test-one")
	t.Setenv("TEETLS_UPSTREAM_TWO_KEY", "test-two")
	e := managedEgress(t)
	dir, err := os.MkdirTemp("/tmp", "rt-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	e.config.Socket = dir + "/control.sock"
	e.config.Listen = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	defer func() { cancel(); require.NoError(t, <-done) }()
	var base map[string]RuntimeVendor
	require.Eventually(t, func() bool { return socketCall(e.config.Socket, "runtime/base", routeUpdate{}, &base) == nil }, 3*time.Second, 10*time.Millisecond)
	require.Len(t, base, 2)
	h := managementFixture(t, socketCall)
	h.shell.config.Socket = e.config.Socket
	h.snapshot().shell.config.revision = "previous-generation"
	watchdog, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	h.WatchRuntime(watchdog, stop)
	require.ErrorIs(t, watchdog.Err(), context.Canceled)
}

func TestRuntimeAdmissionChanges(t *testing.T) {
	c := RuntimeConfig{Vendors: map[string]RuntimeVendor{"a": {Enabled: true}, "b": {Enabled: true}, "c": {Enabled: true}}, Models: map[string]RuntimeModel{"m": {Channel: "a", Enabled: true}, "n": {Channel: "b"}}}
	u := routeUpdate{Previous: "old", Config: c.clone(), KeyChannel: "c"}
	u.Config.Models["n"] = RuntimeModel{Channel: "b", Enabled: true}
	e := &Egress{config: &Config{grants: c.grants()}, required: u.bindRoutes(&Config{}, &Config{revision: "old"}, c)}
	s := &activeRoutes{allowed: map[string]bool{"c": true}}
	require.Error(t, e.checkAdmission(s))
	s.allowed["b"] = true
	require.NoError(t, e.checkAdmission(s))
	delete(s.allowed, "c")
	require.Error(t, e.checkAdmission(s))
	u.Config.Models["m"] = RuntimeModel{Channel: "a", Enabled: true, Capabilities: []string{"tools"}}
	require.True(t, u.bindRoutes(&Config{}, &Config{revision: "old"}, c)["a"])
}

func TestExactBill(t *testing.T) {
	body := []byte(`{"success":true,"data":{"items":[{"request_id":"abc","quota":480}]}}`)
	require.False(t, billed(body, "abc", 48))
	require.False(t, billed(body, "ab", 480))
	require.True(t, billed(body, "abc", 480))
}

func TestRuntimeUnknownCommitRepairsBeforeNextEdit(t *testing.T) {
	var ops []string
	lost := false
	h := managementFixture(t, func(socket, op string, in, out any) error {
		ops = append(ops, op)
		if lost && (op == "runtime/commit" || op == "runtime/status") {
			return errors.New("unreachable")
		}
		return nil
	})
	edit := func(path, body string, status int) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, status, w.Code)
	}
	edit("vendors/beta", runtimeVendorBody, 200)
	old := h.operator.current.Version
	lost = true
	edit("models/model@beta", runtimeModelBody, 503)
	require.Equal(t, old, h.operator.current.Version)
	require.True(t, h.operator.catalogDirty)
	lost = false
	ops = nil
	orig := h.operator.call
	h.operator.call = func(socket, op string, in, out any) error {
		if op == "apply" {
			repair := in.(RelayUpdate)
			require.Equal(t, old, repair.Version)
			require.Empty(t, repair.Models)
			require.Empty(t, repair.NewAlias)
		}
		return orig(socket, op, in, out)
	}
	edit("vendors/beta", runtimeVendorBody, 200)
	require.Equal(t, []string{"runtime/prepare", "apply", "runtime/commit"}, ops)
	require.False(t, h.operator.catalogDirty)
}

func TestRuntimePendingPricesArePerAlias(t *testing.T) {
	fail := true
	h := managementFixture(t, func(socket, op string, in, out any) error {
		if fail && op == "price" {
			return errors.New("unconfirmed")
		}
		return nil
	})
	send := func(method, path, body string, want int) {
		t.Helper()
		r := runtimeRequest(h, method, "/internal/"+path, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, want, r.Code)
	}
	pending := func(want ...string) {
		t.Helper()
		w := runtimeRequest(h, "GET", "/internal/config", "", runtimeSecret, "")
		require.Equal(t, 200, w.Code)
		var got struct {
			Prices map[string]RuntimePrice `json:"unconfirmed_prices"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.Len(t, got.Prices, len(want))
		for _, alias := range want {
			require.Equal(t, 4.0, got.Prices[alias].Ratio)
		}
	}
	send("PUT", "vendors/beta", runtimeVendorBody, 200)
	price := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":4`, 1)
	for _, alias := range []string{"a@beta", "b@beta"} {
		send("PUT", "models/"+alias, runtimeModelBody, 200)
		send("PUT", "models/"+alias, price, 503)
	}
	pending("a@beta", "b@beta")
	fail = false
	send("PUT", "models/a@beta", price, 200)
	pending("b@beta")
	send("PUT", "models/b@beta", strings.Replace(runtimeModelBody, "true", "false", 1), 200)
	pending("b@beta")
	send("DELETE", "models/b@beta", "", 200)
	pending()
}

func TestRuntimeRejectToolChoiceAlone(t *testing.T) {
	h := managementFixture(t, func(socket, op string, in, out any) error { t.Fatalf("unexpected %s", op); return nil })
	h.operator.current.Vendors["beta"] = RuntimeVendor{"beta", "https://beta.test", "bearer", true}
	bad := strings.TrimSuffix(runtimeModelBody, "}") + `,"capabilities":["tool_choice"]}`
	for _, query := range []string{"", "?dry_run=true"} {
		require.Equal(t, 400, runtimeRequest(h, "PUT", "/internal/models/m@beta"+query, "v1", runtimeSecret, bad).Code)
	}
}

func TestManagedModelNames(t *testing.T) {
	for _, tc := range []struct {
		alias, wire string
		valid       bool
	}{
		{strings.Repeat("x", 126) + "@a", "wire", true},
		{strings.Repeat("x", 127) + "@a", "wire", false},
		{"chat@a", "org/chat@v2", true}, {"chat@a", strings.Repeat("x", 255), true},
		{"chat@a", strings.Repeat("x", 256), false}, {"chat..v2@a", "wire", false},
		{"chat//v2@a", "wire", false}, {"Other@a", "wire", false},
	} {
		path := chatProfile(t, strings.NewReplacer("chat@a", tc.alias, "wire-a", tc.wire).Replace(chatFile))
		_, err := CheckProfile(path)
		require.Equal(t, tc.valid, err == nil, tc.alias)
		var m RuntimeModel
		require.NoError(t, json.Unmarshal([]byte(runtimeModelBody), &m))
		m.Channel = "one"
		c := RuntimeConfig{Vendors: map[string]RuntimeVendor{"one": {"a", "https://a.example", "bearer", true}}, Models: map[string]RuntimeModel{"other@a": m}}
		m.Upstream = tc.wire
		c.Models[tc.alias] = m
		_, err = c.RuntimeRoutes()
		require.Equal(t, tc.valid, err == nil, tc.alias)
	}
}

func TestRuntimeRejectBeforeWrite(t *testing.T) {
	h := managementFixture(t, func(socket, op string, in, out any) error {
		t.Fatalf("unexpected control call %s", op)
		return nil
	})
	h.operator.current.Vendors["beta"] = RuntimeVendor{"beta", "https://beta.test", "bearer", true}
	var m RuntimeModel
	require.NoError(t, json.Unmarshal([]byte(runtimeModelBody), &m))
	m.Upstream = "next@beta"
	h.operator.current.Models["live@beta"] = m
	for _, tc := range []struct {
		path, body, reason string
		status             int
	}{
		{"models/next@beta", runtimeModelBody, "model_mapping_conflict", 400},
		{"models/next@beta", strings.Replace(runtimeModelBody, "true", "false", 1), "model_mapping_conflict", 400},
		{"models/next@beta", strings.Replace(runtimeModelBody, `"model"`, `"live@beta"`, 1), "model_mapping_conflict", 400},
		{"models/" + strings.Repeat("a", 124) + "@beta", runtimeModelBody, "model_alias_too_long", 400},
		{"vendors/beta", strings.Replace(runtimeVendorBody, "synthetic-beta-key", "sensitive", 1), "invalid_api_key_format", 422},
	} {
		for _, q := range []string{"", "?dry_run=true"} {
			w := runtimeRequest(h, "PUT", "/internal/"+tc.path+q, "v1", runtimeSecret, tc.body)
			require.Equal(t, tc.status, w.Code)
			require.JSONEq(t, `{"error":"`+tc.reason+`"}`, w.Body.String())
			require.Equal(t, "v1", h.operator.current.Version)
		}
	}
	path := chatProfile(t, strings.Replace(chatFile, `"wire-a"`, `"later@a","later@a":"wire"`, 1))
	_, err := CheckProfile(path)
	require.ErrorIs(t, err, errMappingConflict)
	// An identical name in another channel cannot extend the mapping.
	_, err = CheckProfile(chatProfile(t, strings.Replace(chatFile, "wire-a", "other@a", 1)))
	require.NoError(t, err)
}

func TestRuntimeStatusAndBoundedRecovery(t *testing.T) {
	unreachable := true
	revision := "live"
	repairs := 0
	h := managementFixture(t, func(socket, op string, in, out any) error {
		switch op {
		case "runtime/status":
			if unreachable {
				return errors.New("temporary socket error")
			}
			*out.(*string) = revision
		case "apply":
			repairs++
			return errors.New("unavailable")
		default:
			t.Fatalf("unexpected %s", op)
		}
		return nil
	})
	h.snapshot().shell.config.revision = "live"
	a := h.operator
	a.catalogDirty, a.repairsLeft = true, 3
	require.False(t, h.runtimeLost())
	require.Zero(t, repairs)
	unreachable = false
	for range 5 {
		require.False(t, h.runtimeLost())
	}
	require.Equal(t, 3, repairs)
	require.Contains(t, runtimeRequest(h, "GET", "/internal/config", "", runtimeSecret, "").Body.String(), `"catalog_repair_pending":true`)
	revision = "newer"
	a.repairsLeft = 3
	require.True(t, h.runtimeLost())
	require.Equal(t, 3, repairs)
}

func TestRuntimeRepairBeforePriceConfirmation(t *testing.T) {
	var ops []string
	h := managementFixture(t, func(socket, op string, in, out any) error {
		ops = append(ops, op)
		if op == "runtime/status" {
			*out.(*string) = "live"
		}
		return nil
	})
	h.snapshot().shell.config.revision = "live"
	a := h.operator
	a.current.Vendors["beta"] = RuntimeVendor{"beta", "https://beta.test", "bearer", true}
	var m RuntimeModel
	require.NoError(t, json.Unmarshal([]byte(runtimeModelBody), &m))
	a.current.Models["live@beta"] = m
	a.unconfirmed = map[string]RuntimePrice{"live@beta": m.Pricing}
	a.catalogDirty = true
	w := runtimeRequest(h, "PUT", "/internal/models/live@beta", "v1", runtimeSecret, runtimeModelBody)
	require.Equal(t, 200, w.Code)
	require.Equal(t, []string{"runtime/status", "apply", "price"}, ops)
	require.Empty(t, a.unconfirmed)
	require.False(t, a.catalogDirty)
}

func TestRuntimeMoveModel(t *testing.T) {
	h := managementFixture(t, func(string, string, any, any) error { return nil })
	put := func(path, body string) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	put("vendors/beta", runtimeVendorBody)
	put("vendors/other", strings.Replace(runtimeVendorBody, "beta.test", "other.test", 1))
	put("models/model@beta", runtimeModelBody)
	require.Equal(t, "beta", h.snapshot().catalog["model@beta"].vendor)
	put("models/model@beta", strings.Replace(runtimeModelBody, "beta", "other", 1))
	require.Equal(t, "other", h.snapshot().catalog["model@beta"].vendor)
}

func TestRuntimeVersionsAreScopedToActiveRoutes(t *testing.T) {
	h := managementFixture(t, func(string, string, any, any) error { return nil })
	put := func(path, body string) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	put("vendors/beta", runtimeVendorBody)
	put("models/a@beta", runtimeModelBody)
	put("models/b@beta", runtimeModelBody)
	before := h.snapshot()
	version := func(alias string) string { return h.snapshot().shell.config.routeVersion(alias) }
	a, b := version("a@beta"), version("b@beta")
	put("models/b@beta", strings.Replace(runtimeModelBody, `"model"`, `"another"`, 1))
	require.Equal(t, a, version("a@beta"))
	require.NotEqual(t, b, version("b@beta"))
	require.Equal(t, "model", before.shell.config.Vendors["beta"].Models["b@beta"])
	put("models/b@beta", strings.Replace(runtimeModelBody, "true", "false", 1))
	require.Contains(t, before.catalog, "b@beta")
	require.NotContains(t, h.snapshot().catalog, "b@beta")
	put("models/b@beta", runtimeModelBody)
	require.NotEqual(t, b, version("b@beta"))
	require.Equal(t, a, version("a@beta"))
	b = version("b@beta")
	put("vendors/beta", strings.Replace(runtimeVendorBody, "synthetic-beta-key", "rotated-beta-key", 1))
	require.NotEqual(t, a, version("a@beta"))
	require.NotEqual(t, b, version("b@beta"))
}
