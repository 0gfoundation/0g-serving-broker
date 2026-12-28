package monitor

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics is one provider instance's broker metrics. Every series carries that
// instance's server and provider_address as const labels, so several instances
// served by one process register side by side in one registry (a collector is
// identified by its name plus its const label values) and each exports exactly
// the series a broker serving it alone would. A nil *Metrics means monitoring is
// disabled: every method on it except TrackMetrics is a no-op (TrackMetrics is
// only installed when monitoring is on).
type Metrics struct {
	RequestCount    *prometheus.CounterVec
	ErrorCount      *prometheus.CounterVec
	RequestDuration *prometheus.HistogramVec

	// UniqueUsersTotal tracks the number of unique users per day
	UniqueUsersTotal prometheus.Gauge

	// InputTokensTotal tracks cumulative input token count, labeled by service_type,
	// model and provider identity.
	InputTokensTotal *prometheus.CounterVec
	// OutputTokensTotal tracks cumulative output token count, labeled by service_type,
	// model and provider identity.
	OutputTokensTotal *prometheus.CounterVec
	// AudioSecondsTotal tracks cumulative audio duration (in seconds) for
	// duration-billed services like whisper. Kept separate from token counters
	// so dashboards/alerts don't mix orders of magnitude across units.
	AudioSecondsTotal *prometheus.CounterVec
	// TokensPerSecond records per-request output token generation rate as a histogram,
	// labeled by service_type, model and provider identity.
	TokensPerSecond *prometheus.HistogramVec

	// All-time cumulative gauges (queried from database, survive restarts)
	AllTimeRequests     prometheus.Gauge
	AllTimeInputTokens  prometheus.Gauge
	AllTimeOutputTokens prometheus.Gauge
	AllTimeUniqueUsers  prometheus.Gauge

	// Whitelist traffic metrics — track requests and tokens from whitelisted
	// (internal/exempt) users so operators can gauge their share of total traffic
	// and set appropriate RPM/TPM limits for the provider.
	WhitelistRequestsTotal     *prometheus.CounterVec
	WhitelistInputTokensTotal  *prometheus.CounterVec
	WhitelistOutputTokensTotal *prometheus.CounterVec
	// WhitelistAudioSecondsTotal mirrors AudioSecondsTotal for whitelisted users.
	WhitelistAudioSecondsTotal *prometheus.CounterVec

	// RoutingProofSkippedTotal counts responses from a centralized provider that
	// were served WITHOUT a TEE routing proof, by reason. A centralized service
	// advertises its verifiability statically in config, so nothing else notices
	// when proof production stops: the individual per-response log lines are the
	// same volume as ordinary traffic. This counter is the aggregate signal —
	// "sidecar rolled back to an image that doesn't report the upstream
	// certificate" and "every proof has silently vanished for an hour" look
	// identical in logs and obvious here.
	RoutingProofSkippedTotal *prometheus.CounterVec

	// VideoBillingSkippedTotal counts video-generation requests that returned
	// 200 but for which no positive duration could be resolved from either the
	// upstream response or the client request — i.e. the video was served
	// WITHOUT being billed. A non-zero value means an upstream's response shape
	// isn't being parsed (e.g. an async provider that doesn't echo seconds), so
	// it must be alertable rather than a silent skip.
	VideoBillingSkippedTotal prometheus.Counter

	// VideoTableMissTotal counts video-generation requests PRICED at a figure no
	// row of the model's configured price table names, labeled by reason: an
	// observed (resolution, duration) with no exact per_unit_table row, whether a
	// longer bucket still covered it (reason=next_bucket) or nothing did and the
	// table maximum was charged (reason=uncovered); or a per_video_token resolution
	// with no tokenPriceTiers row (reason=token_tier_uncovered).
	//
	// PRICED, not billed, and the two diverge for reason=token_tier_uncovered —
	// see VideoTableMissTokenTier for why that reason is counted a step earlier
	// than its siblings.
	//
	// Deliberately NOT folded into VideoBillingSkippedTotal: that one means the video
	// was served WITHOUT being billed, and an operator alerting on it is asking "am I
	// giving away output?". A table miss is charged for — just at a fallback price
	// rather than the one /v1/models advertises for the request. Different question,
	// different urgency, different fix (add the row), so it gets its own series.
	VideoTableMissTotal *prometheus.CounterVec

	// VideoReserveSkippedTotal counts video-generation creates forwarded WITHOUT a
	// pre-flight reserve, labeled by why the fee could not be determined before
	// forwarding. Every increment is a request that passed the balance gate on the
	// minimum-locked-balance floor alone — the state that let a 1 0G wallet be
	// billed 6.698 0G for one clip. It is the signal that a deployment is missing
	// vendor rules (reason=unknown_vendor) or that a vendor genuinely leaves the
	// rendered length up to itself (reason=undetermined_duration); both are fixed
	// by recording that vendor's rules in common/videospec, not by tuning here.
	// reason=unpredictable_units is the exception that is not fixable at all — see
	// VideoReserveSkipUnpredictableUnits.
	VideoReserveSkippedTotal *prometheus.CounterVec

	// VideoPollTimedOutTotal counts video-generation poll jobs (see
	// docs/design/video-generation-async-billing.md) that hit their
	// MaxPollDuration ceiling without the provider ever reaching a terminal
	// state. A non-zero value is a genuine reconciliation gap candidate — the
	// provider may have delivered a video the broker never billed for.
	VideoPollTimedOutTotal prometheus.Counter

	// VideoGenerationFailedTotal counts video-generation requests where the provider
	// itself reported a terminal status=failed (create time or mid-poll) — a clean,
	// expected-shape failure distinct from VideoBillingSkippedTotal (which fires when a
	// 200/"completed" response can't be parsed for a duration). Kept as its own counter
	// rather than folded into VideoBillingSkippedTotal so a spike in provider-side
	// generation failures is independently alertable from a broker-side parsing gap.
	VideoGenerationFailedTotal prometheus.Counter

	// RequestRejectedTotal counts requests rejected before they reach the
	// upstream, labeled by a low-cardinality `reason` (see the Rejection*
	// constants). This is the primary signal for the "high RPS, near-zero
	// revenue" failure mode: a flood of admission/billing-gate rejections that
	// otherwise produce no log line shows up here within scrape interval, e.g.
	// broker_requests_rejected_total{reason="insufficient_balance"} climbing
	// while broker_requests_total stays flat. The reason label is sourced only
	// from the bounded constant set below — never from raw user/error strings —
	// so cardinality stays fixed. A per-user breakdown is deliberately NOT a
	// label here (that would be unbounded); operators get top-N offenders from
	// the periodic aggregated rejection log instead.
	RequestRejectedTotal *prometheus.CounterVec

	// FailureCount is the unified failure-attribution counter. Every request
	// that ends in failure (HTTP status >= 400 — whether the broker rejected it
	// before forwarding or the upstream provider returned a non-2xx we proxied
	// back) increments it exactly once, labeled so a single query answers
	// "whose fault, which model, what code". Coverage is every failure that
	// flows through a synchronous request handler under TrackMetrics; the known
	// gaps are: (1) a handler that panics without writing a status (the engine
	// runs without gin.Recovery(), so a panic-induced 500 surfaces as a
	// process-level crash/log, not here); (2) cross-origin requests rejected by
	// cors with 403 (cors is registered before TrackMetrics so preflight isn't
	// counted as traffic); and (3) failures inside the async background worker
	// (see ctrl/async.go), which runs off the request lifecycle on
	// context.Background() — its upstream non-2xx is recorded to the job's DB
	// status, not to this counter.
	//
	//   - source: "broker" (the broker's own fault — internal 5xx, TEE/signing,
	//     settlement, or an unclassified server-side validation failure), "upstream"
	//     (the provider's fault — it returned a 5xx/429 we proxied back, or the
	//     broker could not reach it: TLS timeout, connection refused, EOF), or
	//     "client" (the request itself was invalid — a client-caused 4xx the broker
	//     flagged with ignoreError, e.g. bad auth, unknown model, malformed body,
	//     insufficient balance, rate limit; or an upstream 4xx the provider rejected
	//     as malformed). The three-way cut lets the upstream/broker alerts fire only
	//     on real faults while client-caused noise lands in its own bucket.
	//   - code:   the bounded classification — a Rejection* reason for broker
	//     rejections; empty for broker/upstream errors that carry no classified
	//     reason (the status label then carries the granularity).
	//   - model:  the bounded metric model (see CtxKeyMetricModel); "" when the
	//     request failed before model resolution (e.g. an early rate-limit gate).
	//   - status: HTTP status text.
	//   - provider_identity: which upstream served the model (see
	//     CtxKeyMetricUpstream); "" on the same early paths as model.
	//
	// It supersedes broker_requests_errors_total (which has no source/model and
	// drops client-caused 4xx via ignoreError) and complements
	// broker_requests_rejected_total (broker-only, no status/model); both remain
	// for dashboard back-compat. The provider_address const label identifies the
	// BROKER; provider_identity identifies which upstream behind it served the
	// request, so the two are complementary, not redundant.
	FailureCount       *prometheus.CounterVec
	ChatUsageAnomalies *prometheus.CounterVec

	overloadGuardUp, overloadGuardShedding prometheus.Gauge

	// toolUsageWriteFailures counts a tool service's reconciliation rows not
	// written, registered only on a tool service (EnableToolUsageMetrics).
	toolUsageWriteFailures *prometheus.CounterVec

	constLabels prometheus.Labels
	reg         prometheus.Registerer

	// paramPlan holds the parameter rules dry run's counters (param_plan.go).
	paramPlan *paramPlanMetrics
}

