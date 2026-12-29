package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	paramnorm "github.com/0gfoundation/0g-param-normalization"

	"github.com/0glabs/0g-serving-broker/common/attest"
	"github.com/0glabs/0g-serving-broker/common/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/modalprice"
	"gopkg.in/yaml.v2"
)

// validProviderIdentity matches lowercase alphanumeric identifiers with optional hyphens.
// This prevents issues with the colon-delimited routing proof text format.
var validProviderIdentity = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// normalizeProviderIdentity lowercases *identity in place and validates it
// against validProviderIdentity. Shared by the centralized (required) and
// standard (optional) providerType branches so both apply the identical
// format rule instead of drifting.
func normalizeProviderIdentity(identity *string) error {
	*identity = strings.ToLower(*identity)
	if !validProviderIdentity.MatchString(*identity) {
		return fmt.Errorf("invalid config: service.providerIdentity must be lowercase alphanumeric with optional hyphens (e.g., 'openai', 'anthropic'), got '%s'", *identity)
	}
	return nil
}

// validateInEnclaveTarget enforces that a targetTLSProxy target really is the
// in-CVM shape the flag claims: plaintext http:// to a host that is not routable
// off the machine — loopback, a private/link-local address, or a bare hostname
// (a compose service name, which only resolves on the CVM's own docker network).
//
// This is what anchors the flag's trust story rather than leaving it to a comment.
// Under targetTLSProxy the broker signs a fingerprint some other process reported
// instead of one it witnessed, so "which process" is the whole security question:
//
//   - An https:// target is rejected because it is strictly worse than not setting
//     the flag at all. That hop has a real resp.TLS the broker could bind itself,
//     and the flag would make it ignore that first-hand evidence in favour of a
//     header the remote host writes — handing an external upstream authorship of
//     its own routing proof. Nothing legitimate needs this: an in-CVM shim hop is
//     never TLS.
//   - Link-local (169.254/16) is rejected too: it is not a compose-network shape
//     and it contains the cloud metadata address. Loopback, the RFC1918 ranges a
//     docker bridge hands out, and a bare compose service label are the whole set.
//   - A routable host is rejected because it also sends the vendor API key over
//     the public network in cleartext (the broker injects additionalSecret on
//     every forwarded call), and because a shim outside the enclave is not covered
//     by the CVM's attestation, which is the only reason its report is worth
//     anything.
//
// What remains, deliberately, is that the operator can still declare a fake shim
// as a service in their own compose. That is not a hole this check can close, and
// it does not need to: the compose is hashed into the CVM measurement, so cheating
// that way changes the quote — the same trust boundary every other part of the
// deployment already rests on. See docs/design/sidecar-routing-proof.md.
//
// That argument needs the target itself to be in the compose, which is what
// TARGET_URL is for (see targetURLEnvVar). A deployment that leaves this value in
// the config file alone leaves it outside compose_hash, and then the reasoning above
// covers the shim's declaration while saying nothing about whether the broker is
// pointed at it.
func validateInEnclaveTarget(targetURL string) error {
	u, err := url.Parse(targetURL)
	if err != nil {
		return fmt.Errorf("invalid config: service.targetUrl '%s' is not a valid URL: %w", targetURL, err)
	}
	if strings.ToLower(u.Scheme) != "http" {
		return fmt.Errorf("invalid config: service.targetTLSProxy requires a plaintext 'http://' targetUrl (an in-CVM sidecar hop is never TLS), got '%s'. If this target is the vendor itself, drop targetTLSProxy so the broker binds the certificate it sees directly", targetURL)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("invalid config: service.targetUrl '%s' has no host", targetURL)
	}
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsUnspecified() {
			return fmt.Errorf("invalid config: service.targetTLSProxy requires an in-CVM target, but targetUrl '%s' is a routable address — a sidecar outside the enclave is not covered by this broker's attestation, and the injected upstream API key would cross the public network in cleartext", targetURL)
		}
		return nil
	}
	// A dotted name resolves through public DNS; a bare label is a docker-compose
	// service name on the CVM's own network (e.g. 0g-minimax-video-translator).
	// "localhost" needs no exemption: it has no dot, so it never reaches here.
	if strings.Contains(host, ".") {
		return fmt.Errorf("invalid config: service.targetTLSProxy requires an in-CVM target, but targetUrl '%s' names a public DNS host — use the sidecar's compose service name (e.g. http://0g-minimax-video-translator:8090) so the target cannot resolve off this machine", targetURL)
	}
	return nil
}

// validateDecentralizedModelTarget checks a decentralized multi-model provider's
// targetUrl (service-level and per-model): plaintext http:// to a bare label, meant to be an engine's compose
// service name (only the shape is checked — see validateModelPricing). Stricter than validateInEnclaveTarget
// on purpose: an IP literal is refused because a private address is not
// necessarily inside the CVM (the host, a LAN neighbour), and because the
// controller names an identity-less upstream after its host, which must then be
// a valid record name (attest.ValidUpstreamName) or the whole recorded set is
// unreadable. See validateModelPricing for why the model may not leave the CVM.
func validateDecentralizedModelTarget(targetURL string) error {
	u, err := url.Parse(targetURL)
	if err != nil {
		// url.Parse's error quotes the input; do not repeat it, it may hold a password.
		return fmt.Errorf("targetUrl does not parse as a URL (e.g. http://embed-sglang:8000/v1)")
	}
	// First, before any message echoes the URL: the recorder refuses credentials
	// too, but its message quotes the URL whole, password included, into the crash log.
	if u.User != nil {
		return fmt.Errorf("%q must not carry credentials", u.Redacted())
	}
	if strings.ToLower(u.Scheme) != "http" || u.Hostname() == "" {
		return fmt.Errorf("%q must be a plaintext http:// URL to an engine container in this CVM's compose (e.g. http://embed-sglang:8000/v1)", targetURL)
	}
	if !attest.ValidUpstreamName(u.Hostname()) {
		return fmt.Errorf("%q must name its engine by compose service name (lowercase alphanumeric, '-' or '_', no dots or IP literals, e.g. http://embed-sglang:8000/v1): a decentralized provider serves every model from engines in its own CVM", targetURL)
	}
	return nil
}

// validateToolService checks what a tool service needs beyond the rules shared by
// every type. Call it after providerType and priceDenomination are normalized.
//
// The broker hands the tool server the opened request, so the server must be in this
// CVM: a decentralized provider without targetSeparated, whose targetUrl
// validateDecentralizedModelTarget then holds to a compose service name.
//
// The price must be 0 because the router charges the caller, at its own price per tool,
// and this broker bills nothing for a tool. NATIVE only: a zero price needs no exchange
// rate, and under USD a rate outage would refuse requests over one.
func validateToolService(svc *Service) error {
	if svc.ProviderType != constant.ProviderTypeDecentralized || svc.TargetSeparated {
		return fmt.Errorf("invalid config: service type '%s' requires providerType '%s' without targetSeparated (the tool server receives the decrypted request, so it must run in this CVM)", constant.ServiceTypeTool, constant.ProviderTypeDecentralized)
	}
	if _, ok := constant.ToolMaxUnits[svc.ModelType]; !ok {
		return fmt.Errorf("invalid config: service.model %q is not a known tool", svc.ModelType)
	}
	if svc.PriceDenomination != constant.PriceDenominationNative {
		return fmt.Errorf("invalid config: service type '%s' requires priceDenomination '%s', got '%s'", constant.ServiceTypeTool, constant.PriceDenominationNative, svc.PriceDenomination)
	}
	if !isZeroOrEmptyPrice(svc.InputPrice) || !isZeroOrEmptyPrice(svc.OutputPrice) {
		return fmt.Errorf("invalid config: service.inputPrice / service.outputPrice must be 0 for service type '%s' (the router charges for tool calls, the broker does not)", constant.ServiceTypeTool)
	}
	// Spelled as the chain returns it, so a restart does not see a price change.
	svc.InputPrice, svc.OutputPrice = "0", "0"

	for i := range svc.ModelPricing {
		e := &svc.ModelPricing[i]
		if _, ok := constant.ToolMaxUnits[e.Model]; !ok {
			return fmt.Errorf("invalid config: service.modelPricing[%d].model %q is not a known tool", i, e.Model)
		}
		if !isZeroOrEmptyPrice(e.InputPrice) || !isZeroOrEmptyPrice(e.OutputPrice) {
			return fmt.Errorf("invalid config: service.modelPricing[%d].inputPrice / outputPrice must be 0 for service type '%s' (the router charges for tool calls, the broker does not) (tool '%s')", i, constant.ServiceTypeTool, e.Model)
		}
		e.InputPrice, e.OutputPrice = "0", "0"
		// Every tool runs on service.targetUrl at price 0, so any other field would be
		// ignored or advertise a price nobody is charged.
		if !reflect.DeepEqual(*e, ModelPricingEntry{Model: e.Model, Type: e.Type, InputPrice: "0", OutputPrice: "0", ModelInfo: e.ModelInfo}) {
			return fmt.Errorf("invalid config: service.modelPricing[%d] may set only model, type, inputPrice, outputPrice and modelInfo for service type '%s' (tool '%s')", i, constant.ServiceTypeTool, e.Model)
		}
	}
	return nil
}

// isWhitelistAddress reports whether addr is an address ctrl.New takes into the
// whitelist: 0x and 40 hex digits.
func isWhitelistAddress(addr string) bool {
	if len(addr) != 42 || !strings.EqualFold(addr[:2], "0x") {
		return false
	}
	_, err := hex.DecodeString(addr[2:])
	return err == nil
}

// ServesTool reports whether a tool service offers the named tool: one of its
// modelPricing entries, or service.model when there are none.
func (s *Service) ServesTool(name string) bool {
	if s.HasMultiModelPricing() {
		return s.HasExactModelPricing(name)
	}
	return name == s.ModelType
}

var (
	// exporterName is a /metrics/<name> path segment.
	exporterName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	hexAddress   = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
)

// validateMonitor checks the metrics-reader address and the exporter table.
// Exporter URLs get the decentralized-engine shape check: plaintext http:// to a
// bare compose service name, so /metrics/<name> can only ever reach a container
// in this CVM's compose (and that compose is in the measurement).
func validateMonitor(cfg *Config) error {
	m := cfg.Monitor
	if m.MetricsReader != "" && !hexAddress.MatchString(m.MetricsReader) {
		return fmt.Errorf("invalid config: monitor.metricsReader %q is not an address", m.MetricsReader)
	}
	for name, u := range m.Exporters {
		if !exporterName.MatchString(name) {
			return fmt.Errorf("invalid config: monitor.exporters key %q must be lowercase alphanumeric or '-'", name)
		}
		if err := validateDecentralizedModelTarget(u); err != nil {
			return fmt.Errorf("invalid config: monitor.exporters.%s: %w", name, err)
		}
		// Only a metrics page: never let this point at an engine's API.
		if p, err := url.Parse(u); err != nil || p.Path != "/metrics" || p.RawQuery != "" || p.Fragment != "" {
			return fmt.Errorf("invalid config: monitor.exporters.%s must be http://<service>:<port>/metrics, got %q", name, u)
		}
	}
	if (len(m.Exporters) > 0 || m.GPUMetrics) && !m.Enable {
		return fmt.Errorf("invalid config: monitor.exporters / monitor.gpuMetrics need monitor.enable")
	}
	return nil
}

// validUpstreamDomain matches a bare lowercase FQDN: dot-separated labels of
// letters/digits/hyphens, at least two labels. Deliberately rejects anything with a
// scheme, port, path, or userinfo — this value is published verbatim as
// serving_domain and a verifier is expected to fetch that exact host's certificate,
// so it must be a hostname and nothing else.
var validUpstreamDomain = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// validateUpstreamDomain checks service.upstreamDomain is a bare vendor FQDN.
//
// An IP address is rejected on purpose: certificate validation is what gives the
// routing proof its meaning, and a verifier fetching a bare IP cannot perform the
// hostname check that makes a certificate mean "this is that vendor".
func validateUpstreamDomain(domain string) error {
	d := strings.ToLower(strings.TrimSpace(domain))
	if strings.Contains(d, "://") || strings.ContainsAny(d, "/:@") {
		return fmt.Errorf("invalid config: service.upstreamDomain must be a bare hostname with no scheme, port, path or userinfo (e.g. 'api.minimax.io'), got '%s'", domain)
	}
	if net.ParseIP(d) != nil {
		return fmt.Errorf("invalid config: service.upstreamDomain must be a hostname, not an IP address — a verifier compares the routing proof's fingerprint against the certificate served for this name, and an IP cannot carry that hostname check; got '%s'", domain)
	}
	// DNS limits, so the function actually means "a hostname" rather than "a
	// dot-separated string": a name past these cannot resolve, which makes the
	// published serving_domain a dead end for the verifier it exists to serve.
	if len(d) > 253 {
		return fmt.Errorf("invalid config: service.upstreamDomain is %d characters, over the 253-character DNS limit", len(d))
	}
	for _, label := range strings.Split(d, ".") {
		if len(label) > 63 {
			return fmt.Errorf("invalid config: service.upstreamDomain has a %d-character label (%q), over the 63-character DNS limit", len(label), label)
		}
	}
	if !validUpstreamDomain.MatchString(d) {
		return fmt.Errorf("invalid config: service.upstreamDomain must be a fully-qualified domain name (e.g. 'api.minimax.io'), got '%s'", domain)
	}
	return nil
}

// validProviderCountry matches a two-letter ISO 3166-1 alpha-2 country code.
// Format-only check (not validated against the full code list) — the value is a
// display hint, so enforcing two ASCII letters is enough to keep it well-formed.
var validProviderCountry = regexp.MustCompile(`^[A-Z]{2}$`)

// validCanonicalID matches a bare lowercase canonical model identifier
// (e.g. "glm-5.1", "deepseek-v3", "whisper-large-v3"). Disallows slashes
// so namespaced names like "zai-org/GLM-5-FP8" cannot be set as canonical
// — those belong in ModelType (the on-chain advertised name) instead.
var validCanonicalID = regexp.MustCompile(`^[a-z0-9][a-z0-9.\-]*$`)

// knownTokenBilledSTTModels enumerates the bare canonical names of STT
// models whose usage upstream is shaped as input/output tokens (rather than
// duration seconds). The list is intentionally exhaustive — pattern matching
// against a substring like "gpt-4o" would catch unrelated multimodal models.
// When OpenAI ships a new token-billed transcription model, add it here.
var knownTokenBilledSTTModels = map[string]struct{}{
	"gpt-4o-transcribe":      {},
	"gpt-4o-mini-transcribe": {},
}

// tokenBilledSTTCanonicalName returns the recognized bare canonical name if
// the given STT service is configured against a known token-billed model, or
// "" otherwise. Checks every field that might carry a model identifier
// (ModelType, UpstreamModel, CanonicalID, ModelAliases) and strips any
// "org/" namespace prefix so e.g. "openai/gpt-4o-transcribe" matches.
func tokenBilledSTTCanonicalName(svc *Service) string {
	candidates := []string{svc.ModelType, svc.UpstreamModel, svc.CanonicalID}
	candidates = append(candidates, svc.ModelAliases...)
	for _, c := range candidates {
		if c == "" {
			continue
		}
		bare := c
		if i := strings.LastIndex(c, "/"); i >= 0 {
			bare = c[i+1:]
		}
		if _, ok := knownTokenBilledSTTModels[bare]; ok {
			return bare
		}
	}
	return ""
}

// ModelArchitecture describes the model's input/output modalities.
type ModelArchitecture struct {
	Modality         string   `yaml:"modality" json:"modality"`                  // Required. e.g., "text->text", "text+image->text"
	InputModalities  []string `yaml:"inputModalities" json:"input_modalities"`   // Required. e.g., ["text"], ["text", "image"]
	OutputModalities []string `yaml:"outputModalities" json:"output_modalities"` // Required. e.g., ["text"]
	// URLInputModalities is optional: the media input modalities (image, video)
	// the upstream also accepts as a link it downloads itself, not only inline
	// as a base64 data: URI. Inline is assumed for every input modality; list a
	// modality here only after a real request with a link worked on every API
	// format this service serves. The router routes link requests only to
	// services declaring it. Each entry must also be in InputModalities.
	URLInputModalities []string `yaml:"urlInputModalities" json:"url_input_modalities,omitempty"`
	// MaxInputBytes is optional: per media input modality (image, video), the
	// largest single item, in decoded bytes, the upstream takes. The router
	// sends a request carrying a larger inline item elsewhere, or refuses it,
	// instead of letting the upstream answer an opaque 400. Declare only a
	// measured limit; each key must also be in InputModalities.
	MaxInputBytes map[string]int64 `yaml:"maxInputBytes" json:"max_input_bytes,omitempty"`
	InstructType  string           `yaml:"instructType" json:"instruct_type,omitempty"` // Optional. e.g., "none", "alpaca", "chatml"
	Tokenizer     string           `yaml:"tokenizer" json:"tokenizer,omitempty"`        // Optional. Tokenizer identifier, e.g., "cl100k_base", "o200k_base", "llama3"
}

// urlInputModalities are the input modalities a link can carry.
var urlInputModalities = map[string]bool{"image": true, "video": true}

// Validate checks that all required ModelArchitecture fields are set.
func (a *ModelArchitecture) Validate() error {
	if a.Modality == "" {
		return fmt.Errorf("service.modelInfo.architecture.modality is required")
	}
	if len(a.InputModalities) == 0 {
		return fmt.Errorf("service.modelInfo.architecture.inputModalities is required")
	}
	if len(a.OutputModalities) == 0 {
		return fmt.Errorf("service.modelInfo.architecture.outputModalities is required")
	}
	for m, n := range a.MaxInputBytes {
		if !urlInputModalities[m] {
			return fmt.Errorf("service.modelInfo.architecture.maxInputBytes: %q is not image or video", m)
		}
		if !slices.Contains(a.InputModalities, m) {
			return fmt.Errorf("service.modelInfo.architecture.maxInputBytes: %q is not in inputModalities", m)
		}
		if n <= 0 {
			return fmt.Errorf("service.modelInfo.architecture.maxInputBytes.%s: must be a positive byte count", m)
		}
	}
	for _, m := range a.URLInputModalities {
		if !urlInputModalities[m] {
			return fmt.Errorf("service.modelInfo.architecture.urlInputModalities: %q is not image or video", m)
		}
		if !slices.Contains(a.InputModalities, m) {
			return fmt.Errorf("service.modelInfo.architecture.urlInputModalities: %q is not in inputModalities", m)
		}
	}
	return nil
}

// API surface format identifiers used in ModelInfo.SupportedFormats. They name
// the request surface a chat model accepts: APIFormatOpenAI is the OpenAI
// /chat/completions shape, APIFormatAnthropic is the Anthropic /v1/messages
// shape. The request path enforces these against the resolved model (see
// ctrl.enforceRequestFormat) so a client can't hit a surface whose usage the
// upstream doesn't report (which would silently misbill).
//
// These names, and the reasoning vocabulary below, are defined once in the
// shared parameter library (github.com/0gfoundation/0g-param-normalization),
// which does the request-path translation; config validation keys off the
// same values.
const (
	APIFormatOpenAI    = paramnorm.APIFormatOpenAI
	APIFormatAnthropic = paramnorm.APIFormatAnthropic
)

// ParamChatTemplateKwargs is the supportedParameters entry naming the container
// vLLM/SGLang models accept for chat-template variables. Both the request-path
// translation (the shared library) and ModelInfo.Validate key off
// it, so it lives here as the single source of truth.
const ParamChatTemplateKwargs = paramnorm.ParamChatTemplateKwargs

// ParamThinking is the supportedParameters entry naming the OpenAI-surface
// `thinking` object (MiniMax, Zhipu GLM): {"type": <ThinkingType…>}. Like
// ParamChatTemplateKwargs it is shared by the request-path translation
// (the shared library) and ModelInfo.Validate.
const ParamThinking = paramnorm.ParamThinking

// The values a `thinking` object's "type" may take on the OpenAI surface. Which
// of them an upstream accepts differs per model, even within one vendor — see
// ModelInfo.ThinkingTypes.
const (
	ThinkingTypeEnabled  = paramnorm.ThinkingTypeEnabled
	ThinkingTypeAdaptive = paramnorm.ThinkingTypeAdaptive
	ThinkingTypeDisabled = paramnorm.ThinkingTypeDisabled
)

// thinkingTypeValues lists the ThinkingType constants, for validation messages.
var thinkingTypeValues = []string{ThinkingTypeEnabled, ThinkingTypeAdaptive, ThinkingTypeDisabled}

// NormalizeThinkingType returns the canonical spelling of a thinking.type value
// (trimmed, lower-cased) and whether it is one the broker knows. The request
// path writes the canonical spelling, so a "Adaptive" in config still reaches
// the upstream as "adaptive".
func NormalizeThinkingType(t string) (string, bool) {
	return paramnorm.NormalizeThinkingType(t)
}

// ReasoningEffortLadder is the reasoning_effort ladder in increasing depth, as
// accepted by vLLM's ChatCompletionRequest. "none" is deliberately absent: it
// means "no reasoning at all" rather than a depth, and the broker expresses off
// through the dialect's own toggle (e.g. enable_thinking: false), never as a
// level. Order is significant — ReasoningEffortRank returns an index into it, and
// the request path resolves a client's request to the deepest declared level that
// does not exceed it.
var ReasoningEffortLadder = paramnorm.ReasoningEffortLadder

// ReasoningEffortRank returns level's position in ReasoningEffortLadder, and
// whether it is a known level. Matching is case-insensitive and
// whitespace-trimmed, mirroring how the request path normalizes an inbound
// reasoning_effort.
func ReasoningEffortRank(level string) (int, bool) {
	return paramnorm.ReasoningEffortRank(level)
}

// IsReasoningEffortLevel reports whether level names a depth on the
// reasoning_effort ladder.
func IsReasoningEffortLevel(level string) bool {
	return paramnorm.IsReasoningEffortLevel(level)
}

// ModelInfo holds optional metadata for the /v1/models endpoint.
// These fields enrich the on-chain service data with static model details.
// When provided, name, description, contextLength, architecture, and supportedParameters are required.
type ModelInfo struct {
	Name                string                 `yaml:"name"`                // Required. Human-readable display name
	Description         string                 `yaml:"description"`         // Required. Model description
	ContextLength       int                    `yaml:"contextLength"`       // Required. Max context window size in tokens
	MaxCompletionTokens int                    `yaml:"maxCompletionTokens"` // Optional. Max output tokens
	Architecture        *ModelArchitecture     `yaml:"architecture"`        // Required. Model architecture details
	SupportedParameters []string               `yaml:"supportedParameters"` // Required. e.g., ["temperature", "top_p", "max_tokens"]
	SupportedFormats    []string               `yaml:"supportedFormats"`    // Optional. API surfaces this model accepts: "openai" (/chat/completions) and/or "anthropic" (/v1/messages). When omitted the model is unconstrained and accepts every surface (backward compatible); when set, requests on an undeclared surface are rejected (see ctrl.enforceRequestFormat).
	DefaultParameters   map[string]interface{} `yaml:"defaultParameters"`   // Optional. Default values for parameters, e.g., {"temperature": 0.7, "top_p": 0.9}
	TeeType             string                 `yaml:"teeType"`             // Optional. TEE hardware type, e.g., "TDX", "SEV", "SGX", "H100"
	ExpirationDate      string                 `yaml:"expirationDate"`      // Optional. Model availability expiration in RFC3339 format, e.g., "2026-12-31T00:00:00Z". After this instant the broker rejects requests for the model with HTTP 410.

	// ReasoningEffortLevels lists the reasoning_effort values this model's chat
	// template accepts as a graded thinking-depth control, e.g. ["low", "high",
	// "max"] for GLM-5.3. Optional, and only meaningful alongside
	// chat_template_kwargs in supportedParameters: when set, the broker
	// re-expresses a client's reasoning_effort as the nested
	// chat_template_kwargs.reasoning_effort instead of collapsing it to the
	// enable_thinking bool, so graded depth survives translation.
	//
	// Declare only values the template really accepts. The set differs per model
	// family and is not guessable (GLM-5.2 takes high/max, GLM-5.3 adds low,
	// Qwen3.8-style templates take low/medium/xhigh), and a template that
	// validates its input rejects an unknown value with a Jinja error surfaced as
	// HTTP 400 — which is why the broker writes nothing here unless a model opts
	// in. See docs/design/reasoning-translation.md.
	//
	// On a row the library's built-in parameter rules name and whose rules
	// mark some levels supported (glm-5.3, glm-5.3-flash), a request whose
	// level the rules have a verdict on is written with the rules' supported
	// levels; this list then only says that the engine takes a graded level
	// at all, and must be non-empty for that (K26;
	// docs/design/param-rules-apply.md). A level no rule covers is resolved
	// against this list, as before. Keep it within what the
	// template accepts and the rules within it too: a level the rules write is
	// not checked against this list at load.
	ReasoningEffortLevels []string `yaml:"reasoningEffortLevels"`

	// ThinkingTypes lists the thinking.type values this model's OpenAI-surface
	// `thinking` object accepts, e.g. ["adaptive", "disabled"] for MiniMax-M3.
	// Optional, and only meaningful alongside "thinking" in supportedParameters on
	// a model that does not declare the anthropic surface (there `thinking` is
	// Anthropic's own budgeted control and never a translation target). Unset
	// keeps the pair the broker has always written: "enabled" for on, "disabled"
	// for off.
	//
	// When set, a client's reasoning_effort is re-expressed as:
	//   - on:  "adaptive" when declared, otherwise "enabled";
	//   - off: "disabled" when declared. A model that declares no "disabled"
	//     cannot turn thinking off, so the request is forwarded as the client
	//     sent it and the upstream answers it.
	//
	// The accepted set differs per model even within one vendor: MiniMax-M3 takes
	// adaptive/disabled and rejects "enabled" with HTTP 400, MiniMax-M3.1-Flash
	// takes adaptive/enabled and rejects "disabled", MiniMax-M2.x takes all three.
	//
	// It is read only when "thinking" is the model's translation target, i.e. the
	// first native thinking control listed in supportedParameters (see
	// ctrl.paramRow). On a model served by several upstreams, set
	// it on each entry's modelInfo: a per-model modelInfo replaces the
	// service-level one wholesale. See docs/design/reasoning-translation.md.
	ThinkingTypes []string `yaml:"thinkingTypes"`

	// VideoSizeRatios maps output resolution (e.g., "1280x720") to a cost multiplier.
	// Used for video generation billing: fee = seconds × sizeRatio × outputPrice.
	// Defaults are applied if not configured (see DefaultVideoSizeRatios).
	VideoSizeRatios map[string]float64 `yaml:"videoSizeRatios"`

	// expiresAt is the parsed form of ExpirationDate, populated by Validate at
	// load time so request-path expiration checks never re-parse the string.
	// Zero value means no expiration is configured.
	expiresAt time.Time `yaml:"-"`
}

