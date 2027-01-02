package config

import (
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"net/url"
	"strconv"
	"strings"

	"github.com/0glabs/0g-serving-broker/common/attest"
	"github.com/0glabs/0g-serving-broker/common/videospec"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/modalprice"
)

// UpstreamIdentityHeader is the request header the router sets to name the
// per-model upstream (providerIdentity) it selected, disambiguating two pricing
// entries that share one canonical model id at different upstreams. Absent →
// empty identity → today's single-entry resolution.
const UpstreamIdentityHeader = "X-0G-Upstream"

// ErrModelNotFound is returned by ResolveRequestedModel when the requested
// model (optionally with identity) is not in the allowlist.
var ErrModelNotFound = errors.New("model not found")

// ModelWildcard is the catch-all model id in service.modelPricing. When an
// entry uses this id, the broker serves ANY requested model (the allowlist
// becomes "allow all") and bills models not matched by an exact entry at the
// wildcard entry's price/tiers. Use it to proxy an upstream that serves many
// models without enumerating every one.
const ModelWildcard = "*"

// ModelPricingEntry defines per-model pricing for multi-model providers.
// Each entry represents a model that the broker can serve with its own pricing.
// Prices are expressed in the SERVICE's priceDenomination: NATIVE entries use
// InputPrice/OutputPrice (neuron per token), USD entries use the USD-per-1M-token
// fields. The two sets are mutually exclusive within a service.
type ModelPricingEntry struct {
	Model string `yaml:"model"` // Model identifier (e.g., "qwen3-max"), or ModelWildcard ("*")

	// NATIVE-denominated per-token prices in neuron. Required iff the service
	// priceDenomination is NATIVE.
	InputPrice  string `yaml:"inputPrice"`
	OutputPrice string `yaml:"outputPrice"`

	// USD-denominated prices in USD per 1M tokens (decimal string). Required iff
	// the service priceDenomination is USD AND the modality bills per token
	// (chatbot / speech-to-text). Converted to wei per token at billing time using
	// the live 0G/USD rate, exactly like the service-level USD price.
	//
	// NOTE: for a USD video-generation model these two fields are NOT set by the
	// operator (video has no token unit) — they are DERIVED at config load from
	// OutputPriceUSDPerSecond as the per-1M-unit normalization the shared USD
	// pipeline (price feed, on-chain ceiling, per-model wei conversion) consumes;
	// the "unit" is the effective output second and the pipeline's ÷1e6 quantum
	// cancels the ×1e6 normalization to yield wei-per-second. See loadConfig.
	InputPriceUSDPerMillionTokens  string `yaml:"inputPriceUSDPerMillionTokens"`
	OutputPriceUSDPerMillionTokens string `yaml:"outputPriceUSDPerMillionTokens"`

	// OutputPriceUSDPerSecond is the USD price per effective output UNIT for a
	// USD-denominated video-generation model (decimal string). Required iff the
	// service priceDenomination is USD and type is video-generation; forbidden
	// otherwise. Despite the "PerSecond" name (kept for the per_video_second/
	// per_unit_table models this field predates), the unit is NOT always a
	// second: for a per_video_token model (e.g. Seedance) it is per completion
	// token — OutputUnits (videoOutputUnits / BillingModePerVideoToken's
	// passthrough) decides what one unit means, this field only prices it. The
	// effective unit already folds in any resolution/dimension multiplier, so
	// this is "USD per billed unit," whatever that unit is. At config load it is
	// normalized into OutputPriceUSDPerMillionTokens (×1e6) so the existing
	// token-shaped USD machinery prices and advertises it unchanged.
	OutputPriceUSDPerSecond string `yaml:"outputPriceUSDPerSecond"`

	// Tiers is optional per-model input-length tiered pricing. When empty, the
	// service-level tieredPricing applies (if enabled). Same semantics and
	// validation as TieredPricingConfig.Tiers.
	Tiers []PricingTier `yaml:"tiers"`

	// UpstreamModel, when set, is the model id sent to the upstream targetUrl for
	// this entry; Model stays the id advertised on-chain and accepted on incoming
	// requests. It is the per-model counterpart of service.UpstreamModel (which is
	// rejected alongside modelPricing): a multi-model centralized provider can
	// expose a stable public id (e.g. "zai-org/GLM-5-FP8") while forwarding to an
	// upstream that uses a different id (e.g. OpenRouter's "z-ai/glm-5"). Empty
	// means "forward Model as-is". Only supported for chatbot services (the JSON
	// request path is the only one that rewrites the body before forwarding).
	UpstreamModel string `yaml:"upstreamModel"`

	// ModelAliases are additional legacy model ids accepted on incoming requests
	// and resolved to this entry (billed at this entry's price, forwarded as
	// UpstreamModel/Model). The per-model counterpart of service.ModelAliases: it
	// lets an operator rename the advertised Model without breaking clients still
	// sending the old id. Aliases must be globally unique across all entries' Model
	// ids and aliases, and must not be the "*" wildcard. Only supported for chatbot
	// services. NOTE: aliases are accepted but NOT advertised in GET /v1/models
	// (only Model/CanonicalID are) — they exist for backward-compatible renames,
	// not as separately discoverable model names.
	ModelAliases []string `yaml:"modelAliases"`

	// CanonicalID is the bare-lowercase canonical model id this model maps to in
	// the router catalog (same contract as Service.CanonicalID, but per-model so
	// a multi-model provider can map each served model to its own canonical).
	// Optional; empty means the router resolves the canonical from its registry
	// by Model id instead. Surfaced per-model in GET /v1/models, and accepted on
	// incoming requests of every service type: such a request is served as Model,
	// and the response names the model as the request did. One that also names
	// another Model is published but not accepted for this one (see
	// BuildModelPricingMap). Ignored on the "*" entry.
	CanonicalID string `yaml:"canonicalId"`

	// Type optionally overrides the service modality for this model. Reserved for
	// future single-process multi-modal serving; for now it must be empty or
	// equal to the service Type.
	Type string `yaml:"type"`

	// ModelInfo is optional per-model metadata surfaced in GET /v1/models
	// (architecture, context length, supported/default parameters, …). A
	// multi-model provider is usually heterogeneous, so each model can carry its
	// own metadata here. Resolution at render time: this entry's ModelInfo wins;
	// when nil the service-level service.modelInfo is used as a fallback (covers
	// a same-family catalog without repeating the block per entry). When set it
	// must be COMPLETE — the same required fields as service.modelInfo — so a
	// half-filled entry can never advertise a misleading capability set.
	ModelInfo *ModelInfo `yaml:"modelInfo"`

	// Billing optionally selects a non-token billing shape for this model
	// (per-image / per-video-second / per-unit-table). Empty/nil means per_token
	// (the existing chat/STT token billing). The fee is OutputUnits × OutputPrice
	// (the entry's price, in the service denomination); see
	// docs/design/multimodal-billing.md. NOTE (P1, incremental): the engine and
	// schema below are validated and unit-tested, but image/video request paths
	// are not yet wired — loadConfig still rejects modelPricing on those service
	// types, so a Billing block only takes effect once that wiring lands.
	Billing *BillingConfig `yaml:"billing"`

	// CacheTokenBilling optionally overrides the service-level cacheTokenBilling
	// discount for THIS model. nil falls back to the service-level config (so a
	// homogeneous catalog needs no per-model block). Lets a heterogeneous
	// multi-vendor provider apply each model's own cache-read discount (e.g.
	// Anthropic ~10% vs OpenAI ~25–50% of the input price). Surfaced per-model in
	// GET /v1/models. Same validation as the service-level block: divisor >= 1
	// when enabled.
	CacheTokenBilling *CacheTokenBillingConfig `yaml:"cacheTokenBilling"`

	// ModalityPricing optionally overrides the service-level modalityPricing
	// for THIS model (nil falls back to it). Published per-model in GET
	// /v1/models as pricing.modality_pricing. Not combinable with tiers or a
	// cache discount on this model.
	ModalityPricing *modalprice.Published `yaml:"modalityPricing,omitempty"`

	// InjectBodyFields is the per-model counterpart of service.injectBodyFields:
	// top-level key/value pairs merged into the forwarded chat body for requests
	// resolved to THIS model. It is deep-merged ON TOP of the service-level map
	// (this entry wins on leaf conflicts; see Service.EffectiveInjectBodyFields),
	// so a multi-model service can share routing (e.g. provider.sort) at the
	// service level while each model adds its own override — the canonical use is
	// a per-model OpenRouter provider.max_price cap, which a single service-level
	// map cannot express when models have different price floors. Same load-time
	// rules as the service-level field: broker-critical keys are rejected, the map
	// is normalized and verified JSON-serializable, and it is only supported for
	// the chatbot service type. Empty/unset means the service-level map applies
	// unchanged.
	InjectBodyFields map[string]interface{} `yaml:"injectBodyFields"`

	// StripBodyFields is the per-model counterpart of service.stripBodyFields:
	// top-level keys removed from the forwarded chat body for requests resolved to
	// THIS model. It is UNIONed with the service-level list (not deep-merged): the
	// effective strip set is every key named at either level (see
	// Service.EffectiveStripBodyFields), so a multi-model service can strip a param
	// globally while one model strips an extra param its backend rejects. Same
	// load-time rules as the service-level field: broker-critical keys are rejected
	// and it is only supported for the chatbot service type. Empty/unset means the
	// service-level list applies unchanged.
	StripBodyFields []string `yaml:"stripBodyFields"`

	// RequestProfile is the per-model counterpart of service.requestProfile and
	// overrides it for requests resolved to THIS model, so a multi-upstream
	// service can normalize only the entry its self-hosted engine serves.
	RequestProfile string `yaml:"requestProfile"`

	// AdditionalSecret is the per-model counterpart of service.additionalSecret:
	// outbound header name/value pairs (typically the upstream API key, e.g.
	// Authorization: "Bearer sk-...") attached to requests resolved to THIS model.
	// When set it REPLACES the service-level map wholesale for this model (NOT a
	// key-by-key merge) — see Service.EffectiveAdditionalSecret for why — so a
	// per-model block must list every header that model's upstream needs.
	// Empty/unset means the service-level map applies. The motivating case is an
	// upstream (e.g. dgrid) that requires a DIFFERENT API key per model, where the
	// service-level key can no longer be shared. json:"-" keeps the secret out of
	// any accidental struct marshal (defense-in-depth; nothing marshals it today).
	AdditionalSecret map[string]string `yaml:"additionalSecret" json:"-"`

	// TargetURL is the per-model counterpart of service.targetUrl: the upstream
	// base URL requests resolved to THIS model are forwarded to. Empty means the
	// service-level service.targetUrl applies. It lets ONE provider (one on-chain
	// service / one serving domain) front MULTIPLE distinct upstream hosts — e.g.
	// Alibaba Bailian and Minimax under the same broker — by pointing each model at
	// its own upstream, while per-model AdditionalSecret supplies that upstream's
	// API key. Only the base is swapped; the request path/query the broker appends
	// is preserved. Must be an absolute http(s) URL (see validateModelPricingEntry).
	TargetURL string `yaml:"targetUrl"`

	// ProviderIdentity is the per-model counterpart of service.providerIdentity: the
	// machine key of the upstream actually serving THIS model (e.g. "aliyun",
	// "minimax"). Empty means the service-level service.providerIdentity applies.
	// It exists so that when TargetURL fans one provider out to several upstreams,
	// the TEE routing proof and the usage-reconciliation rollup name the upstream a
	// request truly hit (see Service.EffectiveProviderIdentity), instead of tagging
	// every upstream with one provider-level identity. Normalized to a lowercase
	// machine key at load, exactly like the service-level field. For a centralized
	// provider it flows into the signed routing proof and GET /v1/models; for a
	// standard provider it feeds only the internal reconciliation rollup and stays
	// hidden from every external surface (same gating as the service-level field).
	ProviderIdentity string `yaml:"providerIdentity"`

	// ProviderName is the per-model, human-readable display companion to
	// ProviderIdentity (e.g. "OpenRouter", "Tencent"): the name shown for THIS
	// model's upstream in GET /v1/models and GET /v1/providers. Empty falls back
	// to the service-level service.providerName. It exists so a multi-upstream
	// provider can label each upstream correctly instead of stamping one
	// service-level name (e.g. "Aliyun") onto a model actually served by a
	// different upstream. Presentation only — not a trust signal, not normalized.
	ProviderName string `yaml:"providerName"`
}

// BillingMode selects how a model's per-request fee is computed. Empty defaults
// to per_token (existing chat/STT token billing). The others cover non-token
// modalities — see docs/design/multimodal-billing.md.
type BillingMode string