// Default is the instance PrometheusInit builds: the only one in a process that
// serves a single provider. Nil when monitoring is disabled.
var Default *Metrics

// Failure source label values for FailureCount. Bounded to three values so the
// "whose fault" cut never grows cardinality.
const (
	FailureSourceBroker   = "broker"
	FailureSourceUpstream = "upstream"
	// FailureSourceClient marks a failure caused by an invalid client request —
	// a client-caused 4xx the broker flagged with "ignoreError" (bad auth,
	// unknown model, malformed body, insufficient balance, rate limit, oversized
	// body, unsupported endpoint), or an upstream 4xx the provider rejected as
	// malformed. Neither the broker nor the upstream is at fault, so these must
	// not inflate either fault alert.
	FailureSourceClient = "client"
)

// FailureSourceHeader is the response header the broker stamps on every >=400
// response with the fault attribution (broker|upstream|client) — the same value
// recorded to FailureCount. It lets a programmatic caller (the 0G router)
// consume the broker's authoritative "whose fault" verdict instead of
// re-deriving it from the HTTP status. Additive and advisory: existing clients
// ignore it. The broker owns the header exclusively — any value a proxied
// upstream sets is overwritten on a >=400 response and removed on a <400 one,
// so it cannot be forged end-to-end. HTTP header names are case-insensitive.
//
// The name follows the existing ZG-* convention (cf. ZG-Res-Key); no X- prefix
// (RFC 6648 deprecates it). The name and value set are a cross-service contract
// with the router; see docs/design/failure-attribution-contract.md before
// changing them.
const FailureSourceHeader = "ZG-Failure-Source"

// CtxKeyFailureSource lets a handler override the failure source TrackMetrics
// attributes to a >=400 response. When unset, resolveFailureSource derives it:
// a client-caused 4xx (one the handler flagged with "ignoreError", excluding
// the upstream_error fallback) is the client's fault, everything else is the
// broker's. Handlers set it explicitly only when they know better than the
// status — the upstream proxy path sets FailureSourceUpstream for a provider
// non-2xx / unreachable provider, and FailureSourceClient for a proxied
// upstream 4xx.
const CtxKeyFailureSource = "failureSource"

