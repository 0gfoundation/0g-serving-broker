// The shell is the existing authenticated provider server with the TeeTLS
// upstream adapter installed before its first instance is constructed.
package main

import (
	"log"
	"os"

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
	validate(cfg, primary.Service, primary.VideoPoll.Enabled)
	for _, instance := range extras {
		validate(cfg, instance.Config.Service, instance.Config.VideoPoll.Enabled)
	}
	server.Run(shell, shell.WithPluginRoutes)
}

func validate(cfg *teetls.Config, svc config.Service, poll bool) {
	if !svc.IsCentralized() || svc.TargetTLSProxy {
		log.Fatal("TeeTLS shell requires centralized providers with HTTPS targets")
	}
	if svc.Type == "video-generation" && !poll {
		log.Fatal("TeeTLS video requires videoPoll.enabled")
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