const (
	BillingModePerToken       BillingMode = "per_token"
	BillingModePerImage       BillingMode = "per_image"
	BillingModePerVideoSecond BillingMode = "per_video_second"
	BillingModePerUnitTable   BillingMode = "per_unit_table"
	// BillingModePerVideoToken is video-generation billing where the vendor
	// itself reports the billable token count (ByteDance Seedance's
	// usage.completion_tokens already bakes in BOTH input-reference-media
	// duration and output duration). OutputUnits is a straight passthrough of
	// the observed token count; the per-unit PRICE (not the unit count) is
	// what varies by resolution/reference-media-input tier — that variance is
	// configured in BillingConfig.TokenPriceTiers. Distinct from the general
	// BillingModePerToken (chat/LLM), whose only per-request-shape variance is
	// input-length tiering, not resolution/media-type — the wrong axis for a
	// video model.
	BillingModePerVideoToken BillingMode = "per_video_token"
)

// BillingUnitTier maps a (resolution, duration) combination to a fixed billable
// unit count — used by per_unit_table mode for bucketed video pricing (e.g.
// MiniMax: 768P×6s → 6 units, 768P×10s → 10 units, 1080P×6s → 12 units).
type BillingUnitTier struct {
	Resolution string `yaml:"resolution"`
	Duration   int64  `yaml:"duration"`
	Units      int64  `yaml:"units"`
}

// VideoTokenPriceTier prices ONE output-resolution tier of a per_video_token
// model.
//
// For ByteDance Seedance 2.5 — the vendor this mode exists for — every tier it
// currently serves takes multiplier 1, and configuring anything else UNDER-BILLS.
// Its published per-SECOND prices do differ by resolution ($0.103 for 480p vs
// $0.231 for 720p), but that difference is already the token COUNT: both divide
// by the same $10.7037 per 1M tokens to give 9,626 and 21,590 tokens/s (see
// common/videospec/seedance.go, which derives both from that one rate). The
// vendor reports that count itself, so discounting 480p HERE would apply the
// resolution twice and charge under half of what the vendor bills. 1080p is not
// a tier to price either: videospec records it as live-rejected, and Tier()
// snaps a 1080p request to 720p.
//
// So why the axis at all: a vendor CAN price a token differently by tier —
// Seedance's own sheet lists a dearer 1080p rate for whenever 1080p becomes
// servable — and without somewhere to put that, the only per-token price a
// broker can publish is a single flat one. Reach for a multiplier below 1 only
// against a vendor price sheet that states a different per-TOKEN rate for that
// tier, never to reflect a cheaper per-second one.
//
// The vendor's own table has a SECOND axis — a request carrying a video input
// is ~40% cheaper per token — and this struct deliberately does not. Nothing
// can reach it: the OpenAI Video API's only reference input is an IMAGE (see
// the translator's seedanceFirstFrame and common/videospec/seedance.go), so a
// client cannot signal a video reference, and the 0G router hardcodes the same
// dimension to false for the same reason. A configurable price for an
// unreachable cell would be published in GET /v1/models and never charged —
// a consumer quoting it would quote a price this broker does not honour. The
// dimension is still PUBLISHED (as a constant false) because that is how a
// consumer recognises a token-priced table; whoever exposes a video input adds
// the axis here, in videospec, and in the router together.
//
// Multiplier, not an absolute price, for the same reason per_video_second uses
// ResolutionMultipliers: the entry's OutputPrice stays the single per-token
// price everything else in the broker already advertises (the on-chain ceiling
// is the max over entries' OutputPrice), and a tier is a fraction of it. That
// makes the ceiling correct by construction — which is why validation caps
// Multiplier at 1: a tier ABOVE the advertised per-token price would be charged
// but never advertised.
//
// The published price for a tier is floor(Multiplier × OutputPrice) — see
// ScaledUnitPrice, which is the ONE definition both the /v1/models `variants`
// row and the settlement path use, so what a consumer multiplies by
// completion_tokens is the same number the broker charges.
type VideoTokenPriceTier struct {
	Resolution string `yaml:"resolution"`
	// Multiplier is this tier's share of the entry's OutputPrice, in (0, 1].
	Multiplier float64 `yaml:"multiplier"`
}

// BillingConfig describes how to turn request/response observables into billable
// OUTPUT units for a model; the final fee is OutputUnits × OutputPrice. Input
// tokens are unaffected (they apply to per_token only). The unit math lives in
// OutputUnits and is pure/testable; observable extraction (request vs response,
// per-vendor response normalizers) is a separate layer.
type BillingConfig struct {
	Mode BillingMode `yaml:"mode"`

	// ResolutionMultipliers maps a resolution token (e.g. "1080P" or "1280x720")
	// to a cost multiplier, for per_image / per_video_second. A resolution not in
	// the map bills at the baseline 1.0. Empty map → every resolution is 1.0.
	ResolutionMultipliers map[string]float64 `yaml:"resolutionMultipliers"`

	// Table is the (resolution, duration) → units lookup for per_unit_table.
	Table []BillingUnitTier `yaml:"table"`

	// TokenPriceTiers is the resolution → per-token price table for
	// per_video_token, and is rejected for every other mode. It is the ONLY
	// channel a tiered per-token price has to a consumer: the broker publishes
	// one `variants` row per entry in GET /v1/models and bills the matching
	// row's price itself, so an unpriced tier is not a display gap — it is the
	// model being unbillable downstream (see validateTokenPriceTiers).
	TokenPriceTiers []VideoTokenPriceTier `yaml:"tokenPriceTiers"`

	// Vendor names the upstream behind this model, so the broker can resolve what
	// that vendor will ACTUALLY render for a request — the clip length and the
	// resolution tier — before forwarding it, and hold the right amount against
	// the caller's balance. The rules themselves live in common/videospec; this is
	// only which set to use. A video create is billed asynchronously, minutes
	// later, so a gate with no answer here can only fall back to the
	// minimum-locked-balance floor (see #628).
	//
	// It is a statement about deployment, not a tunable: it must name the vendor
	// the configured targetUrl actually reaches. Unset, or a vendor videospec has
	// no rules for, means creates are forwarded unreserved and counted under
	// broker_video_reserve_skipped_total.
	Vendor string `yaml:"vendor"`
}

// BillingObservables are the resolved per-request inputs to the unit math.
// Seconds is the (effective) video duration; ImageCount the number of images;
// Resolution the resolution token used to pick a multiplier / table row.
type BillingObservables struct {
	Seconds    int64
	ImageCount int64
	Resolution string
	// CompletionTokens is the vendor-reported billable token count for
	// BillingModePerVideoToken (ByteDance Seedance's usage.completion_tokens).
	// Unused by every other mode.
	CompletionTokens int64
}

// normalizeResolution canonicalizes a resolution token for case- and
// whitespace-insensitive matching, so an operator's "1080P" multiplier key
// matches an upstream/client-reported "1080p" (or " 1080p "). Without this a
// trivial casing mismatch silently falls through to the 1.0 baseline and
// UNDERBILLS. Orientation is deliberately NOT canonicalized: "1280x720"
// (landscape) and "720x1280" (portrait) are distinct resolutions that may
// legitimately carry different multipliers.
func normalizeResolution(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// resolutionMultiplier returns the configured cost multiplier for a resolution,
// or the baseline 1.0 when unset/unknown. Matching is case/whitespace
// insensitive (see normalizeResolution); validateBillingConfig rejects keys
// that collide under that normalization, so the first match is unambiguous.
func (b *BillingConfig) resolutionMultiplier(resolution string) float64 {
	res := normalizeResolution(resolution)
	for k, m := range b.ResolutionMultipliers {
		if normalizeResolution(k) == res {
			return m
		}
	}
	return 1.0
}

// TokenPriceMultiplier returns the per-token price multiplier for an observed
// resolution tier, reporting whether a row covers it. Matching is
// case/whitespace-insensitive (see normalizeResolution); validateBillingConfig
// rejects rows that collide under it, so the first match is unambiguous.
//
// A miss is reported rather than defaulted to 1.0. The caller bills the
// unscaled OutputPrice — the advertised ceiling, so never an underbill — but it
// must be able to say so: an untabled tier means the /v1/models table has no row
// for this request either, so the consumer that pays this broker is pricing it
// from a fallback too.
func (b *BillingConfig) TokenPriceMultiplier(resolution string) (float64, bool) {
	res := normalizeResolution(resolution)
	for _, t := range b.TokenPriceTiers {
		if normalizeResolution(t.Resolution) == res {
			return t.Multiplier, true
		}
	}
	return 0, false
}

// MultiplierRat converts a configured multiplier to an exact rational.
//
// Through the SHORTEST decimal that round-trips the float, not through
// big.Rat.SetFloat64: the operator wrote `multiplier: 0.6`, and SetFloat64
// faithfully represents the binary double they got instead —
// 0.59999999999999997780 — which then renders as a published USD unit_price of
// "0.599999999999999978" and floors a native price to 59 wei per 100. The
// shortest round-tripping decimal is the number they actually typed. Reports
// false for a NaN/Inf multiplier; validation rejects those.
func MultiplierRat(multiplier float64) (*big.Rat, bool) {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(multiplier, 'g', -1, 64))
	if !ok {
		return nil, false
	}
	return r, true
}

// ScaledUnitPrice returns floor(multiplier × base): the per-unit price at one
// tier of a multiplier-shaped price table, in wei. It is deliberately the ONE
// definition of the WEI price — GET /v1/models publishes what it returns and the
// settlement path charges what it returns, so "unit_price × quantity" means the
// same amount on both sides rather than merely being intended to.
//
// The USD `variants` rows are a separate, exact-rational rendering of the same
// tier (multiplier × the per-unit USD price, no floor and no clamp), so on a
// rounding boundary they can name a slightly different number than the wei row.
// That is display, not settlement: every fee this broker charges is in wei, and
// wei is what this function defines.
//
// Floor, matching the direction the rest of the pricing pipeline rounds
// (pricefeed.USDPerMillionToWeiPerToken's quantization): never overstate what
// will be charged. Reports false for a multiplier big.Rat cannot represent
// (NaN/Inf); validation rejects those, so a false here is a caller bug, not
// operator input.
//
// One exception to the floor: a positive base never scales to 0. A sub-1-wei
// tier price is unrepresentable, and rounding it down means the model is served
// FREE at that tier — and worse than free, since the reserve gate multiplies by
// this too, so a zero price also stops concurrent creates from one wallet
// seeing each other. Clamping to 1 wei cannot break the advertised ceiling
// either: multipliers are capped at 1, so 1 wei is at most the base itself.
func ScaledUnitPrice(base *big.Int, multiplier float64) (*big.Int, bool) {
	rat, ok := MultiplierRat(multiplier)
	if !ok {
		return nil, false
	}
	rat.Mul(rat, new(big.Rat).SetInt(base))
	scaled := new(big.Int).Quo(rat.Num(), rat.Denom())
	if scaled.Sign() == 0 && base.Sign() > 0 {
		return big.NewInt(1), true
	}
	return scaled, true
}

// OutputUnits computes the billable output-unit count for the resolved
// observables. per_video_second floors at 1 (a generated clip is always ≥1
// effective unit); per_image returns the raw scaled count (0 images → 0 units,
// so a failed/empty generation is not charged); per_unit_table looks up the
// exact (resolution, duration) row and errors when absent (fail rather than
// mis-bill); per_video_token passes the vendor-reported token count straight
// through (TokenPriceTiers, which scales the PRICE by resolution, is what turns
// that count into a fee). per_token is billed elsewhere and is not a valid
// input here.
func (b *BillingConfig) OutputUnits(obs BillingObservables) (int64, error) {
	switch b.Mode {
	case BillingModePerVideoToken:
		if obs.CompletionTokens < 0 {
			return 0, fmt.Errorf("negative completion token count")
		}
		return obs.CompletionTokens, nil
	case BillingModePerImage:
		units, err := scaledUnits(obs.ImageCount, b.resolutionMultiplier(obs.Resolution))
		if err != nil {
			return 0, err
		}
		if units < 0 {
			units = 0
		}
		return units, nil
	case BillingModePerVideoSecond:
		units, err := scaledUnits(obs.Seconds, b.resolutionMultiplier(obs.Resolution))
		if err != nil {
			return 0, err
		}
		if units < 1 {
			units = 1
		}
		return units, nil
	case BillingModePerUnitTable:
		obsRes := normalizeResolution(obs.Resolution)
		for _, t := range b.Table {
			if normalizeResolution(t.Resolution) == obsRes && t.Duration == obs.Seconds {
				return t.Units, nil
			}
		}
		return 0, fmt.Errorf("no per_unit_table billing row for resolution=%q duration=%d", obs.Resolution, obs.Seconds)
	default:
		return 0, fmt.Errorf("OutputUnits is not defined for billing mode %q (per_token is billed by token count)", b.Mode)
	}
}

// maxBillableUnits bounds the unit count any single request may produce. It is
// far above any real video length × resolution multiplier (e.g. 15s × 8 = 120),
// so it only ever trips on a garbage observable or multiplier — at which point
// failing is correct (the alternative is an int64 overflow that wraps into a
// nonsense, possibly negative, fee).
const maxBillableUnits = 1 << 40 // ~1.1e12

