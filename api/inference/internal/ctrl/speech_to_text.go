package ctrl

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/common/util"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// ErrTokenBilledSpeechToTextGated is returned by billSpeechToTextByTokens when
// cfg.AllowTokenBilledSpeechToText is false. Callers detect it with errors.Is
// and degrade to billGatedTokenSTT, which bills against the real upstream
// usage (not an estimate) so the operator doesn't ship free GPU. Tied to
// issue #530 — when the schema discriminator lands, the gate (and this
// sentinel) get removed.
var ErrTokenBilledSpeechToTextGated = stderrors.New("token-billed speech-to-text disabled pending #530")

// speechToTextMetricLabel is the Prometheus service_type label value for the
// speech-to-text family. Note: different from constant.ServiceTypeSpeechToText
// ("speech-to-text" with a hyphen) — Prometheus label values use underscores
// by convention across the broker, while broker-internal service-type strings
// use hyphens.
const speechToTextMetricLabel = "speech_to_text"

// SpeechToTextUsage represents the usage information from speech-to-text API.
//
// Two shapes exist in the wild:
//   - Whisper family (whisper-1, whisper-large-v3): {"type":"duration","seconds":N}
//   - gpt-4o-transcribe family: {"type":"tokens","input_tokens":N,
//     "input_token_details":{...},"output_tokens":0,"total_tokens":N}
//
// For the token shape, output_tokens is always 0 upstream — transcription is
// treated as input-side processing, not generation.
//
// Seconds is flexFloat64 rather than int because Go's encoding/json refuses
// to decode JSON numbers with a decimal point into integer fields — even
// "207.0". A non-conforming provider (or a JSON encoder that always emits
// floats, e.g. Python's json.dumps on a float) would otherwise fail the
// whole struct unmarshal, fall through to the word-count estimator, and
// silently bill 0 for whisper services where OutputPrice is 0. Use
// billableSeconds() to get the rounded integer used for fee math /
// persistence / metrics.
type SpeechToTextUsage struct {
	Type              string                   `json:"type"`
	TotalTokens       int                      `json:"total_tokens"`
	InputTokens       int                      `json:"input_tokens"`
	InputTokenDetails SpeechToTextTokenDetails `json:"input_token_details"`
	OutputTokens      int                      `json:"output_tokens"`
	Seconds           flexFloat64              `json:"seconds"`
}

// flexFloat64 is a float64 that decodes from either a JSON number or a JSON
// string holding a number ("206.34125" as well as 206.34125). Observed in
// the wild: a whisper backend emitting verbose_json's top-level duration as
// a quoted string — with a plain float64 field that single value fails the
// whole struct unmarshal and the request falls through to the word-count
// fallback, billing 0 for whisper services (the per-second price lives in
// InputPrice). Same zero-billing bug class as the fractional-seconds issue
// documented on SpeechToTextUsage.Seconds.
//
// JSON null and the empty string decode to 0 (un-billable, same as the field
// being absent). A non-numeric or non-finite string ("abc", "Inf", "NaN")
// returns an error so the response routes through the existing parse-failure
// recovery (subtitle timeline, then the estimator fallback) — accepting
// "+Inf" would instead clamp to maxBillableSeconds and bill 99 hours from a
// garbage value.
type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return errors.Wrap(err, "decode string-encoded float")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return errors.Wrapf(err, "parse %q as float", s)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("non-finite float value %q", s)
		}
		*f = flexFloat64(v)
		return nil
	}
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return errors.Wrap(err, "decode float")
	}
	*f = flexFloat64(v)
	return nil
}

// maxBillableSeconds caps a single transcription's billable duration at the
// same 99 hours the subtitle-recovery lane enforces via its two-digit hours
// cap (parseSubtitleTimestamp). No real transcription approaches 100 hours;
// without a cap, one anomalous duration value — a provider-reported
// usage.seconds, a verbose_json top-level duration, either malicious or
// corrupted — could bill a fee large enough to drain the user's whole
// locked balance. Centralized here so every duration source is covered.
const maxBillableSeconds = 99 * 3600

// billableSeconds returns the integer second count used for billing, metrics,
// and rate limiting. Clamps to maxBillableSeconds, rounds to the nearest
// whole second, then applies a 1-second floor for any positive input so a
// sub-half-second clip (e.g. 0.4s) cannot pass hasBillableUsage and then
// collapse to a 0-fee row — that would be the same zero-billing class of bug
// this PR exists to fix. Non-positive inputs (zero or negative) return 0 so
// the caller can decline to bill at all.
//
// The clamp also removes a float→int edge: converting a float64 beyond the
// int64 range (e.g. Seconds=1e308) is platform-dependent in Go — on amd64
// it produces a negative value, which the 1-second floor would then turn
// into a near-free request.
func billableSeconds(u *SpeechToTextUsage) int {
	if u == nil || u.Seconds <= 0 {
		return 0
	}
	rounded := int(math.Round(math.Min(float64(u.Seconds), maxBillableSeconds)))
	if rounded < 1 {
		return 1
	}
	return rounded
}

// isDurationUsage classifies a usage object as duration-billed (whisper-style)
// vs token-billed (gpt-4o-transcribe-style). This is the single source of
// truth — billing dispatch, whitelist metrics, and any future consumer must
// route through this so the same input never lands in two different lanes.
//
// Rules: trust an explicit type discriminator when present; otherwise infer
// from which counter the provider populated. A response that explicitly says
// type="tokens" stays on the tokens path even if it also carries Seconds.
func isDurationUsage(u *SpeechToTextUsage) bool {
	if u == nil {
		return false
	}
	return u.Type == "duration" || (u.Type != "tokens" && u.Seconds > 0)
}

// hasBillableUsage reports whether a parsed usage object carries data we can
// actually settle against. A non-nil Usage with all zero counters (e.g. a
// whisper response decoded into a token-only struct, or an empty {} block)
// would otherwise silently bill zero.
//
// Strict-by-type rationale: when "type" is explicitly "duration" or "tokens"
// we only honour the matching field. A mismatched response (e.g.
// {type:"duration", input_tokens:100, seconds:0}) is treated as un-billable
// and falls through to the word-count fallback. Routing it to the matching-
// type bill function instead would silently charge 0 (the populated field
// belongs to the other lane). Real OpenAI providers never emit mismatched
// shapes; a non-conforming provider that does is best caught by the
// fallback's estimator, which has a chance of producing a non-zero charge.
func hasBillableUsage(u *SpeechToTextUsage) bool {
	if u == nil {
		return false
	}
	switch u.Type {
	case "duration":
		return u.Seconds > 0
	case "tokens":
		return u.InputTokens > 0 || u.OutputTokens > 0
	default:
		return u.Seconds > 0 || u.InputTokens > 0 || u.OutputTokens > 0
	}
}

// SpeechToTextTokenDetails contains detailed token information
type SpeechToTextTokenDetails struct {
	TextTokens  int `json:"text_tokens"`
	AudioTokens int `json:"audio_tokens"`
}

// SpeechToTextResponse represents the transcription response.
//
// Duration is the top-level audio length in seconds that verbose_json
// responses (whisper family) carry alongside text/segments. Some providers
// emit verbose_json without a usage block at all, so Duration is the only
// billing signal in that shape — see effectiveUsage. flexFloat64 because
// some providers quote the value ("206.34125") — see flexFloat64.
type SpeechToTextResponse struct {
	Text     string             `json:"text"`
	Duration flexFloat64        `json:"duration"`
	Usage    *SpeechToTextUsage `json:"usage,omitempty"`
}

