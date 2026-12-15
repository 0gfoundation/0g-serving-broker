// The shell is the existing authenticated provider server with the TeeTLS
// upstream adapter installed before its first instance is constructed.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/0glabs/0g-serving-broker/common/attest"
	"github.com/0glabs/0g-serving-broker/common/tee"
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
	server.Run(shell, func(primary *config.Config, extras []config.Instance) func(http.Handler, *tee.TeeService) http.Handler {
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
		hosts, err := pluginDestinations(cfg, primary, extras)
		if err != nil {
			log.Fatal(err)
		}
		return func(broker http.Handler, signer *tee.TeeService) http.Handler {
			return shell.WithPluginRoutes(broker, signer, hosts)
		}
	})
}

// Validate the union for startup, but authorize each host separately.
func pluginDestinations(cfg *teetls.Config, primary *config.Config, extras []config.Instance) (map[string]map[string]bool, error) {
	if cfg.PluginAccessEnv == "" {
		return nil, nil
	}
	hosts := make(map[string]map[string]bool)
	declared := make(map[string]bool)
	for _, inst := range append([]config.Instance{{Config: primary}}, extras...) {
		svc := &inst.Config.Service
		host, err := config.ServingHost(svc.ServingURL)
		if err != nil {
			return nil, err
		}
		if _, found := hosts[host]; found {
			return nil, fmt.Errorf("duplicate plugin host %q", host)
		}
		allowed := make(map[string]bool)
		hosts[host] = allowed
		candidates := config.UpstreamCandidates(svc)
		members, err := attest.UpstreamsFromCandidates(candidates)
		if err != nil {
			return nil, err
		}
		if _, err = attest.RenderUpstreamSet(members); err != nil {
			return nil, err
		}
		for _, c := range candidates {
			if v, ok := cfg.Vendors[c.Identity]; ok && v.Origin == c.URL && len(v.PluginModels) > 0 {
				allowed[c.Identity] = true
				declared[c.Identity] = true
			}
		}
	}
	for name, v := range cfg.Vendors {
		if len(v.PluginModels) > 0 && !declared[name] {
			return nil, fmt.Errorf("plugin %q origin %q is absent from the declared upstream set", name, v.Origin)
		}
	}
	return hosts, nil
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
		// A wildcard is a price, never a wire model. Shell still checks
		// each concrete requested ID against this vendor's Models map.
		listed := v.Models[model] != ""
		if model == config.ModelWildcard {
			listed = false
			for id := range v.Models {
				if id != config.ModelWildcard && v.Models[id] != "" {
					listed = true
					break
				}
			}
		}
		if len(identity) > 64 || len(model) > 255 || !ok || v.Origin != base || !listed || (required != "" && v.Operations[required] == "") {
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
	// Newly registered jobs first become eligible after PollInterval.
	// Allow a full scanner tick before the unconditional timeout check.
	if poll.PollInterval <= 0 || poll.MaxPollDuration <= poll.PollInterval || poll.MaxPollDuration-poll.PollInterval <= poll.ScanInterval {
		return fmt.Errorf("videoPoll.maxPollDuration must exceed pollInterval + scanInterval to allow the first poll")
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
