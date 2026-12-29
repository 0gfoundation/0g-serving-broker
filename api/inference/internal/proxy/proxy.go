package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/gin-contrib/cors"
	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
	"github.com/0glabs/0g-serving-broker/inference/internal/overload"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

type Proxy struct {
	ctrl   *ctrl.Ctrl
	logger log.Logger
	// metrics is this instance's broker metrics (ctrl's), nil when monitoring is off.
	metrics *monitor.Metrics

	allowOrigins              []string
	serviceRoutesLock         sync.RWMutex
	serviceTarget             string
	serviceType               string
	serviceGroup              *gin.RouterGroup
	rateLimiter               *middleware.RateLimiter
	concurrencyLimiter        *middleware.ConcurrencyLimiter
	perUserConcurrencyLimiter *middleware.PerUserConcurrencyLimiter
	perUserRateLimiter        *middleware.PerUserRateLimiter
	perUserTPMLimiter         *middleware.PerUserTPMLimiter
	perUserIPMLimiter         *middleware.PerUserTPMLimiter

	// fileParseLimiter caps the file-parse calls in flight on a tool service.
	fileParseLimiter *middleware.ConcurrencyLimiter
	// A tool body (of any size) must arrive within largeBodyGrace plus its length
	// at largeBodyMinRate bytes a second; see limitLargeBodyRead.
	largeBodyMinRate        int64
	largeBodyGrace          time.Duration
	largeBodyDeadlineFailed sync.Once

	// imageServeLimiter throttles the unauthenticated /v1/proxy/images/{key}/{i}
	// endpoint per-client-IP. The endpoint bypasses session auth (UUID-as-token
	// model), so a bandwidth-amplification bound is the only defence against a
	// caller hammering a single chatKey. Reuses PerUserRateLimiter with IP as
	// the key — see handleImageServeRoute.
	imageServeLimiter *middleware.PerUserRateLimiter

	// rejections records and periodically summarizes rejected requests. It
	// replaces the per-request rejection warnings (one log line per rejection,
	// unbounded under a flood) with a Prometheus counter plus a bounded
	// periodic summary log. See rejection.go.
	rejections *rejectionAggregator

	// overloadGuard is nil unless overloadGuard.enabled; see SetOverloadGuard.
	overloadGuard *overload.Guard
}

func New(ctrl *ctrl.Ctrl, engine *gin.Engine, allowOrigins []string, concurrencyConfig config.ConcurrencyLimitConfig, logger log.Logger) *Proxy {
	// Ensure allowOrigins is not empty
	if len(allowOrigins) == 0 {
		allowOrigins = []string{"*"}
	}

	// Apply defaults if not configured
	if concurrencyConfig.MaxGlobalConcurrent <= 0 {
		concurrencyConfig.MaxGlobalConcurrent = 20
	}
	if concurrencyConfig.MaxPerUserConcurrent <= 0 {
		concurrencyConfig.MaxPerUserConcurrent = 5
	}
	if concurrencyConfig.MaxFileParseConcurrent <= 0 {
		concurrencyConfig.MaxFileParseConcurrent = 8
	}

	// Resolve per-address overrides into one map per limiter dimension. Keys are
	// lowercase addresses; only dimensions whose global limiter is enabled below
	// will actually consult these maps.
	contextLength := 0
	if ctrl.Service.ModelInfo != nil {
		contextLength = ctrl.Service.ModelInfo.ContextLength
	}
	concOverrides, rpmOverrides, tpmOverrides, ipmOverrides := buildPerUserOverrides(
		concurrencyConfig.PerUserOverrides, contextLength, logger)

	p := &Proxy{
		allowOrigins: allowOrigins,
		ctrl:         ctrl,
		logger:       logger,
		metrics:      ctrl.Metrics(),
		serviceGroup: engine.Group(constant.ServicePrefix),
		// Configure rate limiter: 15 requests per second with burst of 20
		rateLimiter: middleware.NewRateLimiter(rate.Limit(15), 20),
		// Configure concurrency limiter to match backend GPU capacity
		concurrencyLimiter:        middleware.NewConcurrencyLimiter(concurrencyConfig.MaxGlobalConcurrent),
		perUserConcurrencyLimiter: middleware.NewPerUserConcurrencyLimiter(concurrencyConfig.MaxPerUserConcurrent, concOverrides),
		fileParseLimiter:          middleware.NewConcurrencyLimiter(concurrencyConfig.MaxFileParseConcurrent),
		largeBodyMinRate:          largeBodyMinRate,
		largeBodyGrace:            largeBodyReadGrace,
	}

	// Initialize per-user rate limiter if configured
	if concurrencyConfig.PerUserRPM > 0 {
		burst := concurrencyConfig.PerUserBurst
		if burst <= 0 {
			burst = 10
		}
		p.perUserRateLimiter = middleware.NewPerUserRateLimiter(concurrencyConfig.PerUserRPM, burst, rpmOverrides)
		logger.Infof("Per-user rate limit: %d RPM, burst=%d", concurrencyConfig.PerUserRPM, burst)
	}

	// Initialize per-user TPM (tokens-per-minute) limiter if configured
	if concurrencyConfig.PerUserTPM > 0 {
		tpmBurst := concurrencyConfig.PerUserTPMBurst
		if tpmBurst <= 0 {
			tpmBurst = concurrencyConfig.PerUserTPM / 6 // default burst = 10 seconds worth of tokens
			if tpmBurst <= 0 {
				tpmBurst = 1
			}
		}
		// Ensure burst >= context_length so a single max-context request doesn't
		// drive the bucket deeply negative and cause excessive lockout.
		if contextLength > tpmBurst {
			logger.Infof("TPM burst %d < context_length %d, raising burst to context_length",
				tpmBurst, contextLength)
			tpmBurst = contextLength
		}
		p.perUserTPMLimiter = middleware.NewPerUserTPMLimiter(concurrencyConfig.PerUserTPM, tpmBurst, tpmOverrides)
		logger.Infof("Per-user token limit: %d TPM, burst=%d", concurrencyConfig.PerUserTPM, tpmBurst)
	}

	// Initialize per-user IPM (images-per-minute) limiter if configured
	if concurrencyConfig.PerUserIPM > 0 {
		ipmBurst := concurrencyConfig.PerUserIPMBurst
		if ipmBurst <= 0 {
			ipmBurst = concurrencyConfig.PerUserIPM / 6 // default burst = 10 seconds worth of images
			if ipmBurst <= 0 {
				ipmBurst = 1
			}
		}
		p.perUserIPMLimiter = middleware.NewPerUserTPMLimiter(concurrencyConfig.PerUserIPM, ipmBurst, ipmOverrides)
		logger.Infof("Per-user image limit: %d IPM, burst=%d", concurrencyConfig.PerUserIPM, ipmBurst)
	}

	// Warn about overrides that target a globally-disabled dimension: they were
	// parsed and Info-logged, but no limiter consults them, so they silently take
	// no effect. Surfacing this prevents an operator from believing a partner was
	// uplifted when the corresponding global limit is off.
	if len(rpmOverrides) > 0 && p.perUserRateLimiter == nil {
		logger.Warnf("PerUserOverride: %d RPM override(s) set but perUserRPM is disabled (0); they will NOT take effect", len(rpmOverrides))
	}
	if len(tpmOverrides) > 0 && p.perUserTPMLimiter == nil {
		logger.Warnf("PerUserOverride: %d TPM override(s) set but perUserTPM is disabled (0); they will NOT take effect", len(tpmOverrides))
	}
	if len(ipmOverrides) > 0 && p.perUserIPMLimiter == nil {
		logger.Warnf("PerUserOverride: %d IPM override(s) set but perUserIPM is disabled (0); they will NOT take effect", len(ipmOverrides))
	}

	// Per-IP limit for the unauthenticated image-serve route. Chosen loose so
	// legitimate browser tabs re-fetching a few images do not trip: 120 RPM
	// with a 30-request burst. Bandwidth-amplification is bounded at roughly
	// 120 * image_size per IP per minute; tighten via config if ever needed.
	// Keyed by client IP; the IP field lives outside the per-user keyspace so
	// it never starves user-scoped limits.
	p.imageServeLimiter = middleware.NewPerUserRateLimiter(120, 30, nil)

	p.rejections = newRejectionAggregator(logger, rejectionFlushInterval)

	logger.Infof("Concurrency limits: global=%d, per-user=%d",
		concurrencyConfig.MaxGlobalConcurrent, concurrencyConfig.MaxPerUserConcurrent)
	if ctrl.Service.Type == constant.ServiceTypeTool && ctrl.Service.ServesTool(constant.ToolFileParse) {
		logger.Infof("Concurrency limit: file-parse=%d", concurrencyConfig.MaxFileParseConcurrent)
		if concurrencyConfig.MaxFileParseConcurrent >= concurrencyConfig.MaxGlobalConcurrent {
			logger.Warnf("concurrencyLimit.maxFileParseConcurrent (%d) is not below maxGlobalConcurrent (%d): small file calls (1 MiB or less, which also hold a global slot) can take every global slot, and searches and fetches then get 429 tool_busy",
				concurrencyConfig.MaxFileParseConcurrent, concurrencyConfig.MaxGlobalConcurrent)
		}
	}

	// Configure CORS middleware
	// IMPORTANT: This must handle OPTIONS preflight requests before they reach the proxy handler
	corsConfig := cors.Config{
		AllowMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
		AllowHeaders: []string{
			"Content-Type",
			"Authorization",
			"X-Requested-With",
			"Accept",
			"Origin",
		},
		ExposeHeaders: []string{
			"ZG-Res-Key",
			"Provider",
			"Content-Type",
			"Content-Encoding",
		},
		AllowCredentials: true, // Required for Authorization headers
		MaxAge:           12 * 3600,
	}

	// Handle origin configuration
	if len(p.allowOrigins) == 1 && p.allowOrigins[0] == "*" {
		// Wildcard with credentials requires using AllowOriginFunc
		corsConfig.AllowOriginFunc = func(origin string) bool {
			return true
		}
	} else {
		corsConfig.AllowOrigins = p.allowOrigins
	}

	p.serviceGroup.Use(cors.New(corsConfig))

	// TrackMetrics is registered BEFORE the admission middlewares below so its
	// post-c.Next() recording wraps them. The concrete case this fixes is the
	// global concurrency limiter: it aborts with 503 at the middleware level
	// (before the handler), so on the old ordering — TrackMetrics last — that
	// 503 never reached the metrics and the broker looked failure-free precisely
	// while shedding the most load. Now the abort unwinds back through
	// TrackMetrics, which counts it (source=broker, status="Service
	// Unavailable"; on a tool service 429 tool_busy, source=upstream). This also makes the concurrency limiter's ignoreError flag
	// live again: it keeps the 503 out of ErrorCount while FailureCount still
	// records it. (RateLimitMiddleware is a no-op; the size limit 413 and the
	// per-user 429s are emitted inside the handler, so those were already
	// wrapped regardless of order.) Registered AFTER cors so cross-origin
	// preflight OPTIONS that cors short-circuits are not counted as traffic.
	// Monitoring is on exactly when the controller holds this instance's metrics.
	if p.metrics != nil {
		p.serviceGroup.Use(p.metrics.TrackMetrics())
	} else if ctrl.Service.Type == constant.ServiceTypeTool {
		// Without monitoring a tool service still attributes every error on the
		// response: the router reads ZG-Failure-Source, for the broker's own
		// errors (validate session, e2ee, 413, ...) as for the tool errors.
		p.serviceGroup.Use(monitor.StampFailureSource())
	}

	// Apply rate limiting middleware
	p.serviceGroup.Use(middleware.RateLimitMiddleware(p.rateLimiter))

	// Apply global concurrency limiting to all service types.
	// This caps total in-flight requests to match backend GPU capacity,
	// preventing queue buildup that degrades throughput.
	p.serviceGroup.Use(p.globalConcurrencyMiddleware())

	// Shed while the engine itself reports saturation. After the global cap so a
	// request that would be refused for count anyway is attributed to that gate.
	p.serviceGroup.Use(p.overloadGuardMiddleware())

	// Apply request size limit middleware (32MB)
	p.serviceGroup.Use(middleware.RequestSizeLimitMiddleware(middleware.MaxRequestSize))

	return p
}

