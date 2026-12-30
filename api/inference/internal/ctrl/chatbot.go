package ctrl

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"mime"
	"net/http"
	"strings"
	"time"

	"compress/flate"
	"compress/gzip"

	"github.com/google/uuid"

	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/common/util"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/modalprice"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// ChatSignature, SigningAlgo, ChatPrefix, and the chat-signing helpers
// (signChatWithKey, signImageResponse, signCentralizedRoutingProof, chatCacheKey)
// live in signing.go — they are shared TEE-signing infrastructure, not
// chatbot-specific logic.

// MessageContent can hold either a plain string or an array of content parts
// (OpenAI multimodal/vision format). This enables support for requests like:
//
//	{"role": "user", "content": "Hello"}
//	{"role": "user", "content": [{"type":"text","text":"Describe this"},{"type":"image_url","image_url":{"url":"data:image/png;base64,..."}}]}
type MessageContent struct {
	// Text holds the content when it is a plain string.
	Text string
	// Parts holds the content when it is a multimodal array.
	Parts []ContentPart
}

// ContentPart represents one element of a multimodal content array.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL holds an image reference in an OpenAI-compatible content part.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

func (mc MessageContent) MarshalJSON() ([]byte, error) {
	if len(mc.Parts) > 0 {
		return json.Marshal(mc.Parts)
	}
	return json.Marshal(mc.Text)
}

func (mc *MessageContent) UnmarshalJSON(data []byte) error {
	// Try string first (most common case and all LLM responses).
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &mc.Text)
	}
	// Try array (multimodal input).
	if len(data) > 0 && data[0] == '[' {
		if err := json.Unmarshal(data, &mc.Parts); err != nil {
			return err
		}
		// Also populate Text with concatenated text parts for convenience.
		var sb strings.Builder
		for _, p := range mc.Parts {
			if p.Type == "text" {
				sb.WriteString(p.Text)
			}
		}
		mc.Text = sb.String()
		return nil
	}
	// null or other — treat as empty.
	return nil
}

// RequestMessage represents a message in an OpenAI chat completion request.
// Content supports both plain string and multimodal array formats.
type RequestMessage struct {
	Role    string         `json:"role"`
	Content MessageContent `json:"content"`
}

type RequestBody struct {
	Messages []RequestMessage `json:"messages"`
}

type CompletionChunk struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
	// CacheWriteTokens is where the OpenAI-compatible ecosystem actually reports
	// cache-creation tokens. OpenRouter documents it here, nested beside
	// cached_tokens, and dgrid's OpenAI-surface models emit it here too; no
	// upstream we integrate reports it at the usage top level. sanitize.go has
	// always classified it as a token-detail sub-field (leakKeysIfZero), so this
	// is where the rest of the codebase already assumed it lived.
	//
	// Read cache-write counts through Usage.EffectiveCacheWriteTokens rather than
	// touching either field directly, so a new decode path cannot miss one.
	//
	// omitempty: this field is decode-only, so keeping it out of any re-marshalled
	// usage object leaves the response shape clients see exactly as it was.
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	// The prompt's modality split (Qwen omni and other OpenAI-compatible
	// multimodal upstreams report it). Read only by modality pricing — see
	// modalityUsage. Decode-only, omitempty for the same reason as above.
	TextTokens  int `json:"text_tokens,omitempty"`
	ImageTokens int `json:"image_tokens,omitempty"`
	VideoTokens int `json:"video_tokens,omitempty"`
	AudioTokens int `json:"audio_tokens,omitempty"`
}

// CompletionTokensDetails is the completion's modality split; audio_tokens
// drives modality pricing's audio-output rate. Decode-only.
type CompletionTokensDetails struct {
	TextTokens  int `json:"text_tokens,omitempty"`
	AudioTokens int `json:"audio_tokens,omitempty"`
}

type Usage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	// CacheWriteTokens is the number of DEFAULT-tier (5-minute) cache-creation
	// ("cache write") input tokens: a subset of PromptTokens that the upstream
	// charged a write premium for. On the Anthropic path toUsage populates it from
	// cache_creation.ephemeral_5m_input_tokens (or the whole
	// cache_creation_input_tokens when no TTL breakdown is present).
	//
	// On the OpenAI path this top-level field stays zero: every upstream measured
	// nests the count in prompt_tokens_details instead (see
	// PromptTokensDetails.CacheWriteTokens). It is kept because the Anthropic path
	// populates it and because an upstream may yet report it here.
	//
	// Billed at a premium when cacheTokenBilling.WriteMultiplier* is configured
	// (see computeInputFee); otherwise it bills at full input price. Read it via
	// EffectiveCacheWriteTokens, which covers both locations.
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	// CacheWrite1hTokens is the number of 1-hour-TTL cache-creation input tokens,
	// a subset of PromptTokens disjoint from CacheWriteTokens. On the Anthropic
	// path toUsage populates it from cache_creation.ephemeral_1h_input_tokens.
	// Billed at cacheTokenBilling.Write1hMultiplier* when configured, otherwise at
	// the default write multiplier, otherwise at full input price.
	CacheWrite1hTokens int `json:"cache_write_1h_tokens,omitempty"`
}

// EffectiveCacheWriteTokens is the DEFAULT-tier (5-minute) cache-write token
// count, taken from wherever the upstream reported it: the usage top level (the
// Anthropic path, populated by toUsage) or nested in prompt_tokens_details (the
// OpenAI path, which is where OpenRouter and dgrid put it). The top level wins
// when both are non-zero; the two are the same quantity, never additive, so
// summing them would double-charge the write premium.
//
// Every cache-write read goes through here. Reading either field directly is how
// the OpenAI path silently billed cache-creation tokens at 1x input for as long
// as only the top-level field was consulted.
func (u *Usage) EffectiveCacheWriteTokens() int {
	if u.CacheWriteTokens > 0 {
		return u.CacheWriteTokens
	}
	if u.PromptTokensDetails != nil {
		return u.PromptTokensDetails.CacheWriteTokens
	}
	return 0
}

type Choice struct {
	Message ResponseMessage `json:"message"`
	Delta   struct {
		Content string `json:"content"`
	} `json:"delta"`
	FinishReason string `json:"finish_reason"`
}

// ResponseMessage represents a message in an LLM response.
// Content is always a plain string in responses.
type ResponseMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (c *Ctrl) handleChatbotResponse(ctx *gin.Context, resp *http.Response, account model.User, outputPrice string, reqBody []byte, reqModel model.Request) error {
	isStream, err := isStream(reqBody)
	if err != nil {
		c.handleBrokerError(ctx, err, "check if stream")
		return err
	}
	// The stream branch is chosen by the CLIENT's `stream: true`, but only the
	// upstream decides whether it actually answers with SSE. An upstream that
	// ignores the flag replies with one `application/json` body, and running
	// that through sanitizeStreamLine drops every line (nothing matches
	// "data: {...}") — the client got 200 and zero bytes while the raw body was
	// still read and BILLED. Fall back to the non-stream path so the user gets
	// what they paid for; it is not SSE, but it is the answer.
	if isStream && spmlJSONFallback(c.Service.IsSPML(), resp.Header.Get("Content-Type")) {
		c.logger.Warnf("request %s asked for stream but upstream replied Content-Type %q; forwarding non-streamed",
			reqModel.RequestHash, resp.Header.Get("Content-Type"))
		isStream = false
	}

	if !isStream {
		return c.handleChargingResponse(ctx, resp, account, outputPrice, reqBody, reqModel)
	} else {
		return c.handleChargingStreamResponse(ctx, resp, account, outputPrice, reqBody, reqModel)
	}
}

// spmlJSONFallback preserves the existing stream behavior for other providers
// and for upstream responses that do not explicitly advertise JSON.
func spmlJSONFallback(spml bool, contentType string) bool {
	if !spml {
		return false
	}
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "application/json"
}