// effectiveUsage returns the usage block to bill against. When the response
// carries no billable usage but verbose_json's top-level duration field is
// populated, synthesizes a duration usage from it so the request doesn't
// fall through to the word-count fallback — which bills
// OutputPrice × estimate, i.e. 0 for whisper services where the per-second
// price lives in InputPrice.
func effectiveUsage(resp *SpeechToTextResponse) *SpeechToTextUsage {
	if hasBillableUsage(resp.Usage) {
		return resp.Usage
	}
	if resp.Duration > 0 {
		return &SpeechToTextUsage{Type: "duration", Seconds: resp.Duration}
	}
	return resp.Usage
}

// SpeechToTextStreamChunk represents a streaming transcription chunk
type SpeechToTextStreamChunk struct {
	Type  string             `json:"type"`
	Delta string             `json:"delta,omitempty"`
	Text  string             `json:"text,omitempty"`
	Usage *SpeechToTextUsage `json:"usage,omitempty"`
}

const routedTextTranscript = "routed.transcription.text"

// Keep the original multipart bytes for signing. Only the upstream copy
// requests a metered JSON response instead of unmetered plain text.
func (c *Ctrl) prepareMeteredTranscript(ctx *gin.Context, req *http.Request, body []byte, billedModel string) error {
	ct := req.Header.Get("Content-Type")
	if multipartFormField(body, ct, "response_format") != "text" || c.isSpeechToTextStream(ctx, body) {
		return nil
	}
	if _, sealed := e2eeSealedRequest(ctx); sealed {
		return errors.NewBadRequest("sealed transcription requires JSON")
	}
	format := "json"
	if strings.Contains(strings.ToLower(billedModel), "whisper") {
		format = "verbose_json"
	}
	_, out, err := setMultipartResponseFormat(body, ct, format)
	if err != nil {
		return errors.NewBadRequest("invalid transcription form")
	}
	req.Body = io.NopCloser(bytes.NewReader(out))
	req.ContentLength = int64(len(out))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(out)), nil }
	ctx.Set(routedTextTranscript, true)
	return nil
}

func transcriptUsage(body []byte) *SpeechToTextUsage {
	var transcript SpeechToTextResponse
	if json.Unmarshal(body, &transcript) == nil {
		return effectiveUsage(&transcript)
	}
	if seconds, ok := subtitleDurationSeconds(string(body)); ok {
		return &SpeechToTextUsage{Type: "duration", Seconds: flexFloat64(seconds)}
	}
	return nil
}

// handleSpeechToTextResponse handles speech-to-text transcription response
func (c *Ctrl) handleSpeechToTextResponse(ctx *gin.Context, resp *http.Response, _ model.User, _ string, reqBody []byte, reqModel model.Request) error {
	// A SEALED request is non-streaming by protocol — SPEC §5.3.3 defines no
	// streaming frames for this profile and the sealer refuses `stream` — so it
	// must take the sealing handler, decided from the protocol rather than from
	// the body.
	//
	// That distinction is the whole fix. handleStreamingSpeechToText is
	// E2EE-unaware and forwards the transcript line by line in the clear, and the
	// branch was chosen by a substring scan over the MATERIALIZED multipart: a
	// sealed `prompt` whose text merely contained `name="stream"` and a line
	// reading `true` flipped it, publishing the plaintext transcript. Measured,
	// on a payload a user could plausibly dictate. Routing sealed traffic here is
	// fail-closed rather than a guess: if the upstream really did stream, the
	// non-streaming handler cannot parse the body as a frame and
	// maybeSealNonStreamResponse fails the request instead of forwarding it.
	_, e2eeSealed := e2eeSealedRequest(ctx)
	isStream := !e2eeSealed && c.isSpeechToTextStream(ctx, reqBody)

	if err := c.checkRoutedStream(ctx, resp, reqModel, isStream); err != nil {
		return err
	}
	if !isStream {
		return c.handleNonStreamingSpeechToText(ctx, resp, reqBody, reqModel)
	} else {
		return c.handleStreamingSpeechToText(ctx, resp, reqBody, reqModel)
	}
}

