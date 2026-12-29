package ctrl

import (
	"context"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/patrickmn/go-cache"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/internal/lora"
	"github.com/0glabs/0g-serving-broker/inference/internal/modalprice"
	"github.com/0glabs/0g-serving-broker/inference/internal/pricefeed"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// asyncDB is the interface for database operations used by the async job subsystem.
// The real *db.DB satisfies this interface. Tests can inject a mock implementation.
type asyncDB interface {
	CreateAsyncJob(job model.AsyncJob) error
	CreateAsyncJobWithBilling(job model.AsyncJob, req model.Request) error
	GetAsyncJob(jobID string) (model.AsyncJob, error)
	UpdateAsyncJobStatus(jobID string, status model.AsyncJobStatus, responseBody []byte, responseHeaders []byte, errorMessage string) error
	MarkProcessingAsyncJobsAsFailed() error
	DeleteExpiredAsyncJobs() error
	UpdateAsyncJobExpiry(jobID string, expiresAt *time.Time) error
	CompleteAsyncJobWithBilling(jobID string, responseBody []byte, responseHeaders []byte, expiresAt *time.Time, requestHash string, outputFee string, totalFee string, outputCount int64) error
	StoreSealedAsyncResult(jobID string, frame, ciphertext []byte) error
}

// videoPollDB is the interface for database operations used by the video-generation
// poll-to-completion scheduler. The real *db.DB satisfies this interface. Tests can inject a
// mock implementation. See docs/design/video-generation-async-billing.md.
type videoPollDB interface {
	CreateVideoPollJob(job model.VideoPollJob) error
	// GetVideoPollJobChatKey returns the signature-lookup handle for a COMPLETED
	// video job, or "" when there is none safe to hand back. Read on the video
	// STATUS passthrough only, so the handle can be replayed — see
	// Ctrl.VideoJobChatKey.
	GetVideoPollJobChatKey(providerJobID string) (string, error)
	ClaimDueVideoPollJobs(limit int, leaseWindow time.Duration) ([]model.VideoPollJob, error)
	// claimAttempts fences every write below against a stale worker whose lease already
	// expired and was reclaimed by someone else: it must be the Attempts value observed on
	// the specific claim this caller is acting on (i.e. what ClaimDueVideoPollJobs returned),
	// not a value re-read from the row. See db.RescheduleVideoPollJob's doc comment.
	RescheduleVideoPollJob(id uint64, claimAttempts int, nextPollAt time.Time) error
	// seconds/unit/rateClass mirror UpdateRequestVideoBilling's convention (video.go's sync
	// path): the Request row stores raw output seconds with the resolution as rate_class, not
	// the resolution-weighted billable count. See db.CompleteVideoPollJobWithBilling's doc
	// comment.
	CompleteVideoPollJobWithBilling(id uint64, claimAttempts int, requestHash, outputFee, fee string, seconds int64, unit, rateClass string) error
	// CompleteVideoPollJobWhitelisted is CompleteVideoPollJobWithBilling's counterpart for
	// whitelisted jobs (model.VideoPollJob.IsWhitelisted): it never touches a Request row —
	// whitelisted traffic creates none — the caller records usage into hourly_usage_stat
	// itself, only after this call succeeds. See db.CompleteVideoPollJobWhitelisted's doc
	// comment.
	CompleteVideoPollJobWhitelisted(id uint64, claimAttempts int) error
	// FailVideoPollJob/TimeOutVideoPollJob return ErrVideoPollJobAlreadyResolved (not nil) on a
	// lost fencing race, distinguishing "I actually won this write" from "someone else already
	// resolved it" — needed so a whitelisted-job caller knows when it is safe to record usage
	// without double-counting. See db.FailVideoPollJob's doc comment. Both also release the
	// in-flight reserve on requestHash's row in the same transaction — these are two of the
	// four ways a poll job leaves the unresolved state, and a reserve must not outlive one.
	FailVideoPollJob(id uint64, claimAttempts int, requestHash, errMsg string) error
	TimeOutVideoPollJob(id uint64, claimAttempts int, requestHash, errMsg string) error
	DeleteExpiredVideoPollJobs(retention time.Duration) error
}

// reconciliationDB is the interface for database operations used by whitelisted-usage
// reconciliation recording (recordWhitelistedUsage). The real *db.DB satisfies this
// interface. Tests can inject a mock implementation.
type reconciliationDB interface {
	AccumulateHourlyUsage(row model.HourlyUsageStat) error
	// AccumulateHourlyUsageOnLiveConn is used by a tool service's background
	// writer, which must tell a row not sent from one that may have counted.
	AccumulateHourlyUsageOnLiveConn(row model.HourlyUsageStat) error
}

// videoJobOwnerDB is the interface for persisting and looking up the (provider job id ->
// creator address) mapping that authorizes GET /videos/{id} and GET /videos/{id}/content —
// see model.VideoJobOwner and issue #591. The real *db.DB satisfies this interface. Tests can
// inject a mock implementation.
type videoJobOwnerDB interface {
	CreateVideoJobOwner(providerJobID, userAddress, upstream string) error
	GetVideoJobOwner(providerJobID string) (model.VideoJobOwner, error)
	DeleteExpiredVideoJobOwners(retention time.Duration) error
}

type Ctrl struct {
	mu               sync.RWMutex
	db               *db.DB
	asyncDB          asyncDB
	videoPollDB      videoPollDB
	reconciliationDB reconciliationDB
	videoJobOwnerDB  videoJobOwnerDB
	contract         *providercontract.ProviderContract
	svcCache         *cache.Cache
	logger           log.Logger
	// metrics is this instance's broker metrics; nil when monitoring is off.
	metrics *monitor.Metrics
	// toolUsage writes a tool service's reconciliation usage in the background;
	// nil on other service types, which write it as each request ends.
	toolUsage *toolUsage
	// mismatchLimiter blocks callers repeatedly requesting a model this instance
	// does not serve; see MismatchLimiter.
	mismatchLimiter     *ModelMismatchLimiter
	mismatchLimiterOnce sync.Once

	autoSettleBufferTime time.Duration
	minSettlementFee     *big.Int

	Service           config.Service
	cacheTokenBilling config.CacheTokenBillingConfig
	modalityPricing   *modalprice.Published
	tieredPricing     config.TieredPricingConfig
	priceFeed         config.PriceFeedConfig
	concurrencyLimit  config.ConcurrencyLimitConfig

	// allowTokenBilledSTT gates billSpeechToTextByTokens. Defaults to false
	// because the requests.input_count column conflates seconds (whisper)
	// and tokens (gpt-4o-transcribe) until issue #530 lands. See
	// updateSpeechToTextWithUsage docstring and #530 for the trade-off.
	allowTokenBilledSTT bool

	// priceCache holds the latest wei prices derived from the live 0G/USD
	// rate.  Non-nil only when Service.PriceDenomination == "USD".  Written
	// by the PriceUpdateProcessor, read by GetCachedService to overlay
	// USD-derived prices onto the otherwise-stale on-chain service record.
	priceCache *pricefeed.Cache

	// contractWriteMu serialises all on-chain service writes (SyncService
	// and SyncServicePrices).  Prevents racing nonces when the
	// PriceUpdateProcessor and a SyncService caller run concurrently.
	contractWriteMu sync.Mutex

	// lastPushedInputPrice / lastPushedOutputPrice cache the wei values the
	// broker most recently wrote to chain, so subsequent drift checks can
	// short-circuit without an eth_call.  Reset to nil on process restart,
	// in which case SyncServicePrices falls back to reading on-chain.
	// Guarded by contractWriteMu.
	lastPushedInputPrice  *big.Int
	lastPushedOutputPrice *big.Int

	teeService          *tee.TeeService
	chatCacheExpiration time.Duration

	// hooks is what this provider type adds to the shared path; read through
	// providerHooks(), never directly.
	hooks providerHooks

	// spmlVerdictFilter, when true, records the Spml verifier's ZG-Verdict
	// per request and gates settlement on it (gateSettlementWithSpml). Set
	// from providerType "spml"; inert for every other provider type.
	spmlVerdictFilter bool
	// spmlAttestor is the Phase-2 attestation loop (nil = attestation off);
	// it supplies the live TLS pin and the settlement/invoice gate.
	spmlAttestor *spmlAttestor
	// spmlAttCache memoises the relayed spml attestation (see attestation_relay.go).
	spmlAttCache *spmlAttestationCache
	// spmlVoucherCache memoises relayed vouchers per payee (see payout_relay.go).
	spmlVoucherCache spmlVoucherCache
	// spmlVerifierAddress, when non-nil, is the verifier's secp256k1 signing
	// address (cfg.Spml.VerifierAddress). A verdict is then only recorded if
	// ZG-Verdict-Sig recovers to this address over the verdict + request hash —
	// the verdict decides settlement, so it must be authenticated. nil = legacy
	// trust-the-header mode.
	spmlVerifierAddress *common.Address
	// spmlStrictVerdict records INVALID_SIG (settlement-excluded) for
	// responses whose verdict is missing/unverifiable, so header stripping
	// can't launder a REJECT. Only meaningful with spmlVerifierAddress set.
	spmlStrictVerdict bool
	// spmlRejectGates decides whether a REJECT withholds settlement or is
	// only recorded (see config.Spml.RejectGatesSettlement — off while the
	// LDD thresholds are uncalibrated). INVALID_SIG and VOID withhold either
	// way.
	spmlRejectGates bool
	// spmlPendingMaxAge bounds how long strict mode keeps a request parked
	// that the spml has no audit record of (config
	// Spml.PendingMaxAgeSeconds); past it the request is voided. 0 = never.
	// With payout on it also bounds the park of a payable request that has
	// no node attribution; past it that one settles unattributed.
	spmlPendingMaxAge time.Duration
	// spmlVerifierURL, when non-empty, is where settlement fetches the
	// batch's final verdicts (POST {url}/v1/settlement/check) before
	// deciding to settle — required to resolve PENDING verdicts from the
	// verifier's non-blocking mode. Empty = decide on recorded verdicts only.
	spmlVerifierURL string
	// spmlCheckWaitMs is forwarded as wait_ms on the settlement check: how
	// long the verifier may hold the request waiting for in-flight audits.
	spmlCheckWaitMs int
	// spmlPayoutEnabled drives the SPML voucher flow: after settlement the
	// broker accumulates each settled request's fee onto its node's
	// cumulative and invoices the verifier for signed PayoutVouchers.
	spmlPayoutEnabled bool
	// spmlVerifierCutBps is the spml's cut in basis points of each newly
	// settled amount (the on-chain cut cap independently bounds it).
	spmlVerifierCutBps int64
	// spmlPayees remembers the payout addresses already listed on-chain
	// (allowSpmlNode is permanent), so each costs one lookup per process.
	spmlPayees sync.Map
	// spmlPayeesSwept is set once every payee the spml has vouched for is
	// known to be listed; false (a fresh process, or a listing that failed)
	// makes the next round sweep the spml's voucher list (sweepSpmlPayees).
	spmlPayeesSwept atomic.Bool
	// ensureSpmlNode lists a payee on-chain if missing; nil means the
	// contract's own EnsureSpmlNode. A field so tests can stand in for the chain.
	ensureSpmlNode func(ctx context.Context, node common.Address) (bool, error)

	// Session validation cache
	sessionCache *cache.Cache

	// Contract data caches to avoid frequent contract calls
	contractAccountCache *cache.Cache // Cache for user account data from contract
	serviceCache         *cache.Cache // Cache for service data from contract

	// Service sync flag to ensure SyncService is only called once.  Used as
	// a once-guard via CompareAndSwap; kept as its own atomic rather than
	// piggybacking on c.mu because (a) user-account callers hold c.mu and
	// have no business contending with the service-sync path, and (b) the
	// intent is unambiguous as an atomic.
	serviceSynced atomic.Bool

	// Shared HTTP client for backend requests to enable connection reuse
	httpClient *http.Client

	// Log configuration
	logPath      string
	brokerLogDir string
	eventLogDir  string

	// Whitelist for users that bypass billing
	whitelistUsers map[string]struct{}

	// toolTimeout overrides toolServerTimeout in tests.
	toolTimeout time.Duration

	// userUsageStats gates the per-wallet daily usage feature (settlement-time
	// upsert into user_daily_stat + the /v1/admin/usage/daily read endpoint).
	userUsageStats config.UserUsageStatsConfig

	// Async processing
	asyncMu         sync.RWMutex // protects asyncEnabled + asyncJobQueue against send-on-closed-channel during shutdown
	asyncJobQueue   chan asyncJobParams
	asyncResultTTL  time.Duration
	asyncJobTimeout time.Duration
	asyncEnabled    bool
	asyncCancel     context.CancelFunc // cancels worker and cleanup goroutines
	asyncWg         sync.WaitGroup     // tracks running worker goroutines

	// Video-generation poll-to-completion scheduler (see
	// docs/design/video-generation-async-billing.md). All scheduling state lives in the
	// video_poll_job table, not in memory — the scanner goroutines below are stateless
	// pollers, not per-job workers, so a restart loses nothing.
	//
	// videoPollEnabled is an atomic.Bool (not a plain bool) because, unlike asyncEnabled
	// (guarded by asyncMu), it is read from arbitrary request-handling goroutines
	// (deferVideoBillingToPoll) concurrently with Init/ShutdownVideoPollScheduler writing it.
	// videoPollCfg itself is written once at startup before any request traffic is served and
	// never mutated again, matching the same already-unguarded, accepted pattern as
	// asyncResultTTL/asyncJobTimeout above.
	// videoPollCtx is the parent context for in-flight poll HTTP requests (doVideoPollRequest);
	// it is canceled by videoPollCancel in ShutdownVideoPollScheduler so a slow/hung poll
	// round-trip is interrupted immediately at shutdown instead of running to its own
	// PollRequestTimeout. Left nil when the scheduler was never initialized (e.g. some unit
	// tests construct a *Ctrl directly) — callers must fall back to context.Background() via
	// videoPollBaseCtx rather than assume it is always set.
	videoPollEnabled atomic.Bool

	// proofSkipLogged throttles the "no routing proof for this response" errors,
	// keyed by reason and by whatever detail distinguishes one cause from another
	// (the reported host, for drift). Every one of these conditions is static — a
	// stale sidecar image, a plaintext base URL, two config files disagreeing — so
	// none self-heals between requests, and logging per response would recreate the
	// log-volume failure broker_routing_proof_skipped_total exists to replace. The
	// counter carries the rate; the log only has to carry the diagnosis.
	//
	// Time-windowed rather than log-once so a condition that is fixed and later
	// recurs is still reported, and keyed by detail so drifting to a SECOND wrong
	// host is not swallowed by the first.
	proofSkipLogged sync.Map // string -> time.Time
	// proofSkipKeys approximates proofSkipLogged's size so it can be bounded; exact
	// agreement with the map under concurrency is not needed for a throttle.
	proofSkipKeys   atomic.Int64
	videoPollCfg    config.VideoPollConfig
	videoPollCtx    context.Context
	videoPollCancel context.CancelFunc
	videoPollWg     sync.WaitGroup

	// LoRA manager for fine-tuned model serving (nil if LoRA not enabled)
	loraManager *lora.Manager

	// imageStore persists generated/edited image bytes locally for URL-format responses.
	imageStore *imageStore
}

func New(
	db *db.DB,
	contract *providercontract.ProviderContract,
	cfg *config.Config,
	svcCache *cache.Cache,
	teeService *tee.TeeService,
	priceCache *pricefeed.Cache,
	logger log.Logger,
) *Ctrl {
	// Extract log path from logger config
	logPath := ""
	if cfg.Logger != nil && cfg.Logger.Path != "" {
		logPath = cfg.Logger.Path
	}

	// Extract log directories for components
	brokerLogDir := cfg.LogPaths.BrokerLogDir
	eventLogDir := cfg.LogPaths.EventLogDir
	if brokerLogDir == "" {
		brokerLogDir = "/var/log/inference"
	}
	if eventLogDir == "" {
		eventLogDir = "/var/log/event"
	}

	imageCacheDir := cfg.LogPaths.BrokerLogDir
	if imageCacheDir == "" {
		imageCacheDir = "/var/log/inference"
	}
	imageCacheDir += "/image_cache"
	// Keep images alive at least as long as the async result that references them.
	// Otherwise a completed async job can return broker URLs whose backing files
	// have already been evicted, producing a 404 before the job row itself expires.
	imageTTL := cfg.ChatCacheExpiration
	if asyncTTL := cfg.Async.ResultTTL; asyncTTL > imageTTL {
		imageTTL = asyncTTL
	}
	imgStore, err := newImageStore(imageCacheDir, imageTTL)
	if err != nil {
		logger.Warnf("Failed to initialize image store at %q, image URL serving disabled: %v", imageCacheDir, err)
		imgStore = nil
	} else {
		if imgStore.purgeErr != nil {
			// ReadDir failed (permissions, stale NFS handle, etc.). Without this
			// log, leftover per-key directories would accumulate forever without
			// any signal to operators — files expire in memory but never on disk.
			logger.Warnf("image store: could not scan %q for leftover directories at startup: %v. "+
				"Disk usage will grow unbounded until the dir is readable again.",
				imageCacheDir, imgStore.purgeErr)
		}
		if imgStore.purgedAtStart > 0 {
			// Loud on purpose: if this number is non-zero on a shared-volume deployment
			// (not supported but configurable at the k8s layer), it means we just
			// deleted another broker replica's live image files.
			logger.Infof("image store: purged %d leftover directory(ies) at %q from previous run. "+
				"If this broker shares %q with another replica, live files have been destroyed — "+
				"image_cache must be per-process (use a local volume, not ReadWriteMany).",
				imgStore.purgedAtStart, imageCacheDir, imageCacheDir)
		}
	}

	// Sanity-check service.servingUrl — buildURLResponse concatenates it with
	// ServicePrefix, so a value that already contains ServicePrefix would
	// produce a doubled path (e.g. https://host/v1/proxy/v1/proxy/images/...).
	// Not dangerous but an unreachable URL, and easy to miss in logs. Check
	// once at startup rather than on every request.
	if cfg.Service.ServingURL != "" && strings.Contains(cfg.Service.ServingURL, constant.ServicePrefix) {
		logger.Warnf("service.servingUrl %q already contains %q; URLs emitted for response_format=url will have a doubled path prefix. "+
			"Set servingUrl to the scheme+host only (e.g. https://example.com).",
			cfg.Service.ServingURL, constant.ServicePrefix)
	}

	minSettlementFee := new(big.Int)
	if cfg.Settlement.MinSettlementFee != "" {
		if _, ok := minSettlementFee.SetString(cfg.Settlement.MinSettlementFee, 10); !ok {
			logger.Errorf("Invalid minSettlementFee value: %q, per-user filter disabled", cfg.Settlement.MinSettlementFee)
		}
	}

	// teeml adds nothing to the shared path; spml adds the spml's.
	var hooks providerHooks = noHooks{}
	var spml *spmlSetup
	if cfg.Service.IsSPML() {
		spml = newSPMLSetup(cfg, teeService, logger)
		hooks = spml.hooks
	}

	p := &Ctrl{
		autoSettleBufferTime: cfg.Interval.AutoSettleBufferTime,
		minSettlementFee:     minSettlementFee,
		db:                   db,
		asyncDB:              db,
		videoPollDB:          db,
		reconciliationDB:     db,
		videoJobOwnerDB:      db,
		contract:             contract,
		Service:              cfg.Service,
		cacheTokenBilling:    cfg.CacheTokenBilling,
		modalityPricing:      cfg.ModalityPricing,
		tieredPricing:        cfg.TieredPricing,
		priceFeed:            cfg.PriceFeed,
		concurrencyLimit:     cfg.ConcurrencyLimit,
		userUsageStats:       cfg.UserUsageStats,
		allowTokenBilledSTT:  cfg.AllowTokenBilledSpeechToText,
		priceCache:           priceCache,
		svcCache:             svcCache,
		teeService:           teeService,
		hooks:                hooks,
		spmlAttCache:         &spmlAttestationCache{ttl: constant.SpmlAttestationRelayTTL},
		chatCacheExpiration:  cfg.ChatCacheExpiration,
		logger:               logger,
		// Initialize session cache with 5 minute expiration and cleanup every 10 minutes
		sessionCache: cache.New(5*time.Minute, 10*time.Minute),
		// Initialize contract data caches with appropriate expiration times
		contractAccountCache: cache.New(accountCacheTTL, accountCacheCleanupInterval),
		serviceCache:         cache.New(15*time.Minute, 20*time.Minute), // Cache service data for 15 minutes
		logPath:              logPath,
		brokerLogDir:         brokerLogDir,
		eventLogDir:          eventLogDir,
		// Initialize shared HTTP client with connection pooling
		// Optimized for single backend container with many concurrent users
		// Timeouts are configurable via providerHttp config for different GPU/model requirements
		httpClient: &http.Client{
			Timeout:       cfg.ProviderHttp.TotalTimeout, // Overall request timeout
			CheckRedirect: sameOriginRedirectsOnly,
			Transport: &http.Transport{
				// Connection pool settings for high concurrency scenarios
				MaxIdleConns:          200,                                    // Increased total idle connections to handle more concurrent users
				MaxIdleConnsPerHost:   200,                                    // Idle connections per host (critical for single backend)
				MaxConnsPerHost:       500,                                    // Limit max active connections to prevent resource exhaustion
				IdleConnTimeout:       90 * time.Second,                       // How long idle connections stay open
				TLSHandshakeTimeout:   10 * time.Second,                       // TLS handshake timeout
				ResponseHeaderTimeout: cfg.ProviderHttp.ResponseHeaderTimeout, // Time to wait for response headers
				ExpectContinueTimeout: 1 * time.Second,                        // Time to wait for 100-continue response
				DisableKeepAlives:     false,                                  // Enable connection reuse (critical)
				DisableCompression:    false,                                  // Allow gzip compression
				ForceAttemptHTTP2:     false,                                  // Use HTTP/1.1 for stability
				TLSClientConfig:       hooks.upstreamTLS(),
			},
		},
		// Initialize whitelist users map
		whitelistUsers: make(map[string]struct{}),
		imageStore:     imgStore,
	}

	// A tool service's one upstream is the tool server, which closes a connection
	// idle for a minute: let the broker drop it first, so the tool server's idle
	// close never races a call (a POST is not retried; it would be a 502 counted
	// against the provider).
	if cfg.Service.Type == constant.ServiceTypeTool {
		if t, ok := p.httpClient.Transport.(*http.Transport); ok {
			t.IdleConnTimeout = toolIdleConnTimeout
		}
		p.toolUsage = newToolUsage(
			func(r model.HourlyUsageStat) error { return p.reconciliationDB.AccumulateHourlyUsageOnLiveConn(r) },
			logger, toolUsageFlushInterval)
		p.toolUsage.start()
	}

	// Initialize whitelist from config
	if cfg.Whitelist.Enabled {
		validCount := 0
		for _, addr := range cfg.Whitelist.UserAddresses {
			// Validate Ethereum address format before adding
			if !isValidEthereumAddress(addr) {
				logger.Warnf("Whitelist: invalid address format '%s', skipping", addr)
				continue
			}
			// Convert to lowercase for case-insensitive comparison
			normalizedAddr := strings.ToLower(addr)
			p.whitelistUsers[normalizedAddr] = struct{}{}
			logger.Infof("Whitelist: added user %s", addr)
			validCount++
		}
		if validCount > 0 {
			logger.Infof("Whitelist: enabled with %d valid users", validCount)
		} else {
			logger.Warn("Whitelist: enabled but no valid addresses configured")
		}
	} else {
		logger.Info("Whitelist: disabled")
	}

	if spml != nil {
		spml.apply(p, cfg, logger)
	}

	p.warnRulesNameMismatches()

	return p
}

// GetLogPath returns the configured log file path
func (c *Ctrl) GetLogPath() string {
	return c.logPath
}

// ProviderAddress returns the provider's on-chain address.
func (c *Ctrl) ProviderAddress() string {
	return c.contract.ProviderAddress
}

// GetServiceConfig returns the service configuration from the YAML config.
func (c *Ctrl) GetServiceConfig() config.Service {
	return c.Service
}

// GetConcurrencyLimitConfig returns the concurrency/rate limit configuration.
func (c *Ctrl) GetConcurrencyLimitConfig() config.ConcurrencyLimitConfig {
	return c.concurrencyLimit
}

// SetMetrics sets this instance's broker metrics. Call it before serving; nil
// (the default) leaves monitoring off.
func (c *Ctrl) SetMetrics(m *monitor.Metrics) {
	c.metrics = m
	if c.toolUsage != nil && m != nil {
		m.EnableToolUsageMetrics()
		c.toolUsage.setFailureCounter(m.CountToolUsageWriteFailures)
	}
}

// ShutdownToolUsage writes a tool service's reconciliation usage still in memory
// and stops its background writes. Call it after the server has stopped serving.
// No-op on other service types.
func (c *Ctrl) ShutdownToolUsage() {
	if c.toolUsage != nil {
		c.toolUsage.close(toolUsageCloseTimeout)
	}
}

// Metrics returns this instance's broker metrics, nil when monitoring is off.
func (c *Ctrl) Metrics() *monitor.Metrics {
	return c.metrics
}

// GetTieredPricingConfig returns the tiered pricing configuration.
func (c *Ctrl) GetTieredPricingConfig() config.TieredPricingConfig {
	return c.tieredPricing
}

// GetModalityPricingConfig returns the service-level modality price shape
// (nil when unset).
func (c *Ctrl) GetModalityPricingConfig() *modalprice.Published {
	return c.modalityPricing
}

// GetCacheTokenBillingConfig returns the cache token billing configuration.
func (c *Ctrl) GetCacheTokenBillingConfig() config.CacheTokenBillingConfig {
	return c.cacheTokenBilling
}

// GetPriceFeedConfig returns the price-feed configuration.
func (c *Ctrl) GetPriceFeedConfig() config.PriceFeedConfig {
	return c.priceFeed
}

// GetPriceCache returns the in-memory wei-price cache, or nil if the service
// is not USD-denominated.  Exposed for the PriceUpdateProcessor.
func (c *Ctrl) GetPriceCache() *pricefeed.Cache {
	return c.priceCache
}

// GetPriceFeedSnapshot returns a snapshot of the in-memory wei-price +
// rate cache together with the configured staleness threshold and update
// interval, plus a boolean indicating whether the service is USD-denominated
// at all.
//
// Callers (e.g. the /v1/models handler) use this to surface the current
// rate, staleness state, and the next expected refresh to SDK clients
// without needing to reason about USD-vs-NATIVE mode themselves: if
// isUSD=false the snapshot should be ignored; if isUSD=true and
// snap.Populated is false the feed hasn't bootstrapped yet.
func (c *Ctrl) GetPriceFeedSnapshot() (snap pricefeed.Snapshot, stalenessThreshold, updateInterval time.Duration, isUSD bool) {
	if !c.Service.IsUSDDenominated() || c.priceCache == nil {
		return pricefeed.Snapshot{}, 0, 0, false
	}
	return c.priceCache.Get(), c.priceFeed.StalenessThreshold, c.priceFeed.UpdateInterval, true
}

// InvalidateServiceCache clears the cached on-chain service record so the
// next GetCachedService call re-reads from the contract.  Called by the
// PriceUpdateProcessor after pushing a new price on-chain.
func (c *Ctrl) InvalidateServiceCache() {
	c.serviceCache.Delete(serviceCacheKey)
}

// IsWhitelistedUser checks if the user address is in the whitelist.
//
// Whitelist users bypass all billing and contract verification including:
//   - Contract account validation (GetUserAccount)
//   - Acknowledged status checks
//   - TeeSignerAcknowledged checks
//   - Balance validation
//   - Fee calculation and charging
//   - Database request logging (CreateRequest)
//
// Security: Session validation is still required for all users including whitelist.
// This ensures the request comes from a legitimate holder of the private key.
//
// Returns true if the address (case-insensitive) is in the whitelist.
func (c *Ctrl) IsWhitelistedUser(userAddress string) bool {

	if len(c.whitelistUsers) == 0 {
		return false
	}
	// Case-insensitive comparison
	normalizedAddr := strings.ToLower(userAddress)
	_, exists := c.whitelistUsers[normalizedAddr]
	return exists
}

// isValidEthereumAddress validates Ethereum address format
// Valid format: 0x prefix followed by 40 hexadecimal characters
func isValidEthereumAddress(addr string) bool {
	// Check length: "0x" + 40 hex chars = 42 total
	if len(addr) != 42 {
		return false
	}

	// Check 0x prefix (case-insensitive)
	if !strings.HasPrefix(strings.ToLower(addr), "0x") {
		return false
	}

	// Check all characters after 0x are hexadecimal
	for _, c := range addr[2:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}

	return true
}

// GetComponentLogDir returns the log directory for the specified component
func (c *Ctrl) GetComponentLogDir(component string) string {
	switch component {
	case "broker":
		return c.brokerLogDir
	case "event":
		return c.eventLogDir
	default:
		return c.brokerLogDir // Default to broker
	}
}