// responseIDRewrite is the id the client-facing chat body gets in place of the
// upstream's (#184), or "" to keep the upstream id.
//
// A decentralized TargetSeparated provider keeps it: the remote TEE signs, the
// broker sets no ZG-Res-Key, and the only handle anyone has on that signature is
// the upstream's own id — the router falls back to the body id and the broker
// forwards /signature/{id} upstream. Rewritten, that id names nothing upstream
// and every response fails verification (Redpill: 404 "receipt id not found").
// Standard (also TargetSeparated) has no signature to fetch, and a sealed E2EE
// reply is signed here under chatKey, so both still get the broker-issued id.
func (c *Ctrl) responseIDRewrite(chatKey string, e2eeSealed bool) string {
	if c.Service.TargetSeparated && !c.Service.IsForwarder() && !e2eeSealed {
		return ""
	}
	return "chatcmpl-" + chatKey
}

func (c *Ctrl) handleChargingResponse(ctx *gin.Context, resp *http.Response, account model.User, outputPrice string, reqBody []byte, reqModel model.Request) error {
	defer resp.Body.Close()

	c.providerHooks().onChargedResponse(resp, reqModel)

	chatKey := uuid.NewString()

	// Set ZG-Res-Key for broker-signed responses:
	// - Decentralized: when LLM is in same network (!TargetSeparated)
	// - Centralized: always (broker TEE signs routing proof)
	// - E2EE sealed: always (broker TEE signs the §8 ciphertext binding), so the
	//   client can fetch the signature even from a TargetSeparated provider.
	_, e2eeSealed := e2eeSealedRequest(ctx)
	if !c.Service.TargetSeparated || c.Service.IsCentralized() || e2eeSealed {
		c.logger.Debug("Setting ZG-Res-Key header for broker-signed response")
		ctx.Writer.Header().Set("ZG-Res-Key", chatKey)
	}

	// Read the full response body first to ensure complete data for billing,
	// regardless of whether the client is still connected.
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		c.handleBrokerError(ctx, err, "read from body")
		return err
	}

	// Decode before sanitizing so leak-field stripping runs on inspectable JSON
	// even if the upstream compressed despite our identity request (#184). When
	// we decode, serve identity and drop the now-stale Content-Encoding header.
	clientBody := respBody
	if enc := resp.Header.Get("Content-Encoding"); isCompressedEncoding(enc) {
		if decoded, derr := decodeBody(respBody, enc); derr == nil {
			clientBody = decoded
			ctx.Writer.Header().Del("Content-Encoding")
		} else {
			c.logger.Warnf("#184 leak sanitization SKIPPED: could not decode %s response; forwarding upstream body unsanitized (potential identity/cost leak): %v", enc, derr)
		}
	}

	clientBody = c.rewriteResponseModel(ctx, clientBody)
	// Strip upstream identity/cost/fingerprint fields and rewrite the upstream id
	// to a broker-issued one before forwarding (#184) — unless a remote TEE signs
	// under that id (see responseIDRewrite).
	if sanitized, changed := c.sanitizeResponseBody(clientBody, c.responseIDRewrite(chatKey, e2eeSealed)); changed {
		clientBody = sanitized
	}

	// E2EE (0g-pc SPEC §7): if the request arrived sealed, seal the sensitive
	// response fields (choices) to the client's ephemeral key before forwarding.
	// clientBody stays PLAINTEXT for billing (which reads raw respBody); the §8
	// signature instead binds the on-wire aad‖ciphertext of the sealed frame.
	outBody := clientBody
	var e2eeSignedText string
	if sealed, isSealed, respBindHash, sealErr := c.maybeSealNonStreamResponse(ctx, clientBody); isSealed {
		if sealErr != nil {
			// Fail-closed: never forward plaintext for a sealed request.
			noContentHash := errors.Is(sealErr, errNoContentHash)
			if noContentHash {
				// Not a provider's failure: the model answered, and a prompt can make it
				// answer what has no content hash. Attributed to the client, so that the
				// router neither counts it against this provider nor asks another one.
				ctx.Writer.Header().Del("ZG-Res-Key")
				ctx.Set("ignoreError", true)
				ctx.Set(monitor.CtxKeyFailureSource, monitor.FailureSourceClient)
				c.logger.Infof("refusing an answer that has no content hash, request=%s", reqModel.RequestHash)
			}
			c.handleBrokerError(ctx, sealErr, "seal response")
			if noContentHash {
				// The work is done, so it is billed.
				if err := c.decodeAndProcess(ctx, respBody, resp.Header.Get("Content-Encoding"), nil, outputPrice, false, reqModel); err != nil {
					c.logger.Errorf("decode and process failed: %v", err)
				}
			}
			return sealErr
		}
		outBody = sealed
		// Assemble the §8 signed text from the on-wire request/response bindings
		// (proof package) while the sealed bytes are in hand; the request half was
		// captured at unseal time.
		reqBindHash, ok := e2eeReqBindHash(ctx)
		if !ok {
			err := fmt.Errorf("e2ee response: request binding hash missing from context")
			c.handleBrokerError(ctx, err, "sign response")
			return err
		}
		e2eeSignedText = proof.SignedTextE2EEFromHashes(reqBindHash, respBindHash)
	}

	// Cache the signature BEFORE flushing the body, so that by the time the client
	// reads ZG-Res-Key and fetches GET /v1/proxy/signature/{chatID}, the signature
	// already resolves rather than racing a post-flush cache write (issue #619).
	// signData is the plaintext the client can verify (clientBody); fall back to the
	// raw upstream body only if nothing was forwarded. A signing failure fails the
	// request closed rather than flushing a body the client cannot verify.
	signData := clientBody
	if len(signData) == 0 {
		signData = respBody
	}
	if err := c.signChatResponse(ctx, reqBody, signData, chatKey, e2eeSignedText, reqModel.Upstream); err != nil {
		// A signing failure here is a broker fault (signChatE2EE/signChatWithKey
		// only fail when crypto.Sign does, i.e. a bad ProviderSigner), so surface
		// it as 500, not the errors.Response default of 400.
		c.handleBrokerError(ctx, errors.Internal(err), "sign response")
		return err
	}

	// Attempt to write the response to the client. If the client has already
	// disconnected (broken pipe, connection reset), log a warning but continue
	// to billing so GPU work is not wasted without payment.
	if _, writeErr := ctx.Writer.Write(outBody); writeErr != nil {
		if c.isClientDisconnectError(writeErr) {
			ctx.Set("ignoreError", true)
			c.logger.Warnf("Client disconnected during non-streaming response, billing for completed response (%d bytes)", len(respBody))
		} else {
			c.handleBrokerError(ctx, writeErr, "write response body")
			// Still proceed to billing below
		}
	}

	// Always process billing regardless of client connection state; billing uses
	// the raw respBody. The signature was already cached above, before the flush.
	if err := c.decodeAndProcess(ctx, respBody, resp.Header.Get("Content-Encoding"), nil, outputPrice, false, reqModel); err != nil {
		c.logger.Errorf("decode and process failed: %v", err)
		return err
	}

	return nil
}

