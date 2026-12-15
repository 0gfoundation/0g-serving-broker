package ctrl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/0glabs/0g-serving-broker/common/errors"
	teeutil "github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/common/util"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// asyncJobParams holds everything a worker needs to process a job.
type asyncJobParams struct {
	RouteModel     string
	RouterID       string
	ProofKey       string
	OutputPrice    string // Admission price for paid routed images, including single-model services.
	JobID          string
	ServiceType    string
	RequestHeaders []byte
	RequestBody    []byte
	BillingReq     model.Request
	IsWhitelisted  bool
	// Sealed is the opened request of a sealed (E2EE) job, nil otherwise. When
	// set, RequestBody is its plaintext and the job row holds the envelope.
	Sealed *SealedAsyncRequest
}

// InitAsyncProcessing initializes the async processing subsystem.
//
// It performs the following:
//   - Creates a bounded job queue of maxQueueSize capacity
//   - Starts a fixed pool of maxConcurrent worker goroutines
//   - Marks any leftover "processing" jobs as failed (crash recovery)
//   - Starts a periodic goroutine that deletes expired jobs every cleanupInterval
//
// resultTTL controls how long completed/failed job results are retained before cleanup.
// jobTimeout controls the per-job HTTP request timeout for provider calls.
func (c *Ctrl) InitAsyncProcessing(maxConcurrent, maxQueueSize int, resultTTL, cleanupInterval, jobTimeout time.Duration) error {
	c.asyncJobQueue = make(chan asyncJobParams, maxQueueSize)
	c.asyncResultTTL = resultTTL
	c.asyncJobTimeout = jobTimeout

	ctx, cancel := context.WithCancel(context.Background())
	c.asyncCancel = cancel

	// Crash recovery: mark any leftover "processing" jobs as failed
	if err := c.asyncDB.MarkProcessingAsyncJobsAsFailed(); err != nil {
		return errors.Wrap(err, "mark stale processing jobs as failed")
	}

	// Start fixed worker pool — exactly maxConcurrent goroutines, never more.
	// Workers drain via close(c.asyncJobQueue) in ShutdownAsync, not the ctx —
	// ctx only cancels the cleanup goroutine below.
	for i := 0; i < maxConcurrent; i++ {
		c.asyncWg.Add(1)
		go c.asyncWorker()
	}
	_ = ctx // retained for the cleanup goroutine; workers do not observe it

	// Start periodic cleanup of expired jobs
	c.asyncWg.Add(1)
	go func() {
		defer c.asyncWg.Done()
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := c.asyncDB.DeleteExpiredAsyncJobs(); err != nil {
					c.logger.Errorf("Failed to cleanup expired async jobs: %v", err)
				}
			}
		}
	}()

	c.asyncEnabled = true
	c.logger.Infof("Async processing initialized: workers=%d, queueSize=%d, resultTTL=%v, cleanupInterval=%v, jobTimeout=%v",
		maxConcurrent, maxQueueSize, resultTTL, cleanupInterval, jobTimeout)
	return nil
}

// asyncWorker is a long-lived goroutine that pulls jobs from the queue and processes them.
// It blocks until a job is available, processes it, and repeats. When the channel is closed
// (by ShutdownAsync), range drains all remaining buffered jobs before exiting — ensuring
// no accepted jobs are silently dropped.
func (c *Ctrl) asyncWorker() {
	defer c.asyncWg.Done()
	for job := range c.asyncJobQueue {
		c.processAsyncJob(job)
	}
}

// ShutdownAsync gracefully shuts down async processing.
// It atomically disables new submissions and closes the job queue under asyncMu,
// then cancels the context and waits for all workers to drain.
func (c *Ctrl) ShutdownAsync() {
	c.asyncMu.Lock()
	if !c.asyncEnabled {
		c.asyncMu.Unlock()
		return
	}
	c.logger.Info("Shutting down async processing...")
	c.asyncEnabled = false
	close(c.asyncJobQueue)
	c.asyncMu.Unlock()

	c.asyncCancel()
	c.asyncWg.Wait()
	c.logger.Info("Async processing shut down")
}