// Validate checks that all required ModelInfo fields are set.
// serviceType is the service type (e.g., "chatbot", "video-generation") and controls
// which fields are required. For video-generation, contextLength is optional since
// video models don't have a token context window.
func (m *ModelInfo) Validate(serviceType string) error {
	if m.Name == "" {
		return fmt.Errorf("service.modelInfo.name is required")
	}
	if m.Description == "" {
		return fmt.Errorf("service.modelInfo.description is required")
	}
	if serviceType != "video-generation" && m.ContextLength <= 0 {
		return fmt.Errorf("service.modelInfo.contextLength is required and must be positive")
	}
	if m.Architecture == nil {
		return fmt.Errorf("service.modelInfo.architecture is required")
	}
	if err := m.Architecture.Validate(); err != nil {
		return err
	}
	if len(m.SupportedParameters) == 0 {
		return fmt.Errorf("service.modelInfo.supportedParameters is required")
	}
	// supportedFormats is optional, but when set every entry must name a surface
	// the request path knows how to enforce — a typo (e.g. "anthropc") would
	// otherwise silently block ALL traffic on that surface at request time.
	for _, f := range m.SupportedFormats {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case APIFormatOpenAI, APIFormatAnthropic:
		default:
			return fmt.Errorf("service.modelInfo.supportedFormats contains unknown format %q (allowed: %q, %q)", f, APIFormatOpenAI, APIFormatAnthropic)
		}
	}
	// reasoningEffortLevels is optional, but a typo would be worse than useless:
	// the broker would write an unknown value into chat_template_kwargs and the
	// upstream template would reject the request. Validate membership in the
	// reasoning_effort ladder, and require the container parameter that makes the
	// declaration meaningful at all, so both mistakes fail at load time.
	if len(m.ReasoningEffortLevels) > 0 {
		for _, l := range m.ReasoningEffortLevels {
			if !IsReasoningEffortLevel(l) {
				return fmt.Errorf("service.modelInfo.reasoningEffortLevels contains unknown level %q (allowed: %s)", l, strings.Join(ReasoningEffortLadder, ", "))
			}
		}
		if !slices.Contains(m.SupportedParameters, ParamChatTemplateKwargs) {
			return fmt.Errorf("service.modelInfo.reasoningEffortLevels requires %q in supportedParameters (it names values for the nested chat_template_kwargs.reasoning_effort key)", ParamChatTemplateKwargs)
		}
	}
	// thinkingTypes is optional, but a mistake in it would look like a fix while
	// changing nothing: the request path writes only the known values, so a
	// misspelt one is silently ignored (the request keeps "enabled" or goes out
	// untranslated), and a declaration it can never read (no "thinking", or the
	// anthropic surface) is inert. Fail all of these at load time. Ordering is not
	// checked: a native control listed before "thinking" is translated into
	// instead (see the field's doc).
	if len(m.ThinkingTypes) > 0 {
		canTurnOn := false
		for _, t := range m.ThinkingTypes {
			n, ok := NormalizeThinkingType(t)
			if !ok {
				return fmt.Errorf("service.modelInfo.thinkingTypes contains unknown type %q (allowed: %s)", t, strings.Join(thinkingTypeValues, ", "))
			}
			if n != ThinkingTypeDisabled {
				canTurnOn = true
			}
		}
		if !canTurnOn {
			return fmt.Errorf("service.modelInfo.thinkingTypes must include %q or %q: the broker needs a value that turns thinking on", ThinkingTypeAdaptive, ThinkingTypeEnabled)
		}
		if !slices.Contains(m.SupportedParameters, ParamThinking) {
			return fmt.Errorf("service.modelInfo.thinkingTypes requires %q in supportedParameters (it names values for that object's type)", ParamThinking)
		}
		for _, f := range m.SupportedFormats {
			if strings.EqualFold(strings.TrimSpace(f), APIFormatAnthropic) {
				return fmt.Errorf("service.modelInfo.thinkingTypes has no effect on a model declaring the %q surface: its %q is Anthropic's budgeted control, which the broker does not translate", APIFormatAnthropic, ParamThinking)
			}
		}
	}
	// Parse the optional expiration once at load time so the request path never
	// re-parses it. An unparseable value is a config error (fail fast) rather
	// than a silently ignored string.
	if m.ExpirationDate != "" {
		t, err := time.Parse(time.RFC3339, m.ExpirationDate)
		if err != nil {
			return fmt.Errorf("service.modelInfo.expirationDate %q is not valid RFC3339 (e.g. \"2026-12-31T00:00:00Z\"): %w", m.ExpirationDate, err)
		}
		m.expiresAt = t
	}
	return nil
}

// ModelExpiration resolves the availability expiration for the given model,
// returning false when none is configured. Resolution mirrors /v1/models
// metadata: a per-model pricing entry's own ModelInfo wins wholesale (no
// field-level fallback), otherwise the service-level ModelInfo applies.
//
// In multi-model mode a model that resolves to no pricing entry (unknown, with
// no wildcard) returns false rather than inheriting the service-level
// expiration — such a request is not one this service serves, so it is left to
// the allowlist to reject as "not supported" instead of being mislabeled
// "expired".
func (s *Service) ModelExpiration(model string) (time.Time, bool) {
	return s.ModelExpirationFor(model, "")
}

// ModelExpirationFor is ModelExpiration keyed to a specific upstream identity
// (config.UpstreamIdentityHeader). A non-empty identity selects the EXACT
// same-model entry the router named, so retiring one upstream of a multi-upstream
// model gates exactly that upstream.
//
// identity="" answers for the model's CHEAPEST entry — the one an identity-less
// request is served by — which cuts both ways on a multi-upstream model:
//
//   - an expired DEARER sibling does not gate a header-less request (it is not
//     the entry serving it), and
//   - an expired CHEAPEST entry gates the public id for every header-less caller
//     even while the dearer sibling is live and still published in /v1/models.
//
// validateModelPricing warns at config load about the second case. For a
// single-entry model there is one entry and this is the original behavior
// byte-for-byte.
func (s *Service) ModelExpirationFor(model, identity string) (time.Time, bool) {
	mi := s.ModelInfo
	if s.HasMultiModelPricing() {
		// Resolve through the same path as the request allowlist (exact id, then
		// alias, then wildcard) so a request using a legacy alias is subject to the
		// SAME expiration gate as the canonical id — GetModelPricing alone would
		// miss aliases and let an alias bypass a model's 410-expiry.
		// With identity present the selected entry is authoritative; without it a
		// model with several upstreams answers for its cheapest entry.
		entry, _, err := s.ResolveRequestedModel(model, identity)
		if err != nil || entry == nil {
			return time.Time{}, false
		}
		if entry.ModelInfo != nil {
			mi = entry.ModelInfo
		}
	}
	if mi != nil && !mi.expiresAt.IsZero() {
		return mi.expiresAt, true
	}
	return time.Time{}, false
}

// EffectiveModelInfo resolves the ModelInfo that applies to a request for the
// given model, or nil when none is configured. Resolution mirrors ModelExpiration
// and the /v1/models metadata: in multi-model mode a per-model pricing entry's own
// ModelInfo wins wholesale (resolved alias-aware via ResolveRequestedModel, so a
// legacy alias is subject to the same metadata as its canonical id), otherwise the
// service-level ModelInfo applies; an unknown multi-model id with no wildcard entry
// resolves to nil — it is not a model this service serves. In single-model mode the
// service-level ModelInfo is returned regardless of the requested name.
func (s *Service) EffectiveModelInfo(model string) *ModelInfo {
	return s.EffectiveModelInfoFor(model, "")
}

// EffectiveModelInfoFor is EffectiveModelInfo keyed to a specific upstream
// identity (config.UpstreamIdentityHeader). When identity is non-empty it
// selects the EXACT same-model entry the router named, so per-model ModelInfo
// (max_tokens capping, reasoning translation) applies to the selected upstream
// instead of being silently taken from the cheapest entry on a multi-upstream model.
// identity="" reproduces the original single-entry behavior byte-for-byte.
func (s *Service) EffectiveModelInfoFor(model, identity string) *ModelInfo {
	mi := s.ModelInfo
	if s.HasMultiModelPricing() {
		// With identity present the selected entry is authoritative; without it a
		// model with several upstreams answers for its cheapest entry.
		entry, _, err := s.ResolveRequestedModel(model, identity)
		if err != nil || entry == nil {
			return nil
		}
		if entry.ModelInfo != nil {
			mi = entry.ModelInfo
		}
	}
	return mi
}

// SupportedFormatsFor returns the explicitly-configured API surface formats
// (APIFormatOpenAI / APIFormatAnthropic) for the resolved model, resolving the
// per-model ModelInfo the same way EffectiveModelInfoFor does. It returns nil when
// none is configured — callers treat nil as "unconstrained" so services written
// before format enforcement keep accepting every surface (backward compatible).
//
// identity is the upstream that selected the entry (config.UpstreamIdentityHeader):
// when a canonical model is served by several upstreams with DIFFERENT
// supportedFormats, it picks the surface set of the upstream the router named,
// instead of the cheapest entry's set. identity=="" reproduces the bare call
// (EffectiveModelInfoFor delegates to the same cheapest-entry resolution), which
// is byte-identical for a single-entry model.
func (s *Service) SupportedFormatsFor(model, identity string) []string {
	mi := s.EffectiveModelInfoFor(model, identity)
	if mi == nil {
		return nil
	}
	return mi.SupportedFormats
}

type Service struct {
	ServingURL  string `yaml:"servingUrl"`
	TargetURL   string `yaml:"targetUrl"`
	InputPrice  string `yaml:"inputPrice"`
	OutputPrice string `yaml:"outputPrice"`
	Type        string `yaml:"type"`
	ModelType   string `yaml:"model"`
	// UpstreamModel, when set, is the model identifier sent to the upstream targetUrl.
	// ModelType remains the identifier advertised on-chain and enforced on incoming
	// requests. Used to bridge a provider that wants to expose a stable public model
	// name while routing to an upstream that uses a different id (e.g. a
	// fallback where the public name is "zai-org/GLM-5-FP8" but expects
	// "z-ai/glm-5"). Empty means "send ModelType upstream as-is".
	UpstreamModel string `yaml:"upstreamModel"`
	// ModelAliases are legacy model identifiers accepted on incoming requests in
	// addition to ModelType. Allows changing the advertised model name without
	// breaking clients that still send the old name. Out-of-set requests are
	// still rejected.
	ModelAliases []string `yaml:"modelAliases"`
	// CanonicalID is the canonical model identifier this service maps to in the
	// router's catalog (e.g. "glm-5.1", "deepseek-v3"). Bare lowercase, no
	// namespace. Optional — when empty, the router falls back to its own
	// registry-based mapping from ModelType. Also accepted as a valid model
	// identifier on incoming requests (in addition to ModelType and ModelAliases).
	// Not written on-chain, so changing it does not invalidate user
	// acknowledgements.
	CanonicalID      string            `yaml:"canonicalId"`
	Verifiability    string            `yaml:"verifiability"`
	AdditionalSecret map[string]string `yaml:"additionalSecret" json:"-"` // json:"-": secret headers (upstream API key) never marshaled
	VerifierURL      string            `yaml:"verifierUrl"`
	TargetTeeAddress string            `yaml:"targetTeeAddress"`
	TargetSeparated  bool              `yaml:"targetSeparated"`
	ProviderStake    string            `yaml:"providerStake"` // Stake amount for first-time service registration (default: 100000000000000000000 = 100 0G)
	OwnedBy          string            `yaml:"ownedBy"`       // Organization name for owned_by in /v1/models and, on a tool service, /v1/tools (e.g., "0G Foundation"). Optional, but the router lists a provider only if owned_by is exactly "0G Foundation" (the monitor copies it, and leaves it out when empty)
	ModelInfo        *ModelInfo        `yaml:"modelInfo"`

	// ProviderType distinguishes between "decentralized" (GPU providers) and "centralized" (OpenAI, Anthropic).
	// Defaults to "decentralized" if not set.
	ProviderType string `yaml:"providerType"`
	// ProviderIdentity identifies the centralized provider (e.g., "openai", "anthropic").
	// Only used when ProviderType is "centralized".
	ProviderIdentity string `yaml:"providerIdentity"`
	// TargetTLSProxy declares that TargetURL is a protocol-translation sidecar
	// running INSIDE this broker's own TEE (same CVM, same TDX quote) rather than
	// the vendor endpoint itself — the deployment shape used for a vendor whose
	// wire protocol the broker doesn't speak natively (see api/videotranslator).
	//
	// It exists because a sidecar breaks the centralized routing proof's evidence
	// chain: the proof binds the leaf certificate of the connection that reached
	// the vendor, read from resp.TLS, but with a shim in front the broker's own hop
	// is plaintext HTTP on the compose network and the vendor handshake happens in
	// the shim. Setting this makes the broker take the fingerprint from the shim's
	// tee.HeaderUpstreamCertFingerprint response header instead, and waives the
	// HTTPS requirement on TargetURL.
	//
	// SECURITY: only set this when the target really is in-enclave. The header is a
	// plain string an upstream can put whatever it likes in; what makes it evidence
	// is that the shim is covered by the same attestation as the broker. Pointing
	// this at an external host would let that host dictate its own routing proof.
	// The broker never reads the header when this is false, so a rogue upstream on
	// an ordinary centralized deployment cannot forge a fingerprint.
	TargetTLSProxy bool `yaml:"targetTLSProxy"`
	// UpstreamDomain is the vendor FQDN the in-enclave translator actually connects
	// to (e.g. "api.minimax.io"). Required with targetTLSProxy, meaningless without
	// it, and published as serving_domain in GET /v1/models.
	//
	// It exists because targetTLSProxy makes TargetURL an in-CVM container name,
	// which is both the wrong thing to publish (internal topology) and a violation
	// of serving_domain's contract — that field is specified as matching the SNI /
	// certificate SAN of the upstream connection, which the broker no longer makes
	// itself. Suppressing it instead would leave a verifier holding a certificate
	// fingerprint with no host to check it against: provider_identity alone is not
	// enough, since a vendor can front several endpoints (MiniMax serves
	// api.minimax.io and api.minimaxi.com with different certificates).
	//
	// Unlike targetTLSProxy this is NOT a value the operator has to be trusted on,
	// and that asymmetry is the whole reason it can be operator-declared: a wrong
	// domain is self-defeating. A verifier fetches this host's real certificate and
	// compares it against the fingerprint in the signed routing proof, so declaring
	// a host the translator does not talk to makes verification FAIL rather than
	// succeed falsely. It buys verifiability without buying trust.
	UpstreamDomain string `yaml:"upstreamDomain"`
	// ProviderName is an optional human-readable display name for the provider
	// (e.g., "OpenAI", "Aliyun (CN)"). Surfaced as provider_name in /v1/models for
	// presentation only. Unlike ProviderIdentity (a lowercase machine key), this is
	// freeform and may carry brand casing. Applies to any provider type.
	ProviderName string `yaml:"providerName"`
	// ProviderCountry is an optional ISO 3166-1 alpha-2 country code (e.g., "US",
	// "CN") identifying the provider's jurisdiction, surfaced as provider_country
	// in /v1/models. Normalized to uppercase. Display/discovery hint only — it is
	// self-asserted by the broker and not verifiable. Applies to any provider type.
	ProviderCountry string `yaml:"providerCountry"`

	// PriceDenomination selects how input/output prices are expressed:
	//   "NATIVE" (default): InputPrice/OutputPrice are wei amounts, written to chain as-is.
	//   "USD":              InputPriceUSDPerMillionTokens/OutputPriceUSDPerMillionTokens are USD decimal strings.
	//                       The PriceUpdateProcessor converts them to wei using a live rate.
	PriceDenomination string `yaml:"priceDenomination"`
	// InputPriceUSDPerMillionTokens is the input-side price in USD per 1M
	// tokens, as a decimal string (e.g. "0.50" = $0.50 per 1M input tokens,
	// matching the convention used by OpenAI/Anthropic pricing tables).
	// Required iff PriceDenomination == "USD".
	InputPriceUSDPerMillionTokens string `yaml:"inputPriceUSDPerMillionTokens"`
	// OutputPriceUSDPerMillionTokens is the output-side price in USD per 1M
	// tokens, decimal string.  Required iff PriceDenomination == "USD".
	OutputPriceUSDPerMillionTokens string `yaml:"outputPriceUSDPerMillionTokens"`

	// OutputPriceUSDPerImage is the USD price per generated image for a
	// USD-denominated image-generation / image-editing service (decimal string,
	// e.g. "0.04" = $0.04 per image). It is REQUIRED — and the per-1M-token USD
	// fields are forbidden — for those service types under USD denomination,
	// because an image bills per image, not per token. At config load it is
	// normalized into OutputPriceUSDPerMillionTokens (×1e6, with the input side
	// fixed at "0") so the existing token-shaped USD machinery (price feed,
	// on-chain ceiling, wei conversion, /v1/models display) prices and advertises
	// it unchanged — the pipeline's ÷1e6 quantum cancels the ×1e6 normalization to
	// yield wei-per-image. Mirrors OutputPriceUSDPerSecond for video. See validate.
	OutputPriceUSDPerImage string `yaml:"outputPriceUSDPerImage"`

	// OutputPriceUSDPerSecond is the USD price per effective output second for a
	// USD-denominated single-model video-generation service (decimal string, e.g.
	// "0.4" = $0.40 per effective second). It is REQUIRED — and the per-1M-token
	// USD fields are forbidden — for that service type under USD denomination when
	// no modelPricing entries are configured, because video bills per output
	// second, not per token. At config load it is normalized into
	// OutputPriceUSDPerMillionTokens (×1e6, with the input side fixed at "0"), same
	// as OutputPriceUSDPerImage, so the existing token-shaped USD machinery prices
	// and advertises it unchanged. When modelPricing is configured, per-model
	// ModelPricingEntry.OutputPriceUSDPerSecond carries the price instead and this
	// field must be left empty. See validate.
	OutputPriceUSDPerSecond string `yaml:"outputPriceUSDPerSecond"`

	// ModelPricing defines per-model pricing for a provider that serves multiple models.
	// When configured, the broker validates requested models against this allowlist
	// and bills at model-specific rates instead of the single on-chain price.
	// On-chain registration uses max(model prices) as InputPrice/OutputPrice.
	// Any providerType; a decentralized provider's per-model targetUrl must stay
	// inside its CVM (see validateModelPricing).
	ModelPricing []ModelPricingEntry `yaml:"modelPricing"`

	// modelPricingMap is a derived lookup map built during config validation.
	modelPricingMap map[string]*ModelPricingEntry `yaml:"-"`
	// modelAliasMap is a derived lookup from per-entry ModelAliases to the owning
	// entry, built alongside modelPricingMap. Lets the multi-model request path
	// accept a legacy model id and resolve it to its canonical pricing entry.
	modelAliasMap map[string]*ModelPricingEntry `yaml:"-"`
	// modelPricingByIdentity keys entries by (canonical model id, effective
	// providerIdentity), so one broker can hold several entries for the SAME model
	// at different upstreams. Effective identity is the per-model providerIdentity
	// or, when empty, the service-level one (see EffectiveProviderIdentity).
	modelPricingByIdentity map[string]*ModelPricingEntry `yaml:"-"`

	// InjectBodyFields, when set, are top-level key/value pairs merged into the
	// JSON request body forwarded to a chatbot targetUrl. It lets an operator set
	// upstream defaults/overrides per provider without code changes. The canonical
	// use is OpenRouter provider routing — pin a backend while allowing fallbacks
	// on failure — but it is generic: e.g. force reasoning off on a route, or set
	// any other upstream-understood field:
	//
	//   injectBodyFields:
	//     provider:                  # OpenRouter provider-routing object
	//       order: ["DeepInfra"]
	//       allow_fallbacks: true
	//       require_parameters: true
	//     reasoning:
	//       enabled: false           # e.g. disable thinking on this route
	//
	// Server-config-wins: each injected key overwrites any client-supplied value
	// of the same name, so users cannot steer it. Key names are NOT validated
	// against an allowlist (the upstream is the authority on accepted keys), but:
	//   - a denylist of broker-critical fields (model, messages, stream,
	//     stream_options, lora_adapter_name) is REJECTED at load — overriding them
	//     would break model enforcement / usage-based billing / LoRA rewriting
	//     (see protectedInjectBodyFields);
	//   - at config load the map is normalized and checked JSON-serializable so a
	//     nested-object value (e.g. provider.max_price) cannot pass load yet fail
	//     every request at marshal time — see normalizeInjectBodyFields.
	// Empty or unset means the body is forwarded unchanged (backward compatible).
	// Only applied for the chatbot service type; rejected for others at load.
	InjectBodyFields map[string]interface{} `yaml:"injectBodyFields"`

	// StripBodyFields, when set, are keys REMOVED from the JSON request
	// body before it is forwarded to a chatbot targetUrl. It is the surgical
	// counterpart of injectBodyFields: a denylist of client-supplied params the
	// upstream does not accept. The motivating case is OpenRouter returning 404 for
	// a request carrying a param the picked backend lacks (e.g. logprobs /
	// top_logprobs) — the broker strips it rather than letting the upstream reject
	// the whole request:
	//
	//   stripBodyFields:
	//     - logprobs
	//     - top_logprobs
	//
	// It is deliberately a denylist, NOT an allowlist derived from
	// modelInfo.supportedParameters: that field advertises sampling capabilities
	// for /v1/models and is not an exhaustive set of legal body keys, so using it
	// to strip would silently drop legitimate params (max_completion_tokens, n,
	// tools, response_format, …). A denylist can only remove keys the operator
	// names, so the worst case is a missed param that keeps 404-ing (loud,
	// discoverable) rather than a legitimate request silently mangled.
	//
	// The "worst case is a loud 404" guarantee holds only for params the upstream
	// REQUIRES/rejects. Stripping a param the upstream merely accepts changes
	// request behavior silently with no error — in particular do NOT strip
	// cost-affecting keys (max_tokens / max_completion_tokens, etc.): removing an
	// output cap can uncap generation and inflate the output-token bill the user
	// pays. List only params that actually cause upstream rejection.
	//
	// An entry may be a dotted path to a nested key ("thinking.display"): only
	// that leaf is removed and its parent object stays. A top-level key spelled
	// exactly like the entry takes precedence, so plain entries are unaffected.
	//
	// Matching is case-sensitive and exact: an entry must equal the JSON key the
	// client sends byte-for-byte ("logprobs", not "Logprobs"). A typo loads fine
	// but silently never matches; confirm via the per-request "stripped … field(s)"
	// log that the denylist is firing.
	//
	// Broker-critical fields (model, messages, stream, stream_options,
	// lora_adapter_name) are REJECTED at load — stripping them would break model
	// enforcement / usage-based billing / LoRA rewriting (same protected denylist
	// as injectBodyFields; see protectedInjectBodyFields). Names are otherwise NOT
	// validated against an allowlist (the upstream is the authority on accepted
	// keys). Applied BEFORE injectBodyFields, so an operator may strip a client's
	// value and then inject the server's own. Empty or unset means the body is
	// forwarded unchanged. Only applied for the chatbot service type; rejected for
	// others at load.
	StripBodyFields []string `yaml:"stripBodyFields"`

	// RequestProfile names the upstream engine whose request schema chat requests
	// are normalized against before forwarding (only "sglang" today; see
	// request_profile.go in the shared library for the rules). A newer client — Claude Code sending
	// thinking.display "updates", say — can carry a value the engine's schema
	// does not list yet, and the engine then 400s the whole request. The profile
	// drops such a field when the upstream's default is a valid reading of the
	// request without it, the way OpenRouter providers "ignore unknown
	// parameters"; structural fields are never touched. Unlike stripBodyFields it
	// acts on values, not names, so a field is removed only when its value is one
	// the engine rejects. A per-model requestProfile overrides this one. Empty
	// means off. Only supported for the chatbot service type.
	RequestProfile string `yaml:"requestProfile"`

	// RequestProfileEnforce makes requestProfile drop what it finds. While false
	// the broker only logs what it would drop ("request profile ... would drop"),
	// so a profile can be watched on live traffic before it changes any request.
	RequestProfileEnforce bool `yaml:"requestProfileEnforce"`

	// EnforceMaxCompletionTokens makes the output cap binding instead of
	// decorative. The cap is the advertised modelInfo.maxCompletionTokens, or
	// on a row the built-in parameter rules name the rules' limit where that
	// is lower (see below); "advertised maximum" in what follows means that.
	//
	// Today that number is published in /v1/models and enforced by nobody: the
	// broker does not read it, and an OpenAI-compatible engine given no
	// max_tokens generates until it hits the context window. On a self-hosted
	// engine that is not a billing curiosity but a capacity problem — one
	// unbounded reasoning request holds its KV slot for as long as it keeps
	// producing, and KV is what the box actually runs out of.
	//
	// With this on, a chatbot request's output cap is clamped to the resolved
	// model's maxCompletionTokens: absent (or null) it is set, higher it is
	// lowered, lower it is left alone. Take-the-minimum, never raise — a client
	// asking for 512 tokens still gets 512.
	//
	// injectBodyFields cannot express this. It is server-config-wins by
	// definition, so it would rewrite that client's 512 to the cap and charge
	// them for output they did not ask for.
	//
	// On a row the library's built-in parameter rules name (the public 0G
	// rows; docs/design/param-rules-apply.md), the cap is the smaller of the
	// rules' limit for the row on that surface and maxCompletionTokens: the
	// rules say the most the row can output, and lowering maxCompletionTokens
	// (to relieve KV pressure, say) takes effect and is what /v1/models
	// advertises. Raising it above the rules' limit does not raise the cap, so
	// /v1/models then advertises more than is enforced: raise the rules' too.
	// When the two differ the broker says so once per model and surface, on
	// the first request there while enforceMaxCompletionTokens is on (with it
	// off nothing is capped and nothing is said). A model with no
	// modelInfo (no declared max_tokens spelling) gets no cap, from the rules
	// either. Elsewhere, as below.
	//
	// No-op unless the resolved model declares a positive maxCompletionTokens.
	// Off by default: turning it on changes what reaches the upstream, and a
	// provider whose advertised value is stale would start truncating.
	//
	// Turning it on also requires every servable model to declare max_tokens or
	// max_completion_tokens in supportedParameters, so the cap this injects uses
	// a spelling the upstream accepts, and forbids stripBodyFields or
	// injectBodyFields on either key at BOTH levels — strip would delete the cap
	// this pass sets, and inject would overwrite it, which can raise it above the
	// advertised maximum. Config load refuses all of these.
	//
	// The cap is injected whole or not at all: when a conservative reading of the
	// prompt says the advertised maximum no longer fits in the context window,
	// nothing is injected and the engine decides from the real token count. A cap
	// derived from that estimate would be far too small on a long prompt, and on
	// a reasoning model a small cap is consumed by thinking tokens before any
	// answer starts.
	//
	// The reading is deliberately conservative (three bytes per token, against a
	// measured 3.07 for rare CJK and 3.50 for source code), because an injected
	// cap that overflows the window is a hard 400 on a request that worked before
	// the flag was set, while reading high only forwards without a cap.
	//
	// Be clear about what that costs, though, since it is not nothing. The
	// fail-open band starts once the estimated prompt passes contextLength minus
	// maxCompletionTokens: about 2.9 MB of prompt text on a 1M-token window
	// advertising 32k, 672 KB on a 256k window, 72 KB on a 32k one. Inside it the
	// request generates up to whatever the window still allows, which on the
	// widest configuration is roughly ten times the advertised cap. The narrower
	// the window relative to the cap, the closer that bound gets to the cap
	// itself. Only prompt-bearing text is measured, so an image or other non-text
	// attachment no longer pushes a request into that band by its byte length.
	EnforceMaxCompletionTokens bool `yaml:"enforceMaxCompletionTokens"`
}

// IsCentralized returns true if this service routes to a centralized API provider.
func (s *Service) IsCentralized() bool {
	return s.ProviderType == constant.ProviderTypeCentralized
}

// IsStandard returns true if this service is a "standard" pure forwarder: no TEE
// verification, no response signing, and a hidden upstream (no provider identity
// or upstream domain published). See constant.ProviderTypeStandard.
func (s *Service) IsStandard() bool {
	return s.ProviderType == constant.ProviderTypeStandard
}

