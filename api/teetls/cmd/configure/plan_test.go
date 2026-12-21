package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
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
		_, err = buildPlan(cfg, map[string]modelPlan{alias: bad}, false)
		require.Error(t, err)
	}
	pricing := map[string]modelPlan{alias: {Ratio: &rate, Completion: &rate}}
	p, err := buildPlan(cfg, pricing, false)
	require.NoError(t, err)
	require.Equal(t, 1.0, p.Options["ModelRatio"][alias])
	require.Equal(t, 1.0, p.Options["CompletionRatio"][alias])
	c := p.Channels["line-vendor"]
	require.Empty(t, c.Key)
	require.Equal(t, "http://egress:8080/vendor", c.URL)
	require.JSONEq(t, `{"chat@vendor":"chat"}`, c.Mapping)
	require.JSONEq(t, `{"openai":"/v1/chat/completions"}`, p.Metadata[alias])
	require.Equal(t, "TEETLS_UPSTREAM_VENDOR_KEY", cfg.Vendors["vendor"].Auth.KeyEnv)
	v := cfg.Vendors["vendor"]
	v.Auth = nil
	cfg.Vendors["vendor"] = v
	_, err = buildPlan(cfg, pricing, false)
	require.Error(t, err)
}

// Both configure check and provision must stop before touching New API.
func TestManagedPlanRejectsAsync(t *testing.T) {
	const profile = "../../deploy/profiles/staging-preview"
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

func TestChatProvisionRequiresDeploymentPolicy(t *testing.T) {
	const profile = "../../deploy/profiles/staging-preview"
	file := filepath.Join(profile, "line.json")
	t.Setenv(teetls.UpstreamsEnv, "")
	checked, err := readPlan(file, profile, true)
	require.NoError(t, err)
	_, err = readPlan(file, profile, false)
	require.Error(t, err)
	policy, err := os.ReadFile("../../deploy/managed/upstreams.example.json")
	require.NoError(t, err)
	t.Setenv(teetls.UpstreamsEnv, string(policy))
	provisioned, err := readPlan(file, profile, false)
	require.NoError(t, err)
	require.Equal(t, checked, provisioned)
	require.Equal(t, 1, provisioned.Channels["line-0gpc"].Type)
	require.NotContains(t, encode(provisioned), "provider.example")
	require.NotContains(t, encode(provisioned), "UPSTREAM")
}