// globalConcurrencyMiddleware wires the global concurrency cap to the rejection
// recorder. Both New() and its test build the middleware through here, so the
// wiring cannot be correct in one and silently absent in the other — passing a
// nil callback, or the per-user RejectionConcurrency constant instead of the
// global one, functionally reverts this gate to an unattributed broker 5xx, and
// both mutations previously left the whole suite green.
//
// The recorder does all three things this gate needs: stamps the reason on the
// context, counts broker_requests_rejected_total, and emits a bounded periodic
// summary rather than one line per shed request (#542). It is what every sibling
// admission gate already uses, so the global cap appears on the same operator
// panel as the rest.
//
// The user address is empty: elsewhere the cap aborts before ValidateSession
// resolves one; on a tool service only a caller whose token a whitelisted key
// signed gets this far, and its address is not recorded. record() treats "" as
// "count the total, attribute to no user".
//
// On a tool service a full global cap answers 429 tool_busy instead of 503,
// attributed to the upstream, with no model label, and a signature fetch takes
// no slot. Any other request on a tool service must come from a whitelisted
// caller with a valid session before it may take a slot (admitToolCaller). A
// body over 1 MiB takes a file-parse slot here instead of a global one; refused,
// it gets 429 tool_busy under tool_concurrency, labelled file-parse, with its
// body unread.
func (p *Proxy) globalConcurrencyMiddleware() gin.HandlerFunc {
	global := middleware.ConcurrencyLimitMiddleware(p.concurrencyLimiter, func(c *gin.Context) {
		p.reject(c, monitor.RejectionGlobalConcurrency, "")
	})
	return func(c *gin.Context) {
		p.serviceRoutesLock.RLock()
		tool := p.serviceType == constant.ServiceTypeTool
		p.serviceRoutesLock.RUnlock()
		if !tool {
			global(c)
			return
		}
		// The router fetches each tool call's signature before it charges, so
		// refusing the fetch would withhold a result that already ran. A tool
		// service answers it from its signature cache, or with 404, and never
		// forwards it, so it takes no slot.
		if isSignatureFetch(c.Request) {
			c.Next()
			return
		}
		if !p.admitToolCaller(c) {
			return
		}
		if !isLargeBody(c.Request) {
			// A full global cap on a tool service is a busy tool to the router:
			// 429 tool_busy, attributed to the upstream, which the router counts
			// as a client fault in availability and relays as tool_busy. On a
			// 503, whatever its body, the router marks the provider failed, so a
			// burst of searches alone would take it out for everyone; a 429 only
			// throttles it, where the router's throttle window is set (as on
			// mainnet). The tool error format is what lets the router relay
			// tool_busy instead of answering 502 tool_backend_failed and alerting.
			if !p.concurrencyLimiter.Acquire() {
				p.reject(c, monitor.RejectionGlobalConcurrency, "")
				p.ctrl.RefuseBusyToolUnread(c)
				return
			}
			defer p.concurrencyLimiter.Release()
			// A small body is held to the same deadline (the grace, in effect),
			// so a stalled upload cannot keep a global slot either.
			if c.Request.ContentLength > 0 {
				p.limitLargeBodyRead(c)
			}
			c.Next()
			return
		}
		// A body declared over the size cap is refused before it can hold a
		// slot, or set a read deadline as long as the length it claims.
		if c.Request.ContentLength > middleware.MaxRequestSize {
			c.Set("ignoreError", true)
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
				"error": "Request body size exceeds the maximum allowed size of 32MB",
			})
			return
		}
		// A large tool request is a file (a search or fetch body is a few KB). It
		// takes a file-parse slot instead of a global one, before its body is
		// read: refused at once when files are full, it never holds a body in
		// memory or a slot searches and fetches need while it arrives.
		if !p.fileParseLimiter.Acquire() {
			p.reject(c, monitor.RejectionToolConcurrency, "")
			c.Set(monitor.CtxKeyMetricModel, constant.ToolFileParse)
			p.ctrl.RefuseBusyTool(c)
			return
		}
		defer p.fileParseLimiter.Release()
		c.Set(ctxKeyLargeToolBody, true)
		p.limitLargeBodyRead(c)
		c.Next()
	}
}

// A tool body (of any size) must have arrived within largeBodyReadGrace plus its
// length at largeBodyMinRate bytes a second, as on the router: a 7 MB file is a
// 12.4 MB body, so 17s; a body of unknown length is given largeBodyAssumed's, and
// one declared over the size cap never gets here, so no deadline passes 37s.
// Otherwise a caller sending slowly holds the global or file-parse slot it took
// for as long as the server lets a body take, and a few such callers stop the
// service. The
// router sends from a data centre, far faster than 1 MiB/s.
//
// Only a whitelisted caller with a valid session gets here (admitToolCaller),
// so this bounds how long the router's own calls may hold a slot; it is not
// what keeps strangers out of the slots.
const (
	largeBodyMinRate   = 1 << 20
	largeBodyReadGrace = 5 * time.Second
	largeBodyAssumed   = 16 << 20
)

// limitLargeBodyRead sets the connection's read deadline to the time c's body
// may take (a tool body of any size; the name dates from large ones). On
// HTTP/1, net/http clears it once the handler has read the body to EOF (the
// proxy reads it whole), so a call then waiting for its tool is not cut off. If the writer cannot set one (a test recorder), it warns once, and the
// server's own read timeout, if any, is the only bound.
func (p *Proxy) limitLargeBodyRead(c *gin.Context) {
	deadline := time.Now().Add(p.largeBodyReadTime(c.Request.ContentLength))
	if err := http.NewResponseController(c.Writer).SetReadDeadline(deadline); err != nil {
		p.largeBodyDeadlineFailed.Do(func() {
			p.logger.Warnf("tool bodies have no read deadline on this server: %v", err)
		})
	}
}

// largeBodyReadTime is how long a tool body of declared length n (-1 when
// unknown) may take to arrive.
func (p *Proxy) largeBodyReadTime(n int64) time.Duration {
	if n < 0 {
		n = largeBodyAssumed
	}
	return p.largeBodyGrace + time.Duration(n)*time.Second/time.Duration(p.largeBodyMinRate)
}

