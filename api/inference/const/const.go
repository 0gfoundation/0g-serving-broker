package constant

import (
	"path"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// Service type constants matching on-chain service type values.
const (
	ServiceTypeChatbot      = "chatbot"
	ServiceTypeTextToImage  = "text-to-image"
	ServiceTypeImageEditing = "image-editing"
	ServiceTypeSpeechToText = "speech-to-text"
	// ServiceTypeEmbedding is the OpenAI Embeddings API shape (POST
	// /embeddings): synchronous (no streaming — the real OpenAI Embeddings
	// API has no `stream` parameter), billed on input tokens only — the
	// response's `usage` carries no completion_tokens.
	ServiceTypeEmbedding       = "embedding"
	ServiceTypeVideoGeneration = "video-generation"
	// ServiceTypeDecisions is the OpenRouter Decisions API shape (POST
	// /decisions): a "System One" model (TypeSafe Jev) takes app state plus
	// typed questions and returns typed answers with probabilities, not text.
	// Synchronous (the endpoint ignores `stream`), billed on the response's
	// `usage.input_tokens` / `usage.output_tokens` — Anthropic-style names, not
	// prompt_tokens / completion_tokens. service.model must be the upstream
	// model id verbatim (e.g. typesafe/jev-1.13): the chatbot-only
	// upstreamModel rewrite does not run on this path and the router forwards
	// the on-chain id as the body's `model`. Output price must be 0 — see the
	// load-time guard in config.go.
	ServiceTypeDecisions = "decisions"
	// ServiceTypeTool is a server-side tool run inside this CVM (POST /tools/run):
	// the request's `tool` names the tool, `input` is its arguments, and the
	// response carries `tool`, `output` and a billable `usage.units`. Sealed requests only
	// (0g-pc SPEC §7.8), synchronous, never metered in tokens. The caller's charge is
	// the router's; the broker's own price must be 0 (see validateToolService).
	ServiceTypeTool = "tool"
)

// ToolFileParse is the file parsing tool. It is the slowest and largest tool, so it has
// its own concurrency cap (ConcurrencyLimitConfig.MaxFileParseConcurrent).
const ToolFileParse = "file-parse"

// ToolMaxUnits is each known tool's limit on the `usage.units` one call may report.
// A count above it, or from a tool missing here, is an invalid response.
var ToolMaxUnits = map[string]int64{
	"web-search": 1,   // 1 when the search found something, 0 when it did not
	"web-fetch":  1,   // 1 when the page had text, 0 when it could not be opened
	"file-parse": 200, // pages whose text is returned
}

// ToolNames is each known tool's display name, published by GET /v1/tools.
var ToolNames = map[string]string{
	"web-search": "Web Search",
	"web-fetch":  "Web Fetch",
	"file-parse": "File Parse",
}

// Provider type constants for distinguishing between decentralized GPU providers
// and centralized API providers (e.g., OpenAI, Anthropic).
//
// ProviderTypeStandard is a pure forwarder that performs NO TEE verification and
// deliberately hides its upstream: it never signs responses (no routing proof, no
// broker signature), never publishes a provider identity or upstream domain, and
// advertises verifiability "standard" so clients skip verification instead of
// attempting it. It is the non-verifiable sibling of the TEE ("TeeML") mode.
const (
	ProviderTypeDecentralized = "decentralized"
	ProviderTypeCentralized   = "centralized"
	ProviderTypeStandard      = "standard"
	// ProviderTypeSPML is a decentralized provider whose inference is
	// LDD-verified and whose GPUs are paid from the on-chain spml pool.
	//
	// It is a SPECIALIZATION of decentralized, not a fourth kind of upstream:
	// the model is still co-located, so IsForwarder() stays false and every
	// branch written as "not a forwarder" keeps behaving correctly. What the
	// separate value buys is a single place to assert SPML's preconditions —
	// they are otherwise spread across the spml block, the attestation block
	// and the service block, and today nothing stops a configuration that
	// cannot work (centralized + spml.enabled being the clearest: you cannot
	// FP32-recompute someone else's API).
	ProviderTypeSPML = "spml"
)

// VerifiabilityStandard is the verifiability marker written on-chain for a
// standard (pure-forwarder, non-verifiable) service. It is intentionally NOT one
// of the client-recognized verifiability values (OpML/TeeML/ZKML), so the
// user-broker treats the service as non-verifiable and never requests a
// signature.
const VerifiabilityStandard = "standard"

// Billing unit constants for the reconciliation rollup (Request.Unit /
// HourlyUsageStat.Unit). They label what InputCount/OutputCount are measured in, which
// varies by service type — and, for speech-to-text, by the response shape (whisper bills
// by seconds, gpt-4o-transcribe by tokens). See docs/design/provider-reconciliation.md.
const (
	BillingUnitTokens  = "tokens"
	BillingUnitSeconds = "seconds"
	BillingUnitImages  = "images"
	// BillingUnitUnits is a tool's own billable count (`usage.units`).
	BillingUnitUnits = "units"
)

// UpstreamSelf labels a request served by the provider's own engine (decentralized /
// TeeML), i.e. no external vendor to reconcile against.
const UpstreamSelf = "self"

// DefaultBillingUnitForService returns the billing unit a service type bills in by
// default. Speech-to-text defaults to seconds (whisper); the token-billed
// gpt-4o-transcribe path overrides it to tokens where the counts are finalized.
func DefaultBillingUnitForService(serviceType string) string {
	switch serviceType {
	case ServiceTypeTextToImage, ServiceTypeImageEditing:
		return BillingUnitImages
	case ServiceTypeSpeechToText, ServiceTypeVideoGeneration:
		// Video bills the raw output seconds (resolution folded into rate_class, not the
		// unit); whisper STT also bills by seconds. See docs/design/provider-reconciliation.md.
		return BillingUnitSeconds
	case ServiceTypeTool:
		return BillingUnitUnits
	default:
		// chatbot bills in tokens.
		return BillingUnitTokens
	}
}

// Known centralized provider identities.
const (
	CentralizedProviderOpenAI    = "openai"
	CentralizedProviderAnthropic = "anthropic"
)

// Price denomination modes for provider-configured service prices.
// NATIVE: inputPrice/outputPrice are configured directly in wei (0G) and written
//
//	to chain as-is; existing behavior.
//
// USD:    inputPriceUSDPerMillionTokens/outputPriceUSDPerMillionTokens are configured in USD and converted to
//
//	wei by the PriceUpdateProcessor using a live 0G/USDT rate.
const (
	PriceDenominationNative = "NATIVE"
	PriceDenominationUSD    = "USD"
)

// Spml (Immaculate/LDD) verifiable-inference integration.
const (
	// HeaderZGVerdict is the response header the Spml verifier sets with the
	// per-request LDD audit result (one of the SpmlVerdict* values below).
	HeaderZGVerdict = "ZG-Verdict"

	// HeaderZGVerdictSig is the verifier's secp256k1 EIP-191 signature (0x-hex,
	// 65 bytes) over SpmlVerdictDomain + "|" + verdict + "|" + requestHash,
	// checked by recovering the signer and comparing it with
	// spml.verifierAddress. It binds the
	// verdict to this broker request so the settlement-affecting header can't
	// be forged or replayed by whatever sits at targetUrl.
	HeaderZGVerdictSig = "ZG-Verdict-Sig"

	// HeaderZGRequestHash is sent BY the broker ON the upstream request: the
	// request's settlement hash. The verifier folds it into the signed verdict
	// payload, making each signature single-use.
	HeaderZGRequestHash = "ZG-Request-Hash"

	// HeaderZGNode is the response header naming the GPU backend that served
	// the request (the verifier's node registry id) — end-to-end attribution
	// for per-node payout cumulatives.
	HeaderZGNode = "ZG-Node"

	// SpmlInvoicePath is the verifier endpoint the broker posts per-node
	// cumulatives to after settlement (SPML payout step 10).
	SpmlInvoicePath = "/v1/payout/invoice"

	// SpmlAttestationPath is the verifier's public identity document. Unlike the
	// invoice and voucher paths this one authenticates nobody: it exists to be read
	// by auditors, and everything in it is checkable against the chain rather than
	// against us.
	SpmlAttestationPath = "/v1/attestation"

	// SpmlAttestationRelayTTL bounds how stale a relayed attestation may be. Short
	// enough that an upgrade shows up quickly; long enough that polling auditors do
	// not turn into load on the verifier. The response carries fetched_at so the
	// caller can apply a stricter bound of its own.
	SpmlAttestationRelayTTL = 10 * time.Minute

	// SpmlVouchersPath is the verifier endpoint listing the latest voucher per
	// node. GPU nodes used to call it directly; they no longer can — the spml
	// publishes no interface a node can reach, so the broker relays it (see
	// RelaySpmlVoucher). The broker is the only party that dials the spml.
	SpmlVouchersPath = "/v1/payout/vouchers"

	// SpmlVouchersFetchDomain is what the broker signs to read the spml's
	// voucher ledger. GET /v1/payout/vouchers is authenticated the same way as
	// the money POSTs — same key, same ZG-Body-Sig header, same on-chain
	// teeSigner check — but a GET has no body, and a signature over an empty
	// one is a constant: capture it once and it reads the ledger forever. So a
	// timestamped payload stands in for the body:
	//
	//	SpmlVouchersFetchDomain + "|" + <unix seconds>
	//
	// with the same seconds echoed in HeaderZGBodyTs so the spml can bound
	// how long the signature stays good.
	SpmlVouchersFetchDomain = "spml-vouchers-v1"

	// HeaderZGBodyTs carries the timestamp inside the signed fetch payload.
	HeaderZGBodyTs = "ZG-Body-Ts"

	// SpmlVerdictDomain domain-separates verdict signatures from the GPU
	// node's commitment signatures ("spml-commitment-v1").
	SpmlVerdictDomain = "spml-verdict-v1"

	// SpmlVoucherFetchDomain domain-separates the signature a GPU node makes
	// when it asks the broker for its voucher, so that signature can never be
	// replayed as a commitment ("spml-commitment-v1"), a TLS-fingerprint
	// endorsement ("spml-node-tls-v1"), or a verdict.
	SpmlVoucherFetchDomain = "spml-voucher-fetch-v1"

	// HeaderZGNodeSig / HeaderZGNodeTs authenticate a GPU node to the broker on
	// GET /v1/payout/voucher: an EIP-191 signature by the node's PAYOUT key
	// over SpmlVoucherFetchDomain|<provider>|<unix seconds>. The recovered
	// address IS the identity — the broker returns only the voucher that pays
	// it — so no node roster has to be configured on the broker.
	HeaderZGNodeSig = "ZG-Node-Sig"
	HeaderZGNodeTs  = "ZG-Node-Ts"

	// Spml verdict values reported via HeaderZGVerdict. UNVERIFIED means the
	// request was sampled out of auditing; REJECT, VOID and INVALID_SIG are
	// acted on at settlement.
	SpmlVerdictPass       = "PASS"
	SpmlVerdictReject     = "REJECT"
	SpmlVerdictUnverified = "UNVERIFIED"
	// SpmlVerdictVoid is the verifier's signed final verdict for a request
	// that failed for a reason that is not a threshold judgement: a streamed
	// request whose commitment failed binding (wrong prompt, output not
	// matching what was streamed, empty output), or a stream whose GPU call
	// failed after the signed PENDING header had gone out. It means the
	// request did not happen as far as money is concerned: the row is deleted
	// unsettled — the user is not charged and the node is not paid — whatever
	// spml.rejectGatesSettlement says, because no calibration is involved.
	SpmlVerdictVoid = "VOID"
	// SpmlVerdictPending is the verifier's non-blocking response verdict: the
	// request was sampled for audit and the LDD recompute is still running in
	// the background. The final verdict is fetched from the verifier's
	// POST /v1/settlement/check before the request may settle.
	SpmlVerdictPending = "PENDING"
	// SpmlVerdictUnknown is returned by the verifier's settlement check for a
	// request hash it has no record of (e.g. verifier restart; the verdict
	// store is in-memory). Treated as no-information: fail-open outside strict
	// mode; in strict mode the request stays parked until it is older than
	// spml.pendingMaxAgeSeconds and is then voided.
	SpmlVerdictUnknown = "UNKNOWN"
	// SpmlVerdictUnverifiedLost is recorded locally (never sent by the
	// verifier) when a PENDING audit comes back UNKNOWN outside strict mode:
	// the request settles like an unsampled one, but its fee is NOT paid out
	// to the node — the spml has no ledger entry for the hash and would
	// refuse the node's whole invoice for it, wedging the node's payouts.
	SpmlVerdictUnverifiedLost = "UNVERIFIED_LOST"
	// SpmlVerdictInvalidSig is recorded locally (never sent by the verifier)
	// when spml.strictVerdict is on and a response's verdict is missing or
	// fails signature verification — such requests are always excluded from
	// settlement (deleted unsettled), whatever spml.rejectGatesSettlement says.
	SpmlVerdictInvalidSig = "INVALID_SIG"
)

// KnownCentralizedProviderURLs maps provider identity to their default API base URLs.
var KnownCentralizedProviderURLs = map[string]string{
	CentralizedProviderOpenAI:    "https://api.openai.com",
	CentralizedProviderAnthropic: "https://api.anthropic.com",
}

var (
	ServicePrefix = "/v1/proxy"

	TargetRoute = map[string]struct{}{
		"/messages":             {}, // LiteLLM/Claude API format
		"/v1/messages":          {}, // For Claude Code client compatibility
		"/chat/completions":     {},
		"/images/edits":         {},
		"/images/generations":   {},
		"/audio/transcriptions": {},
		"/videos":               {}, // Video generation (OpenAI Video API)
		"/embeddings":           {}, // Text embeddings (OpenAI Embeddings API)
		"/decisions":            {}, // Typed decisions (OpenRouter Decisions API)
		"/tools/run":            {}, // Server-side tools (sealed requests only)
	}

	// FreePrefixes defines path prefixes that can be accessed without charging
	// These are typically metadata or system endpoints that don't consume GPU resources
	// Note: Paths here should NOT include /v1/proxy prefix (it's already stripped)
	FreePrefixes = []string{
		"/attestation", // TEE attestation endpoints (e.g., /attestation/report)
		"/signature",   // TEE signature endpoints (e.g., /signature/{chatID})
	}

	// AuthRequiredPrefixes defines path prefixes that require session validation
	// but do not require billing. These are typically async status/retrieval endpoints
	// where the initial creation was already billed.
	// Note: Paths here should NOT include /v1/proxy prefix (it's already stripped)
	AuthRequiredPrefixes = []string{
		"/videos/", // Video status and content retrieval (e.g., /videos/{id}, /videos/{id}/content)
	}

	// Keep this as to remove duplicate headers from incoming request
	RequestMetaDataDuplicate = map[string]struct{}{
		"Address":           {},
		"Fee":               {},
		"Input-Fee":         {},
		"Nonce":             {},
		"Request-Hash":      {},
		"Signature":         {},
		"Session-Token":     {},
		"Session-Signature": {},
		"Authorization":     {},
	}

	// ToolRequestHeaders are the only client headers forwarded to a tool server. An
	// allowlist, unlike RequestMetaDataDuplicate: the tool server has no use for who
	// is calling, so nothing that could say so is passed on.
	ToolRequestHeaders = map[string]struct{}{
		"Content-Type": {},
		"Accept":       {},
	}

	// Should align with the topUpTriggerThreshold in the client sdk
	SettleTriggerThreshold = int64(1000000)

	// Response fee reservation factor for balance adequacy validation:  chatbot, speech-to-text,
	ResponseFeeReservationFactor = int64(1000000)

	// Response fee reservation factor for balance adequacy validation: text-to-image, video-generation
	ResponseFeeReservationFactorForImage = int64(100)

	// MinimumLockedBalance is the fixed minimum locked balance required for all service types (1 0G in neuron).
	// This replaces the dynamic per-service-type calculation in balance adequacy validation.
	MinimumLockedBalance = "1000000000000000000"

	// TEE settlement batch size to avoid gas limit issues
	TEESettlementBatchSize = 50

	SkipUntilDuration = 1 * time.Hour

	// SpmlPendingRetryDelay parks a request whose Spml audit is still
	// PENDING at settlement time. Much shorter than SkipUntilDuration: the
	// audit backlog usually drains in seconds, so the request should be
	// re-evaluated on the next settlement cycle, not an hour later.
	SpmlPendingRetryDelay = 5 * time.Minute

	// EIP-712 constants matching the contract
	// DOMAIN_TYPEHASH = keccak256("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")
	DomainTypehash = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))

	// SETTLEMENT_TYPEHASH = keccak256("TEESettlement(bytes32 requestsHash,uint256 nonce,address provider,address user,uint256 totalFee)")
	SettlementTypehash = crypto.Keccak256Hash([]byte("TEESettlement(bytes32 requestsHash,uint256 nonce,address provider,address user,uint256 totalFee)"))

	// Domain constants
	DomainName    = "0G Inference Serving"
	DomainVersion = "1"
)

