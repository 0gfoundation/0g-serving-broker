package main

import (
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/stretchr/testify/require"
)

func TestStagingPlan(t *testing.T) {
	const profile = "../../deploy/profiles/staging"
	p, err := readPlan(profile+"/line.json", profile)
	require.NoError(t, err)
	require.NotEmpty(t, p.Metadata)
	for _, c := range p.Channels {
		require.Empty(t, c.Key)
		require.Contains(t, c.URL, "http://egress:8080/")
	}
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
	require.JSONEq(t, `{"openai":"/v1/chat/completions"}`, p.Metadata[alias])
	require.Equal(t, "TEETLS_UPSTREAM_VENDOR_KEY", cfg.Vendors["vendor"].Auth.KeyEnv)
	v := cfg.Vendors["vendor"]
	v.Auth = nil
	cfg.Vendors["vendor"] = v
	_, err = buildPlan(cfg, pricing)
	require.Error(t, err)
}
