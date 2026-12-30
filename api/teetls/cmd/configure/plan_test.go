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
				require.Len(t, p.Channels, 8)
				require.Len(t, p.Metadata, 12)
				require.ElementsMatch(t, []string{
					"deepseek-v4.1-flash@aliyun", "qwen-max@aliyun", "qwen3.6-27b@aliyun",
					"qwen3.6-35b-a3b@aliyun", "qwen-flash-character@aliyun",
				}, strings.Split(p.Channels["line-aliyun-dashscope"].Models, ","))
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