// admitToolCaller lets a request on a tool service go on to take a slot only if
// it comes from a whitelisted caller with a valid session, and otherwise answers
// it as the handler would and returns false. A tool service serves only its
// whitelist (the router), so a request from anyone else is refused whatever its
// body holds; refusing it here, before its body is read, keeps a stranger from
// holding a file-parse or global slot the router needs while a slow body
// arrives. The refusal is the handler's own: 403 tool_caller_not_allowed for an
// address outside the whitelist, 400 "validate session: …" for a missing or
// invalid session. It comes before the body's checks (encryption_required,
// e2ee, invalid_tool_input), which only a whitelisted caller now reaches.
//
// The checks run cheapest first, since none of them holds a slot. The address
// the token claims is looked up in the whitelist (a map lookup), so a caller
// claiming any other address costs nothing more. One claiming a whitelisted
// address, which is public, must then have signed its token with that address's
// key (VerifySessionSignature: one signature recovery, no chain read), so only
// the router can make the broker read the chain here: ValidateSession reads the
// account, from its cache unless that has expired. The address it resolves is
// left in the context for the handler, which does not validate again.
//
// The rejection records no address: the claim is unverified, so recording it
// would let anyone fill the summary's top offenders with addresses of their
// choosing. A whitelist missing the router's wallet is therefore not visible
// here as the router's address; the router relays the 403 as 502
// tool_backend_failed and logs error_id=tool_provider_caller_not_allowed.
//
// An Authorization header over maxToolAuthHeader is refused before it is
// decoded: no slot bounds how many requests are decoded at once here, and the
// router's is a few hundred bytes.
func (p *Proxy) admitToolCaller(c *gin.Context) bool {
	if len(c.GetHeader("Authorization")) > maxToolAuthHeader {
		c.Set("ignoreError", true)
		p.handleBrokerError(c, errors.New("Authorization header is too long"), "validate session")
		c.Abort()
		return false
	}
	whitelisted, err := p.ctrl.SessionClaimsWhitelistedCaller(c)
	if err == nil && !whitelisted {
		p.reject(c, monitor.RejectionNotWhitelisted, "")
		p.ctrl.RefuseNonWhitelistedTool(c)
		return false
	}
	if err == nil {
		_, err = p.ctrl.VerifySessionSignature(c)
	}
	var caller string
	if err == nil {
		caller, err = p.ctrl.ValidateSession(c)
	}
	if err != nil {
		c.Set("ignoreError", true)
		p.handleBrokerError(c, err, "validate session")
		c.Abort()
		return false
	}
	c.Set(ctxKeyToolCaller, caller)
	return true
}

// ctxKeyToolCaller holds the address admitToolCaller validated for a request on
// a tool service.
const ctxKeyToolCaller = "toolCaller"

// maxToolAuthHeader is the longest Authorization header a tool service decodes.
const maxToolAuthHeader = 8 << 10

// isSignatureFetch reports whether r is a bodyless GET of /signature/<id> on a
// canonical path.
func isSignatureFetch(r *http.Request) bool {
	if r.Method != http.MethodGet || r.ContentLength != 0 {
		return false
	}
	_, targetPath := constant.SplitTargetRoute(r.RequestURI)
	if constant.UnsafeMatchPath(targetPath) {
		return false
	}
	return strings.HasPrefix(strings.ToLower(targetPath), "/signature/") && constant.IsAllowedFreePath(targetPath)
}

// largeToolBodyBytes is where a tool request body counts as a file, as the
// router's LargeToolBodyBytes: a sealed 7 MB file is about 12.4 MB, a search or
// fetch a few KB.
const largeToolBodyBytes int64 = 1 << 20

// ctxKeyLargeToolBody marks a request that holds a file-parse slot from
// globalConcurrencyMiddleware.
const ctxKeyLargeToolBody = "largeToolBody"

// isLargeBody reports whether r declares a body over largeToolBodyBytes, or one
// of unknown length (chunked), which may be as large.
func isLargeBody(r *http.Request) bool {
	return r.ContentLength > largeToolBodyBytes || r.ContentLength < 0
}

// SetOverloadGuard installs the engine-saturation gate. Call before serving;
// the middleware is registered in New and consults whatever is set here.
func (p *Proxy) SetOverloadGuard(g *overload.Guard) {
	p.overloadGuard = g
}

// overloadErrorBody is the error envelope of the API family the path speaks.
// The router first retries a shed request on another provider if it has one;
// when it has none, it passes this status, Retry-After and body through
// unchanged (the body is already that family's canonical envelope), so the
// caller sees "temporarily overloaded" instead of a generic "provider request
// failed" — and a client calling the broker directly gets a shape its SDK
// understands. On /messages that is Anthropic's
// overloaded_error type; Anthropic itself pairs it with status 529, but its SDKs
// (and Claude Code) retry a 429 just the same.
func overloadErrorBody(path string, retryAfter int) gin.H {
	msg := fmt.Sprintf("The model is temporarily overloaded. Please retry in %d seconds.", retryAfter)
	// Trimmed like apiFormatForPath, so every path the rest of the broker treats
	// as Anthropic gets the Anthropic envelope here too.
	if strings.HasSuffix(strings.TrimRight(path, "/"), "/messages") {
		return gin.H{"type": "error", "error": gin.H{"type": "overloaded_error", "message": msg}}
	}
	return gin.H{"error": gin.H{"message": msg, "type": "server_error", "code": "model_overloaded"}}
}

// overloadGuardMiddleware rejects new inference requests with 429 while the
// engine is saturated. Only POSTs are gated: GETs on this group (model list,
// signature and image retrieval) do not load the engine, and refusing a
// signature fetch would make a response that already completed unverifiable.
//
// 429, not 503: the 0G router counts a provider 5xx as a failure (three trip
// its breaker and drop the endpoint until the next provider sync). A 429 it
// relays with Retry-After and, with router.throttle_window_seconds > 0 (5 on
// mainnet and staging), treats as capacity: skip the endpoint briefly if a
// sibling has room, never mark it unhealthy. With that window at 0 — its kill
// switch — a 429 is counted as a failure too, so a 429 is the better of the two
// statuses, not a guarantee. Either way the router tries another provider for
// the model first, when there is one. A deliberate shed must not read as the box being
// broken.
func (p *Proxy) overloadGuardMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost {
			c.Next()
			return
		}
		overloaded, _ := p.overloadGuard.Check()
		if !overloaded {
			c.Next()
			return
		}
		// Expected capacity shedding, kept out of ErrorCount like the global
		// concurrency cap. Attributed to upstream, not client: the caller did
		// nothing wrong, the engine is full — which is exactly what the upstream
		// capacity alerts watch for.
		c.Set("ignoreError", true)
		c.Set(monitor.CtxKeyFailureSource, monitor.FailureSourceUpstream)
		p.reject(c, monitor.RejectionBackendOverloaded, "")
		retryAfter := p.overloadGuard.RetryAfterSeconds()
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		c.AbortWithStatusJSON(http.StatusTooManyRequests, overloadErrorBody(c.Request.URL.Path, retryAfter))
	}
}

// buildPerUserOverrides converts the operator-supplied per-address override
// list into one map per limiter dimension, keyed by lowercase address. A zero
// field in an entry means "inherit the global default", so it is simply not
// written into that dimension's map. TPM bursts are floored to context_length
// (matching the default-burst logic) so a single max-context request from an
// overridden user does not drive their bucket deeply negative.
//
// Entries are still recorded for dimensions that may be globally disabled; the
// caller only wires a map into a limiter that it actually constructs, so an
// override for a disabled dimension is harmlessly ignored.
func buildPerUserOverrides(overrides []config.PerUserLimitOverride, contextLength int, logger log.Logger) (
	conc map[string]int,
	rpm, tpm, ipm map[string]middleware.RateOverride,
) {
	if len(overrides) == 0 {
		return nil, nil, nil, nil
	}

	conc = make(map[string]int)
	rpm = make(map[string]middleware.RateOverride)
	tpm = make(map[string]middleware.RateOverride)
	ipm = make(map[string]middleware.RateOverride)

	seen := make(map[string]struct{})
	for _, o := range overrides {
		raw := strings.TrimSpace(o.UserAddress)
		// Validate the address format the same way the whitelist path does, so a
		// typo'd / malformed address is rejected with an operator-visible warning
		// rather than being silently stored under a key no real user can match.
		if !ethcommon.IsHexAddress(raw) {
			logger.Warnf("PerUserOverride: invalid address format %q, skipping", o.UserAddress)
			continue
		}
		addr := strings.ToLower(raw)
		if _, dup := seen[addr]; dup {
			logger.Warnf("PerUserOverride: duplicate entry for %s, later entry overrides earlier", truncateAddr(addr))
		}
		seen[addr] = struct{}{}

		// A negative value is never a valid "inherit" request (0 means inherit);
		// surface it so a templating bug producing -1 doesn't silently degrade a
		// partner to the default limits.
		if o.MaxConcurrent < 0 || o.RPM < 0 || o.Burst < 0 || o.TPM < 0 || o.TPMBurst < 0 || o.IPM < 0 || o.IPMBurst < 0 {
			logger.Warnf("PerUserOverride %s: negative value(s) treated as inherit-default", truncateAddr(addr))
		}

		applied := false
		if o.MaxConcurrent > 0 {
			conc[addr] = o.MaxConcurrent
			applied = true
		}
		if o.RPM > 0 || o.Burst > 0 {
			rpm[addr] = middleware.RateOverride{Rate: o.RPM, Burst: o.Burst}
			applied = true
		}
		if o.TPM > 0 || o.TPMBurst > 0 {
			tpmBurst := o.TPMBurst
			if tpmBurst > 0 && contextLength > tpmBurst {
				tpmBurst = contextLength
			}
			tpm[addr] = middleware.RateOverride{Rate: o.TPM, Burst: tpmBurst}
			applied = true
		}
		if o.IPM > 0 || o.IPMBurst > 0 {
			ipm[addr] = middleware.RateOverride{Rate: o.IPM, Burst: o.IPMBurst}
			applied = true
		}
		if !applied {
			logger.Warnf("PerUserOverride %s: no positive limits set, entry is a no-op (check for typo'd field names)", truncateAddr(addr))
			continue
		}
		logger.Infof("PerUserOverride: %s concurrent=%d rpm=%d/%d tpm=%d/%d ipm=%d/%d",
			truncateAddr(addr), o.MaxConcurrent, o.RPM, o.Burst, o.TPM, o.TPMBurst, o.IPM, o.IPMBurst)
	}

	return conc, rpm, tpm, ipm
}

