package teetls

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ChatPricing is shared by pricing.json and runtime edits. Ratios stay
// rational on the wire to match Standard's tags without float rounding.
type ChatPricing struct {
	CacheDivisor *int64      `json:"cache_divisor,omitempty"`
	CacheRead    string      `json:"cache_read,omitempty"`
	CacheWrite   string      `json:"cache_write,omitempty"`
	CacheWrite1h string      `json:"cache_write_1h,omitempty"`
	Tiers        []PriceTier `json:"tiers,omitempty"`
}

type PriceTier struct {
	MaxIn *int64 `json:"max_in"` // zero must be explicit, only on the last tier
	In    string `json:"in"`
	Out   string `json:"out"`
}

// Only the read and default write rates have corresponding New API
// options. Router charges from tags, including the 1h rate and tiers.
type ChatTariff struct {
	Tags                         string
	CacheRatio, CreateCacheRatio float64 // zero removes this alias's override
}

func positiveInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}

func fraction(s string) (int64, int64, bool) {
	a, b, _ := strings.Cut(s, "/")
	n, ok := positiveInt(a)
	d, valid := positiveInt(b)
	return n, d, ok && valid
}

// Standard limits tier and write factors to three digits per component.
// Router multiplies write counts by the numerator in int64. Reads can
// use longer fractions (e.g. 299/2995).
func smallFraction(s string) (int64, int64, bool) {
	n, d, ok := fraction(s)
	return n, d, ok && n <= 999 && d <= 999
}

func tierMultiplier(s string) bool {
	if n, ok := positiveInt(s); ok {
		return n < 100
	}
	n, d, ok := smallFraction(s)
	return ok && n >= d && n/d < 100
}

func (p ChatPricing) Configured() bool {
	return p.CacheDivisor != nil || p.CacheRead != "" || p.CacheWrite != "" || p.CacheWrite1h != "" || p.Tiers != nil
}

// Tariff emits only allowlisted price tags, never raw metadata supplied
// by an operator. Bound the combined string to New API's varchar(255).
func (p ChatPricing) Tariff(caps []string) (ChatTariff, error) {
	var t ChatTariff
	capTags, err := capabilityTags(caps)
	if err != nil {
		return t, err
	}
	var tags []string
	if capTags != "" {
		tags = append(tags, capTags)
	}
	if p.CacheDivisor != nil {
		d := *p.CacheDivisor
		if d < 0 || d == 1 || p.CacheRead != "" {
			return t, errors.New("invalid or conflicting cache_divisor")
		}
		if d > 0 {
			tags = append(tags, fmt.Sprintf("cache:%d", d))
			t.CacheRatio = 1 / float64(d)
		}
	}
	if p.CacheRead != "" {
		n, d, ok := fraction(p.CacheRead)
		if !ok || n >= d {
			return t, errors.New("invalid cache_read")
		}
		// Standard supplies a whole-divisor fallback for older routers.
		if d/n >= 2 {
			tags = append(tags, fmt.Sprintf("cache:%d", d/n))
		}
		tags = append(tags, "cacher:"+p.CacheRead)
		t.CacheRatio = float64(n) / float64(d)
	}
	for i, rate := range []string{p.CacheWrite, p.CacheWrite1h} {
		if rate == "" {
			continue
		}
		n, d, ok := smallFraction(rate)
		if !ok || n <= d || n/d >= 100 || p.CacheWrite == "" {
			return t, errors.New("invalid cache write multiplier")
		}
		if i == 0 {
			tags = append(tags, "cachew:"+rate)
			t.CreateCacheRatio = float64(n) / float64(d)
		} else {
			tags = append(tags, "cachew1h:"+rate)
		}
	}
	if p.Tiers != nil {
		if len(p.Tiers) < 2 || len(p.Tiers) > 8 {
			return t, errors.New("expected 2 to 8 price tiers")
		}
		var prev int64
		var steps []string
		for i, tier := range p.Tiers {
			if tier.MaxIn == nil || !tierMultiplier(tier.In) || !tierMultiplier(tier.Out) {
				return t, errors.New("invalid price tier")
			}
			limit := *tier.MaxIn
			last := i == len(p.Tiers)-1
			if last && limit != 0 || !last && (limit <= prev || limit > 100_000_000) {
				return t, errors.New("expected increasing tier bounds followed by zero")
			}
			steps = append(steps, fmt.Sprintf("%d=%s:%s", limit, tier.In, tier.Out))
			prev = limit
		}
		tags = append(tags, "tiers:"+strings.Join(steps, ";"))
	}
	t.Tags = strings.Join(tags, ",")
	if len(t.Tags) > 255 {
		return t, errors.New("model tags exceed 255 bytes")
	}
	return t, nil
}

// Router interprets other New API tags as pricing or routing instructions.
// Accept only named chat parameters, never raw tags from the profile.
func capabilityTags(caps []string) (string, error) {
	if len(caps) == 0 {
		return "", nil
	}
	seen := make(map[string]bool)
	var tags []string
	for _, c := range caps {
		switch c {
		case "tools", "tool_choice", "response_format":
		default:
			return "", errors.New("unsupported chat capability")
		}
		if seen[c] {
			return "", errors.New("duplicate chat capability")
		}
		seen[c] = true
		tags = append(tags, "cap:"+c)
	}
	if seen["tool_choice"] && !seen["tools"] {
		return "", errors.New("tool_choice requires tools")
	}
	sort.Strings(tags)
	return strings.Join(tags, ","), nil
}