// scaledUnits computes ceil(count × multiplier) as an int64, failing closed on a
// non-finite product or one exceeding maxBillableUnits rather than overflowing
// the int64 conversion (which would wrap to a garbage value the post-clamps miss).
func scaledUnits(count int64, multiplier float64) (int64, error) {
	v := math.Ceil(float64(count) * multiplier)
	if math.IsNaN(v) || math.IsInf(v, 0) || v > float64(maxBillableUnits) {
		return 0, fmt.Errorf("billable units out of range (count=%d, multiplier=%v)", count, multiplier)
	}
	return int64(v), nil
}

// NextBucketUnits returns the units of the NEXT bucket up from an observed
// (resolution, duration): the row for that resolution with the smallest duration
// that is still at least the observed one. Reports whether such a row exists.
//
// Selection is by DURATION, not by price. Picking the cheapest covering row would
// assume the table is monotonic — that a longer bucket never costs less — and
// nothing enforces that. An operator who discounts long clips (2K@5s = 50 units,
// 2K@10s = 20) would have a 4-second clip billed at the 10-second row, below the
// bucket that actually neighbours it. "Round up to the next bucket" is the rule a
// bucketed price list states, and it holds whatever shape the table has.
//
// This is what a bucketed price list means: a duration between buckets rounds UP to
// the next one. It exists because the alternative on a miss is MaxTableUnits, the
// most expensive row in the entire table across every resolution — which turns a
// duration the operator simply did not tabulate into a charge for a 4K 15-second
// clip. That cliff is reachable by any untabulated duration, and a vendor whose
// minimum shifts (MiniMax H3's floor moved 5 -> 4, its default request shape) drops
// the MOST COMMON request straight into it.
//
// Still never below the table: a row that covers the observation is by definition
// priced for at least as much output, so the provider cannot be underbilled.
func (b *BillingConfig) NextBucketUnits(resolution string, seconds int64) (int64, bool) {
	res := normalizeResolution(resolution)
	var (
		best    int64
		bestDur int64
		found   bool
	)
	for _, t := range b.Table {
		if normalizeResolution(t.Resolution) != res || t.Duration < seconds {
			continue
		}
		switch {
		case !found, t.Duration < bestDur:
			best, bestDur, found = t.Units, t.Duration, true
		case t.Duration == bestDur && t.Units > best:
			// Duplicate duration rows are a misconfiguration; take the dearer one
			// rather than letting row order decide how much the provider is paid.
			best = t.Units
		}
	}
	return best, found
}

// MaxTableUnits returns the largest units value in a per_unit_table, or 0 when the
// table is empty. It is the last-resort fee basis: NextBucketUnits handles an
// observation that some bucket still covers, so this is reached only when NO row
// covers it — either the observation is LONGER than every bucket configured for
// its resolution, or that resolution has no rows at all (a vendor emitting a size
// the operator never tabulated). In both cases undercharging below the table is
// the only alternative, so an untabulated resolution is billed at the dearest row
// in the WHOLE table until the operator adds it.
func (b *BillingConfig) MaxTableUnits() int64 {
	var max int64
	for _, t := range b.Table {
		if t.Units > max {
			max = t.Units
		}
	}
	return max
}

// validBillingModeForType reports whether a billing mode is allowed for a
// service type. per_token is valid everywhere (the default); the non-token modes
// are restricted to the modality whose output they price.
func validBillingModeForType(mode BillingMode, serviceType string) bool {
	if isVideoBillingMode(mode) {
		return serviceType == constant.ServiceTypeVideoGeneration
	}
	switch mode {
	case "", BillingModePerToken:
		return true
	case BillingModePerImage:
		return serviceType == constant.ServiceTypeTextToImage || serviceType == constant.ServiceTypeImageEditing
	default:
		return false
	}
}

// isVideoBillingMode reports whether a mode prices video-generation output.
//
// Called from three sites — validBillingModeForType above, the vendor check in
// validateBillingConfig, and validateVideoModelEntry — which each enumerated this
// set by hand until now. A mode present in some of those enumerations but not all
// looks fine in review, because the three do not fail the same way:
//
//   - missing from validBillingModeForType, a mode is rejected for every service
//     type: loud, found at once.
//   - missing from the vendor check, `vendor:` becomes ILLEGAL for that mode: a
//     model naming one fails config load and the broker does not start, while a
//     model omitting it loads with validateVideoVendor's warning never printed —
//     that warning sits behind this very branch, and it is the only thing that
//     says at STARTUP that creates will go out unreserved. The runtime
//     reason=unknown_vendor counter still fires, so the loss is the early notice,
//     not the visibility.
//   - missing from validateVideoModelEntry, the mode is rejected for video models
//     specifically, i.e. exactly where it was meant to be used.
//
// Adding a video mode HERE reaches all three at once. It must still be added to
// the BillingMode const block and to validateBillingConfig's known-mode switch,
// which lists every mode of every modality and so is not this set — but omitting
// it there fails loudly ("not a known billing mode"), which is the whole
// difference. The modes are not otherwise interchangeable; this predicate answers
// one question about them.
func isVideoBillingMode(mode BillingMode) bool {
	switch mode {
	case BillingModePerVideoSecond, BillingModePerUnitTable, BillingModePerVideoToken:
		return true
	default:
		return false
	}
}

// validateBillingConfig validates a per-model billing block against its service
// type. prefix labels errors (e.g. "service.modelPricing[0].billing").
func validateBillingConfig(prefix string, b *BillingConfig, serviceType string) error {
	switch b.Mode {
	case "", BillingModePerToken, BillingModePerImage, BillingModePerVideoSecond, BillingModePerUnitTable, BillingModePerVideoToken:
	default:
		return fmt.Errorf("invalid config: %s.mode %q is not a known billing mode", prefix, b.Mode)
	}
	if !validBillingModeForType(b.Mode, serviceType) {
		return fmt.Errorf("invalid config: %s.mode %q is not supported for service type %q", prefix, b.Mode, serviceType)
	}
	seenRes := make(map[string]string, len(b.ResolutionMultipliers))
	for res, mult := range b.ResolutionMultipliers {
		if mult <= 0 {
			return fmt.Errorf("invalid config: %s.resolutionMultipliers[%q] must be > 0, got %v", prefix, res, mult)
		}
		// Lookup is case/whitespace-insensitive; colliding keys would make the
		// matched multiplier depend on map iteration order, so reject at load.
		norm := normalizeResolution(res)
		if prev, dup := seenRes[norm]; dup {
			return fmt.Errorf("invalid config: %s.resolutionMultipliers has keys %q and %q that collide case/whitespace-insensitively", prefix, prev, res)
		}
		seenRes[norm] = res
	}
	// per_video_token's unit count is whatever the vendor reports
	// (usage.completion_tokens — see BillingConfig.OutputUnits, which does not
	// look at Resolution at all), so a multiplier here would be read, validated,
	// and then silently ignored while the operator believed they had priced 720p
	// below 480p. Refused for the same reason `table` is refused outside
	// per_unit_table, one block down: a knob that appears to work is worse than
	// one that is absent.
	//
	// Per-model price variance for a token-billed model lives in tokenPriceTiers,
	// which scales the PRICE rather than the count.
	if b.Mode == BillingModePerVideoToken && len(b.ResolutionMultipliers) > 0 {
		return fmt.Errorf("invalid config: %s.resolutionMultipliers is ignored by mode %q (the vendor reports the billable token count, so resolution does not scale it) — set per-resolution pricing in %s.tokenPriceTiers instead", prefix, BillingModePerVideoToken, prefix)
	}
	if b.Mode == BillingModePerUnitTable {
		if len(b.Table) == 0 {
			return fmt.Errorf("invalid config: %s.table must not be empty for mode %q", prefix, BillingModePerUnitTable)
		}
		seen := make(map[string]struct{}, len(b.Table))
		for i, t := range b.Table {
			if t.Resolution == "" {
				return fmt.Errorf("invalid config: %s.table[%d].resolution is required", prefix, i)
			}
			if t.Duration <= 0 {
				return fmt.Errorf("invalid config: %s.table[%d].duration must be > 0, got %d", prefix, i, t.Duration)
			}
			if t.Units <= 0 {
				return fmt.Errorf("invalid config: %s.table[%d].units must be > 0, got %d", prefix, i, t.Units)
			}
			key := normalizeResolution(t.Resolution) + "\x00" + fmt.Sprint(t.Duration)
			if _, dup := seen[key]; dup {
				return fmt.Errorf("invalid config: %s.table has a duplicate (resolution=%q, duration=%d) row (resolution matched case/whitespace-insensitively)", prefix, t.Resolution, t.Duration)
			}
			seen[key] = struct{}{}
		}
	} else if len(b.Table) > 0 {
		return fmt.Errorf("invalid config: %s.table is only valid for mode %q", prefix, BillingModePerUnitTable)
	}
	if b.Mode == BillingModePerVideoToken {
		if err := validateTokenPriceTiers(prefix, b); err != nil {
			return err
		}
	} else if len(b.TokenPriceTiers) > 0 {
		return fmt.Errorf("invalid config: %s.tokenPriceTiers is only valid for mode %q", prefix, BillingModePerVideoToken)
	}
	if isVideoBillingMode(b.Mode) {
		validateVideoVendor(prefix, b)
	} else if b.Vendor != "" {
		return fmt.Errorf("invalid config: %s.vendor is only valid for the video billing modes", prefix)
	}
	return nil
}

// validateTokenPriceTiers validates a per_video_token model's price table.
//
// An EMPTY table warns loudly rather than failing, for the reason
// validateVideoVendor states one function down: per_video_token already shipped,
// so a deployment running it today must keep running after a binary upgrade with
// an unchanged config. Refusing to boot would take the whole provider offline
// over a table that has a safe runtime answer — every request bills the entry's
// unscaled outputPrice, metered as
// broker_video_table_miss_total{reason="token_tier_uncovered"}.
//
// It is loud because the consequence is not local. With no table the /v1/models
// feed carries no video_token-unit `variants` row, and a consumer classifies a
// model's billing shape by those rows — the 0G router recognises a token-priced
// table only that way. Left with the flat `video` scalar it either refuses the
// model outright or bills it as a per-SECOND rate, which for a token-billed
// model is off by the vendor's tokens-per-second (~21,600 for 720p Seedance).
// The `video_unit` field this broker also publishes says the right thing, but
// it is new, so no deployed consumer can be assumed to read it.
//
// ROWS, once present, are validated strictly: a malformed row is a typo the
// operator can fix now, not an upgrade they are midway through. Rows naming a
// tier the configured vendor never renders are then dropped — see
// dropUnreachableTokenTiers.
func validateTokenPriceTiers(prefix string, b *BillingConfig) error {
	tiers := b.TokenPriceTiers
	if len(tiers) == 0 {
		log.Printf("[CONFIG] %s.tokenPriceTiers is empty for mode %q: GET /v1/models will publish no per-token price row, so a consumer can only read this model's flat `video` price as a per-SECOND rate — off by this vendor's tokens-per-second. Every request bills the unscaled outputPrice until a table is set. Add one row per resolution tier the vendor serves.", prefix, BillingModePerVideoToken)
		return nil
	}
	for i, t := range tiers {
		// Checked AFTER normalization so a whitespace-only row is rejected too: it
		// normalizes to "", which is exactly what VideoBillingTier returns for "the
		// request determined no tier" — so such a row would silently become the
		// price of every unresolvable request.
		if normalizeResolution(t.Resolution) == "" {
			return fmt.Errorf("invalid config: %s.tokenPriceTiers[%d].resolution is required", prefix, i)
		}
		// > 1 is refused, not clamped: the entry's OutputPrice is what the broker
		// advertises on-chain as the per-token price, and a tier above it would be
		// charged without ever having been advertised.
		if !(t.Multiplier > 0) || t.Multiplier > 1 {
			return fmt.Errorf("invalid config: %s.tokenPriceTiers[%d].multiplier must be in (0, 1] — it is this tier's share of the entry's outputPrice, which is the advertised per-token ceiling — got %v", prefix, i, t.Multiplier)
		}
	}
	// Drop unreachable rows BEFORE the duplicate check, so the check runs over
	// exactly the rows that will be billed and published.
	dropUnreachableTokenTiers(prefix, b)
	seen := make(map[string]struct{}, len(b.TokenPriceTiers))
	for _, t := range b.TokenPriceTiers {
		// Every surviving row is already normalized, so this compares the same
		// spellings the lookup and the published feed will use.
		if _, dup := seen[t.Resolution]; dup {
			return fmt.Errorf("invalid config: %s.tokenPriceTiers has a duplicate resolution=%q row (matched case/whitespace-insensitively)", prefix, t.Resolution)
		}
		seen[t.Resolution] = struct{}{}
	}
	return nil
}