// truncateAddr shortens an Ethereum address for logging (first 6 + last 4
// characters), following the CLAUDE.md guidance to avoid logging full
// addresses. Short or empty inputs are returned unchanged.
func truncateAddr(addr string) string {
	if len(addr) <= 12 {
		return addr
	}
	return addr[:6] + "…" + addr[len(addr)-4:]
}

// Close releases resources held by the Proxy (e.g., background goroutines).
// Should be called during graceful server shutdown.
func (p *Proxy) Close() {
	if p.perUserTPMLimiter != nil {
		p.perUserTPMLimiter.Stop()
	}
	if p.perUserIPMLimiter != nil {
		p.perUserIPMLimiter.Stop()
	}
	if p.rejections != nil {
		p.rejections.stop()
	}
}

func (p *Proxy) Start() error {
	switch p.ctrl.Service.Type {
	case "zgStorage", "chatbot", "text-to-image", "speech-to-text", "image-editing", "video-generation", "embedding", "decisions", constant.ServiceTypeTool:
		p.AddHTTPRoute(p.ctrl.Service.TargetURL, p.ctrl.Service.Type)
	default:
		return errors.New("invalid service type")
	}
	return nil
}

func (p *Proxy) AddHTTPRoute(targetURL, svcType string) {
	//TODO: Add a URL validation
	exists := p.serviceTarget == targetURL

	p.serviceRoutesLock.Lock()
	p.serviceTarget = targetURL
	p.serviceType = svcType
	p.serviceRoutesLock.Unlock()

	if exists {
		return
	}

	h := func(ctx *gin.Context) {
		p.proxyHTTPRequest(ctx)
	}
	p.serviceGroup.Any("*any", h)
}

