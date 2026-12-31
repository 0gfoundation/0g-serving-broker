package teetls

import (
	"maps"
	"slices"
	"sync/atomic"
)

// A public match is evidence for display only. Each failed edit gets its
// own cell so an in-flight read cannot update a newer edit's history.
type pendingPrice struct {
	RuntimePrice
	observed atomic.Pointer[RuntimePrice]
	removed  []string // Rules that may still exist after an unconfirmed removal.
}

func (a *runtimeAdmin) pendingPrices() map[string]RuntimePrice {
	out := make(map[string]RuntimePrice)
	for alias := range a.unverifiedBaseline {
		out[alias] = a.current.Models[alias].Pricing
	}
	for alias, p := range a.unconfirmed {
		out[alias] = p.RuntimePrice
	}
	return out
}

func (p ChatPricing) addRules(rules map[string]bool) {
	if p.CacheRead != "" {
		rules["cache_read"] = true
	}
	if p.CacheDivisor != nil && *p.CacheDivisor > 0 {
		rules["cache_divisor"] = true
	}
	if p.CacheWrite != "" {
		rules["cache_write"] = true
	}
	if p.CacheWrite1h != "" {
		rules["cache_write_1h"] = true
	}
	if len(p.Tiers) > 0 {
		rules["tiers"] = true
	}
}

// A relay write can succeed even when its acknowledgement is lost. Keep
// protecting every potentially live rule across attempts until confirmation.
func priceRemovals(old, next RuntimePrice, pending *pendingPrice) []string {
	rules := map[string]bool{}
	old.addRules(rules)
	if pending != nil {
		pending.addRules(rules)
		for _, field := range pending.removed {
			rules[field] = true
		}
		if seen := pending.observed.Load(); seen != nil {
			seen.addRules(rules)
		}
	}
	kept := map[string]bool{}
	next.addRules(kept)
	// A fraction and a divisor are alternate forms of the same read discount.
	if kept["cache_read"] || kept["cache_divisor"] {
		delete(rules, "cache_read")
		delete(rules, "cache_divisor")
	}
	for field := range kept {
		delete(rules, field)
	}
	if len(rules) == 0 {
		return []string{}
	}
	return slices.Sorted(maps.Keys(rules))
}