// handleNonStreamingSpeechToText handles non-streaming speech-to-text response
func (c *Ctrl) handleNonStreamingSpeechToText(ctx *gin.Context, resp *http.Response, reqBody []byte, reqModel model.Request) error {
	defer resp.Body.Close()

	chatKey := responseKey(ctx)

	// ZG-Res-Key is emitted when the broker is the one that signs: in-network,
	// centralized, OR sealed. The sealed arm is not a special case — it is the
	// same rule chat and image already carry: on a sealed turn the broker's TEE
	// signs the §8 ciphertext binding, so the client needs the handle to that
	// signature even from a TargetSeparated provider.
	//
	// Emitting it is necessary but NOT today sufficient, and this comment used to
	// claim otherwise ("so the client must be able to fetch that signature"). On a
	// TargetSeparated NON-FORWARDER provider — the decentralized topology that
	// sentence was about — handleSignatureRoute declines to serve from the cache
	// and proxies GET /signature/{chatID} upstream, which has never heard of a
	// broker-minted chatKey. So the signature is signed and cached and the handle
	// is advertised, and the fetch still does not resolve. Shared identically with
	// chat and image, so this PR is the third caller of an inaccurate claim rather
	// than its cause; tracked as #735, whose fix (a cache probe before the
	// forward) changes chat and image too and belongs with them.
	_, e2eeSealed := e2eeSealedRequest(ctx)
	if !c.Service.TargetSeparated || c.Service.IsCentralized() || e2eeSealed {
		c.logger.Debug("Setting ZG-Res-Key header for broker-signed response")
		ctx.Writer.Header().Set("ZG-Res-Key", chatKey)
	}

	// Read response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.handleBrokerError(ctx, err, "read transcription response body")
		return err
	}

	// DECODE ONCE, HERE, ABOVE EVERYTHING THAT READS THE BODY. The sync path forces
	// `Accept-Encoding: identity` upstream, but an upstream that ignores it delivers
	// compressed bytes, and three separate readers below want plaintext: the #184
	// sanitizer, the §7.3 seal, and the billing parse. This used to be decoded for
	// forwarders only, in the block below, which broke the other two:
	//
	//   - the SEAL ran on gzip bytes on any non-forwarder upstream that compresses.
	//     Measured end to end: `seal response: body is not a JSON object` → a 400
	//     attributed `upstream`, AFTER the transcription was produced and paid for
	//     in GPU time, on a shape the billing path two screens down handles fine.
	//   - the BILLING parse re-decoded a body the forwarder branch had already
	//     decoded, because that branch cleared Content-Encoding on ctx.Writer but
	//     not on resp.Header. The mechanism is worse than a failed read:
	//     initializeSpeechReader calls gzip.NewReader, which CONSUMES the 10-byte
	//     header probe before returning an error, and then falls back to that same
	//     now-drained reader. Measured on a 91-byte JSON body: 81 bytes survive, the
	//     JSON parse fails on the truncation, and the request bills by WORD-COUNT
	//     ESTIMATE. Silent, and wrong in the provider's favour or the user's
	//     depending on the transcript.
	//
	// Both are one bug — the decode was in the wrong place — so this is one hoist
	// rather than two guards, and resp.Header is cleared alongside ctx.Writer so
	// the reader below is a no-op rather than a second decode attempt.
	//
	// WIRE-VISIBLE for non-E2EE traffic, deliberately: a compressed transcription
	// from a non-forwarder upstream now reaches the client decompressed, where
	// before it was relayed still compressed. The broker already did this for
	// forwarders, and it already asks for identity, so this narrows a divergence
	// rather than opening one — and it makes the §8 signature bind the bytes the
	// client actually receives, which it did not when the body was signed
	// compressed and no other path agreed on what "the body" was.
	if enc := resp.Header.Get("Content-Encoding"); isCompressedEncoding(enc) {
		if decoded, derr := decodeBody(body, enc); derr == nil {
			body = decoded
			ctx.Writer.Header().Del("Content-Encoding")
			resp.Header.Del("Content-Encoding")
		} else {
			// Fail-open for the unsealed path, as before: an undecodable body is
			// relayed and billed as best it can be. The sealed path cannot relay it
			// and fails closed below on its own terms.
			c.logger.Warnf("could not decode %s transcription; forwarding the upstream body as-is (leak sanitization skipped, billing may estimate): %v", enc, derr)
		}
	}

	// For forwarder providers, strip #184 upstream identity/cost leak fields from a
	// JSON transcription body before forwarding (and, for in-network signing,
	// before signing — sanitize-before-sign keeps the signature bound to what the
	// client receives). STT also returns non-JSON formats (text/srt/vtt) that carry
	// no such fields; skip them (and sanitizeResponseBody's fail-open warning) by
	// only sanitizing a JSON object body. Usage fields are not leak keys, so
	// downstream billing is unaffected.
	if c.Service.IsForwarder() {
		if bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
			if sanitized, changed := c.sanitizeResponseBody(body, ""); changed {
				body = sanitized
			}
		}
	}

	// Routed whitelist calls have no settlement row. Reconcile even if
	// publication fails, without running the paid text fallback.
	routedWhitelist := reqModel.IsWhitelisted && c.upstream() != nil
	if routedWhitelist {
		defer func() {
			usage := transcriptUsage(body)
			c.recordWhitelistUsageMetrics(usage, c.metricModel(ctx), c.metricUpstream(ctx))
			c.recordWhitelistedSTT(reqModel, usage)
		}()
	}

	// Never sign or deliver an unpriced transcript on a paid routed call.
	var plain *string
	if c.upstream() != nil {
		if ctx.GetBool(routedTextTranscript) {
			var result struct{ Text *string }
			if json.Unmarshal(body, &result) == nil {
				plain = result.Text
			}
		}
		if (ctx.GetBool(routedTextTranscript) && plain == nil) || (!reqModel.IsWhitelisted && !hasBillableUsage(transcriptUsage(body))) {
			ctx.Writer.Header().Del("ZG-Res-Key")
			ctx.Set(monitor.CtxKeyFailureSource, monitor.FailureSourceUpstream)
			err := errors.NewHTTPError(http.StatusBadGateway, errors.New("missing transcription result or usage"))
			errors.Response(ctx, err)
			return err
		}
	}
	// E2EE (SPEC §7.3): if the request arrived sealed, seal the transcript before
	// forwarding. `body` stays PLAINTEXT below — billing reads the duration out of
	// it, and §7.3 requires that quantity to be cleartext anyway, so the sealed
	// frame carries it too and the two agree by construction.
	//
	// What the profile seals is not a constant: `text` always, plus each of
	// `segments` / `words` / `language` the frame happens to carry (§7.3). That
	// resolution lives in the wire package and is reached through the same
	// prepareFrameForSealing the chat and image paths use, so a `verbose_json`
	// transcription cannot ship its per-segment transcript in the clear because
	// this path forgot a field.
	//
	outBody := body
	signedEarly := false
	if sealed, isSealed, respBindHash, sealErr := c.maybeSealNonStreamResponse(ctx, body); isSealed {
		if sealErr != nil {
			// Fail-closed: never forward a plaintext transcript for a sealed request.
			//
			// Attributed UPSTREAM here rather than by a pre-check that restates the
			// profile's rules. There WAS such a pre-check, and it was a strict subset
			// of what the sealer enforces: measured, a negative `duration`, two
			// locators that disagree, and a null `usage.seconds` alongside a valid
			// `duration` all walked past it and were refused one line later with no
			// attribution at all — landing back in the broker's alert bucket, which
			// is the thing the attribution exists to prevent. A second copy of a rule
			// is a subset of it by default; the sealer's own messages are also more
			// precise than the one that pre-check produced.
			//
			// The rule: a sealed turn whose PROFILE is in hand has everything the
			// broker owes, so what is left to fail is the upstream's response —
			// §7.3's billable quantity, a shape §7.3 cannot express, a body that is
			// not a JSON object at all. A missing profile is broker state and keeps
			// the default bucket. The transcript was produced either way, so the
			// wasted compute lands on the provider, which is also who can fix it —
			// the incentive the image path states in the same words. Not marked
			// ignoreError, so it stays logged.
			// Drop the handle before answering. ZG-Res-Key went into the header map
			// above, before the body was read, so a fail-closed arm would otherwise
			// hand a sealed client a chatID that resolves to nothing — the same
			// mistake the sign-before-flush ordering below exists to prevent, one
			// error path over. The headers have not been flushed yet on this arm
			// (nothing has been written), so deleting it is enough.
			ctx.Writer.Header().Del("ZG-Res-Key")
			if _, ok := e2eeProfile(ctx); ok {
				ctx.Set(monitor.CtxKeyFailureSource, monitor.FailureSourceUpstream)
			}
			c.handleBrokerError(ctx, sealErr, "seal transcription response")
			return sealErr
		}
		outBody = sealed
		reqBindHash, ok := e2eeReqBindHash(ctx)
		if !ok {
			err := fmt.Errorf("e2ee response: request binding hash missing from context")
			// Third fail-closed exit of this block, and it drops the handle like the
			// other two. Not reachable today — MaybeUnsealRequest sets
			// CtxKeyE2EEReqBindHash on the same lines as CtxKeyE2EESealed, so a
			// sealed turn has the hash — but the arm exists precisely because that
			// invariant could stop holding, and an arm that behaves differently from
			// its neighbours for no stated reason is how the next reader learns the
			// wrong rule.
			ctx.Writer.Header().Del("ZG-Res-Key")
			c.handleBrokerError(ctx, err, "sign transcription response")
			return err
		}
		e2eeSignedText := proof.SignedTextE2EEFromHashes(reqBindHash, respBindHash)

		// Cache the signature BEFORE flushing, the same ordering chat and image
		// already use for a sealed turn (issue #619), and for two reasons that are
		// not the same weight.
		//
		// The race: the client learns the chatID from ZG-Res-Key, which goes out
		// with the flushed headers, so a sealed client fetching
		// GET /v1/proxy/signature/{chatID} straight away could 404 on a signature
		// cached ~70 lines later. Measured, through a writer that probes the cache
		// from inside Write: the key was present at flush and the signature was not.
		//
		// The one that matters more: signing here can FAIL CLOSED. Signed after the
		// write, a failure can only be logged — the sealed frame is already on the
		// wire and the client holds a response it can never verify, with no way for
		// the broker to take it back. An E2EE client refuses a response without §8,
		// so that is a dead transcript the user still paid for.
		//
		// Only the sealed path is reordered; the plaintext path below keeps its
		// existing sign-after-write order, as on the image path.
		if err := c.signChatResponse(ctx, reqBody, body, chatKey, e2eeSignedText, reqModel.Upstream); err != nil {
			// A broker fault (signChatE2EE fails when crypto.Sign does, i.e. a bad
			// ProviderSigner), so 500 rather than errors.Response's 400 default.
			// The handle goes with it, for the reason given on the seal arm above.
			ctx.Writer.Header().Del("ZG-Res-Key")
			c.handleBrokerError(ctx, errors.Internal(err), "sign transcription response")
			return err
		}
		signedEarly = true
	}

	if plain != nil && !e2eeSealed {
		outBody = []byte(*plain)
		ctx.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	if c.upstream() != nil && !signedEarly {
		if err := c.signCentralizedRoutingProof(reqBody, outBody, chatKey, ctx.GetString(CtxKeyUpstreamCertFingerprint), reqModel.Upstream); err != nil {
			return c.proofFailure(ctx, err)
		}
		signedEarly = true
	}
	// Attempt to write raw response to client. If client disconnected, continue to billing.
	if _, writeErr := ctx.Writer.Write(outBody); writeErr != nil {
		if c.isClientDisconnectError(writeErr) {
			ctx.Set("ignoreError", true)
			c.logger.Warnf("Client disconnected during speech-to-text response, billing for completed response (%d bytes)", len(body))
		} else {
			c.handleBrokerError(ctx, writeErr, "write transcription response")
			// Still proceed to billing below
		}
	}

	if routedWhitelist {
		return nil
	}

	// Already plaintext: the decode above is the only one on this path, and it
	// cleared Content-Encoding, so a second reader here would either be a no-op or
	// — when the decode failed — re-attempt it and truncate the body on the
	// fallback (see the hoist's comment). An undecodable body still reaches
	// estimated billing, via the JSON parse below failing on it, which is where it
	// ended up anyway.
	decompressedBody := body

	// Debug: log response content
	c.logger.Debugf("Decompressed response length: %d", len(decompressedBody))
	if len(decompressedBody) > 0 {
		// Fingerprint, not a preview: this body is the transcription, which is what the
		// user said. See bodyFingerprintForLog.
		c.logger.Debugf("Response %s", bodyFingerprintForLog(decompressedBody))
	}

	// Parse response to extract usage
	var transcriptionResp SpeechToTextResponse
	if err := json.Unmarshal(decompressedBody, &transcriptionResp); err != nil {
		// Non-JSON body: response_format=text/srt/vtt returns plain text.
		// srt/vtt carry a timeline, so recover the audio duration from the
		// last cue's end timestamp and bill it like a {type:"duration"}
		// usage block. Falling through to the word-count fallback instead
		// would bill OutputPrice × estimate — 0 for whisper services, whose
		// per-second price lives in InputPrice.
		seconds, ok := subtitleDurationSeconds(string(decompressedBody))
		if !ok {
			c.logger.Warnf("Failed to parse speech-to-text response for usage extraction: %v", err)
			c.logger.Debugf("Response that failed to parse: %s", bodyFingerprintForLog(decompressedBody))
			// Plain text carries no timing signal — fall back to estimated billing
			return c.updateSpeechToTextFallback(ctx, reqModel, string(decompressedBody))
		}
		// Audit trail: the charge below is synthesized from a heuristic parse
		// of a non-JSON body, not from a provider usage block. Logged at info
		// so operators can answer billing disputes and spot providers that
		// emit non-JSON shapes (the signal the parse-failure Warnf carried
		// before recovery existed).
		c.logger.Infof("recovered speech-to-text duration from subtitle timeline: %.3fs request=%s", seconds, reqModel.RequestHash)
		transcriptionResp.Usage = &SpeechToTextUsage{Type: "duration", Seconds: flexFloat64(seconds)}
	}

	// verbose_json may carry the audio length only in the top-level duration
	// field; synthesize a duration usage from it when the usage block is
	// absent or unbillable.
	transcriptionResp.Usage = effectiveUsage(&transcriptionResp)

	// Sign the UNSEALED response. A sealed one was signed before the flush above,
	// which is what signedEarly records — so this is the same three-way condition
	// as the ZG-Res-Key header (emitting the key without producing the signature
	// would hand the client a handle that resolves to nothing) with the sealed arm
	// already discharged rather than dropped.
	//
	// The empty e2eeSignedText is not a placeholder: reaching here means the
	// request was not sealed, so there is no on-wire binding to pass and
	// signChatResponse takes the plaintext branch it always did.
	if !signedEarly && (!c.Service.TargetSeparated || c.Service.IsCentralized()) {
		c.logger.Debug("Signing speech-to-text response")
		// Logged rather than discarded, for the reason in image_editing: signing is an RPC
		// to the controller now and refuses when the running image cannot be pinned.
		// Non-fatal here and fatal on the sealed path above, deliberately: an
		// unsealed client can read its transcript without a signature, a sealed one
		// cannot.
		if err := c.signChatResponse(ctx, reqBody, body, chatKey, "", reqModel.Upstream); err != nil {
			c.logger.Errorf("could not sign the transcription for %s: %v", chatKey, err)
		}
	}

	// Skip billing for whitelisted users, but record whitelist traffic metrics and
	// count the usage into the reconciliation rollup (it hit the upstream).
	if reqModel.IsWhitelisted {
		c.recordWhitelistUsageMetrics(transcriptionResp.Usage, c.metricModel(ctx), c.metricUpstream(ctx))
		c.recordWhitelistedSTT(reqModel, transcriptionResp.Usage)
		return nil
	}

	// Update billing with actual usage data
	if hasBillableUsage(transcriptionResp.Usage) {
		err := c.updateSpeechToTextWithUsage(ctx, transcriptionResp.Usage, reqModel.RequestHash)
		if stderrors.Is(err, ErrTokenBilledSpeechToTextGated) {
			if billErr := c.billGatedTokenSTT(ctx, transcriptionResp.Usage, reqModel.RequestHash); billErr != nil {
				return billErr
			}
			return nil
		}
		return err
	}

	// Fallback if no usage data
	return c.updateSpeechToTextFallback(ctx, reqModel, string(decompressedBody))
}