// isReadTimeout reports whether err is the connection's read deadline passing
// while the request body was read.
func isReadTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (p *Proxy) proxyHTTPRequest(ctx *gin.Context) {
	p.serviceRoutesLock.RLock()
	targetURL := p.serviceTarget
	svcType := p.serviceType
	p.serviceRoutesLock.RUnlock()

	// One derivation, in constant, beside the tables targetPath is matched
	// against — TargetRoute, FreePrefixes, AuthRequiredPrefixes — and now also
	// handed to MaybeUnsealRequest for the E2EE profile's route scoping. A second
	// copy of it was a bypass; see SplitTargetRoute.
	targetRoute, targetPath := constant.SplitTargetRoute(ctx.Request.RequestURI)
	if constant.UnsafeMatchPath(targetPath) {
		p.logger.Warnf("Refused non-canonical proxy path: path=%s, method=%s, remote=%s, user_agent=%s",
			targetPath, ctx.Request.Method, ctx.Request.RemoteAddr, ctx.Request.UserAgent())
		ctx.Set("ignoreError", true)
		p.handleBrokerError(ctx, errors.NewBadRequest("invalid request path"), "")
		return
	}
	if targetRoute != "/" {
		targetURL += targetRoute
	}

	p.logger.Debugf("Proxy: method=%s, url=%s, Content-Type=%s, Content-Length=%s", ctx.Request.Method, ctx.Request.URL.String(), ctx.Request.Header.Get("Content-Type"), ctx.Request.Header.Get("Content-Length"))
	reqBody, err := io.ReadAll(ctx.Request.Body)
	if err != nil && isReadTimeout(err) && svcType == constant.ServiceTypeTool {
		// The caller sent its body too slowly (only a tool service sets a read
		// deadline): its fault, not the broker's. Other services answer as below.
		p.logger.Warnf("Proxy: request body did not arrive in time, method=%s, path=%s, Content-Length=%s", ctx.Request.Method, ctx.Request.URL.Path, ctx.Request.Header.Get("Content-Length"))
		if ctx.GetBool(ctxKeyLargeToolBody) {
			ctx.Set(monitor.CtxKeyMetricModel, constant.ToolFileParse)
		}
		p.ctrl.RefuseSlowToolBody(ctx)
		return
	}
	if err != nil && svcType == constant.ServiceTypeTool && (errors.Is(err, io.ErrUnexpectedEOF) || ctx.Request.Context().Err() != nil) {
		// The caller hung up during its upload, a file of several MB as a rule:
		// its fault, answered as below but not counted as the broker's.
		p.logger.Warnf("Proxy: the caller hung up before its request body arrived, method=%s, path=%s, Content-Length=%s", ctx.Request.Method, ctx.Request.URL.Path, ctx.Request.Header.Get("Content-Length"))
		if ctx.GetBool(ctxKeyLargeToolBody) {
			ctx.Set(monitor.CtxKeyMetricModel, constant.ToolFileParse)
		}
		ctx.Set("ignoreError", true)
		ctx.Set(monitor.CtxKeyFailureSource, monitor.FailureSourceClient)
		p.handleBrokerError(ctx, err, "read request body")
		return
	}
	if err != nil {
		p.logger.Errorf("Proxy: ReadAll error: %v, method=%s, url=%s, Content-Length=%s", err, ctx.Request.Method, ctx.Request.URL.String(), ctx.Request.Header.Get("Content-Length"))
		// Check if the error is due to request body size limit
		if err.Error() == "http: request body too large" {
			// Mark this as an expected client error, not a server error
			ctx.Set("ignoreError", true)
			ctx.JSON(http.StatusRequestEntityTooLarge, gin.H{
				"error": "Request body size exceeds the maximum allowed size of 32MB",
			})
			ctx.Abort()
			return
		}
		p.handleBrokerError(ctx, err, "read request body")
		return
	}
	p.logger.Debugf("Proxy: ReadAll success, method=%s, url=%s, Content-Length=%s, readLen=%d", ctx.Request.Method, ctx.Request.URL.String(), ctx.Request.Header.Get("Content-Length"), len(reqBody))

	// E2EE (0g-pc SPEC §5–§6): if the request is sealed to this enclave, unseal it
	// in-enclave and continue with the reconstructed plaintext body, so all
	// downstream processing (model enforcement, billing, forwarding) operates on
	// the real request. Fail-closed: a sealed request that cannot be opened is
	// refused, never forwarded as cleartext. The client caused it, unless the
	// broker holds no enc key: a tool service then answers 503, its own fault;
	// other service types keep the 400.
	unsealed, err := p.ctrl.MaybeUnsealRequest(ctx, targetPath, reqBody)
	if svcType == constant.ServiceTypeTool && errors.Is(err, ctrl.ErrE2EEKeyUnavailable) {
		// The broker's own fault, so not marked ignoreError.
		p.handleBrokerError(ctx, errors.ServiceUnavailable(err), "")
		return
	}
	if err != nil {
		ctx.Set("ignoreError", true)
		if errors.Is(err, ctrl.ErrE2EEKeyMismatch) {
			// Self-healing signal: the client sealed to a stale enc key (e.g. after
			// a provider upgrade rotated it). Return 409 with the "e2ee_key_mismatch"
			// message prefix so the router/gateway (0g-router#618) re-fetches the enc
			// key and re-seals to this provider, instead of bouncing a generic 400 to
			// the user. Detected pre-inference, so nothing is billed. The current
			// key_id in the message is a hint only — the client must re-verify the key.
			// Empty context so the message stays token-prefixed for the router match.
			p.handleBrokerError(ctx, errors.NewConflict("%s", err.Error()), "")
		} else if svcType == constant.ServiceTypeTool && p.ctrl.RefuseUnnamedSealedTool(ctx, targetPath, reqBody) {
			// A tool envelope naming no tool: malformed input, not an e2ee fault.
		} else {
			// Hard fail-closed: tampered AAD, malformed envelope, unusable ephemeral
			// key, provider_id mismatch — not retriable by re-fetching a key.
			p.handleBrokerError(ctx, errors.NewBadRequest("e2ee: %s", err.Error()), "")
		}
		return
	}
	reqBody = unsealed

	// handle endpoints not need to be charged
	// /tools/run is a route of the tool service only: elsewhere it stays the
	// unsupported endpoint it was before that service existed.
	if _, ok := constant.TargetRoute[targetPath]; !ok || (targetPath == ctrl.ToolRoute && svcType != constant.ServiceTypeTool) {
		// Check if this is a signature endpoint with special handling (targetSeparated=false)
		// handleSignatureRoute returns true if it handled the request from broker cache
		// returns false if it should be forwarded to backend (targetSeparated=true)
		if p.handleSignatureRoute(ctx, targetPath) {
			return
		}

		if p.handleImageServeRoute(ctx, targetPath) {
			return
		}

		// A tool server serves /tools/run and nothing else, and what reaches it must
		// have come sealed. So a tool service proxies none of the routes below.
		if svcType == constant.ServiceTypeTool {
			ctx.Set("ignoreError", true)
			ctx.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}

		// Check if this path matches any free prefixes (attestation, signature, etc.)
		isFree := false
		for _, prefix := range constant.FreePrefixes {
			if constant.MatchesPrefix(targetPath, prefix) {
				isFree = true
				break
			}
		}

		if isFree {
			// Forwarder providers (centralized/standard) don't host an LLM TEE, so
			// attestation report requests would be proxied to e.g. OpenAI which has no
			// such endpoint.  Intercept early and return a clear error so the request
			// never reaches — and never reveals — the upstream.
			// Old SDK versions set TargetSeparated=true → call
			// /attestation/report?model=… and cannot parse the body, but
			// the 501 status is still more informative than a 404 from OpenAI.
			if p.ctrl.Service.IsForwarder() && strings.HasPrefix(strings.ToLower(targetPath), "/attestation") {
				p.logger.Warnf("Blocked LLM attestation request on forwarder provider: path=%s, providerType=%s, remote=%s",
					targetPath, p.ctrl.Service.ProviderType, ctx.Request.RemoteAddr)
				ctx.Set("ignoreError", true)
				ctx.JSON(http.StatusNotImplemented, gin.H{
					"error": "LLM attestation report is not available for this provider. " +
						"This service forwards to an upstream API without local TEE attestation.",
				})
				return
			}

			if !constant.IsAllowedFreePath(targetPath) {
				p.logger.Warnf("Blocked free-prefix path outside allowlist: path=%s, method=%s, remote=%s, user_agent=%s",
					targetPath, ctx.Request.Method, ctx.Request.RemoteAddr, ctx.Request.UserAgent())
				ctx.Set("ignoreError", true)
				ctx.JSON(http.StatusNotFound, gin.H{"error": "not found"})
				return
			}

			// Log free endpoint access for audit purposes
			p.logger.Infof("Free endpoint access: path=%s, method=%s, remote=%s, user_agent=%s",
				targetPath, ctx.Request.Method, ctx.Request.RemoteAddr, ctx.Request.UserAgent())

			httpReq, err := p.ctrl.PrepareHTTPRequest(ctx, targetURL, reqBody, svcType)
			if err != nil {
				p.handleBrokerError(ctx, err, "prepare HTTP request")
				return
			}
			if err := p.ctrl.ProcessHTTPRequest(ctx, svcType, httpReq, model.Request{}, "0", false); err != nil {
				p.logger.Errorf("process free endpoint http request failed: %v", err)
			}
			return
		}

		// Check if this path requires authentication but not billing
		// (e.g., video status polling and content retrieval)
		isAuthRequired := false
		for _, prefix := range constant.AuthRequiredPrefixes {
			if strings.HasPrefix(strings.ToLower(targetPath), prefix) {
				isAuthRequired = true
				break
			}
		}

		if isAuthRequired {
			// Validate session but skip billing
			userAddress, err := p.ctrl.ValidateSession(ctx)
			if err != nil {
				ctx.Set("ignoreError", true)
				p.handleBrokerError(ctx, err, "validate session")
				return
			}

			// A valid session alone only proves "some broker user," not "the user who
			// created THIS job" — video status/content passthrough must additionally verify
			// the caller is the job's own creator before forwarding to the provider. See
			// issue #591.
			//
			// Gated on the video path prefix, NOT on svcType or "falls into isAuthRequired":
			// AuthRequiredPrefixes is a generic "auth-required, no billing" list (see its own
			// doc comment) that today happens to contain only "/videos/", so checking svcType
			// wouldn't help — a broker configured for a different service (e.g. chatbot) can
			// still reach this branch for a request whose path matches "/videos/", and gating
			// on svcType would skip the check entirely for such a broker and forward
			// unchecked. But checking the video prefix explicitly (rather than assuming every
			// AuthRequiredPrefixes entry is a video path) means a future non-video prefix
			// added there — a fine-tuning task status endpoint, say — just gets session
			// validation and passes through here, instead of being misrouted into
			// extractVideoJobID and rejected with a nonsensical "missing video job id".
			if strings.HasPrefix(strings.ToLower(targetPath), videoStatusPathPrefix) {
				// This branch forwards with charging=false and writes no Request row, so
				// anything reaching it is served for free. That is correct for reading a job
				// back; it is not correct for a method that makes the vendor RENDER.
				//
				// POST /videos/{id}/remix does render, and it lands here rather than in the
				// billing switch because it matches this prefix while POST /videos (the create,
				// an exact-match TargetRoute) does not. AuthorizeVideoJobAccess passes for any
				// job the caller owns, so the loop is: pay for one clip, then POST remix on its
				// id without bound — every render billed to the provider by the vendor and to
				// nobody by the broker.
				//
				// An allowlist rather than "refuse POST", because the hole is the shape and not
				// the verb: any future method added under this prefix that produces output would
				// be free again by default, and a free render should be a decision somebody made
				// rather than a route nobody noticed. Remix becomes servable again by giving it
				// a reserve and a Request row in the billing switch, which is a feature and not
				// this fix.
				//
				// Scoped to the video prefix, inside the block that already does the video
				// ownership check, so the generic auth-required branch stays generic — a future
				// non-video prefix added to AuthRequiredPrefixes is unaffected.
				switch ctx.Request.Method {
				case http.MethodGet, http.MethodHead, http.MethodDelete:
				default:
					ctx.Set("ignoreError", true)
					p.handleBrokerError(ctx, errors.NewBadRequest("%s is not served on %s: this route is read-only, and a request that renders has to be billed", ctx.Request.Method, targetPath), "video read-only route")
					return
				}
				jobID := extractVideoJobID(targetPath)
				if jobID == "" {
					ctx.Set("ignoreError", true)
					p.handleBrokerError(ctx, errors.NewBadRequest("missing video job id"), "extract video job id")
					return
				}
				if err := p.ctrl.AuthorizeVideoJobAccess(jobID, userAddress); err != nil {
					ctx.Set("ignoreError", true)
					p.handleBrokerError(ctx, err, "authorize video job access")
					return
				}

				// Replay the signature-lookup handle the CREATE response advertised.
				// This path returns from ProcessHTTPRequest before any signing work, so
				// without this the handle is issued once and is then unreachable — and
				// the signature it points at, which the poll scheduler keeps re-signing
				// under that same key, could never be fetched by a client that did not
				// capture the create-response header. Async image has always restored it
				// (handler/async.go), and gates on the same two things this does.
				//
				// STATUS ONLY, never /videos/{id}/content. Expressed as a length
				// comparison against the id that was just AUTHORIZED, so it cannot
				// disagree with it — a second prefix test could, and would fail open
				// (a prefix mismatch reads as "bare status path, replay it").
				// The signature binds the
				// terminal poll JSON, not the mp4 bytes (see video_poll.go's note), so
				// advertising it alongside the file would hand a client a proof whose
				// response hash cannot match what it just downloaded — indistinguishable
				// from tampering, and worse than the 404 it gets instead. Async image is
				// the same: it serves bytes at /images/{key}/{i} and sets no handle there.
				//
				// And only when the signature ACTUALLY EXISTS. A handle that can only
				// 404 is the anti-pattern this feature's design doc forbids as Rule 1,
				// and a bug this repo has already fixed once. The column is not proof of
				// existence: evictVideoSignature drops the cache entry without clearing
				// chat_key, ChatCacheExpiration (20m) is shorter than the poll row's
				// retention (30m), and a restart empties an in-process cache while the
				// rows survive. GetChatSignature is that proof, and it is a local map
				// read, so honesty here is free.
				//
				// STAGED, not written: ProcessHTTPRequest copies the upstream's headers
				// over ours and returns early on a non-200, so writing here would let an
				// echoing upstream overwrite the handle and would advertise one on a
				// vendor error. It sets the header itself, after both.
				if len(targetPath) == len(videoStatusPathPrefix)+len(jobID) {
					if chatKey := p.ctrl.VideoJobChatKey(jobID); chatKey != "" {
						if _, sigErr := p.ctrl.GetChatSignature(chatKey); sigErr == nil {
							ctx.Set(ctrl.CtxKeyReplayResKey, chatKey)
						}
					}
				}
			}

			p.logger.Infof("Auth-required endpoint access: path=%s, method=%s",
				targetPath, ctx.Request.Method)

			httpReq, err := p.ctrl.PrepareHTTPRequest(ctx, targetURL, reqBody, svcType)
			if err != nil {
				p.handleBrokerError(ctx, err, "prepare HTTP request")
				return
			}
			if err := p.ctrl.ProcessHTTPRequest(ctx, svcType, httpReq, model.Request{}, "0", false); err != nil {
				p.logger.Errorf("process auth-required http request failed: %v", err)
			}
			return
		}

		// Reject all other endpoints that are not in TargetRoute, FreePrefixes, or AuthRequiredPrefixes
		// This prevents unauthorized access to unknown endpoints
		p.logger.Warnf("Blocked unsupported endpoint: path=%s, method=%s, remote=%s, user_agent=%s",
			targetPath, ctx.Request.Method, ctx.Request.RemoteAddr, ctx.Request.UserAgent())
		ctx.Set("ignoreError", true)
		p.handleBrokerError(ctx, errors.New("endpoint not supported"), "unsupported endpoint")
		return
	}

	// A tool's arguments are only ever accepted sealed. Past this point a request on a
	// tool service was opened by MaybeUnsealRequest, on /tools/run.
	if svcType == constant.ServiceTypeTool && !ctrl.IsSealedToolRequest(ctx) {
		p.ctrl.RefuseUnsealedTool(ctx)
		return
	}
	if svcType == constant.ServiceTypeTool && !p.ctrl.AcceptTool(ctx, reqBody) {
		return
	}

	// On a tool service the session was validated before the request took a slot
	// (admitToolCaller); every other service validates it here.
	userAddress := ctx.GetString(ctxKeyToolCaller)
	if svcType != constant.ServiceTypeTool || userAddress == "" {
		userAddress, err = p.ctrl.ValidateSession(ctx)
		if err != nil {
			// Session validation errors are user-caused (invalid token, expired session, etc.)
			ctx.Set("ignoreError", true)
			p.handleBrokerError(ctx, err, "validate session")
			return
		}
	}

	// Store user address in context for rate limiting
	ctx.Set("userAddress", userAddress)

	// Check if user is whitelisted (checked early to skip per-user concurrency limit)
	isWhitelisted := p.ctrl.IsWhitelistedUser(userAddress)

	// A tool costs the provider a search or a parse and is priced 0 on chain: the
	// router charges for it. Anyone else would be served for free.
	if svcType == constant.ServiceTypeTool && !isWhitelisted {
		p.reject(ctx, monitor.RejectionNotWhitelisted, userAddress)
		p.ctrl.RefuseNonWhitelistedTool(ctx)
		return
	}

	// Apply per-user rate limit and concurrency limit for non-whitelisted users.
	// Whitelisted users (internal services, monitoring) are exempt to avoid
	// blocking critical operations, but still subject to the global limit.
	// Rate limit is checked first (cheap, no slot to release) before concurrency.
	if !isWhitelisted {
		// Per-event rejection logging was removed here: under a sustained
		// rate-limit flood it produced one log line per request (the 150k-line
		// log-amplification vector in #542). Rejections are now recorded to the
		// Prometheus counter and summarized periodically by p.rejections.
		if !middleware.CheckPerUserRateLimit(p.perUserRateLimiter, ctx, userAddress) {
			p.reject(ctx, monitor.RejectionRateLimit, userAddress)
			return
		}
		if !middleware.CheckPerUserTPMLimit(p.perUserTPMLimiter, ctx, userAddress, svcType) {
			p.reject(ctx, monitor.RejectionTPMLimit, userAddress)
			return
		}
		if !middleware.CheckPerUserIPMLimit(p.perUserIPMLimiter, ctx, userAddress, svcType) {
			p.reject(ctx, monitor.RejectionIPMLimit, userAddress)
			return
		}
		if !middleware.CheckPerUserConcurrency(p.perUserConcurrencyLimiter, ctx, userAddress) {
			p.reject(ctx, monitor.RejectionConcurrency, userAddress)
			return
		}
		defer p.perUserConcurrencyLimiter.Release(userAddress)

		// Store the relevant limiter in context for post-response consumption.
		// Only inject the limiter that applies to this service type to prevent
		// accidental cross-type consumption in service handlers.
		switch svcType {
		case "chatbot", "speech-to-text", "embedding", "decisions":
			if p.perUserTPMLimiter != nil {
				ctx.Set("tpmLimiter", p.perUserTPMLimiter)
			}
		case "text-to-image", "image-editing":
			if p.perUserIPMLimiter != nil {
				ctx.Set("ipmLimiter", p.perUserIPMLimiter)
			}
		}
	}

	// File parsing is slow and memory-heavy, so it has a cap of its own: past it
	// a call gets 429 tool_busy, and searches and fetches keep the global cap. A
	// large body took its file-parse slot before it was read; a small file takes
	// one here, after the per-user gates, so a call they refuse never holds one.
	// A large body that turns out not to be a file keeps the slot it holds.
	if svcType == constant.ServiceTypeTool && !ctx.GetBool(ctxKeyLargeToolBody) &&
		ctx.GetString(ctrl.CtxKeyResolvedModel) == constant.ToolFileParse {
		if !p.fileParseLimiter.Acquire() {
			p.reject(ctx, monitor.RejectionToolConcurrency, userAddress)
			p.ctrl.RefuseBusyTool(ctx)
			return
		}
		defer p.fileParseLimiter.Release()
	}

	// Set rate limit response headers BEFORE forwarding to backend.
	// Headers must be set before the response body is written, so we use
	// current remaining values (pre-request). The actual consumption from
	// this request will be reflected in the NEXT response's headers.
	if !isWhitelisted {
		var rpmInfo *middleware.RateLimitInfo
		if p.perUserRateLimiter != nil {
			remaining, resetSecs := p.perUserRateLimiter.GetRemainingWithReset(userAddress)
			rpmInfo = &middleware.RateLimitInfo{
				// Effective (override-aware) limit so the X-RateLimit-Limit header
				// stays consistent with the override-aware Remaining below; otherwise
				// an uplifted user could see Remaining > Limit.
				Limit:     p.perUserRateLimiter.EffectiveRPM(userAddress),
				Remaining: remaining,
				ResetSecs: resetSecs,
			}
		}
		// Use TPM or IPM based on service type
		var resourceInfo *middleware.RateLimitInfo
		var resourceType string
		switch svcType {
		case "chatbot", "speech-to-text", "embedding", "decisions":
			if p.perUserTPMLimiter != nil {
				remaining, resetSecs := p.perUserTPMLimiter.GetRemaining(userAddress)
				resourceInfo = &middleware.RateLimitInfo{
					Limit:     p.perUserTPMLimiter.EffectiveTPM(userAddress),
					Remaining: remaining,
					ResetSecs: resetSecs,
				}
				resourceType = "tokens"
			}
		case "text-to-image", "image-editing":
			if p.perUserIPMLimiter != nil {
				remaining, resetSecs := p.perUserIPMLimiter.GetRemaining(userAddress)
				resourceInfo = &middleware.RateLimitInfo{
					Limit:     p.perUserIPMLimiter.EffectiveTPM(userAddress),
					Remaining: remaining,
					ResetSecs: resetSecs,
				}
				resourceType = "images"
			}
		}
		middleware.SetRateLimitHeaders(ctx, ctx.Request.URL.Path, rpmInfo, resourceInfo, resourceType)
	}

	reqModelName := p.ctrl.RequestedModel(ctx, reqBody)

	// Check whether this caller is blocked for spamming THIS model name.
	//
	// Both halves of that sentence are load-bearing, and both were wrong before:
	// the block was keyed on the address alone, and it sat outside the
	// !isWhitelisted guard above. Our router reaches the broker as one
	// whitelisted address on behalf of every end user, so any client spamming a
	// model we do not serve blocked EVERY model on this provider for EVERY
	// router user for an hour (observed 2026-09-20: gpt-5.6-luna, the only
	// provider serving it network-wide, dark for 3.5h behind a gpt-4o probe).
	// Whitelisted callers are now exempt, matching the per-user limiters above,
	// and the key is per (caller, model) so a bad name cannot reach a good one.
	if !isWhitelisted {
		// Normalize the empty request model the same way the recording side
		// does (ResolveModelForBilling), or a recorded block never matches.
		blockModel := reqModelName
		if blockModel == "" {
			blockModel = p.ctrl.Service.ModelType
		}
		rateLimiter := p.ctrl.MismatchLimiter()
		if blocked, blockedUntil := rateLimiter.IsBlocked(userAddress, blockModel); blocked {
			// User is blocked - return error immediately without processing.
			// Recorded (not per-event logged) because a blocked client that keeps
			// retrying would otherwise emit one warning per request until the block
			// expires — the same unbounded-log concern as the rate-limit gate.
			ctx.Set("ignoreError", true)
			remainingTime := blockedUntil.Sub(time.Now())
			p.reject(ctx, monitor.RejectionModelMismatch, userAddress)

			ctx.JSON(http.StatusTooManyRequests, gin.H{
				"error": fmt.Sprintf("Rate limit exceeded: too many invalid model requests for %q. Please try again in %v", blockModel, remainingTime.Round(time.Minute)),
			})
			return
		}
	}

	// LoRA owner check: for ft-* models, verify requester is the task owner
	if err := p.ctrl.CheckLoRAOwnership(reqModelName, userAddress); err != nil {
		ctx.Set("ignoreError", true)
		if errors.Is(err, ctrl.ErrLoRAUnavailable) {
			// Broker-side LoRA state (serving disabled, adapter loading/restoring,
			// deploy failed, unknown) — a broker fault, not the client's. Pin it to
			// the broker bucket so the broker-fault alert fires; ignoreError stays
			// set so a transient state doesn't spam ErrorCount/logs.
			ctx.Set(monitor.CtxKeyFailureSource, monitor.FailureSourceBroker)
		}
		p.handleBrokerError(ctx, err, "LoRA owner check")
		return
	}

	// Reject requests for an expired model before any further processing. This
	// runs ahead of the whitelist branch on purpose: an expired model is
	// unavailable to everyone, including whitelisted users.
	modelForExpiry := reqModelName
	if modelForExpiry == "" {
		modelForExpiry = p.ctrl.Service.ModelType
	}
	// Identity-aware: a same-model entry carries its own expiry, so gate against
	// the upstream the router named (X-0G-Upstream, read at admission — this runs
	// before PrepareHTTPRequest sets CtxKeyResolvedIdentity). Without it a
	// multi-upstream model answers for its CHEAPEST entry, so an expired cheapest
	// entry gates the model even when a dearer sibling is still live.
	if exp, ok := p.ctrl.Service.ModelExpirationFor(modelForExpiry, ctrl.UpstreamIdentity(ctx)); ok && time.Now().After(exp) {
		ctx.Set("ignoreError", true)
		// record stamps CtxKeyRejectionReason for the unified failure metric.
		p.reject(ctx, monitor.RejectionModelExpired, userAddress)
		// 410 is cacheable by default; an operator can re-enable the model by
		// extending expirationDate and restarting, so forbid caching to ensure
		// the rejection never outlives the config that produced it.
		ctx.Header("Cache-Control", "no-store")
		ctx.JSON(http.StatusGone, gin.H{
			"error": fmt.Sprintf("model %q is no longer available (expired at %s)",
				modelForExpiry, exp.Format(time.RFC3339)),
		})
		return
	}

	// Whitelisted users bypass billing but still need normal response processing
	if isWhitelisted {
		// Sanitize path for logging - never log query parameters that may contain sensitive data
		// Note: targetPath may already be sanitized at L149-152, but we ensure it here for clarity
		logPath := targetPath
		if idx := strings.Index(logPath, "?"); idx != -1 {
			logPath = logPath[:idx]
		}
		p.logger.Infof("Whitelist user request: user=%s, service=%s, path=%s", userAddress, svcType, logPath)
		// Labels from the BOUNDED whitelist helper, never the raw body value or
		// identity header: these counters record before allowlist validation, and
		// raw user strings as label values are an unbounded-cardinality vector.
		wlModel, wlUpstream := p.ctrl.WhitelistMetricLabels(ctx, reqBody, ctx.Request.Header.Get("Content-Type"))
		p.metrics.RecordWhitelistRequest(svcType, wlModel, wlUpstream)
		// Raw on purpose: the DB row records the user-requested id verbatim;
		// only the metric label above goes through the bounded fold.
		modelName := p.ctrl.RequestedModel(ctx, reqBody)
		if modelName == "" {
			modelName = p.ctrl.Service.ModelType
		}

		// Create a minimal request model for whitelist user
		// IsWhitelisted flag will skip billing but preserve response processing (stream handling, signing, etc.)
		whitelistReq := model.Request{
			UserAddress:   userAddress,
			IsWhitelisted: true,
			Nonce:         uuid.New().String(),
			ServiceName:   svcType,
			// Stamp reconciliation dimensions so whitelisted traffic (which is never
			// persisted or settled) can still be counted into the hourly rollup.
			// Upstream is resolved per-model (alias/wildcard aware) so a multi-upstream
			// provider attributes whitelisted traffic to the upstream it actually hit.
			Upstream: p.ctrl.UpstreamForModel(modelName, ctrl.UpstreamIdentity(ctx)),
			Unit:     constant.DefaultBillingUnitForService(svcType),
		}
		// Stamp the receive time so the reconciliation rollup buckets whitelisted traffic
		// by request-start hour (matching billable rows' created_at), not by response
		// completion — otherwise a slow request crossing an hour boundary would land in a
		// different hour on the whitelisted vs billed path. The row is never persisted, so
		// this only feeds recordWhitelistedUsage's bucketing.
		receivedAt := time.Now()
		whitelistReq.CreatedAt = &receivedAt
		whitelistReq.RequestHash = whitelistReq.Nonce
		whitelistReq.ModelName = modelName

		httpReq, err := p.ctrl.PrepareHTTPRequest(ctx, targetURL, reqBody, svcType)
		if err != nil {
			p.handleBrokerError(ctx, err, "prepare HTTP request")
			return
		}
		// PrepareHTTPRequest detaches the upstream call from the caller so a client
		// hang-up cannot cut short the completion it is billed for. Whitelisted
		// traffic is never billed here, so that reason does not hold, and finishing
		// the work anyway only burns the engine: the router abandons an attempt
		// that misses its first-token deadline and retries elsewhere, and the
		// detached copy kept decoding on the saturated engine it was fleeing.
		// Tie it to the caller, so the upstream (and sglang behind it) aborts too.
		httpReq = httpReq.WithContext(ctx.Request.Context())

		// Get billing prices (won't be used for billing, but needed for processing)
		prices, err := p.ctrl.GetBillingPrices(ctx)
		if err != nil {
			p.handleBrokerError(ctx, err, "get billing prices for whitelist request")
			return
		}

		// Pass charging=true to enable full response processing (stream handling, TEE signing, chat verification)
		// IsWhitelisted=true will skip only the billing/settlement operations
		if err := p.ctrl.ProcessHTTPRequest(ctx, svcType, httpReq, whitelistReq, prices.OutputPrice, true); err != nil {
			p.logger.Errorf("process whitelist http request failed: %v", err)
		}
		return
	}

	// Non-whitelist users: normal billing flow
	req := model.Request{
		UserAddress: userAddress,
	}

	var expectedInputFee string
	switch svcType {
	case "zgStorage", "chatbot", "speech-to-text", "embedding", "decisions":
		expectedInputFee = "0"
	case "text-to-image":
		_, imageNum, err := p.ctrl.GetTextToImageInputFeeAndImageNum(reqBody)
		if err != nil {
			// Invalid request body is a user-caused error
			ctx.Set("ignoreError", true)
			p.handleBrokerError(ctx, err, "get text-to-image steps")
			return
		}
		// Store steps for later billing calculation
		req.OutputCount = imageNum
		expectedInputFee = "0"
	case "image-editing":
		inputFee, imageNum, err := p.ctrl.GetImageEditingInputFeeAndImageNum(reqBody, ctx.Request.Header.Get("Content-Type"))
		if err != nil {
			// Invalid request body is a user-caused error
			ctx.Set("ignoreError", true)
			p.handleBrokerError(ctx, err, "get image-editing parameters")
			return
		}
		// Store image count for later billing calculation
		req.OutputCount = imageNum
		expectedInputFee = inputFee // Can be 0 or based on input image size
	case "video-generation":
		// The final fee still comes from what the provider reports at settlement
		// time — a video create is asynchronous and nothing is rendered yet. What
		// is NOT deferred any more is the reserve: common/videospec says what the
		// configured vendor will actually render for this request, so the amount
		// held here is the fee for that, not a guess (issue #628).
		//
		// Both the vendor rules and the price are per-model, so the model has to be
		// resolved first. PrepareHTTPRequest does this too, idempotently, but it
		// runs after the gate.
		if p.ctrl.Service.HasMultiModelPricing() && len(reqBody) > 0 {
			if err := p.ctrl.ResolveModelForBilling(ctx, reqBody, ctx.Request.Header.Get("Content-Type"), userAddress); err != nil {
				ctx.Set("ignoreError", true)
				p.handleBrokerError(ctx, err, "resolve model for video billing")
				return
			}
		}
		reserveFee, err := p.ctrl.VideoCreateReserve(ctx, reqBody)
		if err != nil {
			// A duration no vendor can resolve is the caller's fault and is refused
			// here, before the request is forwarded. Everything else reaching this
			// point is broker-side (pricing feed, broken per-model config) and must
			// stay visible to the broker-fault alert. An UNREADABLE duration is
			// neither: the vendor's own rules define what it renders for one, so it
			// is priced rather than rejected.
			if errors.Is(err, ctrl.ErrVideoSecondsOutOfRange) {
				ctx.Set("ignoreError", true)
			}
			p.handleBrokerError(ctx, err, "compute video reserve")
			return
		}
		expectedInputFee = reserveFee
		// Staged for deferVideoBillingToPoll, which stamps it onto the requests row
		// once the poll job exists — see ctrl.reserveInFlightVideoFee.
		ctx.Set(ctrl.CtxKeyVideoReserveFee, reserveFee)
	default:
		p.handleBrokerError(ctx, errors.New("unknown service type"), "prepare request extractor")
		return
	}

	// Use estimated values for validation only
	// Actual values will be set when LLM response is received
	req.InputFee = "0" // Will be set with actual value from LLM response
	req.Fee = "0"      // Will be set with actual value from LLM response
	req.Nonce = uuid.New().String()
	req.RequestHash = req.Nonce
	req.ServiceName = svcType
	// Reconciliation dimensions (see docs/design/provider-reconciliation.md).
	// Unit is the default billing unit for the service type; the STT token-billed
	// path corrects it to tokens where counts are finalized.
	req.Unit = constant.DefaultBillingUnitForService(svcType)
	req.ModelName = p.ctrl.RequestedModel(ctx, reqBody)
	if req.ModelName == "" {
		req.ModelName = p.ctrl.Service.ModelType
	}
	// Upstream is the billing counterparty that served this request; for a single
	// centralized upstream it is providerIdentity, and "self" for decentralized. A
	// multi-upstream provider attributes each request to the upstream it actually
	// hit (alias/wildcard aware, matching how the forward path resolves it).
	req.Upstream = p.ctrl.UpstreamForModel(req.ModelName, ctrl.UpstreamIdentity(ctx))
	// model is a user-controlled, unbounded request field; cap it to the
	// requests.model_name column width (varchar(255)) so an oversized value can't
	// error the insert (strict mode) or be silently truncated by the driver.
	if r := []rune(req.ModelName); len(r) > 255 {
		req.ModelName = string(r[:255])
	}

	p.logger.Debugf("request saved: %v", req)
	if err := p.ctrl.ValidateRequestWithEstimatedFee(ctx, req, expectedInputFee); err != nil {
		// The billing/validation gate is where "high RPS, zero revenue" requests
		// silently die: ValidateRequestWithEstimatedFee sets ignoreError on the
		// user-caused paths (insufficient balance, not acknowledged, account not
		// exist), so handleBrokerError logs nothing. Record the classified reason
		// it stashed in the context (defaulting to upstream_error for unclassified
		// server-side failures) so these rejections are observable again.
		p.reject(ctx, rejectionReasonFromContext(ctx), userAddress)
		p.handleBrokerError(ctx, err, "validate request")
		return
	}
	if err := p.ctrl.CreateRequest(req); err != nil {
		p.handleBrokerError(ctx, err, "create request")
		return
	}

	httpReq, err := p.ctrl.PrepareHTTPRequest(ctx, targetURL, reqBody, svcType)
	if err != nil {
		p.handleBrokerError(ctx, err, "prepare HTTP request")
		return
	}

	// Get billing prices (model-specific for multi-model, on-chain for single-model)
	prices, err := p.ctrl.GetBillingPrices(ctx)
	if err != nil {
		p.handleBrokerError(ctx, err, "get billing prices for request processing")
		return
	}

	if err := p.ctrl.ProcessHTTPRequest(ctx, svcType, httpReq, req, prices.OutputPrice, true); err != nil {
		p.logger.Errorf("process http request failed: %v", err)
	}
}