// Rejection reason label values for RequestRejectedTotal. These are the only
// strings ever passed to RecordRejection, keeping the metric's cardinality
// bounded. Group: admission gates (rate/tpm/ipm/concurrency/global_concurrency/backend_overloaded/model_mismatch/model_expired),
// billing gates (insufficient_balance/not_acknowledged/account_not_exist), the
// tool service's caller gate (not_whitelisted), and
// the upstream_error catch-all for validation failures whose specific cause
// isn't classified. Every constant here has a live emit site — a reason is not
// declared until it is actually recorded, so the metric's label set never
// advertises a value that can't appear.
const (
	RejectionRateLimit       = "rate_limit"
	RejectionTPMLimit        = "tpm_limit"
	RejectionIPMLimit        = "ipm_limit"
	RejectionConcurrency     = "concurrency"
	RejectionModelMismatch   = "model_mismatch"
	RejectionInsufficientBal = "insufficient_balance"
	RejectionNotAcknowledged = "not_acknowledged"
	RejectionAccountNotExist = "account_not_exist"
	RejectionUpstreamError   = "upstream_error"
	RejectionModelExpired    = "model_expired"

	// RejectionGlobalConcurrency is the global maxGlobalConcurrent cap, as
	// distinct from RejectionConcurrency above, which is the PER-USER one. Both
	// shed for capacity; only this one is broker-wide.
	RejectionGlobalConcurrency = "global_concurrency"

	// RejectionBackendOverloaded is the overload guard: the model engine's own
	// gauges (queue depth / KV usage) say it is saturated. Unlike the two
	// concurrency caps it does not count requests, so it fires even when very
	// few are in flight.
	RejectionBackendOverloaded = "backend_overloaded"

	// RejectionToolConcurrency is the file-parse cap of a tool service
	// (maxFileParseConcurrent): too many files are being parsed at once.
	RejectionToolConcurrency = "tool_concurrency"

	// RejectionNotWhitelisted is a call to a tool service whose session token
	// claims an account outside the whitelist, unverified: the router charges for
	// tools, so the broker serves only its whitelist.
	RejectionNotWhitelisted = "not_whitelisted"
)

// CtxKeyRejectionReason is the gin context key under which a request handler
// records WHY a request was rejected, using one of the Rejection* constants.
// The billing/validation gate lives in the ctrl package but its caller (the
// proxy) owns rejection recording, so the reason is passed across that boundary
// via the context rather than by threading a return value through several
// signatures. An unset key means "not a classified rejection".
const CtxKeyRejectionReason = "rejectionReason"

// NewMetrics builds one instance's broker metrics and registers them with reg.
// serverName (the ServingURL) and providerAddress (the provider's on-chain
// address, as registered in the serving contract) are stamped on every series
// as const labels, so a series
// is identified by (provider_address, server, ...) — the same
// (address, endpoint) identity the router's providers catalog is keyed by,
// immune to URL reuse.
//
// The label is provider_address, NOT provider: deployments already attach a
// `provider` external label carrying the human-readable deployment nickname
// (deploy/phala/*/your-prometheus.yml), and a series-level label with the
// same name would override it and break provider-grouped ops dashboards.
func NewMetrics(serverName, providerAddress string, reg prometheus.Registerer) *Metrics {
	if serverName == "" {
		panic("server name must be provided")
	}
	// The address label is the PR's whole point (URL-reuse-proof identity);
	// an empty or malformed value would silently void it on every series.
	// The format check also catches swapped arguments (a ServingURL never
	// matches). Wallet-derived addresses always satisfy this.
	if !providerAddressRe.MatchString(providerAddress) {
		panic("provider address must be a 0x-prefixed 40-hex-char address, got: " + providerAddress)
	}
	constLabels := prometheus.Labels{"server": serverName, "provider_address": providerAddress}
	m := &Metrics{constLabels: constLabels, reg: reg}

	m.RequestCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_requests_total",
			Help:        "Total number of HTTP requests processed, labeled by path, status, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"path", "status", "model", "provider_identity"},
	)

	m.ErrorCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_requests_errors_total",
			Help:        "Total number of error requests processed by the broker server.",
			ConstLabels: constLabels,
		},
		[]string{"path", "status"},
	)

	m.RequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "broker_request_duration_seconds",
			Help:        "Histogram of request latencies, labeled by path, model and provider identity.",
			Buckets:     prometheus.DefBuckets, // or customize the buckets according to your needs
			ConstLabels: constLabels,
		},
		[]string{"path", "model", "provider_identity"},
	)

	m.UniqueUsersTotal = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name:        "broker_unique_users_total",
			Help:        "Number of unique users in the last 24 hours (queried from database).",
			ConstLabels: constLabels,
		},
	)

	m.InputTokensTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_input_tokens_total",
			Help:        "Cumulative input token count, labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.OutputTokensTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_output_tokens_total",
			Help:        "Cumulative output token count, labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.AudioSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_audio_seconds_total",
			Help:        "Cumulative input audio duration in seconds for duration-billed services (e.g. whisper), labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.TokensPerSecond = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "broker_tokens_per_second",
			Help:        "Per-request output token generation rate (output_tokens / request_duration_seconds), labeled by service_type, model and provider identity.",
			Buckets:     []float64{1, 5, 10, 20, 30, 50, 75, 100, 150, 200, 500},
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.AllTimeRequests = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "broker_alltime_requests_total",
		Help:        "All-time total number of requests (from database).",
		ConstLabels: constLabels,
	})

	m.AllTimeInputTokens = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "broker_alltime_input_tokens_total",
		Help:        "All-time total input token count (from database).",
		ConstLabels: constLabels,
	})

	m.AllTimeOutputTokens = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "broker_alltime_output_tokens_total",
		Help:        "All-time total output token count (from database).",
		ConstLabels: constLabels,
	})

	m.AllTimeUniqueUsers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "broker_alltime_unique_users_total",
		Help:        "All-time total unique users (from database).",
		ConstLabels: constLabels,
	})

	m.WhitelistRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_whitelist_requests_total",
			Help:        "Total number of requests from whitelisted (internal) users, labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.WhitelistInputTokensTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_whitelist_input_tokens_total",
			Help:        "Cumulative input token count from whitelisted (internal) users, labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.WhitelistOutputTokensTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_whitelist_output_tokens_total",
			Help:        "Cumulative output token count from whitelisted (internal) users, labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	m.WhitelistAudioSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_whitelist_audio_seconds_total",
			Help:        "Cumulative input audio duration in seconds from whitelisted (internal) users, labeled by service_type, model and provider identity.",
			ConstLabels: constLabels,
		},
		[]string{"service_type", "model", "provider_identity"},
	)

	reg.MustRegister(m.RequestCount)
	reg.MustRegister(m.ErrorCount)
	reg.MustRegister(m.RequestDuration)
	reg.MustRegister(m.UniqueUsersTotal)
	reg.MustRegister(m.InputTokensTotal)
	reg.MustRegister(m.OutputTokensTotal)
	reg.MustRegister(m.AudioSecondsTotal)
	reg.MustRegister(m.TokensPerSecond)
	reg.MustRegister(m.AllTimeRequests)
	reg.MustRegister(m.AllTimeInputTokens)
	reg.MustRegister(m.AllTimeOutputTokens)
	reg.MustRegister(m.AllTimeUniqueUsers)
	m.VideoBillingSkippedTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name:        "broker_video_billing_skipped_total",
			Help:        "Video-generation requests served without billing (no positive duration resolvable from response or request).",
			ConstLabels: constLabels,
		},
	)

	m.VideoPollTimedOutTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name:        "broker_video_poll_timed_out_total",
			Help:        "Video-generation poll jobs that hit MaxPollDuration without the provider reaching a terminal state (potential reconciliation gap).",
			ConstLabels: constLabels,
		},
	)

	m.VideoTableMissTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_video_table_miss_total",
			Help:        "Video-generation requests priced off-table — at a price the model's configured price table does not name — labeled by reason (next_bucket = no exact per_unit_table row but a longer bucket covered it; uncovered = nothing did, table maximum charged; token_tier_uncovered = no tokenPriceTiers row for the observed per_video_token tier, unscaled outputPrice charged). Non-zero means clients are charged a price GET /v1/models does not advertise for their request — add the missing rows.",
			ConstLabels: constLabels,
		},
		[]string{"reason"},
	)

	m.VideoReserveSkippedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_video_reserve_skipped_total",
			Help:        "Video-generation creates forwarded without a pre-flight reserve, labeled by reason (unknown_vendor = no rules recorded for the configured vendor; undetermined_duration = the vendor decides the clip length itself; unpredictable_units = the model bills in vendor-computed tokens this broker does not predict). Non-zero means those requests are gated only by the minimum locked balance, so a wallet can owe far more than it holds.",
			ConstLabels: constLabels,
		},
		[]string{"reason"},
	)

	m.VideoGenerationFailedTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name:        "broker_video_generation_failed_total",
			Help:        "Video-generation requests where the provider reported a terminal status=failed (create time or mid-poll).",
			ConstLabels: constLabels,
		},
	)

	m.RoutingProofSkippedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_routing_proof_skipped_total",
			Help:        "Responses from a centralized provider served WITHOUT a TEE routing proof, labeled by reason (no_tls, no_sidecar_report, no_sidecar_host, domain_mismatch, sign_error, no_poll_job). Non-zero means the service is advertising verifiability it is not delivering — alert on any sustained rate.",
			ConstLabels: constLabels,
		},
		[]string{"reason"},
	)

	m.RequestRejectedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			// The HELP text is main's, unchanged for every service type. On a tool
			// service: tool_concurrency is its file-parse cap; global_concurrency
			// comes after the caller gate, so only a whitelisted caller with a valid
			// session drives it; not_whitelisted is checked before any slot by the
			// address the token claims, unverified, so anyone can drive it and it
			// carries no user attribution (a whitelist missing the router's wallet
			// shows here too; the router relays the 403 as 502 tool_backend_failed
			// and logs error_id=tool_provider_caller_not_allowed).
			Name:        "broker_requests_rejected_total",
			Help:        "Total number of requests rejected before reaching the upstream, labeled by reason (rate_limit, tpm_limit, ipm_limit, concurrency, global_concurrency, backend_overloaded, model_mismatch, model_expired, insufficient_balance, not_acknowledged, account_not_exist, upstream_error). global_concurrency (the broker-wide capacity cap) and backend_overloaded (the engine reports itself saturated) are the reasons an UNAUTHENTICATED caller can drive: both abort ahead of session validation, so they carry no user attribution.",
			ConstLabels: constLabels,
		},
		[]string{"reason"},
	)

	m.FailureCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "broker_request_failures_total",
			Help:        "Total failed requests (HTTP status >= 400), labeled by source (broker|upstream|client), code (Rejection* reason or empty), model, status, and provider identity. Unified failure-attribution counter; see FailureCount doc.",
			ConstLabels: constLabels,
		},
		[]string{"source", "code", "model", "status", "provider_identity"},
	)

	reg.MustRegister(m.WhitelistRequestsTotal)
	reg.MustRegister(m.WhitelistInputTokensTotal)
	reg.MustRegister(m.WhitelistOutputTokensTotal)
	reg.MustRegister(m.WhitelistAudioSecondsTotal)
	reg.MustRegister(m.VideoBillingSkippedTotal)
	reg.MustRegister(m.VideoPollTimedOutTotal)
	reg.MustRegister(m.VideoGenerationFailedTotal)
	reg.MustRegister(m.VideoTableMissTotal)
	reg.MustRegister(m.VideoReserveSkippedTotal)
	reg.MustRegister(m.RoutingProofSkippedTotal)
	reg.MustRegister(m.RequestRejectedTotal)
	reg.MustRegister(m.FailureCount)
	m.ChatUsageAnomalies = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "broker_chat_usage_anomalies_total",
		Help:        "Chat streams with missing input or with both counts zero. A response may match both reasons.",
		ConstLabels: constLabels,
	}, []string{"reason", "outcome", "model"})
	reg.MustRegister(m.ChatUsageAnomalies)
	m.paramPlan = newParamPlanMetrics(constLabels, reg)
	return m
}