// IsSPML returns true for the verifiable-inference provider: LDD-verified
// serving with pool-funded GPU payouts. See constant.ProviderTypeSPML.
func (s *Service) IsSPML() bool {
	return s.ProviderType == constant.ProviderTypeSPML
}

// IsSelfHosted returns true when the model runs beside the broker rather than
// behind someone else's API — decentralized and spml.
//
// This exists so that "not a forwarder" stops being written as an implicit else
// branch. Every such branch was correct only because decentralized happened to
// be the default; spell the predicate out and adding a fifth type stays a
// local change instead of an audit of every conditional.
func (s *Service) IsSelfHosted() bool {
	return !s.IsForwarder()
}

// IsForwarder returns true for provider types that proxy to an external upstream
// rather than co-locating the model with the broker (centralized and standard).
// These share forwarding behavior: TargetSeparated is forced, per-model pricing is
// allowed, and no LLM attestation is hosted locally.
func (s *Service) IsForwarder() bool {
	return s.IsCentralized() || s.IsStandard()
}

// IsUSDDenominated returns true if this service's prices are configured in USD
// and must be converted to wei by the price-feed subsystem.
func (s *Service) IsUSDDenominated() bool {
	return s.PriceDenomination == constant.PriceDenominationUSD
}

// PriceFeedConfig controls the 0G/USD rate feed used when service.priceDenomination == "USD".
// Rate is never persisted — it's a transient value inside each update tick. Only the derived
// wei prices are stored (in the in-memory cache and on-chain).
type PriceFeedConfig struct {
	// Sources lists the price-feed source identifiers to query in parallel.
	// Known identifiers: "coingecko", "binance".
	// The aggregator returns the median of healthy sources; at least MinQuorum
	// sources must respond successfully for an update to proceed.
	//
	// Each source's 0G trading symbol is hardcoded in the pricefeed factory
	// (see pricefeed.BuildSources); the symbols aren't an operator choice
	// because this broker only ever prices 0G.
	Sources []string `yaml:"sources"`
	// UpdateInterval is how often the processor fetches a fresh rate and
	// refreshes the in-memory wei price cache.
	UpdateInterval time.Duration `yaml:"updateInterval"`
	// StalenessThreshold rejects new requests (fail-closed) if the last
	// successful cache refresh is older than this.  Must be >= UpdateInterval.
	// Defaults to 3 × UpdateInterval when unset — three consecutive tick
	// failures (each of which runs its own retry loop first) before readers
	// start erroring, which scales naturally with the refresh cadence.
	StalenessThreshold time.Duration `yaml:"stalenessThreshold"`
	// MinOnChainUpdateBps is the drift threshold (in basis points, 1/10000)
	// between the newly-derived wei price and the currently-registered
	// on-chain price.  Drift <= threshold skips the on-chain tx; drift >
	// threshold triggers it.
	//
	// Unset / zero value is treated as "not configured" and resolves to the
	// default of 100 bps (1%).  Operators wanting "push on every change"
	// should set 1 (0.01%).
	MinOnChainUpdateBps int `yaml:"minOnChainUpdateBps"`
	// MaxRateDeviationBps is the max deviation (in bps) from the aggregated median
	// a single source may report before it's dropped as an outlier.
	MaxRateDeviationBps int `yaml:"maxRateDeviationBps"`
	// MinQuorum is the minimum number of healthy sources required to compute a
	// new rate. If fewer sources respond successfully, the tick is skipped and
	// the last good cache entry remains in use (subject to StalenessThreshold).
	MinQuorum int `yaml:"minQuorum"`
	// CoinGeckoAPIKey, when set, authenticates requests to CoinGecko so that
	// the per-key rate limit applies instead of the (much stricter) shared
	// anonymous limit.  Setting one is strongly recommended — the anonymous
	// free tier causes quorum failures regularly in production.  Whether
	// this key is a Demo (free) or Pro (paid) key is selected via
	// CoinGeckoKeyType; the two key tiers use different endpoints and
	// different request headers and are not interchangeable.
	CoinGeckoAPIKey string `yaml:"coinGeckoApiKey"`
	// CoinGeckoKeyType selects which CoinGecko key tier CoinGeckoAPIKey
	// belongs to.  Allowed values: "demo" (free tier — uses api.coingecko.com
	// with x-cg-demo-api-key) or "pro" (paid tier — uses pro-api.coingecko.com
	// with x-cg-pro-api-key).  Defaults to "demo" when CoinGeckoAPIKey is set,
	// since the free Demo tier (30 req/min) is sufficient for typical update
	// cadences.  Ignored when CoinGeckoAPIKey is empty.
	CoinGeckoKeyType string `yaml:"coinGeckoKeyType"`
	// UserAgent is the User-Agent header sent to every source.  Providers
	// using private rate-feed deployments or whitelisted plans can set a
	// stable identifier here so upstream operators can grant them higher
	// limits.  Defaults to "0g-serving-broker/pricefeed".
	UserAgent string `yaml:"userAgent"`
	// HTTPTimeout bounds per-request HTTP timeout for each source.
	HTTPTimeout time.Duration `yaml:"httpTimeout"`
}

// CacheTokenBillingConfig defines configuration for cache-aware token billing.
// When enabled, cache-READ input tokens (reported by the LLM via
// prompt_tokens_details.cached_tokens, or Anthropic's cache_read_input_tokens)
// are billed at a discounted rate: inputPrice / Divisor.
//
// Optionally, cache-WRITE tokens (cache creation) are billed at a premium in up
// to two tiers, mirroring how upstreams (Anthropic/Bedrock) price cache writes by
// TTL:
//
//   - The DEFAULT / 5-minute tier: inputPrice * WriteMultiplierNumerator /
//     WriteMultiplierDenominator. Applies to the OpenAI path's
//     usage.prompt_tokens_details.cache_write_tokens (where OpenRouter and dgrid
//     report it), to Anthropic's cache_creation.ephemeral_5m_input_tokens, and to
//     any cache-creation tokens with no TTL breakdown. Anthropic's 5-minute rate
//     is 1.25x (num=5, den=4).
//   - The 1-hour tier: inputPrice * Write1hMultiplierNumerator /
//     Write1hMultiplierDenominator. Applies to Anthropic's
//     cache_creation.ephemeral_1h_input_tokens. Anthropic's 1-hour rate is 2x
//     (num=2, den=1). When left unset, 1-hour cache-write tokens fall back to the
//     default tier's multiplier (and, if that is also unset, to full input price).
//
// When the default write multiplier is unset (either field 0), cache-write tokens
// fall back to full input price (1x) — the prior behavior.
type CacheTokenBillingConfig struct {
	Enabled bool  `yaml:"enabled"` // Enable cache-aware billing (default: false)
	Divisor int64 `yaml:"divisor"` // Discount divisor for cache-read tokens (e.g., 4 means 25% of full price)
	// WriteMultiplierNumerator / WriteMultiplierDenominator express the DEFAULT
	// (5-minute) cache-write premium as a fraction of the input price
	// (fee = inputPrice * num / den). When set, the fraction must be >= 1x
	// (num >= den >= 1) since a cache write is a premium, never a discount; leaving
	// either at 0 disables the premium and bills cache-write tokens at full input
	// price.
	WriteMultiplierNumerator   int64 `yaml:"writeMultiplierNumerator"`
	WriteMultiplierDenominator int64 `yaml:"writeMultiplierDenominator"`
	// Write1hMultiplierNumerator / Write1hMultiplierDenominator express the 1-hour
	// cache-write premium the same way. Same >= 1x rule. When unset, 1-hour
	// cache-write tokens fall back to the default write multiplier above.
	Write1hMultiplierNumerator   int64 `yaml:"write1hMultiplierNumerator"`
	Write1hMultiplierDenominator int64 `yaml:"write1hMultiplierDenominator"`
}

// WriteMultiplierEnabled reports whether the default (5-minute) cache-write
// premium is configured (both fraction fields set to a usable value). Billing
// consults this before splitting out cache-write tokens; otherwise they bill at
// full input price.
func (c *CacheTokenBillingConfig) WriteMultiplierEnabled() bool {
	return c.Enabled && c.WriteMultiplierNumerator > 0 && c.WriteMultiplierDenominator > 0
}

// Write1hMultiplierEnabled reports whether a distinct 1-hour cache-write premium
// is configured. When false, 1-hour cache-write tokens fall back to the default
// write multiplier (see WriteMultiplierEnabled).
func (c *CacheTokenBillingConfig) Write1hMultiplierEnabled() bool {
	return c.Enabled && c.Write1hMultiplierNumerator > 0 && c.Write1hMultiplierDenominator > 0
}

// validateCacheTokenBilling rejects a divisor < 1 when caching is enabled: a 0
// divisor would divide-by-zero panic at billing time (fee = price*tokens/divisor)
// and a negative one would produce a garbage/negative discount. Each write
// multiplier fraction (default and 1-hour) is validated the same way: if either
// field of a fraction is set both must be >= 1 (a 0 denominator would
// divide-by-zero, a partial fraction is a config typo) and the fraction must be
// >= 1x. prefix labels the source (service-level "cacheTokenBilling" or a
// per-model entry).
func validateCacheTokenBilling(prefix string, c *CacheTokenBillingConfig) error {
	if c.Enabled && c.Divisor < 1 {
		return fmt.Errorf("invalid config: %s.divisor must be >= 1 when enabled, got %d", prefix, c.Divisor)
	}
	if err := validateWriteMultiplier(prefix, "writeMultiplier", c.WriteMultiplierNumerator, c.WriteMultiplierDenominator); err != nil {
		return err
	}
	if err := validateWriteMultiplier(prefix, "write1hMultiplier", c.Write1hMultiplierNumerator, c.Write1hMultiplierDenominator); err != nil {
		return err
	}

	defaultSet := c.WriteMultiplierNumerator != 0 || c.WriteMultiplierDenominator != 0
	write1hSet := c.Write1hMultiplierNumerator != 0 || c.Write1hMultiplierDenominator != 0

	// The 1-hour tier layers on top of the default (5-minute) tier. Configuring it
	// alone would silently bill the far more common 5-minute cache writes at full
	// input price (1x) while the upstream still charges a 5-minute premium — a
	// silent under-charge and almost never what the operator intended. Require the
	// default tier to be set explicitly (set it to 1/1 to deliberately bill
	// 5-minute cache writes at cost).
	if write1hSet && !defaultSet {
		return fmt.Errorf("invalid config: %s.write1hMultiplier is set but %s.writeMultiplier (the default/5-minute tier) is not; configure the default tier too (use 1/1 to bill 5-minute cache writes at full input price)", prefix, prefix)
	}
	// A 1-hour cache write is never cheaper than a 5-minute one upstream, so a
	// 1-hour premium below the default premium is almost certainly a transposed
	// config that would silently under-charge the 1-hour tier — the same class of
	// error the per-fraction num<den check guards against, at the cross-tier level.
	// Compare by cross-multiplication (both denominators are >= 1 once set).
	if defaultSet && write1hSet &&
		c.Write1hMultiplierNumerator*c.WriteMultiplierDenominator < c.WriteMultiplierNumerator*c.Write1hMultiplierDenominator {
		return fmt.Errorf("invalid config: %s.write1hMultiplier (%d/%d) must be >= writeMultiplier (%d/%d); a 1-hour cache write is never cheaper than a 5-minute one",
			prefix, c.Write1hMultiplierNumerator, c.Write1hMultiplierDenominator, c.WriteMultiplierNumerator, c.WriteMultiplierDenominator)
	}
	return nil
}

// validateModalityPricing refuses a modality price shape the router would not
// accept (modalprice.Parse), and one combined with tiered pricing or a cache
// discount (divisor > 1): the shared fee rule (modalprice.Factors) is defined
// only for a flat base price, so the router bills such an endpoint flat while
// the broker would settle the blended fee. tiered and cache are what applies
// to the same service or model.
func validateModalityPricing(prefix string, m *modalprice.Published, tiered bool, cache CacheTokenBillingConfig) error {
	p, err := m.Parse()
	if err != nil {
		return fmt.Errorf("invalid config: %s: %w", prefix, err)
	}
	if p.Empty() {
		return nil
	}
	if tiered {
		return fmt.Errorf("invalid config: %s cannot be combined with tiered pricing on the same service or model", prefix)
	}
	if cache.Enabled && cache.Divisor > 1 {
		return fmt.Errorf("invalid config: %s cannot be combined with cacheTokenBilling (divisor %d) on the same service or model", prefix, cache.Divisor)
	}
	return nil
}

// validateWriteMultiplier enforces the >= 1x premium rule shared by both
// cache-write tiers. field is the yaml key stem ("writeMultiplier" or
// "write1hMultiplier") used in error messages. A fully-zero fraction is "unset"
// and passes; a partially-set or below-1x fraction is rejected.
func validateWriteMultiplier(prefix, field string, num, den int64) error {
	if num == 0 && den == 0 {
		return nil
	}
	if num < 1 || den < 1 {
		return fmt.Errorf("invalid config: %s.%sNumerator/%sDenominator must both be >= 1 when set, got %d/%d",
			prefix, field, field, num, den)
	}
	// The write multiplier is a PREMIUM (cache-write costs at least full input
	// price), so the fraction must be >= 1x. Rejecting numerator < denominator
	// catches the likely operator error of transposing the fields (e.g. writing
	// 1/2 when 2/1 was intended), which would silently DISCOUNT cache-write
	// tokens instead of surcharging them.
	if num < den {
		return fmt.Errorf("invalid config: %s.%sNumerator/%sDenominator is a premium and must be >= 1x (numerator >= denominator), got %d/%d",
			prefix, field, field, num, den)
	}
	return nil
}

// TieredPricingConfig defines input-length-based tiered pricing.
// Some models (e.g., Qwen) charge different rates based on input token count.
// The service is registered on-chain at the base (lowest tier) price.
// When actual input tokens fall into a higher tier, the base price is multiplied
// by the tier's multiplier BEFORE any other billing logic (e.g., cache token billing),
// so all downstream fee calculations use the correct tiered price.
type TieredPricingConfig struct {
	Enabled bool          `yaml:"enabled"` // Enable tiered pricing (default: false)
	Tiers   []PricingTier `yaml:"tiers"`   // Ordered list of pricing tiers (by maxInputTokens ascending)
}

// PricingTier defines a single pricing tier.
// Tiers must be ordered by MaxInputTokens ascending.
// The first tier whose MaxInputTokens >= promptTokens is selected.
// Use MaxInputTokens: 0 to represent an unbounded upper tier.
//
// The input/output multipliers are fractions: numerator (InputMultiplier) over
// denominator (InputMultiplierDenominator), so non-integer multiples like 1.5x
// (3/2) or 2.5x (5/2) are expressible. A zero/unset denominator defaults to 1,
// so a tier configured with only inputMultiplier keeps its integer-multiple
// meaning (backward compatible). Billing applies the fraction as
// price*num/den in integer big.Int to avoid precision loss (see
// applyTierMultiplier), mirroring cacheTokenBilling's writeMultiplier fraction.
type PricingTier struct {
	MaxInputTokens              int   `yaml:"maxInputTokens"`              // Upper bound of input tokens for this tier (0 = unlimited)
	InputMultiplier             int64 `yaml:"inputMultiplier"`             // Input price multiplier numerator for this tier
	OutputMultiplier            int64 `yaml:"outputMultiplier"`            // Output price multiplier numerator for this tier
	InputMultiplierDenominator  int64 `yaml:"inputMultiplierDenominator"`  // Input multiplier denominator (0/unset = 1, i.e. integer multiple)
	OutputMultiplierDenominator int64 `yaml:"outputMultiplierDenominator"` // Output multiplier denominator (0/unset = 1)
}

// EffectiveInputMultiplier returns the tier's input-price multiplier as a
// num/den fraction, with the denominator defaulting to 1 when unset (or
// non-positive) so a legacy integer-only tier keeps its meaning. den is always
// >= 1, so callers can divide without a zero check.
func (t PricingTier) EffectiveInputMultiplier() (num, den int64) {
	den = t.InputMultiplierDenominator
	if den <= 0 {
		den = 1
	}
	return t.InputMultiplier, den
}

// EffectiveOutputMultiplier is the output-side counterpart of
// EffectiveInputMultiplier. den is always >= 1.
func (t PricingTier) EffectiveOutputMultiplier() (num, den int64) {
	den = t.OutputMultiplierDenominator
	if den <= 0 {
		den = 1
	}
	return t.OutputMultiplier, den
}

// WhitelistConfig defines configuration for whitelisted users that bypass billing
// and contract verification. Whitelist users are intended for internal services
// (e.g., health checks, monitoring) that require free access without account setup.
//
// Security: Whitelist users still require valid session token authentication.
// The bypass only applies to billing, balance checks, and database logging.
//
// Expected usage: Small whitelist (< 10 addresses) for internal services only.
type WhitelistConfig struct {
	Enabled       bool     `yaml:"enabled"`       // Enable whitelist feature
	UserAddresses []string `yaml:"userAddresses"` // List of whitelisted user addresses (case-insensitive)
}

// UserUsageStatsConfig gates the per-wallet daily usage feature: the
// user_daily_stat table written inside settlement and the read-only
// GET /v1/admin/usage/daily endpoint the Router pulls from. Defaults to
// disabled so the settlement hot-path is unchanged and the route is not
// registered (404) until an operator opts in. See
// docs/wallet-direct-usage-design.md (router repo) for the full contract.
type UserUsageStatsConfig struct {
	// Enabled turns on both the settlement-time per-wallet upsert and the
	// read endpoint. When false the broker behaves exactly as before.
	Enabled bool `yaml:"enabled"`
	// RetentionDays bounds the unbounded-growth of user_daily_stat: rows with
	// date older than now-RetentionDays are pruned by a background worker.
	// The Router keeps its own permanent copy, so the broker only needs to
	// retain enough history to cover the Router's pull window. 0 disables
	// pruning (keep forever). Defaults to 90 when Enabled and left unset.
	RetentionDays int `yaml:"retentionDays"`
	// PruneInterval is how often the pruner runs. Defaults to 24h.
	PruneInterval time.Duration `yaml:"pruneInterval"`
}

// ReconciliationConfig bounds the growth of the hourly_usage_stat rollup that backs
// broker↔provider reconciliation. Unlike user_daily_stat, the rollup is always written
// (the settlement path and whitelist path populate it unconditionally), so the pruner
// always runs; there is no enable flag. See docs/design/provider-reconciliation.md.
type ReconciliationConfig struct {
	// RetentionDays is how long to keep hourly rows. Reconciliation only needs to reach
	// back to the most recent vendor statement period, so a modest window suffices.
	// Unset (0) defaults to 90; set a negative value to disable pruning (keep forever).
	RetentionDays int `yaml:"retentionDays"`
	// PruneInterval is how often the pruner runs. Defaults to 24h.
	PruneInterval time.Duration `yaml:"pruneInterval"`
}

// LoRAConfig configures LoRA adapter serving for fine-tuned models.
// When enabled, the inference broker can serve fine-tuned LoRA adapters
// via ServerlessLLM, with per-user access control and automatic adapter
// lifecycle management driven by on-chain events.
type LoRAConfig struct {
	Enable         bool   `yaml:"enable"`
	BaseModel      string `yaml:"baseModel"`      // Base model name (e.g., "Qwen2.5-7B")
	LoraModulesDir string `yaml:"loraModulesDir"` // Local directory for LoRA adapter files
	SllmUrl        string `yaml:"sllmUrl"`        // ServerlessLLM HTTP endpoint (default: http://sllm:8343)
	// OffloadAfter is the idle time before offloading an adapter from ServerlessLLM.
	OffloadAfter time.Duration `yaml:"offloadAfter"`
	// OffloadAfterMinutes is the legacy integer-minutes form.
	// Deprecated: use OffloadAfter. Removed after config.DeprecationRemovalDate.
	OffloadAfterMinutes int `yaml:"offloadAfterMinutes,omitempty"`

	EnableColdStorage      bool   `yaml:"enableColdStorage"`         // Enable offload to 0G Storage
	FineTuningContractAddr string `yaml:"fineTuningContractAddress"` //nolint:revive
	ChainRpcUrl            string `yaml:"chainRpcUrl"`
	// PollBlockInterval is how often the watcher polls for new on-chain events.
	PollBlockInterval time.Duration `yaml:"pollBlockInterval"`
	// PollBlockIntervalSeconds is the legacy integer-seconds form.
	// Deprecated: use PollBlockInterval. Removed after config.DeprecationRemovalDate.
	PollBlockIntervalSeconds int `yaml:"pollBlockIntervalSeconds,omitempty"`

	StorageIndexerUrl      string `yaml:"storageIndexerUrl"`      // 0G Storage indexer URL for downloading adapters
	StorageTurbo           bool   `yaml:"storageTurbo"`           // Use turbo indexer for 0G Storage
	AutoDeploy             bool   `yaml:"autoDeploy"`             // If true, auto-deploy adapters to vLLM on acknowledge; if false, download only (user must call deploy API)
	FineTuningProviderAddr string `yaml:"fineTuningProviderAddr"` // Override FT provider address for event filtering (default: inference provider address)
	EciesPrivateKey        string `yaml:"-"`                      // Override ECIES private key for adapter decryption (2-CVM setup). Set via env var LORA_ECIES_PRIVATE_KEY.
}

// SpmlAttestation configures the Phase-2 attestation loop. See the Spml
// struct's Attestation field for semantics.
type SpmlAttestation struct {
	Enabled bool `yaml:"enabled"`
	// AppID / Registry / RpcURL locate the app on the TappRegistry.
	AppID    string `yaml:"appId"`
	Registry string `yaml:"registry"`
	RpcURL   string `yaml:"rpcUrl"`
	// RequireTcb is the allowed tcb_status set (e.g. ["UpToDate"]). Widen it
	// deliberately, listing each accepted advisory state.
	RequireTcb []string `yaml:"requireTcb"`
	// AllowAdvisories lists the Intel advisory IDs (e.g. INTEL-SA-01439) an
	// attested record may carry and still pass the clean gate. Empty means
	// none: any advisory blocks. Pair with a widened RequireTcb — OutOfDate
	// always comes with advisories.
	AllowAdvisories []string `yaml:"allowAdvisories"`
	// MaxAgeSeconds: how long the last successful verification stays valid
	// (default 3600). Interval: re-check period (default 10m).
	MaxAgeSeconds int           `yaml:"maxAgeSeconds"`
	Interval      time.Duration `yaml:"interval"`
	// OnFail: "block-settlement" (default — gate settlement + invoicing;
	// inference keeps flowing, verdicts already carry the async settlement
	// gate) or "warn-only" (log, gate nothing).
	OnFail string `yaml:"onFail"`
	// Source is kept only so an existing `source: "tappscan"` still parses,
	// and so a config still naming the removed "tapp-cli" source is rejected
	// loudly rather than silently getting a different check than it asked for.
	Source string `yaml:"source"`
	// Tappscan locates the scan service. PubkeyPin is
	// sha256 of its TLS SPKI — the same key the shared AS serves, since
	// both run on the same tapp; tls_key_source=local, so it changes when
	// that host restarts. MaxAgeSeconds bounds how old the record's own
	// checked_at may be (default 6h; tappscan re-checks roughly hourly).
	Tappscan struct {
		URL           string `yaml:"url"`
		PubkeyPin     string `yaml:"pubkeyPin"`
		MaxAgeSeconds int    `yaml:"maxAgeSeconds"`
	} `yaml:"tappscan"`
	// Expected is what the record must say about the spml's boot chain:
	// Image is the reference-values path tappscan reports as matched (e.g.
	// gcp/uki/v0.7.0/dev.json); Uki optionally pins the measurement itself.
	Expected struct {
		Image string `yaml:"image"`
		Uki   string `yaml:"uki"`
	} `yaml:"expected"`
}

// MaxAge of the tappscan record's own checked_at (default 6h).
func (a SpmlAttestation) TappscanMaxAge() time.Duration {
	if a.Tappscan.MaxAgeSeconds <= 0 {
		return 6 * time.Hour
	}
	return time.Duration(a.Tappscan.MaxAgeSeconds) * time.Second
}

func (a SpmlAttestation) MaxAge() time.Duration {
	if a.MaxAgeSeconds <= 0 {
		return time.Hour
	}
	return time.Duration(a.MaxAgeSeconds) * time.Second
}

func (a SpmlAttestation) IntervalOrDefault() time.Duration {
	if a.Interval <= 0 {
		return 10 * time.Minute
	}
	// A bare integer in YAML (interval: 600) decodes as nanoseconds, and the
	// loop then polls tappscan without pause. Nobody means a sub-millisecond
	// interval, so read it as seconds.
	if a.Interval < time.Millisecond {
		return a.Interval * time.Second
	}
	return a.Interval
}