func (c *Ctrl) handleChargingStreamResponse(ctx *gin.Context, resp *http.Response, account model.User, outputPrice string, reqBody []byte, reqModel model.Request) error {
	defer resp.Body.Close()
	observation := chatObservation{whitelisted: reqModel.IsWhitelisted}
	defer c.observeChat(ctx, &observation)

	c.providerHooks().onChargedResponse(resp, reqModel)

	// The stream path sanitizes raw SSE lines and cannot transparently decode a
	// compressed stream (sanitizeStreamLine works line-by-line). We force
	// Accept-Encoding: identity upstream, so a compressed SSE response means the
	// upstream ignored that — surface it: leak sanitization (#184) would no-op on
	// compressed bytes. (SSE is virtually never compressed since it defeats
	// incremental flushing.)
	if isCompressedEncoding(resp.Header.Get("Content-Encoding")) {
		c.logger.Warnf("streaming response has Content-Encoding %q despite identity request; SSE leak sanitization may be skipped", resp.Header.Get("Content-Encoding"))
	}

	chatKey := uuid.NewString()

	// Set ZG-Res-Key for broker-signed responses (see handleChargingResponse for details)
	_, e2eeSealed := e2eeSealedRequest(ctx)
	if !c.Service.TargetSeparated || c.Service.IsCentralized() || e2eeSealed {
		c.logger.Debug("Setting ZG-Res-Key header for broker-signed streaming response")
		ctx.Writer.Header().Set("ZG-Res-Key", chatKey)
	}

	var rawBody bytes.Buffer
	// clientBody accumulates the sanitized PLAINTEXT SSE lines (comment lines
	// dropped, leak fields stripped, model rewritten). Under E2EE the bytes sent
	// to the client are sealed; clientBody stays plaintext for billing, while the
	// §8 signature binds the on-wire aad‖ciphertext of each sealed frame.
	var clientBody bytes.Buffer

	// E2EE (0g-pc SPEC §7): per-stream frame sealer, nil when the request is not
	// sealed. Set up before streaming so a setup failure fails the request rather
	// than leaking plaintext frames.
	frameSealer, err := c.newResponseFrameSealer(ctx)
	if err != nil {
		c.handleBrokerError(ctx, err, "set up response sealer")
		return err
	}

	var streamErr error = nil
	var clientDisconnected bool = false
	// answered: the frame that ends the answer came from the upstream's own end of
	// stream and reached the client. A final frame this broker adds at EOF does not
	// count, because the upstream stopped partway. Only a complete answer gets the
	// content signature a request may have asked for (0g-pc SPEC §8.3).
	answered := false
	var silentReadBytes int64 = 0
	const maxSilentReadBytes int64 = 10 * 1024 * 1024 // 10MB limit to prevent abuse

	// The usage of a direct or SPML stream comes at its end, so the stream is read
	// through independently of the client connection. The connection state is taken
	// from the write result: a canceled request context may also be a client that
	// closed just its sending side and still receives.
	readThrough := !reqModel.IsWhitelisted || c.Service.IsSPML()
	respHash := "" // set when the end of the stream was read without its client
	rc := http.NewResponseController(ctx.Writer)
	// The writes of one stream share a time budget of half the upstream's total
	// timeout, which leaves the rest for reading the stream to its end.
	writeBudget := time.Duration(math.MaxInt64)
	if c.httpClient != nil && c.httpClient.Timeout > 0 {
		writeBudget = c.httpClient.Timeout / 2
	}
	send := func(w io.Writer, s string) error {
		if readThrough {
			// Not every writer supports deadlines; without one a write is unbounded.
			start := time.Now()
			_ = rc.SetWriteDeadline(start.Add(min(clientWriteTimeout, writeBudget)))
			defer func() {
				writeBudget -= time.Since(start)
				_ = rc.SetWriteDeadline(time.Time{})
			}()
		}
		_, err := w.Write([]byte(s))
		if err == nil {
			ctx.Writer.Flush()
		}
		return err
	}

	step := func(w io.Writer) bool {
		reader := bufio.NewReader(io.TeeReader(resp.Body, &rawBody))

		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				if err == io.EOF {
					// E2EE (§7): if the upstream closed without a [DONE] sentinel, the
					// synthetic final frame was never emitted. Emit it now so the client
					// still receives exactly one completion marker (a missing final frame
					// is a truncation on the client). Skip if the client already left.
					if frameSealer != nil && !clientDisconnected {
						fin, ferr := frameSealer.finalFrameLine()
						switch {
						case ferr != nil:
							// Nothing can be sent to the client at EOF, so the one thing
							// that must not happen is silence: the client will reject this
							// stream as a truncation (§7) and only this log says why.
							c.logger.Errorf("e2ee stream: could not synthesize the final frame at EOF, the client will see a truncated stream: %v", ferr)
						case fin != "":
							_ = send(w, fin) // the stream is over either way
						}
					}
					return false
				}
				observation.interrupted = true
				c.handleBrokerError(ctx, err, "read from body")
				streamErr = err
				return false
			}

			// Sanitize before forwarding: drop SSE keepalive/comment lines and strip
			// upstream identity/cost leak fields (#184). The raw line is captured in
			// rawBody (via TeeReader) for billing; the sanitized line is accumulated
			// in clientBody so the signature attests what the client receives.
			clientLine, forward := c.sanitizeStreamLine(ctx, line, c.responseIDRewrite(chatKey, e2eeSealed))
			if forward {
				clientBody.WriteString(clientLine)
			}

			// E2EE (§7): seal the forwardable line to the client's ephemeral key.
			// clientBody above keeps the plaintext (for §8 signing); only the bytes
			// written to the client are sealed.
			outLine := clientLine
			if forward && frameSealer != nil {
				sealedLine, sErr := frameSealer.sealSSELine(clientLine)
				if sErr != nil {
					// Fail-closed: a sealed request whose frame cannot be sealed must
					// not receive plaintext. Stop the stream.
					c.handleBrokerError(ctx, sErr, "seal stream frame")
					streamErr = sErr
					answered = false // more of the answer followed its final frame
					return false
				}
				outLine = sealedLine
			}

			// Only write to client if still connected
			if !clientDisconnected && forward {
				streamErr = send(w, outLine)
				if streamErr != nil {
					// Check if this is a client disconnection error
					if readThrough || c.isClientDisconnectError(streamErr) {
						// Mark as ignorable and continue reading silently for complete billing
						ctx.Set("ignoreError", true)
						clientDisconnected = true
						c.logger.Warnf("Client disconnected, continuing to read from backend for accurate billing")
						if readThrough && !isCompressedEncoding(resp.Header.Get("Content-Encoding")) {
							// Read the rest without keeping it. The bytes read ahead of
							// this line are already in rawBody; hand them over.
							ahead, _ := reader.Peek(reader.Buffered())
							ahead = bytes.Clone(ahead)
							rawBody.Truncate(rawBody.Len() - len(ahead))
							respDigest := sha256.New()
							respDigest.Write(clientBody.Bytes())
							rest, rErr := c.drainStream(io.MultiReader(bytes.NewReader(ahead), resp.Body), rawBody.Bytes(), func(line string) {
								if l, ok := c.sanitizeStreamLine(ctx, line, c.responseIDRewrite(chatKey, e2eeSealed)); ok {
									respDigest.Write([]byte(l))
									if answered { // the same check as for a client that is still there
										if _, err := frameSealer.sealSSELine(l); err != nil {
											answered = false
										}
									}
								}
							})
							rawBody.Write(rest)
							respHash = hex.EncodeToString(respDigest.Sum(nil))
							if rErr != nil {
								observation.interrupted = true
								streamErr = rErr
							}
							return false
						}
						// Don't return false, continue reading
					} else {
						// For other errors, stop immediately
						c.handleBrokerError(ctx, streamErr, "write to stream")
						return false
					}
				} else {
					answered = frameSealer != nil && frameSealer.emittedFinal
				}
			}

			// If client disconnected, count silent read bytes and check limit
			if clientDisconnected {
				silentReadBytes += int64(len(line))
				if silentReadBytes > maxSilentReadBytes {
					c.logger.Warnf("Reached max silent read limit (%d bytes), stopping to prevent abuse", maxSilentReadBytes)
					return false
				}
			}
		}
	}
	if readThrough {
		// Gin may skip step entirely if the client left while waiting for
		// upstream headers. Read through the final usage in that case too.
		step(ctx.Writer)
		if !clientDisconnected {
			_ = send(ctx.Writer, "") // flush within the deadline
		}
	} else {
		observation.disconnected = ctx.Stream(step)
	}

	observation.disconnected = observation.disconnected || clientDisconnected
	// Process billing regardless of stream error
	// If client disconnected but we continued reading, we have complete data for accurate billing
	// If there was a read error from backend, we still bill for what we received
	// Finalize the §8 streaming binding over the sealed frames actually emitted
	// (in send order, final frame last). ok is false for a degenerate empty
	// stream, so we skip caching a signature rather than bind sha256("").
	var e2eeSignedText string
	if frameSealer != nil {
		frameSealer.logDroppedAfterFinal()
		if answered {
			frameSealer.completeContent()
		}
		if text, ok, terr := frameSealer.signedText(); terr != nil {
			c.logger.Errorf("e2ee stream signing text: %v", terr)
		} else if ok {
			e2eeSignedText = text
		}
	}

	if rawBody.Len() > 0 {
		if streamErr != nil {
			if clientDisconnected && !observation.interrupted {
				c.logger.Infof("Client disconnected, processing stream for billing (%d bytes received)", rawBody.Len())
			} else {
				c.logger.Warnf("Stream error occurred, billing for partial response (received %d bytes): %v", rawBody.Len(), streamErr)
			}
		}

		// Cache the signature the moment the stream completes — before billing,
		// which may settle synchronously — so a client already holding ZG-Res-Key
		// can resolve GET /v1/proxy/signature/{chatID} without racing settlement
		// (issue #619). Streaming inherently cannot sign before the last frame is
		// flushed, so this narrows the window to the cache write itself. A signing
		// failure is logged, never returned, so it cannot skip billing below.
		signData := clientBody.Bytes()
		if len(signData) == 0 {
			signData = rawBody.Bytes()
		}
		if respHash == "" {
			respHash = sha256Hex(signData)
		}
		if signErr := c.signChatResponseHash(ctx, reqBody, respHash, chatKey, e2eeSignedText, reqModel.Upstream); signErr != nil {
			c.logger.Errorf("sign streaming response: %v", signErr)
		}

		if err := c.decodeAndProcess(ctx, rawBody.Bytes(), resp.Header.Get("Content-Encoding"), &observation, outputPrice, true, reqModel); err != nil {
			c.logger.Errorf("Failed to process response for billing: %v", err)
			// If we had a stream error, return it; otherwise return the decode error
			if streamErr != nil {
				return streamErr
			}
			c.handleBrokerError(ctx, err, "decode and process")
			return err
		}
	}

	// If there was a stream error but no data, return the error
	if streamErr != nil && rawBody.Len() == 0 {
		return streamErr
	}

	// A clean 200 with an empty body bills nothing — surface it so a silently
	// free upstream response leaves a breadcrumb rather than vanishing.
	if streamErr == nil && rawBody.Len() == 0 {
		c.logger.Warnf("streaming response completed with empty body; nothing to bill")
	}

	return nil
}