// PrometheusInit builds the single-provider instance into Default, registered
// with the process-wide default registry.
func PrometheusInit(serverName, providerAddress string) {
	Default = NewMetrics(serverName, providerAddress, prometheus.DefaultRegisterer)
}

// EnableOverloadGuardMetrics registers the overload guard's two gauges. Call it
// once, and only when the guard is enabled: a box without the guard must not
// export an "up = 0" that reads as a guard that broke. No-op when monitoring is
// disabled.
func (m *Metrics) EnableOverloadGuardMetrics() {
	if m == nil || m.overloadGuardUp != nil {
		return
	}
	m.overloadGuardUp = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "broker_overload_guard_up",
		Help:        "1 when the overload guard's last metrics scrape succeeded, 0 when it failed (the guard then admits everything). Alert on 0 sustained: the engine is unprotected.",
		ConstLabels: m.constLabels,
	})
	m.overloadGuardShedding = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "broker_overload_guard_shedding",
		Help:        "1 while the overload guard is shedding new inference requests because the engine reports saturation, else 0.",
		ConstLabels: m.constLabels,
	})
	m.reg.MustRegister(m.overloadGuardUp, m.overloadGuardShedding)
}

// EnableToolUsageMetrics registers broker_tool_usage_write_failures_total, once,
// and only on a tool service, so other service types export the metrics they
// always did. No-op when monitoring is disabled.
func (m *Metrics) EnableToolUsageMetrics() {
	if m == nil || m.toolUsageWriteFailures != nil {
		return
	}
	m.toolUsageWriteFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "broker_tool_usage_write_failures_total",
		Help:        "Reconciliation rows (hourly_usage_stat) a tool service did not write, by outcome: retried (the write certainly did not count, e.g. MySQL unreachable or the statement refused; kept in memory and written again with the next write, counted at each failed write); dropped (not confirmed written: the write failed after it was sent, so it may or may not have counted; or not written, or still being written, when shutdown's bounded wait ended; or added after shutdown began; each is logged with its counts); stalled (a write has waited over 30s on the database, e.g. a locked table; its rows stay in memory). A row sums one tool's calls in one hour not yet written.",
		ConstLabels: m.constLabels,
	}, []string{"outcome"})
	m.reg.MustRegister(m.toolUsageWriteFailures)
	// Every outcome exported from the start, at 0, so the first failure is an
	// increase an alert sees, not a new series.
	for _, outcome := range []string{"retried", "dropped", "stalled"} {
		m.toolUsageWriteFailures.WithLabelValues(outcome)
	}
}

