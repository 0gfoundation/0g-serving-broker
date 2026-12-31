package teetls

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const tierExample = `"tiers":[{"max_in":32000,"in":"1","out":"1"},{"max_in":128000,"in":"3/2","out":"2"},{"max_in":0,"in":"2","out":"5/2"}]`

func TestChatTariffs(t *testing.T) {
	for _, tc := range []struct {
		fields, tags string
		read, write  float64
	}{
		{"", "", 0, 0},
		{`"cache_divisor":0`, "", 0, 0},
		{`"cache_divisor":30`, "cache:30", 1.0 / 30, 0},
		{`"cache_divisor":9007199254740993`, "cache:9007199254740993", 1.1102230246251564e-16, 0},
		{`"cache_read":"9007199254740992/9007199254740993"`, "cacher:9007199254740992/9007199254740993", 0.9999999999999999, 0},
		{`"cache_read":"2/3"`, "cacher:2/3", 2.0 / 3, 0},
		{`"cache_read":"16/95"`, "cache:5,cacher:16/95", 16.0 / 95, 0},
		{`"cache_read":"299/2995","cache_write":"5/4","cache_write_1h":"2/1",` + tierExample, "cache:10,cacher:299/2995,cachew:5/4,cachew1h:2/1,tiers:32000=1:1;128000=3/2:2;0=2:5/2", 299.0 / 2995, 1.25},
	} {
		var p ChatPricing
		require.NoError(t, json.Unmarshal([]byte("{"+tc.fields+"}"), &p))
		got, err := p.Tariff(nil)
		require.NoError(t, err)
		require.Equal(t, ChatTariff{tc.tags, tc.read, tc.write}, got)
	}
}

func TestRuntimeTariffEdits(t *testing.T) {
	var attempts []RuntimePrice
	fail := false
	h := managementFixture(t, func(_ string, op string, in, out any) error {
		if op == "price" {
			c := in.(RuntimeConfig)
			require.Len(t, c.Models, 1)
			attempts = append(attempts, c.Models["model@beta"].Pricing)
			if fail {
				return errInvalidRuntime
			}
		}
		return nil
	})
	a := h.operator
	put := func(path, body string, status int) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, a.current.Version, runtimeSecret, body)
		require.Equal(t, status, w.Code, body)
	}
	const path = "models/model@beta"
	with := func(fields string) string {
		return strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":2,`+fields, 1)
	}
	put("vendors/beta", runtimeVendorBody, 200)
	put(path, with(`"cache_divisor":5`), 200)
	version := a.current.Version
	for _, bad := range []string{
		`"cache_read":""`, `"cache_read":null`, `"cache_divisor":null`, `"cache_write":""`, `"cache_write_1h":null`, `"tiers":null`,
		`"cache_divisor":5,"cache_divi\u017for":0`, `"tier\u017f":null`,
		`"cache_divisor":1`, `"cache_divisor":-1`, `"cache_divisor":2.5`, `"cache_divisor":0,"cache_read":"1/2"`,
		`"cache_read":"0/2"`, `"cache_read":"3/2"`, `"cache_read":"1/2,cap:tools"`, `"cache_read":"1/0"`,
		`"cache_write":"1001/999"`, `"cache_write":"1/1"`, `"cache_write":"100/1"`, `"cache_write_1h":"2/1"`,
		`"cache_write":"5/4","cache_write_1h":"1/2"`, `"cache_read":"1/2","CACHE_READ":"1/3"`,
		`"tags":"tiers:0=5:5"`, `"tiers":[]`, `"tiers":[{"max_in":0,"in":"1","out":"1"}]`,
		strings.Replace(tierExample, `"max_in":0,`, "", 1), strings.Replace(tierExample, "128000", "32000", 1),
		strings.Replace(tierExample, "128000", "100000001", 1),
		strings.Replace(tierExample, "32000", "0", 1), strings.Replace(tierExample, `"max_in":0`, `"max_in":999999`, 1),
		strings.Replace(tierExample, "3/2", "1/2", 1), strings.Replace(tierExample, "5/2", "100", 1),
		strings.Replace(tierExample, "5/2", "2;0=3:4", 1), strings.Replace(tierExample, "5/2", "9223372036854775808", 1),
	} {
		put(path+"?dry_run=true", with(bad), 400)
		put(path, with(bad), 400)
	}
	tiered := with(`"cache_read":"16/95",` + tierExample)
	put(path+"?dry_run=true", tiered, 200)
	require.Equal(t, version, a.current.Version)
	require.Empty(t, attempts)
	fail = true
	put(path, tiered, 503)
	require.Equal(t, int64(5), *a.current.Models["model@beta"].Pricing.CacheDivisor)
	require.Equal(t, attempts[0], a.unconfirmed["model@beta"].RuntimePrice)
	require.Len(t, attempts[0].Tiers, 3)
	fail = false
	put(path, tiered, 200)
	require.Empty(t, a.unconfirmed)
	put(path, strings.Replace(tiered, "32000", "33000", 1), 200)
	require.Equal(t, int64(33000), *attempts[2].Tiers[0].MaxIn)
	put(path+"?confirm_price_removal=true", runtimeModelBody, 200)
	require.Equal(t, ChatPricing{}, attempts[3].ChatPricing)
	limit := with(strings.Replace(tierExample, "128000", "100000000", 1))
	put(path+"?dry_run=true", limit, 200)
	put(path, limit, 200)
	require.Equal(t, int64(100000000), *attempts[4].Tiers[1].MaxIn)
}