// IsAsyncEnabled returns whether async processing is enabled.
func (c *Ctrl) IsAsyncEnabled() bool {
	return c.asyncEnabled
}

// GetAsyncResultTTL returns how long completed/failed job results are retained
// before being cleaned up by the periodic cleanup goroutine.
func (c *Ctrl) GetAsyncResultTTL() time.Duration {
	return c.asyncResultTTL
}

// SubmitAsyncJob validates the request, creates a billing record, persists the job,
// and enqueues it for background processing. It returns immediately with a job ID.
//
// Parameters:
//   - userAddress: the authenticated user's blockchain address
//   - svcType: service type, must be "text-to-image" or "image-editing"
//   - reqHeaders: JSON-serialized request headers to forward to the provider (e.g. Content-Type)
//   - reqBody: raw request body bytes
//   - isWhitelisted: if true, billing validation and fee recording are skipped
//   - sealed: the opened request when reqBody is a sealed envelope
//     (UnsealAsyncRequest), nil otherwise. reqBody is what the job row stores;
//     for a sealed job that is the envelope, and the plaintext travels only in
//     the in-memory queue.
//
// Returns the job ID or an error if the queue is full or validation fails.
func (c *Ctrl) SubmitAsyncJob(ctx *gin.Context, userAddress, svcType string, reqHeaders, reqBody []byte, isWhitelisted bool, sealed *SealedAsyncRequest) (string, error) {
	if err := c.validateRoutedIdentity(ctx); err != nil {
		return "", err
	}
	receivedAt := time.Now()
	if !c.asyncEnabled {
		return "", errors.New("async processing is not enabled")
	}

	if svcType != "text-to-image" && svcType != "image-editing" {
		return "", errors.New("async jobs only support text-to-image and image-editing service types")
	}

	// Optimization: check queue capacity before DB write to fail fast.
	// Note: This is not guaranteed — queue could fill up between check and enqueue,
	// but it avoids unnecessary DB writes in the common case.
	if len(c.asyncJobQueue) >= cap(c.asyncJobQueue) {
		return "", errors.New("async job queue is full, please try again later")
	}

	// Billing reads the request the upstream will get: for a sealed job, the
	// opened plaintext (the envelope's cleartext `n` is the same value, but the
	// opened request is the one the profile has checked).
	if c.upstream() != nil && svcType != c.Service.Type {
		return "", errors.NewBadRequest("image operation outside configured service")
	}
	plainBody := reqBody
	if sealed != nil {
		plainBody = sealed.Forward
	}

	// Extract output count and input fee based on service type
	var expectedInputFee string
	var outputCount int64
	var err error

	switch svcType {
	case "text-to-image":
		_, outputCount, err = c.GetTextToImageInputFeeAndImageNum(plainBody)
		if err != nil {
			return "", errors.Wrap(err, "parse text-to-image request")
		}
		expectedInputFee = "0"
	case "image-editing":
		expectedInputFee, outputCount, err = c.GetImageEditingInputFeeAndImageNum(reqBody, extractContentType(reqHeaders))
		if err != nil {
			return "", errors.Wrap(err, "parse image-editing request")
		}
	}

	jobID := uuid.New().String()

	// Build the billing request
	billingReq := model.Request{
		UserAddress: userAddress,
		InputFee:    "0",
		Fee:         "0",
		OutputCount: outputCount,
		Nonce:       uuid.New().String(),
	}
	billingReq.RequestHash = billingReq.Nonce
	var outputPrice, routeModel string
	if c.upstream() != nil {
		modelName := c.Service.ModelType
		if c.Service.HasMultiModelPricing() {
			if err := c.ResolveModelForBilling(ctx, plainBody, extractContentType(reqHeaders), userAddress); err != nil {
				return "", errors.NewBadRequest("%s", err.Error())
			}
			modelName = ctx.GetString(CtxKeyResolvedModel)
		}
		if exp, ok := c.Service.ModelExpirationFor(modelName, resolvedIdentity(ctx)); ok && time.Now().After(exp) {
			ctx.Set("ignoreError", true)
			ctx.Set(monitor.CtxKeyRejectionReason, monitor.RejectionModelExpired)
			c.metrics.RecordRejection(monitor.RejectionModelExpired)
			ctx.Header("Cache-Control", "no-store")
			return "", errors.NewHTTPError(http.StatusGone, errors.New("expired image model"))
		}
		routeModel = modelName
		billingReq.Upstream = c.UpstreamForModel(modelName, resolvedIdentity(ctx))
		billingReq.ModelName = c.StatementModel(modelName, billingReq.Upstream, extractContentType(reqHeaders), plainBody)
		billingReq.ServiceName = svcType
		billingReq.Unit = "images"
		if isWhitelisted {
			billingReq.CreatedAt = &receivedAt
		}
	}

	if !isWhitelisted {
		if c.upstream() != nil {
			outputPrice, expectedInputFee, err = c.ImageReserve(ctx, billingReq)
			if err != nil {
				return "", err
			}
			billingReq.Fee = expectedInputFee
			defer c.LockImageAdmission(userAddress)()
		}
		// Validate balance before any DB writes
		if err := c.ValidateRequestWithEstimatedFee(ctx, billingReq, expectedInputFee); err != nil {
			return "", err
		}
	}

	var proofKey string
	queued := false
	if c.upstream() != nil {
		proofKey, err = c.reserveProof()
		if err != nil {
			return "", err
		}
		defer func() {
			if !queued {
				c.releaseProof(proofKey)
			}
		}()
	}
	// Persist the async job (and billing request atomically if non-whitelisted)
	now := time.Now()
	expiresAt := now.Add(c.asyncResultTTL)
	job := model.AsyncJob{
		JobID:          jobID,
		Status:         model.AsyncJobStatusPending,
		UserAddress:    userAddress,
		ServiceType:    svcType,
		RequestHeaders: reqHeaders,
		RequestBody:    reqBody,
		RequestHash:    billingReq.RequestHash,
		OutputCount:    outputCount,
		ExpiresAt:      &expiresAt,
	}

	if c.upstream() != nil {
		job.ExpiresAt = nil
	}
	if isWhitelisted {
		if err := c.asyncDB.CreateAsyncJob(job); err != nil {
			return "", errors.Wrap(err, "create async job in db")
		}
	} else {
		// Single transaction: both billing request and async job succeed or fail together
		if err := c.asyncDB.CreateAsyncJobWithBilling(job, billingReq); err != nil {
			return "", errors.Wrap(err, "create async job with billing in db")
		}
	}

	// Enqueue for background processing (non-blocking).
	// Protected by asyncMu to prevent send-on-closed-channel panic
	// if ShutdownAsync runs concurrently.
	params := asyncJobParams{
		RouteModel:     routeModel,
		OutputPrice:    outputPrice,
		ProofKey:       proofKey,
		JobID:          jobID,
		ServiceType:    svcType,
		RequestHeaders: reqHeaders,
		RequestBody:    plainBody,
		BillingReq:     billingReq,
		IsWhitelisted:  isWhitelisted,
		Sealed:         sealed,
	}

	if proofKey != "" {
		params.RouterID = ctx.GetHeader("X-Request-ID")
	}
	var enqueueErr error
	c.asyncMu.RLock()
	if !c.asyncEnabled {
		enqueueErr = errors.New("async processing is shutting down")
	} else {
		select {
		case c.asyncJobQueue <- params:
			queued = true
			// Enqueued successfully
		default:
			enqueueErr = errors.New("async job queue is full, please try again later")
		}
	}
	c.asyncMu.RUnlock()

	if enqueueErr != nil {
		c.markAsyncJobFailed(jobID, enqueueErr.Error())
		// Clean up orphaned billing record so the user is not left with a dangling request
		if !isWhitelisted {
			if delErr := c.db.DeleteRequestsByHashes([]string{billingReq.RequestHash}); delErr != nil {
				c.logger.Errorf("Failed to cleanup billing request %s after enqueue failed: %v", billingReq.RequestHash, delErr)
			}
		}
		return "", enqueueErr
	}

	return jobID, nil
}