func (c *Ctrl) decodeAndProcess(ctx context.Context, data []byte, encodingType string, observation *chatObservation, outputPrice string, isStream bool, reqModel model.Request) error {
	// Decode the raw data
	decodeReader := initializeReader(bytes.NewReader(data), encodingType)
	decodedBody, err := io.ReadAll(decodeReader)
	if err != nil {
		return errors.Wrap(err, "Error decoding body")
	}

	var output string
	var usage *Usage

	if !isStream {
		// Detect format for non-stream response
		format := detectResponseFormat(decodedBody)
		if format == FormatLiteLLM {
			if err := c.processLiteLLMSingleResponse(ctx, decodedBody, outputPrice, &output, reqModel.RequestHash, &usage, reqModel.IsWhitelisted); err != nil {
				return err
			}
		} else {
			if err := c.processSingleResponse(ctx, decodedBody, outputPrice, &output, reqModel.RequestHash, &usage, reqModel.IsWhitelisted); err != nil {
				return err
			}
		}
	} else {
		observation.body = decodedBody
		defer func() { observation.output, observation.usage = output, usage }()
		// Parse and decode data line by line for streams
		lines := bytes.Split(decodedBody, []byte("\n"))

		// Detect stream format from first non-empty line
		var format ResponseFormat = FormatOpenAI
		for _, line := range lines {
			if !isLineEmpty(line) {
				format = detectStreamFormat(line)
				break
			}
		}

		if format == FormatLiteLLM {
			if err := c.processLiteLLMStream(ctx, lines, outputPrice, &output, &usage, reqModel.RequestHash, reqModel.IsWhitelisted); err != nil {
				return err
			}
		} else {
			if err := c.processOpenAIStream(ctx, lines, outputPrice, &output, &usage, reqModel.RequestHash, reqModel.IsWhitelisted); err != nil {
				return err
			}
		}
		observation.processed = true
	}

	// Whitelisted traffic bypasses billing/settlement (so it never enters the hourly
	// rollup via settlement) but still hits the upstream; count it for reconciliation.
	if reqModel.IsWhitelisted {
		// Always record the request, even when the upstream response carried no parseable
		// usage (malformed/partial): the request still hit the upstream, and whitelisted
		// traffic has no other capture (no request row), so dropping it would make it
		// permanently invisible to reconciliation — the exact leak this is meant to catch.
		// Unknown token counts are recorded as 0 (RequestCount still 1).
		var input, output, cached, cacheWrite int64
		var rateClass string
		if usage != nil {
			input, output = int64(usage.PromptTokens), int64(usage.CompletionTokens)
			if usage.PromptTokensDetails != nil {
				cached = int64(usage.PromptTokensDetails.CachedTokens)
			}
			cacheWrite = int64(usage.EffectiveCacheWriteTokens() + usage.CacheWrite1hTokens)
			// Stamp the applied input-length tier so whitelisted chatbot traffic (unbilled by
			// the broker, but still billed by the vendor at the tiered rate) reconciles per-tier
			// like billable traffic. Best-effort: a pricing lookup failure just leaves it "".
			if prices, err := c.GetBillingPrices(ctx); err == nil {
				rateClass = matchedTierRateClass(c.effectiveTiers(prices.Tiers), usage.PromptTokens)
			}
		}
		c.recordWhitelistedUsage(reqModel, input, output, cached, cacheWrite, rateClass)
	}

	return nil
}

// signChatResponse caches the TEE signature for a completed chat response under
// chatKey, selecting the scheme by request/provider type:
//   - E2EE sealed request → §8 signature over the on-wire aad‖ciphertext
//     (e2eeSignedText, pre-assembled by the caller from the exact sealed bytes),
//     plus the content signature (§8.3) when the request asked for one.
//     This takes precedence over the routing-proof path so a sealed request to a
//     centralized provider still gets a §8 signature the E2EE client can verify.
//   - centralized provider → routing proof carrying the upstream TLS fingerprint.
//   - decentralized in-network LLM → plaintext sha256(req):sha256(resp) binding.
//
// signData is the exact byte stream delivered to the client (after model rewrite
// / leak-field stripping), so the signature attests what the client can verify —
// callers resolve it (falling back to the raw upstream body when nothing was
// forwarded) before calling.
//
// This is deliberately split out of decodeAndProcess (billing) so the caller can
// cache the signature BEFORE the response body is flushed: by the time the client
// learns the chatID via ZG-Res-Key, GET /v1/proxy/signature/{chatID} already
// resolves (issue #619). The streaming path cannot sign until every frame has
// been emitted, so it calls this the moment the stream completes.
func (c *Ctrl) signChatResponse(ctx context.Context, reqBody, signData []byte, chatKey, e2eeSignedText, providerIdentity string) error {
	return c.signChatResponseHash(ctx, reqBody, sha256Hex(signData), chatKey, e2eeSignedText, providerIdentity)
}