type Config struct {
	AllowOrigins    []string `yaml:"allowOrigins"`
	ContractAddress string   `yaml:"contractAddress"`
	Database        struct {
		// DSN is the MySQL connection string used by the broker process.
		DSN string `yaml:"dsn"`
		// Provider was the misleading legacy name for DSN ("Provider" is the
		// project's GPU-side actor, not a database vendor).
		// Deprecated: use DSN. Removed after config.DeprecationRemovalDate.
		Provider string `yaml:"provider,omitempty"`
	} `yaml:"database"`
	Event struct {
		// ListenAddr is the metrics HTTP server bind address used by the
		// event process (e.g. ":8088").
		ListenAddr string `yaml:"listenAddr"`
		// ProviderAddr was the misleading legacy name (it is not a Provider
		// address — it is a local listen address).
		// Deprecated: use ListenAddr. Removed after config.DeprecationRemovalDate.
		ProviderAddr string `yaml:"providerAddr,omitempty"`
	} `yaml:"event"`
	GasPrice    string `yaml:"gasPrice"`
	MaxGasPrice string `yaml:"maxGasPrice"`
	Interval    struct {
		// All four fields used to be integer seconds; they are now
		// time.Duration (parsed from yaml strings like "60s" / "10m").
		// loadConfig restores the legacy integer-seconds semantics when
		// it detects the raw yaml value is a number — see
		// migrateDeprecated.
		AutoSettleBufferTime     time.Duration `yaml:"autoSettleBufferTime"`
		ForceSettlementProcessor time.Duration `yaml:"forceSettlementProcessor"`
		SettlementProcessor      time.Duration `yaml:"settlementProcessor"`
		ReconciliationProcessor  time.Duration `yaml:"reconciliationProcessor"`
	} `yaml:"interval"`
	Settlement struct {
		// MinSettlementFee is the minimum accumulated fee (in neuron) per user
		// before including them in a settlement batch. Users below this threshold
		// are deferred to accumulate more fees. Default "4000000000000000"
		// (0.004 A0GI) covers gas cost (~0.0006 A0GI) with ~7× margin.
		// Set to "0" to disable per-user filtering.
		MinSettlementFee string `yaml:"minSettlementFee"`
	} `yaml:"settlement"`
	// Spml configures the Immaculate/LDD verifiable-inference integration,
	// which runs when providerType is "spml". The broker records the
	// verifier's ZG-Verdict per request and gates settlement on the verdicts,
	// request by request — never the whole batch: a VOID or (strict mode)
	// INVALID_SIG request is deleted unsettled, a PENDING one waits for its
	// audit, and a REJECT is withheld only with rejectGatesSettlement on.
	// Outside strict mode a missing verdict is treated as settleable
	// (fail-open).
	// There is no `enabled` flag here. Whether this integration runs is
	// service.providerType == "spml" and nothing else: one switch, and the
	// combination that cannot work (an external upstream whose logits we
	// would have to FP32-recompute) becomes unrepresentable rather than
	// merely rejected. A config still carrying the old key loads: the key
	// is ignored and reported like any other unknown one (decodeConfig,
	// IgnoredConfigKeys).
	Spml struct {
		// VerifierURL is the Spml verifier's base URL (e.g.
		// "http://verifier:8200"). When set, settlement first asks the
		// verifier (POST /v1/settlement/check) for the batch's final
		// verdicts — the response headers only carry PENDING/UNVERIFIED in
		// the verifier's non-blocking mode, so this query is what resolves
		// asynchronous audits. Empty = decide on header-recorded verdicts
		// only (legacy synchronous verifier).
		VerifierURL string `yaml:"verifierUrl"`
		// SettlementCheckWaitMs is how long the verifier may hold the
		// settlement check waiting for still-running audits to finish
		// before answering (bounded verifier-side). 0 = answer immediately;
		// pending requests are then retried on a later settlement cycle.
		SettlementCheckWaitMs int `yaml:"settlementCheckWaitMs"`
		// VerifierAddress is the verifier's secp256k1 signing address (20-byte
		// hex Ethereum address). When set, a ZG-Verdict is only acted on if its
		// ZG-Verdict-Sig recovers to this address over the verdict + this
		// request's hash — the verdict is a settlement input, so it must be
		// authenticated, not just read off a plaintext header. Empty = legacy
		// trust-the-header mode.
		VerifierAddress string `yaml:"verifierAddress"`
		// StrictVerdict (requires VerifierAddress): treat a missing or
		// badly-signed verdict as INVALID_SIG and exclude the request from
		// settlement, so stripping the header can't launder a REJECT. Off by
		// default (fail-open Tier-1: unauthenticated verdicts are ignored but
		// the request still settles).
		StrictVerdict bool `yaml:"strictVerdict"`
		// RejectGatesSettlement decides whether a REJECT verdict actually
		// withholds money, or is only recorded and surfaced.
		//
		// Off by default, deliberately. A REJECT is a threshold judgement, and
		// the LDD thresholds are not calibrated: 0.15/0.04 are grid points
		// from the paper's calibration SEARCH SPACE, not results of running
		// the ceremony, and the two expert thresholds have no published
		// provenance at all. ldd.py says as much in its own comment ("never
		// gate penalties on uncalibrated thresholds"), and an honest node has
		// already been observed false-REJECTing at tail_frac=0.0417 (1 token
		// in 24) against a 0.04 budget. Until the ceremony is run against
		// benign traffic, a false positive must not void a request the user
		// did receive. It still costs the node: while this is off a REJECT'd
		// request settles — the user is charged for it — but its fee is not
		// paid out to the node and stays in the pool (db.PayableFee; the
		// spml refuses to vouch for a REJECT hash). On, the request is
		// deleted unsettled instead: the user is not charged either.
		//
		// This does NOT cover INVALID_SIG or VOID: a signature failure and a
		// request that did not happen are not threshold judgements, so they
		// withhold settlement regardless.
		RejectGatesSettlement bool `yaml:"rejectGatesSettlement"`
		// PendingMaxAgeSeconds bounds how long strictVerdict keeps a request
		// parked that the verifier has no audit record of (its settlement
		// check answers UNKNOWN: a restart, or its bounded verdict store
		// evicted the entry). Strict mode will not settle such a request
		// unaudited, and the record never comes back, so without a bound the
		// fee counts against the user's balance forever. Once the request row
		// is older than this (by its created_at) it is voided: deleted
		// unsettled, the user not charged, nobody paid. A request whose audit
		// is still running (the check answers PENDING) is never aged out.
		// Default 86400 (24h); 0 disables the age-out. For this purpose it has
		// no effect without strictVerdict, where an UNKNOWN settles as
		// UNVERIFIED_LOST.
		//
		// With payout on it also bounds, in either mode, how long a payable
		// request with no node attribution is parked waiting for a settlement
		// check to name its node; past it the request settles unattributed
		// (user charged, fee stays in the pool).
		PendingMaxAgeSeconds int `yaml:"pendingMaxAgeSeconds"`
		// VerifierKeyPin authenticates the TLS connection to the verifier
		// (docs/spml-design.md §5 (TLS layer)): 0x-hex sha256 of the
		// verifier endpoint's SubjectPublicKeyInfo, whose authoritative
		// source is `tapp-cli verify-app`. When set, every TLS connection
		// the shared provider client makes checks the presented leaf
		// certificate against this pin INSTEAD of CA+hostname validation —
		// the key is attested via the tapp KMS derivation, not a CA. Empty =
		// default CA validation; plain http URLs are unaffected either way.
		VerifierKeyPin string `yaml:"verifierKeyPin"`
		// Payout drives the SPML voucher flow (docs/spml-design §4 C): after
		// each successful settlement the broker accumulates every settled
		// request's fee onto its serving node's cumulative and invoices the
		// verifier (POST /v1/payout/invoice), which validates against its own
		// ledger and signs PayoutVouchers the GPUs redeem on-chain.
		Payout struct {
			Enabled bool `yaml:"enabled"`
			// VerifierCutBps is the spml's cut in basis points of each
			// settled amount (also enforced on-chain via the cut cap).
			VerifierCutBps int64 `yaml:"verifierCutBps"`
		} `yaml:"payout"`
		// Attestation (docs/spml-design.md §7 (attestation gate)): periodically
		// re-attest the verifier from tappscan's record for the app,
		// cross-checking its signer against the TappRegistry and its TLS key
		// against the verifier's live port (the `tapp-cli verify-app` exec
		// this used to be is gone, and the broker image needs no tapp-cli).
		// While the latest verified snapshot is fresh, its attested TLS key
		// replaces VerifierKeyPin as the TLS pin; when it is not, settlement
		// and invoicing are gated per OnFail.
		Attestation SpmlAttestation `yaml:"attestation"`
	} `yaml:"spml"`
	RevenueTransfer struct {
		TargetAddress string        `yaml:"targetAddress"`
		ReserveAmount string        `yaml:"reserveAmount"`
		Interval      time.Duration `yaml:"interval"`
	} `yaml:"revenueTransfer"`
	Service Service    `yaml:"service"`
	LoRA    LoRAConfig `yaml:"lora"`
	// Network is the canonical single-network config (introduced by #507).
	Network config.NetworkConfig `mapstructure:"network" yaml:"network"`
	// Networks is the legacy multi-network map kept for backwards
	// compatibility. Deprecated: use Network instead. Removed after
	// config.DeprecationRemovalDate.
	Networks config.Networks `mapstructure:"networks" yaml:"networks,omitempty"` //nolint:staticcheck // intentional reference to deprecated Networks for the #507 fallback window
	Monitor  struct {
		Enable       bool   `yaml:"enable"`
		EventAddress string `yaml:"eventAddress"`
		// MetricsReader is the one address whose signed token may read /metrics
		// and /metrics/<exporter> (see monitor.VerifyMetricsToken). Empty means
		// nobody can: metrics are never served unauthenticated.
		MetricsReader string `yaml:"metricsReader"`
		// Exporters maps a name to an in-CVM exporter URL, served at
		// /metrics/<name> (e.g. engine: http://sglang:8000/metrics). Only these
		// URLs are ever fetched; a request cannot choose one.
		Exporters map[string]string `yaml:"exporters"`
		// GPUMetrics adds the GPUs' utilisation/power/memory to /metrics under
		// the DCGM metric names. Turn it on in ONE broker per CVM (the GPUs are
		// shared), or every series is counted once per broker.
		GPUMetrics bool `yaml:"gpuMetrics"`
	} `yaml:"monitor"`
	ZK struct {
		// URL is the ZK service endpoint.
		URL string `yaml:"url"`
		// Provider was the misleading legacy name for URL.
		// Deprecated: use URL. Removed after config.DeprecationRemovalDate.
		Provider      string `yaml:"provider,omitempty"`
		RequestLength int    `yaml:"requestLength"`
	} `yaml:"zk"`
	ChatCacheExpiration time.Duration           `yaml:"chatCacheExpiration"`
	NvGPU               bool                    `yaml:"nvGPU"`
	Logger              *config.LoggerConfig    `yaml:"logger"`
	LogPaths            LogPathsConfig          `yaml:"logPaths"`
	Controller          ControllerConfig        `yaml:"controller"`
	CacheTokenBilling   CacheTokenBillingConfig `yaml:"cacheTokenBilling"`
	TieredPricing       TieredPricingConfig     `yaml:"tieredPricing"`
	PriceFeed           PriceFeedConfig         `yaml:"priceFeed"`
	Whitelist           WhitelistConfig         `yaml:"whitelist"`
	Async               AsyncConfig             `yaml:"async"`
	VideoPoll           VideoPollConfig         `yaml:"videoPoll"`
	ProviderHttp        ProviderHttpConfig      `yaml:"providerHttp"`
	ConcurrencyLimit    ConcurrencyLimitConfig  `yaml:"concurrencyLimit"`
	OverloadGuard       OverloadGuardConfig     `yaml:"overloadGuard"`
	UserUsageStats      UserUsageStatsConfig    `yaml:"userUsageStats"`
	Reconciliation      ReconciliationConfig    `yaml:"reconciliation"`
	// ModalityPricing prices image / video / audio input tokens, audio output
	// tokens and the output of a text-only request as multiples of the chat
	// prompt / completion price (see internal/modalprice, the contract shared
	// with the 0g-router). nil bills every token flat. A modelPricing entry's
	// own modalityPricing overrides it.
	ModalityPricing *modalprice.Published `yaml:"modalityPricing,omitempty"`
	// AllowTokenBilledSpeechToText opens the billing path for token-billed
	// speech-to-text models (gpt-4o-transcribe, gpt-4o-mini-transcribe).
	// Defaults to false.
	//
	// Enforced at startup: loadConfig refuses to boot the broker if
	// service.type=="speech-to-text" is registered against a known token-
	// billed model and this flag is false. Operators must consciously
	// acknowledge the analytics trade-off (see #530) before deploying such
	// a service — the failure mode is fail-stop at boot, not a per-request
	// log line that gets lost in production.
	//
	// Also gates billSpeechToTextByTokens at runtime as defense-in-depth:
	// if an unknown model proxies an unexpected token-shape response, the
	// broker bills against real upstream usage anyway (refusing would mean
	// free GPU since the response has already shipped) but logs a loud
	// warning naming #530 so the operator can investigate.
	//
	// TODO(#530): a broker-wide flag is awkward — the unit conflation is
	// per-service. Once the schema discriminator lands, derive this from
	// the registered service's billing_unit instead of asking operators to
	// flip a global flag.
	AllowTokenBilledSpeechToText bool `yaml:"allowTokenBilledSpeechToText"`
}

// ConcurrencyLimitConfig defines concurrency limiting for backend protection.
// Global limit caps total in-flight requests to the backend (should match GPU capacity).
// Per-user limit prevents a single user from monopolizing all slots.
type ConcurrencyLimitConfig struct {
	MaxGlobalConcurrent  int `yaml:"maxGlobalConcurrent"`  // Max total concurrent requests to backend (default: 20)
	MaxPerUserConcurrent int `yaml:"maxPerUserConcurrent"` // Max concurrent requests per user (default: 5, whitelisted users are exempt)
	PerUserRPM           int `yaml:"perUserRPM"`           // Max requests per minute per user (default: 30, 0 = disabled)
	PerUserBurst         int `yaml:"perUserBurst"`         // Max burst size for per-user rate limit (default: 5)
	PerUserTPM           int `yaml:"perUserTPM"`           // Max tokens per minute per user (default: 0 = disabled, chatbot/speech-to-text)
	PerUserTPMBurst      int `yaml:"perUserTPMBurst"`      // Max burst size for per-user TPM limit (default: 0)
	PerUserIPM           int `yaml:"perUserIPM"`           // Max images per minute per user (default: 0 = disabled, text-to-image/image-editing)
	PerUserIPMBurst      int `yaml:"perUserIPMBurst"`      // Max burst size for per-user IPM limit (default: 0)

	// MaxFileParseConcurrent caps the file-parse calls of a tool service in flight
	// at once (default: 8; 0 or unset means 8, the cap cannot be turned off). A
	// call over it gets 429 tool_busy at once, like a full tool server. A tool
	// request with a body over 1 MiB (or of unknown length) is taken for a file
	// before its body is read: it takes one of these slots instead of a
	// MaxGlobalConcurrent one, so large files never crowd out searches and fetches,
	// and is refused unread when they are full. A smaller file call holds both, so
	// keep this below MaxGlobalConcurrent.
	MaxFileParseConcurrent int `yaml:"maxFileParseConcurrent"`

	// PerUserOverrides grants specific addresses different per-user limits than
	// the shared defaults above, without changing the limit for everyone else.
	// Intended for heavy partners who legitimately need more headroom. Overrides
	// only take effect for dimensions that are globally enabled (e.g. an RPM
	// override is ignored when PerUserRPM == 0). Overrides never raise the global
	// concurrency cap (MaxGlobalConcurrent), so a single user still cannot exceed
	// total backend capacity.
	PerUserOverrides []PerUserLimitOverride `yaml:"perUserOverrides"`
}

// PerUserLimitOverride sets the per-user limits for a single address. A zero
// field inherits the corresponding global default, so an operator can override
// only the dimension they care about (e.g. just MaxConcurrent). A positive
// value below the default lowers the cap for that user; because 0 means
// inherit, a limit cannot be set to exactly 0 (to throttle hard, use a small
// positive value). Negative values are invalid and treated as inherit (with a
// startup warning). Addresses are matched case-insensitively; a malformed
// address is rejected at startup with a warning.
type PerUserLimitOverride struct {
	UserAddress   string `yaml:"userAddress"`   // Address this override applies to (case-insensitive)
	MaxConcurrent int    `yaml:"maxConcurrent"` // Per-user concurrency cap (0 = inherit MaxPerUserConcurrent)
	RPM           int    `yaml:"rpm"`           // Requests per minute (0 = inherit PerUserRPM)
	Burst         int    `yaml:"burst"`         // RPM burst size (0 = inherit PerUserBurst)
	TPM           int    `yaml:"tpm"`           // Tokens per minute (0 = inherit PerUserTPM)
	TPMBurst      int    `yaml:"tpmBurst"`      // TPM burst size (0 = inherit PerUserTPMBurst)
	IPM           int    `yaml:"ipm"`           // Images per minute (0 = inherit PerUserIPM)
	IPMBurst      int    `yaml:"ipmBurst"`      // IPM burst size (0 = inherit PerUserIPMBurst)
}

// AsyncConfig defines configuration for async job processing.
type AsyncConfig struct {
	Enabled           bool `yaml:"enabled"`           // Enable async endpoints (default: true)
	MaxConcurrentJobs int  `yaml:"maxConcurrentJobs"` // Max concurrent worker goroutines (default: 10)
	MaxQueueSize      int  `yaml:"maxQueueSize"`      // Max pending jobs waiting for a worker (default: 100)

	// ResultTTL: how long to keep completed results.
	ResultTTL time.Duration `yaml:"resultTTL"`
	// Deprecated: use ResultTTL. Removed after config.DeprecationRemovalDate.
	ResultTTLMinutes int `yaml:"resultTTLMinutes,omitempty"`

	// CleanupInterval: interval for expired job cleanup.
	CleanupInterval time.Duration `yaml:"cleanupInterval"`
	// Deprecated: use CleanupInterval. Removed after config.DeprecationRemovalDate.
	CleanupIntervalSeconds int `yaml:"cleanupIntervalSeconds,omitempty"`

	// JobTimeout: per-job HTTP request timeout.
	JobTimeout time.Duration `yaml:"jobTimeout"`
	// Deprecated: use JobTimeout. Removed after config.DeprecationRemovalDate.
	JobTimeoutMinutes int `yaml:"jobTimeoutMinutes,omitempty"`
}

// ZeroOutputRequestPruneThreshold is how old a Request row with both counts still 0 (never
// finalized: in flight, vendor error, released reserve) must be before ctrl.SettleFeesWithTEE's
// periodic prune pass deletes it (db.PruneRequest). Exported here,
// rather than left as a local literal in settlement_tee.go, for discoverability.
//
// VideoPollConfig.MaxPollDuration does NOT need to stay under this value: a still in-flight
// (pending/polling) VideoPollJob's Request row is excluded from this prune sweep
// unconditionally, regardless of age — see db.PruneRequest's doc comment. An earlier boot-time
// invariant tied MaxPollDuration to this constant before that exclusion existed; it was
// removed once the exclusion made it redundant.
const ZeroOutputRequestPruneThreshold = 1 * time.Hour

// VideoJobOwnerRetention is how old a model.VideoJobOwner row (the provider job id -> creator
// address mapping gating GET /videos/{id} and .../content, see issue #591) must be before
// ctrl.SettleFeesWithTEE's periodic prune pass deletes it (db.DeleteExpiredVideoJobOwners).
// Exported as a constant for now rather than a config field — a config knob is a planned
// follow-up once real usage data suggests operators need to tune it.
//
// 7 days is a deliberate multiple of the client-facing retrieval window mainstream
// video-generation vendors document today: the target vendor for this integration (Alibaba
// HappyHorse/DashScope-style) expires both the task id and the result URL at 24 hours, and
// every other mainstream vendor surveyed (OpenAI Sora, Google Veo, Kling, MiniMax/Hailuo,
// Runway) clusters in the same 24-48 hour range for how long a client can still query/download
// a result — none of that is a config knob here, it's the provider's own contract, so setting
// this shorter than that window would mean the broker's own bookkeeping locks out a legitimate
// creator before the provider itself would have. The row is small (two varchar columns + an
// index), so the cost of keeping generous margin is negligible.
const VideoJobOwnerRetention = 7 * 24 * time.Hour

// VideoPollConfig defines the background scheduler that polls a video-generation job to
// completion when its create response is non-terminal (queued/in_progress), billing the
// actual delivered duration instead of the requested one. See
// docs/design/video-generation-async-billing.md.
type VideoPollConfig struct {
	Enabled bool `yaml:"enabled"` // Enable the poll-to-completion scheduler (default: true)

	// MaxConcurrentPolls: worker pool size for the poll scheduler (default: 10). Feeds a GORM
	// Limit(n) in db.ClaimDueVideoPollJobs; boot-validated positive below (n<=0 either stalls
	// the scheduler or removes the LIMIT clause entirely).
	MaxConcurrentPolls int `yaml:"maxConcurrentPolls"`

	// PollInterval: fixed delay between poll attempts for a given job. A fixed interval is
	// sufficient given providers already recommend one (e.g. DashScope's 5-15s);
	// exponential backoff is unneeded complexity for a bounded-attempts poll. Boot-validated
	// positive below.
	PollInterval time.Duration `yaml:"pollInterval"`

	// MaxPollDuration: ceiling from job creation to forced timed_out. Not bounded against
	// ZeroOutputRequestPruneThreshold — a still in-flight (pending/polling) job's Request row
	// is excluded from that prune sweep unconditionally regardless of age (db.PruneRequest), so
	// this can be set as high as a slow provider needs without risking the row being pruned out
	// from under it.
	MaxPollDuration time.Duration `yaml:"maxPollDuration"`

	// ScanInterval: how often the scheduler queries for due rows. Feeds time.NewTicker
	// directly (video_poll.go's runVideoPollScanner); boot-validated positive below — a
	// non-positive duration panics the ticker in an unrecovered background goroutine.
	ScanInterval time.Duration `yaml:"scanInterval"`

	// LeaseWindow: how far into the future a claimed row's NextPollAt is pushed while a poll
	// round-trip is in flight. A row whose lease expires without a status update (worker
	// crash) becomes claimable again — see db.ClaimDueVideoPollJobs. Must stay comfortably
	// above PollRequestTimeout plus the time to parse/bill/write the result — if the two are
	// close, an ordinary slow (not crashed) provider response can let a second worker reclaim
	// and re-poll the same job while the first is still finishing. The terminal-write
	// attempts-fenced guards (db.RescheduleVideoPollJob et al.) make this race safe against
	// double-billing regardless, but it still wastes a duplicate provider round-trip — see the
	// boot-time validation enforcing LeaseWindow > PollRequestTimeout below.
	LeaseWindow time.Duration `yaml:"leaseWindow"`

	// PollRequestTimeout: per-poll-attempt HTTP timeout (context deadline for the single GET
	// to the provider/translator). Was previously a value hardcoded in video_poll.go with only
	// a comment tying it to LeaseWindow; now config-driven and boot-validated against
	// LeaseWindow directly (see loadConfig), the same treatment MaxPollDuration already gets
	// against the settlement prune threshold — a doc-only coupling between two independently
	// configurable values is exactly the kind of footgun an operator can silently drift apart.
	PollRequestTimeout time.Duration `yaml:"pollRequestTimeout"`

	// RetentionTTL: how long to keep terminal (completed/failed/timed_out) rows before the
	// cleanup pass deletes them.
	RetentionTTL time.Duration `yaml:"retentionTTL"`

	// CleanupInterval: how often the retention sweep (DeleteExpiredVideoPollJobs) runs. Feeds
	// time.NewTicker directly (video_poll.go's runVideoPollCleanup); boot-validated positive
	// below — see ScanInterval's doc comment for why.
	CleanupInterval time.Duration `yaml:"cleanupInterval"`
}

// ProviderHttpConfig defines HTTP client timeouts for broker→provider communication.
// Providers can tune these values based on their GPU capacity and model complexity.
type ProviderHttpConfig struct {
	// TotalTimeout: overall HTTP request timeout.
	TotalTimeout time.Duration `yaml:"totalTimeout"`
	// Deprecated: use TotalTimeout. Removed after config.DeprecationRemovalDate.
	TotalTimeoutMinutes int `yaml:"totalTimeoutMinutes,omitempty"`

	// ResponseHeaderTimeout: max time to wait for provider to start responding.
	ResponseHeaderTimeout time.Duration `yaml:"responseHeaderTimeout"`
	// Deprecated: use ResponseHeaderTimeout. Removed after config.DeprecationRemovalDate.
	ResponseHeaderTimeoutMinutes int `yaml:"responseHeaderTimeoutMinutes,omitempty"`
}

// OverloadGuardConfig sheds new inference requests with 429 + Retry-After while
// the model engine behind the broker reports itself saturated (see
// internal/overload). Off by default. It is meant for a single self-hosted
// sglang engine started with --enable-metrics, whose Prometheus endpoint
// publishes sglang:num_queue_reqs and sglang:token_usage; a scrape missing
// either is treated as failed. One metricsUrl describes one engine, so it is
// refused at load for anything but a chatbot service whose models all forward
// to service.targetUrl.
//
// The count-based gates (concurrencyLimit, and any request-counting proxy in
// front of the engine such as phala-inference-guard) cannot see this state: a handful of long contexts can fill the KV
// cache while the request count stays low, and every new request then queues
// for minutes before failing on a timeout. This gate reads the engine's own
// gauges and turns that wait into an immediate, explicit rejection.
//
// It fails open: when a scrape fails, or the last sample is older than three
// poll intervals, nothing is shed.
type OverloadGuardConfig struct {
	Enabled bool `yaml:"enabled"`
	// MetricsURL is the engine's Prometheus text endpoint, e.g.
	// http://sglang:8000/metrics.
	MetricsURL string `yaml:"metricsUrl"`
	// MaxQueueRequests sheds once this many requests are waiting in the engine's
	// queue (sglang:num_queue_reqs >= value). 0 disables this condition.
	MaxQueueRequests int `yaml:"maxQueueRequests"`
	// MaxTokenUsage sheds once the KV cache is at least this fraction full
	// (sglang:token_usage >= value), within [0, 1]; 0 disables this condition.
	MaxTokenUsage float64 `yaml:"maxTokenUsage"`
	// PollInterval is how often the endpoint is scraped (at least 1s); it also
	// bounds each scrape and, times three, how old a sample may be before it is
	// ignored. Write it with a unit ("5s"): a bare integer decodes as nanoseconds.
	PollInterval time.Duration `yaml:"pollInterval"`
	// RetryAfter is sent as the Retry-After header on a shed request, 1s-60s:
	// the OpenAI and Anthropic SDKs ignore a Retry-After above 60s and fall back
	// to their own, much shorter, backoff.
	RetryAfter time.Duration `yaml:"retryAfter"`
}

type LogPathsConfig struct {
	BrokerLogDir string `yaml:"brokerLogDir"`
	EventLogDir  string `yaml:"eventLogDir"`
}