// dropUnreachableTokenTiers keeps only the rows a request can actually land on,
// normalizing their spelling to the vendor's own tier token, and reports each row
// it removes.
//
// A tier row is matched against VideoBillingTier's output, which is
// spec.Tier(size) — one canonical token per vendor. So a row naming anything else
// can never be selected: not a typo ("720"), not 1080p on a Seedance that rejects
// it, and not a pixel size like "1280x720" (the request path snaps one to a tier,
// but a TABLE KEY is not a request).
//
// Such a row is DROPPED, not merely warned about, because leaving it in the table
// publishes it. GET /v1/models would carry a real unit_price for a tier this
// broker never charges at — a consumer quoting a 1080p job at that row's 0.25×
// while settlement snaps the request to 720p and charges 1× is a 4x divergence
// between the quote and the bill. That is precisely the harm
// VideoTokenPriceTier's doc refuses to accept for the has-video-input axis, and
// the resolution axis has no reason to be treated differently.
//
// Dropping is also why a pixel-size row is not quietly resolved onto its tier
// instead: "1280x720" and "1080p" both resolve to 720p on Seedance, one because
// it means that tier and one because it is REJECTED and falls to the default —
// so honouring the first would mean a 1080p row silently repricing every 720p
// request.
//
// Removal is reported rather than fatal, for validateVideoVendor's reason:
// videospec can lag a vendor that has just opened a tier, and refusing to boot
// over that is worse than the row it is complaining about. The row could not have
// been billed either way.
//
// No vendor rules recorded means there is nothing to check a row against, so
// every row is kept with its spelling normalized — the same degraded-but-working
// state a deployment with no `vendor:` already has everywhere else.
func dropUnreachableTokenTiers(prefix string, b *BillingConfig) {
	spec, haveSpec := videospec.Get(videospec.Vendor(b.Vendor))
	kept := b.TokenPriceTiers[:0]
	for _, t := range b.TokenPriceTiers {
		norm := normalizeResolution(t.Resolution)
		if !haveSpec {
			t.Resolution = norm
			kept = append(kept, t)
			continue
		}
		if resolved := spec.Tier(t.Resolution); normalizeResolution(resolved) != norm {
			log.Printf("[CONFIG] %s.tokenPriceTiers: dropping resolution %q — it is not a tier vendor %q renders (its rules resolve that size to %q), so no request could ever be priced by it, and publishing it in GET /v1/models would quote consumers a price this broker never charges. Fix the spelling, or record the tier in common/videospec if the vendor has started serving it.",
				prefix, t.Resolution, b.Vendor, resolved)
			continue
		}
		t.Resolution = norm
		kept = append(kept, t)
	}
	b.TokenPriceTiers = kept
}

// validateVideoVendor reports, at load, whether this model can be reserved for
// before its creates are forwarded. It does not FAIL on a gap: a deployment that
// works today must keep working after upgrading, and an unreserved create is the
// behaviour it already has. It says so loudly instead, once, with the fix.
// (stdlib log: the structured logger isn't up at config-load time.)
func validateVideoVendor(prefix string, b *BillingConfig) {
	if b.Vendor == "" {
		log.Printf("[CONFIG] %s.vendor is unset: the broker cannot tell what this upstream will render, so every create is forwarded WITHOUT a pre-flight reserve and is gated only by the minimum locked balance. Set it to the vendor behind targetUrl (see common/videospec for the recorded ones).", prefix)
		return
	}
	if _, ok := videospec.Get(videospec.Vendor(b.Vendor)); !ok {
		log.Printf("[CONFIG] %s.vendor %q has no rules recorded in common/videospec, so every create is forwarded WITHOUT a pre-flight reserve. Record that vendor's duration/tier rules there.", prefix, b.Vendor)
	}
}

// HasMultiModelPricing returns true if this service has per-model pricing configured.
func (s *Service) HasMultiModelPricing() bool {
	// Read the derived map (built in validate()), not the raw slice, so this
	// predicate cannot disagree with GetModelPricing/IsModelAllowed: if the map
	// is not built the service degrades to single-model (on-chain price) rather
	// than rejecting every request.
	return len(s.modelPricingMap) > 0
}

// GetModelPricing returns the pricing entry for a specific model. Resolution
// order: exact match first, then the wildcard ("*") entry if configured, else
// nil. This mirrors IsModelAllowed so a model that passes the allowlist always
// resolves to a pricing entry. On a model served by several upstreams the exact
// match is the cheapest entry (see BuildModelPricingMap) — callers that need a
// specific upstream must go through GetModelPricingFor with its identity.
func (s *Service) GetModelPricing(model string) *ModelPricingEntry {
	if s.modelPricingMap == nil {
		return nil
	}
	if entry, ok := s.modelPricingMap[model]; ok {
		return entry
	}
	if entry, ok := s.modelPricingMap[ModelWildcard]; ok {
		return entry
	}
	return nil
}

// getModelPricingFor resolves a request's pricing entry using the upstream
// identity that selected it, so a canonical model served by several upstreams
// picks the EXACT entry the router named (via config.UpstreamIdentityHeader).
// A non-empty identity keys the (model, identity) composite index; an empty
// identity — single-entry models, decentralized/single-upstream providers, and
// every path predating multi-upstream — falls through to GetModelPricing, so its
// behavior is byte-identical to before. A non-empty identity that matches no
// entry also falls back to GetModelPricing (cheapest-entry/wildcard): the
// request path only reaches here after ResolveRequestedModel already admitted
// the (model, identity) pair, so a miss is an invariant break, and the
// cheapest-entry fallback bills at the lowest BASE output price among the
// model's entries (see cheaperThan for what that does and does not bound).
func (s *Service) GetModelPricingFor(model, identity string) *ModelPricingEntry {
	if identity != "" && s.modelPricingByIdentity != nil {
		if e, ok := s.modelPricingByIdentity[model+"\x00"+identity]; ok {
			return e
		}
	}
	return s.GetModelPricing(model)
}

// CanonicalIDOf is the canonical id GET /v1/models publishes for entry: its own,
// else the service's.
func (s *Service) CanonicalIDOf(entry *ModelPricingEntry) string {
	if entry.CanonicalID != "" {
		return entry.CanonicalID
	}
	return s.CanonicalID
}

// IsCanonicalID reports whether name is a canonical id published for one of the
// ModelPricing entries.
func (s *Service) IsCanonicalID(name string) bool {
	_, ok := s.modelCanonicalMap[name]
	return ok
}

// modelNamed returns the Model that an alias or a canonical id stands for.
func (s *Service) modelNamed(name string) (string, bool) {
	if entry, ok := s.modelAliasMap[name]; ok {
		return entry.Model, true
	}
	model, ok := s.modelCanonicalMap[name]
	return model, ok
}

// BuildModelPricingMap rebuilds the derived per-model lookup map from the
// ModelPricing slice and stores it on the Service, returning an error on
// duplicate model ids. It is the single source of truth for the lookup map:
// loadConfig calls it after per-entry validation, and tests use it to construct
// a usable multi-model Service without a full config file.
//
// It does NOT validate prices/denomination/tiers — callers that rely on the
// MaxModelPrices* helpers or on per-model billing must validate the entries
// first (loadConfig does). The map stores pointers into the ModelPricing slice,
// so the slice must not be reallocated after this call.
func (s *Service) BuildModelPricingMap() error {
	m := make(map[string]*ModelPricingEntry, len(s.ModelPricing))
	byIdentity := make(map[string]*ModelPricingEntry, len(s.ModelPricing))
	for i := range s.ModelPricing {
		entry := &s.ModelPricing[i]
		// Effective identity via the ONE helper cheaperThan's tie-break also uses:
		// that tie-break is only a total order while the string it compares is the
		// same string this duplicate check rejects on. Two copies drifting would let
		// two siblings pass here yet tie there, and the pick would silently revert to
		// yaml order. Reject only a TRUE duplicate of the same (model, identity), so
		// existing unique-model configs still reject same-id dups byte-identically,
		// while two same-model entries at distinct upstreams are allowed.
		eff := s.effectiveIdentityOf(entry)
		key := entry.Model + "\x00" + eff
		if _, ok := byIdentity[key]; ok {
			if eff == "" {
				return fmt.Errorf("duplicate model %q in modelPricing", entry.Model)
			}
			return fmt.Errorf("duplicate model %q with providerIdentity %q in modelPricing", entry.Model, eff)
		}
		byIdentity[key] = entry
		// The model-only lookup (GetModelPricing, the allowlist, wildcard checks,
		// and the identity-less resolution path) holds the CHEAPEST entry. For a
		// single-entry model that is the entry, byte-identical to before. For a
		// multi-entry model it is what lets a request that names no upstream be
		// SERVED rather than rejected: no OpenAI-compatible client knows to send
		// X-0G-Upstream, so a direct caller could otherwise never reach a model
		// its provider happens to serve from two hosts. Because every
		// identity-agnostic accessor reads this one map — price, targetUrl,
		// additionalSecret, providerIdentity — such a request is billed at, routed
		// to, and labeled with the SAME entry.
		//
		// Cheapest rather than first-wins so the pick cannot change silently when
		// an operator reorders the yaml. "Cheapest" is by base price only — see
		// cheaperThan for the tier/cache/crossing-price cases it does not cover.
		if cur, ok := m[entry.Model]; !ok || s.cheaperThan(entry, cur) {
			m[entry.Model] = entry
		}
	}
	// Build the alias index after every model id is known, so an alias can be
	// checked against the full model-id set. An alias colliding with a model id
	// or another alias is rejected: resolution would otherwise depend on lookup
	// order and could bill/forward the wrong model.
	aliases := make(map[string]*ModelPricingEntry)
	for i := range s.ModelPricing {
		entry := &s.ModelPricing[i]
		for _, alias := range entry.ModelAliases {
			if alias == ModelWildcard {
				return fmt.Errorf("modelPricing alias %q is the reserved wildcard sentinel", alias)
			}
			if _, ok := m[alias]; ok {
				return fmt.Errorf("modelPricing alias %q collides with a model id", alias)
			}
			if _, ok := aliases[alias]; ok {
				return fmt.Errorf("duplicate modelPricing alias %q", alias)
			}
			aliases[alias] = entry
		}
	}
	// A published canonical id is a name clients send. One that also names another
	// model could mean either, so it is not accepted in requests as this model; it
	// stays published, and a config that has one still loads. Entries of one model at
	// several upstreams share theirs.
	canonicals := make(map[string]string)
	ambiguous := make(map[string]bool)
	for i := range s.ModelPricing {
		entry := &s.ModelPricing[i]
		id := s.CanonicalIDOf(entry)
		if id == "" || entry.Model == ModelWildcard {
			continue
		}
		var owner string
		if other, ok := m[id]; ok {
			owner = other.Model
		} else if other, ok := aliases[id]; ok {
			owner = other.Model
		} else if other, ok := canonicals[id]; ok && other != entry.Model {
			owner = other
			ambiguous[id] = true // it is neither's own name, so it goes to neither
		} else {
			owner = entry.Model
		}
		if owner != entry.Model {
			log.Printf("[CONFIG] canonicalId %q names two modelPricing models, %q and %q: a request can use it only where it is a model's own name or alias. Give each model its own canonicalId (one without takes service.canonicalId)", id, owner, entry.Model)
			continue
		}
		canonicals[id] = entry.Model
	}
	for id := range ambiguous {
		delete(canonicals, id)
	}
	s.modelPricingMap = m
	s.modelPricingByIdentity = byIdentity
	s.modelAliasMap = aliases
	s.modelCanonicalMap = canonicals
	return nil
}

// cheaperThan reports whether candidate should replace incumbent as the entry an
// identity-less request resolves to. Ordering is (outputPrice, inputPrice,
// effective providerIdentity) ascending. Output leads because it dominates the
// bill in the modalities that can have several upstreams (chatbot generation,
// speech-to-text transcripts).
//
// The identity tie-break is what makes the ordering total. Equal-priced siblings
// are the natural capacity fan-out config — two hosts of one vendor at one price —
// and that is exactly where an operator reorders the yaml. Falling back to config
// order there would silently move all header-less traffic, its targetUrl, its
// upstream credential and its provider_identity label to the other host, which is
// the failure this pick exists to prevent. BuildModelPricingMap rejects duplicate
// (model, identity) pairs, so two siblings can never tie on identity too.
//
// An entry whose price does not parse never wins, and never keeps a parseable
// entry out either — so the pick among the parseable ones is the same whatever
// order an unparseable neighbour sits in. loadConfig validates every price before
// BuildModelPricingMap runs, so this only covers Services built directly (tests,
// partially-built configs); it is not a state a deployment reaches.
//
// WHAT THIS DOES NOT PROMISE. It ranks the entries' BASE per-token prices, and
// that is not always the cheapest actual bill:
//
//   - Tiers are ignored. An entry with a lower base output price and a 2x
//     long-context tier multiplier is picked over a sibling with a higher base and
//     no multiplier, and then bills more on a long prompt.
//   - CacheTokenBilling is ignored, so a cache-heavy workload can be cheaper on
//     the entry with the higher base price.
//   - Crossing pairs (one cheaper on output, dearer on input) bill an input-heavy
//     request above what the sibling would have. No single scalar fixes that: the
//     token counts are not known at admission time.
//
// Differing billing.mode is NOT a hazard here even though it would make the
// numbers incomparable (neuron-per-second vs neuron-per-token): mode is
// video-generation-only, and validateModelUpstream rejects a per-model
// providerIdentity on video, so two entries of one video model cannot coexist —
// they collide on (model, "") and fail config load.
//
// What the ordering does buy is a pick that does not depend on yaml ordering, so
// reordering the config can never silently move traffic or change what a request
// costs.
func (s *Service) cheaperThan(candidate, incumbent *ModelPricingEntry) bool {
	cOut, cIn := s.entryPriceRats(candidate)
	if cOut == nil {
		return false
	}
	iOut, iIn := s.entryPriceRats(incumbent)
	if iOut == nil {
		// Incumbent is unparseable and the candidate is not: the candidate wins, so
		// an unparseable entry cannot hold the slot just by being earlier.
		return true
	}
	if cmp := cOut.Cmp(iOut); cmp != 0 {
		return cmp < 0
	}
	// Both input prices present: compare them. One present beats one absent. BOTH
	// absent falls through to the identity tie-break rather than returning false in
	// each direction, which would put the pick back on config order and make this
	// ordering non-total.
	switch {
	case cIn != nil && iIn != nil:
		if cmp := cIn.Cmp(iIn); cmp != 0 {
			return cmp < 0
		}
	case cIn == nil && iIn != nil:
		return false
	case cIn != nil && iIn == nil:
		return true
	}
	return s.effectiveIdentityOf(candidate) < s.effectiveIdentityOf(incumbent)
}