// CountToolUsageWriteFailures adds rows to broker_tool_usage_write_failures_total
// under outcome (retried, dropped or stalled). Safe to call when
// EnableToolUsageMetrics was not (no-op).
func (m *Metrics) CountToolUsageWriteFailures(rows int, outcome string) {
	if m == nil || m.toolUsageWriteFailures == nil {
		return
	}
	m.toolUsageWriteFailures.WithLabelValues(outcome).Add(float64(rows))
}

// SetOverloadGuardState records the guard's state after a scrape. Safe to call
// when EnableOverloadGuardMetrics was not (no-op).
func (m *Metrics) SetOverloadGuardState(up, shedding bool) {
	if m == nil || m.overloadGuardUp == nil {
		return
	}
	m.overloadGuardUp.Set(boolToFloat(up))
	m.overloadGuardShedding.Set(boolToFloat(shedding))
}

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// StartDAUUpdater starts a background goroutine that periodically queries the database
// to count unique users in the last 24 hours and updates the Prometheus gauge.
// This ensures the DAU metric survives process restarts.
// The goroutine exits when ctx is cancelled.
func (m *Metrics) StartDAUUpdater(ctx context.Context, queryFunc func() (int64, error), interval time.Duration, logger log.Logger) {
	if m == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		// Run immediately on startup
		if count, err := queryFunc(); err != nil {
			logger.Errorf("DAU updater: failed to query unique users: %v", err)
		} else {
			m.UniqueUsersTotal.Set(float64(count))
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if count, err := queryFunc(); err != nil {
					logger.Errorf("DAU updater: failed to query unique users: %v", err)
				} else {
					m.UniqueUsersTotal.Set(float64(count))
				}
			}
		}
	}()
}

// TotalStatsResult holds the combined stats for the all-time gauges.
type TotalStatsResult struct {
	TotalRequests     int64
	TotalInputTokens  int64
	TotalOutputTokens int64
	TotalUniqueUsers  int64
}

// StartAllTimeStatsUpdater starts a background goroutine that periodically queries
// the database for all-time cumulative stats and updates the Prometheus gauges.
// The goroutine exits when ctx is cancelled.
func (m *Metrics) StartAllTimeStatsUpdater(ctx context.Context, queryFunc func() (TotalStatsResult, error), interval time.Duration, logger log.Logger) {
	if m == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		update := func() {
			stats, err := queryFunc()
			if err != nil {
				logger.Errorf("All-time stats updater: failed to query: %v", err)
				return
			}
			m.AllTimeRequests.Set(float64(stats.TotalRequests))
			m.AllTimeInputTokens.Set(float64(stats.TotalInputTokens))
			m.AllTimeOutputTokens.Set(float64(stats.TotalOutputTokens))
			m.AllTimeUniqueUsers.Set(float64(stats.TotalUniqueUsers))
		}

		update()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				update()
			}
		}
	}()
}

// providerAddressRe validates the provider_address const label at init: a
// 0x-prefixed 20-byte hex address (checksummed or not).
var providerAddressRe = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// RequestStartTimeKey is the gin context key for the request start time.
const RequestStartTimeKey = "requestStartTime"

// CtxKeyResolvedModel is the gin context key under which the request path
// stores the VALIDATED per-request model id (multi-model allowlist hit or
// single-model configured rewrite). It lives in this package so the setter
// (ctrl) and the billing reader share one definition without an import
// cycle; ctrl re-exports it. NOTE: "validated" is NOT "bounded" — on a
// wildcard (serve-all) deployment the allowlist admits arbitrary user
// strings, so this key must NEVER be used as a metric label value directly;
// metrics read CtxKeyMetricModel instead.
const CtxKeyResolvedModel = "resolvedModel"

// CtxKeyResolvedIdentity is the gin context key under which the request path
// stores the effective upstream identity (config.UpstreamIdentityHeader, empty
// on a single-entry model) that selected the resolved pricing entry. It travels
// alongside CtxKeyResolvedModel so downstream per-model lookups (route URL,
// upstream secret, billing price) re-resolve the EXACT entry the router picked
// when a model is served by several upstreams — the resolved model string alone
// is ambiguous. Lives here so the ctrl setter and readers share one definition
// without an import cycle; ctrl re-exports it. Empty (or unset) preserves
// today's single-entry, identity-agnostic resolution.
const CtxKeyResolvedIdentity = "resolvedIdentity"

// CtxKeyMetricModel carries the BOUNDED metric label value for the request:
// ctrl computes it (enumerated pricing id / configured model / "*" wildcard
// sentinel — see ctrl.metricModel) and stores it in PrepareHTTPRequest, so
// the monitor package can label without access to the pricing config and
// raw user strings can never mint series.
const CtxKeyMetricModel = "metricModel"

// CtxKeyMetricUpstream carries the BOUNDED provider-identity label for the
// request: which upstream, among the several a single canonical model may be
// served by, actually handled it. ctrl computes it from the resolved
// (model, identity) pair via ctrl.UpstreamForModel — whose result is always a
// configured providerIdentity or the "self" sentinel, never the raw
// router-supplied header — and stores it in PrepareHTTPRequest, so the monitor
// package can label without pricing-config access and a forged
// config.UpstreamIdentityHeader can never mint series.
const CtxKeyMetricUpstream = "metricUpstream"