// ControllerConfig Controller service configuration
type ControllerConfig struct {
	Enable         bool                 `yaml:"enable"`         // Enable controller service
	Port           int                  `yaml:"port"`           // HTTP service port, default 3090
	AdminAddresses []string             `yaml:"adminAddresses"` // Authorized admin wallet addresses
	AllowedIPs     []string             `yaml:"allowedIPs"`     // IP whitelist, empty means allow all
	ImageRepo      string               `yaml:"imageRepo"`      // Repository broker/event images are pulled from, no tag and no digest, default ghcr.io/0gfoundation/0g-serving-broker
	Docker         DockerConfig         `yaml:"docker"`         // Docker connection config
	Logger         *config.LoggerConfig `yaml:"logger"`         // Logger config
	ConfigFile     string               `yaml:"-"`              // Resolved config file path (set at runtime, not from yaml)

	// RecordUpstreamSet turns on recording the permitted upstream set into RTMR3
	// (attest.EventUpstreamSet). Default OFF, and the default is the point.
	//
	// attest.ResolveRunningState HARD-FAILS on a zg- event it does not recognise — it
	// cannot say what a CVM is running when the log holds a record it cannot read — so
	// the first deployment to emit this record makes itself unverifiable to every reader
	// that predates attest's support for it. That ordering is a property of the ledger,
	// not a choice: readers must be updated first, and a reader in an SDK or a router is
	// updated by whoever deployed it, not by merging here.
	//
	// So this exists to make merging the writer safe while that rollout happens. Turning
	// it on is a per-deployment decision to be made once every consumer of that
	// deployment's quote can read the record, and there is no way for this process to
	// check that for itself.
	//
	// # Turning it on is service-affecting on a deployment that signs through the controller
	//
	// Reading the field name, this looks like a switch that only starts writing a record.
	// It is not. The set hash enters the signing key's derivation path, so going from off
	// to on moves the signer from the unbound path to a bound one: a DIFFERENT signer
	// address and a different encryption key. What follows, traced through the code:
	//
	//  1. ApplyCoreConfig records the set, binds the new keys, and restarts the broker.
	//  2. The broker reads its signer address from the controller at startup, finds it
	//     differs from the on-chain one (contract.identicalServiceExceptPrice compares
	//     TeeSignerAddress), and pushes the new one itself — one provider-paid transaction,
	//     no operator action.
	//  3. Service.teeSignerAcknowledged is keyed on that address, so it is now unset and
	//     the CONTRACT OWNER has to acknowledge before the provider is trusted again.
	//
	// Step 3 is the one nothing here can do. It is one on-chain acknowledgement to ENABLE
	// the switch, before any destination has changed — the same cost every later
	// destination change carries, paid once up front. A request sealed to the old
	// encryption key just before the restart cannot be opened after it.
	//
	// See ctrl.bindKeysToUpstreamSet for the mechanism and for what the binding buys.
	//
	// It costs nothing on a deployment without the attestation proxy (ATTEST_PROXY_SOCKET
	// unset): the broker derives its own keys there, nothing is bound, and the set is
	// recorded unbound with a warning. 11 of the 13 non-deprecated deployments are in that
	// state today.
	//
	// # And check the config can be expressed as a set before flipping it
	//
	// Every live config can today. A config whose targetUrl has no providerIdentity and
	// whose host is a dotted FQDN cannot — see ctrl.upstreamsFromConfig — and turning this
	// on with one of those records the set as unreadable for the whole boot, since RTMR3
	// only appends. The fix is one config line and the error message names it.
	RecordUpstreamSet bool `yaml:"recordUpstreamSet"`

	// Engines is the allowlist of images POST /v1/engines may run, and at the same time
	// the table that says how each one takes a model.
	//
	// One list serving both jobs is deliberate. An image nothing here describes cannot be
	// run at all — not because running it would be forbidden in principle, but because
	// without a rule the controller would not know which flag carries the model
	// repository, and a record built from a guess would describe something other than
	// what runs. Configuring an image is therefore the same act as permitting it, and
	// there is no way to permit one without saying how it works.
	//
	// # This list is an operator-side guard rail, NOT something a verifier can read
	//
	// An earlier version of this comment said the list "lives in the config file, which
	// is inside app_compose and therefore inside compose_hash", so which images a CVM may
	// ever run would be a launch-time claim a verifier could check. That is wrong, and the
	// same file says so 900 lines down: app_compose's docker_compose_file field is the
	// compose text AS SUBMITTED, so an interpolation is covered as a reference and its
	// value is not. This project's own compose passes the whole config as one such
	// interpolation, `BROKER_CONFIG=${BROKER_CONFIG:-}`, materialised into a named volume
	// on first boot — so a verifier reading app_compose sees the reference and learns
	// nothing about this list.
	//
	// Stated that way, from the compose text and applyTargetURLEnv's reasoning, rather
	// than as "the deploy platform accepts nothing but a compose file and environment
	// variables". That sentence is in our own compose's comments, which makes it an
	// operator claim about a vendor rather than something a reader here can check — and
	// nothing above needs it: the interpolation is what leaves the value unmeasured,
	// whatever else the platform would have accepted.
	//
	// Nor is it recorded at boot: attest.EventConfigUpdate is emitted only by
	// ApplyCoreConfig, so on a CVM whose config has never been changed through the API
	// there is no record of the config's content at all.
	//
	// What a verifier actually reads about engines is attest.EventEngineSet — the
	// containers that were CREATED, with their digests pinned. That record does not depend
	// on this list being visible, which is why the security story does not rest on it. This
	// list keeps the controller from running an image nobody configured and gives it the
	// flag table it needs; it is not an attestation input, and a comment that dressed it up
	// as one overstated what a reader can check.
	Engines []EngineImage `yaml:"engines"`

	// EngineNetwork is the docker network a created engine joins, which is how the broker
	// resolves it by container name. Empty means the daemon's default bridge, where the
	// broker cannot resolve it — so a deployment that creates engines has to set this to
	// its compose network.
	EngineNetwork string `yaml:"engineNetwork"`

	// EngineVolumes are the "source:target" mounts every created engine gets, typically
	// one named volume for the HuggingFace cache so a second engine does not re-download
	// weights. Named volumes only; docker.CreateEngine refuses a source that looks like a
	// host path, because a caller-reachable host mount would let an engine read the CVM's
	// filesystem.
	//
	// Config-level and not per-request for the same reason: a request naming a mount is a
	// request naming a path, and the check for that belongs where the manifest a verifier
	// reads can carry it.
	//
	// # A SHARED cache volume is a trade-off, and it is the operator's to make
	//
	// Every engine listed here gets the SAME volume, so one engine can write what another
	// later reads. The HuggingFace cache trusts a cached blob rather than re-verifying it,
	// so an engine that wrote into that cache could change the weights a LATER engine
	// loads while the record still names the legitimate repository and revision — the one
	// way an engine's record can be made to describe something other than what it runs.
	//
	// Reaching it needs an admin wallet and a configured image, which is a caller who can
	// already rewrite this file. It is not mitigated in code because the alternative costs
	// a full re-download per engine — 300 GB for the models this runs — and that is a real
	// operational decision rather than an oversight. A deployment that wants the stronger
	// property gives each engine its own volume, or omits the cache entirely.
	EngineVolumes []string `yaml:"engineVolumes"`

	// EngineGPUIgnore names containers whose GPU visibility is NOT occupancy, so the
	// placement check does not read them as holding the cards they can see.
	//
	// This exists because of one container every deployment here runs: dcgm-exporter, with
	// `runtime: nvidia` and NVIDIA_VISIBLE_DEVICES=all. It sees every card and allocates
	// memory on none — that is what a metrics exporter is. Without this list it reads as
	// holding the whole machine and no engine could ever be placed, which made the engine
	// API refuse every request on every deployment it exists for.
	//
	// Exact container names, not substrings, for the reason RemoveEngine resolves exactly:
	// a prefix that matched an engine would silently exempt a container that does occupy.
	//
	// It is a claim the OPERATOR makes, and nothing here can check it: docker says which
	// cards a container may see, never whether it allocated on them.
	//
	// Nor can a verifier check it. An earlier version of this said the list is "inside
	// app_compose, so a verifier reads which containers were declared non-occupying" — see
	// Engines above for why that is wrong. This affects only placement: an entry naming a
	// model server would let a second engine onto an occupied card, which the engine
	// itself then fails loudly about when it cannot allocate. It reaches nothing a record
	// describes.
	EngineGPUIgnore []string `yaml:"engineGPUIgnore"`

	// EngineEnv is the environment every created engine gets. Cache directories mostly —
	// they have to agree with EngineVolumes.
	//
	// Secrets do not belong here, and an earlier version of this gave the wrong reason
	// ("this file is part of app_compose" — it is not; see Engines above). The right one:
	// GET /v1/config/core serves this file's contents to any admin caller, and
	// PUT /v1/config/core round-trips it, so a secret here is readable by every admin
	// wallet and lands in a response body. HF_TOKEN is taken from the controller's OWN
	// environment instead.
	EngineEnv map[string]string `yaml:"engineEnv"`

	// Deprecated: the managed container names are compile-time constants in
	// controller/internal/ctrl and nothing reads this field.
	//
	// It is still declared because config parsing is strict and this whole
	// struct is shared with the broker and event binaries: dropping the key
	// outright would turn every deployment still carrying it into a boot
	// failure of all three, controller disabled or not.
	//
	// The shape a deployment can be carrying is the flat one, since that is what
	// the previous struct accepted. The map is wider than that and accepts
	// anything under the key, which no longer steers anything either way.
	Containers map[string]interface{} `yaml:"containers"`

	// Removed: nothing reads this field. The controller runs
	// imageRepo@<digest from the request>, and the broker takes the same pair
	// from its IMAGE_REPO / IMAGE_DIGEST environment variables, which the
	// controller writes into its container on every upgrade.
	//
	// Still declared for the reason Containers above is: config parsing is
	// strict and this struct is shared with the broker and event binaries, so
	// removing the field would turn every deployment still carrying the key into
	// a boot failure of all three. migrateDeprecated logs a [CONFIG-REMOVED]
	// line naming it.
	Image string `yaml:"image"`
}

// EngineImage is one permitted engine image and how it takes a model.
//
// It exists because "which flag carries the model" is not uniform: sglang wants
// --model-path, vLLM wants --model, and both spell the port and the bind address
// differently again. A template per engine would have to hold every tuning flag too, and
// those differ per model, not per image — so the request carries the arguments and this
// carries only the handful the controller must set itself.
//
// Every flag named here is one a REQUEST MAY NOT PASS. That is the point of naming them:
// the controller sets them, so a caller that could also set them could disagree with the
// record. --host in particular decides whether the engine is reachable by anything but
// the broker.
type EngineImage struct {
	// ImageRepo is the repository, with no tag and no digest — a request supplies the
	// digest. A tag here would mean the permitted image could change under a fixed
	// config, which is the property the digest exists to remove.
	ImageRepo string `yaml:"imageRepo"`

	// Entrypoint replaces the image's own, when the image's own does not accept a flag
	// list. Optional; empty leaves the image's entrypoint alone.
	//
	// Measured, and the reason this field exists: lmsysorg/sglang's entrypoint is
	// nvidia_entrypoint.sh, which does `exec "$@"` — so a flag list with no program in
	// front of it fails with `exec: --: invalid option` before the engine starts. This
	// project's own compose already knows that and sets
	// `entrypoint: [python, -m, sglang.launch_server]`; the controller has to do the same.
	//
	// Per image and never per request. The image digest pins the code that COULD run;
	// this chooses which of it does, so a caller who could set it could run anything in
	// the image and the recorded flag list would describe nothing. It is recorded as part
	// of the engine's command for exactly that reason — see attest.Engine.Args.
	Entrypoint []string `yaml:"entrypoint"`

	// ModelFlag carries the model repository, e.g. "--model-path" (sglang) or "--model"
	// (vLLM). Required: without it there is nowhere to put the model.
	ModelFlag string `yaml:"modelFlag"`

	// RevisionFlag carries the model revision, e.g. "--revision". Required, and the
	// revision itself is required of every request.
	//
	// This is the load-bearing one. Both engines take --trust-remote-code, which executes
	// modeling code out of the model repository; a repo id names what was asked for and
	// only a revision names what arrived. An image without this flag cannot be permitted,
	// because a record naming its repo would describe code that can change under that
	// name at any time.
	RevisionFlag string `yaml:"revisionFlag"`

	// PortFlag carries the listen port. Required, because the controller publishes no
	// ports and the broker reaches the engine on this one over the compose network.
	PortFlag string `yaml:"portFlag"`

	// HostFlag carries the bind address, which the controller forces to 0.0.0.0 so the
	// engine is reachable from the broker's container. Optional only for an image that
	// has no such flag; when present a request may not pass it.
	HostFlag string `yaml:"hostFlag"`

	// IPCHost puts the container in the host IPC namespace, which multi-process tensor
	// parallelism needs for its shared-memory transport. Per image rather than per
	// request: it is a namespace, and namespaces are not a caller's to choose.
	IPCHost bool `yaml:"ipcHost"`

	// ShmSize is /dev/shm for the container, in the compose spelling ("32gb"). Same
	// reason as IPCHost.
	ShmSize string `yaml:"shmSize"`
}

// DockerConfig Docker connection configuration
type DockerConfig struct {
	Host       string `yaml:"host"`       // Docker socket path, default unix:///var/run/docker.sock
	APIVersion string `yaml:"apiVersion"` // Docker API version, default 1.41
}

// IngressAllowedEnvKeys narrows what GET /v1/config/ingress reports.
//
// A display filter, not a permission boundary: no API writes the ingress environment any
// more, because what the ingress routes traffic to belongs to the compose file, where
// compose_hash covers it. It exists so the response omits the keys not listed here.
var IngressAllowedEnvKeys = []string{
	"CLOUDFLARE_API_TOKEN",
	"DOMAIN",
	"TARGET_ENDPOINT",
	"CERTBOT_EMAIL",
	"GATEWAY_DOMAIN",
	"SET_CAA",
	"PORT",
}

// validateUSDPriceString rejects a USD-denominated price string that isn't a
// non-negative decimal.  Duplicates the minimal subset of
// pricefeed.ParseUSDPerMillion needed at config-load time; kept in-package
// to avoid a config → pricefeed import cycle (factory.go imports config).
// validateSPMLService asserts, in one place, everything SPML needs in order to
// mean what it claims.
//
// These preconditions exist today too — they just live in a runbook as
// deployment-order folklore ("bring the signing broker up FIRST or the spml
// 401s you"), and getting one wrong surfaces at 3am as a 502 rather than at
// startup as a sentence. Two of them do worse than fail: they silently answer a
// weaker question than the operator believes they asked. Those are the reason
// this function exists.
//
// Nothing here is new policy. Every rule is a comment already written somewhere
// in this file, promoted to something the process refuses to start without.
//
// One rule is absent on purpose: there is no check that spml is "enabled",
// because there is no such flag. The provider type is the switch, so
// "verification on, against an upstream we cannot recompute" is not a
// configuration you can express and then have rejected — it is one you cannot
// write down.
var (
	spmlAddressRe = regexp.MustCompile(`^(0[xX])?[0-9a-fA-F]{40}$`) // what common.IsHexAddress accepts
	spmlPinRe     = regexp.MustCompile(`^(0x)?[0-9a-fA-F]{64}$`)
)

func validateSPMLService(cfg *Config) error {
	if !cfg.Service.IsSPML() {
		return nil
	}

	// Defensive: spml is decentralized's specialization, so this is true by
	// construction. Asserted anyway — if a later edit makes spml a forwarder,
	// the failure should be this sentence and not a mystery verdict.
	if cfg.Service.IsForwarder() {
		return fmt.Errorf("invalid config: providerType 'spml' cannot be a forwarder")
	}
	if cfg.Service.ModelType == "" {
		return fmt.Errorf("invalid config: providerType 'spml' requires service.model — the verifier loads exactly one FP32 reference model and a mismatch silently changes every verdict")
	}
	if cfg.Spml.VerifierURL == "" {
		return fmt.Errorf("invalid config: providerType 'spml' requires spml.verifierUrl — without it settlement decides on header-recorded verdicts alone and never resolves the asynchronous audits")
	}
	if cfg.Spml.VerifierAddress == "" {
		return fmt.Errorf("invalid config: providerType 'spml' requires spml.verifierAddress — a verdict is a settlement input, so it has to be authenticated rather than read off a plaintext header")
	}

	// The verifier's certificate is KMS-derived and self-signed, so CA
	// validation can never succeed on it. Over https the choice is a pin or
	// nothing; "nothing" is an encrypted channel to an unauthenticated peer.
	if strings.HasPrefix(strings.ToLower(cfg.Spml.VerifierURL), "https://") &&
		cfg.Spml.VerifierKeyPin == "" && !cfg.Spml.Attestation.Enabled {
		return fmt.Errorf("invalid config: providerType 'spml' with an https spml.verifierUrl requires spml.verifierKeyPin, or spml.attestation.enabled to supply the pin — the verifier's cert is KMS-derived and self-signed, so CA validation cannot authenticate it and an unpinned connection is encrypted but anonymous")
	}

	at := cfg.Spml.Attestation
	if at.Enabled && at.Source != "" && at.Source != "tappscan" {
		return fmt.Errorf("invalid config: spml.attestation.source must be 'tappscan' (the tapp-cli source is gone: its boot-chain answer came from a policy on a shared attestation service that anyone can overwrite, and one was, after which it failed a healthy CVM), got %q", at.Source)
	}
	if at.Enabled {
		// The tappscan source has its own two anchors (chain signer, live
		// TLS key); what it cannot do without is knowing where tappscan is,
		// which key it serves, and which reference file the spml must match.
		if at.AppID == "" || at.Registry == "" || at.RpcURL == "" {
			return fmt.Errorf("invalid config: spml.attestation.source=tappscan needs appId, registry and rpcUrl — the record's signer is checked against TappRegistry.getNodeList, which is the check tappscan cannot fake")
		}
		if at.Tappscan.URL == "" || at.Tappscan.PubkeyPin == "" {
			return fmt.Errorf("invalid config: spml.attestation.source=tappscan needs tappscan.url and tappscan.pubkeyPin — unpinned, anyone on the path can hand back a passing record")
		}
		if at.Expected.Image == "" {
			return fmt.Errorf("invalid config: spml.attestation.source=tappscan needs expected.image (the reference-values path the spml's boot chain must match, e.g. gcp/uki/v0.7.0/dev.json)")
		}
	}
	// Format errors that would otherwise pass here and panic in the boot path
	// (ctrl.newSPMLSetup), where the controller's validation never sees them.
	if !spmlAddressRe.MatchString(cfg.Spml.VerifierAddress) {
		return fmt.Errorf("invalid config: spml.verifierAddress must be a 20-byte hex Ethereum address, got %q", cfg.Spml.VerifierAddress)
	}
	if p := cfg.Spml.VerifierKeyPin; p != "" && !spmlPinRe.MatchString(p) {
		return fmt.Errorf("invalid config: spml.verifierKeyPin must be 32 bytes of hex (sha256 of the verifier's SPKI), got %q", p)
	}
	if at.Enabled {
		if at.OnFail != "" && at.OnFail != "block-settlement" && at.OnFail != "warn-only" {
			return fmt.Errorf("invalid config: spml.attestation.onFail must be block-settlement or warn-only, got %q", at.OnFail)
		}
		if !spmlPinRe.MatchString(at.Tappscan.PubkeyPin) {
			return fmt.Errorf("invalid config: spml.attestation.tappscan.pubkeyPin must be 32 bytes of hex (sha256 of tappscan's SPKI), got %q", at.Tappscan.PubkeyPin)
		}
		if u, err := url.Parse(at.Tappscan.URL); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("invalid config: spml.attestation.tappscan.url %q must be an https URL", at.Tappscan.URL)
		}
		if u, err := url.Parse(cfg.Spml.VerifierURL); err != nil || u.Host == "" {
			return fmt.Errorf("invalid config: spml.verifierUrl %q has no host for the attestation's live TLS probe", cfg.Spml.VerifierURL)
		}
	}
	if s := cfg.Spml.PendingMaxAgeSeconds; s < 0 {
		return fmt.Errorf("invalid config: spml.pendingMaxAgeSeconds=%d must be 0 (never void a parked request) or a positive number of seconds", s)
	}
	if bps := cfg.Spml.Payout.VerifierCutBps; bps < 0 || bps > 10000 {
		return fmt.Errorf("invalid config: spml.payout.verifierCutBps=%d must be within 0..10000 — above that the node share goes negative and the spml refuses every invoice", bps)
	}
	// The spml recomputes every invoiced fee as tokens x on-chain price, so with
	// payout on the broker has to bill exactly that: one flat native price. The
	// denomination is upper-cased only after this runs, hence EqualFold.
	if cfg.Spml.Payout.Enabled {
		if strings.EqualFold(cfg.Service.PriceDenomination, constant.PriceDenominationUSD) {
			return fmt.Errorf("invalid config: service.priceDenomination %q is not supported with spml.payout.enabled — the spml checks each invoiced fee against the on-chain price, not the live USD rate", cfg.Service.PriceDenomination)
		}
		if cfg.TieredPricing.Enabled {
			return fmt.Errorf("invalid config: tieredPricing is not supported with spml.payout.enabled — the spml checks each invoiced fee against the flat on-chain price")
		}
	}
	// SPML serves one model against one FP32 reference; per-model pricing
	// describes a multi-model upstream, which this is not.
	if len(cfg.Service.ModelPricing) > 0 {
		return fmt.Errorf("invalid config: service.modelPricing is not supported under providerType 'spml' — the verifier holds a single FP32 reference model, so this provider serves exactly one model")
	}
	return nil
}

func validateUSDPriceString(field, value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("invalid config: %s is empty", field)
	}
	r, ok := new(big.Rat).SetString(trimmed)
	if !ok {
		return fmt.Errorf("invalid config: %s=%q is not a valid decimal", field, value)
	}
	if r.Sign() < 0 {
		return fmt.Errorf("invalid config: %s=%q must be non-negative", field, value)
	}
	return nil
}

// isZeroOrEmptyPrice reports whether a price string is unset or a decimal zero
// ("", "0", "0.0", "000"). Non-numeric strings are NOT zero — they are left for
// the field's own validator to reject with a precise message.
func isZeroOrEmptyPrice(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	r, ok := new(big.Rat).SetString(trimmed)
	return ok && r.Sign() == 0
}

// normalizeUSDPerUnitPrice validates a USD-per-unit decimal string (fieldPath
// names it for error messages, e.g. "service.outputPriceUSDPerImage") and
// normalizes it into the per-1M-unit representation the shared USD pipeline
// (price feed, on-chain ceiling, wei conversion) consumes: value × 1e6. Shared
// by every per-unit (not per-token) USD price — image, single-model video,
// and per-model video — so the normalization math lives in exactly one place.
// Parses the TRIMMED value (validateUSDPriceString trims before validating,
// so a whitespace-padded string that passes validation can't slip a nil into
// the multiply).
func normalizeUSDPerUnitPrice(fieldPath, raw string) (string, error) {
	if err := validateUSDPriceString(fieldPath, raw); err != nil {
		return "", err
	}
	perUnit, ok := new(big.Rat).SetString(strings.TrimSpace(raw))
	if !ok {
		return "", fmt.Errorf("invalid config: %s %q is not a valid decimal", fieldPath, raw)
	}
	return ratToDecimalString(new(big.Rat).Mul(perUnit, big.NewRat(1_000_000, 1))), nil
}

// validatePricingTiers validates an ordered tier list: multipliers >= 1,
// maxInputTokens >= 0, the unbounded (0) tier last, and strictly ascending
// order. An empty slice is valid (no tiers). prefix labels errors (e.g.
// "tieredPricing.tiers" or "service.modelPricing[0].tiers").
func validatePricingTiers(prefix string, tiers []PricingTier) error {
	for i, tier := range tiers {
		if err := validateTierMultiplier(prefix, i, "input", tier.InputMultiplier, tier.InputMultiplierDenominator); err != nil {
			return err
		}
		if err := validateTierMultiplier(prefix, i, "output", tier.OutputMultiplier, tier.OutputMultiplierDenominator); err != nil {
			return err
		}
		if tier.MaxInputTokens < 0 {
			return fmt.Errorf("invalid config: %s[%d].maxInputTokens must be >= 0, got %d", prefix, i, tier.MaxInputTokens)
		}
		// MaxInputTokens == 0 (unbounded) must be the last tier.
		if tier.MaxInputTokens == 0 && i != len(tiers)-1 {
			return fmt.Errorf("invalid config: %s[%d].maxInputTokens=0 (unbounded) must be the last tier", prefix, i)
		}
		// Ensure ascending order.
		if i > 0 && tier.MaxInputTokens != 0 {
			prev := tiers[i-1]
			if prev.MaxInputTokens != 0 && tier.MaxInputTokens <= prev.MaxInputTokens {
				return fmt.Errorf("invalid config: %s must be ordered by maxInputTokens ascending, %s[%d]=%d <= %s[%d]=%d",
					prefix, prefix, i, tier.MaxInputTokens, prefix, i-1, prev.MaxInputTokens)
			}
		}
	}
	return nil
}

// maxTierMultiplier caps the effective tier price ratio (numerator/denominator).
// It mirrors the 0g-router's clampTierMultiplier cap so the broker never accepts
// a config the router will silently clamp — otherwise the broker would settle at
// the configured ratio while the router charges the user the capped ratio, and
// the operator eats the difference. Real tiers express small context-length
// ratios (~2–8x), so 1000x is far above any legitimate value.
const maxTierMultiplier = 1000

// maxTierMultiplierDenominator bounds the fraction denominator. Real fractions
// have tiny denominators (3/2, 5/2, 10/3); the bound keeps num (<= den*1000) and
// den small enough that the int64 cross-multiplication in maxTierMultipliers
// (n*inDen vs inNum*d) cannot overflow.
const maxTierMultiplierDenominator = 1_000_000

// validateTierMultiplier enforces the tier multiplier fraction rules for one
// side (input/output): the denominator, when set, must be >= 1 (0/unset means 1)
// and within maxTierMultiplierDenominator; and the effective fraction must be
// >= 1x (numerator >= denominator) and <= maxTierMultiplier. A tier is a
// surcharge over the base (lowest-tier) price, never a discount below it — the
// base price is what registers on-chain, so a sub-1x tier would bill below the
// advertised floor. Rejecting numerator < denominator also catches a transposed
// fraction (e.g. 2/3 when 3/2 was intended). The upper bound keeps the config in
// lockstep with the router's billing cap. Mirrors validateWriteMultiplier for
// the cache-write premium.
func validateTierMultiplier(prefix string, i int, side string, num, den int64) error {
	if num < 1 {
		return fmt.Errorf("invalid config: %s[%d].%sMultiplier must be >= 1, got %d", prefix, i, side, num)
	}
	if den < 0 {
		return fmt.Errorf("invalid config: %s[%d].%sMultiplierDenominator must be >= 0 (0 = unset = 1), got %d", prefix, i, side, den)
	}
	if den > maxTierMultiplierDenominator {
		return fmt.Errorf("invalid config: %s[%d].%sMultiplierDenominator %d exceeds max %d", prefix, i, side, den, maxTierMultiplierDenominator)
	}
	effDen := den
	if effDen == 0 {
		effDen = 1
	}
	if num < effDen {
		return fmt.Errorf("invalid config: %s[%d].%sMultiplier fraction is a surcharge and must be >= 1x (numerator >= denominator), got %d/%d", prefix, i, side, num, den)
	}
	if num > effDen*maxTierMultiplier {
		return fmt.Errorf("invalid config: %s[%d].%sMultiplier effective ratio must be <= %dx, got %d/%d", prefix, i, side, maxTierMultiplier, num, den)
	}
	return nil
}

// protectedInjectBodyFields are top-level request-body keys the broker sets or
// depends on for correctness and must never be overridden by injectBodyFields:
//   - model: enforced per service for billing integrity (users pay for the
//     advertised model; see EnforceConfiguredModel/ValidateModelAllowlist).
//   - messages: the actual request content.
//   - stream / stream_options: the broker forces stream_options.include_usage so
//     streaming responses report usage for billing (see EnsureStreamOptions).
//   - lora_adapter_name: the broker derives this from an ft-* model during LoRA
//     request rewriting (see RewriteLoRARequest); injecting it would clobber the
//     resolved adapter.
//
// Injecting any of these is rejected at config load (fail loud, not silent).
var protectedInjectBodyFields = map[string]struct{}{
	"model":             {},
	"messages":          {},
	"stream":            {},
	"stream_options":    {},
	"lora_adapter_name": {},
}

// normalizeInjectBodyFields rejects broker-critical keys, then makes the map safe
// to json.Marshal into the forwarded request body at runtime and verifies
// serializability so a broken value shape fails loud at load instead of on every
// request.
//
// yaml.v2 decodes nested mappings as map[interface{}]interface{}, which
// json.Marshal rejects. So a nested-object value — e.g. OpenRouter's documented
// provider.max_price: {prompt, completion} — would otherwise pass config load
// (the field is map[string]interface{} at the top level) yet fail EVERY chatbot
// request at runtime inside ctrl.InjectBodyFields. We recursively convert nested
// maps to map[string]interface{} and re-check json.Marshal.
//
// This intentionally does NOT validate key names against an allowlist (beyond the
// protected denylist): upstream-accepted keys are the gateway's vocabulary, not
// ours, and a closed allowlist both rejects legitimate keys the moment the
// upstream adds one and gives false confidence. We only guarantee the value is
// forwardable and does not clobber a field the broker relies on.
// fieldPath names the config location for error messages (e.g.
// "service.injectBodyFields" or "service.modelPricing[0].injectBodyFields") so a
// rejection points the operator at the exact block.
func normalizeInjectBodyFields(fieldPath string, fields map[string]interface{}) (map[string]interface{}, error) {
	normalized := make(map[string]interface{}, len(fields))
	for k, v := range fields {
		if _, protected := protectedInjectBodyFields[k]; protected {
			return nil, fmt.Errorf("invalid config: %s must not override broker-critical field %q (protected: model, messages, stream, stream_options, lora_adapter_name)", fieldPath, k)
		}
		normalized[k] = normalizeYAMLValue(v)
	}
	if _, err := json.Marshal(normalized); err != nil {
		return nil, fmt.Errorf("invalid config: %s is not JSON-serializable (check the value shapes): %w", fieldPath, err)
	}
	return normalized, nil
}

