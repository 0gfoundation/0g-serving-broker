package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/require"
)

func TestReleaseProfiles(t *testing.T) {
	const root = "../../deploy/profiles"
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	var count int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		count++
		t.Run(entry.Name(), func(t *testing.T) {
			profile := filepath.Join(root, entry.Name())
			p, err := readPlan(filepath.Join(profile, "line.json"), profile, true)
			require.NoError(t, err)
			require.NotEmpty(t, p.Metadata)
			if entry.Name() == "staging" {
				require.NoError(t, checkRelease(filepath.Join(profile, "line.json"), profile))
				require.Equal(t, p.Metadata, p.staticQuotes)
				require.Len(t, p.Channels, 8)
				require.Len(t, p.Metadata, 12)
				aliyun := p.Channels["line-aliyun-dashscope"]
				aliases := []string{
					"deepseek-v4.1-flash@aliyun", "qwen-max@aliyun", "qwen3.6-27b@aliyun",
					"qwen3.6-35b-a3b@aliyun", "qwen-flash-character@aliyun",
				}
				require.ElementsMatch(t, aliases, strings.Split(aliyun.Models, ","))
				var mapping map[string]string
				require.NoError(t, json.Unmarshal([]byte(aliyun.Mapping), &mapping))
				for _, alias := range aliases {
					require.Equal(t, strings.TrimSuffix(alias, "@aliyun"), mapping[alias])
				}
				for name, c := range p.Channels {
					if name == "line-aliyun-dashscope" {
						continue
					}
					require.NotContains(t, c.Models, ",")
				}
			}
			for _, c := range p.Channels {
				require.Empty(t, c.Key)
				require.Contains(t, c.URL, "http://egress:8080/")
			}
		})
	}
	require.Positive(t, count)
}

func TestManagedModelPlan(t *testing.T) {
	cfg, err := teetls.Load("../../deploy/line.example.json")
	require.NoError(t, err)
	const alias = "chat@vendor"
	cfg.Vendors = map[string]teetls.Vendor{"vendor": {
		Auth:   &teetls.UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_VENDOR_KEY"},
		Models: map[string]string{alias: "chat"}, Operations: map[string]string{"/chat/completions": "/chat/completions"},
	}}
	rate := 1.0
	for _, bad := range []modelPlan{{}, {Ratio: &rate}, {Price: &rate, Ratio: &rate}, {Price: &rate, Plugin: "../key"}, {SpeechRatio: &rate}} {
		_, err = buildPlan(cfg, map[string]modelPlan{alias: bad})
		require.Error(t, err)
	}
	pricing := map[string]modelPlan{alias: {Ratio: &rate, Completion: &rate}}
	p, err := buildPlan(cfg, pricing)
	require.NoError(t, err)
	require.Equal(t, 1.0, p.Options["ModelRatio"][alias])
	require.Equal(t, 1.0, p.Options["CompletionRatio"][alias])
	c := p.Channels["line-vendor"]
	require.Empty(t, c.Key)
	require.Equal(t, "http://egress:8080/vendor", c.URL)
	require.JSONEq(t, `{"chat@vendor":"chat"}`, c.Mapping)
	require.JSONEq(t, `{"openai":"/v1/chat/completions"}`, p.Metadata[alias].Endpoints)
	require.Empty(t, p.Metadata[alias].Tags)
	require.Equal(t, "TEETLS_UPSTREAM_VENDOR_KEY", cfg.Vendors["vendor"].Auth.KeyEnv)
	v := cfg.Vendors["vendor"]
	v.Auth = nil
	cfg.Vendors["vendor"] = v
	_, err = buildPlan(cfg, pricing)
	require.Error(t, err)
}

// Both configure check and provision must stop before touching New API.
func TestManagedPlanRejectsAsync(t *testing.T) {
	const profile = "../../deploy/profiles/staging"
	var cfg teetls.Config
	data, err := os.ReadFile(filepath.Join(profile, "line.json"))
	require.NoError(t, err)
	err = json.Unmarshal(data, &cfg)
	require.NoError(t, err)
	cfg.Line.JobsDirectory = "/var/lib/teetls/jobs"
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "line.json")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	_, err = readPlan(path, profile, true)
	require.ErrorContains(t, err, "synchronous only")
}

func TestChatProvisionNeedsEgress(t *testing.T) {
	const profile = "../../deploy/profiles/staging"
	file := filepath.Join(profile, "line.json")
	_, err := readPlan(file, profile, true)
	require.NoError(t, err)
	t.Setenv(teetls.UpstreamsEnv, "not allowed")
	_, err = readPlan(file, profile, false)
	require.ErrorContains(t, err, "restricted to Egress")
}