// GetAsyncJob retrieves an async job by its unique job ID.
// Returns the job record or an error if the job does not exist.
func (c *Ctrl) GetAsyncJob(jobID string) (model.AsyncJob, error) {
	return c.asyncDB.GetAsyncJob(jobID)
}

// processAsyncJob is called by a worker goroutine to execute a single job.
func (c *Ctrl) processAsyncJob(params asyncJobParams) {
	if params.ProofKey != "" {
		if !params.IsWhitelisted && params.BillingReq.Fee != "" && params.BillingReq.Fee != "0" {
			defer c.ReleaseImageReserve(params.BillingReq.RequestHash)
		}
		defer c.releaseProof(params.ProofKey)
	}
	jobID := params.JobID
	svcType := params.ServiceType
	reqBody := params.RequestBody

	// fail marks the job failed. A sealed job's row stores only a fixed code
	// (0g-pc SPEC §7.5.2) and msg goes to the log alone, so no msg below may
	// carry upstream text for a sealed job; the plaintext path stores msg as
	// it always has.
	fail := func(sealedCode, msg string) {
		// A signature can precede a failed result transaction. Confirm
		// failure before eviction in case the commit outcome was ambiguous.
		if params.ProofKey != "" {
			defer func() {
				key := c.chatCacheKey(params.ProofKey)
				if c.svcCache != nil {
					if _, cached := c.svcCache.Get(key); cached {
						if job, err := c.asyncDB.GetAsyncJob(jobID); err == nil && job.Status == model.AsyncJobStatusFailed {
							c.svcCache.Delete(key)
						}
					}
				}
			}()
		}
		if params.Sealed != nil {
			c.logger.Errorf("Async job failed: jobID=%s, code=%s, detail=%s", jobID, sealedCode, msg)
			c.storeAsyncJobFailed(jobID, sealedCode)
			return
		}
		c.markAsyncJobFailed(jobID, msg)
	}

	// Mark as processing
	if err := c.asyncDB.UpdateAsyncJobStatus(jobID, model.AsyncJobStatusProcessing, nil, nil, ""); err != nil {
		c.logger.Errorf("Failed to mark async job %s as processing: %v", jobID, err)
		// Try to mark as failed so user knows
		fail(sealedAsyncErrBroker, "failed to update status: "+err.Error())
		return
	}

	// response_format=url handling, mirroring the sync path in PrepareHTTPRequest:
	// rewrite the upstream body to b64_json so the broker receives raw image bytes
	// (provider-hosted URLs are not LAN-reachable from the client). clientResponseFormat
	// captures what the caller originally asked for so we can re-rewrite the response
	// below. reqBody (forwarded to provider) is mutated; params.RequestBody stays
	// untouched so TEE signing binds the client's original bytes.
	//
	// Not for a sealed job: the async-image profile pins response_format to
	// b64_json in the envelope's cleartext (checked when it was opened), so there
	// is nothing to rewrite, and url mode could not be served sealed anyway.
	var clientResponseFormat string
	if params.Sealed == nil && (svcType == "text-to-image" || svcType == "image-editing") && len(reqBody) > 0 {
		contentType := extractContentType(params.RequestHeaders)
		var (
			orig      string
			rewritten []byte
			rwErr     error
		)
		if strings.HasPrefix(strings.ToLower(contentType), "multipart/") {
			orig, rewritten, rwErr = rewriteMultipartResponseFormat(reqBody, contentType)
		} else {
			orig, rewritten, rwErr = forceB64ResponseFormat(reqBody)
		}
		// Matches the sync path's terminal-on-failure behaviour (proxy.go:82-86):
		// swallowing rwErr would forward the un-normalised body with
		// response_format=url intact, the provider would return LAN-private URLs,
		// and because clientResponseFormat stays "" the downstream refuse-guard
		// never fires — the exact leak the rewrite exists to prevent.
		if rwErr != nil {
			fail(sealedAsyncErrBroker, "normalise image request body: "+rwErr.Error())
			return
		}
		clientResponseFormat = orig
		reqBody = rewritten
	}

	// Build target URL
	targetURL := c.Service.TargetURL
	var identity, modelName string
	if c.upstream() != nil {
		identity, modelName = params.BillingReq.Upstream, params.RouteModel
		targetURL = c.Service.EffectiveTargetURLFor(modelName, identity)
	}
	switch svcType {
	case "text-to-image":
		targetURL += "/images/generations"
		// Force wait=true for text-to-image
		parsedURL, err := url.Parse(targetURL)
		if err != nil {
			fail(sealedAsyncErrBroker, "invalid target URL: "+err.Error())
			return
		}
		q := parsedURL.Query()
		q.Set("wait", "true")
		parsedURL.RawQuery = q.Encode()
		targetURL = parsedURL.String()
	case "image-editing":
		targetURL += "/images/edits"
	}

	// Create HTTP request with background context + configurable timeout
	ctx, cancel := context.WithTimeout(context.Background(), c.asyncJobTimeout)
	defer cancel()

	var body io.Reader
	if len(reqBody) > 0 {
		body = bytes.NewBuffer(reqBody)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, body)
	if err != nil {
		fail(sealedAsyncErrBroker, "failed to create HTTP request: "+err.Error())
		return
	}

	if len(reqBody) > 0 {
		httpReq.ContentLength = int64(len(reqBody))
	}

	// Restore stored request headers (e.g. Content-Type with multipart boundary)
	if len(params.RequestHeaders) > 0 {
		var savedHeaders map[string][]string
		if err := json.Unmarshal(params.RequestHeaders, &savedHeaders); err == nil {
			for k, vals := range savedHeaders {
				for _, v := range vals {
					httpReq.Header.Add(k, v)
				}
			}
		}
	}
	// Ensure Content-Type is set even if no headers were stored
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	if c.upstream() == nil && c.Service.AdditionalSecret != nil {
		for k, v := range c.Service.AdditionalSecret {
			httpReq.Header.Set(k, v)
		}
	}

	// Last, matching PrepareHTTPRequest: the response-side header is TEE evidence,
	// so it never leaves on a request. Unreachable today (handler/async.go stores
	// only Content-Type, and targetTLSProxy is video-only while this path serves
	// images), but the invariant should hold in BOTH request builders rather than
	// rest on two restrictions that are each marked "widen later".
	httpReq.Header.Del(teeutil.HeaderUpstreamCertFingerprint)
	httpReq.Header.Del(teeutil.HeaderUpstreamCertHost)

	if params.ProofKey != "" {
		httpReq.Header.Set("X-0G-Local-Proof-Key", params.ProofKey)
		httpReq.Header.Set("X-0G-Local-Job", jobID)
		httpReq.Header.Set("X-Request-ID", params.RouterID)
	}
	// Execute the request
	var evidenceFP string
	resp, err := c.sendUpstream(httpReq, identity, modelName, func(fp string) {
		evidenceFP = fp
	})
	if err != nil {
		// The routed transport may reject a received response during
		// asset retrieval or proof validation. No images were decoded.
		if params.IsWhitelisted && c.upstream() != nil && receivedUpstreamResponse(err) {
			c.recordWhitelistedUsage(params.BillingReq, 0, 0, 0, 0, "")
		}
		fail(sealedAsyncRequestErrCode(err), "provider request failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	// Whitelist traffic has no request row. A response is the first
	// confirmation of dispatch. Record it once even if publication fails.
	var observedImages int64
	if params.IsWhitelisted && c.upstream() != nil {
		defer func() { c.recordWhitelistedUsage(params.BillingReq, 0, observedImages, 0, 0, "") }()
	}
	fingerprint := func() string {
		if c.upstream() != nil {
			return evidenceFP
		}
		return c.upstreamCertFingerprint(resp.Header, resp.TLS)
	}

	if resp.StatusCode != http.StatusOK {
		// A sealed job never reads, stores or logs the error body: a moderation
		// error can echo the prompt. The status alone is the code.
		if params.Sealed != nil {
			fail(sealedAsyncUpstreamStatus(resp.StatusCode), "provider returned status "+resp.Status)
			return
		}
		respBody, _ := io.ReadAll(resp.Body)
		detail := string(respBody)
		// Forwarder providers hide their upstream, but an upstream error body can
		// name it (e.g. {"provider":"openai"}). Strip #184 leak fields before this
		// body becomes the client-visible job ErrorMessage — mirrors the sync path's
		// handleServiceError sanitization.
		if c.Service.IsForwarder() {
			if sanitized, changed := c.sanitizeResponseBody(respBody, ""); changed {
				detail = string(sanitized)
			}
		}
		fail(sealedAsyncErrUpstream, "provider returned status "+resp.Status+": "+detail)
		return
	}

	// Read response body (original provider bytes, before any URL rewrite).
	providerRespBody, err := io.ReadAll(resp.Body)
	if err != nil {
		fail(sealedAsyncRequestErrCode(err), "failed to read provider response: "+err.Error())
		return
	}
	// For forwarder providers, strip #184 upstream identity/cost leak fields before
	// the body is stored/returned or signed. Done here (before b64 extraction, URL
	// rewrite, and signing) so every downstream consumer — including the TEE
	// signature, which must bind the bytes the client actually receives — sees the
	// sanitized bytes. sanitizeResponseBody preserves data[] (image payloads).
	if c.Service.IsForwarder() {
		if sanitized, changed := c.sanitizeResponseBody(providerRespBody, ""); changed {
			providerRespBody = sanitized
		}
	}
	respBody := providerRespBody

	// A sealed job takes a separate route from here to the store: the result is
	// sealed once (completeSealedAsyncJob writes the frame and ciphertext), the
	// row gets no ResponseBody, and the job is billed on the images actually
	// delivered, since that is the count the frame publishes for the router to
	// bill on. Everything below the plaintext block — header serialization,
	// the completion write, billing — is shared.
	var chatKey string
	if params.Sealed != nil {
		key, delivered, sErr := c.completeSealedAsyncJob(params, providerRespBody, fingerprint())
		observedImages = delivered
		if sErr != nil {
			var se *errSealedAsync
			if errors.As(sErr, &se) {
				fail(se.code, se.detail)
			} else {
				fail(sealedAsyncErrBroker, sErr.Error())
			}
			return
		}
		chatKey = key
		params.BillingReq.OutputCount = delivered
		respBody = nil
	} else {
		// For image services, try to extract b64 images once — used for both URL
		// rewriting and TEE signing (image-byte binding). extractOK stays false for
		// non-image services or when the provider did not return a b64 envelope.
		var (
			images    [][]byte
			extractOK bool
		)
		if svcType == "text-to-image" || svcType == "image-editing" {
			decoded, exErr := c.deliveryImages(providerRespBody, int(params.BillingReq.OutputCount))
			if c.upstream() != nil && (exErr != nil || len(decoded) == 0) {
				fail(sealedAsyncErrUpstream, "no usable image result")
				return
			}
			if exErr == nil {
				observedImages = int64(len(decoded))
				images = decoded
				if c.upstream() != nil {
					params.BillingReq.OutputCount = int64(len(images))
				}
				extractOK = true
			} else if clientResponseFormat == "url" {
				// Refuse rather than pass through: provider bytes may carry LAN URLs
				// the client can't reach, which is exactly what rewriting prevents.
				fail(sealedAsyncErrUpstream, "provider returned non-b64 image response, refusing to forward: "+exErr.Error())
				return
			}
		}

		// If the caller asked for response_format=url, persist decoded images locally
		// and rewrite data[].b64_json → data[].url. Routed jobs use a fresh handle
		// disclosed only in the completed result. Legacy URLs retain jobID. Store / build
		// failures fall back to b64 (safe — body is confirmed b64 above).
		if clientResponseFormat == "url" && extractOK {
			// Fail-closed when store is nil: silently storing b64 violates the
			// client's explicit contract. See handleTextToImageResponse.
			if c.imageStore == nil {
				c.logger.Errorf("Async job %s: URL requested but imageStore is nil (check newImageStore startup warning)", jobID)
				fail(sealedAsyncErrBroker, "response_format=url requested but image store is disabled")
				return
			}
			imageKey := jobID
			if c.upstream() != nil {
				imageKey = uuid.NewString()
			}
			if stErr := c.imageStore.store(imageKey, images); stErr != nil {
				c.logger.Warnf("Async job %s: store images failed, returning b64: %v", jobID, stErr)
			} else if rewritten, bErr := buildURLResponse(providerRespBody, imageKey, len(images), c.Service.ServingURL); bErr != nil {
				c.logger.Warnf("Async job %s: build URL response failed, returning b64: %v", jobID, bErr)
			} else {
				respBody = rewritten
			}
		}

		// The poll handler embeds data as json.RawMessage inside a JSON
		// envelope. Sign and persist the bytes that encoding will emit.
		if c.upstream() != nil {
			respBody, err = json.Marshal(json.RawMessage(respBody))
			if err != nil {
				fail(sealedAsyncErrUpstream, "invalid image result JSON")
				return
			}
		}

		// TEE response signing — mirrors the sync path in text_to_image.go /
		// image_editing.go. Dispatch on the trust model:
		//   - Centralized: routing proof binds the TLS fingerprint to req/resp
		//     hashes. Content cannot be attested because the provider is a black box.
		//   - Decentralized !TargetSeparated: sign decoded image bytes directly
		//     (image services) or full response (others).
		//   - Decentralized TargetSeparated: no signing; the remote TEE signs.
		// Routed proofs bind the result object the client retrieves in data.
		switch {
		case c.Service.IsCentralized():
			chatKey = params.ProofKey
			if chatKey == "" {
				chatKey = uuid.NewString()
			}
			if err := c.signCentralizedRoutingProof(params.RequestBody, c.imageProofBody(providerRespBody, respBody), chatKey, fingerprint(), params.BillingReq.Upstream); err != nil {
				if c.upstream() != nil {
					fail(sealedAsyncErrBroker, "routing proof unavailable")
					return
				}
				c.logger.Warnf("Async job %s: routing proof not created (TEE verification unavailable): %v", jobID, err)
				chatKey = ""
			}
		case !c.Service.TargetSeparated:
			chatKey = uuid.NewString()
			var signErr error
			if extractOK && len(images) > 0 {
				signErr = c.signImageResponse(params.RequestBody, images, chatKey)
			} else {
				signErr = c.signChatWithKey(params.RequestBody, providerRespBody, chatKey)
			}
			if signErr != nil {
				c.logger.Warnf("Failed to sign async job %s response (TEE verification will be unavailable): %v", jobID, signErr)
				chatKey = "" // don't store an unusable key
			}
		}
	}

	// Serialize response headers, including ZG-Res-Key for TEE verification
	headerMap := make(map[string][]string)
	for k, v := range resp.Header {
		// Same #184 filter the sync path applies before forwarding. Only ZG-Res-Key is
		// replayed to clients today, but storing upstream identity headers (including
		// the broker-internal upstream cert fingerprint) keeps them one code change
		// away from being served.
		if isUpstreamLeakHeader(k) {
			continue
		}
		headerMap[k] = v
	}
	if chatKey != "" {
		headerMap["ZG-Res-Key"] = []string{chatKey}
	}
	headerBytes, err := json.Marshal(headerMap)
	if err != nil {
		fail(sealedAsyncErrBroker, "failed to marshal response headers: "+err.Error())
		return
	}

	// Store result and bill atomically — if either fails, both roll back.
	// This ensures the user is never billed for a result they cannot retrieve.
	expiresAt := time.Now().Add(c.asyncResultTTL)

	if params.IsWhitelisted {
		// Whitelisted users: just store the result, no billing
		if err := c.asyncDB.UpdateAsyncJobStatus(jobID, model.AsyncJobStatusCompleted, respBody, headerBytes, ""); err != nil {
			c.logger.Errorf("Failed to store result for async job %s, marking as failed: %v", jobID, err)
			fail(sealedAsyncErrBroker, "failed to store result: "+err.Error())
			return
		}
		if err := c.asyncDB.UpdateAsyncJobExpiry(jobID, &expiresAt); err != nil {
			c.logger.Warnf("Failed to update expiry for job %s (non-critical): %v", jobID, err)
		}
	} else {
		// Non-whitelisted users: store result + billing in a single transaction
		var outputFeeStr, totalFeeStr string
		if params.OutputPrice != "" {
			outputFeeStr, totalFeeStr, err = asyncFeesAtPrice(params.BillingReq, svcType, params.OutputPrice)
		} else {
			outputFeeStr, totalFeeStr, err = c.calculateAsyncJobFees(params.BillingReq, svcType)
		}
		if err != nil {
			c.logger.Errorf("Failed to calculate fees for async job %s, marking as failed: %v", jobID, err)
			fail(sealedAsyncErrBroker, "failed to calculate fees: "+err.Error())
			return
		}

		if err := c.asyncDB.CompleteAsyncJobWithBilling(
			jobID, respBody, headerBytes, &expiresAt,
			params.BillingReq.RequestHash, outputFeeStr, totalFeeStr, params.BillingReq.OutputCount,
		); err != nil {
			c.logger.Errorf("Failed to store result and bill async job %s, marking as failed (user will not be billed): %v", jobID, err)
			fail(sealedAsyncErrBroker, "failed to store result: "+err.Error())
			return
		}
	}

	c.logger.Infof("Async job completed: jobID=%s, svcType=%s, responseSize=%d bytes",
		jobID, svcType, len(respBody))
}

// calculateAsyncJobFees computes the output fee and total fee for an async job.
func (c *Ctrl) calculateAsyncJobFees(billingReq model.Request, svcType string) (outputFeeStr, totalFeeStr string, err error) {
	service, err := c.GetCachedService(context.Background())
	if err != nil {
		return "", "", errors.Wrap(err, "get cached service")
	}
	return asyncFeesAtPrice(billingReq, svcType, service.OutputPrice)
}

func asyncFeesAtPrice(billingReq model.Request, svcType, price string) (outputFeeStr, totalFeeStr string, err error) {
	outputFee, err := util.Multiply(price, billingReq.OutputCount)
	if err != nil {
		return "", "", errors.Wrap(err, "calculate output fee")
	}

	totalFeeStr = outputFee.String()
	if svcType == "image-editing" && billingReq.InputFee != "" && billingReq.InputFee != "0" {
		totalFee, err := util.Add(billingReq.InputFee, outputFee.String())
		if err != nil {
			return "", "", errors.Wrap(err, "calculate total fee")
		}
		totalFeeStr = totalFee.String()
	}

	return outputFee.String(), totalFeeStr, nil
}

// markAsyncJobFailed is a helper to mark a job as failed with an error message.
func (c *Ctrl) markAsyncJobFailed(jobID, errMsg string) {
	c.logger.Errorf("Async job failed: jobID=%s, error=%s", jobID, errMsg)
	c.storeAsyncJobFailed(jobID, errMsg)
}

// storeAsyncJobFailed writes the failed status and errMsg without logging errMsg,
// for a caller that has logged what it may (a sealed job logs its detail, never
// the upstream text the row is kept free of).
func (c *Ctrl) storeAsyncJobFailed(jobID, errMsg string) {
	if err := c.asyncDB.UpdateAsyncJobStatus(jobID, model.AsyncJobStatusFailed, nil, nil, errMsg); err != nil {
		c.logger.Errorf("Failed to mark async job %s as failed: %v", jobID, err)
	}
}

// extractContentType pulls Content-Type out of the JSON-serialised request headers
// stored on an async job. Returns "" when the header is absent or the blob is
// unparseable — callers must handle both.
func extractContentType(reqHeaders []byte) string {
	if len(reqHeaders) == 0 {
		return ""
	}
	var saved map[string][]string
	if err := json.Unmarshal(reqHeaders, &saved); err != nil {
		return ""
	}
	for k, vals := range saved {
		if strings.EqualFold(k, "Content-Type") && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}