func TestLegacyPricingVisibilityEdit(t *testing.T) {
	h := managementFixture(t, func(string, string, any, any) error { return nil })
	put := func(path, body string) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	put("vendors/beta", runtimeVendorBody)
	put("models/model@beta", strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":2,"cache_divisor":0`, 1))
	put("models/model@beta", strings.Replace(runtimeModelBody, "true", "false", 1))
	require.False(t, h.operator.current.Models["model@beta"].Enabled)
}

func TestTariffTagLength(t *testing.T) {
	p := ChatPricing{CacheRead: "299/2995", CacheWrite: "5/4", CacheWrite1h: "2/1"}
	for i := 1; i <= 8; i++ {
		v := int64(i%8) * 10000000
		p.Tiers = append(p.Tiers, PriceTier{&v, "999/998", "999/998"})
	}
	_, err := p.Tariff([]string{"tools", "tool_choice", "response_format"})
	require.ErrorContains(t, err, "255")
}

func TestRuntimeBaselineTariffs(t *testing.T) {
	const alias = "ernie-5.5-flash-preview@baidu"
	var c RuntimeConfig
	cfg := &Config{Vendors: map[string]Vendor{"baidu": {Models: map[string]string{alias: "ernie"}}}, ChatModels: map[string]map[string]string{}}
	require.NoError(t, c.loadBaseline(cfg, "deploy/profiles/staging/pricing.json"))
	m := c.Models[alias]
	require.Equal(t, "299/2995", m.Pricing.CacheRead)
	require.Equal(t, 0.14975, m.Pricing.Ratio)
	require.Equal(t, 3.99933222037, *m.Pricing.Completion)
}

// ModelRatio can already be visible when the metadata PUT stalls. Exercise
// reads in that window, after a failed write, and across a successful retry.
func TestRuntimeQuoteIsOneTariff(t *testing.T) {
	const path = "/internal/models/model@beta"
	const newTags = "cache:10,tiers:32000=1:1;128000=3/2:2;0=2:5/2"
	old := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":1,"cache_divisor":5`, 1)
	target := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":2,"cache_divisor":10,`+tierExample, 1)
	entered, resume := make(chan struct{}), make(chan struct{})
	first := true
	h := managementFixture(t, func(_ string, op string, in, out any) error {
		if op == "price" && first {
			first = false
			close(entered)
			<-resume
			return errInvalidRuntime
		}
		return nil
	})
	put := func(path, body string) int {
		return runtimeRequest(h, "PUT", path, h.operator.current.Version, runtimeSecret, body).Code
	}
	require.Equal(t, 200, put("/internal/vendors/beta", runtimeVendorBody))
	require.Equal(t, 200, put(path, old))
	const source = `{"success":true,"group_ratio":{"teetls":1},"data":[{"model_name":"model@beta","model_ratio":%d,"completion_ratio":%d,"tags":%q,"quota_type":0,"enable_groups":["teetls"],"supported_endpoint_types":["openai"]}]}`
	invalid := strings.Replace(source, `"teetls":1`, `"teetls":2`, 1)
	_, err := h.filter("/api/pricing", []byte(fmt.Sprintf(invalid, 1, 3, "cache:5")), "", nil)
	require.Error(t, err)
	check := func(ratio, completion int, tags string, want int, wantTags string) {
		t.Helper()
		raw := fmt.Sprintf(source, ratio, completion, tags)
		view, err := h.filter("/api/pricing", []byte(raw), "", nil)
		require.NoError(t, err)
		rows := view.(map[string]any)["data"].([]fields)
		require.Len(t, rows, 1)
		require.Equal(t, fmt.Sprint(want), string(rows[0]["model_ratio"]))
		require.Equal(t, "3", string(rows[0]["completion_ratio"]))
		require.Equal(t, wantTags, str(rows[0]["tags"]))
	}
	done := make(chan int, 1)
	go func() { done <- put(path, target) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no price edit")
	}
	func() {
		defer close(resume)
		check(2, 3, "cache:5", 1, "cache:5")
		check(2, 3, newTags, 1, "cache:5")
	}()
	require.Equal(t, 503, <-done)
	check(2, 3, "cache:5", 1, "cache:5")
	check(1, 3, newTags, 1, "cache:5")
	check(2, 4, newTags, 1, "cache:5")
	check(2, 3, newTags, 2, newTags) // lost ACK of a complete write
	require.Equal(t, 200, put(path, target))
	check(2, 3, "cache:5", 2, newTags) // stale read returns after commit
	require.Equal(t, 200, put(path+"?confirm_price_removal=true", runtimeModelBody))
	check(2, 3, newTags, 2, "")
}

func TestRuntimeQuoteIsolation(t *testing.T) {
	fail := true
	h := managementFixture(t, func(_ string, op string, in, out any) error {
		if op == "reset" {
			*out.(*map[string]bool) = map[string]bool{} // public readback unavailable on startup
		}
		if op == "price" && fail {
			return errInvalidRuntime
		}
		return nil
	})
	a := h.operator
	put := func(path, body string, status int) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, a.current.Version, runtimeSecret, body)
		require.Equal(t, status, w.Code)
	}
	put("vendors/beta", runtimeVendorBody, 200)
	put("models/x@beta", runtimeModelBody, 200)
	put("models/y@beta", runtimeModelBody, 200)
	const source = `{"success":true,"group_ratio":{"teetls":1},"data":[
		{"model_name":"x@beta","model_ratio":2,"completion_ratio":3,"quota_type":0,"enable_groups":["teetls"],"supported_endpoint_types":["openai"]},
		{"model_name":"y@beta","model_ratio":2,"completion_ratio":3,"quota_type":0,"enable_groups":["teetls"],"supported_endpoint_types":["openai"]}]}`
	check := func(replace string, want ...string) {
		t.Helper()
		raw := strings.Replace(source, `"completion_ratio":3,"quota_type":0`, replace, 1)
		view, err := h.filter("/api/pricing", []byte(raw), "", nil)
		require.NoError(t, err)
		var names []string
		for _, row := range view.(map[string]any)["data"].([]fields) {
			names = append(names, str(row["model_name"]))
		}
		require.Equal(t, want, names)
	}
	check(`"completion_ratio":3,"quota_type":1`, "y@beta")
	check(`"completion_ratio":3,"quota_type":0,"billing_mode":"tiered_expr"`, "y@beta")

	require.NoError(t, a.resetCatalog(a.current))
	live := h.snapshot()
	h.publishCatalog(live.shell, live.catalog)
	const baseline = `"completion_ratio":3,"quota_type":0`
	const mismatch = `"completion_ratio":6,"quota_type":0`
	const target = `"completion_ratio":6,"quota_type":0,"tags":"cache:5"`
	check(mismatch, "y@beta")
	require.NotContains(t, h.snapshot().unverified, "y@beta")
	body := strings.Replace(runtimeModelBody, `"completion":3`, `"completion":6,"cache_divisor":5`, 1)
	put("models/x@beta", body, 503)
	check(baseline, "x@beta", "y@beta")
	check(mismatch, "y@beta")
	check(target, "x@beta", "y@beta")

	// A reader that started before confirmation must keep both old maps.
	held := h.snapshot()
	fail = false
	put("models/x@beta", body, 200)
	require.Contains(t, held.pending, "x@beta")
	require.True(t, held.unverified["x@beta"])
	require.NotContains(t, h.snapshot().pending, "x@beta")
	require.NotContains(t, h.snapshot().unverified, "x@beta")
	check(mismatch, "x@beta", "y@beta")
}

