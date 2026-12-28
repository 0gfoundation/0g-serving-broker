package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
	"github.com/0glabs/0g-serving-broker/inference/internal/modalprice"
	"github.com/0glabs/0g-serving-broker/inference/internal/pricefeed"
	"github.com/0glabs/0g-serving-broker/inference/internal/proxy"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// asyncCtrl is the interface for controller operations used by the async job handlers.
// The real *ctrl.Ctrl satisfies this interface. Tests can inject a mock implementation.
type asyncCtrl interface {
	IsAsyncEnabled() bool
	RefuseAsync(svcType, contentType string, reqBody []byte) string
	UnsealAsyncRequest(svcType string, reqBody []byte) (*ctrl.SealedAsyncRequest, error)
	ValidateSession(ctx *gin.Context) (string, error)
	IsWhitelistedUser(userAddress string) bool
	WhitelistMetricLabels(ctx *gin.Context, reqBody []byte, contentType string) (model, upstream string)
	Metrics() *monitor.Metrics
	SubmitAsyncJob(ctx *gin.Context, userAddress, svcType string, reqHeaders, reqBody []byte, isWhitelisted bool, sealed *ctrl.SealedAsyncRequest) (string, error)
	GetAsyncJob(jobID string) (model.AsyncJob, error)
}

// modelsCtrl is the interface for controller operations used by the models handler.
// The real *ctrl.Ctrl satisfies this interface. Tests can inject a mock implementation.
type modelsCtrl interface {
	GetCachedService(ctx context.Context) (model.Service, error)
	GetServiceConfig() config.Service
	GetTieredPricingConfig() config.TieredPricingConfig
	GetCacheTokenBillingConfig() config.CacheTokenBillingConfig
	GetModalityPricingConfig() *modalprice.Published
	GetConcurrencyLimitConfig() config.ConcurrencyLimitConfig
	GetPriceFeedSnapshot() (snap pricefeed.Snapshot, stalenessThreshold, updateInterval time.Duration, isUSD bool)
}

type Handler struct {
	ctrl        *ctrl.Ctrl
	asyncCtrl   asyncCtrl
	modelsCtrl  modelsCtrl
	proxy       *proxy.Proxy
	rateLimiter *middleware.RateLimiter
	logger      log.Logger
}

func New(ctrl *ctrl.Ctrl, proxy *proxy.Proxy, logger log.Logger) *Handler {
	h := &Handler{
		ctrl:        ctrl,
		asyncCtrl:   ctrl,
		modelsCtrl:  ctrl,
		proxy:       proxy,
		rateLimiter: middleware.NewRateLimiter(rate.Limit(10), 20),
		logger:      logger,
	}
	return h
}

// corsMiddleware handles CORS for individual routes
func corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, accept, origin, Cache-Control, X-Requested-With")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PUT, DELETE, PATCH")
		c.Writer.Header().Set("Access-Control-Expose-Headers", "ZG-Res-Key, Retry-After, "+quoteSignatureHeader)
		c.Writer.Header().Set("Access-Control-Max-Age", "86400")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	}
}