// RequestProfileSGLang selects the SGLang request profile (see Service.RequestProfile).
const RequestProfileSGLang = paramnorm.RequestProfileSGLang

func validateRequestProfile(fieldPath, profile, serviceType string) error {
	if serviceType != constant.ServiceTypeChatbot {
		return fmt.Errorf("invalid config: %s is only supported for service type '%s', got '%s'", fieldPath, constant.ServiceTypeChatbot, serviceType)
	}
	if profile != RequestProfileSGLang {
		return fmt.Errorf("invalid config: %s %q is not a known request profile (known: %s)", fieldPath, profile, RequestProfileSGLang)
	}
	return nil
}

// RequestProfileFor returns the request profile for a request resolved to model
// via identity: the model entry's own requestProfile when set, else the
// service-level one. "" means no profile.
func (s *Service) RequestProfileFor(model, identity string) string {
	if model != "" {
		if e := s.GetModelPricingFor(model, identity); e != nil && e.RequestProfile != "" {
			return e.RequestProfile
		}
	}
	return s.RequestProfile
}

// normalizeStripBodyFields trims and de-duplicates a stripBodyFields list and
// rejects broker-critical keys, reusing the same protected denylist as
// injectBodyFields — stripping model/messages/stream/stream_options/
// lora_adapter_name would break model enforcement, usage-based billing, or LoRA
// rewriting, so it fails loud at load instead of silently mangling every request.
// Blank entries are dropped. fieldPath names the config location for error
// messages (e.g. "service.stripBodyFields" or
// "service.modelPricing[0].stripBodyFields").
func normalizeStripBodyFields(fieldPath string, fields []string) ([]string, error) {
	seen := make(map[string]struct{}, len(fields))
	normalized := make([]string, 0, len(fields))
	for _, k := range fields {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		// A dotted entry reaches inside its first segment, so it is protected
		// when that segment is ("stream_options.include_usage" would break usage
		// billing just like "stream_options").
		top, _, _ := strings.Cut(k, ".")
		if _, protected := protectedInjectBodyFields[top]; protected {
			return nil, fmt.Errorf("invalid config: %s must not strip broker-critical field %q (protected: model, messages, stream, stream_options, lora_adapter_name)", fieldPath, k)
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		normalized = append(normalized, k)
	}
	return normalized, nil
}

// EffectiveStripBodyFields returns the body keys to strip for a request
// resolved to the given model: the UNION of the service-level stripBodyFields and
// the resolved model's per-entry stripBodyFields. Unlike injectBodyFields (which
// deep-merges so a per-model leaf overrides the service value), stripping is
// additive — a key removed at either level should be removed — so the two lists
// are combined rather than overridden. Returns nil when neither level is
// configured. The result is order-stable (service entries first, then any
// model-only entries) and de-duplicated.
func (s *Service) EffectiveStripBodyFields(model string) []string {
	return s.EffectiveStripBodyFieldsFor(model, "")
}

// EffectiveStripBodyFieldsFor is EffectiveStripBodyFields keyed by the upstream
// identity that selected the entry, so a canonical model served by several
// upstreams strips ITS upstream's per-entry fields, not the cheapest entry's.
// identity=="" is identical to EffectiveStripBodyFields (single-entry / legacy
// paths): GetModelPricingFor with an empty identity resolves exactly as
// GetModelPricing.
func (s *Service) EffectiveStripBodyFieldsFor(model, identity string) []string {
	svc := s.StripBodyFields
	var entry []string
	if model != "" {
		if e := s.GetModelPricingFor(model, identity); e != nil {
			entry = e.StripBodyFields
		}
	}
	if len(entry) == 0 {
		return svc
	}
	if len(svc) == 0 {
		return entry
	}
	seen := make(map[string]struct{}, len(svc)+len(entry))
	out := make([]string, 0, len(svc)+len(entry))
	for _, k := range append(append([]string{}, svc...), entry...) {
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// EffectiveInjectBodyFields returns the body fields to inject for a request
// resolved to the given model: the service-level injectBodyFields with the
// resolved model's per-entry injectBodyFields deep-merged ON TOP (the entry wins
// on leaf conflicts). This lets a multi-model service share routing at the
// service level (e.g. provider.sort) while each model adds its own override
// (e.g. provider.max_price). Returns nil when neither level is configured.
//
// The returned map is freshly allocated at every merged level and never shares a
// mutable node with the stored config, so callers (and json.Marshal) cannot
// corrupt the config maps that are reused across concurrent requests. When only
// one level is set, its (read-only) map is returned directly.
func (s *Service) EffectiveInjectBodyFields(model string) map[string]interface{} {
	return s.EffectiveInjectBodyFieldsFor(model, "")
}

// EffectiveInjectBodyFieldsFor is EffectiveInjectBodyFields keyed by the upstream
// identity that selected the entry, so a canonical model served by several
// upstreams deep-merges ITS upstream's per-entry fields on top of the service
// level, not the cheapest entry's. identity=="" is identical to
// EffectiveInjectBodyFields (single-entry / legacy paths): GetModelPricingFor with
// an empty identity resolves exactly as GetModelPricing.
func (s *Service) EffectiveInjectBodyFieldsFor(model, identity string) map[string]interface{} {
	svc := s.InjectBodyFields
	var entry map[string]interface{}
	if model != "" {
		if e := s.GetModelPricingFor(model, identity); e != nil {
			entry = e.InjectBodyFields
		}
	}
	switch {
	case len(entry) == 0:
		return svc
	case len(svc) == 0:
		return entry
	default:
		return deepMergeInjectFields(svc, entry)
	}
}

// EffectiveAdditionalSecret returns the outbound secret headers for a request
// resolved to the given model. Resolution is all-or-nothing, NOT a key-by-key
// merge: if the resolved model's per-entry additionalSecret is non-empty it is
// used wholesale (the service-level map does not contribute); otherwise the
// service-level service.additionalSecret applies. A "" model (single-model
// providers, or paths with no resolved model) yields the service-level map.
// Returns nil when the applicable level configures no header.
//
// Wholesale replacement is deliberate for a credentials field: a merge would
// (a) let a stale service-level header (e.g. Authorization) ride along to a
// model whose per-entry block sets a differently-named auth header, and (b)
// interact badly with HTTP header canonicalization — a service-level
// "Authorization" and a per-model "authorization" are distinct Go map keys but
// collapse to one header at Set time, making which value wins non-deterministic.
// Replacing wholesale means a per-model block is self-contained: it must list
// EVERY header that model's upstream needs.
//
// Wildcard note: GetModelPricing folds any unenumerated model onto the "*"
// entry, so on a serve-all deployment every unlisted model shares the wildcard
// entry's secret (or the service-level map if the wildcard sets none) —
// per-model keys are only possible for explicitly enumerated entries.
func (s *Service) EffectiveAdditionalSecret(model string) map[string]string {
	return s.EffectiveAdditionalSecretFor(model, "")
}

// EffectiveAdditionalSecretFor is EffectiveAdditionalSecret keyed by the upstream
// identity that selected the entry, so a canonical model served by several
// upstreams gets ITS upstream's credential, not the cheapest entry's. identity=="" is
// identical to EffectiveAdditionalSecret (single-entry / pre-multi-upstream paths).
func (s *Service) EffectiveAdditionalSecretFor(model, identity string) map[string]string {
	if model != "" {
		if e := s.GetModelPricingFor(model, identity); e != nil {
			if len(e.AdditionalSecret) > 0 {
				return e.AdditionalSecret
			}
			// A model routed to its OWN upstream (a per-model targetUrl that differs
			// from the service upstream) must NOT inherit the service-level credential:
			// that key belongs to the service upstream, and forwarding it elsewhere
			// would leak it. Send no auth header instead — the operator must set this
			// model's own additionalSecret (loadConfig warns when this override is set
			// without one). A same-target or no targetUrl override keeps the
			// service-level key (shared upstream). The comparison is on the full base
			// URL (trailing-slash-insensitive, since per-model targetUrl is trimmed at
			// load but the service-level one is not): it drops the key on ANY difference
			// — a different host OR a different path on the same host. That is
			// deliberately conservative (it can only over-drop, never leak); a same-host
			// different-path upstream that legitimately shares the key must set its own
			// additionalSecret, which the load-time warning prompts.
			if e.TargetURL != "" && strings.TrimRight(e.TargetURL, "/") != strings.TrimRight(s.TargetURL, "/") {
				return nil
			}
		}
	}
	return s.AdditionalSecret
}

// EffectiveTargetURL returns the upstream base URL a request resolved to the given
// model must be forwarded to: the resolved model's per-entry targetUrl when set,
// otherwise the service-level service.targetUrl. This is what lets one provider
// (one serving URL) front several upstream hosts — see ModelPricingEntry.TargetURL.
// A "" model (single-model providers, or paths with no resolved model) yields the
// service-level URL, so single-upstream deployments are unaffected. `model` is the
// resolved model id (GetModelPricing folds unenumerated models onto the wildcard
// entry, matching EffectiveAdditionalSecret's resolution).
func (s *Service) EffectiveTargetURL(model string) string {
	return s.EffectiveTargetURLFor(model, "")
}

// EffectiveTargetURLFor is EffectiveTargetURL keyed by the upstream identity that
// selected the entry, so a canonical model served by several upstreams routes to
// ITS upstream, not the cheapest entry's. identity=="" is identical to
// EffectiveTargetURL (single-entry / pre-multi-upstream paths).
func (s *Service) EffectiveTargetURLFor(model, identity string) string {
	if model != "" {
		if e := s.GetModelPricingFor(model, identity); e != nil && e.TargetURL != "" {
			return e.TargetURL
		}
	}
	return s.TargetURL
}

// EffectiveProviderIdentity returns the upstream machine-key identity to attribute
// a request resolved to the given model to — used for the TEE routing proof and the
// usage-reconciliation rollup. It is the resolved model's per-entry providerIdentity
// when set, otherwise the service-level service.providerIdentity, so single-upstream
// providers (and any model without an override) keep the provider-level identity
// unchanged. A "" model yields the service-level identity.
func (s *Service) EffectiveProviderIdentity(model string) string {
	return s.EffectiveProviderIdentityFor(model, "")
}

// EffectiveProviderIdentityFor is EffectiveProviderIdentity keyed by the upstream
// identity that selected the entry, so the routing proof and reconciliation rollup
// bind the upstream a request TRULY hit when a canonical model has several
// upstreams — not the cheapest entry's. identity=="" is identical to
// EffectiveProviderIdentity (single-entry / pre-multi-upstream paths).
func (s *Service) EffectiveProviderIdentityFor(model, identity string) string {
	if model != "" {
		if e := s.GetModelPricingFor(model, identity); e != nil && e.ProviderIdentity != "" {
			return e.ProviderIdentity
		}
	}
	return s.ProviderIdentity
}

// deepMergeInjectFields returns a new map equal to base with override applied on
// top: nested map[string]interface{} values are merged recursively (override's
// leaf wins), every other value type (scalars, slices) is replaced wholesale by
// override's. Neither input is mutated. Both inputs are already normalized to
// string-keyed maps by normalizeInjectBodyFields, so only map[string]interface{}
// nesting needs handling.
func deepMergeInjectFields(base, override map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, ov := range override {
		if bv, ok := out[k]; ok {
			if bm, isBaseMap := bv.(map[string]interface{}); isBaseMap {
				if om, isOverrideMap := ov.(map[string]interface{}); isOverrideMap {
					out[k] = deepMergeInjectFields(bm, om)
					continue
				}
			}
		}
		out[k] = ov
	}
	return out
}

// normalizeYAMLValue recursively rewrites yaml.v2's map[interface{}]interface{}
// nodes into map[string]interface{} (walking slices too) so the value can be
// json.Marshal-ed. Map keys are stringified; OpenRouter routing keys are always
// strings, so a non-string key indicates malformed config and simply becomes its
// string form (harmless — the upstream ignores unknown keys).
func normalizeYAMLValue(v interface{}) interface{} {
	switch val := v.(type) {
	case map[interface{}]interface{}:
		m := make(map[string]interface{}, len(val))
		for k, vv := range val {
			m[fmt.Sprintf("%v", k)] = normalizeYAMLValue(vv)
		}
		return m
	case map[string]interface{}:
		m := make(map[string]interface{}, len(val))
		for k, vv := range val {
			m[k] = normalizeYAMLValue(vv)
		}
		return m
	case []interface{}:
		s := make([]interface{}, len(val))
		for i, vv := range val {
			s[i] = normalizeYAMLValue(vv)
		}
		return s
	default:
		return val
	}
}

// validateOverloadGuard refuses to boot on a guard that is enabled but could
// never shed (no condition set) or could not be polled, rather than leaving an
// operator believing the box is protected.
func validateOverloadGuard(g *OverloadGuardConfig, svc *Service) error {
	if !g.Enabled {
		return nil
	}
	if svc.Type != constant.ServiceTypeChatbot {
		return fmt.Errorf("invalid config: overloadGuard is only supported for service type '%s', got '%s'", constant.ServiceTypeChatbot, svc.Type)
	}
	// One metricsUrl describes one engine. A model forwarded elsewhere would be
	// shed on another engine's saturation, and its own would go unseen.
	for _, e := range svc.ModelPricing {
		// Trailing-slash insensitive, as EffectiveAdditionalSecret compares the
		// same two fields.
		if e.TargetURL != "" && strings.TrimRight(e.TargetURL, "/") != strings.TrimRight(svc.TargetURL, "/") {
			return fmt.Errorf("invalid config: overloadGuard watches a single engine, but modelPricing entry %q forwards to its own targetUrl", e.Model)
		}
	}
	if g.MetricsURL == "" {
		return fmt.Errorf("invalid config: overloadGuard.metricsUrl is required when overloadGuard.enabled is true")
	}
	if u, err := url.Parse(g.MetricsURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid config: overloadGuard.metricsUrl %q must be an absolute http(s) URL", g.MetricsURL)
	}
	if g.MaxQueueRequests < 0 {
		return fmt.Errorf("invalid config: overloadGuard.maxQueueRequests (%d) must not be negative", g.MaxQueueRequests)
	}
	if g.MaxTokenUsage < 0 || g.MaxTokenUsage > 1 {
		return fmt.Errorf("invalid config: overloadGuard.maxTokenUsage (%v) must be within [0, 1]", g.MaxTokenUsage)
	}
	if g.MaxQueueRequests == 0 && g.MaxTokenUsage == 0 {
		return fmt.Errorf("invalid config: overloadGuard is enabled but neither maxQueueRequests nor maxTokenUsage is set, so it would never shed")
	}
	if g.PollInterval < time.Second {
		return fmt.Errorf("invalid config: overloadGuard.pollInterval (%v) must be at least 1s (write it with a unit, e.g. \"5s\")", g.PollInterval)
	}
	if g.RetryAfter < time.Second || g.RetryAfter > time.Minute {
		return fmt.Errorf("invalid config: overloadGuard.retryAfter (%v) must be between 1s and 60s: SDK clients ignore a longer Retry-After and retry sooner", g.RetryAfter)
	}
	return nil
}

// validatePriceFeedConfig validates (and normalizes with defaults) the price-feed
// configuration. Only invoked when service.priceDenomination == "USD".
func validatePriceFeedConfig(pf *PriceFeedConfig) error {
	if len(pf.Sources) == 0 {
		return fmt.Errorf("invalid config: priceFeed.sources must not be empty when priceDenomination is 'USD'")
	}
	seen := make(map[string]struct{}, len(pf.Sources))
	for i, s := range pf.Sources {
		name := strings.ToLower(strings.TrimSpace(s))
		if name == "" {
			return fmt.Errorf("invalid config: priceFeed.sources[%d] is empty", i)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("invalid config: priceFeed.sources[%d]=%q is duplicated", i, name)
		}
		seen[name] = struct{}{}
		pf.Sources[i] = name
	}

	if pf.UpdateInterval <= 0 {
		pf.UpdateInterval = time.Hour
	}
	if pf.StalenessThreshold <= 0 {
		// 3× updateInterval: the first failed tick uses retries to absorb
		// transient issues, the second and third ticks give the feed two
		// more chances to recover before readers start failing closed.
		// Scales with the operator's chosen interval so shorter/longer
		// cadences don't need a separate staleness tune.
		pf.StalenessThreshold = 3 * pf.UpdateInterval
	}
	if pf.StalenessThreshold < pf.UpdateInterval {
		return fmt.Errorf("invalid config: priceFeed.stalenessThreshold (%s) must be >= priceFeed.updateInterval (%s)", pf.StalenessThreshold, pf.UpdateInterval)
	}
	if pf.MinOnChainUpdateBps < 0 || pf.MinOnChainUpdateBps > 10000 {
		return fmt.Errorf("invalid config: priceFeed.minOnChainUpdateBps must be in [0, 10000], got %d", pf.MinOnChainUpdateBps)
	}
	if pf.MinOnChainUpdateBps == 0 {
		pf.MinOnChainUpdateBps = 100 // 1% default
	}
	if pf.MaxRateDeviationBps < 0 || pf.MaxRateDeviationBps > 10000 {
		return fmt.Errorf("invalid config: priceFeed.maxRateDeviationBps must be in [0, 10000], got %d", pf.MaxRateDeviationBps)
	}
	if pf.MaxRateDeviationBps == 0 {
		pf.MaxRateDeviationBps = 500 // 5% default
	}
	if pf.MinQuorum < 0 {
		return fmt.Errorf("invalid config: priceFeed.minQuorum must be >= 0, got %d", pf.MinQuorum)
	}
	if pf.MinQuorum == 0 {
		// Default: require >= 2 when multiple sources configured, else 1.
		if len(pf.Sources) >= 2 {
			pf.MinQuorum = 2
		} else {
			pf.MinQuorum = 1
		}
	}
	if pf.MinQuorum > len(pf.Sources) {
		return fmt.Errorf("invalid config: priceFeed.minQuorum (%d) cannot exceed len(priceFeed.sources) (%d)", pf.MinQuorum, len(pf.Sources))
	}
	if pf.HTTPTimeout <= 0 {
		pf.HTTPTimeout = 10 * time.Second
	}
	if pf.UserAgent == "" {
		pf.UserAgent = "0g-serving-broker/pricefeed"
	}
	if pf.CoinGeckoAPIKey != "" {
		keyType := strings.ToLower(strings.TrimSpace(pf.CoinGeckoKeyType))
		switch keyType {
		case "":
			keyType = "demo"
		case "demo", "pro":
			// ok
		default:
			return fmt.Errorf("invalid config: priceFeed.coinGeckoKeyType must be 'demo' or 'pro', got %q", pf.CoinGeckoKeyType)
		}
		pf.CoinGeckoKeyType = keyType
	}
	return nil
}

var (
	instance *Config
	once     sync.Once
)

// migrateDeprecated copies values from deprecated yaml keys to their
// replacements when the user has populated the deprecated form. Each call to
// config.WarnDeprecated emits a one-shot stderr line so operators see exactly
// which keys still need to move before the removal deadline.
//
// Precedence rule: if the user wrote both the old and the new key, the new
// key wins and a separate "both set" warning is emitted.
func migrateDeprecated(cfg *Config, raw map[string]interface{}) error {
	// Interval / RevenueTransfer.Interval kept their yaml keys but flipped
	// from int (implicit seconds) to time.Duration. When the raw yaml value
	// is a number, migrate it to seconds; otherwise the new-style string
	// value already parsed by decodeConfig is correct.
	config.MigrateIntegerSecondsDuration(raw, &cfg.Interval.AutoSettleBufferTime, time.Second, "interval", "autoSettleBufferTime")
	config.MigrateIntegerSecondsDuration(raw, &cfg.Interval.ForceSettlementProcessor, time.Second, "interval", "forceSettlementProcessor")
	config.MigrateIntegerSecondsDuration(raw, &cfg.Interval.SettlementProcessor, time.Second, "interval", "settlementProcessor")
	config.MigrateIntegerSecondsDuration(raw, &cfg.Interval.ReconciliationProcessor, time.Second, "interval", "reconciliationProcessor")
	config.MigrateIntegerSecondsDuration(raw, &cfg.RevenueTransfer.Interval, time.Second, "revenueTransfer", "interval")

	// Suffixed fields (Minutes/Seconds): old yaml key was kept as a separate
	// deprecated struct field; copy it over if the user still has the old
	// form. New key wins if both are set.
	config.MigrateDurationFromInt(raw,
		[]string{"lora", "offloadAfterMinutes"}, []string{"lora", "offloadAfter"},
		&cfg.LoRA.OffloadAfter, int64(cfg.LoRA.OffloadAfterMinutes), time.Minute)
	config.MigrateDurationFromInt(raw,
		[]string{"lora", "pollBlockIntervalSeconds"}, []string{"lora", "pollBlockInterval"},
		&cfg.LoRA.PollBlockInterval, int64(cfg.LoRA.PollBlockIntervalSeconds), time.Second)
	config.MigrateDurationFromInt(raw,
		[]string{"async", "resultTTLMinutes"}, []string{"async", "resultTTL"},
		&cfg.Async.ResultTTL, int64(cfg.Async.ResultTTLMinutes), time.Minute)
	config.MigrateDurationFromInt(raw,
		[]string{"async", "cleanupIntervalSeconds"}, []string{"async", "cleanupInterval"},
		&cfg.Async.CleanupInterval, int64(cfg.Async.CleanupIntervalSeconds), time.Second)
	config.MigrateDurationFromInt(raw,
		[]string{"async", "jobTimeoutMinutes"}, []string{"async", "jobTimeout"},
		&cfg.Async.JobTimeout, int64(cfg.Async.JobTimeoutMinutes), time.Minute)
	config.MigrateDurationFromInt(raw,
		[]string{"providerHttp", "totalTimeoutMinutes"}, []string{"providerHttp", "totalTimeout"},
		&cfg.ProviderHttp.TotalTimeout, int64(cfg.ProviderHttp.TotalTimeoutMinutes), time.Minute)
	config.MigrateDurationFromInt(raw,
		[]string{"providerHttp", "responseHeaderTimeoutMinutes"}, []string{"providerHttp", "responseHeaderTimeout"},
		&cfg.ProviderHttp.ResponseHeaderTimeout, int64(cfg.ProviderHttp.ResponseHeaderTimeoutMinutes), time.Minute)

	// Removed: controller.containers. The names are constants in the controller
	// now. The key still parses so that a config carrying it boots; this line is
	// what tells the operator it no longer steers anything.
	//
	// Not WarnDeprecated: nothing replaced this key, and its message would name a
	// replacement and a removal date that do not exist.
	if config.RawHasKey(raw, "controller", "containers") {
		log.Printf("[CONFIG-REMOVED] %q is ignored: the controller's container names are fixed in code; delete the key", "controller.containers")
	}

	// Removed: controller.image. Upgrades run controller.imageRepo@<digest from
	// the request>, and the broker reads the same pair from IMAGE_REPO /
	// IMAGE_DIGEST. Accepted-and-ignored for the same reason as above.
	//
	// Not WarnDeprecated either: imageRepo is not where this value goes. A repo
	// with the tag stripped off is, and the deployment has to set the two
	// environment variables besides, which no config migration can do for it.
	if config.RawHasKey(raw, "controller", "image") {
		log.Printf("[CONFIG-REMOVED] %q is ignored: upgrades run %q@<digest from the request>, and the broker reads IMAGE_REPO / IMAGE_DIGEST from its environment; delete the key", "controller.image", "controller.imageRepo")
	}

	// Rename: database.provider → database.dsn
	config.MigrateStringRename(raw, []string{"database", "provider"}, []string{"database", "dsn"},
		&cfg.Database.DSN, cfg.Database.Provider)

	// Rename: event.providerAddr → event.listenAddr
	config.MigrateStringRename(raw, []string{"event", "providerAddr"}, []string{"event", "listenAddr"},
		&cfg.Event.ListenAddr, cfg.Event.ProviderAddr)

	// Rename: zk.provider → zk.url
	config.MigrateStringRename(raw, []string{"zk", "provider"}, []string{"zk", "url"},
		&cfg.ZK.URL, cfg.ZK.Provider)

	// Networks (map) → Network (single).
	if config.RawHasKey(raw, "networks") {
		if config.RawHasKey(raw, "network") {
			// Both keys explicitly set in yaml is genuinely ambiguous:
			// the legacy block usually carries url/chainID while the new
			// block often only carries privateKeys mid-migration.
			// Refuse to guess. (Scalar renames above stay lenient — a
			// single deprecated string field can't lose complementary
			// data the way a structured Networks block can.)
			return fmt.Errorf("invalid config: both deprecated 'networks' and new 'network' are set in yaml; delete the 'networks' block to complete the migration")
		}
		config.WarnDeprecated("networks", "network")
		picked, err := config.PickLegacyNetwork(cfg.Networks) //nolint:staticcheck // intentional reference to deprecated Networks for the #507 fallback window
		if err != nil {
			return err
		}
		cfg.Network = *picked
	}

	// Validate that, after any migration, we have a usable Network. Catches
	// the silent-empty cases: `networks: { foo: }` (nil entry) and
	// `networks: { foo: {} }` (empty struct). Skips when neither yaml key
	// was present — defaults / programmatic setup are out of scope.
	if (config.RawHasKey(raw, "network") || config.RawHasKey(raw, "networks")) && cfg.Network.URL == "" {
		return fmt.Errorf("invalid config: network.url is empty after loading; check that the 'network' (or legacy 'networks') block carries a url value")
	}

	return nil
}

// targetURLEnvVar overrides service.targetUrl from the compose file, which is the only
// place a user can read it from an attested source. See loadConfig for why it wins.
const targetURLEnvVar = "TARGET_URL"

// TargetURLEnvVar is targetURLEnvVar, for the controller: it computes the permitted upstream
// set and has to apply the same override the broker does, from the broker's own value.
const TargetURLEnvVar = targetURLEnvVar

// applyTargetURLEnv is the TARGET_URL precedence, extracted so loadConfig and
// ServiceFromYAML apply the same one.
//
// Two copies would drift, and the drift is expensive: the controller derives the
// recorded upstream set from this value, so a copy that resolved it differently would
// record a set naming a destination the broker does not use — a bound that reads as
// verified and is not the deployment's.
func applyTargetURLEnv(cfg *Config) {
	envTarget := strings.TrimSpace(os.Getenv(targetURLEnvVar))
	if envTarget == "" {
		return
	}
	if cfg.Service.TargetURL != "" && cfg.Service.TargetURL != envTarget {
		log.Printf("[CONFIG] %s=%q takes precedence over service.targetUrl=%q from the config file",
			targetURLEnvVar, envTarget, cfg.Service.TargetURL)
	}
	cfg.Service.TargetURL = envTarget
}

// ServiceFromYAML reads config content into the Service section the way the loader
// would, without touching the running process's configuration.
//
// It exists for the controller: ApplyCoreConfig holds the NEW config as bytes and has
// to know which upstreams it permits before it writes the file, because the RTMR3
// record has to be in place before the broker restarts onto it. GetConfig cannot
// answer that — it is a once.Do singleton over the file on disk, which is still the
// old one.
//
// # Why this is faithful for Service, and only for Service
//
// The loader's pipeline is decodeConfig, then migrateDeprecated, then the
// TARGET_URL and DATABASE_DSN precedences. Of those, migrateDeprecated touches
// Interval, RevenueTransfer, LoRA, Async, ProviderHttp, Database, Event, ZK and
// Network — and no Service field; GetConfig's defaults likewise set none. So for
// Service, decoding into a zero Config and applying the same TARGET_URL
// precedence is what the loader does, not an approximation of it.
//
// That is why this returns *Service rather than *Config. A *Config from here would be
// missing every default and every migration, and a caller reaching for another section
// would get a value the running process does not have.
//
// Decoded exactly as the loader decodes (decodeConfig): content the broker refuses is
// refused here too, and a key the broker would ignore is ignored here too, or the
// controller would derive a set from content the broker reads differently.
func ServiceFromYAML(data []byte) (*Service, error) {
	var cfg Config
	if _, err := decodeConfig(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config content: %w", err)
	}
	applyTargetURLEnv(&cfg)
	return &cfg.Service, nil
}

// databaseDSNEnvVar overrides the database connection string from the compose file, for
// the same reason TARGET_URL exists: it decides where unsealed request and response
// bodies are written, so a verifier has to be able to read it from an attested source.
const databaseDSNEnvVar = "DATABASE_DSN"

// MainConfigPath is the main config file the process loads: CONFIG_FILE, or the default.
func MainConfigPath() string {
	if envPath := os.Getenv("CONFIG_FILE"); envPath != "" {
		return envPath
	}
	return "/etc/config/config.yaml"
}

func loadConfig(cfg *Config) error {
	configPath := MainConfigPath()

	// Always set ConfigFile so Controller knows the path
	cfg.Controller.ConfigFile = configPath

	data, missing, err := config.ReadConfigFile(configPath)
	if err != nil {
		return err
	}
	if missing {
		return nil
	}

	// The overlay (overlay.go) is merged before anything reads the content, so every
	// check below judges the config the process will actually run. A refused overlay is
	// fatal rather than skipped: running without it would silently revert a price or a
	// limit the operator set.
	overlay, err := readOverlay()
	if err != nil {
		return err
	}
	if overlay != nil {
		merged, keys, err := ApplyOverlay(data, overlay)
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			log.Printf("[CONFIG-OVERLAY] %s sets %s", os.Getenv(OverlayFileEnvVar), strings.Join(keys, ", "))
		}
		data = merged
	}

	// Two-phase parse: the raw map lets migration logic detect which keys
	// the user actually wrote (vs. which came from struct defaults). See
	// migrateDeprecated.
	raw := config.RawYAMLKeys(data)

	ignored, err := decodeConfig(data, cfg)
	if err != nil {
		return err
	}
	for _, k := range ignored {
		log.Printf("[CONFIG-IGNORED] unknown key %s: this broker version does not read it, so the setting has no effect (a typo, or a key for a newer broker)", k)
	}

	return applyAndValidate(cfg, raw)
}

// unknownFieldRe matches the one kind of yaml.v2 strict-mode error decodeConfig
// tolerates: a key with no field behind it.
var unknownFieldRe = regexp.MustCompile(`^line (\d+): field (.+) not found in type (.+)$`)

// decodeConfig unmarshals config content, ignoring keys this broker version has
// no field for and returning them, while still refusing every other problem
// strict decoding catches (a wrong type, a duplicate known key, malformed YAML).
// An unknown key is ignored however many times it appears.
//
// Why not strict: the controller validates a pushed config with the broker code
// compiled into ITS image, and after a reboot the broker runs the image pinned in
// the compose file — both can be older than the config. Strict decoding turned
// every new config key into a hard failure there: the controller refused the
// push, and a broker that fell back to an older image refused to start, so adding
// a key meant a full CVM redeploy first. Ignoring the key instead means an older
// binary simply lacks the feature, and a newer one (hot-switched by digest, or
// the next redeploy) picks it up.
//
// The cost is that a misspelled key is ignored rather than refused. It is not
// silent: loadConfig logs every ignored key, and the controller returns them in
// its PUT /v1/config/core response. Keys under the controller section are the
// exception and are still refused (see controllerSectionTypes).
func decodeConfig(data []byte, out interface{}) (ignored []IgnoredKey, err error) {
	err = yaml.UnmarshalStrict(data, out)
	if err == nil {
		return nil, nil
	}
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return nil, err
	}
	var rest []string
	for _, msg := range te.Errors {
		if m := unknownFieldRe.FindStringSubmatch(msg); m != nil {
			if controllerSectionTypes[m[3]] {
				rest = append(rest, msg+" (the controller section is still decoded strictly: only a redeploy updates the controller, so an unknown key there can only be a typo, and some of its settings fail open when dropped)")
				continue
			}
			line, _ := strconv.Atoi(m[1])
			ignored = append(ignored, IgnoredKey{Key: m[2], In: m[3], Line: line})
			continue
		}
		rest = append(rest, msg)
	}
	if len(rest) > 0 {
		return nil, &yaml.TypeError{Errors: rest}
	}
	// Only unknown keys were wrong. yaml.v2 records type errors and keeps decoding
	// (errors that abort decoding are never a TypeError), so out already holds every
	// known field.
	return ignored, nil
}

// controllerSectionTypes are the Go types of the mappings under the controller
// section, where decodeConfig keeps refusing unknown keys. Tolerating them there buys
// nothing — the controller is only ever updated by a redeploy, never ahead of its
// config — and costs something, because several of its settings fail open when a
// typo drops them (an empty allowedIPs admits every address; a dropped
// recordUpstreamSet stops recording the upstream set).
//
// Only types that appear nowhere else: yaml.v2 names the Go type in its error, not
// the path, so a type shared with another section (LoggerConfig is both
// controller.logger and the top-level logger) would make that section strict too.
var controllerSectionTypes = func() map[string]bool {
	under := structTypesUnder(reflect.TypeOf(ControllerConfig{}))
	elsewhere := map[string]bool{}
	top := reflect.TypeOf(Config{})
	for i := 0; i < top.NumField(); i++ {
		if top.Field(i).Name == "Controller" {
			continue
		}
		for t := range structTypesUnder(top.Field(i).Type) {
			elsewhere[t] = true
		}
	}
	for t := range elsewhere {
		delete(under, t)
	}
	return under
}()

// structTypesUnder returns the String() of t and of every struct type reachable
// from its fields, through pointers, slices, arrays and maps — the names yaml.v2
// puts in "field X not found in type T".
func structTypesUnder(t reflect.Type) map[string]bool {
	seen := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t.String()] {
			return
		}
		seen[t.String()] = true
		for i := 0; i < t.NumField(); i++ {
			walk(t.Field(i).Type)
		}
	}
	walk(t)
	return seen
}