func TestStaticManagedQuoteSurvivesMissingTags(t *testing.T) {
	const profile = "deploy/profiles/staging/"
	cfg, err := CheckProfile(profile + "line.json")
	require.NoError(t, err)
	t.Setenv("TEETLS_INTERNAL_DIR", t.TempDir())
	t.Setenv(cfg.Line.TokenEnv, "test-line")
	t.Setenv(cfg.Line.AdminEnv, "test-read")
	t.Setenv(cfg.Line.AccessEnv, lineSecret)
	t.Setenv(cfg.Line.ReadEnv, runtimeSecret)
	_, err = buildLine(t.Context(), cfg, nil, profile+"missing.json")
	require.ErrorIs(t, err, os.ErrNotExist)
	h, err := buildLine(t.Context(), cfg, nil, profile+"pricing.json")
	require.NoError(t, err)
	require.Nil(t, h.operator)

	// A partial relay response may have the right alias and no tags.
	const raw = `{"success":true,"group_ratio":{"teetls":1},"data":[{
		"model_name":"deepseek-v4-pro@bytedance","quota_type":0,"model_ratio":0.6601,"completion_ratio":3,
		"enable_groups":["teetls"],"supported_endpoint_types":["openai"]}]}`
	view, err := h.filter("/api/pricing", []byte(raw), "", nil)
	require.NoError(t, err)
	rows := view.(map[string]any)["data"].([]fields)
	require.Len(t, rows, 1)
	require.Equal(t, "cap:response_format,cap:tools,cache:30", str(rows[0]["tags"]))
	require.Equal(t, "0.6601", string(rows[0]["model_ratio"]))
	require.Equal(t, "3", string(rows[0]["completion_ratio"]))
	_, err = h.filter("/api/pricing", []byte(strings.Replace(raw, `"teetls":1`, `"teetls":2`, 1)), "", nil)
	require.Error(t, err)
}