// modelEntriesPerModel counts configured entries per public model id. Built on
// demand at config load rather than stored on the Service: the only reader is the
// load-time warning below, and a stored counterpart (modelEntryCount) already
// outlived its single reader once.
func (s *Service) modelEntriesPerModel() map[string]int {
	counts := make(map[string]int, len(s.ModelPricing))
	for i := range s.ModelPricing {
		counts[s.ModelPricing[i].Model]++
	}
	return counts
}

// effectiveModelInfoOf is the entry's own ModelInfo, falling back to the
// service-level one — the same rule ModelExpirationFor and EffectiveModelInfoFor
// apply, so a load-time check reasoning about the gate sees what the gate sees.
func (s *Service) effectiveModelInfoOf(e *ModelPricingEntry) *ModelInfo {
	if e.ModelInfo != nil {
		return e.ModelInfo
	}
	return s.ModelInfo
}

// hasSiblingOutliving reports whether another entry for the same model would
// still be servable once mi's expiry has passed — no expiry of its own, or a
// later one. mi is cheapest's EFFECTIVE ModelInfo: a sibling with no ModelInfo of
// its own inherits the same service-level expiry, so it does NOT outlive the
// cheapest entry, and treating "no per-entry ModelInfo" as "no expiry" would warn
// on a whole-id retirement.
//
// Dates come from ModelInfo.expiresAt, parsed once by ModelInfo.Validate in the
// per-entry loop that runs before this — no second parser, and no unparseable
// case to handle. A zero expiresAt is "no expiry".
func (s *Service) hasSiblingOutliving(cheapest *ModelPricingEntry, mi *ModelInfo) bool {
	deadline := mi.expiresAt
	if deadline.IsZero() {
		return false
	}
	for i := range s.ModelPricing {
		sib := &s.ModelPricing[i]
		if sib == cheapest || sib.Model != cheapest.Model {
			continue
		}
		sibMI := s.effectiveModelInfoOf(sib)
		if sibMI == nil || sibMI.expiresAt.IsZero() || sibMI.expiresAt.After(deadline) {
			return true
		}
	}
	return false
}

// effectiveIdentityOf is the entry's providerIdentity, falling back to the
// service-level one — the same rule BuildModelPricingMap keys its composite index
// by, so the values it returns are unique per (model, entry) and make cheaperThan
// a total order.
func (s *Service) effectiveIdentityOf(e *ModelPricingEntry) string {
	if e.ProviderIdentity != "" {
		return e.ProviderIdentity
	}
	return s.ProviderIdentity
}

// entryPriceRats parses an entry's (output, input) prices in whichever
// denomination the service is configured for. big.Rat reads both the NATIVE
// integer neuron strings and the USD decimal strings, so one parser covers both.
// A nil component means unset or unparseable, which makes cheaperThan treat the
// entry as never-cheapest. In a deployment that never happens: loadConfig
// validates every price, and derives a USD video entry's USD fields, in the
// per-entry loop that runs BEFORE BuildModelPricingMap. It is reachable only for
// a Service built directly in a test.
func (s *Service) entryPriceRats(e *ModelPricingEntry) (out, in *big.Rat) {
	outStr, inStr := e.OutputPrice, e.InputPrice
	if s.IsUSDDenominated() {
		outStr, inStr = e.OutputPriceUSDPerMillionTokens, e.InputPriceUSDPerMillionTokens
	}
	out, _ = new(big.Rat).SetString(outStr)
	in, _ = new(big.Rat).SetString(inStr)
	return out, in
}

// ResolveRequestedModel maps a client-supplied model id to its pricing entry.
// Resolution order: exact Model id, then a configured alias or canonicalId, then
// the wildcard ("*") catch-all. It returns the matched entry, the model id to
// record for billing and metrics (the requested id for a wildcard match so wildcard
// attribution is preserved; entry.Model for any other), and whether the model is
// allowed.
//
// When multi-model pricing is not configured the service serves a single model;
// the request id is allowed as-is and returned unchanged (entry nil).
//
// identity disambiguates two entries sharing one canonical model id at different
// upstreams (the router sends it via UpstreamIdentityHeader): non-empty selects
// the (model, identity) entry (miss → ErrModelNotFound); empty selects the entry
// with the lowest BASE price for the model (see cheaperThan), so a caller that
// names no upstream is served rather than rejected. err is nil on success.
func (s *Service) ResolveRequestedModel(requested, identity string) (entry *ModelPricingEntry, resolved string, err error) {
	if !s.HasMultiModelPricing() {
		return nil, requested, nil
	}
	// "*" is a pricing sentinel, never a selectable model — a literal request for
	// it would hit the wildcard entry and be forwarded verbatim upstream.
	if requested == ModelWildcard {
		return nil, requested, ErrModelNotFound
	}
	// Non-empty identity: resolve the alias to its canonical id first, then the
	// composite (model, identity) entry. A miss is not-found — no alias/wildcard
	// fallback, because the caller named a specific upstream.
	if identity != "" {
		name := requested
		if model, hit := s.modelNamed(requested); hit {
			name = model
		}
		if e, hit := s.modelPricingByIdentity[name+"\x00"+identity]; hit {
			return e, e.Model, nil
		}
		return nil, requested, ErrModelNotFound
	}
	// Empty identity: the model-keyed map, which holds the cheapest entry when a
	// model has several upstreams (see BuildModelPricingMap).
	if e, hit := s.modelPricingMap[requested]; hit {
		return e, e.Model, nil
	}
	// An alias or canonicalId resolves to its Model and then through the SAME map —
	// the shape the identity branch above already uses — NOT to the entry that
	// declared it. Returning the declaring entry would break the one invariant
	// this whole mechanism rests on: every identity-agnostic accessor
	// (GetModelPricingFor, EffectiveTargetURLFor, EffectiveAdditionalSecretFor,
	// EffectiveProviderIdentityFor, EffectiveModelInfoFor, ModelExpirationFor)
	// re-resolves from the Model via this map, so a declaring entry that is
	// not the cheapest sibling would be admitted and have its upstreamModel
	// forwarded, while the route, the credential and the price came from the other
	// host. For a single-entry model — every alias config that exists today — the
	// two are the same entry and this is byte-identical.
	// BuildModelPricingMap inserts every entry's Model, and both names are only
	// indexed from an entry in the slice, so this lookup always hits.
	if model, hit := s.modelNamed(requested); hit {
		e := s.modelPricingMap[model]
		return e, e.Model, nil
	}
	if e, hit := s.modelPricingMap[ModelWildcard]; hit {
		return e, requested, nil
	}
	return nil, requested, ErrModelNotFound
}

// UpstreamModelFor returns the model id to forward upstream for an already
// resolved entry: the entry's UpstreamModel when set, otherwise its Model. The
// wildcard catch-all has no concrete id, so callers must forward the requested
// id verbatim for it (entry.Model == "*"); this returns "*" for that case and
// the caller is expected to skip the rewrite.
func (e *ModelPricingEntry) UpstreamModelFor() string {
	if e.UpstreamModel != "" {
		return e.UpstreamModel
	}
	return e.Model
}

// HasWildcardModel reports whether a catch-all ("*") pricing entry is configured.
func (s *Service) HasWildcardModel() bool {
	if s.modelPricingMap == nil {
		return false
	}
	_, ok := s.modelPricingMap[ModelWildcard]
	return ok
}

// ServedViaWildcard reports whether `model` is allowed ONLY because a wildcard
// ("*") catch-all entry is configured — i.e. it has no explicit per-model
// entry. Callers use it to surface wildcard-priced traffic for operator audit
// (the wildcard price is applied to a model the operator never enumerated).
func (s *Service) ServedViaWildcard(model string) bool {
	if s.modelPricingMap == nil {
		return false
	}
	if _, exact := s.modelPricingMap[model]; exact {
		return false
	}
	_, wild := s.modelPricingMap[ModelWildcard]
	return wild
}

// HasExactModelPricing reports whether model has its OWN enumerated pricing
// entry — the wildcard ("*") entry does NOT count. Metrics use this to keep
// label values bounded to operator-enumerated ids: on a serve-all (wildcard)
// deployment IsModelAllowed admits arbitrary user strings, which must never
// become Prometheus label values (unbounded series).
func (s *Service) HasExactModelPricing(model string) bool {
	if model == ModelWildcard {
		return false
	}
	_, ok := s.modelPricingMap[model]
	return ok
}

// IsModelAllowed returns true if the model is in the pricing allowlist.
// Always returns true if multi-model pricing is not configured, or if a
// wildcard ("*") entry is present (serve-all mode).
func (s *Service) IsModelAllowed(model string) bool {
	if !s.HasMultiModelPricing() {
		return true
	}
	if _, ok := s.modelPricingMap[ModelWildcard]; ok {
		return true
	}
	_, ok := s.modelPricingMap[model]
	return ok
}

// maxTierMultipliers returns the highest input/output multiplier fractions
// (each as numerator/denominator) across the effective tier set for this entry
// (the entry's own tiers, or serviceTiers when the entry has none). Returns
// (1/1, 1/1) when no tiers apply. Used to size the on-chain advertised ceiling
// so it covers the worst-case tiered price. Fractions are compared by
// cross-multiplication (all denominators are >= 1 via Effective*Multiplier).
func (e *ModelPricingEntry) maxTierMultipliers(serviceTiers []PricingTier) (inNum, inDen, outNum, outDen int64) {
	tiers := e.Tiers
	if len(tiers) == 0 {
		tiers = serviceTiers
	}
	inNum, inDen, outNum, outDen = 1, 1, 1, 1
	for _, t := range tiers {
		if n, d := t.EffectiveInputMultiplier(); n*inDen > inNum*d { // n/d > inNum/inDen
			inNum, inDen = n, d
		}
		if n, d := t.EffectiveOutputMultiplier(); n*outDen > outNum*d {
			outNum, outDen = n, d
		}
	}
	return inNum, inDen, outNum, outDen
}

// maxModalityFactors is the largest multiple of this entry's input / output
// price its effective modality shape (its own, else serviceModality) can bill
// a token at (1/1 each when it has none). It is folded into the on-chain
// ceiling for the same reason tiers are: the ceiling is advertised as the
// worst-case per-token price of every served model, a consumer budgets a
// request off it, and GetBillingPrices bills at it whenever the per-model
// entry cannot be resolved — so a blended per-token price above it would be a
// settled charge nobody was ever quoted. Validation already parsed the shape;
// an unparsable one here is treated as flat.
func (e *ModelPricingEntry) maxModalityFactors(serviceModality *modalprice.Published) (in, out *big.Rat) {
	m := serviceModality
	if e.ModalityPricing != nil {
		m = e.ModalityPricing
	}
	p, _ := m.Parse()
	return p.MaxFactors()
}

// MaxModelPricesNative returns the maximum tier-adjusted InputPrice and
// OutputPrice (neuron) across all NATIVE model pricing entries. serviceTiers is
// the service-level tier fallback for entries without their own tiers.
// Precondition: every entry's prices have already been validated as parseable
// integers (validate() enforces this before the only call site).
func (s *Service) MaxModelPricesNative(serviceTiers []PricingTier, serviceModality *modalprice.Published) (maxInput, maxOutput string) {
	maxIn := big.NewInt(0)
	maxOut := big.NewInt(0)
	for i := range s.ModelPricing {
		entry := &s.ModelPricing[i]
		inNum, inDen, outNum, outDen := entry.maxTierMultipliers(serviceTiers)
		modIn, modOut := entry.maxModalityFactors(serviceModality)
		if v, ok := new(big.Int).SetString(entry.InputPrice, 10); ok {
			v.Mul(v, big.NewInt(inNum))
			v.Div(v, big.NewInt(inDen))
			v.Mul(v, modIn.Num())
			v.Div(v, modIn.Denom())
			if v.Cmp(maxIn) > 0 {
				maxIn = v
			}
		}
		if v, ok := new(big.Int).SetString(entry.OutputPrice, 10); ok {
			v.Mul(v, big.NewInt(outNum))
			v.Div(v, big.NewInt(outDen))
			v.Mul(v, modOut.Num())
			v.Div(v, modOut.Denom())
			if v.Cmp(maxOut) > 0 {
				maxOut = v
			}
		}
	}
	return maxIn.String(), maxOut.String()
}