// SplitTargetRoute derives, from a raw RequestURI as gin hands it to the proxy,
// the two paths the proxy works with:
//
//   - route: the upstream path, still carrying any query string, appended to the
//     service's target URL.
//   - matchPath: the path everything MATCHES against — TargetRoute (billing keys),
//     FreePrefixes, AuthRequiredPrefixes, and the E2EE profile's route scoping.
//
// It lives here, beside the tables it is matched against, because it must exist
// exactly once. A second derivation of matchPath was a bypass: the E2EE route
// guard asked `strings.HasSuffix(URL.Path, "/audio/transcriptions")` while the
// dispatcher asked about this string, so `/v1/proxy/signature/audio/transcriptions`
// was a free route to one and the transcription endpoint to the other — enough to
// get a sealed envelope opened on a route that neither bills nor seals its reply.
// Callers that need matchPath take it from here or are handed it; they do not
// rebuild it.
//
// The /v1 collapse lets callers that hardcode it after the broker base URL
// (Anthropic SDK → /v1/messages, OpenAI SDK → /v1/chat/completions) land on the
// same upstream path as bare /messages or /chat/completions. Service.targetUrl is
// expected to carry the /v1 segment for OpenAI-compatible upstreams (vLLM,
// OpenAI, OpenRouter, DashScope, RedPill, …), and LiteLLM aliases both variants,
// so this is safe across existing deployments. It is also why /chat/completions
// and /messages — without /v1 — are the canonical TargetRoute entries above.
//
// The trailing slash is trimmed to prevent a billing bypass: `/videos/` would
// otherwise miss TargetRoute["/videos"] and fall through to the auth-only path.
func SplitTargetRoute(requestURI string) (route, matchPath string) {
	route = strings.TrimPrefix(requestURI, ServicePrefix)
	if route == "/v1" || strings.HasPrefix(route, "/v1/") {
		route = strings.TrimPrefix(route, "/v1")
		if route == "" {
			route = "/"
		}
	}

	matchPath = route
	if idx := strings.Index(matchPath, "?"); idx != -1 {
		matchPath = matchPath[:idx]
	}
	if matchPath != "/" {
		matchPath = strings.TrimRight(matchPath, "/")
	}
	return route, matchPath
}