func TestUnconfirmedLastTagRemoval(t *testing.T) {
	for _, verified := range []bool{true, false} {
		t.Run(fmt.Sprintf("verified=%t", verified), func(t *testing.T) {
			fail := true
			h := managementFixture(t, func(_ string, op string, in, out any) error {
				if op == "reset" {
					*out.(*map[string]bool) = map[string]bool{"model@beta": verified}
				}
				if op == "price" && fail {
					return errInvalidRuntime // Configure unreachable before any write
				}
				return nil
			})
			a := h.operator
			put := func(path, body string, status int) {
				t.Helper()
				w := runtimeRequest(h, "PUT", "/internal/"+path, a.current.Version, runtimeSecret, body)
				require.Equal(t, status, w.Code)
			}
			const path = "models/model@beta"
			put("vendors/beta", runtimeVendorBody, 200)
			put(path, strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":2,"cache_divisor":5`, 1), 200)
			require.NoError(t, a.resetCatalog(a.current))
			live := h.snapshot()
			h.publishCatalog(live.shell, live.catalog)
			put(path+"?confirm_price_removal=true", runtimeModelBody, 503)
			require.Contains(t, a.unconfirmed, "model@beta")
			check := func(extra string, visible bool, tags string) {
				t.Helper()
				raw := `{"success":true,"group_ratio":{"teetls":1},"data":[{
					"model_name":"model@beta","model_ratio":2,"completion_ratio":3,"quota_type":0,
					"enable_groups":["teetls"],"supported_endpoint_types":["openai"]` + extra + `}]}`
				v, err := h.filter("/api/pricing", []byte(raw), "", nil)
				require.NoError(t, err)
				rows := v.(map[string]any)["data"].([]fields)
				if !visible {
					require.Empty(t, rows)
					return
				}
				require.Len(t, rows, 1)
				require.Equal(t, tags, str(rows[0]["tags"]))
			}
			for _, extra := range []string{"", `,"tags":null`, `,"tags":""`} {
				check(extra, verified, "cache:5")
			}
			check(`,"tags":"cache:5"`, true, "cache:5")
			fail = false
			put(path+"?confirm_price_removal=true", runtimeModelBody, 200)
			require.Empty(t, a.unconfirmed)
			check(`,"tags":"cache:5"`, true, "")
		})
	}
}

func TestRuntimeHourlyWriteOnly(t *testing.T) {
	var attempts []string
	h := managementFixture(t, func(_ string, op string, in, out any) error {
		if op == "price" {
			p := in.(RuntimeConfig).Models["model@beta"].Pricing
			require.Equal(t, "5/4", p.CacheWrite)
			attempts = append(attempts, p.CacheWrite1h)
			if len(attempts) == 1 {
				return errInvalidRuntime
			}
		}
		return nil
	})
	a := h.operator
	put := func(path, body string, status int) {
		t.Helper()
		w := runtimeRequest(h, "PUT", "/internal/"+path, a.current.Version, runtimeSecret, body)
		require.Equal(t, status, w.Code)
	}
	const path = "models/model@beta"
	put("vendors/beta", runtimeVendorBody, 200)
	base := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":2,"cache_write":"5/4"`, 1)
	old := strings.Replace(base, `"ratio":2`, `"ratio":2,"cache_write_1h":"2/1"`, 1)
	next := strings.Replace(old, "2/1", "3/1", 1)
	put(path, old, 200)
	put(path+"?dry_run=true", next, 200)
	require.Empty(t, attempts)
	put(path, next, 503)
	require.Equal(t, "2/1", a.current.Models["model@beta"].Pricing.CacheWrite1h)
	require.Equal(t, "3/1", a.unconfirmed["model@beta"].CacheWrite1h)
	put(path, next, 200)
	require.Empty(t, a.unconfirmed)
	require.Equal(t, "3/1", a.current.Models["model@beta"].Pricing.CacheWrite1h)
	put(path+"?confirm_price_removal=true", base, 200)
	require.Equal(t, []string{"3/1", "3/1", ""}, attempts)
	require.Empty(t, a.current.Models["model@beta"].Pricing.CacheWrite1h)
}

func TestLegacyMixedStaticQuotes(t *testing.T) {
	cfg, err := Load("deploy/line.example.json")
	require.NoError(t, err)
	require.Nil(t, cfg.ChatModels)
	t.Setenv("TEETLS_INTERNAL_DIR", t.TempDir())
	t.Setenv(cfg.Line.TokenEnv, "test-line")
	t.Setenv(cfg.Line.AdminEnv, "test-read")
	t.Setenv(cfg.Line.AccessEnv, lineSecret)
	t.Setenv(cfg.Line.ReadEnv, runtimeSecret)
	path := t.TempDir() + "/pricing.json"
	require.NoError(t, os.WriteFile(path, []byte(`{
		"glm-5.2@aliyun":{"Ratio":1,"Completion":3,"cache_divisor":5,`+tierExample+`},
		"text-embedding-v4@aliyun":{"Ratio":1,"Completion":0},
		"glm-5.2@zhipu":{"Ratio":2,"Completion":2}
	}`), 0600))
	h, err := buildLine(t.Context(), cfg, nil, path)
	require.NoError(t, err)
	const raw = `{"success":true,"group_ratio":{"teetls":1},"data":[
		{"model_name":"glm-5.2@aliyun","quota_type":0,"model_ratio":7,"completion_ratio":1,"enable_groups":["teetls"],"supported_endpoint_types":["openai"]},
		{"model_name":"text-embedding-v4@aliyun","quota_type":0,"model_ratio":8,"completion_ratio":0,"enable_groups":["teetls"],"supported_endpoint_types":["embedding"]},
		{"model_name":"glm-5.2@zhipu","quota_type":0,"model_ratio":9,"completion_ratio":1,"enable_groups":["teetls"],"supported_endpoint_types":["openai"]}]}`
	v, err := h.filter("/api/pricing", []byte(raw), "", nil)
	require.NoError(t, err)
	rows := v.(map[string]any)["data"].([]fields)
	require.Len(t, rows, 3)
	require.Equal(t, "cache:5,tiers:32000=1:1;128000=3/2:2;0=2:5/2", str(rows[0]["tags"]))
	require.Equal(t, "1", string(rows[0]["model_ratio"]))
	require.Equal(t, "3", string(rows[0]["completion_ratio"]))
	require.Equal(t, "8", string(rows[1]["model_ratio"]))
	require.Equal(t, "9", string(rows[2]["model_ratio"]))
}

func TestRuntimePriceEqual(t *testing.T) {
	var a, b RuntimePrice
	legacy := `{"ratio":2,"completion":3}`
	require.NoError(t, json.Unmarshal([]byte(legacy), &a))
	require.NoError(t, json.Unmarshal([]byte(`{"ratio":2,"completion":3,"cache_divisor":0}`), &b))
	require.True(t, a.Equal(b))
	require.NotNil(t, b.CacheDivisor)

	tiered := `{"ratio":2,"completion":3,` + tierExample + `}`
	require.NoError(t, json.Unmarshal([]byte(tiered), &a))
	require.NoError(t, json.Unmarshal([]byte(tiered), &b))
	require.True(t, a.Equal(b))
	*b.Tiers[0].MaxIn++
	require.False(t, a.Equal(b))
}
