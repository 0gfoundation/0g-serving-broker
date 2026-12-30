package config

import (
	"testing"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

func TestOffersContentProof(t *testing.T) {
	service := func(typ, provider string, models ...string) *Config {
		cfg := &Config{Service: Service{Type: typ, ProviderType: provider, ModelType: "glm-5"}}
		for _, m := range models {
			cfg.Service.ModelPricing = append(cfg.Service.ModelPricing, ModelPricingEntry{Model: m})
		}
		return cfg
	}
	chat := service(constant.ServiceTypeChatbot, constant.ProviderTypeDecentralized)
	lora := service(constant.ServiceTypeChatbot, constant.ProviderTypeDecentralized)
	lora.LoRA.Enable = true
	remote := service(constant.ServiceTypeChatbot, constant.ProviderTypeDecentralized)
	remote.Service.TargetSeparated = true
	embedding := service(constant.ServiceTypeEmbedding, constant.ProviderTypeDecentralized)
	for _, tc := range []struct {
		name   string
		want   bool
		served []*Config // the primary first
	}{
		{"one TeeML chat model", true, []*Config{chat}},
		{"priced per model, one model", true, []*Config{service(constant.ServiceTypeChatbot, constant.ProviderTypeDecentralized, "glm-5")}},
		{"beside another service type", true, []*Config{chat, embedding}},
		{"chat is the extra instance", true, []*Config{embedding, chat}},
		{"no chat", false, []*Config{embedding}},
		{"several models", true, []*Config{service(constant.ServiceTypeChatbot, constant.ProviderTypeDecentralized, "glm-5", "glm-5-air")}},
		{"any model", true, []*Config{service(constant.ServiceTypeChatbot, constant.ProviderTypeDecentralized, ModelWildcard)}},
		{"users' fine-tuned models beside the registered one", true, []*Config{lora}},
		{"two TeeML chat providers on one key", true, []*Config{chat, chat}},
		{"the model runs in another TEE", false, []*Config{remote}},
		{"beside a model in another TEE on the same key", false, []*Config{chat, remote}},
		{"forwarder", false, []*Config{service(constant.ServiceTypeChatbot, constant.ProviderTypeCentralized)}},
		{"beside a forwarder on the same key", false, []*Config{chat, service(constant.ServiceTypeChatbot, constant.ProviderTypeCentralized)}},
		{"standard", false, []*Config{service(constant.ServiceTypeChatbot, constant.ProviderTypeStandard)}},
		{"spml", false, []*Config{service(constant.ServiceTypeChatbot, constant.ProviderTypeSPML)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var extras []Instance
			for _, cfg := range tc.served[1:] {
				extras = append(extras, Instance{Config: cfg})
			}
			if got := OffersContentProof(tc.served[0], extras); got != tc.want {
				t.Errorf("OffersContentProof = %v, want %v", got, tc.want)
			}
		})
	}
}
