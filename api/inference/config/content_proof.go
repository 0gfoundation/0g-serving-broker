package config

import constant "github.com/0glabs/0g-serving-broker/inference/const"

// OffersContentProof reports whether this process may sign chat content on
// request (0g-pc SPEC §8.3): it serves chat, and every chat model behind its
// signing key runs in this TEE.
//
// All instances of a process share the key and the quote that lists the feature,
// which is why they are judged together. The signed text does not say that an
// answer came from elsewhere, so one provider on the key that gets its answers
// from a vendor, or from another TEE (targetSeparated), turns the feature off for
// all of them. It does not name the model either; a provider that serves several
// is allowed, and which of them answered is not proven.
func OffersContentProof(primary *Config, extras []Instance) bool {
	configs := []*Config{primary}
	for _, extra := range extras {
		configs = append(configs, extra.Config)
	}
	chat := false
	for _, cfg := range configs {
		if cfg.Service.Type != constant.ServiceTypeChatbot {
			continue // §8.3 covers chat only; the others refuse such a request
		}
		if cfg.Service.ProviderType != constant.ProviderTypeDecentralized || cfg.Service.TargetSeparated {
			return false
		}
		chat = true
	}
	return chat
}