// sanitizeSTTStreamLine strips #184 upstream identity/cost leak fields from a
// single speech-to-text stream line for forwarder providers. It returns the bytes
// to forward, or nil to drop the line entirely (an upstream comment/keepalive
// banner such as OpenRouter's ": OPENROUTER PROCESSING"). It handles both SSE
// "data: {json}" chunks (via sanitizeStreamLine) and bare ND-JSON object lines
// (via sanitizeResponseBody); non-JSON lines pass through unchanged.
func (c *Ctrl) sanitizeSTTStreamLine(ctx *gin.Context, line []byte) []byte {
	s, forward := c.sanitizeStreamLine(ctx, string(line), "")
	if !forward {
		return nil
	}
	if trimmed := bytes.TrimSpace([]byte(s)); bytes.HasPrefix(trimmed, []byte("{")) {
		if sanitized, changed := c.sanitizeResponseBody(trimmed, ""); changed {
			return append(sanitized, '\n')
		}
	}
	return []byte(s)
}

// handleStreamingSpeechToText handles streaming speech-to-text response
func (c *Ctrl) handleStreamingSpeechToText(ctx *gin.Context, resp *http.Response, reqBody []byte, reqModel model.Request) error {
	defer resp.Body.Close()

	chatKey := responseKey(ctx)

	// Same three-way gate as the non-streaming path above and as chat's own
	// streaming path (chatbot.go). A sealed request never reaches this handler —
	// the dispatch fails closed — so `e2eeSealed` is false here by construction
	// and the arm that matters is IsCentralized(): without it an unsealed
	// centralized STT provider emitted ZG-Res-Key on a non-streaming
	// transcription and nothing at all on a streaming one, which is a difference
	// in the client's evidence chain that the streaming flag has no business
	// making.
	_, e2eeSealed := e2eeSealedRequest(ctx)
	if !c.Service.TargetSeparated || c.Service.IsCentralized() || e2eeSealed {
		c.logger.Debug("Setting ZG-Res-Key header for broker-signed streaming response")
		ctx.Writer.Header().Set("ZG-Res-Key", chatKey)
	}

	routed := c.upstream() != nil
	var visible, tail bytes.Buffer
	var rawBody bytes.Buffer
	var usage *SpeechToTextUsage
	var streamErr error
	var clientDisconnected bool
	var silentReadBytes int64
	const maxSilentReadBytes int64 = 10 * 1024 * 1024 // 10MB limit to prevent abuse

	ctx.Stream(func(w io.Writer) bool {
		// Apply decompression if needed
		contentEncoding := resp.Header.Get("Content-Encoding")
		decompressedReader := initializeSpeechReader(resp.Body, contentEncoding)
		reader := bufio.NewReader(io.TeeReader(decompressedReader, &rawBody))

		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				if err == io.EOF {
					return false
				}
				if !routed {
					c.handleBrokerError(ctx, err, "read from streaming body")
				}
				streamErr = err
				return false
			}

			// Parse JSON chunk
			var chunk SpeechToTextStreamChunk
			payload := line
			if routed {
				payload = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			}
			if err := json.Unmarshal(payload, &chunk); err == nil {
				// Check if this is the final chunk with usage info
				if chunk.Type == "transcript.text.done" && chunk.Usage != nil {
					usage = chunk.Usage
				}
			}

			// Only write to client if still connected. For forwarder providers,
			// strip #184 upstream leak fields from the client-facing bytes first
			// (billing still uses the original `line` / captured rawBody). A nil
			// result means the line was an upstream comment/keepalive banner and is
			// dropped.
			if !clientDisconnected || routed {
				writeLine := line
				if c.Service.IsForwarder() {
					writeLine = c.sanitizeSTTStreamLine(ctx, line)
				}
				if routed {
					visible.Write(writeLine)
					if ctx.GetString(CtxKeyUpstreamCertFingerprint) != "" {
						tail.Write(writeLine)
						writeLine = nil
					}
				}
				if writeLine != nil && !clientDisconnected {
					_, streamErr = w.Write(writeLine)
					if streamErr != nil {
						if c.isClientDisconnectError(streamErr) {
							ctx.Set("ignoreError", true)
							clientDisconnected = true
							c.logger.Warnf("Client disconnected during speech-to-text stream, continuing to read for billing")
						} else {
							if !routed {
								c.handleBrokerError(ctx, streamErr, "write to stream")
							}
							return false
						}
					} else {
						ctx.Writer.Flush()
					}
				}
			}

			// If client disconnected, count silent read bytes and check limit
			if clientDisconnected {
				silentReadBytes += int64(len(line))
				if silentReadBytes > maxSilentReadBytes {
					c.logger.Warnf("Reached max silent read limit (%d bytes), stopping", maxSilentReadBytes)
					return false
				}
			}

			// Check if stream is done
			if !routed && chunk.Type == "transcript.text.done" {
				return false
			}
		}
	})

	// A routed stream publishes its fingerprint only after verified EOF.
	// Never turn an incomplete or rejected exchange into a signed, billable one.
	if routed && (ctx.GetString(CtxKeyUpstreamCertFingerprint) == "" || (streamErr != nil && !clientDisconnected)) {
		if !clientDisconnected {
			c.rejectRoutedStream(ctx)
		}
		if reqModel.IsWhitelisted {
			c.recordWhitelistedUsage(reqModel, 0, 0, 0, 0, "")
		}
		if streamErr != nil {
			return streamErr
		}
		return fmt.Errorf("stream ended without verified upstream evidence")
	}

	if routed && !reqModel.IsWhitelisted && !hasBillableUsage(usage) {
		c.rejectRoutedStream(ctx)
		return errors.New("missing terminal transcription usage")
	}
	// Sign response if needed. Same condition as the header above, or the key
	// would resolve to nothing.
	//
	// Through signChatResponse rather than signChatWithKey, matching chat's
	// streaming path: for an in-network provider it reaches the same
	// signChatWithKey it always did, and for a centralized one it produces the
	// routing proof that was previously dropped on this path. The empty
	// e2eeSignedText is not a placeholder — a sealed request cannot arrive here,
	// so there is no on-wire binding to pass.
	var publicationErr error
	if !c.Service.TargetSeparated || c.Service.IsCentralized() || e2eeSealed {
		c.logger.Debug("Signing streaming speech-to-text response")
		if routed {
			if err := c.publishRoutedStream(ctx, reqBody, visible.Bytes(), chatKey, "", reqModel.Upstream, tail.Bytes()); err != nil {
				c.rejectRoutedStream(ctx)
				if !reqModel.IsWhitelisted {
					return err
				}
				// Finish whitelist reconciliation before surfacing the publication error.
				publicationErr = err
			}
		} else if err := c.signChatResponse(ctx, reqBody, rawBody.Bytes(), chatKey, "", reqModel.Upstream); err != nil {
			c.logger.Errorf("could not sign the transcription for %s: %v", chatKey, err)
		}
	}

	// streamErr (set inside ctx.Stream above) is intentionally NOT returned
	// here. If the upstream read or client write failed mid-stream, the user
	// has whatever bytes we managed to ship — bill for whatever usage we
	// extracted before the failure rather than handing them free output.
	// handleBrokerError was already called inside the loop for visibility.
	_ = streamErr

	// Symmetry with the non-streaming path: a non-conforming provider that
	// accepts stream=true for response_format=srt/vtt delivers subtitle
	// lines that never carry a usage chunk. Recover the duration from the
	// captured stream body rather than falling to the word-count fallback,
	// which bills OutputPrice × estimate — 0 for whisper services.
	if !hasBillableUsage(usage) {
		if seconds, ok := subtitleDurationSeconds(rawBody.String()); ok {
			// Audit trail: charge synthesized from a heuristic parse of the
			// captured stream body, not from a provider usage chunk — see
			// the non-streaming recovery site for rationale.
			c.logger.Infof("recovered streaming speech-to-text duration from subtitle timeline: %.3fs request=%s", seconds, reqModel.RequestHash)
			usage = &SpeechToTextUsage{Type: "duration", Seconds: flexFloat64(seconds)}
		}
	}

	// Skip billing for whitelisted users, but record whitelist traffic metrics and
	// count the usage into the reconciliation rollup (it hit the upstream).
	if reqModel.IsWhitelisted {
		c.recordWhitelistUsageMetrics(usage, c.metricModel(ctx), c.metricUpstream(ctx))
		c.recordWhitelistedSTT(reqModel, usage)
		return publicationErr
	}

	// Update billing
	if hasBillableUsage(usage) {
		err := c.updateSpeechToTextWithUsage(ctx, usage, reqModel.RequestHash)
		if stderrors.Is(err, ErrTokenBilledSpeechToTextGated) {
			if billErr := c.billGatedTokenSTT(ctx, usage, reqModel.RequestHash); billErr != nil {
				return billErr
			}
			return nil
		}
		return err
	}

	// Fallback if no usage data
	return c.updateSpeechToTextFallback(ctx, reqModel, rawBody.String())
}