// signChatResponseHash is signChatResponse for a caller that has only the hex
// sha256 of signData.
func (c *Ctrl) signChatResponseHash(ctx context.Context, reqBody []byte, respHash, chatKey, e2eeSignedText, providerIdentity string) error {
	e2eeActive := false
	var content *contentProof
	if ginCtx, ok := ctx.(*gin.Context); ok {
		if _, sealed := e2eeSealedRequest(ginCtx); sealed {
			e2eeActive = true
			content = e2eeContentProof(ginCtx)
		}
	}

	if e2eeActive {
		// An empty text means a degenerate sealed response with nothing to attest
		// (e.g. an empty stream) — skip caching rather than sign a zero binding.
		if e2eeSignedText == "" {
			c.logger.Warn("E2EE sealed request produced no signable content; skipping §8 signature")
			return nil
		}
		c.logger.Debug("E2EE sealed request, signing on-wire ciphertext (§8)")
		var contentText string
		if content != nil {
			if contentText = content.text; contentText == "" {
				c.logger.Warnf("E2EE response %s asked for a content signature but was not completed; signing its ciphertext only", chatKey)
			}
		}
		// A sealed request to a CENTRALIZED provider needs both proofs, not one:
		// §8 attests that this enclave produced the ciphertext the client
		// decrypted, and the routing proof attests which vendor the upstream hop
		// actually terminated TLS at. Neither implies the other, and the routing
		// proof is the primary trust artifact of a centralized route — before
		// this it was simply dropped on sealed traffic, because this branch
		// returns before the IsCentralized() one below ever runs.
		//
		// It binds the §8 ON-WIRE hashes, taken from e2eeSignedText — NOT
		// hashes of reqBody/signData. Those are plaintext on this path (both
		// handlers keep clientBody plaintext for billing while the sealed frames
		// go to the wire), and hashing them would publish plaintext digests on an
		// unauthenticated endpoint whose chatID the router holds. See
		// buildSealedRoutingProof.
		//
		// nil on failure, never fatal: §8 is the load-bearing signature here (the
		// E2EE client refuses the response without it), so it must not be lost
		// because the vendor evidence could not be assembled. Same posture the
		// unsealed centralized path takes a few lines down.
		// Deferred, not built here: signChatE2EE runs this only AFTER §8 is signed,
		// so the optional proof's signer call cannot delay — or, on a wedged
		// controller, time out ahead of — the mandatory one. See signChatE2EE.
		// The fingerprint is read now, while ctx is in hand, and closed over.
		var buildRouting func() *RoutingProof
		if c.Service.IsCentralized() {
			fingerprint := c.upstreamCertFingerprintFromCtx(ctx)
			buildRouting = func() *RoutingProof {
				routing, err := c.buildSealedRoutingProof(e2eeSignedText, fingerprint, providerIdentity)
				if err != nil {
					// Throttled: this fires at full request rate on a misconfigured
					// deployment, which is the log-volume failure mode logProofSkip and
					// the skip counter exist to replace. The detail is the CAUSE, not the
					// shape ("sealed" is already in the message): logProofSkip memoizes on
					// reason|detail, so a constant detail would let whichever cause fires
					// first suppress the others for the whole window — and they have
					// completely different fixes. Same use of the argument as proxy.go's
					// absent/malformed and no_sidecar_report/no_sidecar_host.
					c.logProofSkip(monitor.RoutingProofSkipSignError,
						sealedProofSkipCause(e2eeSignedText, fingerprint),
						"sealed response carries no routing proof: %v", err)
					return nil
				}
				return routing
			}
		}
		return c.signChatE2EE(e2eeSignedText, contentText, chatKey, buildRouting)
	}

	if c.Service.IsCentralized() {
		// Centralized provider: broker TEE signs a routing proof with the TLS cert
		// fingerprint captured on the upstream request (available before the flush).
		fingerprint := c.upstreamCertFingerprintFromCtx(ctx)
		c.logger.Debug("Centralized provider, signing routing proof")
		// Signing failure is non-fatal: without a cached signature the SDK gets a
		// 404 on /v1/proxy/signature/{chatID}, which is more honest than a
		// TEE-signed proof that lacks TLS evidence — don't block the response on it.
		if err := c.signCentralizedRoutingProofHash(reqBody, respHash, chatKey, fingerprint, providerIdentity); err != nil {
			c.logger.Errorf("routing proof not created: %v", err)
		}
		return nil
	}

	if !c.Service.TargetSeparated {
		c.logger.Debug("LLM server in the same network, signing chat response")
		return c.signChatWithHash(reqBody, respHash, chatKey)
	}

	return nil
}

// upstreamCertFingerprintFromCtx reads the upstream TLS certificate fingerprint
// captured on the provider request (proxy.go, before the flush).
//
// Extracted because signChatResponse now needs the same answer on two branches —
// the sealed one and the unsealed centralized one — and a routing proof is only
// as good as its evidence: two copies of this read is how one of them ends up
// consulting a different source and signing a proof over an empty fingerprint.
// Callers get "" when there is none; buildCentralizedRoutingProof refuses to
// sign on that, so the absence fails closed rather than producing a proof with
// no TLS evidence in it.
// Both misses log through logProofSkip rather than the logger directly: they are
// per-request conditions on a misconfigured deployment, and unthrottled logging
// on exactly this condition is what logProofSkip and the skip counter were added
// to replace. No counter tick here — upstreamCertFingerprint already counted the
// lost evidence at capture time with the precise reason, and counting again would
// double-count one lost proof.
func (c *Ctrl) upstreamCertFingerprintFromCtx(ctx context.Context) string {
	ginCtx, ok := ctx.(*gin.Context)
	if !ok {
		c.logProofSkip(monitor.RoutingProofSkipNoTLS, "no-gin-context",
			"context is not *gin.Context, cannot retrieve upstream cert fingerprint")
		return ""
	}
	fingerprint := ginCtx.GetString(CtxKeyUpstreamCertFingerprint)
	if fingerprint == "" {
		c.logProofSkip(monitor.RoutingProofSkipNoTLS, "absent",
			"upstream cert fingerprint not found in context")
	}
	return fingerprint
}

func (c *Ctrl) processSingleResponse(ctx context.Context, decodedBody []byte, outputPrice string, output *string, requestHash string, usage **Usage, isWhitelisted bool) error {
	line := bytes.TrimPrefix(decodedBody, []byte("data: "))
	var chunk CompletionChunk
	if err := json.Unmarshal(line, &chunk); err != nil {
		return errors.Wrap(err, "Error unmarshaling JSON")
	}

	for _, choice := range chunk.Choices {
		*output += choice.Message.Content
	}

	// Skip billing for whitelisted users, but still record token metrics
	if isWhitelisted {
		if chunk.Usage != nil {
			*usage = chunk.Usage
			metricModel := c.metricModel(ctx)
			metricUpstream := c.metricUpstream(ctx)
			c.metrics.RecordTokens("chatbot", metricModel, metricUpstream, int64(chunk.Usage.PromptTokens), int64(chunk.Usage.CompletionTokens))
			c.metrics.RecordWhitelistTokens("chatbot", metricModel, metricUpstream, int64(chunk.Usage.PromptTokens), int64(chunk.Usage.CompletionTokens))
			c.metrics.RecordTPSFromContext(ctx, "chatbot", metricModel, metricUpstream, int64(chunk.Usage.CompletionTokens))
		}
		return nil
	}

	// For non-stream responses, usage info is in the same response
	if chunk.Usage != nil {
		*usage = chunk.Usage
		// Get billing prices (model-specific for multi-model, on-chain for single-model)
		prices, err := c.GetBillingPrices(ctx)
		if err != nil {
			return errors.Wrap(err, "get billing prices for single response billing")
		}
		return c.updateAccountWithUsage(ctx, chunk.Usage, prices.OutputPrice, requestHash, prices.InputPrice, prices.Tiers, prices.CacheTokenBilling, prices.ModalityPricing)
	}

	return c.updateAccountWithOutput(ctx, *output, outputPrice, requestHash)
}

func (c *Ctrl) processLine(line []byte) (string, error) {
	line = bytes.TrimPrefix(line, []byte("data: "))
	var chunk CompletionChunk
	if err := json.Unmarshal(line, &chunk); err != nil {
		return "", errors.Wrap(err, "Error unmarshaling JSON")
	}

	var outputChunk string
	for _, choice := range chunk.Choices {
		outputChunk += choice.Delta.Content
	}
	return outputChunk, nil
}

func (c *Ctrl) finalizeResponse(ctx context.Context, output string, outputPrice string, requestHash string) error {
	return c.updateAccountWithOutput(ctx, output, outputPrice, requestHash)
}

// extractUsageFromLine extracts usage information from a stream response line
func (c *Ctrl) extractUsageFromLine(line []byte) *Usage {
	line = bytes.TrimPrefix(line, []byte("data: "))
	var chunk CompletionChunk
	if err := json.Unmarshal(line, &chunk); err != nil {
		return nil
	}
	// Guard against empty usage objects (e.g. "usage":{}) from upstream
	// chunks like attestation data. An empty usage unmarshals to a non-nil
	// pointer with all zero fields, which would overwrite a previously
	// captured valid usage and cause settlement to skip the request.
	if chunk.Usage != nil && chunk.Usage.PromptTokens == 0 && chunk.Usage.CompletionTokens == 0 && chunk.Usage.TotalTokens == 0 {
		return nil
	}
	return chunk.Usage
}

// finalizeResponseWithUsage updates the account with accurate token counts from LLM
func (c *Ctrl) finalizeResponseWithUsage(ctx context.Context, usage *Usage, outputPrice string, requestHash string, inputPrice string, tiers []config.PricingTier, cacheBilling config.CacheTokenBillingConfig, modality modalprice.Pricing) error {
	return c.updateAccountWithUsage(ctx, usage, outputPrice, requestHash, inputPrice, tiers, cacheBilling, modality)
}