// UnsafeMatchPath reports whether matchPath (from SplitTargetRoute) is spelled in
// a way the upstream may resolve to a different path than the one we matched.
// The proxy forwards the raw route, so `/signature;/../chat/completions` matched
// FreePrefixes here (no session, no billing) while nginx/uvicorn normalized it to
// /chat/completions upstream — free inference on the provider's upstream key
// (probed in production 2026-11-05). Dot segments, empty segments, `;` path
// parameters, percent-encoding (%2e, %2f, %3b, …) and backslashes are all refused
// rather than normalized: no legitimate route spells itself that way, and a
// normalization that differs from any one upstream's is the same bypass again.
func UnsafeMatchPath(matchPath string) bool {
	if matchPath == "" || matchPath == "/" {
		return false
	}
	return path.Clean(matchPath) != matchPath || strings.ContainsAny(matchPath, ";%\\")
}

// IsAllowedFreePath reports whether a free-prefix matchPath (as returned by
// SplitTargetRoute: no query, no trailing slash) has one of the two shapes
// clients actually call: /attestation/report and /signature/{chatID}. Anything
// else under FreePrefixes is refused locally instead of being forwarded,
// unauthenticated and unbilled, to the upstream — a free prefix in front of an
// upstream that routes by suffix was a free-inference bypass once already
// (docs/design/e2ee-speech.md, /signature/audio/transcriptions).
func IsAllowedFreePath(matchPath string) bool {
	lower := strings.ToLower(matchPath)
	if lower == "/attestation/report" {
		return true
	}
	chatID, ok := strings.CutPrefix(lower, "/signature/")
	return ok && chatID != "" && !strings.Contains(chatID, "/")
}

// MatchesPrefix reports whether matchPath is prefix itself or below it, so
// "/signature" covers "/signature/{id}" but not "/signaturefoo".
func MatchesPrefix(matchPath, prefix string) bool {
	lower := strings.ToLower(matchPath)
	return lower == prefix || strings.HasPrefix(lower, strings.TrimSuffix(prefix, "/")+"/")
}