func TestChatCatalogProjection(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "catalog-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "c.sock")
	file := filepath.Join(dir, "line.json")
	raw, err := os.ReadFile("../../deploy/profiles/staging/line.json")
	require.NoError(t, err)
	var profile map[string]any
	require.NoError(t, json.Unmarshal(raw, &profile))
	profile["Socket"] = sock
	delete(profile, "VendorRegistry")
	delete(profile, "UniqueIdentities")
	profile["ChatModels"] = map[string]map[string]string{"a": {"chat@vendor": "wire"}, "b": {"second@vendor": "other"}}
	raw, err = json.Marshal(profile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, raw, 0600))
	pricing := filepath.Join(dir, "pricing.json")
	require.NoError(t, os.WriteFile(pricing, []byte(`{"chat@vendor":{"Ratio":1,"Completion":2,"Capabilities":["tools","response_format"]},"second@vendor":{"Ratio":2,"Completion":3}}`), 0600))
	require.ErrorContains(t, checkRelease(file, dir), "VendorRegistry")
	registry := map[string]any{"ChainID": 1, "Address": "0x" + strings.Repeat("1", 40), "RPCs": []string{"http://rpc.invalid"}}
	profile["VendorRegistry"] = registry
	writeProfile := func() {
		data, err := json.Marshal(profile)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, data, 0600))
	}
	writeProfile()
	require.ErrorContains(t, checkRelease(file, dir), "HTTPS")
	registry["RPCs"] = []string{"https://rpc.invalid"}
	writeProfile()
	require.NoError(t, checkRelease(file, dir))
	full, err := readPlan(file, dir, true)
	require.NoError(t, err)
	require.Len(t, full.Channels, 2)
	require.Empty(t, full.Metadata["second@vendor"].Tags)
	_, err = readPlan(file, dir, false)
	require.Error(t, err)
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	data, _ := json.Marshal(profile["ChatModels"])
	hash := fmt.Sprintf("%x", sha256.Sum256(append(data, profile["UpstreamEnvironment"].(string)...)))
	catalog := evidence.Catalog{Profile: hash, Hosts: map[string]string{"a": strings.Repeat("a", 64)}}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/catalog" {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(catalog)
	})}
	go srv.Serve(l)
	defer srv.Close()
	active, err := readPlan(file, dir, false)
	require.NoError(t, err)
	require.Len(t, active.Channels, 1)
	require.Equal(t, "cap:response_format,cap:tools", active.Metadata["chat@vendor"].Tags)
	require.Equal(t, full.Channels["line-a"], active.Channels["line-a"])
	require.NotContains(t, encode(active), "second@vendor")
	require.NoError(t, os.WriteFile(pricing, []byte(`{"chat@vendor":{"Ratio":1,"Completion":2}}`), 0600))
	_, err = readPlan(file, dir, false)
	require.ErrorContains(t, err, "missing tariff")
}

func TestManagedChatRouterPricePrecision(t *testing.T) {
	cfg, err := teetls.CheckProfile("../../deploy/profiles/staging/line.json")
	require.NoError(t, err)
	rates := map[string]modelPlan{}
	in, out := 1.0, 0.0
	for _, v := range cfg.Vendors {
		for alias := range v.Models {
			rates[alias] = modelPlan{Ratio: &in, Completion: &out}
		}
	}
	for _, pair := range [][2]float64{{1, 0}, {1, 1e-10}, {1e-10, 3}, {1e-5, 1e-5}, {1e300, 1e300}} {
		in, out = pair[0], pair[1]
		_, err = buildPlan(cfg, rates)
		require.ErrorContains(t, err, "expected token pricing", pair)
	}
	for _, pair := range [][2]float64{{1, 2.5e-10}, {2.5e-10, 1}, {1, 3}} {
		in, out = pair[0], pair[1]
		_, err = buildPlan(cfg, rates)
		require.NoError(t, err, pair)
	}
}

