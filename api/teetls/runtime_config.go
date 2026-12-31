package teetls

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"reflect"
	"regexp"
	"strings"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
)

// RuntimeConfig deliberately has no credential field. It is the only payload
// shared with Configure. The credential mutation travels separately to Egress.
type RuntimeConfig struct {
	Version string                   `json:"version"`
	Vendors map[string]RuntimeVendor `json:"vendors"`
	Models  map[string]RuntimeModel  `json:"models"`
}
type RuntimeVendor struct {
	Identity string `json:"identity"`
	Origin   string `json:"origin"`
	AuthType string `json:"auth_type"`
	Enabled  bool   `json:"enabled"`
}
type RuntimePrice struct {
	ChatPricing
	Ratio      float64  `json:"ratio"`
	Completion *float64 `json:"completion"`
}
type RuntimeModel struct {
	Channel      string       `json:"channel"`
	Upstream     string       `json:"upstream_model"`
	Enabled      bool         `json:"enabled"`
	Pricing      RuntimePrice `json:"pricing"`
	Capabilities []string     `json:"capabilities,omitempty"`
}
type vendorInput struct {
	RuntimeVendor
	Key *string `json:"api_key,omitempty"`
}

var errInvalidRuntime = errors.New("invalid runtime configuration")

const (
	maxAliasBytes    = 128 // New API model metadata column, including @identity.
	maxModelBytes    = 100 // Router providers.model_id
	maxIdentityBytes = 50  // Router providers.provider_identity
)

var errMappingConflict = errors.New("model mapping conflict")
var modelLabel = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._:/+-]*$")

// Only the public alias is part of an admin URL. Upstream IDs may
// contain a version suffix such as org/chat@v2.
var wireLabel = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._:/+@-]{0,254}$")

func validChatMapping(alias, identity, wire string) bool {
	base, id, ok := strings.Cut(alias, "@")
	return len(alias) <= maxAliasBytes && ok && len(base) <= maxModelBytes && len(id) <= maxIdentityBytes && id == identity && modelLabel.MatchString(base) && validPath("/internal/models/"+alias) && wireLabel.MatchString(wire)
}

func (c RuntimeConfig) clone() RuntimeConfig {
	return RuntimeConfig{Version: c.Version, Vendors: maps.Clone(c.Vendors), Models: maps.Clone(c.Models)}
}

func validChannel(channel string) bool {
	return identifier.MatchString(channel) && len(channel) <= 44 && channel != "0g-pc"
}

func (v RuntimeVendor) valid() bool {
	_, ok := upstreamURL(v.Origin)
	return ok && len(v.Origin) <= 512 && identifier.MatchString(v.Identity) && len(v.Identity) <= maxIdentityBytes && (v.AuthType == "bearer" || v.AuthType == "x-api-key")
}

// ValidChatPrice mirrors Router's USD/token rounding for the TeeTLS group
// (group ratio 1). A ratio of 2.5e-10 gives half a unit at 15 decimal places.
func ValidChatPrice(ratio, completion float64) bool {
	const minRatio = 2.5e-10
	output := ratio * completion
	return ratio >= minRatio && output >= minRatio && !math.IsInf(output, 0)
}

func (m RuntimeModel) validPrice() bool {
	p := m.Pricing
	_, err := p.Tariff(m.Capabilities)
	return err == nil && p.Completion != nil && ValidChatPrice(p.Ratio, *p.Completion)
}

// Equal compares the configured prices by value, including tier boundaries.
func (p RuntimePrice) Equal(other RuntimePrice) bool {
	// An explicit Standard "no discount" and legacy omission are equivalent,
	// including on an enable/disable PUT from an older client.
	if p.CacheDivisor != nil && *p.CacheDivisor == 0 {
		p.CacheDivisor = nil
	}
	if other.CacheDivisor != nil && *other.CacheDivisor == 0 {
		other.CacheDivisor = nil
	}
	return reflect.DeepEqual(p, other)
}

func (c RuntimeConfig) active(m RuntimeModel) bool { return m.Enabled && c.Vendors[m.Channel].Enabled }

// RuntimeRoutes builds just the admitted, synchronous chat projection.
func (c RuntimeConfig) RuntimeRoutes() (map[string]Vendor, error) {
	return c.routes(false)
}

// RelayRoutes keeps disabled mappings provisioned. Shell hides them from both
// catalog endpoints and creates no new reservations for them.
func (c RuntimeConfig) RelayRoutes() (map[string]Vendor, error) { return c.routes(true) }
func (c RuntimeConfig) routes(includeDisabled bool) (map[string]Vendor, error) {
	if len(c.Models) > 100 || len(c.Vendors) > 100 {
		return nil, errInvalidRuntime
	}
	for name, v := range c.Vendors {
		if !validChannel(name) || !v.valid() {
			return nil, errInvalidRuntime
		}
	}
	out := map[string]Vendor{}
	seen := map[string]bool{}
	for alias, m := range c.Models {
		vendor, ok := c.Vendors[m.Channel]
		id := vendor.Identity
		folded := strings.ToLower(alias)
		if !ok || seen[folded] || !validChatMapping(alias, id, m.Upstream) || !m.validPrice() {
			return nil, errInvalidRuntime
		}
		// New API follows mappings recursively, including provisioned but
		// hidden models. Egress must see the exact configured wire name.
		if target, exists := c.Models[m.Upstream]; exists && target.Channel == m.Channel && target.Upstream != m.Upstream {
			return nil, errMappingConflict
		}
		seen[folded] = true
		if !includeDisabled && !c.active(m) {
			continue
		}
		v := out[m.Channel]
		if v.Models == nil {
			origin, _ := upstreamURL(vendor.Origin)
			v = Vendor{identity: id, hostDigest: hostDigest(origin.Hostname()), Models: map[string]string{}, AllowConversion: true, Operations: map[string]string{chatOperation: chatOperation}}
		}
		v.Models[alias] = m.Upstream
		out[m.Channel] = v
	}
	return out, nil
}

func (c RuntimeConfig) grants() map[string]allowlist.Vendor {
	out := map[string]allowlist.Vendor{}
	for ch, v := range c.Vendors {
		if v.Enabled {
			out[ch] = allowlist.Vendor{Identity: v.Identity, Origin: v.Origin}
		}
	}
	return out
}

// Never turn omission or JSON null into an implicit disable or key reuse.
func validEdit(raw []byte, dst any) bool {
	var fields map[string]json.RawMessage
	if !strictRuntime(raw, dst) || json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for k, v := range fields {
		if strings.EqualFold(k, "pricing") && !validPriceFields(v) {
			return false
		}
		if strings.EqualFold(k, "api_key") && string(v) == "null" {
			return false
		}
	}
	return string(fields["enabled"]) == "true" || string(fields["enabled"]) == "false"
}

func strictRuntime(raw []byte, dst any) bool {
	if !json.Valid(raw) || !uniquePolicyFields(json.NewDecoder(strings.NewReader(string(raw)))) {
		return false
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil
}