// videoStatusPathPrefix identifies video status/content requests within AuthRequiredPrefixes.
// AuthRequiredPrefixes itself is generic (any path needing session validation without billing,
// per its own doc comment) — the video-ownership check in proxyHTTPRequest must gate on this
// prefix explicitly rather than assume every AuthRequiredPrefixes entry is a video path, so a
// future non-video prefix added there (e.g. a fine-tuning task status endpoint) isn't
// misrouted into extractVideoJobID and rejected with a nonsensical "missing video job id".
const videoStatusPathPrefix = "/videos/"

// extractVideoJobID pulls the {id} segment out of a video status/content path
// (/videos/{id} or /videos/{id}/content), for the ownership check gating those endpoints —
// see issue #591. Returns "" if targetPath doesn't actually have a "/videos/" prefix or the id
// segment is empty; the caller treats either as a request to reject, not to let through
// unchecked. Case-insensitive on the prefix (matching the AuthRequiredPrefixes match this is
// always called after) but preserves the id segment's original casing, since provider job ids
// may be case-sensitive.
func extractVideoJobID(targetPath string) string {
	if len(targetPath) <= len(videoStatusPathPrefix) || !strings.EqualFold(targetPath[:len(videoStatusPathPrefix)], videoStatusPathPrefix) {
		return ""
	}
	// The id is the FIRST segment, but the WHOLE path is forwarded upstream
	// unchanged. So a dot segment ANYWHERE means the resource the vendor resolves
	// is not the one this check authorized: "/videos/<id-you-own>/../<victim-id>"
	// extracts an id you own, passes the ownership check, and then walks to a job
	// you do not. Refusing the request is right rather than normalizing it — no
	// legitimate caller of this API sends one, and normalizing here would leave the
	// forwarded path and the checked path free to diverge again. The
	// percent-encoded form stays a single segment and already fails closed on the
	// ownership lookup.
	for _, seg := range strings.Split(targetPath, "/") {
		if seg == "." || seg == ".." {
			return ""
		}
	}
	rest := targetPath[len(videoStatusPathPrefix):]
	if idx := strings.Index(rest, "/"); idx != -1 {
		rest = rest[:idx]
	}
	return rest
}

