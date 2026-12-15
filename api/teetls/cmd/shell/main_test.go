package main

import (
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/teetls"
)

func TestVideoRetention(t *testing.T) {
	cfg, err := teetls.Load("../../deploy/plugins.example.json")
	if err != nil {
		t.Fatal(err)
	}
	poll := config.VideoPollConfig{Enabled: true, MaxPollDuration: 20 * time.Minute, ScanInterval: 5 * time.Second, LeaseWindow: 90 * time.Second}
	if err := validateRetention(cfg, poll); err != nil {
		t.Fatal(err)
	}
	cfg.TimeoutSeconds = 600
	for _, seconds := range []int{1, 1200, 1954, 1955} {
		cfg.VideoReadySeconds = seconds
		if (validateRetention(cfg, poll) == nil) != (seconds == 1955) {
			t.Fatalf("retention %d", seconds)
		}
	}
}

func TestPluginDestinations(t *testing.T) {
	cfg := &teetls.Config{PluginAccessEnv: "PLUGIN", Vendors: map[string]teetls.Vendor{
		"beta": {PluginModels: []string{"voice"}, Origin: "https://beta.test"},
	}}
	primary := &config.Config{Service: config.Service{ProviderIdentity: "alpha", TargetURL: "https://alpha.test"}}
	if validatePluginDestinations(cfg, primary, nil) == nil {
		t.Fatal("undeclared vendor")
	}
	other := &config.Config{Service: config.Service{ProviderIdentity: "beta", TargetURL: "https://beta.test"}}
	extras := []config.Instance{{Config: other}}
	if err := validatePluginDestinations(cfg, primary, extras); err != nil {
		t.Fatal(err)
	}
	other.Service.ProviderIdentity = "different"
	if validatePluginDestinations(cfg, primary, extras) == nil {
		t.Fatal("wrong identity")
	}
	other.Service.ProviderIdentity = "beta"
	other.Service.TargetURL = "https://beta.test/other"
	if validatePluginDestinations(cfg, primary, extras) == nil {
		t.Fatal("wrong base path")
	}
	primary.Service.ModelPricing = []config.ModelPricingEntry{{Model: "voice", ProviderIdentity: "beta", TargetURL: "https://beta.test"}}
	if err := validatePluginDestinations(cfg, primary, nil); err != nil {
		t.Fatal(err)
	}
}