// modelFromGinContext returns the bounded metric model recorded under
// CtxKeyMetricModel, or "" when the request path didn't set one (paths that
// never reach PrepareHTTPRequest). An empty label value is dropped by
// Prometheus, letting a deployment-level external_labels `model` (the legacy
// single-model convention) backfill it.
func modelFromGinContext(c *gin.Context) string {
	if v, exists := c.Get(CtxKeyMetricModel); exists {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// upstreamFromGinContext returns the bounded provider identity recorded under
// CtxKeyMetricUpstream, or "" when the request path didn't set one (paths that
// never reach PrepareHTTPRequest — the same paths that carry model=""). Every
// stamped request carries a NON-empty value: ctrl.UpstreamForModel falls back to
// the service-level identity and then to the "self" sentinel, so adding this
// label is a one-time series switch on every deployment, not only multi-upstream
// ones. See doc/metrics-model-labels.md.
func upstreamFromGinContext(c *gin.Context) string {
	if v, exists := c.Get(CtxKeyMetricUpstream); exists {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// resolveFailureSource decides the fault attribution for a >=400 response.
//
// An explicit override stamped under CtxKeyFailureSource always wins — the
// upstream proxy path uses it to mark a provider non-2xx / unreachable provider
// as "upstream" (and a proxied upstream 4xx as "client"), because there the
// status alone can't tell whose fault it is.
//
// With no override the failure was produced by the broker itself, and the
// attribution turns on clientCaused — the handler's "ignoreError" flag, the
// same marker ErrorCount uses to drop user-caused failures. The broker sets it
// whenever it rejects a request for a client-side reason (bad auth, unknown
// model, malformed body, insufficient balance, rate limit, oversized body,
// unsupported endpoint). A 4xx carrying that flag is the client's fault →
// "client".
//
// Everything else stays "broker" — crucially including an un-flagged 4xx:
// errors.Response defaults any unclassified internal error to 400, so a DB /
// TEE / billing / request-prep failure surfaces as a 400 with no ignoreError.
// Deriving from status alone would hide those genuine broker faults in the
// "client" bucket; gating on the flag keeps them attributed to the broker so
// the broker alert still fires. The status<500 guard keeps a client-flagged
// 5xx out of "client", and the upstream_error fallback (proxy/rejection.go) —
// the broker's own unclassified-validation reason — is pinned to "broker" too.
func resolveFailureSource(c *gin.Context, status int, code string, clientCaused bool) string {
	if v, exists := c.Get(CtxKeyFailureSource); exists {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	if clientCaused && status >= 400 && status < 500 && code != RejectionUpstreamError {
		return FailureSourceClient
	}
	return FailureSourceBroker
}

// failureCodeFromGinContext returns the bounded classification stamped under
// CtxKeyRejectionReason (one of the Rejection* constants), or "" when the
// failure carried no classified reason — the status label then distinguishes it.
func failureCodeFromGinContext(c *gin.Context) string {
	if v, exists := c.Get(CtxKeyRejectionReason); exists {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// StampFailureSource stamps FailureSourceHeader on every error response, as
// TrackMetrics does, and records nothing. A tool service registers it when
// monitoring is off: the router reads the header to tell a provider fault from
// the caller's, so it cannot depend on monitor.enable.
func StampFailureSource() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer = &failureSourceWriter{ResponseWriter: c.Writer, ctx: c}
		c.Next()
	}
}

// failureSourceWriter wraps the gin ResponseWriter to stamp FailureSourceHeader
// on the first write of a response, deriving the value exactly as the failure
// metric does. Wrapping (rather than setting the header in each handler) means
// every error response — however and wherever it is written — carries the
// attribution once, set into the header map before it flushes. TrackMetrics'
// own post-c.Next() code cannot do this: by then the handler has already
// flushed the headers.
type failureSourceWriter struct {
	gin.ResponseWriter
	ctx     *gin.Context
	stamped bool
}

// stamp sets (>=400) or clears (<400) FailureSourceHeader exactly once, before
// the headers flush. Clearing on success denies a proxied upstream the chance
// to forge the attribution on a 2xx we pass through.
func (w *failureSourceWriter) stamp() {
	if w.stamped {
		return
	}
	w.stamped = true
	status := w.ResponseWriter.Status()
	if status >= 400 {
		source := resolveFailureSource(w.ctx, status, failureCodeFromGinContext(w.ctx), w.ctx.GetBool("ignoreError"))
		w.ResponseWriter.Header().Set(FailureSourceHeader, source)
		return
	}
	w.ResponseWriter.Header().Del(FailureSourceHeader)
}

// Unwrap lets http.ResponseController reach the connection, e.g. to set a read
// deadline, through this wrapper.
func (w *failureSourceWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *failureSourceWriter) WriteHeader(code int) {
	w.ResponseWriter.WriteHeader(code)
	w.stamp()
}

func (w *failureSourceWriter) WriteHeaderNow() {
	w.stamp()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *failureSourceWriter) Write(b []byte) (int, error) {
	w.stamp()
	return w.ResponseWriter.Write(b)
}

func (w *failureSourceWriter) WriteString(s string) (int, error) {
	w.stamp()
	return w.ResponseWriter.WriteString(s)
}

// idSegment matches a path segment that is a per-request identifier: a UUID
// (/v1/proxy/signature/<chat id>), a 0x address (/user/<addr>/unsettledfee) or
// any long hex token (job ids). Each such segment would otherwise mint its own
// label value.
var idSegment = regexp.MustCompile(`(?i)/(?:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|0x[0-9a-f]{40}|[0-9a-f]{32,})(/|$)`)

// metricPath is the request path as a bounded metric label: identifier
// segments collapse to ":id". The proxy mounts everything under one wildcard
// route, so gin's FullPath() cannot tell endpoints apart, and the raw URL path
// gave every signature lookup (/v1/proxy/signature/<uuid>) its own
// broker_request_duration_seconds series — a busy provider accumulated 44k of
// them, its /metrics grew past 1 GB, Prometheus timed out every scrape and the
// provider silently vanished from ARMS.
func metricPath(urlPath string) string {
	return idSegment.ReplaceAllString(urlPath, "/:id$1")
}

// TrackMetrics is a Gin middleware that tracks request metrics.
func (m *Metrics) TrackMetrics() gin.HandlerFunc {
	return func(c *gin.Context) {
		startTime := time.Now()
		c.Set(RequestStartTimeKey, startTime)

		// Wrap the writer so every >=400 response carries the ZG-Failure-Source
		// header. It must be set before the handler flushes its headers, which the
		// post-c.Next() code below is too late to do; the wrapper stamps it at the
		// first write instead.
		c.Writer = &failureSourceWriter{ResponseWriter: c.Writer, ctx: c}

		path := metricPath(c.Request.URL.Path)
		c.Next() // Process the request

		ignoreError := c.GetBool("ignoreError")

		// The model and provider-identity labels are read AFTER c.Next(), so they
		// carry whatever the request path resolved ("" for non-inference paths and
		// unresolved requests). Latency, request counts and failures share the same
		// two reads, so a (model, upstream) pair selected on a dashboard filters all
		// of them consistently.
		model := modelFromGinContext(c)
		upstream := upstreamFromGinContext(c)

		// Track request duration
		duration := time.Since(startTime).Seconds()
		m.RequestDuration.WithLabelValues(path, model, upstream).Observe(duration)

		// Track request count and errors.
		status := c.Writer.Status()
		statusText := http.StatusText(status)
		m.RequestCount.WithLabelValues(path, statusText, model, upstream).Inc()
		if !ignoreError && status >= 400 {
			m.ErrorCount.WithLabelValues(path, statusText).Inc()
		}
		// Unified failure attribution: count EVERY >=400 (including client-caused
		// rejections that ErrorCount drops via ignoreError) exactly once, split by
		// source/code/model so "broker vs upstream vs client, which model, what
		// reason" is a single query. resolveFailureSource uses an explicit handler
		// override when present, else derives the source from the ignoreError flag
		// and status.
		if status >= 400 {
			code := failureCodeFromGinContext(c)
			m.RecordFailure(resolveFailureSource(c, status, code, ignoreError), code, model, statusText, upstream)
		}
	}
}

// RecordTokens increments the cumulative input and output token counters.
// model is the per-request BOUNDED model label ("" lets a deployment-level
// external label backfill — see CtxKeyMetricModel); upstream is the BOUNDED
// provider identity that served it (see CtxKeyMetricUpstream). Both are ""
// only on paths that never reach PrepareHTTPRequest — a stamped request always
// carries a non-empty identity, "self" at the far end of the fallback chain, so
// do not query for provider_identity="" to mean "single upstream". Every
// Record* below takes the same pair, so no two counters can attribute the same
// request to different upstreams.
func (m *Metrics) RecordTokens(serviceType, model, upstream string, inputTokens, outputTokens int64) {
	if m == nil || m.InputTokensTotal == nil || m.OutputTokensTotal == nil {
		return
	}
	if inputTokens > 0 {
		m.InputTokensTotal.WithLabelValues(serviceType, model, upstream).Add(float64(inputTokens))
	}
	if outputTokens > 0 {
		m.OutputTokensTotal.WithLabelValues(serviceType, model, upstream).Add(float64(outputTokens))
	}
}

// RecordAudioSeconds increments the cumulative audio-seconds counter for
// duration-billed services. This is intentionally separate from RecordTokens —
// accumulating seconds into broker_input_tokens_total would skew the metric
// by orders of magnitude versus token-billed services on the same dashboard.
func (m *Metrics) RecordAudioSeconds(serviceType, model, upstream string, seconds int64) {
	if m == nil || m.AudioSecondsTotal == nil || seconds <= 0 {
		return
	}
	m.AudioSecondsTotal.WithLabelValues(serviceType, model, upstream).Add(float64(seconds))
}

// RecordWhitelistAudioSeconds mirrors RecordAudioSeconds for whitelisted users.
func (m *Metrics) RecordWhitelistAudioSeconds(serviceType, model, upstream string, seconds int64) {
	if m == nil || m.WhitelistAudioSecondsTotal == nil || seconds <= 0 {
		return
	}
	m.WhitelistAudioSecondsTotal.WithLabelValues(serviceType, model, upstream).Add(float64(seconds))
}

// RecordVideoBillingSkipped increments the counter of video requests served
// without billing because no duration could be resolved (alertable signal that
// an upstream response shape is unparsed).
func (m *Metrics) RecordVideoBillingSkipped() {
	if m == nil || m.VideoBillingSkippedTotal == nil {
		return
	}
	m.VideoBillingSkippedTotal.Inc()
}

// Reasons for RecordRoutingProofSkipped.
const (
	// RoutingProofSkipNoTLS: a direct centralized response arrived with no TLS
	// connection state to bind.
	RoutingProofSkipNoTLS = "no_tls"
	// RoutingProofSkipNoSidecarReport: targetTLSProxy is set but the in-enclave
	// shim reported no usable certificate fingerprint.
	RoutingProofSkipNoSidecarReport = "no_sidecar_report"
	// RoutingProofSkipSignError: evidence was present but signing itself failed.
	RoutingProofSkipSignError = "sign_error"
	// RoutingProofSkipDomainMismatch: the in-enclave shim reported dialing a host
	// other than service.upstreamDomain. The proof would be signed over one host's
	// certificate while serving_domain points verifiers at another, so every
	// verification would fail — with no other signal, since the fingerprint itself
	// was well-formed. Almost always broker config and shim env having drifted
	// apart (e.g. MINIMAX_BASE_URL changed for a domestic-site account).
	RoutingProofSkipDomainMismatch = "domain_mismatch"
	// RoutingProofSkipNoSidecarHost: the shim reported a certificate but no SNI, so
	// the broker cannot confirm it dialed the host it publishes as serving_domain.
	// Separate from domain_mismatch because the fix is different: this one is a shim
	// image predating the header, or a *_BASE_URL that is an IP literal or plaintext
	// URL — not two config files disagreeing.
	RoutingProofSkipNoSidecarHost = "no_sidecar_host"
	// RoutingProofSkipNoPollJob: an async video job never reached the poll
	// scheduler (no provider job id, scheduler disabled, or the job row could not
	// be written), so nothing will sign the final body the client was promised a
	// proof over. Distinct from sign_error because the fix is the scheduler
	// config or the shim's create response, not the TEE signer.
	RoutingProofSkipNoPollJob = "no_poll_job"
)

// RecordRoutingProofSkipped increments the counter of centralized-provider
// responses served without a TEE routing proof. Every call site is a place where
// the service continues to advertise verifiability it did not deliver for that
// response, so this must be alertable rather than log-only.
func (m *Metrics) RecordRoutingProofSkipped(reason string) {
	if m == nil || m.RoutingProofSkippedTotal == nil {
		return
	}
	m.RoutingProofSkippedTotal.WithLabelValues(reason).Inc()
}

// Reasons for RecordVideoTableMiss.
const (
	// VideoTableMissNextBucket: no exact row, but a longer bucket covered the
	// observation and was charged.
	VideoTableMissNextBucket = "next_bucket"
	// VideoTableMissUncovered: nothing at or above the observation exists for that
	// resolution, so the table maximum across every resolution was charged.
	VideoTableMissUncovered = "uncovered"
	// VideoTableMissTokenTier: a per_video_token model's tokenPriceTiers has no
	// row for the observed resolution, so the request is priced at the entry's
	// unscaled outputPrice — the advertised per-token ceiling, never an underbill,
	// but also not a price /v1/models publishes a row for, so whoever pays this
	// broker is pricing the same request from a fallback of their own. Fixed by
	// adding the row.
	//
	// Counted when the price is RESOLVED, which for this mode is when the create
	// comes back — before the vendor has rendered anything. A token-billed create
	// is always asynchronous, so a create that later fails, expires, or outlives
	// the poller is counted here and never billed. That over-counts by the
	// failure rate rather than by the miss rate: the gap it reports (an unpriced
	// tier) is real for every one of them.
	VideoTableMissTokenTier = "token_tier_uncovered"
)

// Reasons a video create could not be reserved for before forwarding.
const (
	// VideoReserveSkipUnknownVendor: the deployment names a vendor common/videospec
	// has no rules for, so nothing here can say what it will render. Fixed by
	// recording that vendor.
	VideoReserveSkipUnknownVendor = "unknown_vendor"
	// VideoReserveSkipUndeterminedDuration: the vendor's rules ARE recorded and say
	// this request does not determine the clip length — the vendor picks for itself
	// (DashScope omits an unreadable duration). Not a misconfiguration on its own,
	// but the fee is unknowable until the vendor reports it.
	VideoReserveSkipUndeterminedDuration = "undetermined_duration"
	// VideoReserveSkipUnpredictableUnits: the model bills in units this broker does
	// not predict — per_video_token, where the billable quantity is a token count
	// the vendor computes and reports back (Seedance). Unlike the two above,
	// recording a vendor's duration/tier rules does not by itself fix this: both are
	// known by the time this fires and neither gives the fee. Closing it takes a
	// vendor whose billable units follow from the request by a published rule, plus
	// an implementation of that rule here — until then this counts how much exposure
	// rides on the minimum locked balance alone.
	VideoReserveSkipUnpredictableUnits = "unpredictable_units"
)

// RecordVideoReserveSkipped increments the un-reserved-create counter.
func (m *Metrics) RecordVideoReserveSkipped(reason string) {
	if m == nil || m.VideoReserveSkippedTotal == nil {
		return
	}
	m.VideoReserveSkippedTotal.WithLabelValues(reason).Inc()
}

// RecordVideoTableMiss increments the per_unit_table miss counter.
func (m *Metrics) RecordVideoTableMiss(reason string) {
	if m == nil || m.VideoTableMissTotal == nil {
		return
	}
	m.VideoTableMissTotal.WithLabelValues(reason).Inc()
}

// RecordVideoPollTimedOut increments the counter of video poll jobs that hit
// MaxPollDuration without the provider ever reaching a terminal state.
func (m *Metrics) RecordVideoPollTimedOut() {
	if m == nil || m.VideoPollTimedOutTotal == nil {
		return
	}
	m.VideoPollTimedOutTotal.Inc()
}

// RecordVideoGenerationFailed increments the counter of video-generation requests where the
// provider reported a terminal status=failed, at create time or mid-poll.
func (m *Metrics) RecordVideoGenerationFailed() {
	if m == nil || m.VideoGenerationFailedTotal == nil {
		return
	}
	m.VideoGenerationFailedTotal.Inc()
}

// RecordRejection increments the rejected-request counter for the given reason.
// reason must be one of the Rejection* constants so the metric stays bounded.
// Safe to call before PrometheusInit (no-op when monitoring is disabled).
func (m *Metrics) RecordRejection(reason string) {
	if m == nil || m.RequestRejectedTotal == nil {
		return
	}
	m.RequestRejectedTotal.WithLabelValues(reason).Inc()
}

// RecordFailure increments the unified failure counter. source must be a
// FailureSource* constant and code a Rejection* constant or "" so the metric
// stays bounded. Safe to call before PrometheusInit (no-op when monitoring is
// disabled). Normally called only from TrackMetrics' single emit site.
func (m *Metrics) RecordFailure(source, code, model, status, upstream string) {
	if m == nil || m.FailureCount == nil {
		return
	}
	m.FailureCount.WithLabelValues(source, code, model, status, upstream).Inc()
}

// RecordWhitelistRequest increments the whitelist request counter for the given
// service type and model.
func (m *Metrics) RecordWhitelistRequest(serviceType, model, upstream string) {
	if m == nil || m.WhitelistRequestsTotal == nil {
		return
	}
	m.WhitelistRequestsTotal.WithLabelValues(serviceType, model, upstream).Inc()
}

// RecordWhitelistTokens increments the whitelist input and output token counters.
func (m *Metrics) RecordWhitelistTokens(serviceType, model, upstream string, inputTokens, outputTokens int64) {
	if m == nil || m.WhitelistInputTokensTotal == nil || m.WhitelistOutputTokensTotal == nil {
		return
	}
	if inputTokens > 0 {
		m.WhitelistInputTokensTotal.WithLabelValues(serviceType, model, upstream).Add(float64(inputTokens))
	}
	if outputTokens > 0 {
		m.WhitelistOutputTokensTotal.WithLabelValues(serviceType, model, upstream).Add(float64(outputTokens))
	}
}

// RecordTPS records the per-request output tokens per second as a histogram observation.
func (m *Metrics) RecordTPS(serviceType, model, upstream string, tps float64) {
	if m == nil || m.TokensPerSecond == nil || tps <= 0 {
		return
	}
	m.TokensPerSecond.WithLabelValues(serviceType, model, upstream).Observe(tps)
}

// RecordTPSFromContext calculates TPS from the request start time stored in context
// and records it. This is a convenience wrapper combining start-time extraction,
// duration calculation, and TPS recording.
func (m *Metrics) RecordTPSFromContext(ctx context.Context, serviceType, model, upstream string, outputTokens int64) {
	if outputTokens <= 0 {
		return
	}
	startTime, ok := ctx.Value(RequestStartTimeKey).(time.Time)
	if !ok {
		return
	}
	duration := time.Since(startTime).Seconds()
	if duration > 0 {
		m.RecordTPS(serviceType, model, upstream, float64(outputTokens)/duration)
	}
}
