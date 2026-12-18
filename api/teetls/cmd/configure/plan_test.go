package main

import (
	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestStagingPlan(t *testing.T) {
	cfg, err := teetls.Load("../../deploy/managed/line.staging.json")
	require.NoError(t, err)
	const alias = "qwen-flash@0gpc"
	rate := 1.0
	for _, bad := range []modelPlan{{}, {Ratio: &rate}, {Price: &rate, Ratio: &rate}, {Price: &rate, Plugin: "../key"}, {SpeechRatio: &rate}} {
		_, err = buildPlan(cfg, map[string]modelPlan{alias: bad})
		require.Error(t, err)
	}
	pricing := map[string]modelPlan{alias: {Ratio: &rate, Completion: &rate}}
	p, err := buildPlan(cfg, pricing)
	require.NoError(t, err)
	c := p.Channels["line-0gpc"]
	require.Empty(t, c.Key)
	require.Equal(t, "http://egress:8080/0gpc", c.URL)
	require.JSONEq(t, `{"qwen-flash@0gpc":"qwen-flash"}`, c.Mapping)
	require.JSONEq(t, `{"openai":"/v1/chat/completions"}`, p.Metadata[alias])
	require.Equal(t, "TEETLS_UPSTREAM_0G_PC_KEY", cfg.Vendors["0gpc"].Auth.KeyEnv)
	v := cfg.Vendors["0gpc"]
	v.Auth = nil
	cfg.Vendors["0gpc"] = v
	_, err = buildPlan(cfg, pricing)
	require.Error(t, err)
}