// matchedTier returns the pricing tier selected for the given prompt token count.
// Tiers are matched in order; the first tier whose MaxInputTokens >= promptTokens (or MaxInputTokens == 0
// for unbounded) is selected. If promptTokens exceeds all bounded tiers, the last tier is used as a
// fallback (e.g., if the final tier has MaxInputTokens == 0, it always matches as the catch-all).
// This function should only be called when len(tiers) > 0. It is the single tier matcher: both the
// billing apply path and matchedTierRateClass go through it so the billed tier and its rate_class
// label can never drift.
func matchedTier(tiers []config.PricingTier, promptTokens int) config.PricingTier {
	for _, tier := range tiers {
		if tier.MaxInputTokens == 0 || promptTokens <= tier.MaxInputTokens {
			return tier
		}
	}
	// Fallback: promptTokens exceeds all bounded tiers, use the last tier
	return tiers[len(tiers)-1]
}

// applyTierMultiplier returns price*num/den as a decimal string, computed in
// integer big.Int (multiply-then-divide) to avoid precision loss, matching
// addTierFee's cache-write fraction math. A 1x fraction (num == den) returns the
// price unchanged. den is guaranteed >= 1 by PricingTier.Effective*Multiplier.
func applyTierMultiplier(price string, num, den int64) (string, error) {
	if num == den {
		return price, nil
	}
	base, ok := new(big.Int).SetString(price, 10)
	if !ok {
		return "", fmt.Errorf("tiered pricing: failed to parse price %q as big.Int", price)
	}
	base.Mul(base, big.NewInt(num))
	base.Div(base, big.NewInt(den))
	return base.String(), nil
}

// effectiveTiers applies the tier fallback used everywhere tiers are consumed: a model's own
// tiers win; when it has none, the service-level tieredPricing applies if enabled.
func (c *Ctrl) effectiveTiers(tiers []config.PricingTier) []config.PricingTier {
	if len(tiers) == 0 && c.tieredPricing.Enabled {
		return c.tieredPricing.Tiers
	}
	return tiers
}

// matchedTierRateClass returns the reconciliation rate_class label for the tier that
// matchedTier selects for promptTokens — the mutually-exclusive input-length
// price class the request billed at ("tier:<=32000", or "tier:unbounded" for the catch-all).
// It goes through the same matchedTier matcher as billing so the reconciliation label can
// never drift from the tier actually billed. Returns "" when there are no tiers (untiered
// model → no price class), which leaves the request's rate_class empty. See
// docs/design/provider-reconciliation.md.
func matchedTierRateClass(tiers []config.PricingTier, promptTokens int) string {
	if len(tiers) == 0 {
		return ""
	}
	return tierLabel(matchedTier(tiers, promptTokens))
}

// tierLabel renders a single tier's rate_class label from its input-token bound.
func tierLabel(tier config.PricingTier) string {
	if tier.MaxInputTokens == 0 {
		return "tier:unbounded"
	}
	return fmt.Sprintf("tier:<=%d", tier.MaxInputTokens)
}

// inputFeeBreakdown is the result of splitting a request's prompt tokens into
// billing buckets. Total is the summed input fee (in the on-chain unit); the
// token counts are for logging/metrics.
type inputFeeBreakdown struct {
	Total         *big.Int
	CachedTokens  int // cache-read tokens billed at the discount
	WriteTokens   int // default-tier (5-minute) cache-write tokens billed at the premium
	Write1hTokens int // 1-hour-tier cache-write tokens billed at the 1-hour premium
	FullTokens    int // remaining tokens billed at full input price
}

// addTierFee returns base + inputPrice*tokens*num/den. It is the shared per-tier
// multiply-then-divide used for both the default and 1-hour cache-write premiums,
// keeping all fraction arithmetic in integer big.Int to avoid precision loss.
//
// Callers must only invoke it with den > 0 (guaranteed by the writeDen/write1hDen
// carve-out gates in computeInputFee). The explicit guard keeps a future caller
// that forgets that precondition from hitting a big.Int divide-by-zero panic on
// the settlement path — it returns an error instead.
func addTierFee(base *big.Int, inputPrice string, tokens int, num, den int64) (*big.Int, error) {
	if den <= 0 {
		return nil, fmt.Errorf("addTierFee: non-positive denominator %d (write-multiplier gate bypassed)", den)
	}
	full, err := util.Multiply(inputPrice, int64(tokens))
	if err != nil {
		return nil, err
	}
	fee := new(big.Int).Mul(full, big.NewInt(num))
	fee.Div(fee, big.NewInt(den))
	return util.Add(base, fee)
}

// computeInputFee calculates the total input-token fee, splitting PromptTokens
// into disjoint buckets when cacheTokenBilling is enabled:
//
//   - cache-read tokens      → inputPrice / Divisor                       (discount)
//   - default cache-write    → inputPrice * WriteNum / WriteDen           (premium)
//   - 1-hour cache-write     → inputPrice * Write1hNum / Write1hDen       (premium)
//   - everything else        → inputPrice                                 (full price)
//
// The 1-hour tier falls back to the default write multiplier when it is not
// separately configured. Read and write counts are treated as subsets of
// PromptTokens and clamped so the full-price remainder is never negative (read is
// clamped first, then the two write tiers to what's left). A write bucket is only
// carved out when an effective multiplier applies to it; otherwise those tokens
// bill at full price, preserving the prior behavior. When caching is disabled or
// no cache tokens are reported, every prompt token bills at full price. All
// arithmetic is integer big.Int (fractions are applied as multiply-then-divide to
// avoid precision loss).
func computeInputFee(inputPrice string, usage *Usage, cacheBilling config.CacheTokenBillingConfig) (inputFeeBreakdown, error) {
	// Resolve the effective write multiplier for each tier. The 1-hour tier falls
	// back to the default tier's fraction (and, if that too is unset, to 1x / full
	// price by leaving the denominator 0). A 0 denominator means "no premium — do
	// not carve these tokens out of the full-price bucket".
	writeNum, writeDen := int64(0), int64(0)
	if cacheBilling.WriteMultiplierEnabled() {
		writeNum, writeDen = cacheBilling.WriteMultiplierNumerator, cacheBilling.WriteMultiplierDenominator
	}
	write1hNum, write1hDen := writeNum, writeDen
	if cacheBilling.Write1hMultiplierEnabled() {
		write1hNum, write1hDen = cacheBilling.Write1hMultiplierNumerator, cacheBilling.Write1hMultiplierDenominator
	}

	cachedTokens := 0
	writeTokens := 0
	write1hTokens := 0
	if cacheBilling.Enabled {
		if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0 {
			cachedTokens = usage.PromptTokensDetails.CachedTokens
			if cachedTokens > usage.PromptTokens {
				cachedTokens = usage.PromptTokens
			}
		}
		remaining := usage.PromptTokens - cachedTokens
		if writeDen > 0 && usage.EffectiveCacheWriteTokens() > 0 {
			writeTokens = usage.EffectiveCacheWriteTokens()
			if writeTokens > remaining {
				writeTokens = remaining
			}
			remaining -= writeTokens
		}
		if write1hDen > 0 && usage.CacheWrite1hTokens > 0 {
			write1hTokens = usage.CacheWrite1hTokens
			if write1hTokens > remaining {
				write1hTokens = remaining
			}
		}
	}

	// Fast path: nothing to discount or surcharge — bill every token at full price.
	if cachedTokens == 0 && writeTokens == 0 && write1hTokens == 0 {
		fee, err := util.Multiply(inputPrice, int64(usage.PromptTokens))
		if err != nil {
			return inputFeeBreakdown{}, errors.Wrap(err, "Error calculating input fee from actual tokens")
		}
		return inputFeeBreakdown{Total: fee, FullTokens: usage.PromptTokens}, nil
	}

	fullTokens := usage.PromptTokens - cachedTokens - writeTokens - write1hTokens
	inputFee, err := util.Multiply(inputPrice, int64(fullTokens))
	if err != nil {
		return inputFeeBreakdown{}, errors.Wrap(err, "Error calculating full-price input fee")
	}

	if cachedTokens > 0 {
		// cachedFee = inputPrice * cachedTokens / Divisor
		cachedFullFee, err := util.Multiply(inputPrice, int64(cachedTokens))
		if err != nil {
			return inputFeeBreakdown{}, errors.Wrap(err, "Error calculating cached input fee")
		}
		cachedFee := new(big.Int).Div(cachedFullFee, big.NewInt(cacheBilling.Divisor))
		inputFee, err = util.Add(inputFee, cachedFee)
		if err != nil {
			return inputFeeBreakdown{}, errors.Wrap(err, "Error adding cached input fee")
		}
	}

	if writeTokens > 0 {
		inputFee, err = addTierFee(inputFee, inputPrice, writeTokens, writeNum, writeDen)
		if err != nil {
			return inputFeeBreakdown{}, errors.Wrap(err, "Error adding cache-write input fee")
		}
	}

	if write1hTokens > 0 {
		inputFee, err = addTierFee(inputFee, inputPrice, write1hTokens, write1hNum, write1hDen)
		if err != nil {
			return inputFeeBreakdown{}, errors.Wrap(err, "Error adding 1-hour cache-write input fee")
		}
	}

	return inputFeeBreakdown{Total: inputFee, CachedTokens: cachedTokens, WriteTokens: writeTokens, Write1hTokens: write1hTokens, FullTokens: fullTokens}, nil
}