// handleImageServeRoute serves broker-stored image bytes at
// /images/{chatKey}/{index}. The chatKey is a UUID issued in ZG-Res-Key, so
// only the requester who received it can derive the URL. No session auth is
// required (the UUID itself is the access token), matching OpenAI's CDN URL
// behaviour.
//
// This path runs BEFORE FreePrefixes evaluation and has no billing or rate-
// limit middleware attached — by design, a browser must be able to GET these
// URLs without bearer auth. The security argument is that the chatKey is an
// unguessable UUID; anyone with it can refetch repeatedly. If abuse becomes a
// concern (repeated fetches of the same chatKey amplifying bandwidth), add a
// per-IP or per-chatKey rate limiter at this callsite — don't rely on the
// upstream RPM/TPM limiter, which runs on a different path.
//
// Returns true if the request was handled (including error cases).
func (p *Proxy) handleImageServeRoute(ctx *gin.Context, targetPath string) bool {
	if !strings.HasPrefix(strings.ToLower(targetPath), "/images/") {
		return false
	}
	// Parse /images/{chatKey}/{index}; must have exactly two path segments.
	// Validate BEFORE consuming a rate-limit token: otherwise a caller looping
	// on GET /images/xyz (no index) would drain the per-IP bucket without ever
	// reaching the store, then fall through to the next handler. Shape-fail
	// means "this wasn't for me" → return false so the next matcher tries.
	rest := strings.TrimPrefix(targetPath, "/images/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	// GET (and HEAD for byte-range probes) only. A POST/PUT/DELETE here would
	// have been silently 200-and-served before; reject it explicitly so that a
	// future route collision at the same path doesn't mask a real handler.
	if ctx.Request.Method != http.MethodGet && ctx.Request.Method != http.MethodHead {
		ctx.Header("Allow", "GET, HEAD")
		ctx.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
		return true
	}
	// Per-IP rate limit. The route has no session auth — without a throttle a
	// single caller with one UUID could hammer the endpoint to amplify
	// bandwidth. Key off the socket's RemoteAddr, NOT ctx.ClientIP(): gin's
	// default trusted-proxy list is permissive, so ClientIP honours a
	// spoofed X-Forwarded-For from any direct client unless the deployment
	// explicitly narrows TrustedProxies. RemoteAddr is the direct TCP peer
	// and cannot be spoofed at the HTTP layer. If the broker runs behind a
	// TLS-terminating ingress, all traffic appears to come from the ingress
	// IP — acceptable (the ingress is the abuse-control point anyway).
	peer := ctx.Request.RemoteAddr
	if host, _, splitErr := net.SplitHostPort(peer); splitErr == nil {
		peer = host
	}
	if p.imageServeLimiter != nil && !p.imageServeLimiter.Allow(peer) {
		ctx.Header("Retry-After", "1")
		ctx.JSON(http.StatusTooManyRequests, gin.H{"error": "rate limit exceeded on image serve endpoint"})
		return true
	}
	chatKey := parts[0]
	index, err := strconv.Atoi(parts[1])
	if err != nil || index < 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid image index"})
		return true
	}

	img, err := p.ctrl.GetImage(chatKey, index)
	if err != nil {
		ctx.JSON(http.StatusNotFound, gin.H{"error": "image not found or expired"})
		return true
	}

	ct := p.ctrl.DetectImageContentType(img)
	// chatKey is an unguessable UUID and the {chatKey,index} → bytes mapping is
	// immutable for the entry's lifetime, so the response is safely cacheable
	// up to the store's TTL. "private" prevents shared caches from holding it
	// (the UUID is the access token, so a shared cache would leak across
	// users); "immutable" tells modern browsers to skip revalidation on
	// reload. Falling back to no Cache-Control when TTL is unknown is safer
	// than guessing a value that outlives the on-disk file.
	if ttl := p.ctrl.ImageCacheTTL(); ttl > 0 {
		maxAge := int(ttl.Seconds())
		ctx.Header("Cache-Control", fmt.Sprintf("private, max-age=%d, immutable", maxAge))
	}
	// HEAD short-circuit: net/http already drops the body bytes for HEAD, but
	// ctx.Data still allocates the response buffer and writes through. Set
	// the headers explicitly and skip the body to avoid that copy on byte-
	// range probes / preflight HEADs. Content-Length must match what a GET
	// would return so range clients can size their request correctly.
	if ctx.Request.Method == http.MethodHead {
		ctx.Header("Content-Type", ct)
		ctx.Header("Content-Length", strconv.Itoa(len(img)))
		ctx.Status(http.StatusOK)
		return true
	}
	ctx.Data(http.StatusOK, ct, img)
	return true
}