// MaxModelUSDPrices returns the maximum tier-adjusted USD-per-1M-token input and
// output prices (decimal strings) across all USD model pricing entries. Feeds
// the service-level USD price so the existing price-feed machinery advertises an
// on-chain ceiling covering every served model at its worst-case tier.
// Precondition: every entry's USD prices have already been validated as
// non-negative decimals (validate() enforces this before the only call site).
func (s *Service) MaxModelUSDPrices(serviceTiers []PricingTier, serviceModality *modalprice.Published) (maxInput, maxOutput string) {
	maxIn := new(big.Rat)
	maxOut := new(big.Rat)
	for i := range s.ModelPricing {
		entry := &s.ModelPricing[i]
		inNum, inDen, outNum, outDen := entry.maxTierMultipliers(serviceTiers)
		modIn, modOut := entry.maxModalityFactors(serviceModality)
		if r, ok := new(big.Rat).SetString(entry.InputPriceUSDPerMillionTokens); ok {
			r.Mul(r, big.NewRat(inNum, inDen))
			r.Mul(r, modIn)
			if r.Cmp(maxIn) > 0 {
				maxIn = r
			}
		}
		if r, ok := new(big.Rat).SetString(entry.OutputPriceUSDPerMillionTokens); ok {
			r.Mul(r, big.NewRat(outNum, outDen))
			r.Mul(r, modOut)
			if r.Cmp(maxOut) > 0 {
				maxOut = r
			}
		}
	}
	return ratToDecimalString(maxIn), ratToDecimalString(maxOut)
}

// ratToDecimalString formats a non-negative big.Rat as a decimal string with
// trailing zeros trimmed (e.g. "1.6", "8"). 18 decimals of precision is more
// than any sensible USD price carries, so the trimmed output is exact.
func ratToDecimalString(r *big.Rat) string {
	s := r.FloatString(18)
	if !strings.ContainsRune(s, '.') {
		return s
	}
	i := len(s)
	for i > 0 && s[i-1] == '0' {
		i--
	}
	if i > 0 && s[i-1] == '.' {
		i--
	}
	return s[:i]
}

// DefaultVideoSizeRatios provides default cost multipliers based on pixel count
// relative to the baseline 720x1280 (921,600 pixels).
//
//	832x480   = 399,360 px → 0.5
//	480x832   = 399,360 px → 0.5
//	720x1280  = 921,600 px → 1.0 (baseline)
//	1280x720  = 921,600 px → 1.0
//	1024x1792 = 1,835,008 px → 2.0
//	1792x1024 = 1,835,008 px → 2.0
var DefaultVideoSizeRatios = map[string]float64{
	"832x480":   0.5,
	"480x832":   0.5,
	"720x1280":  1.0,
	"1280x720":  1.0,
	"1024x1792": 2.0,
	"1792x1024": 2.0,
}

// GetVideoSizeRatio returns the cost multiplier for a given resolution.
// Falls back to DefaultVideoSizeRatios if ModelInfo is nil or has no custom ratios.
// Returns the default resolution ratio (720x1280 = 1.0) if the size is unknown.
func (s *Service) GetVideoSizeRatio(size string) float64 {
	var ratios map[string]float64
	if s.ModelInfo != nil {
		ratios = s.ModelInfo.VideoSizeRatios
	}
	if len(ratios) == 0 {
		ratios = DefaultVideoSizeRatios
	}
	if ratio, ok := ratios[size]; ok {
		return ratio
	}
	// Unknown size: fall back to baseline ratio
	return 1.0
}