// updateSpeechToTextWithUsage updates the request with accurate usage from the
// API response. Dispatches via isDurationUsage:
//   - duration mode: bill Seconds × InputPrice (whisper family). InputPrice is
//     interpreted as price-per-second by convention; OutputPrice is unused
//     because whisper has no generation-side cost.
//   - tokens mode: bill input_tokens × InputPrice + output_tokens × OutputPrice.
//     For gpt-4o-transcribe, output_tokens is always 0 upstream, so this
//     collapses to input-only billing.
//
// WARNING — InputPrice is semantically overloaded across speech-to-text
// services: whisper-* services reuse it as price-per-second, gpt-4o-transcribe-*
// services use it as price-per-token. There is no schema-level discriminator;
// the unit is implied by which model the service is registered to proxy.
// Pointing a whisper service at a per-token price (or vice versa) silently
// over- or under-charges by orders of magnitude. Operators must keep the
// service's registered InputPrice consistent with the upstream model's usage
// shape (whisper → per-second, gpt-4o-transcribe → per-token).
//
// Token-billed speech-to-text (gpt-4o-transcribe family) is gated behind
// cfg.AllowTokenBilledSpeechToText and fails closed by default until the
// per-row billing-unit discriminator from #530 lands. Without that
// discriminator, mixing whisper and gpt-4o-transcribe traffic on the same
// service_type silently corrupts requests.input_count aggregates.
func (c *Ctrl) updateSpeechToTextWithUsage(ctx context.Context, usage *SpeechToTextUsage, requestHash string) error {
	// Get billing prices (model-specific for multi-model, on-chain for single-model)
	prices, err := c.GetBillingPrices(ctx)
	if err != nil {
		return errors.Wrap(err, "get billing prices for speech-to-text billing")
	}

	if isDurationUsage(usage) {
		return c.billSpeechToTextByDuration(ctx, usage, prices.InputPrice, requestHash)
	}
	return c.billSpeechToTextByTokens(ctx, usage, prices.InputPrice, prices.OutputPrice, requestHash)
}