// updateAccountWithUsage updates the request with accurate token counts from the LLM response.
// tiers is the model-specific tier table (from per-model pricing); when empty the
// service-level tieredPricing applies if enabled.
func (c *Ctrl) updateAccountWithUsage(ctx context.Context, usage *Usage, outputPrice string, requestHash string, inputPrice string, tiers []config.PricingTier, cacheBilling config.CacheTokenBillingConfig, modality modalprice.Pricing) error {
	// Resolve the effective tier set: model-specific tiers win; otherwise fall
	// back to the service-level tieredPricing when enabled.
	tiers = c.effectiveTiers(tiers)
	// Apply tiered pricing: adjust base prices by tier multiplier before any fee calculation.
	// This ensures cache token billing and all other modifiers use the correct tiered price.
	if len(tiers) > 0 {
		tier := matchedTier(tiers, usage.PromptTokens)
		inNum, inDen := tier.EffectiveInputMultiplier()
		outNum, outDen := tier.EffectiveOutputMultiplier()
		var err error
		if inputPrice, err = applyTierMultiplier(inputPrice, inNum, inDen); err != nil {
			return err
		}
		if outputPrice, err = applyTierMultiplier(outputPrice, outNum, outDen); err != nil {
			return err
		}
		if inNum != inDen || outNum != outDen {
			c.logger.Infof("Tiered pricing: prompt_tokens=%d, inputMultiplier=%d/%d, outputMultiplier=%d/%d, effectiveInputPrice=%s, effectiveOutputPrice=%s",
				usage.PromptTokens, inNum, inDen, outNum, outDen, inputPrice, outputPrice)
		}
	}

	// Per-modality pricing (never combined with tiers or a cache discount —
	// config validation refuses that) scales the two per-token prices for
	// this usage's modality split.
	var err error
	if !modality.Empty() {
		if inputPrice, outputPrice, err = modalityPrices(modality, usage, inputPrice, outputPrice); err != nil {
			return err
		}
		c.logger.Infof("Modality pricing: prompt_tokens=%d, completion_tokens=%d, effectiveInputPrice=%s, effectiveOutputPrice=%s",
			usage.PromptTokens, usage.CompletionTokens, inputPrice, outputPrice)
	}

	// Calculate actual fees based on LLM-provided token counts. When
	// cacheTokenBilling is enabled, cache-read tokens are discounted and
	// cache-write tokens may carry a premium; everything else bills at full price.
	fee, err := computeInputFee(inputPrice, usage, cacheBilling)
	if err != nil {
		return err
	}
	inputFee := fee.Total
	if fee.CachedTokens > 0 || fee.WriteTokens > 0 || fee.Write1hTokens > 0 {
		c.logger.Infof("Cache token billing: prompt_tokens=%d, cache_read=%d, cache_write=%d, cache_write_1h=%d, full=%d, divisor=%d, writeMultiplier=%d/%d, write1hMultiplier=%d/%d, inputFee=%s",
			usage.PromptTokens, fee.CachedTokens, fee.WriteTokens, fee.Write1hTokens, fee.FullTokens,
			cacheBilling.Divisor, cacheBilling.WriteMultiplierNumerator, cacheBilling.WriteMultiplierDenominator,
			cacheBilling.Write1hMultiplierNumerator, cacheBilling.Write1hMultiplierDenominator, inputFee.String())
	}

	outputFee, err := util.Multiply(outputPrice, int64(usage.CompletionTokens))
	if err != nil {
		return errors.Wrap(err, "Error calculating output fee from actual tokens")
	}

	totalFee, err := util.Add(inputFee, outputFee)
	if err != nil {
		return errors.Wrap(err, "Error calculating total fee")
	}

	// Reconciliation sub-categories: record the reported cache read/write token counts
	// regardless of whether cache billing discounts them, so reconciliation can align
	// token definitions and the cost dimension against vendor statements. Cache-write is
	// the sum of both TTL tiers (5-minute + 1-hour); see EffectiveCacheWriteTokens.
	reportedCached := 0
	if usage.PromptTokensDetails != nil {
		reportedCached = usage.PromptTokensDetails.CachedTokens
		if reportedCached > usage.PromptTokens {
			reportedCached = usage.PromptTokens
		}
	}
	reportedCacheWrite := usage.EffectiveCacheWriteTokens() + usage.CacheWrite1hTokens

	// Reconciliation cost dimension: stamp the applied input-length tier as rate_class so a
	// cost reconciliation can group usage the way a tiered vendor statement does. Derived from
	// the same tier match billing used above, so the label can never drift from the billed
	// tier; "" for an untiered model.
	rateClass := matchedTierRateClass(tiers, usage.PromptTokens)

	// Update the request with accurate token counts and fees
	if err := c.db.UpdateRequestWithAccurateTokens(requestHash, inputFee.String(), outputFee.String(), totalFee.String(),
		int64(usage.PromptTokens), int64(usage.CompletionTokens),
		constant.BillingUnitTokens, int64(reportedCached), int64(reportedCacheWrite), rateClass); err != nil {
		return errors.Wrap(err, "Error updating request with accurate tokens")
	}

	// Record token metrics
	metricModel := c.metricModel(ctx)
	metricUpstream := c.metricUpstream(ctx)
	c.metrics.RecordTokens("chatbot", metricModel, metricUpstream, int64(usage.PromptTokens), int64(usage.CompletionTokens))
	c.metrics.RecordTPSFromContext(ctx, "chatbot", metricModel, metricUpstream, int64(usage.CompletionTokens))

	// Update TPM limiter with actual token consumption
	if ginCtx, ok := ctx.(*gin.Context); ok {
		totalTokens := usage.PromptTokens + usage.CompletionTokens
		userAddr, _ := ginCtx.Get("userAddress")
		userStr, userOk := userAddr.(string)

		if tpmLimiter, exists := ginCtx.Get("tpmLimiter"); exists && userOk {
			if limiter, ok := tpmLimiter.(*middleware.PerUserTPMLimiter); ok {
				limiter.ConsumeTokens(userStr, totalTokens)
			}
		}
	}

	return nil
}