// validateModelPricing validates service.modelPricing, builds the derived lookup
// map, and auto-sets the on-chain ceiling (max over models, in the service
// denomination). No-op when modelPricing is empty. Extracted from loadConfig and
// decomposed per modality so the per-entry rules stay flat and single-purpose.
func validateModelPricing(cfg *Config) error {
	if len(cfg.Service.ModelPricing) == 0 {
		return nil
	}
	svc := &cfg.Service
	// Per-model billing is wired only for the modalities whose request path
	// resolves the request model before billing: chatbot + speech-to-text +
	// embedding (token billing) and video-generation (per-effective-second
	// billing). On other modalities the allowlist would never run and every
	// request would silently fall back to the on-chain max price, so reject at
	// load time.
	switch svc.Type {
	case constant.ServiceTypeChatbot, constant.ServiceTypeSpeechToText, constant.ServiceTypeEmbedding, constant.ServiceTypeVideoGeneration:
	default:
		return fmt.Errorf("invalid config: service.modelPricing is only supported for service type '%s', '%s', '%s', or '%s', got '%s'", constant.ServiceTypeChatbot, constant.ServiceTypeSpeechToText, constant.ServiceTypeEmbedding, constant.ServiceTypeVideoGeneration, svc.Type)
	}
	// A decentralized provider fronting several models is several engines inside
	// its own CVM (e.g. one sglang per model on a shared GPU). That is the whole
	// case, so each per-model targetUrl must name an engine container: the provider
	// signs responses as its own TEE's output, and a per-model targetUrl comes from
	// the config file, which compose_hash does not measure (see applyTargetURLEnv).
	// A routable one would let an unattested config line send a model's traffic to
	// an external API and have the reply signed as TEE-computed, so the host must
	// be a bare label (a compose service name), never an IP literal or a dotted
	// name.
	//
	// That is a shape check, the same one validateInEnclaveTarget relies on, and
	// NOT proof the label is a service in this CVM's compose: nothing here reads
	// the compose, and a label Docker's DNS does not know is passed to the host
	// resolver, where a search domain could complete it off-box. The destination
	// is checkable only when the controller records the upstream set
	// (controller.recordUpstreamSet, off by default), which names every engine URL
	// in RTMR3; with it off, this shape check is all there is. So this also
	// refuses any config that record could not express, whether or not recording
	// is on, so that turning it on never finds the set unrecordable (see
	// validateDecentralizedModelTargets).
	//
	// targetSeparated is refused: there the remote TEE at targetTeeAddress signs,
	// and there is one address, so a model routed anywhere else would be signed
	// by a key the chain does not name for it.
	if !svc.IsForwarder() {
		if err := validateDecentralizedModelTargets(svc); err != nil {
			return err
		}
	}
	// service.model is the default billed (and forwarded-upstream) model for
	// requests that omit the model field; it must be set.
	if svc.ModelType == "" {
		return fmt.Errorf("invalid config: service.model is required when service.modelPricing is configured")
	}
	// The multi-model request path resolves and rewrites per ENTRY, never via the
	// single-model service-level knobs, so a config that sets either alongside
	// modelPricing would have it silently ignored — reject at load time and point
	// the operator at the per-entry fields instead.
	if len(svc.ModelAliases) > 0 {
		return fmt.Errorf("invalid config: service.modelAliases is not supported with service.modelPricing (set modelAliases on the individual service.modelPricing entry instead)")
	}
	if svc.UpstreamModel != "" {
		return fmt.Errorf("invalid config: service.upstreamModel is not supported with service.modelPricing (set upstreamModel on the individual service.modelPricing entry instead)")
	}

	isUSD := svc.IsUSDDenominated()
	hasWildcard := false
	for i := range svc.ModelPricing {
		entry := &svc.ModelPricing[i]
		if err := validateModelPricingEntry(i, entry, svc.Type, isUSD, svc.IsCentralized()); err != nil {
			return err
		}
		// The effective shape, tiers and cache discount of this model, resolved
		// the way billing resolves them (entry first, else service level).
		modality, cache := cfg.ModalityPricing, cfg.CacheTokenBilling
		if entry.ModalityPricing != nil {
			modality = entry.ModalityPricing
		}
		if entry.CacheTokenBilling != nil {
			cache = *entry.CacheTokenBilling
		}
		if err := validateModalityPricing(fmt.Sprintf("service.modelPricing[%d].modalityPricing", i), modality,
			len(entry.Tiers) > 0 || cfg.TieredPricing.Enabled, cache); err != nil {
			return err
		}
		if entry.Model == ModelWildcard {
			hasWildcard = true
		}
	}

	// A wildcard entry silently turns the allowlist into serve-all: every model
	// the upstream can answer is reachable and billed at the wildcard price.
	// Warn loudly at load so an operator who added "*" expecting a default price
	// for their listed models realizes they opened the service to all models.
	// (stdlib log: the structured logger isn't initialized at config-load time.)
	if hasWildcard {
		log.Printf("[CONFIG] service.modelPricing has a wildcard %q entry: the model allowlist is DISABLED — every model this upstream can serve is reachable and billed at the wildcard entry's price. Ensure that price covers the most expensive model you expose.", ModelWildcard)
	}

	// Per-model additionalSecret is all-or-nothing per entry (see
	// EffectiveAdditionalSecret): an entry with none falls back to the service-level
	// key. That fallback is correct for a shared-key catalog but indistinguishable
	// from "operator forgot this model's key" on an upstream that needs a distinct
	// key per model (e.g. dgrid). Warn loudly at load — once, not per request — for
	// every concrete entry missing its own secret when some sibling defines one, so
	// a silent per-request auth-to-wrong-account mismatch becomes an operator-visible
	// config line. A wildcard entry is exempt: it is a catch-all whose secret (or the
	// service-level map) intentionally covers every unenumerated model.
	anyEntryHasSecret := false
	for i := range svc.ModelPricing {
		if len(svc.ModelPricing[i].AdditionalSecret) > 0 && svc.ModelPricing[i].Model != ModelWildcard {
			anyEntryHasSecret = true
			break
		}
	}
	if anyEntryHasSecret {
		for i := range svc.ModelPricing {
			entry := &svc.ModelPricing[i]
			if entry.Model == ModelWildcard || len(entry.AdditionalSecret) > 0 {
				continue
			}
			log.Printf("[CONFIG] service.modelPricing model %q has no additionalSecret while other models do; it will use the service-level additionalSecret (or none) upstream — confirm this is intended, not a missing per-model key.", entry.Model)
		}
	}

	// Per-model upstream overrides (targetUrl / providerIdentity) describe the SAME
	// upstream and are meant to move together; setting one without the other, or a
	// targetUrl to a different host without that host's own additionalSecret, is a
	// silent-mislabel / no-credential footgun. Warn loudly at load (mirroring the
	// additionalSecret warning above) rather than surface it as a runtime proof
	// mislabel or an upstream 401.
	for i := range svc.ModelPricing {
		entry := &svc.ModelPricing[i]
		if entry.TargetURL == "" && entry.ProviderIdentity == "" {
			continue
		}
		// Forwarder-only: a decentralized provider has no routing proof to mislabel,
		// and its in-CVM engines normally take no upstream key (one started with
		// --api-key needs this entry's own additionalSecret; nothing warns).
		if !svc.IsForwarder() {
			continue
		}
		if (entry.TargetURL == "") != (entry.ProviderIdentity == "") {
			log.Printf("[CONFIG] service.modelPricing model %q sets only one of {targetUrl, providerIdentity}; the TEE routing proof and reconciliation will use the service-level value for the other — set both for a genuine per-model upstream.", entry.Model)
		}
		if entry.TargetURL != "" && strings.TrimRight(entry.TargetURL, "/") != strings.TrimRight(svc.TargetURL, "/") && len(entry.AdditionalSecret) == 0 {
			log.Printf("[CONFIG] service.modelPricing model %q sets targetUrl %q (a different upstream) but no additionalSecret; the broker will NOT forward the service-level credential to another host — set this model's own additionalSecret or it calls the upstream unauthenticated.", entry.Model, entry.TargetURL)
		}
	}

	// Build the derived lookup map (single source of truth; also detects duplicate
	// model ids). Per-entry validation above establishes the precondition the
	// MaxModelPrices* helpers rely on.
	if err := svc.BuildModelPricingMap(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	// A per-entry upstreamModel must not be ambiguous with the public allowlist.
	// If it equals ANOTHER entry's public Model id (or a configured alias), a
	// request for that entry would be forwarded under a different entry's public
	// name — confusing mis-routing the operator never intended. Equaling its own
	// public Model id is a harmless no-op, and so is equaling a SIBLING entry that
	// shares that id (a same-model multi-upstream pair): the forwarded name is the
	// one the client already asked for either way. The comparison is therefore on
	// Model, not on pointer identity — a pointer test would resolve through
	// modelPricingMap, which holds only one of the siblings, making the check
	// depend on which one that is and rejecting a config that loads today. Two
	// entries deliberately sharing one upstreamModel is allowed but warned: it
	// collapses two priced public ids onto a single upstream model, so the client
	// picks the price purely by public id.
	upstreamOwners := make(map[string]string, len(svc.ModelPricing))
	for i := range svc.ModelPricing {
		entry := &svc.ModelPricing[i]
		up := entry.UpstreamModel
		if up == "" {
			continue
		}
		if other, ok := svc.modelPricingMap[up]; ok && other.Model != entry.Model {
			return fmt.Errorf("invalid config: service.modelPricing[%d].upstreamModel %q collides with the public model id of another entry; a request would be forwarded under the wrong public id", i, up)
		}
		if _, ok := svc.modelAliasMap[up]; ok {
			return fmt.Errorf("invalid config: service.modelPricing[%d].upstreamModel %q collides with a configured model alias", i, up)
		}
		// Siblings of ONE public id sharing an upstreamModel is the natural
		// same-model fan-out (two hosts of one vendor, one upstream id) and is what
		// the collision relaxation above legalizes — there are not "two priced
		// public ids" to warn about, and nothing for the operator to act on.
		if prev, dup := upstreamOwners[up]; dup && prev != entry.Model {
			log.Printf("[CONFIG] service.modelPricing entries %q and %q share upstreamModel %q: two priced public ids map to one upstream model — ensure this is intentional (clients select the price by public id).", prev, entry.Model, up)
		} else {
			upstreamOwners[up] = entry.Model
		}
	}

	// An identity-less request resolves to the CHEAPEST entry, and so does the
	// expiry gate — so retiring the cheap sibling by back-dating its
	// expirationDate takes the public id away from every caller that sends no
	// X-0G-Upstream, even though the dearer sibling is live and still published in
	// GET /v1/models. That is a silent outage for direct (OpenAI-compatible)
	// clients, so say it at load time.
	//
	// Warn only when a sibling would still be SERVABLE: on a single-entry model an
	// expirationDate is exactly the retirement the operator intends, and when every
	// sibling shares the date the whole id is being retired — which is what the
	// message tells them to do, so firing on it would train them to ignore it.
	for model, entries := range svc.modelEntriesPerModel() {
		if entries < 2 {
			continue
		}
		cheapest := svc.modelPricingMap[model]
		if cheapest == nil {
			continue
		}
		// The gate reads the entry's ModelInfo when it has one and the SERVICE-level
		// one otherwise (ModelExpirationFor), so checking only the per-entry field
		// would miss the shape that produces this outage most easily: a
		// service-level expirationDate with no modelInfo on the cheapest entry.
		mi := svc.effectiveModelInfoOf(cheapest)
		if mi == nil || mi.ExpirationDate == "" {
			continue
		}
		if !svc.hasSiblingOutliving(cheapest, mi) {
			continue
		}
		log.Printf("[CONFIG] service.modelPricing model %q is served by %d upstreams and its CHEAPEST entry (providerIdentity %q) carries expirationDate %q: past that date every request without an X-0G-Upstream header gets 410 for this model, including from clients that cannot send that header, even though the other upstream(s) stay live and advertised. Retire the whole id instead, or make the retiring entry not the cheapest.",
			model, entries, svc.effectiveIdentityOf(cheapest), mi.ExpirationDate)
	}
	// service.model is forwarded upstream verbatim for model-less requests, so it
	// must be a concrete id — never the "*" pricing sentinel.
	if svc.ModelType == ModelWildcard {
		return fmt.Errorf("invalid config: service.model must be a concrete model id, not the '%s' wildcard sentinel (the wildcard is a catch-all pricing entry only)", ModelWildcard)
	}
	// Unless a wildcard entry catches all models, the default service.model must
	// itself be a priced/allowlisted model, or model-less requests get rejected.
	if !hasWildcard && svc.GetModelPricing(svc.ModelType) == nil {
		return fmt.Errorf("invalid config: service.model '%s' must be one of the service.modelPricing entries (or add a '%s' wildcard entry)", svc.ModelType, ModelWildcard)
	}
	// Auto-set the service-level on-chain ceiling to the tier- and
	// modality-adjusted max over all models. The existing single-price machinery (native registration / USD price
	// feed) then advertises a ceiling covering every served model at worst-case tier.
	if isUSD {
		svc.InputPriceUSDPerMillionTokens, svc.OutputPriceUSDPerMillionTokens =
			svc.MaxModelUSDPrices(cfg.TieredPricing.Tiers, cfg.ModalityPricing)
	} else {
		svc.InputPrice, svc.OutputPrice =
			svc.MaxModelPricesNative(cfg.TieredPricing.Tiers, cfg.ModalityPricing)
	}
	return nil
}

// UpstreamCandidates lists the destinations svc permits, in config order, for the
// controller's upstream record: service.targetUrl, then each modelPricing targetUrl.
// Each entry is attributed to its own providerIdentity, falling back to the
// service-level one — the real semantics, since config only WARNS when a forwarder
// entry sets targetUrl without providerIdentity. Raw values: on the config-change
// path the controller reads the config through ServiceFromYAML, which normalizes
// nothing, so this must not either.
func UpstreamCandidates(svc *Service) []attest.UpstreamCandidate {
	out := []attest.UpstreamCandidate{{URL: svc.TargetURL, Identity: svc.ProviderIdentity, Where: "service.targetUrl"}}
	for i := range svc.ModelPricing {
		e := &svc.ModelPricing[i]
		identity := e.ProviderIdentity
		if identity == "" {
			identity = svc.ProviderIdentity
		}
		out = append(out, attest.UpstreamCandidate{URL: e.TargetURL, Identity: identity, Where: fmt.Sprintf("service.modelPricing[%q]", e.Model)})
	}
	return out
}

// validateDecentralizedModelTargets applies validateModelPricing's decentralized
// rules to every per-model targetUrl, then requires the whole config to be one the
// controller can record: it derives the upstream set exactly as the controller does
// (UpstreamCandidates → attest.UpstreamsFromCandidates) and renders it, so any shape
// the recorder would refuse — two engines deriving one name, one URL under two
// identities, an unnameable service target, an uppercase identity, a trailing slash,
// credentials or a query in a URL — is refused here at load instead of leaving the
// controller to record the set as unreadable. Runs before per-entry normalization on
// purpose: on the config-change path the controller sees the raw config.
//
// Evaluated in THIS process's environment, so TARGET_URL is whichever this process
// has. The controller loads the same file with its own environment; a deployment
// whose file targetUrl differs from the broker's TARGET_URL can pass here and be
// refused there. Keep the file's service.targetUrl equal to TARGET_URL.
func validateDecentralizedModelTargets(svc *Service) error {
	// Under targetSeparated the remote TEE at targetTeeAddress signs, and there is
	// one address and one remote target, so there is nothing per-model to route
	// and the in-CVM rule below does not describe that target. Say so plainly
	// rather than refusing it as a malformed engine URL.
	if svc.TargetSeparated {
		return fmt.Errorf("invalid config: service.modelPricing is not supported on a decentralized provider with targetSeparated (one remote TEE at targetTeeAddress signs every reply, so models cannot be routed to engines of their own)")
	}
	// service.targetUrl is the default model's engine and every entry without its
	// own targetUrl, so it is held to the same rule. Without this a decentralized
	// multi-model config could point it at a vendor API and have the replies
	// signed as TEE-computed — including the centralized config that merely
	// forgot providerType, which the forwarder-only gate used to catch.
	if err := validateDecentralizedModelTarget(svc.TargetURL); err != nil {
		return fmt.Errorf("invalid config: service.targetUrl on a decentralized multi-model provider: %w", err)
	}
	for i := range svc.ModelPricing {
		entry := &svc.ModelPricing[i]
		if entry.TargetURL == "" {
			continue
		}
		if err := validateDecentralizedModelTarget(entry.TargetURL); err != nil {
			return fmt.Errorf("invalid config: service.modelPricing[%d].targetUrl (model %q): %w", i, entry.Model, err)
		}
	}
	members, err := attest.UpstreamsFromCandidates(UpstreamCandidates(svc))
	if err == nil {
		_, err = attest.RenderUpstreamSet(members)
	}
	if err != nil {
		return fmt.Errorf("invalid config: a decentralized multi-model provider's upstreams must be recordable by the controller: %w", err)
	}
	return nil
}

// validateModelPricingEntry validates one modelPricing entry: identity + the
// per-modality price rules, then the modality-agnostic tail (canonical id,
// billing block, modelInfo).
func validateModelPricingEntry(i int, entry *ModelPricingEntry, serviceType string, isUSD, isCentralized bool) error {
	if entry.Model == "" {
		return fmt.Errorf("invalid config: service.modelPricing[%d].model is required", i)
	}
	// Per-model modality override is reserved for future single-process
	// multi-modal serving; for now it must match the service modality.
	if entry.Type != "" && entry.Type != serviceType {
		return fmt.Errorf("invalid config: service.modelPricing[%d].type %q must equal service.type %q (per-model modality is not yet supported)", i, entry.Type, serviceType)
	}

	if serviceType == constant.ServiceTypeVideoGeneration {
		if err := validateVideoModelEntry(i, entry, isUSD); err != nil {
			return err
		}
	} else {
		if err := validateTokenModelEntry(i, entry, serviceType, isUSD); err != nil {
			return err
		}
	}

	// Per-entry upstream rewrite / aliasing is wired only on the chatbot JSON
	// request path (ValidateModelAllowlist rewrites the body before forwarding).
	// On other modalities only a canonicalId is rewritten, to the entry's Model, so
	// an upstreamModel/alias would silently forward the wrong id — reject at load
	// rather than mis-route.
	if serviceType != constant.ServiceTypeChatbot {
		if entry.UpstreamModel != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].upstreamModel is only supported for service type '%s' (the body rewrite runs only on the JSON chatbot path), got '%s' for model '%s'", i, constant.ServiceTypeChatbot, serviceType, entry.Model)
		}
		if len(entry.ModelAliases) > 0 {
			return fmt.Errorf("invalid config: service.modelPricing[%d].modelAliases is only supported for service type '%s', got '%s' for model '%s'", i, constant.ServiceTypeChatbot, serviceType, entry.Model)
		}
	}
	// Per-entry injectBodyFields is applied only on the chatbot forward path
	// (same as the service-level field), so reject it on other modalities, reject
	// broker-critical keys, and normalize it (yaml.v2 nested maps → string-keyed,
	// verified JSON-serializable) so a bad shape fails loud at load instead of on
	// every request.
	if len(entry.InjectBodyFields) > 0 {
		if serviceType != constant.ServiceTypeChatbot {
			return fmt.Errorf("invalid config: service.modelPricing[%d].injectBodyFields is only supported for service type '%s', got '%s' for model '%s'", i, constant.ServiceTypeChatbot, serviceType, entry.Model)
		}
		normalized, err := normalizeInjectBodyFields(fmt.Sprintf("service.modelPricing[%d].injectBodyFields", i), entry.InjectBodyFields)
		if err != nil {
			return err
		}
		entry.InjectBodyFields = normalized
	}
	// Per-entry stripBodyFields, like injectBodyFields, only applies on the chatbot
	// forward path; reject it elsewhere, reject broker-critical keys, and normalize
	// (trim/dedup) so a bad list fails loud at load.
	if len(entry.StripBodyFields) > 0 {
		if serviceType != constant.ServiceTypeChatbot {
			return fmt.Errorf("invalid config: service.modelPricing[%d].stripBodyFields is only supported for service type '%s', got '%s' for model '%s'", i, constant.ServiceTypeChatbot, serviceType, entry.Model)
		}
		normalized, err := normalizeStripBodyFields(fmt.Sprintf("service.modelPricing[%d].stripBodyFields", i), entry.StripBodyFields)
		if err != nil {
			return err
		}
		entry.StripBodyFields = normalized
	}
	if entry.RequestProfile != "" {
		if err := validateRequestProfile(fmt.Sprintf("service.modelPricing[%d].requestProfile", i), entry.RequestProfile, serviceType); err != nil {
			return err
		}
	}
	// The wildcard catch-all has no concrete id to rewrite to — ValidateModelAllowlist
	// forwards a wildcard-served model verbatim — so an upstreamModel on the "*"
	// entry would be silently dropped at runtime. Reject it rather than mislead.
	if entry.Model == ModelWildcard && entry.UpstreamModel != "" {
		return fmt.Errorf("invalid config: service.modelPricing[%d].upstreamModel is not supported on the wildcard ('%s') entry (the catch-all forwards the requested id verbatim)", i, ModelWildcard)
	}
	if entry.UpstreamModel != "" {
		// The forwarded id must be a concrete, unpadded model id: "*" would forward
		// the literal sentinel upstream, and surrounding whitespace would forward an
		// id no upstream recognizes.
		if entry.UpstreamModel == ModelWildcard {
			return fmt.Errorf("invalid config: service.modelPricing[%d].upstreamModel must be a concrete model id, not the '%s' wildcard sentinel (model '%s')", i, ModelWildcard, entry.Model)
		}
		if strings.TrimSpace(entry.UpstreamModel) != entry.UpstreamModel {
			return fmt.Errorf("invalid config: service.modelPricing[%d].upstreamModel %q must not have leading/trailing whitespace (model '%s')", i, entry.UpstreamModel, entry.Model)
		}
	}
	for _, alias := range entry.ModelAliases {
		if strings.TrimSpace(alias) == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].modelAliases must not contain an empty id (model '%s')", i, entry.Model)
		}
		// Aliases are indexed and matched verbatim, so a padded alias (" glm-5 ")
		// would pass this check yet never match a client's "glm-5" — reject the
		// silent-no-match trap at load.
		if strings.TrimSpace(alias) != alias {
			return fmt.Errorf("invalid config: service.modelPricing[%d].modelAliases entry %q must not have leading/trailing whitespace (model '%s')", i, alias, entry.Model)
		}
	}
	if entry.CanonicalID != "" && !validCanonicalID.MatchString(entry.CanonicalID) {
		return fmt.Errorf("invalid config: service.modelPricing[%d].canonicalId %q must be bare lowercase (letters, digits, '-', '.') for model '%s'", i, entry.CanonicalID, entry.Model)
	}
	if entry.Billing != nil {
		if err := validateBillingConfig(fmt.Sprintf("service.modelPricing[%d].billing", i), entry.Billing, serviceType); err != nil {
			return err
		}
	}
	// Optional per-model metadata; if present it must be COMPLETE so /v1/models
	// never advertises a half-described model.
	if entry.ModelInfo != nil {
		if err := entry.ModelInfo.Validate(serviceType); err != nil {
			return fmt.Errorf("invalid config: service.modelPricing[%d].modelInfo (model '%s'): %w", i, entry.Model, err)
		}
	}
	// Optional per-model cache-billing override; same divisor and write-multiplier
	// rules as the service-level block (a 0 divisor/denominator would divide-by-zero
	// panic at billing).
	if entry.CacheTokenBilling != nil {
		if err := validateCacheTokenBilling(fmt.Sprintf("service.modelPricing[%d].cacheTokenBilling", i), entry.CacheTokenBilling); err != nil {
			return err
		}
	}
	// Optional per-model upstream override (the multi-upstream feature): forward
	// this model to its own targetUrl / attribute it to its own providerIdentity.
	if err := validateModelUpstream(i, entry, serviceType, isCentralized); err != nil {
		return err
	}
	return nil
}