// billSpeechToTextByDuration handles whisper-style usage carrying a seconds
// count (with or without an explicit "type":"duration" discriminator).
// InputPrice is treated as price-per-second; OutputPrice is ignored.
func (c *Ctrl) billSpeechToTextByDuration(ctx context.Context, usage *SpeechToTextUsage, inputPrice, requestHash string) error {
	seconds := billableSeconds(usage)

	feeStr, err := calcDurationFee(inputPrice, seconds)
	if err != nil {
		return errors.Wrap(err, "calculate duration fee")
	}

	// Persist seconds in input_count and 0 in output_count, tagged with the seconds
	// unit so reconciliation interprets the count correctly (whisper bills by seconds).
	if err := c.db.UpdateRequestWithAccurateTokens(requestHash, feeStr, "0", feeStr,
		int64(seconds), 0, constant.BillingUnitSeconds, 0, 0, ""); err != nil {
		return errors.Wrap(err, "update request with duration usage")
	}

	c.metrics.RecordAudioSeconds(speechToTextMetricLabel, c.metricModel(ctx), c.metricUpstream(ctx), int64(seconds))
	// No RecordTPSFromContext for duration mode: whisper has no
	// tokens-per-second concept (the whole transcript is delivered as one
	// shot, not as a generation stream). A seconds/second metric would be
	// nonsensical and would pollute the chatbot TPS dashboard.
	c.consumeSpeechToTextLimiter(ctx, seconds)
	return nil
}

// billSpeechToTextByTokens handles gpt-4o-transcribe-style token usage.
//
// The primary gate against accidental token-billed-STT deployment lives in
// config.loadConfig: if a known token-billed model (gpt-4o-transcribe family)
// is registered with cfg.AllowTokenBilledSpeechToText=false, the broker
// refuses to boot. By the time a request lands in this function the operator
// has already passed that check.
//
// This runtime gate is defense-in-depth for the edge case where an unknown
// model (not in the startup gate's whitelist) ends up emitting a token-shape
// usage response. Rather than silently writing tokens to requests.input_count
// against an unprepared operator, we return ErrTokenBilledSpeechToTextGated;
// the caller routes to billGatedTokenSTT which bills against the real
// upstream usage and logs loudly. See #530.
func (c *Ctrl) billSpeechToTextByTokens(ctx context.Context, usage *SpeechToTextUsage, inputPrice, outputPrice, requestHash string) error {
	if !c.allowTokenBilledSTT {
		// Sentinel error so callers can detect the gate-fired case and route
		// to billSpeechToTextByTokensCore directly. Billing here is
		// post-response: the transcription has already streamed to the user,
		// so refusing to bill would be free GPU. The handler logs a warning
		// and bills against the real upstream usage anyway — daily_stat
		// archive contamination is prevented by the separate STT skip in
		// AccumulateAndDeleteRequests, so writing real values to
		// requests.input_count is safe within the single-service-per-broker
		// assumption. See #530.
		return ErrTokenBilledSpeechToTextGated
	}
	return c.billSpeechToTextByTokensCore(ctx, usage, inputPrice, outputPrice, requestHash)
}

// billGatedTokenSTT bills a gate-tripped token-STT request against the real
// upstream usage. Reviewer pointed out that routing the gate to the generic
// word-count fallback bills `OutputPrice × estimate` — and gpt-4o-transcribe
// operators typically set OutputPrice=0 (output_tokens is always 0 upstream),
// so that path silently bills 0 again. The gate's structural protection
// (preventing daily_stat archive contamination) is provided by the separate
// STT skip in AccumulateAndDeleteRequests, so writing the real values to
// requests.input_count is safe within the single-service-per-broker
// assumption. Logs a warning loud enough that the operator can find it and
// flip cfg.AllowTokenBilledSpeechToText after reading #530.
func (c *Ctrl) billGatedTokenSTT(ctx context.Context, usage *SpeechToTextUsage, requestHash string) error {
	c.logger.Warnf(
		"token-billed STT gated (cfg.AllowTokenBilledSpeechToText=false, see #530) but transcription already shipped to user; "+
			"billing against upstream usage (input_tokens=%d, output_tokens=%d) to avoid free GPU. "+
			"Flip the config flag to silence this warning after reviewing the analytics trade-off. request=%s",
		usage.InputTokens, usage.OutputTokens, requestHash,
	)
	if c.upstream() != nil && c.Service.HasMultiModelPricing() {
		prices, err := c.GetBillingPrices(ctx)
		if err != nil {
			return err
		}
		return c.billSpeechToTextByTokensCore(ctx, usage, prices.InputPrice, prices.OutputPrice, requestHash)
	}
	service, err := c.GetCachedService(ctx)
	if err != nil {
		return errors.Wrap(err, "get cached service for gated token-stt billing")
	}
	return c.billSpeechToTextByTokensCore(ctx, usage, service.InputPrice, service.OutputPrice, requestHash)
}