// IgnoredKey is a config key this broker version has no field for.
type IgnoredKey struct {
	Key string // the key as written
	// In is the Go type of the mapping the key sits in. It identifies where the key
	// is (two sections may each carry an unknown "foo"); it is not meant for display,
	// since an anonymous section struct prints as its whole literal.
	In   string
	Line int
}

// String is the display form, e.g. "futureFeature" (line 12).
func (k IgnoredKey) String() string {
	return fmt.Sprintf("%q (line %d)", k.Key, k.Line)
}

// IgnoredConfigKeys lists the keys in content that this broker version would
// ignore. It returns the decode error for content that would not load at all.
// Used by the controller to report ignored keys back to whoever pushed the config.
func IgnoredConfigKeys(data []byte) ([]IgnoredKey, error) {
	return decodeConfig(data, defaultConfig())
}

// applyPrimaryEnvOverrides applies the compose-file overrides that name the
// primary instance's upstream and database.
func applyPrimaryEnvOverrides(cfg *Config) error {
	// TARGET_URL takes precedence over the file, so that the deployment can put this
	// value where a verifier can read it.
	//
	// It decides where a request goes after the broker unseals it, so a user checking
	// a deployment has to be able to read it — which means it has to sit inside what
	// compose_hash covers. The config file does not: it arrives as an encrypted
	// environment variable and an init container writes it into a volume, so the
	// measured text holds BROKER_CONFIG=${BROKER_CONFIG:-} and never the content.
	//
	// **Only a literal value in the compose is measured.** compose_hash is
	// sha256(app-compose.json), whose docker_compose_file field is the compose text as
	// submitted, so `- TARGET_URL=http://0gm-sglang:8000/v1` is covered while
	// `- TARGET_URL=${TARGET_URL}` covers the reference and leaves the value in the
	// same unmeasured channel the config file uses. Writing the reference form gains
	// nothing at all.
	//
	// This process cannot tell those apart — inside the container both arrive as an
	// expanded string — so nothing here claims the value is attested. That check
	// belongs to the reader, against app_compose; doc/attestation-trust-chain.md says
	// to look for the literal.
	//
	// Precedence rather than fallback: if the file could override it, the half a user
	// cannot verify would decide, which is the whole point of moving the value.
	applyTargetURLEnv(cfg)

	// DATABASE_DSN, for the same reason and with the same precedence.
	//
	// async_job persists RequestBody and ResponseBody as mediumblobs, so this string
	// decides where unsealed plaintext is written. compose_hash covers the config file
	// only as a reference (BROKER_CONFIG=${BROKER_CONFIG:-}), so with the DSN left there
	// a verifier can confirm the compose declares an in-CVM mysql service and still not
	// confirm the broker connects to it — point it at an external host and the plaintext
	// leaves the enclave while every attestation artifact stays identical.
	//
	// As with TARGET_URL, only a literal in the compose is measured: `- DATABASE_DSN=...`
	// is covered, `- DATABASE_DSN=${DATABASE_DSN}` puts the value back in the same
	// unmeasured channel. This process cannot tell the two apart, so nothing here claims
	// the value is attested; that check belongs to the reader, against app_compose.
	if envDSN := strings.TrimSpace(os.Getenv(databaseDSNEnvVar)); envDSN != "" {
		if prior := cfg.Database.DSN; prior != "" && prior != envDSN {
			log.Printf("[CONFIG] %s takes precedence over database.dsn from the config file", databaseDSNEnvVar)
		} else if cfg.Database.Provider != "" {
			log.Printf("[CONFIG] %s takes precedence over the legacy database.provider from the config file", databaseDSNEnvVar)
		}
		cfg.Database.DSN = envDSN
		// Cleared so the deprecation migration cannot copy the file's value back over
		// the attested one; migrateDeprecated runs before this and prefers DSN, but a
		// stale Provider left behind reads like a second answer.
		cfg.Database.Provider = ""
	}

	applySecretEnv(cfg)
	return nil
}

// Secrets read straight from the environment, so a deployment can put the whole config
// file in the compose as a literal (measured by compose_hash) and keep only these two
// values in the encrypted env.
//
// Before this the secrets reached the file by textual substitution: an init container
// decoded BROKER_CONFIG and ran sed over ${PRIVATE_KEY} placeholders. The substituted
// value is not measured, and a value carrying a newline (sed turns \n in the replacement
// into one) can add any key to the file — a frozen targetUrl included. Assigned to one
// field here, a value is only ever that field. New names, so a deployment that already
// passes PRIVATE_KEY to the broker for some other reason is not silently changed.
const (
	providerPrivateKeyEnvVar = "ZG_PROVIDER_PRIVATE_KEY"
	coinGeckoAPIKeyEnvVar    = "ZG_COINGECKO_API_KEY"
)

func applySecretEnv(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv(providerPrivateKeyEnvVar)); v != "" {
		if len(cfg.Network.PrivateKeys) > 0 {
			log.Printf("[CONFIG] %s takes precedence over network.privateKeys from the config file", providerPrivateKeyEnvVar)
		}
		cfg.Network.PrivateKeys = []string{v}
	}
	if v := strings.TrimSpace(os.Getenv(coinGeckoAPIKeyEnvVar)); v != "" {
		if cfg.PriceFeed.CoinGeckoAPIKey != "" {
			log.Printf("[CONFIG] %s takes precedence over priceFeed.coinGeckoApiKey from the config file", coinGeckoAPIKeyEnvVar)
		}
		cfg.PriceFeed.CoinGeckoAPIKey = v
	}
}

// applyAndValidate is everything loadConfig does after the bytes are parsed: the
// deprecation migration, the environment overrides, every default, and every validation
// rule.
//
// It exists as its own function for one reason: PUT /v1/config/core has to be able to
// refuse a config the broker could not load. Measured on a live deployment — a config
// with service.modelPricing and no providerType passed the endpoint's YAML-syntax check,
// so the change was recorded in RTMR3, the signing key rotated, the file was written and
// the broker was restarted into a crash loop, and the endpoint answered 200. The ledger,
// the key and the on-chain acknowledgement were then describing three different states.
//
// Hand-picking a subset of the rules for the controller to check would drift from what
// the broker enforces, so both callers run this.
func applyAndValidate(cfg *Config, raw map[string]interface{}) error {
	return applyAndValidateWith(cfg, raw, applyPrimaryEnvOverrides)
}