// validateModelUpstream validates the per-model upstream overrides (TargetURL and
// ProviderIdentity). TargetURL must be an absolute http(s) URL with a host and no
// surrounding whitespace (it is prefix-swapped into the forward URL, so a relative
// or malformed value would forward to a nonsense target); for a centralized
// provider it must be HTTPS, mirroring the service-level rule, because the routing
// proof binds resp.TLS which is only populated over TLS. ProviderIdentity is
// normalized to a lowercase machine key in place, exactly like the service-level
// field. A decentralized provider's targetUrl is further confined to its own CVM
// by validateModelPricing. Both empty is the common case and a no-op.
func validateModelUpstream(i int, entry *ModelPricingEntry, serviceType string, isCentralized bool) error {
	// Per-model upstream overrides are refused for video only. The video path
	// (video.go / video_poll.go) builds its poll/content URLs from the SERVICE
	// targetUrl and never threads the resolved model's EffectiveTargetURL /
	// EffectiveProviderIdentity — so a per-model targetUrl here would poll the
	// wrong host while sending the per-model secret to it (an API-key leak to a
	// foreign host, and a job that never completes/bills), and a per-model
	// providerIdentity would be silently dropped, mislabeling the routing proof
	// and reconciliation (both use the service-level Service.ProviderIdentity).
	// Reject the leaky/mislabeling combination at load rather than fail silently
	// at runtime. Service-LEVEL targetUrl/providerIdentity for video is untouched.
	if serviceType == constant.ServiceTypeVideoGeneration {
		if entry.TargetURL != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].targetUrl (per-model upstream) is not supported for service type '%s' (model %q)", i, constant.ServiceTypeVideoGeneration, entry.Model)
		}
		if entry.ProviderIdentity != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].providerIdentity (per-model upstream) is not supported for service type '%s' (model %q)", i, constant.ServiceTypeVideoGeneration, entry.Model)
		}
	}
	if entry.TargetURL != "" {
		if strings.TrimSpace(entry.TargetURL) != entry.TargetURL {
			return fmt.Errorf("invalid config: service.modelPricing[%d].targetUrl %q must not have leading/trailing whitespace (model %q)", i, entry.TargetURL, entry.Model)
		}
		u, err := url.Parse(entry.TargetURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].targetUrl %q must be an absolute http(s) URL (model %q)", i, entry.TargetURL, entry.Model)
		}
		if isCentralized && u.Scheme != "https" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].targetUrl %q must use HTTPS for a centralized provider (routing proof requires TLS) (model %q)", i, entry.TargetURL, entry.Model)
		}
		// Normalize away a trailing slash: the forward URL is base + route and the
		// route always starts with "/", so a base ending in "/" would produce a
		// double slash ("https://host/v1//chat/completions"). Trim it here (this
		// validator is stricter than the service-level targetUrl check by design).
		entry.TargetURL = strings.TrimRight(entry.TargetURL, "/")
	}
	if entry.ProviderIdentity != "" {
		if err := normalizeProviderIdentity(&entry.ProviderIdentity); err != nil {
			return err
		}
	}
	return nil
}

// validateVideoModelEntry validates a video-generation entry. Billing is
// OutputUnits × per-effective-unit price (NATIVE outputPrice neuron, or USD
// outputPriceUSDPerSecond); input tokens don't apply. The "unit" is a second
// for per_video_second/per_unit_table but a completion token for
// per_video_token (see BillingMode.OutputUnits) — this field and its USD
// normalization below are unit-agnostic, they just price whatever OutputUnits
// counted. A USD entry's per-unit price is normalized into the per-1M-unit USD
// representation the shared pipeline consumes (see
// ModelPricingEntry.OutputPriceUSDPerSecond).
func validateVideoModelEntry(i int, entry *ModelPricingEntry, isUSD bool) error {
	if entry.InputPriceUSDPerMillionTokens != "" || entry.OutputPriceUSDPerMillionTokens != "" {
		return fmt.Errorf("invalid config: service.modelPricing[%d]: video-generation uses outputPrice (NATIVE) or outputPriceUSDPerSecond (USD), not the per-1M-tokens USD fields (model '%s')", i, entry.Model)
	}
	if isUSD {
		if entry.OutputPrice != "" || entry.InputPrice != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d] must use outputPriceUSDPerSecond (priceDenomination is '%s') for video model '%s'", i, constant.PriceDenominationUSD, entry.Model)
		}
		if entry.OutputPriceUSDPerSecond == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].outputPriceUSDPerSecond is required for USD video model '%s'", i, entry.Model)
		}
		// weiPerUnit = (usdPerSec*1e6)/1e6/rate*1e18 = usdPerSec/rate*1e18: the "unit"
		// is the effective output second; input side is 0.
		normalized, err := normalizeUSDPerUnitPrice(fmt.Sprintf("service.modelPricing[%d].outputPriceUSDPerSecond", i), entry.OutputPriceUSDPerSecond)
		if err != nil {
			// %w trails (not leads) so the wrapped error's own "invalid config: ..."
			// prefix stays first, matching every other error in this file/package;
			// "for model '%s'" matches the sibling required-field check just above.
			return fmt.Errorf("%w for model '%s'", err, entry.Model)
		}
		entry.OutputPriceUSDPerMillionTokens = normalized
		entry.InputPriceUSDPerMillionTokens = "0"
	} else {
		if entry.OutputPriceUSDPerSecond != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].outputPriceUSDPerSecond is only valid under USD denomination (model '%s')", i, entry.Model)
		}
		if entry.OutputPrice == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].outputPrice (per effective second) is required for video model '%s'", i, entry.Model)
		}
		if _, ok := new(big.Int).SetString(entry.OutputPrice, 10); !ok {
			return fmt.Errorf("invalid config: service.modelPricing[%d].outputPrice must be a valid integer for video model '%s'", i, entry.Model)
		}
		if entry.InputPrice != "" {
			if _, ok := new(big.Int).SetString(entry.InputPrice, 10); !ok {
				return fmt.Errorf("invalid config: service.modelPricing[%d].inputPrice must be a valid integer for video model '%s'", i, entry.Model)
			}
		}
	}
	if entry.Billing == nil || !isVideoBillingMode(entry.Billing.Mode) {
		return fmt.Errorf("invalid config: service.modelPricing[%d].billing.mode must be '%s', '%s', or '%s' for video model '%s'", i, BillingModePerVideoSecond, BillingModePerUnitTable, BillingModePerVideoToken, entry.Model)
	}
	// Video prices output per its own billing mode, never by token-length tiers.
	// The replacement is per mode — resolutionMultipliers for per_video_second,
	// table rows for per_unit_table, and neither for per_video_token, whose unit
	// count comes from the vendor — so this does not name one.
	if len(entry.Tiers) > 0 {
		return fmt.Errorf("invalid config: service.modelPricing[%d].tiers is not supported for video-generation (price it through billing.mode %q instead) for model '%s'", i, entry.Billing.Mode, entry.Model)
	}
	return nil
}

// validateTokenModelEntry validates a chatbot / speech-to-text entry, whose price
// is per token in the service denomination (NATIVE neuron or USD-per-1M-tokens).
func validateTokenModelEntry(i int, entry *ModelPricingEntry, serviceType string, isUSD bool) error {
	if entry.OutputPriceUSDPerSecond != "" {
		return fmt.Errorf("invalid config: service.modelPricing[%d].outputPriceUSDPerSecond is only valid for video-generation (model '%s')", i, entry.Model)
	}
	// Embedding bills PromptTokens × InputPrice only (updateEmbeddingWithUsage),
	// so an output price would be advertised and folded into the on-chain max
	// while never charged. Refuse a non-zero one and pin the unused side to "0" —
	// the rule loadConfig applies to a single-model USD embedding service, applied
	// here in both denominations. An explicit "0" passes, so re-validating a
	// normalized entry is a no-op.
	if serviceType == constant.ServiceTypeEmbedding {
		if !isZeroOrEmptyPrice(entry.OutputPrice) || !isZeroOrEmptyPrice(entry.OutputPriceUSDPerMillionTokens) {
			return fmt.Errorf("invalid config: service.modelPricing[%d] must not set an output price for service type '%s' (embedding has no completion/output side to price) (model '%s')", i, serviceType, entry.Model)
		}
		// Only this denomination's field: a stray field of the other one is left
		// for the denomination check below to refuse.
		if isUSD {
			entry.OutputPriceUSDPerMillionTokens = "0"
		} else {
			entry.OutputPrice = "0"
		}
	}
	if isUSD {
		if entry.InputPrice != "" || entry.OutputPrice != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d] must use the USD price fields (priceDenomination is '%s') for model '%s'", i, constant.PriceDenominationUSD, entry.Model)
		}
		if entry.InputPriceUSDPerMillionTokens == "" || entry.OutputPriceUSDPerMillionTokens == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].inputPriceUSDPerMillionTokens / outputPriceUSDPerMillionTokens are required for model '%s'", i, entry.Model)
		}
		if err := validateUSDPriceString(fmt.Sprintf("service.modelPricing[%d].inputPriceUSDPerMillionTokens", i), entry.InputPriceUSDPerMillionTokens); err != nil {
			return err
		}
		if err := validateUSDPriceString(fmt.Sprintf("service.modelPricing[%d].outputPriceUSDPerMillionTokens", i), entry.OutputPriceUSDPerMillionTokens); err != nil {
			return err
		}
	} else {
		if entry.InputPriceUSDPerMillionTokens != "" || entry.OutputPriceUSDPerMillionTokens != "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d] must use the native price fields (priceDenomination is '%s') for model '%s'", i, constant.PriceDenominationNative, entry.Model)
		}
		if entry.InputPrice == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].inputPrice is required for model '%s'", i, entry.Model)
		}
		if entry.OutputPrice == "" {
			return fmt.Errorf("invalid config: service.modelPricing[%d].outputPrice is required for model '%s'", i, entry.Model)
		}
		if _, ok := new(big.Int).SetString(entry.InputPrice, 10); !ok {
			return fmt.Errorf("invalid config: service.modelPricing[%d].inputPrice must be a valid integer for model '%s'", i, entry.Model)
		}
		if _, ok := new(big.Int).SetString(entry.OutputPrice, 10); !ok {
			return fmt.Errorf("invalid config: service.modelPricing[%d].outputPrice must be a valid integer for model '%s'", i, entry.Model)
		}
	}
	// Per-model tiers: same ordering/multiplier rules as service-level tiers.
	if err := validatePricingTiers(fmt.Sprintf("service.modelPricing[%d].tiers", i), entry.Tiers); err != nil {
		return err
	}
	// Speech-to-text bills flat, so per-model tiers would be advertised but never
	// enforced — reject rather than silently diverge.
	if len(entry.Tiers) > 0 && serviceType == constant.ServiceTypeSpeechToText {
		return fmt.Errorf("invalid config: service.modelPricing[%d].tiers is not supported for service type '%s' (tiers are not applied to its billing)", i, constant.ServiceTypeSpeechToText)
	}
	return nil
}
