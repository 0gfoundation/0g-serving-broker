// The shell is the existing authenticated provider server with the TeeTLS
// upstream adapter installed before its first instance is constructed.
package main

import (
	"fmt"
	"log"
	"os"
	"time"

	"github.com/0glabs/0g-serving-broker/common/attest"
	"github.com/0glabs/0g-serving-broker/inference/cmd/server"
	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/0glabs/0g-serving-broker/teetls/profile"
)

func main() {
	profile.Enable()
	cfg, err := teetls.Load(os.Getenv(teetls.ConfigEnv))
	if err != nil {
		log.Fatal(err)
	}
	shell, err := teetls.NewShell(cfg)
	if err != nil {
		log.Fatal(err)
	}
	primary := config.GetConfig()
	extras, err := config.LoadInstances(primary)
	if err != nil {
		log.Fatal(err)
	}
	video := primary.Service.Type == "video-generation"
	validate(cfg, primary.Service, primary.VideoPoll)
	for _, instance := range extras {
		video = video || instance.Config.Service.Type == "video-generation"
		validate(cfg, instance.Config.Service, instance.Config.VideoPoll)
	}
	if video {
		if err := shell.EnableRegistrationRecovery(); err != nil {
			log.Fatal(err)
		}
	}
	if err := validatePluginDestinations(cfg, primary, extras); err != nil {
		log.Fatal(err)
	}
	server.Run(shell, shell.WithPluginRoutes)
}

// The plugin handler is process-wide. Only expose destinations represented
// in the same identity/URL set the controller builds for this process.
func validatePluginDestinations(cfg *teetls.Config, primary *config.Config, extras []config.Instance) error {
	if cfg.PluginAccessEnv == "" {
		return nil
	}
	declared := make(map[[2]string]bool)
	for _, inst := range append([]config.Instance{{Config: primary}}, extras...) {
		candidates := config.UpstreamCandidates(&inst.Config.Service)
		members, err := attest.UpstreamsFromCandidates(candidates)
		if err != nil {
			return err
		}
		if _, err := attest.RenderUpstreamSet(members); err != nil {
			return err
		}
		for _, c := range candidates {
			declared[[2]string{c.Identity, c.URL}] = true
		}
	}
	for name, v := range cfg.Vendors {
		if len(v.PluginModels) > 0 && !declared[[2]string{name, v.Origin}] {
			return fmt.Errorf("plugin %q origin %q is absent from the declared upstream set", name, v.Origin)
		}
	}
	return nil
}

func validate(cfg *teetls.Config, svc config.Service, poll config.VideoPollConfig) {
	if !svc.IsCentralized() || svc.TargetTLSProxy {
		log.Fatal("TeeTLS shell requires centralized providers with HTTPS targets")
	}
	if svc.Type == "video-generation" {
		if err := validateRetention(cfg, poll); err != nil {
			log.Fatal(err)
		}
	}
	check := func(identity, base, model string) {
		v, ok := cfg.Vendors[identity]
		required := teetls.ServiceOperation(svc.Type)
		if len(identity) > 64 || len(model) > 255 || !ok || v.Origin != base || v.Models[model] == "" || (required != "" && v.Operations[required] == "") {
			log.Fatalf("TeeTLS route mismatch for %s model %s", identity, model)
		}
	}
	if len(svc.ModelPricing) == 0 {
		model := svc.ModelType
		if svc.UpstreamModel != "" {
			model = svc.UpstreamModel
		}
		check(svc.ProviderIdentity, svc.TargetURL, model)
	}
	for _, entry := range svc.ModelPricing {
		identity, base := entry.ProviderIdentity, entry.TargetURL
		if identity == "" {
			identity = svc.ProviderIdentity
		}
		if base == "" {
			base = svc.TargetURL
		}
		check(identity, base, entry.UpstreamModelFor())
	}
}

// Egress can observe completion before the broker has persisted the poll job.
// Leave room for the submit timeout, a reclaimed lease and the proof recovery
// worker (30s minimum claim age, 15s scan interval) within the task lifetime.
func validateRetention(cfg *teetls.Config, poll config.VideoPollConfig) error {
	if !poll.Enabled {
		return fmt.Errorf("TeeTLS video requires videoPoll.enabled")
	}
	remaining := time.Duration(cfg.VideoReadySeconds) * time.Second
	for _, window := range []time.Duration{time.Duration(cfg.TimeoutSeconds) * time.Second, poll.MaxPollDuration, poll.LeaseWindow, poll.ScanInterval, time.Minute} {
		if window <= 0 || window > remaining {
			return fmt.Errorf("VideoReadySeconds (%d) must cover TimeoutSeconds + maxPollDuration + leaseWindow + scanInterval + 1m recovery", cfg.VideoReadySeconds)
		}
		remaining -= window
	}
	return nil
}