func (p *Proxy) handleSignatureRoute(ctx *gin.Context, targetRoute string) bool {
	if !strings.HasPrefix(strings.ToLower(targetRoute), "/signature/") {
		return false
	}

	relativePath := strings.ToLower(ctx.Param("any"))
	chatID := strings.TrimPrefix(relativePath, "/signature/")

	// Standard providers never sign responses, so no signature is ever cached.
	// Serve the lookup from the broker cache (which always misses → a 404
	// chat_id_not_found) rather than forwarding /signature/ to the upstream, which
	// would both leak the upstream and hit an endpoint it does not implement.
	if !p.ctrl.Service.TargetSeparated || p.ctrl.Service.IsCentralized() || p.ctrl.Service.IsStandard() {
		sig, err := p.ctrl.GetChatSignature(chatID)
		if err != nil {
			if errors.Is(err, ctrl.ErrChatIDNotFound) {
				ctx.Set("ignoreError", true)
			}
			p.handleBrokerError(ctx, err, "prepare HTTP request")
			return true
		}

		ctx.JSON(http.StatusOK, sig)
		return true
	}

	// Decentralized TargetSeparated: the remote TEE signs, so the lookup normally
	// goes upstream. A sealed E2EE reply is the exception — the broker signs its
	// §8 binding and caches it under the chatKey it returned as ZG-Res-Key — so
	// serve a cache hit here. Forwarding that chatKey upstream finds nothing
	// (Redpill: 404 "receipt id not found"), and the client fails the request.
	if sig, err := p.ctrl.GetChatSignature(chatID); err == nil {
		ctx.JSON(http.StatusOK, sig)
		return true
	}
	return false
}

func (p *Proxy) handleBrokerError(ctx *gin.Context, err error, context string) {
	// Skip error logging for expected errors (e.g., context.Canceled)
	// when ignoreError flag is set in the context
	ignoreErrorVal, exists := ctx.Get("ignoreError")
	ignoreError, ok := ignoreErrorVal.(bool)
	if !exists || !ok || !ignoreError {
		p.logger.Errorf("Proxy broker error: %v, context: %s", err, context)
	}
	if context != "" {
		err = errors.Wrap(err, context)
	}
	errors.Response(ctx, err)
}