// billSpeechToTextByTokensCore is the gate-less token-billing math. Called
// directly by handler paths when the gate trips and we need to bill the
// in-flight request against the real upstream usage rather than a fallback
// estimate that may evaluate to 0 (gpt-4o-transcribe operators typically set
// OutputPrice=0 since output_tokens is always 0).
func (c *Ctrl) billSpeechToTextByTokensCore(ctx context.Context, usage *SpeechToTextUsage, inputPrice, outputPrice, requestHash string) error {
	inputFeeStr, outputFeeStr, totalFeeStr, err := calcTokenFees(inputPrice, outputPrice, usage.InputTokens, usage.OutputTokens)
	if err != nil {
		return err
	}

	// gpt-4o-transcribe bills by tokens, so tag this row's unit as tokens (overriding
	// the seconds default stamped at request creation for the STT service type).
	if err := c.db.UpdateRequestWithAccurateTokens(requestHash, inputFeeStr, outputFeeStr, totalFeeStr,
		int64(usage.InputTokens), int64(usage.OutputTokens), constant.BillingUnitTokens, 0, 0, ""); err != nil {
		return errors.Wrap(err, "update request with accurate tokens")
	}

	metricModel := c.metricModel(ctx)
	metricUpstream := c.metricUpstream(ctx)
	c.metrics.RecordTokens(speechToTextMetricLabel, metricModel, metricUpstream, int64(usage.InputTokens), int64(usage.OutputTokens))
	// RecordTPSFromContext early-returns when outputTokens <= 0, so gpt-4o-transcribe
	// (output_tokens always 0 upstream) emits no observation rather than recording a
	// misleading 0 — verified in monitor.Metrics.RecordTPSFromContext. Kept for forward
	// compatibility with any future token-billed STT model that does emit
	// non-zero output_tokens.
	c.metrics.RecordTPSFromContext(ctx, speechToTextMetricLabel, metricModel, metricUpstream, int64(usage.OutputTokens))
	c.consumeSpeechToTextLimiter(ctx, usage.InputTokens+usage.OutputTokens)
	return nil
}

// calcDurationFee is the pure fee arithmetic for duration-mode billing.
// Extracted so unit tests can cover the math without mocking DB/monitor/limiter.
func calcDurationFee(inputPrice string, seconds int) (string, error) {
	fee, err := util.Multiply(inputPrice, int64(seconds))
	if err != nil {
		return "", err
	}
	return fee.String(), nil
}

// calcTokenFees is the pure fee arithmetic for token-mode billing. Returns
// (inputFee, outputFee, totalFee) as decimal strings ready for DB persistence.
func calcTokenFees(inputPrice, outputPrice string, inputTokens, outputTokens int) (string, string, string, error) {
	inputFee, err := util.Multiply(inputPrice, int64(inputTokens))
	if err != nil {
		return "", "", "", errors.Wrap(err, "calculate input fee from actual tokens")
	}
	outputFee, err := util.Multiply(outputPrice, int64(outputTokens))
	if err != nil {
		return "", "", "", errors.Wrap(err, "calculate output fee from actual tokens")
	}
	totalFee, err := util.Add(inputFee, outputFee)
	if err != nil {
		return "", "", "", errors.Wrap(err, "calculate total fee")
	}
	return inputFee.String(), outputFee.String(), totalFee.String(), nil
}

// consumeSpeechToTextLimiter feeds the post-consume TPM bucket with the actual
// unit count (tokens or seconds, depending on the billing mode the caller
// chose). The bucket is configured per-service so the unit conflation is
// already implicit in the operator's RPM/TPM choice for whisper vs gpt-4o.
//
// Each "limiter missing" branch logs at debug level. These paths are not
// errors (some tests / internal calls drive Ctrl without a gin context), but
// if a production code path ever stopped wiring tpmLimiter through, rate
// limiting would silently disable for STT — the debug logs let operators
// discover that by toggling log level without us having to add a metric.
func (c *Ctrl) consumeSpeechToTextLimiter(ctx context.Context, units int) {
	if units <= 0 {
		return
	}
	ginCtx, ok := ctx.(*gin.Context)
	if !ok {
		c.logger.Debugf("consumeSpeechToTextLimiter: ctx is not *gin.Context (units=%d), limiter skipped", units)
		return
	}
	userAddr, _ := ginCtx.Get("userAddress")
	userStr, userOk := userAddr.(string)
	if !userOk {
		c.logger.Debugf("consumeSpeechToTextLimiter: userAddress missing from gin.Context (units=%d), limiter skipped", units)
		return
	}
	tpmLimiter, exists := ginCtx.Get("tpmLimiter")
	if !exists {
		c.logger.Debugf("consumeSpeechToTextLimiter: tpmLimiter missing from gin.Context user=%s (units=%d), limiter skipped", userStr, units)
		return
	}
	limiter, ok := tpmLimiter.(*middleware.PerUserTPMLimiter)
	if !ok {
		c.logger.Debugf("consumeSpeechToTextLimiter: tpmLimiter has unexpected type %T user=%s (units=%d), limiter skipped", tpmLimiter, userStr, units)
		return
	}
	limiter.ConsumeTokens(userStr, units)
}

// classifyUsageForMetrics splits a usage object into the values destined for
// each Prometheus counter family. Pure function — exposed so unit tests can
// pin the routing rule without spinning up a real Prometheus registry.
//
// Returned tuple semantics:
//   - seconds > 0: duration mode, route to AudioSecondsTotal
//   - inputTokens or outputTokens > 0: tokens mode, route to InputTokensTotal /
//     OutputTokensTotal
//   - all zero: caller should not record anything (the usage carried no
//     billable signal)
//
// Routes through isDurationUsage so the metrics lane and the billing dispatch
// classify identically — divergence between these two paths is exactly the
// bug PR #523's review caught.
func classifyUsageForMetrics(u *SpeechToTextUsage) (seconds, inputTokens, outputTokens int64) {
	if !hasBillableUsage(u) {
		return 0, 0, 0
	}
	if isDurationUsage(u) {
		return int64(billableSeconds(u)), 0, 0
	}
	return 0, int64(u.InputTokens), int64(u.OutputTokens)
}

// recordWhitelistedSTT counts a whitelisted speech-to-text request into the hourly
// reconciliation rollup. It tags the unit explicitly (seconds for whisper, tokens for
// gpt-4o-transcribe) because the billing path that normally corrects the unit is skipped
// for whitelisted traffic.
func (c *Ctrl) recordWhitelistedSTT(reqModel model.Request, usage *SpeechToTextUsage) {
	seconds, inputTokens, outputTokens := classifyUsageForMetrics(usage)
	// Token-shaped usage → tokens unit; otherwise keep the seconds default (also used when
	// no usage was parseable). Always record: the request hit the upstream, and dropping a
	// zero/unparseable one would make it permanently invisible to reconciliation.
	if inputTokens > 0 || outputTokens > 0 {
		reqModel.Unit = constant.BillingUnitTokens
		c.recordWhitelistedUsage(reqModel, inputTokens, outputTokens, 0, 0, "")
		return
	}
	reqModel.Unit = constant.BillingUnitSeconds
	c.recordWhitelistedUsage(reqModel, seconds, 0, 0, 0, "")
}

// recordWhitelistUsageMetrics writes a usage object into both the general and
// the whitelist Prometheus counter families. Used on the IsWhitelisted code
// path where billing is skipped but operators still want to see traffic from
// internal/exempt users (double-counted into the general counter so dashboards
// stay accurate, plus broken out into the whitelist counter so the share is
// inspectable). Routes via classifyUsageForMetrics so it stays in lockstep
// with the billing dispatch.
func (c *Ctrl) recordWhitelistUsageMetrics(u *SpeechToTextUsage, model, upstream string) {
	seconds, in, out := classifyUsageForMetrics(u)
	if seconds > 0 {
		c.metrics.RecordAudioSeconds(speechToTextMetricLabel, model, upstream, seconds)
		c.metrics.RecordWhitelistAudioSeconds(speechToTextMetricLabel, model, upstream, seconds)
	}
	if in > 0 || out > 0 {
		c.metrics.RecordTokens(speechToTextMetricLabel, model, upstream, in, out)
		c.metrics.RecordWhitelistTokens(speechToTextMetricLabel, model, upstream, in, out)
	}
}