// applyAndValidateWith is applyAndValidate with the environment overrides
// supplied by the caller: the primary instance's are applyPrimaryEnvOverrides,
// an extra instance's are in LoadInstanceConfig. They run after the deprecation
// migration and before validation, which is where the primary's always ran.
func applyAndValidateWith(cfg *Config, raw map[string]interface{}, overrides func(*Config) error) error {
	if err := migrateDeprecated(cfg, raw); err != nil {
		return err
	}

	if err := overrides(cfg); err != nil {
		return err
	}

	if cfg.Service.ModelInfo != nil {
		if err := cfg.Service.ModelInfo.Validate(cfg.Service.Type); err != nil {
			return fmt.Errorf("invalid config: %w", err)
		}
	}

	if cfg.Service.CanonicalID != "" && !validCanonicalID.MatchString(cfg.Service.CanonicalID) {
		return fmt.Errorf("invalid config: service.canonicalId %q must be bare lowercase (letters, digits, '-', '.'); namespaced names like 'org/model' belong in service.model instead", cfg.Service.CanonicalID)
	}

	// service.upstreamModel / modelAliases / canonicalID are consumed only by
	// PrepareHTTPRequest's single-model rewrite path (proxy.go), which runs
	// exclusively on the chatbot JSON request path — setting any of them on an
	// embedding, decisions or tool service would silently no-op (no rewrite, no alias
	// acceptance, no canonical mapping) rather than producing the behavior an
	// operator configuring them would expect. Reject at load rather than let
	// a config that looks correct do nothing at request time. Scoped to
	// those three only: the other non-chatbot types (speech-to-text,
	// text-to-image, image-editing, video-generation) have this exact same
	// gap pre-existing this change, and retroactively tightening it for them
	// is out of scope here.
	if cfg.Service.Type == constant.ServiceTypeEmbedding || cfg.Service.Type == constant.ServiceTypeDecisions || cfg.Service.Type == constant.ServiceTypeTool {
		if cfg.Service.UpstreamModel != "" {
			return fmt.Errorf("invalid config: service.upstreamModel is only supported for service type '%s' (the body rewrite runs only on the JSON chatbot path), got '%s'", constant.ServiceTypeChatbot, cfg.Service.Type)
		}
		if len(cfg.Service.ModelAliases) > 0 {
			return fmt.Errorf("invalid config: service.modelAliases is only supported for service type '%s', got '%s'", constant.ServiceTypeChatbot, cfg.Service.Type)
		}
		if cfg.Service.CanonicalID != "" {
			return fmt.Errorf("invalid config: service.canonicalId is only supported for service type '%s', got '%s'", constant.ServiceTypeChatbot, cfg.Service.Type)
		}
	}

	// VideoPollConfig defaults, applied regardless of Enabled and regardless of whether the
	// caller pre-populated GetConfig()'s defaults (loadConfig is also exercised directly against
	// a bare zero-value Config by unit tests unrelated to video polling) — same
	// unset-field-gets-a-default pattern as the UserUsageStats/Reconciliation blocks above, so
	// the cross-field invariants below always see real values, never zero-value fields that
	// merely mean "caller didn't set this."
	if cfg.VideoPoll.MaxPollDuration == 0 {
		cfg.VideoPoll.MaxPollDuration = 20 * time.Minute
	}
	if cfg.VideoPoll.LeaseWindow == 0 {
		cfg.VideoPoll.LeaseWindow = 90 * time.Second
	}
	if cfg.VideoPoll.PollRequestTimeout == 0 {
		cfg.VideoPoll.PollRequestTimeout = 30 * time.Second
	}
	if cfg.VideoPoll.MaxConcurrentPolls == 0 {
		cfg.VideoPoll.MaxConcurrentPolls = 10
	}
	if cfg.VideoPoll.PollInterval == 0 {
		cfg.VideoPoll.PollInterval = 10 * time.Second
	}
	if cfg.VideoPoll.ScanInterval == 0 {
		cfg.VideoPoll.ScanInterval = 5 * time.Second
	}
	if cfg.VideoPoll.CleanupInterval == 0 {
		cfg.VideoPoll.CleanupInterval = 5 * time.Minute
	}

	// MaxPollDuration just needs to be positive (a sanity check, not a cross-field invariant —
	// see its doc comment for why it no longer needs to stay under
	// ZeroOutputRequestPruneThreshold). LeaseWindow must exceed PollRequestTimeout (see
	// LeaseWindow's doc comment) — this one IS a real cross-field invariant. Both refuse to
	// boot instead of a startup-time footgun an operator is likely to overlook, matching this
	// function's existing token-billed-STT gate above.
	//
	// Enforced unconditionally, NOT gated on cfg.VideoPoll.Enabled: deferVideoBillingToPoll
	// (video.go) uses MaxPollDuration/LeaseWindow to compute a VideoPollJob's ExpiresAt
	// regardless of whether the scheduler is currently running, so a disabled scheduler with an
	// out-of-range value would let an unvalidated ExpiresAt slip through and only bite later,
	// once the scheduler is re-enabled.
	if cfg.VideoPoll.MaxPollDuration <= 0 {
		return fmt.Errorf("invalid config: videoPoll.maxPollDuration (%v) must be positive", cfg.VideoPoll.MaxPollDuration)
	}
	if cfg.VideoPoll.LeaseWindow <= cfg.VideoPoll.PollRequestTimeout {
		return fmt.Errorf(
			"invalid config: videoPoll.leaseWindow (%v) must be greater than videoPoll.pollRequestTimeout (%v) — "+
				"otherwise an ordinary slow (not crashed) poll response can let a second worker reclaim and re-poll "+
				"the same job while the first is still finishing, wasting a duplicate provider round-trip",
			cfg.VideoPoll.LeaseWindow, cfg.VideoPoll.PollRequestTimeout,
		)
	}
	// ScanInterval/CleanupInterval feed time.NewTicker directly (video_poll.go's
	// runVideoPollScanner/runVideoPollCleanup), which panics on a non-positive duration — in an
	// unrecovered background goroutine, that crashes the whole broker process, not just the
	// video-poll feature. MaxConcurrentPolls feeds a GORM Limit(n): n==0 stalls the scheduler
	// (claims nothing, forever), and n<0 removes the LIMIT clause entirely, defeating the
	// documented bounded-concurrency guarantee. PollInterval reaching zero would busy-loop
	// rescheduling. All four must be positive for the same "refuse to boot" reason as above.
	if cfg.VideoPoll.MaxConcurrentPolls <= 0 {
		return fmt.Errorf("invalid config: videoPoll.maxConcurrentPolls (%d) must be positive", cfg.VideoPoll.MaxConcurrentPolls)
	}
	if cfg.VideoPoll.PollInterval <= 0 {
		return fmt.Errorf("invalid config: videoPoll.pollInterval (%v) must be positive", cfg.VideoPoll.PollInterval)
	}
	if cfg.VideoPoll.ScanInterval <= 0 {
		return fmt.Errorf("invalid config: videoPoll.scanInterval (%v) must be positive", cfg.VideoPoll.ScanInterval)
	}
	if cfg.VideoPoll.CleanupInterval <= 0 {
		return fmt.Errorf("invalid config: videoPoll.cleanupInterval (%v) must be positive", cfg.VideoPoll.CleanupInterval)
	}

	if err := validateOverloadGuard(&cfg.OverloadGuard, &cfg.Service); err != nil {
		return err
	}

	// Token-billed STT startup gate. Until #530 lands a per-row billing-unit
	// discriminator, deploying a known token-billed STT model without
	// explicit operator opt-in would silently mix seconds (whisper) and
	// tokens (gpt-4o-transcribe) under the same analytics aggregates. Refuse
	// to boot rather than emit a per-request warning that operators are
	// likely to overlook in production logs.
	if cfg.Service.Type == constant.ServiceTypeSpeechToText && !cfg.AllowTokenBilledSpeechToText {
		if model := tokenBilledSTTCanonicalName(&cfg.Service); model != "" {
			return fmt.Errorf(
				"invalid config: service.type=%q is registered against token-billed model %q but cfg.allowTokenBilledSpeechToText is false. "+
					"Token-billed STT (gpt-4o-transcribe family) is gated until #530 lands a per-row billing-unit discriminator — "+
					"set allowTokenBilledSpeechToText: true to acknowledge the analytics trade-off and proceed",
				cfg.Service.Type, model,
			)
		}
	}

	// Normalize and validate provider type
	if cfg.Service.ProviderType == "" {
		cfg.Service.ProviderType = constant.ProviderTypeDecentralized
	}
	if cfg.Service.ProviderType != constant.ProviderTypeDecentralized &&
		cfg.Service.ProviderType != constant.ProviderTypeCentralized &&
		cfg.Service.ProviderType != constant.ProviderTypeStandard &&
		cfg.Service.ProviderType != constant.ProviderTypeSPML {
		return fmt.Errorf("invalid config: service.providerType must be '%s', '%s', '%s', or '%s', got '%s'", constant.ProviderTypeDecentralized, constant.ProviderTypeCentralized, constant.ProviderTypeStandard, constant.ProviderTypeSPML, cfg.Service.ProviderType)
	}
	if err := validateSPMLService(cfg); err != nil {
		return err
	}
	if cfg.Service.ProviderType == constant.ProviderTypeCentralized {
		if cfg.Service.ProviderIdentity == "" {
			return fmt.Errorf("invalid config: service.providerIdentity is required when providerType is 'centralized'")
		}
		if err := normalizeProviderIdentity(&cfg.Service.ProviderIdentity); err != nil {
			return err
		}
		// Centralized providers always behave as TargetSeparated (shared external backend)
		cfg.Service.TargetSeparated = true
		// Require HTTPS for centralized providers — routing proof relies on
		// resp.TLS which is only populated for HTTPS connections.
		// Waived under targetTLSProxy: the target is then an in-enclave shim that made
		// the vendor TLS connection itself and reports its fingerprint back on a
		// header, so the proof has TLS evidence even though this hop doesn't.
		if !cfg.Service.TargetTLSProxy && cfg.Service.TargetURL != "" && !strings.HasPrefix(strings.ToLower(cfg.Service.TargetURL), "https://") {
			return fmt.Errorf("invalid config: service.targetUrl must use HTTPS for centralized providers (routing proof requires TLS), got '%s' — set service.targetTLSProxy: true if this target is a protocol-translation sidecar inside this broker's own TEE", cfg.Service.TargetURL)
		}
	}
	if cfg.Service.ProviderType == constant.ProviderTypeStandard {
		// Unlike centralized, providerIdentity is OPTIONAL here, not required —
		// and setting it does NOT publish it. A standard provider still hides its
		// upstream from every EXTERNAL surface (GET /v1/models, on-chain
		// additionalInfo, the TEE-signed routing proof) — those are gated on
		// IsCentralized(), not on providerIdentity being empty, so they stay hidden
		// regardless. What setting it DOES do is flow into internal-only
		// bookkeeping that has no external gate: reconciliation's per-upstream
		// usage rollup (Ctrl.recordWhitelistedUsage) and the per-request Upstream
		// tag used for cost reconciliation (proxy.go), both of which fall back to
		// "self" when this is empty — indistinguishable from every OTHER standard
		// deployment. An operator running several standard providers behind
		// different real upstreams can set this to tell their own reconciliation
		// data apart, without it ever reaching a client or the chain.
		if cfg.Service.ProviderIdentity != "" {
			if err := normalizeProviderIdentity(&cfg.Service.ProviderIdentity); err != nil {
				return err
			}
		}
		// A standard provider forwards to an external upstream and never signs, so it
		// always behaves as TargetSeparated (no broker signature, no ZG-Res-Key).
		cfg.Service.TargetSeparated = true
		// TargetSeparated is forced on, which would otherwise publish a
		// TargetTeeAddress on-chain (see buildAdditionalInfo). A standard provider has
		// no upstream TEE, so force it empty rather than leak a stale/misleading TEE
		// address for a non-verifiable service.
		cfg.Service.TargetTeeAddress = ""
		// The upstream must be configured explicitly — a standard provider has no
		// co-located model and no known default base URL.
		if cfg.Service.TargetURL == "" {
			return fmt.Errorf("invalid config: service.targetUrl is required when providerType is 'standard'")
		}
		// Standard is non-verifiable by construction. Force the "standard" marker so
		// the on-chain verifiability can never claim a TEE mode (which would make
		// clients attempt a verification the broker never backs). Reject any
		// operator-supplied value other than the standard marker rather than
		// silently overwriting it.
		if cfg.Service.Verifiability != "" && cfg.Service.Verifiability != constant.VerifiabilityStandard {
			return fmt.Errorf("invalid config: service.verifiability must be empty or '%s' when providerType is 'standard', got '%s'", constant.VerifiabilityStandard, cfg.Service.Verifiability)
		}
		cfg.Service.Verifiability = constant.VerifiabilityStandard

		// Upstream-hiding is complete for chatbot / speech-to-text / image responses
		// (leak headers + leak-key body fields are stripped, and image assets are
		// broker-served). Video is the exception: the broker does not proxy video
		// bytes, so if the upstream returns the finished asset as a DIRECT URL in the
		// response body (e.g. {"output":{"video_url":"https://<upstream-host>/..."}}),
		// that host reaches the client — leak-key stripping does not rewrite URL
		// values. Upstreams that expose the asset via the OpenAI GET /videos/{id}/content
		// pattern (which the broker proxies) do not leak. Warn so the operator makes a
		// conscious choice. (stdlib log: the structured logger isn't up at config load.)
		if cfg.Service.Type == constant.ServiceTypeVideoGeneration {
			log.Printf("[CONFIG] providerType 'standard' with type 'video-generation': the upstream is fully hidden only when it returns the asset via GET /videos/{id}/content (broker-proxied). An upstream that returns a direct asset URL in the response body will expose that URL's host to clients — the broker does not proxy video bytes or rewrite URL values.")
		}
	}

	// targetTLSProxy only means anything to the centralized routing proof. On any
	// other provider type nothing reads the header, so an operator who set it is
	// working from a wrong mental model (most likely expecting verification they
	// are not getting) — say so at load instead of booting a service that silently
	// ignores it.
	if cfg.Service.TargetTLSProxy && cfg.Service.ProviderType != constant.ProviderTypeCentralized {
		return fmt.Errorf("invalid config: service.targetTLSProxy is only supported when providerType is '%s' (it feeds the centralized routing proof), got '%s'", constant.ProviderTypeCentralized, cfg.Service.ProviderType)
	}
	if err := validateMonitor(cfg); err != nil {
		return err
	}
	if cfg.Service.TargetTLSProxy {
		if err := validateInEnclaveTarget(cfg.Service.TargetURL); err != nil {
			return err
		}
		// Restricted to the one modality whose response path is actually wired for
		// it. targetTLSProxy makes "a 200 with no usable fingerprint" a routine
		// outcome, and only video-generation decides whether to advertise ZG-Res-Key
		// from whether the proof can actually be produced (the `signs` predicate in
		// ctrl/video.go). Chatbot / image / speech still advertise it whenever the
		// provider is centralized — harmless while a direct HTTPS hop guarantees
		// resp.TLS, but under this flag it would hand clients a lookup handle that
		// only 404s. Fail closed here rather than ship that; when a non-video shim
		// lands, wire its modality's advertise predicate first, then widen this.
		if cfg.Service.Type != constant.ServiceTypeVideoGeneration {
			return fmt.Errorf("invalid config: service.targetTLSProxy is currently supported only for service type '%s' (the only modality whose signature advertisement is gated on the proof actually being producible), got '%s'", constant.ServiceTypeVideoGeneration, cfg.Service.Type)
		}
		// Required, not optional: without it the routing proof carries a certificate
		// fingerprint and GET /v1/models offers no host to check it against, which
		// makes the proof unfalsifiable in practice — the opposite of the point.
		if cfg.Service.UpstreamDomain == "" {
			return fmt.Errorf("invalid config: service.upstreamDomain is required when service.targetTLSProxy is set — targetUrl is then an in-CVM container name, so clients need the vendor FQDN (e.g. 'api.minimax.io') to fetch the certificate the routing proof's fingerprint is compared against")
		}
		if err := validateUpstreamDomain(cfg.Service.UpstreamDomain); err != nil {
			return err
		}
		cfg.Service.UpstreamDomain = strings.ToLower(strings.TrimSpace(cfg.Service.UpstreamDomain))
	}
	// Meaningless without the flag: serving_domain is derived from targetUrl on every
	// other deployment, and that IS the vendor host there. Setting this alongside a
	// direct connection would publish a domain the broker does not actually dial.
	if cfg.Service.UpstreamDomain != "" && !cfg.Service.TargetTLSProxy {
		return fmt.Errorf("invalid config: service.upstreamDomain is only supported alongside service.targetTLSProxy (without it, serving_domain is derived from targetUrl, which already names the upstream)")
	}

	// Body-field injection is only applied for the chatbot service type (see
	// ctrl.InjectBodyFields). Reject it elsewhere, reject broker-critical keys,
	// and normalize, so any misconfiguration surfaces at load instead of silently
	// doing nothing (or failing every request).
	if len(cfg.Service.InjectBodyFields) > 0 {
		if cfg.Service.Type != constant.ServiceTypeChatbot {
			return fmt.Errorf("invalid config: service.injectBodyFields is only supported for service type '%s', got '%s'", constant.ServiceTypeChatbot, cfg.Service.Type)
		}
		normalized, err := normalizeInjectBodyFields("service.injectBodyFields", cfg.Service.InjectBodyFields)
		if err != nil {
			return err
		}
		cfg.Service.InjectBodyFields = normalized
	}

	// Body-field stripping mirrors injection: only meaningful on the chatbot
	// forward path, rejects broker-critical keys, and is normalized (trim/dedup) at
	// load so a misconfiguration surfaces here rather than silently doing nothing.
	if len(cfg.Service.StripBodyFields) > 0 {
		if cfg.Service.Type != constant.ServiceTypeChatbot {
			return fmt.Errorf("invalid config: service.stripBodyFields is only supported for service type '%s', got '%s'", constant.ServiceTypeChatbot, cfg.Service.Type)
		}
		normalized, err := normalizeStripBodyFields("service.stripBodyFields", cfg.Service.StripBodyFields)
		if err != nil {
			return err
		}
		cfg.Service.StripBodyFields = normalized
	}

	if cfg.Service.RequestProfile != "" {
		if err := validateRequestProfile("service.requestProfile", cfg.Service.RequestProfile, cfg.Service.Type); err != nil {
			return err
		}
	}

	// The output-token clamp runs on the chatbot forward path only (see
	// ctrl.normalizeParams), so setting it on another modality would silently
	// do nothing. Reject it at load for the same reason the two above are
	// rejected.
	if cfg.Service.EnforceMaxCompletionTokens {
		if cfg.Service.Type != constant.ServiceTypeChatbot {
			return fmt.Errorf("invalid config: service.enforceMaxCompletionTokens is only supported for service type '%s', got '%s'", constant.ServiceTypeChatbot, cfg.Service.Type)
		}
		// The clamp writes an output cap into requests that carry none, and the
		// spelling it must use is upstream-specific: OpenAI's reasoning models
		// answer max_tokens with a 400 telling you to send max_completion_tokens.
		// ctrl.injectionKey reads supportedParameters to choose, so without that
		// declaration the choice is a guess — and a wrong guess fails EVERY
		// capless request on the service, which is exactly the population this
		// flag acts on. Refuse at load rather than at runtime.
		// Two later passes can undo this clamp, and both are configured at two
		// levels (service and per pricing entry, unioned at request time). Check
		// all four, not just the one: a per-entry setting is exactly how an
		// operator works around a single upstream, so it is the likelier half.
		//
		// stripBodyFields removes the cap this pass just set — the flag becomes a
		// silent no-op. injectBodyFields is worse: it is server-config-wins, so it
		// overwrites the clamped value and can RAISE the cap above the advertised
		// maximum, breaking the one promise this pass makes.
		if err := cfg.Service.checkNoCapOverrides(); err != nil {
			return err
		}
		for _, mi := range cfg.Service.allModelInfos() {
			// The clamp is a no-op without a positive advertised maximum — there is
			// nothing to clamp to. Silently doing nothing is the failure mode every
			// other check here exists to prevent, so it fails at load too.
			if mi.MaxCompletionTokens <= 0 {
				return fmt.Errorf("invalid config: service.enforceMaxCompletionTokens requires every servable model to declare a positive modelInfo.maxCompletionTokens; without one the clamp has nothing to enforce and silently does nothing")
			}
			if containsString(mi.SupportedParameters, maxTokensParam) ||
				containsString(mi.SupportedParameters, maxCompletionTokensParam) {
				continue
			}
			return fmt.Errorf("invalid config: service.enforceMaxCompletionTokens requires modelInfo.supportedParameters to declare %q or %q so the injected output cap uses a spelling the upstream accepts", maxTokensParam, maxCompletionTokensParam)
		}
	}

	// Provider display metadata (applies to any provider type). Both are optional.
	cfg.Service.ProviderName = strings.TrimSpace(cfg.Service.ProviderName)
	if cfg.Service.ProviderCountry != "" {
		cfg.Service.ProviderCountry = strings.ToUpper(strings.TrimSpace(cfg.Service.ProviderCountry))
		if !validProviderCountry.MatchString(cfg.Service.ProviderCountry) {
			return fmt.Errorf("invalid config: service.providerCountry must be a two-letter ISO 3166-1 alpha-2 code (e.g., 'US', 'CN'), got '%s'", cfg.Service.ProviderCountry)
		}
	}

	// Normalize and validate price denomination / priceFeed configuration.
	if cfg.Service.PriceDenomination == "" {
		cfg.Service.PriceDenomination = constant.PriceDenominationNative
	}
	cfg.Service.PriceDenomination = strings.ToUpper(cfg.Service.PriceDenomination)
	// Image generation / editing bill per image, so under USD denomination they
	// use service.outputPriceUSDPerImage instead of the per-1M-token fields.
	isImageType := cfg.Service.Type == constant.ServiceTypeTextToImage ||
		cfg.Service.Type == constant.ServiceTypeImageEditing
	// Video generation bills per effective output second. A single-model video
	// service (no modelPricing) uses service.outputPriceUSDPerSecond instead of
	// the per-1M-token fields; a multi-model video service carries the USD price
	// per entry instead (see the multiModelUSD branch below).
	isVideoType := cfg.Service.Type == constant.ServiceTypeVideoGeneration
	// Embedding bills PromptTokens × InputPrice only (updateEmbeddingWithUsage
	// has no completion/output side), so — like the image/video branches below —
	// it gets its own carve-out rather than falling into the generic "both
	// required" branch, which would force an operator to invent a meaningless
	// output price for a dimension that is never billed (and that value would
	// otherwise be published on-chain by the price processor).
	isEmbeddingType := cfg.Service.Type == constant.ServiceTypeEmbedding
	// Decisions is priced on both sides by handleDecisionsResponse, but the
	// router (0g-router DecisionsHandler) charges the user nothing for the
	// output side — it cannot, its pricing layer reads a "0" completion price
	// as absent. A non-zero output price here would therefore settle
	// output_tokens × outputPrice against the router that it never collected.
	// Refuse it at load, in either denomination, until the router can bill it;
	// the only decisions model today (Jev) prices output at 0 anyway.
	if cfg.Service.Type == constant.ServiceTypeDecisions {
		if !isZeroOrEmptyPrice(cfg.Service.OutputPrice) || !isZeroOrEmptyPrice(cfg.Service.OutputPriceUSDPerMillionTokens) {
			return fmt.Errorf("invalid config: service.outputPrice / service.outputPriceUSDPerMillionTokens must be 0 for service type '%s' (the router bills decisions on input only; a non-zero output price would settle what the user was never charged)", constant.ServiceTypeDecisions)
		}
	}
	if cfg.Service.Type == constant.ServiceTypeTool {
		if err := validateToolService(&cfg.Service); err != nil {
			return err
		}
		// The broker serves a tool only to the whitelist (the router), so without
		// one it would refuse every call. ctrl.New skips an entry that is not an
		// address, so an entry only counts here if it is one.
		if !cfg.Whitelist.Enabled || !slices.ContainsFunc(cfg.Whitelist.UserAddresses, isWhitelistAddress) {
			return fmt.Errorf("invalid config: service type '%s' requires whitelist.enabled with the router's address in whitelist.userAddresses (a tool service serves only whitelisted callers)", constant.ServiceTypeTool)
		}
	}
	multiModelUSD := len(cfg.Service.ModelPricing) > 0
	switch cfg.Service.PriceDenomination {
	case constant.PriceDenominationNative:
		if cfg.Service.InputPriceUSDPerMillionTokens != "" || cfg.Service.OutputPriceUSDPerMillionTokens != "" {
			return fmt.Errorf("invalid config: service.inputPriceUSDPerMillionTokens / service.outputPriceUSDPerMillionTokens must be empty when priceDenomination is '%s'", constant.PriceDenominationNative)
		}
		if cfg.Service.OutputPriceUSDPerImage != "" {
			return fmt.Errorf("invalid config: service.outputPriceUSDPerImage is only valid when priceDenomination is '%s'", constant.PriceDenominationUSD)
		}
		if cfg.Service.OutputPriceUSDPerSecond != "" {
			return fmt.Errorf("invalid config: service.outputPriceUSDPerSecond is only valid when priceDenomination is '%s'", constant.PriceDenominationUSD)
		}
	case constant.PriceDenominationUSD:
		if cfg.Service.InputPrice != "" || cfg.Service.OutputPrice != "" {
			return fmt.Errorf("invalid config: service.inputPrice / service.outputPrice must be empty when priceDenomination is '%s' (use the USD fields)", constant.PriceDenominationUSD)
		}
		if isImageType {
			if cfg.Service.OutputPriceUSDPerSecond != "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerSecond is only valid for service type '%s', got '%s'", constant.ServiceTypeVideoGeneration, cfg.Service.Type)
			}
			// USD image service: outputPriceUSDPerImage is mandatory; the per-1M-token
			// fields are forbidden (image bills per image, not per token).
			if cfg.Service.InputPriceUSDPerMillionTokens != "" || cfg.Service.OutputPriceUSDPerMillionTokens != "" {
				return fmt.Errorf("invalid config: service.inputPriceUSDPerMillionTokens / service.outputPriceUSDPerMillionTokens must be empty for service type '%s' under USD denomination (use service.outputPriceUSDPerImage)", cfg.Service.Type)
			}
			if cfg.Service.OutputPriceUSDPerImage == "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerImage is required for service type '%s' when priceDenomination is '%s'", cfg.Service.Type, constant.PriceDenominationUSD)
			}
			normalized, err := normalizeUSDPerUnitPrice("service.outputPriceUSDPerImage", cfg.Service.OutputPriceUSDPerImage)
			if err != nil {
				return err
			}
			cfg.Service.OutputPriceUSDPerMillionTokens = normalized
			cfg.Service.InputPriceUSDPerMillionTokens = "0"
		} else if isVideoType && !multiModelUSD {
			// USD single-model video service: outputPriceUSDPerSecond is mandatory; the
			// per-1M-token and per-image fields are forbidden (video bills per effective
			// output second, not per token or per image).
			if cfg.Service.InputPriceUSDPerMillionTokens != "" || cfg.Service.OutputPriceUSDPerMillionTokens != "" {
				return fmt.Errorf("invalid config: service.inputPriceUSDPerMillionTokens / service.outputPriceUSDPerMillionTokens must be empty for service type '%s' under USD denomination (use service.outputPriceUSDPerSecond)", cfg.Service.Type)
			}
			if cfg.Service.OutputPriceUSDPerImage != "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerImage is only valid for image service types ('%s' / '%s'), got '%s'", constant.ServiceTypeTextToImage, constant.ServiceTypeImageEditing, cfg.Service.Type)
			}
			if cfg.Service.OutputPriceUSDPerSecond == "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerSecond is required for service type '%s' when priceDenomination is '%s' and no modelPricing is configured", cfg.Service.Type, constant.PriceDenominationUSD)
			}
			normalized, err := normalizeUSDPerUnitPrice("service.outputPriceUSDPerSecond", cfg.Service.OutputPriceUSDPerSecond)
			if err != nil {
				return err
			}
			cfg.Service.OutputPriceUSDPerMillionTokens = normalized
			cfg.Service.InputPriceUSDPerMillionTokens = "0"
		} else if isEmbeddingType && !multiModelUSD {
			// USD embedding service: inputPriceUSDPerMillionTokens is mandatory;
			// outputPriceUSDPerMillionTokens must stay empty (there is nothing to
			// price on the output side) and is normalized to "0" below, the same
			// way the image/video branches normalize their unused dimension.
			if cfg.Service.OutputPriceUSDPerImage != "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerImage is only valid for image service types ('%s' / '%s'), got '%s'", constant.ServiceTypeTextToImage, constant.ServiceTypeImageEditing, cfg.Service.Type)
			}
			if cfg.Service.OutputPriceUSDPerSecond != "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerSecond is only valid for service type '%s', got '%s'", constant.ServiceTypeVideoGeneration, cfg.Service.Type)
			}
			if cfg.Service.OutputPriceUSDPerMillionTokens != "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerMillionTokens must be empty for service type '%s' under USD denomination (embedding has no completion/output side to price)", cfg.Service.Type)
			}
			if cfg.Service.InputPriceUSDPerMillionTokens == "" {
				return fmt.Errorf("invalid config: service.inputPriceUSDPerMillionTokens is required for service type '%s' when priceDenomination is '%s'", cfg.Service.Type, constant.PriceDenominationUSD)
			}
			if err := validateUSDPriceString("service.inputPriceUSDPerMillionTokens", cfg.Service.InputPriceUSDPerMillionTokens); err != nil {
				return err
			}
			cfg.Service.OutputPriceUSDPerMillionTokens = "0"
		} else {
			if cfg.Service.OutputPriceUSDPerImage != "" {
				return fmt.Errorf("invalid config: service.outputPriceUSDPerImage is only valid for image service types ('%s' / '%s'), got '%s'", constant.ServiceTypeTextToImage, constant.ServiceTypeImageEditing, cfg.Service.Type)
			}
			if cfg.Service.OutputPriceUSDPerSecond != "" {
				// Reaching this branch with isVideoType true already implies
				// multiModelUSD (the isVideoType && !multiModelUSD case is peeled
				// off by the "else if" above), so it's the modelPricing conflict,
				// not a wrong-service-type error.
				if isVideoType {
					return fmt.Errorf("invalid config: service.outputPriceUSDPerSecond is not valid alongside service.modelPricing (per-model entries carry the USD price instead)")
				}
				return fmt.Errorf("invalid config: service.outputPriceUSDPerSecond is only valid for service type '%s', got '%s'", constant.ServiceTypeVideoGeneration, cfg.Service.Type)
			}
			// With multi-model pricing the per-model entries carry the USD prices and
			// the service-level USD fields are derived (max-over-models) later in this
			// function, so they may legitimately be empty here.
			if !multiModelUSD && (cfg.Service.InputPriceUSDPerMillionTokens == "" || cfg.Service.OutputPriceUSDPerMillionTokens == "") {
				return fmt.Errorf("invalid config: service.inputPriceUSDPerMillionTokens and service.outputPriceUSDPerMillionTokens are required when priceDenomination is '%s'", constant.PriceDenominationUSD)
			}
			if cfg.Service.InputPriceUSDPerMillionTokens != "" {
				if err := validateUSDPriceString("service.inputPriceUSDPerMillionTokens", cfg.Service.InputPriceUSDPerMillionTokens); err != nil {
					return err
				}
			}
			if cfg.Service.OutputPriceUSDPerMillionTokens != "" {
				if err := validateUSDPriceString("service.outputPriceUSDPerMillionTokens", cfg.Service.OutputPriceUSDPerMillionTokens); err != nil {
					return err
				}
			}
		}
		if err := validatePriceFeedConfig(&cfg.PriceFeed); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid config: service.priceDenomination must be '%s' or '%s', got '%s'", constant.PriceDenominationNative, constant.PriceDenominationUSD, cfg.Service.PriceDenomination)
	}

	// Validate tiered pricing configuration
	if cfg.TieredPricing.Enabled {
		if len(cfg.TieredPricing.Tiers) == 0 {
			return fmt.Errorf("invalid config: tieredPricing.tiers must not be empty when tieredPricing is enabled")
		}
		if err := validatePricingTiers("tieredPricing.tiers", cfg.TieredPricing.Tiers); err != nil {
			return err
		}
	}

	// Service-level cache-discount divisor (also covers the single-model path).
	if err := validateCacheTokenBilling("cacheTokenBilling", &cfg.CacheTokenBilling); err != nil {
		return err
	}

	if err := validateModalityPricing("modalityPricing", cfg.ModalityPricing, cfg.TieredPricing.Enabled, cfg.CacheTokenBilling); err != nil {
		return err
	}

	// Validate per-model pricing, build the lookup map, and set the on-chain
	// ceiling — see model_pricing.go.
	if err := validateModelPricing(cfg); err != nil {
		return err
	}

	// The single-model half of the rule validateModelPricing applies per model
	// (0g-router#728). A decentralized provider without targetSeparated signs every
	// reply as its own TEE's output, so its engine has to be inside this CVM — and
	// targetUrl can come from the config file, which compose_hash does not measure
	// and PUT /v1/config/core rewrites whole. Left unchecked, the admin key alone
	// could point the broker at an external API and keep every attestation artifact
	// unchanged. spml is excluded on purpose: its engine is an external GPU node by
	// design and its replies are vouched for by assay verdicts, not by this TEE.
	if cfg.Service.ProviderType == constant.ProviderTypeDecentralized && !cfg.Service.TargetSeparated &&
		len(cfg.Service.ModelPricing) == 0 && cfg.Service.TargetURL != "" {
		if err := validateDecentralizedModelTarget(cfg.Service.TargetURL); err != nil {
			return fmt.Errorf("invalid config: service.targetUrl on a decentralized provider without targetSeparated: %w — if the model runs outside this CVM, declare targetSeparated (a remote TEE signs) or providerType 'centralized'/'standard'", err)
		}
	}

	// Per-wallet usage stats defaults. Only meaningful when the feature is
	// enabled; leaving them unset gives a 90-day retention pruned daily.
	if cfg.UserUsageStats.Enabled {
		if cfg.UserUsageStats.RetentionDays == 0 {
			cfg.UserUsageStats.RetentionDays = 90
		}
		if cfg.UserUsageStats.PruneInterval == 0 {
			cfg.UserUsageStats.PruneInterval = 24 * time.Hour
		}
	}

	// Reconciliation hourly-rollup retention defaults. The rollup is always written, so
	// default to a bounded 90-day retention pruned daily. Unset (0) → 90; a negative
	// value disables pruning (keep forever) via the RetentionDays > 0 gate in main.
	if cfg.Reconciliation.RetentionDays == 0 {
		cfg.Reconciliation.RetentionDays = 90
	}
	if cfg.Reconciliation.PruneInterval == 0 {
		cfg.Reconciliation.PruneInterval = 24 * time.Hour
	}

	return nil
}

// ValidateConfigContent reports whether config content would load.
//
// Used by ctrl.ApplyCoreConfig before it records anything: RTMR3 only appends, so a
// config recorded and then found unloadable cannot be taken back, and the deployment is
// left down with its ledger, its signing key and its on-chain acknowledgement disagreeing.
//
// # One asymmetry, stated rather than hidden
//
// applyAndValidate reads TARGET_URL and DATABASE_DSN from the PROCESS environment, and
// the controller's environment is not necessarily the broker's. Where the broker has an
// override the controller lacks, this can refuse a config the broker would have accepted
// — a false refusal, which leaves the deployment exactly as it was. The opposite
// direction, accepting what the broker will reject, is the one that breaks things, and an
// override the controller has and the broker lacks would be the only way to reach it.
//
// The candidate is validated on a throwaway Config: nothing here touches the singleton
// the running process is using.
//
// Keys this version does not know are ignored, exactly as loadConfig ignores them
// (see decodeConfig); IgnoredConfigKeys lists them.
func ValidateConfigContent(data []byte) error {
	cfg := defaultConfig()
	raw := config.RawYAMLKeys(data)
	if _, err := decodeConfig(data, cfg); err != nil {
		return err
	}
	return applyAndValidate(cfg, raw)
}

// defaultConfig is the configuration before any file is read.
//
// Extracted from GetConfig so ValidateConfigContent can start from the SAME defaults
// the running process does. A validator that started from a zero Config would refuse
// configs the broker accepts, and one that started from different defaults would
// accept configs the broker refuses — which is the whole failure this exists to stop.
func defaultConfig() *Config {
	cfg := defaultConfigBase()
	// Set here rather than in the literal below: Spml is an anonymous struct,
	// and a literal would have to repeat its whole type.
	cfg.Spml.PendingMaxAgeSeconds = 86400
	return cfg
}

func defaultConfigBase() *Config {
	return &Config{
		AllowOrigins:    []string{"*"},
		ContractAddress: "0x47340d900bdFec2BD393c626E12ea0656F938d84",
		Database: struct {
			DSN      string `yaml:"dsn"`
			Provider string `yaml:"provider,omitempty"`
		}{
			DSN: "root:123456@tcp(mysql:3306)/provider?parseTime=true",
		},
		Event: struct {
			ListenAddr   string `yaml:"listenAddr"`
			ProviderAddr string `yaml:"providerAddr,omitempty"`
		}{
			ListenAddr: ":8088",
		},
		GasPrice:    "2000000007",
		MaxGasPrice: "",
		Interval: struct {
			AutoSettleBufferTime     time.Duration `yaml:"autoSettleBufferTime"`
			ForceSettlementProcessor time.Duration `yaml:"forceSettlementProcessor"`
			SettlementProcessor      time.Duration `yaml:"settlementProcessor"`
			ReconciliationProcessor  time.Duration `yaml:"reconciliationProcessor"`
		}{
			AutoSettleBufferTime:     60 * time.Second,
			ForceSettlementProcessor: 10 * time.Minute,
			SettlementProcessor:      5 * time.Minute,
			ReconciliationProcessor:  60 * time.Second,
		},
		Settlement: struct {
			MinSettlementFee string `yaml:"minSettlementFee"`
		}{
			MinSettlementFee: "4000000000000000",
		},
		RevenueTransfer: struct {
			TargetAddress string        `yaml:"targetAddress"`
			ReserveAmount string        `yaml:"reserveAmount"`
			Interval      time.Duration `yaml:"interval"`
		}{
			TargetAddress: "",
			ReserveAmount: "10000000000000000000",
			Interval:      time.Hour,
		},
		Monitor: struct {
			Enable        bool              `yaml:"enable"`
			EventAddress  string            `yaml:"eventAddress"`
			MetricsReader string            `yaml:"metricsReader"`
			Exporters     map[string]string `yaml:"exporters"`
			GPUMetrics    bool              `yaml:"gpuMetrics"`
		}{
			Enable:       false,
			EventAddress: "0g-serving-provider-event:3081",
		},
		ZK: struct {
			URL           string `yaml:"url"`
			Provider      string `yaml:"provider,omitempty"`
			RequestLength int    `yaml:"requestLength"`
		}{
			URL:           "nginx:3001",
			RequestLength: 40,
		},
		LoRA: LoRAConfig{
			Enable:            false,
			LoraModulesDir:    "/data/lora-modules",
			SllmUrl:           "http://sllm:8343",
			OffloadAfter:      60 * time.Minute,
			EnableColdStorage: false,
			PollBlockInterval: 5 * time.Second,
			StorageTurbo:      false,
		},
		ChatCacheExpiration: time.Minute * 20,
		NvGPU:               false,
		Logger: &config.LoggerConfig{
			Format:        "text",
			Level:         "info",
			Path:          "./logs/inference.log",
			RotationCount: 7,
		},
		LogPaths: LogPathsConfig{
			BrokerLogDir: "/var/log/inference",
			EventLogDir:  "/var/log/event",
		},
		Controller: ControllerConfig{
			Enable:         false,
			Port:           3090,
			AdminAddresses: []string{},
			AllowedIPs:     []string{},
			ImageRepo:      "ghcr.io/0gfoundation/0g-serving-broker",
			Docker: DockerConfig{
				Host:       "unix:///var/run/docker.sock",
				APIVersion: "1.41",
			},
			Logger: &config.LoggerConfig{
				Format:        "text",
				Level:         "info",
				Path:          "./logs/controller.log",
				RotationCount: 7,
			},
		},
		CacheTokenBilling: CacheTokenBillingConfig{
			Enabled: false,
			Divisor: 4,
		},
		TieredPricing: TieredPricingConfig{
			Enabled: false,
			Tiers:   nil,
		},
		Whitelist: WhitelistConfig{
			Enabled:       false,
			UserAddresses: []string{},
		},
		ConcurrencyLimit: ConcurrencyLimitConfig{
			MaxGlobalConcurrent:    20,
			MaxPerUserConcurrent:   5,
			PerUserRPM:             30,
			PerUserBurst:           5,
			PerUserTPM:             0, // disabled by default
			PerUserTPMBurst:        0,
			PerUserIPM:             0, // disabled by default
			PerUserIPMBurst:        0,
			PerUserOverrides:       nil,
			MaxFileParseConcurrent: 8,
		},
		Async: AsyncConfig{
			Enabled:           true,
			MaxConcurrentJobs: 10,
			MaxQueueSize:      100,
			ResultTTL:         30 * time.Minute,
			CleanupInterval:   60 * time.Second,
			JobTimeout:        15 * time.Minute,
		},
		VideoPoll: VideoPollConfig{
			Enabled:            true,
			MaxConcurrentPolls: 10,
			PollInterval:       10 * time.Second,
			MaxPollDuration:    20 * time.Minute,
			ScanInterval:       5 * time.Second,
			LeaseWindow:        90 * time.Second, // 3x PollRequestTimeout, leaving margin for parse/bill/write
			PollRequestTimeout: 30 * time.Second,
			RetentionTTL:       30 * time.Minute,
			CleanupInterval:    5 * time.Minute,
		},
		ProviderHttp: ProviderHttpConfig{
			TotalTimeout:          15 * time.Minute,
			ResponseHeaderTimeout: 15 * time.Minute,
		},
		OverloadGuard: OverloadGuardConfig{
			PollInterval: 5 * time.Second,
			RetryAfter:   30 * time.Second,
		},
	}
}

func GetConfig() *Config {
	once.Do(func() {
		instance = defaultConfig()

		if err := loadConfig(instance); err != nil {
			panic(err)
		}

		instance.Network.PrivateKeyStore = config.NewPrivateKeyStore(&instance.Network)
	})

	return instance
}