func (h *Handler) Register(r *gin.Engine) {
	group := r.Group("/v1")

	// TODO: ONLY provider owner can call these endpoints
	// // service
	// group.GET("/service", corsMiddleware(), h.GetService)

	// // settle
	// group.POST("/settle", corsMiddleware(), h.SettleFees)

	// // account
	// group.GET("/user", corsMiddleware(), h.ListUserAccount)
	// group.GET("/user/:user", corsMiddleware(), h.GetUserAccount)
	// group.POST("sync-account", corsMiddleware(), h.SyncUserAccounts)

	// request
	// group.GET("/request", corsMiddleware(), h.ListRequest)

	group.GET("/quote", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetQuote)
	// spml only (see docs/design/spml-verification-settlement.md); a teeml broker
	// serves exactly the routes it did before spml existed.
	if h.ctrl.Service.IsSPML() {
		// The spml's identity document, relayed. Public and unauthenticated by
		// design: it exists to be read by auditors, and every field in it is
		// checkable against the chain rather than against this broker.
		group.GET("/attestation/spml", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetSpmlAttestation)
		group.GET("/attestation/spml/scan", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetSpmlScan)
		// SPML payout: a GPU node fetches its own voucher here (authenticated by
		// its payout key). The spml publishes no interface a node can reach, so
		// this relay is the node's only route to it — the broker forwards the
		// spml's signed voucher, it does not issue one. The node still submits
		// the claim() transaction to the contract itself.
		group.GET("/payout/voucher", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetPayoutVoucher)
	}
	// E2EE (0g-pc SPEC §4.3): advertise the enclave HPKE enc key so a client can
	// fetch enc_pub / key_id without parsing the quote itself (it MUST still verify
	// enc_pub against the quote's report_data).
	group.GET("/e2ee/pubkey", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetEncKey)
	group.GET("/models", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetModels)
	// A tool service lists its tools here; other service types have no such route.
	if h.ctrl.Service.Type == constant.ServiceTypeTool {
		group.GET("/tools", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetTools)
	}

	// User account query (authenticated: user can only query their own data)
	group.GET("/user/:userAddress/unsettledfee", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetUnsettledFee)

	// Provider-only endpoints for log management
	group.GET("/logs", corsMiddleware(), h.ListLogs)                        // List all log files
	group.GET("/logs/:component/:filename", corsMiddleware(), h.GetLogFile) // Download specific log file

	// Per-wallet daily usage for the Router to pull direct (non-whitelisted)
	// consumption. Only registered when the feature is enabled, so it returns
	// 404 by default. Whitelist-gated inside the handler.
	if h.ctrl.UserUsageStatsEnabled() {
		group.GET("/admin/usage/daily", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.GetUserDailyUsage)
	}

	// Broker usage report for broker↔provider reconciliation (whitelist-gated inside the
	// handler). Report-only: returns the broker's own usage for an upstream over a period
	// so an operator can compare it against the upstream's statement. See
	// docs/design/provider-reconciliation.md.
	group.GET("/admin/reconciliation", corsMiddleware(), middleware.RateLimitMiddleware(h.rateLimiter), h.Reconcile)

	// Runtime changes to prices, limits and the whitelist, when the deployment opts in
	// (admin_overlay.go). Off unless ZG_ADMIN_ADDRESSES and CONFIG_OVERLAY_FILE are set.
	h.registerAdminOverlay(group)

	// Async job endpoints (OpenAI-style paths). Not on a tool service: it would
	// refuse every submit, but only after reading the body, and a tool service
	// reads no body before it knows the caller (contract 7).
	if h.ctrl.Service.Type != constant.ServiceTypeTool {
		asyncGroup := group.Group("/async")
		asyncGroup.Use(corsMiddleware())
		asyncGroup.Use(middleware.RateLimitMiddleware(h.rateLimiter))
		asyncGroup.POST("/images/generations", h.SubmitAsyncImageGeneration)
		asyncGroup.POST("/images/edits", h.SubmitAsyncImageEdit)
		asyncGroup.GET("/jobs/:jobID", h.GetAsyncJob)
	}

	// LoRA adapter management API (called by user CLI). Not on a tool service,
	// which serves no adapters, for the same reason as the async routes.
	if h.ctrl.Service.Type != constant.ServiceTypeTool {
		loraGroup := group.Group("/lora")
		loraGroup.Use(corsMiddleware())
		loraGroup.Use(middleware.RateLimitMiddleware(h.rateLimiter))
		loraGroup.POST("/adapters/deploy", h.DeployAdapter)
		loraGroup.GET("/adapters", h.ListAdapters)
		loraGroup.GET("/adapters/:name", h.GetAdapterStatus)
	}

	// Internal API: fine-tuning broker pushes adapter keys here
	internal := r.Group("/internal/v1")
	internal.Use(h.internalApiAuth())
	internal.POST("/adapter-keys", h.ReceiveAdapterKey)

	// TODO: should be verified by client
	// //nvidia TEE verification
	// group.POST("/quote/verify/gpu", corsMiddleware(), h.VerifyGPU)
	// group.OPTIONS("/quote/verify/gpu", corsMiddleware(), func(c *gin.Context) {
	// 	c.Status(204)
	// })
}

// internalApiAuth returns middleware that validates internal API requests
// using wallet signature verification. The fine-tuning broker signs the request
// with its provider private key, and the inference broker recovers the signer
// address to validate that it matches the expected provider.
func (h *Handler) internalApiAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if h.ctrl != nil {
			if err := h.ctrl.ValidateProviderAuth(c); err == nil {
				c.Next()
				return
			} else {
				h.logger.Warnf("internal API auth failed from %s: %v", c.ClientIP(), err)
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
					"error": fmt.Sprintf("unauthorized: %v", err),
				})
				return
			}
		}

		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"error": "unauthorized: controller not initialized",
		})
	}
}

// handleBrokerError routes err to errors.Response, optionally prefixing it
// with a short context string for server-side debuggability. Client body
// semantics come from the error's HTTP status code, not from a synthetic
// "Provider" prefix — bodies are uniform across all handlers.
func handleBrokerError(ctx *gin.Context, err error, context string) {
	if context != "" {
		err = errors.Wrap(err, context)
	}
	// USD pricing outage: surface as 503 with PRICING_UNAVAILABLE so SDKs
	// can distinguish a transient rate-feed failure (retryable) from a
	// generic bad-request error.
	if errors.Is(err, ctrl.ErrPricingUnavailable) {
		err = errors.ServiceUnavailable(err)
	}
	errors.Response(ctx, err)
}
