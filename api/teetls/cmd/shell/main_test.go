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