func TestStaticChatPricing(t *testing.T) {
	const profile = "../../deploy/profiles/staging"
	routes := filepath.Join(profile, "line.json")
	baseline, err := os.ReadFile(filepath.Join(profile, "pricing.json"))
	require.NoError(t, err)
	var prices map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(baseline, &prices))
	dir := t.TempDir()
	const alias = "deepseek-v4-pro@bytedance"
	load := func(fields string) (*plan, error) {
		prices[alias] = json.RawMessage(`{"Ratio":1,"Completion":3,"Capabilities":["tools"]` + fields + `}`)
		data, err := json.Marshal(prices)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), data, 0600))
		return readPlan(routes, dir, true)
	}
	p, err := load(`,"cache_read":"3/10","cache_write":"5/4","cache_write_1h":"2/1","tiers":[{"max_in":32000,"in":"1","out":"1"},{"max_in":0,"in":"2","out":"3/2"}]`)
	require.NoError(t, err)
	require.Equal(t, "cap:tools,cache:3,cacher:3/10,cachew:5/4,cachew1h:2/1,tiers:32000=1:1;0=2:3/2", p.Metadata[alias].Tags)
	require.Equal(t, 0.3, p.Options["CacheRatio"][alias])
	require.Equal(t, 1.25, p.Options["CreateCacheRatio"][alias])
	const ceiling = `,"tiers":[{"max_in":100000000,"in":"1","out":"1"},{"max_in":0,"in":"2","out":"2"}]`
	p, err = load(ceiling)
	require.NoError(t, err)
	require.Contains(t, p.Metadata[alias].Tags, "tiers:100000000=1:1;0=2:2")
	p, err = load("")
	require.NoError(t, err)
	require.Equal(t, "cap:tools", p.Metadata[alias].Tags)
	for _, key := range []string{"CacheRatio", "CreateCacheRatio"} {
		require.Contains(t, p.Options[key], alias)
		require.Nil(t, p.Options[key][alias])
	}
	for _, bad := range []string{
		`,"cache_divisor":1`, `,"cache_read":"1/2","cache_divisor":2`, `,"tiers":[{"max_in":8,"in":"1","out":"1"},{"max_in":16,"in":"2","out":"2"}]`, `,"tags":"cache:5"`, `,"cache_ratio":0.2`,
		strings.Replace(ceiling, "100000000", "100000001", 1),
		`,"cache_divisor":5,"CACHE_DIVISOR":0`, `,"cache_read":"1/5","cache_read":"1/3"`,
		`,"cache_read":""`, `,"cache_read":null`, `,"cache_divisor":null`, `,"cache_write":""`, `,"cache_write_1h":null`, `,"tiers":null`,
	} {
		_, err = load(bad)
		require.Error(t, err, bad)
	}
}

// Standard snapshot at 0g-router ead47a3c, supply-lines/newapi/config/pricing.toml.
// Update these expectations explicitly when TeeTLS adopts a new tariff.
func TestStagingTariffs(t *testing.T) {
	const profile = "../../deploy/profiles/staging"
	p, err := readPlan(profile+"/line.json", profile, true)
	require.NoError(t, err)
	const chatCaps = "cap:response_format,cap:tools"
	want := map[string]struct {
		ratio, completion float64
		read              any // nil explicitly clears any previously configured cache discount.
		tags              string
	}{
		"glm-5@anonymous2":              {0.5, 3.2, 1.0 / 5, "cache:5"},
		"deepseek-v4.1-flash@aliyun":    {0.14995, 4, 1.0 / 50, chatCaps + ",cache:50"},
		"qwen-max@aliyun":               {0.175, 4, nil, chatCaps},
		"qwen3.6-27b@aliyun":            {0.33, 6, nil, chatCaps},
		"qwen3.6-35b-a3b@aliyun":        {0.20625, 6, nil, chatCaps},
		"qwen-flash-character@aliyun":   {0.018229, 6.00005485764441, nil, ""},
		"ernie-5.5-flash-preview@baidu": {0.14975, 3.99933222037, 299.0 / 2995, "cap:response_format,cap:tool_choice,cap:tools,cache:10,cacher:299/2995"},
		"hy3@tencent":                   {0.0726, 4, 1.0 / 4, chatCaps + ",cache:4"},
		"deepseek-v4-flash@tencent":     {0.07, 2, 1.0 / 5, chatCaps + ",cache:5"},
		"deepseek-v4-pro@bytedance":     {0.6601, 3, 1.0 / 30, chatCaps + ",cache:30"},
		"minimax-m2.5@minimax":          {0.165, 4, 1.0 / 10, "cap:tools,cache:10"},
		"kimi-k2.6@anonymous1":          {0.47505, 4.210526, 16.0 / 95, chatCaps + ",cache:5,cacher:16/95"},
	}
	require.Len(t, p.Metadata, len(want))
	for alias, price := range want {
		t.Run(alias, func(t *testing.T) {
			require.Equal(t, price.ratio, p.Options["ModelRatio"][alias])
			require.Equal(t, price.completion, p.Options["CompletionRatio"][alias])
			require.Contains(t, p.Options["CacheRatio"], alias)
			require.Equal(t, price.read, p.Options["CacheRatio"][alias])
			require.Contains(t, p.Options["CreateCacheRatio"], alias)
			require.Nil(t, p.Options["CreateCacheRatio"][alias])
			require.Equal(t, price.tags, p.Metadata[alias].Tags)
		})
	}
}
