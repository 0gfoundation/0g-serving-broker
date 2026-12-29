package config

import constant "github.com/0glabs/0g-serving-broker/inference/const"

// OffersContentProof reports whether this process may sign chat content on
// request (0g-pc SPEC §8.3): it serves exactly one chat model, and that model
// runs in a TEE.
//
// The signed text names neither a model nor a vendor. A verifier looks both up
// from the provider's address, so the signing key must stand for one model. All
// instances of a process share the key and the quote that lists the feature, which
// is why they are judged together: a second chat model, or a forwarder, on the
// same key turns it off for all of them.
func OffersContentProof(primary *Config, extras []Instance) bool {
	configs := []*Config{primary}
	for _, extra := range extras {
		configs = append(configs, extra.Config)
	}
	chats := 0
	for _, cfg := range configs {
		s := &cfg.Service
		if s.Type != constant.ServiceTypeChatbot {
			continue // §8.3 covers chat only; the others refuse such a request
		}
		if s.ProviderType != constant.ProviderTypeDecentralized || !cfg.servesOneModel() {
			return false
		}
		chats++
	}
	return chats == 1
}

// servesOneModel reports whether every request is served by the model registered
// on chain. With LoRA serving on, an `ft-*` request gets a user's fine-tuned model
// instead. A wildcard price entry stands for other models.
func (cfg *Config) servesOneModel() bool {
	if cfg.LoRA.Enable {
		return false
	}
	for i := range cfg.Service.ModelPricing {
		if cfg.Service.ModelPricing[i].Model != cfg.Service.ModelType {
			return false
		}
	}
	return true
}