// updateAccountWithOutput is the FALLBACK method when LLM doesn't provide usage information
// It estimates tokens by counting space-separated words (inaccurate but better than nothing)
// This should only be used when the LLM response doesn't include usage data
func (c *Ctrl) updateAccountWithOutput(ctx context.Context, output string, outputPrice string, requestHash string) error {
	// WARNING: This is a rough estimation based on word count, not actual tokens
	outputCount := int64(len(strings.Fields(output)))
	lastResponseFee, err := util.Multiply(outputPrice, outputCount)
	if err != nil {
		return errors.Wrap(err, "Error calculating last response fee")
	}

	request, err := c.db.GetRequest(requestHash)
	if err != nil {
		return errors.Wrap(err, "Error fetching request")
	}

	fee, err := util.Add(lastResponseFee, request.InputFee)
	if err != nil {
		return err
	}

	// Update the request's output fee, total fee, and output count
	// No longer update unsettled fee in user table to avoid concurrency issues
	if err := c.db.UpdateRequestFeesAndCount(requestHash, lastResponseFee.String(), fee.String(), outputCount); err != nil {
		return errors.Wrap(err, "Error updating request fees and count")
	}

	// Record token metrics (estimated output tokens only, no input token data in fallback path)
	metricModel := c.metricModel(ctx)
	metricUpstream := c.metricUpstream(ctx)
	c.metrics.RecordTokens("chatbot", metricModel, metricUpstream, 0, outputCount)
	c.metrics.RecordTPSFromContext(ctx, "chatbot", metricModel, metricUpstream, outputCount)

	// Update TPM limiter with estimated token consumption (fallback path)
	if ginCtx, ok := ctx.(*gin.Context); ok {
		userAddr, _ := ginCtx.Get("userAddress")
		userStr, userOk := userAddr.(string)
		if tpmLimiter, exists := ginCtx.Get("tpmLimiter"); exists && userOk {
			if limiter, ok := tpmLimiter.(*middleware.PerUserTPMLimiter); ok {
				estimatedTotal := int(outputCount + request.InputCount)
				limiter.ConsumeTokens(userStr, estimatedTotal)
			}
		}
	}

	return nil
}

func isStreamDone(line []byte) bool {
	return bytes.Equal(line, []byte("data: [DONE]"))
}

func isLineEmpty(line []byte) bool {
	return bytes.Equal(line, []byte(""))
}

// isSSEComment reports whether the line is an SSE comment / keepalive line.
// Per the SSE spec (https://html.spec.whatwg.org/multipage/server-sent-events.html#parsing-an-event-stream),
// lines beginning with ":" are comments and must be ignored. Some upstreams
// (e.g. OpenRouter) emit ": OPENROUTER PROCESSING" while waiting for the
// underlying provider to produce the first token.
func isSSEComment(line []byte) bool {
	return bytes.HasPrefix(line, []byte(":"))
}

func isStream(body []byte) (bool, error) {
	var bodyMap map[string]interface{}

	err := json.Unmarshal(body, &bodyMap)
	if err != nil {
		return false, errors.Wrap(err, "failed to parse JSON body")
	}

	if stream, ok := bodyMap["stream"]; ok {
		if streamBool, ok := stream.(bool); ok && streamBool {
			return true, nil
		}
	}

	return false, nil
}

func initializeReader(rawReader io.Reader, encodingType string) io.Reader {
	switch encodingType {
	case "br":
		return brotli.NewReader(rawReader)
	case "gzip":
		gzReader, err := gzip.NewReader(rawReader)
		if err != nil {
			return rawReader // 回退到未压缩的内容处理
		}
		return gzReader
	case "deflate":
		return flate.NewReader(rawReader)
	default:
		return rawReader
	}
}

// detectResponseFormat determines the format of the response
func detectResponseFormat(data []byte) ResponseFormat {
	// Try to parse as JSON first
	var temp map[string]json.RawMessage // not interface{}: that fails on a number out of range
	if err := json.Unmarshal(data, &temp); err != nil {
		return FormatOpenAI // default to OpenAI for non-JSON (stream)
	}

	// Check for LiteLLM specific fields
	if _, hasType := temp["type"]; hasType {
		if _, hasContent := temp["content"]; hasContent {
			// LiteLLM format has both "type" and "content" fields
			return FormatLiteLLM
		}
	}

	// Check for OpenAI specific fields
	if _, hasChoices := temp["choices"]; hasChoices {
		return FormatOpenAI
	}

	return FormatOpenAI // default to OpenAI
}

// detectStreamFormat detects stream format from first line
func detectStreamFormat(line []byte) ResponseFormat {
	// LiteLLM uses SSE format with "event:" prefix
	if bytes.HasPrefix(line, []byte("event:")) {
		return FormatLiteLLM
	}
	// OpenAI uses "data:" prefix
	if bytes.HasPrefix(line, []byte("data:")) {
		return FormatOpenAI
	}
	return FormatOpenAI // default
}

// isClientDisconnectError checks if the error is caused by client disconnection
func (c *Ctrl) isClientDisconnectError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := err.Error()
	// Common client disconnection error patterns
	return strings.Contains(errMsg, "broken pipe") ||
		strings.Contains(errMsg, "connection reset by peer") ||
		strings.Contains(errMsg, "client disconnected") ||
		strings.Contains(errMsg, "http: request body too large")
}

// finalizeChatStream performs end-of-stream billing for a chatbot streaming
// response (OpenAI [DONE] or LiteLLM message_stop). It bills on the parsed
// usage when present, else on the accumulated raw output; whitelisted traffic
// records token metrics only. A failed billing write is logged at ERROR with
// the request hash (the client already received the full stream) and
// propagated, never swallowed.
//
// Shared by processOpenAIStream / processLiteLLMStream AND their
// missing-terminal-marker fallbacks, so a truncated stream (no [DONE] / no
// message_stop) is still billed rather than served free.
func (c *Ctrl) finalizeChatStream(ctx context.Context, output string, usage *Usage, outputPrice, requestHash string, isWhitelisted bool) error {
	// Skip billing for whitelisted users, but still record token metrics.
	if isWhitelisted {
		if usage != nil {
			metricModel := c.metricModel(ctx)
			metricUpstream := c.metricUpstream(ctx)
			c.metrics.RecordTokens("chatbot", metricModel, metricUpstream, int64(usage.PromptTokens), int64(usage.CompletionTokens))
			c.metrics.RecordWhitelistTokens("chatbot", metricModel, metricUpstream, int64(usage.PromptTokens), int64(usage.CompletionTokens))
			c.metrics.RecordTPSFromContext(ctx, "chatbot", metricModel, metricUpstream, int64(usage.CompletionTokens))
		}
		return nil
	}
	if usage != nil {
		// Get billing prices (model-specific for multi-model, on-chain for single-model).
		prices, err := c.GetBillingPrices(ctx)
		if err != nil {
			return errors.Wrap(err, "get billing prices for stream response billing")
		}
		if err := c.finalizeResponseWithUsage(ctx, usage, prices.OutputPrice, requestHash, prices.InputPrice, prices.Tiers, prices.CacheTokenBilling, prices.ModalityPricing); err != nil {
			c.logger.Errorf("stream billing failed for request %s: %v", requestHash, err)
			return err
		}
		return nil
	}
	if err := c.finalizeResponse(ctx, output, outputPrice, requestHash); err != nil {
		c.logger.Errorf("stream finalize failed for request %s: %v", requestHash, err)
		return err
	}
	return nil
}

// processOpenAIStream processes OpenAI-format streaming responses
func (c *Ctrl) processOpenAIStream(ctx context.Context, lines [][]byte, outputPrice string, output *string, usage **Usage, requestHash string, isWhitelisted bool) error {
	for i, line := range lines {
		if isStreamDone(line) {
			// For stream responses, usage info comes before [DONE].
			return c.finalizeChatStream(ctx, *output, *usage, outputPrice, requestHash, isWhitelisted)
		}

		// Skip empty lines
		if isLineEmpty(line) {
			continue
		}

		// Skip SSE comment / keepalive lines (e.g. OpenRouter's
		// ": OPENROUTER PROCESSING" while it waits for the underlying
		// provider). They are not "data:" payloads and would fail JSON parsing.
		if isSSEComment(line) {
			continue
		}

		// Check if this line contains usage information
		if extractedUsage := c.extractUsageFromLine(line); extractedUsage != nil {
			*usage = extractedUsage
			continue
		}

		chunkOutput, err := c.processLine(line)
		if err != nil {
			if i == len(lines)-1 && *usage != nil && !isWhitelisted {
				break // cut off inside its last line; the usage before it stands
			}
			return err
		}
		*output += chunkOutput
	}

	// No [DONE] marker — the stream was truncated/dropped or the upstream omitted
	// it. The client already received the accumulated output, so bill it rather
	// than serving free, logging loudly so the missing terminator is diagnosable.
	c.logger.Errorf("OpenAI stream ended without a [DONE] marker for request %s; finalizing on accumulated usage/output", requestHash)
	return c.finalizeChatStream(ctx, *output, *usage, outputPrice, requestHash, isWhitelisted)
}