/*
updateSpeechToTextFallback is used when no usage data is available.
If text is provided, billing is based on the number of words in the text.
Otherwise, falls back to a default estimation.
*/
func (c *Ctrl) updateSpeechToTextFallback(ctx context.Context, reqModel model.Request, text string) error {
	// Get billing prices (model-specific for multi-model, on-chain for single-model)
	prices, err := c.GetBillingPrices(ctx)
	if err != nil {
		return errors.Wrap(err, "get billing prices for speech-to-text fallback billing")
	}

	var estimatedOutputTokens int64 = 100 // default estimation

	if len(text) > 0 {
		// Count words: split by whitespace
		wordCount := int64(0)
		inWord := false
		for _, r := range text {
			if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
				inWord = false
			} else if !inWord {
				inWord = true
				wordCount++
			}
		}
		if wordCount > 0 {
			estimatedOutputTokens = wordCount * 2 // assume 2 tokens per word
		}
	}

	outputFee, err := util.Multiply(prices.OutputPrice, estimatedOutputTokens)
	if err != nil {
		return errors.Wrap(err, "calculate output fee")
	}

	totalFee, err := util.Add(outputFee, reqModel.InputFee)
	if err != nil {
		return errors.Wrap(err, "calculate total fee")
	}

	if err := c.db.UpdateRequestFeesAndCount(reqModel.RequestHash, outputFee.String(), totalFee.String(), estimatedOutputTokens); err != nil {
		return errors.Wrap(err, "update request fees and count")
	}

	// Record token metrics (estimated output tokens only, no input token data in fallback path)
	metricModel := c.metricModel(ctx)
	metricUpstream := c.metricUpstream(ctx)
	c.metrics.RecordTokens(speechToTextMetricLabel, metricModel, metricUpstream, 0, estimatedOutputTokens)
	c.metrics.RecordTPSFromContext(ctx, speechToTextMetricLabel, metricModel, metricUpstream, estimatedOutputTokens)

	// Update TPM limiter with estimated token consumption (fallback path).
	c.consumeSpeechToTextLimiter(ctx, int(estimatedOutputTokens))

	return nil
}

// subtitleDurationSeconds recovers the audio duration from an SRT or WebVTT
// transcript (response_format=srt/vtt) by taking the largest cue end
// timestamp. Only full cue lines count — "T1 --> T2 [settings]" with a
// well-formed timestamp on BOTH sides of the arrow — so prose or JSON delta
// text that merely mentions a "T1 --> T2" range inside surrounding words
// cannot synthesize a charge. Taking the max (rather than the last
// arrow-bearing line) means one trailing unparseable "-->" line cannot void
// an earlier valid cue and re-open the 0-bill, and a truncated or reordered
// tail stays harmless.
//
// Returns ok=false when the body contains no billable cue (e.g.
// response_format=text), in which case the caller falls back to the
// word-count estimator.
func subtitleDurationSeconds(body string) (float64, bool) {
	var maxEnd float64
	for _, line := range strings.Split(body, "\n") {
		idx := strings.Index(line, "-->")
		if idx < 0 {
			continue
		}
		// The start side must itself be a timestamp (zero is fine — the
		// first cue of a real transcript starts at 00:00:00,000).
		if _, ok := parseSubtitleTimestamp(strings.TrimSpace(line[:idx])); !ok {
			continue
		}
		end := strings.TrimSpace(line[idx+len("-->"):])
		// WebVTT cue settings may trail the end timestamp,
		// e.g. "00:00:04.000 align:start position:0%".
		if sp := strings.IndexAny(end, " \t"); sp >= 0 {
			end = end[:sp]
		}
		if secs, ok := parseSubtitleTimestamp(end); ok && secs > maxEnd {
			maxEnd = secs
		}
	}
	return maxEnd, maxEnd > 0
}

// parseSubtitleTimestamp parses an SRT ("HH:MM:SS,mmm") or WebVTT
// ("HH:MM:SS.mmm", "MM:SS.mmm") timestamp into seconds. ok reports
// well-formedness only — a zero timestamp is ok=true with seconds=0, since
// cue START times legitimately begin at 00:00:00,000; billability (> 0) is
// the caller's concern.
//
// Components must be plain decimal digits, with a fractional part permitted
// only on the seconds (last) component, and every component except the hours
// of an HH:MM:SS form must be < 60 — per the SRT/WebVTT grammars. This is
// deliberately stricter than strconv.ParseFloat alone, which accepts signs
// and scientific notation: a garbage line containing "-->" must not parse
// "12:1e9" into a billion-second charge.
func parseSubtitleTimestamp(ts string) (float64, bool) {
	ts = strings.ReplaceAll(ts, ",", ".")
	parts := strings.Split(ts, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	total := 0.0
	for i, p := range parts {
		if !isSubtitleComponent(p, i == len(parts)-1) {
			return 0, false
		}
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0, false
		}
		// Only the hours of an HH:MM:SS form may reach 60; the leading
		// component of the short MM:SS form is minutes and stays < 60.
		// Hours are capped at two digits (the SRT grammar's "HH"): no real
		// transcription approaches 100 hours, and an uncapped component
		// would let one corrupted cue line ("999999999:00:00,000") bill a
		// fee large enough to drain the user's whole locked balance.
		isHours := i == 0 && len(parts) == 3
		if isHours && v > 99 {
			return 0, false
		}
		if !isHours && v >= 60 {
			return 0, false
		}
		total = total*60 + v
	}
	return total, true
}

// isSubtitleComponent reports whether p is a well-formed timestamp component:
// decimal digits only, with one interior fractional dot permitted when
// allowFraction is set (the seconds component).
func isSubtitleComponent(p string, allowFraction bool) bool {
	if p == "" {
		return false
	}
	seenDot := false
	for i, r := range p {
		if r == '.' {
			if !allowFraction || seenDot || i == 0 || i == len(p)-1 {
				return false
			}
			seenDot = true
			continue
		}
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isSpeechToTextStream checks if the request body contains stream parameter
func (c *Ctrl) isSpeechToTextStream(ctx *gin.Context, reqBody []byte) bool {
	// Through the parser, not a substring scan. The scan this replaces tested for
	// `name="stream"` and for a line reading `true` INDEPENDENTLY, anywhere in the
	// body — so any field whose VALUE contained both flipped the answer. Measured:
	// a `prompt` of `the form field is written name="stream" and the value is\ntrue`
	// reads as a streaming request on an ordinary multipart client, and did the
	// same on a sealed one (see handleSpeechToTextResponse).
	//
	// ParseBool's set is what a form's `stream` is written as by any client that
	// sends one. A value outside it reads as non-streaming, which is the same
	// answer the scan gave for an absent field; getting it wrong here is a
	// mis-parsed billing path, not a leak, because a sealed request never reaches
	// this function.
	value := multipartFormField(reqBody, ctx.Request.Header.Get("Content-Type"), speechStreamField)
	isStream, err := strconv.ParseBool(value)
	if err != nil {
		isStream = false
	}
	c.logger.Debugf("Is streaming request: %t", isStream)
	return isStream
}

// initializeSpeechReader returns a reader that handles compressed content
func initializeSpeechReader(rawReader io.Reader, encodingType string) io.Reader {
	switch encodingType {
	case "br":
		return brotli.NewReader(rawReader)
	case "gzip":
		gzReader, err := gzip.NewReader(rawReader)
		if err != nil {
			return rawReader // Fallback to uncompressed content
		}
		return gzReader
	case "deflate":
		return flate.NewReader(rawReader)
	default:
		return rawReader
	}
}
