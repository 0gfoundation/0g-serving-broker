package config

import (
	"fmt"
	"slices"
	"sync/atomic"
)

var routedMediaEnabled atomic.Bool

// EnableRoutedMedia opts a dedicated forwarder and its configuration tools
// into multi-upstream image/video pricing before any config is loaded.
// This does not change the schema for standard or self-hosted services.
func EnableRoutedMedia() { routedMediaEnabled.Store(true) }

func (s *Service) routedMedia() bool { return s.IsCentralized() && routedMediaEnabled.Load() }

// RoutedMediaEnabled lets the dedicated broker and its separate settlement
// process select the same persistence rules without installing a transport.
func (s *Service) RoutedMediaEnabled() bool { return s.routedMedia() }

// Keep the default YAML schema unchanged, including diagnostics for unknown
// keys. Only the extended reader recognizes per-model image prices. Reuse the
// strict decoder to reject duplicate fields and malformed prices.
func (s *Service) decodeMediaPrices(data []byte, ignored []IgnoredKey) ([]IgnoredKey, error) {
	isPrice := func(k IgnoredKey) bool {
		return k.Key == "outputPriceUSDPerImage" && k.In == "config.ModelPricingEntry"
	}
	if !slices.ContainsFunc(ignored, isPrice) {
		return ignored, nil
	}
	var extra struct {
		Service struct {
			ModelPricing []struct {
				Price string `yaml:"outputPriceUSDPerImage"`
			} `yaml:"modelPricing"`
		} `yaml:"service"`
	}
	if _, err := decodeConfig(data, &extra); err != nil {
		return nil, err
	}
	if len(extra.Service.ModelPricing) != len(s.ModelPricing) {
		return nil, fmt.Errorf("invalid media pricing entries")
	}
	for i, entry := range extra.Service.ModelPricing {
		s.ModelPricing[i].outputPriceUSDPerImage = entry.Price
	}
	return slices.DeleteFunc(ignored, isPrice), nil
}
