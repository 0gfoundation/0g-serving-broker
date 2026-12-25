package ctrl

// This file implements the provider (enclave) side of the 0g-pc end-to-end
// encryption protocol (SPEC.md §5–§7): unsealing the sensitive request fields a
// client sealed to this enclave's HPKE key, and sealing the sensitive response
// fields back to the client's ephemeral key. The wire format and crypto are
// provided by github.com/0gfoundation/0g-pc-e2ee/protocol (imported byte-for-byte);
// this layer wires them into the broker's proxy/billing/signing path and adds
// the broker-specific policy checks the protocol package deliberately leaves to
// the caller.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"mime/multipart"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	pccrypto "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

// ErrE2EEKeyMismatch marks a sealed request whose key_id is not the enclave's
// current enc key — e.g. after a provider upgrade rotated the measurement-tied
// key while the router/client still hold the old one. It is a RETRIABLE,
// self-healing condition (the client should re-fetch + re-verify the enc key and
// re-seal), distinct from a hard fail-closed unseal failure (tampered AAD, bad
// envelope, unusable ephemeral key). The proxy maps it to HTTP 409 with a
// machine-recognizable "e2ee_key_mismatch" message prefix so the router
// (0g-router#618) re-syncs this provider rather than bouncing a 4xx to the user;
// all other unseal failures stay 400.
var ErrE2EEKeyMismatch = errors.New("e2ee_key_mismatch")

// ErrE2EEKeyUnavailable marks a sealed request this enclave cannot open because
// it holds no enc key. That is the broker's fault, not the envelope's: a tool
// service answers 503 without the "e2ee:" prefix the router reads as a caller
// error; other service types keep the fail-closed 400. main exits when the key
// cannot be derived, so a started broker should never return it.
var ErrE2EEKeyUnavailable = errors.New("received a sealed request but the enclave enc key is not available")

const (
	// e2eeBodyMarker is the reserved top-level field carrying the sealing metadata
	// (SPEC §5). A request is treated as sealed iff it has this as a top-level JSON
	// key — matching the router, which routes on the body field, not a header.
	// (A header signal may be added later; the field is the source of truth today.)
	e2eeBodyMarker = "_e2ee"

	// clientEphPubLen is the byte length of the client's response ephemeral X25519
	// public key (SPEC §3 suite).
	clientEphPubLen = 32

	// anthropicFrameType is the cleartext field an Anthropic response frame names
	// its own shape in, and anthropicMessageStop the event a completed turn ends
	// with (SPEC §7.2). The wire package owns the full taxonomy — including which
	// shapes are terminal, which is asked of it rather than restated here; the
	// broker needs these two only to SYNTHESIZE the event a truncated stream never
	// got.
	anthropicFrameType   = "type"
	anthropicMessageStop = "message_stop"

	// failureField is the field an upstream reports a mid-stream failure in, on
	// both surfaces this broker serves — Anthropic's `error` shape carries it as
	// its content field, and an OpenAI-compatible stream sends a bare
	// `{"error": …}` chunk. Named here because "does this frame report a failure"
	// cannot be answered from a profile's sealed set alone: chat's is only
	// ["choices"], so its error chunk is content the taxonomy does not name.
	//
	// Two places act on it, for the two things that can go wrong with a report:
	// prepareFrameForSealing SEALS it where a single-shape profile would have left
	// it cleartext (an error message can quote the request), and
	// handleFrameAfterFinal FAILS the stream on one arriving behind the final
	// frame (dropping it would tell the client its turn succeeded). The first is
	// in the step BOTH seal paths share, which is what keeps the rule from
	// applying to streams only.
	failureField = "error"

	// doneSentinel is the OpenAI-style stream terminator, as it appears in a
	// `data:` line's payload — matched after the payload is parsed out, because
	// SSE makes the space after the colon optional and `data:[DONE]` is the same
	// sentinel as `data: [DONE]`.
	doneSentinel = "[DONE]"

	// CtxKeyE2EESealed marks (bool) that the current request arrived sealed, so the
	// response path knows to seal its reply.
	CtxKeyE2EESealed = "e2eeSealed"
	// CtxKeyE2EEClientEphPub holds the client's response ephemeral X25519 public
	// key (pccrypto.PublicKey) extracted from the request envelope (SPEC §7).
	CtxKeyE2EEClientEphPub = "e2eeClientEphPub"
	// CtxKeyE2EEReqBindHash holds the §8 request binding hash ([32]byte =
	// proof.FrameBindingHash of the sealed request: sha256(sha256(aad)‖sha256(ct)))
	// captured at unseal time. The response signature binds the on-wire
	// ciphertext, but the proxy replaces the sealed request with its plaintext
	// before forwarding, so the response path can no longer recompute it — the
	// binding is stashed here and combined with the response hash at sign time.
	CtxKeyE2EEReqBindHash = "e2eeReqBindHash"
	// CtxKeyE2EEProfile holds the wire.Profile (SPEC §5.1) the request was opened
	// under, resolved once at unseal time from the service type AND the API
	// surface the request arrived on.
	//
	// The response path reads it back rather than re-deriving it, so a response
	// cannot be sealed under a profile whose rules were never applied to its
	// request. Re-deriving looked equivalent while every service type had exactly
	// one surface; it stopped being equivalent with /v1/messages, which is the
	// SAME chatbot service type as /v1/chat/completions — so the chat literal at
	// the non-streaming call site was simply wrong for it, and being wrong here is
	// silent (identical wire format, plausible frames, content in the clear).
	CtxKeyE2EEProfile = "e2eeProfile"
	// CtxKeyE2EERespBind holds the response-binding value ([]byte, 0g-pc SPEC
	// §7.6) the sealed request carried as `_bind`, taken out of it at unseal time.
	// Present only when the client asked for a bound response; the response path
	// then MUST seal in mode_psk keyed by it, since the client opens nothing else.
	CtxKeyE2EERespBind = "e2eeRespBind"
)

// e2eeResponseUnboundFields are declared in every sealed response's
// `unbound_fields` (SPEC §5.2). They are cleartext fields EXCLUDED from the seal
// AAD, so the router may inject or rewrite them on the way back to the client
// (broker → router → client) without breaking the client's Open — they are not
// covered by the §8 signature. Per the §8 corollary a router-injected value is
// not cryptographically trusted (trust comes from on-chain settlement), so these
// MUST stay unbound rather than being bound/signed fields:
//   - "model": the router substitutes the served model back to the alias the
//     client requested, so it must be rewritable without invalidating the seal.
//   - "x_0g_trace": observability metadata the router injects downstream.
//
// Every profile but tool, which has a set of its own: see responseUnboundFields.
var e2eeResponseUnboundFields = []string{"model", "x_0g_trace"}

// e2eeToolResponseUnboundFields: a tool response carries no `model`. Its `tool` says
// which tool ran, and the router and client check it, so it must be signed (SPEC §7.8).
var e2eeToolResponseUnboundFields = []string{"x_0g_trace"}

// responseUnboundFields is the unbound set a response of this profile declares.
func responseUnboundFields(profile wire.Profile) []string {
	if profile == wire.ProfileTool {
		return e2eeToolResponseUnboundFields
	}
	return e2eeResponseUnboundFields
}

// hasE2EEMarker is a cheap substring pre-check to skip the JSON parse on the vast
// majority of (non-sealed) requests. A match is not proof of a sealed request —
// the substring could appear inside message content — so MaybeUnsealRequest
// confirms a genuine top-level "_e2ee" key before committing to fail-closed.
func hasE2EEMarker(reqBody []byte) bool {
	return bytes.Contains(reqBody, []byte(e2eeBodyMarker))
}

// multipartNamesE2EEPart reports whether a multipart body declares a form part
// named `_e2ee` (SPEC §5.3.1).
//
// Every other sealed-request test here begins by parsing the body as JSON. A
// multipart body is not JSON, so hasE2EEMarker matched, json.Unmarshal failed,
// and both entry points concluded "not an envelope, forward it" — sending the
// envelope upstream inside a form field. §5.3.1 is the rule against exactly
// that: a body that cannot be parsed as an envelope is not thereby an unsealed
// body, and a body that IS an envelope is one whatever Content-Type carries it.
//
// Deliberately only what Go's own parser reads, and deliberately not
// adversarial. Evading this check gains a client nothing: no endpoint accepting
// multipart has a sealed request profile, so the payload stays ciphertext and
// goes upstream as garbage either way — there is no attacker with a motive, only
// an honest client with a bug. So a malformed body, an unreadable boundary, or a
// name spelled in some encoding Go declines to decode is forwarded, as it was
// before this existed. On the marker name itself there is nothing to disagree
// about: `_e2ee` is plain ASCII with no tspecials, so a client sending that name
// has no reason to encode it.
//
// FormName is empty for a part whose disposition is not form-data, which is the
// wanted answer: such a part is not a form field and no client sends the marker
// that way.
func multipartNamesE2EEPart(contentType string, reqBody []byte) bool {
	mediatype, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediatype, "multipart/") || params["boundary"] == "" {
		return false
	}
	reader := multipart.NewReader(bytes.NewReader(reqBody), params["boundary"])
	for {
		part, err := reader.NextPart()
		if err != nil {
			return false
		}
		if part.FormName() == e2eeBodyMarker {
			return true
		}
	}
}

// jsonObjectBody parses these bytes as a JSON object, ONCE, returning the object
// and whether they were one — which is what §5.3.1's second half turns on, not
// whether a header says so.
//
// It keys on the body rather than the Content-Type because a client that
// mislabels a JSON body as text/plain, or sends none, must get the same answer.
// Only an object counts: a bare array, string or number is not a request shape
// this endpoint has ever accepted, sealed or not, and the upstream's own refusal
// is the clearer error for it.
//
// Returning the object rather than a bool is the point. Asking "is it an object"
// and then "is it an envelope" as two predicates unmarshals the same bytes into
// the same type twice — wire.Request IS map[string]json.RawMessage — and
// json.RawMessage copies, so it is two full passes and two full copies where one
// answers both questions. Measured on a 1 MiB marker-carrying body, the rule's
// own cost doubles: 1× the body against 2×.
func jsonObjectBody(body []byte) (map[string]json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

// jsonIfiedServiceType reports whether this service type's endpoint carries its
// payload as multipart and therefore reaches the protocol JSON-ified (SPEC §5.3),
// which is what makes a JSON body there a sealed envelope or nothing.
//
// image-editing is the other multipart endpoint and is deliberately NOT here: it
// has no profile yet (SPEC §5.3 covers speech first), so a JSON body on it is
// neither an envelope this broker can open nor a request it can refuse on the
// strength of a rule that does not yet apply.
func jsonIfiedServiceType(svcType string) bool {
	return svcType == constant.ServiceTypeSpeechToText
}

// isJSONIfiedRoute reports whether this request is addressed to the endpoint the
// §5.3.1 JSON rule is about.
//
// The service type alone is not enough, and treating it as enough was a live
// break rather than a loose edge. MaybeUnsealRequest runs in proxyHTTPRequest
// BEFORE the route is classified, and `serviceGroup.Any("*any", …)` puts every
// method and path under /v1/proxy through it — so on a speech provider a
// service-type-only rule refused a JSON content type on, measured:
//
//	GET /v1/proxy/signature/{chatID}    the endpoint a sealed client MUST call to
//	                                    fetch the §8 signature this profile emits
//	GET /v1/proxy/attestation/report
//	GET /v1/proxy/models
//
// Clients that set `Content-Type: application/json` on every request — the
// OpenAI SDKs among them — would have lost the signature fetch to the very
// change that started producing signatures.
//
// Answered from the DISPATCHER'S OWN normalized path, handed in by the caller,
// and compared for equality. Not from ctx.Request, and not as a suffix — that
// was a bypass, measured:
//
//	POST /v1/proxy/signature/some-chat-id            refused   (the control)
//	POST /v1/proxy/signature/audio/transcriptions    OPENED, materialized, sealed
//	POST /v1/proxy/attestation/audio/transcriptions  OPENED
//	POST /v1/proxy/models/audio/transcriptions       OPENED
//
// Any path at all, with the route appended, ends with the route. Traced to the
// end on a TargetSeparated non-forwarder provider: handleSignatureRoute declines,
// FreePrefixes matches `/signature`, and the request goes to the plain
// passthrough with charging=false — so the envelope was opened, the audio decoded
// out of it, and the plaintext forwarded to a caller-chosen upstream path,
// unbilled, with the reply answered in the clear. That is verbatim the fail-open
// the route guard was added to close.
//
// The earlier version's own argument for the suffix is why this happened, and it
// is worth keeping: "a spelling this misses loses only the diagnostic refusal,
// never a protection", since an unsealed JSON body is cleartext either way. That
// was TRUE while the §5.3.1 diagnostic was the only caller — a suffix that is too
// GENEROUS was harmless there, because firing on a non-endpoint only produces a
// 400 on a request that had nowhere to go. Then the profile route guard was added
// and made the same predicate load-bearing for a protection, where generosity is
// the whole bug. The invariant was not re-derived for the new caller. A predicate
// whose safety argument names its callers has to be re-read when one is added.
//
// So the two strings are now one. The proxy already computes this path (strip the
// service prefix, collapse a redundant /v1, cut the query, trim the trailing
// slash) and matches billing keys against it; taking it as an argument means
// there is no second copy to drift, the compiler requires the caller to supply
// it, and the guard and the dispatcher cannot disagree about what route a request
// is on. Both legitimate spellings normalize to the constant exactly
// (/v1/proxy/audio/transcriptions and /v1/proxy/v1/audio/transcriptions), and
// nothing else does.
func isJSONIfiedRoute(targetPath string) bool {
	return targetPath == speechTranscriptionRoute
}

// isSealedJSON reports whether reqBody is a sealed envelope (SPEC §5): a JSON
// object with a top-level "_e2ee" key. It is the same test MaybeUnsealRequest
// makes before committing to fail-closed.
func isSealedJSON(reqBody []byte) bool {
	if !hasE2EEMarker(reqBody) {
		return false
	}
	var env wire.Request
	if err := json.Unmarshal(reqBody, &env); err != nil {
		return false // not a JSON object → cannot be an envelope
	}
	_, ok := env[e2eeBodyMarker]
	return ok
}

// RefuseAsync returns the reason the async submit routes must refuse reqBody, or
// "" if they may serve it.
//
// Those routes cannot SERVE a sealed request: they do not go through the proxy,
// so they never reach MaybeUnsealRequest. Without this, a sealed envelope POSTed
// to /v1/async/images/generations was enqueued verbatim, had its cleartext
// rewritten by forceB64ResponseFormat (which also invalidates the AAD), was
// forwarded upstream still sealed, and had its result served in plaintext —
// while the user was billed for the garbage job. The prompt stayed sealed
// throughout, so little was disclosed; what broke is that "a sealed request is
// fail-closed" stopped being a property of the enclave and became a property of
// which route the client picked.
//
// It takes the Content-Type because an envelope has two ways in and only one of
// them is JSON: /v1/async/images/edits accepts multipart/form-data, so a
// JSON-only test called a body carrying the envelope in a form part "not sealed"
// — the same hole, one request shape over.
//
// A reason string rather than a verdict enum, so a new refusal cannot be added
// without a message, and no caller can fall through a switch into serving one.
//
// The one exception is async TEXT-TO-IMAGE, which has a profile of its own
// (async-image, SPEC §7.5): the request is opened in the enclave at submit and
// the result sealed once at completion, so the store holds only ciphertext.
// It is admitted here and opened by UnsealAsyncRequest, which refuses it if
// this broker is not a text-to-image provider. Edits stay refused: their
// endpoint is multipart and has no JSON-ified profile.
func (c *Ctrl) RefuseAsync(svcType, contentType string, reqBody []byte) string {
	// A job stores its body and forwards it later. Either would expose a tool's
	// arguments, and a tool server has no image route anyway.
	if c.Service.Type == constant.ServiceTypeTool {
		return "async requests are not served by a tool service"
	}
	switch {
	case multipartNamesE2EEPart(contentType, reqBody):
		return fmt.Sprintf("e2ee: this multipart request declares a part named %q. A sealed request is sent as JSON, and no multipart endpoint can serve one", e2eeBodyMarker)
	case isSealedJSON(reqBody) && svcType != constant.ServiceTypeTextToImage:
		return "e2ee: a sealed request can only be served on the async endpoint for image generation (/v1/async/images/generations). Send this one to the synchronous endpoint instead"
	}
	return ""
}

// MaybeUnsealRequest unseals a sealed E2EE request in-enclave and returns the
// reconstructed plaintext body to forward upstream. A request is sealed iff it
// carries a top-level "_e2ee" object (SPEC §5); any other request (including one
// that merely contains the substring "_e2ee" inside its content) is returned
// unchanged.
//
// On success for a sealed request it stashes, on the gin context, that the
// request was sealed and the client's response ephemeral key, so the response
// path seals its reply (SPEC §7). Once a request is confirmed sealed, any failure
// is returned as an error and MUST be treated as fail-closed by the caller (no
// plaintext fallback, SPEC §6) — a sealed request that cannot be opened, whose
// signer_addr is not this enclave, or whose key_id is unknown is rejected.
func (c *Ctrl) MaybeUnsealRequest(ctx *gin.Context, targetPath string, reqBody []byte) ([]byte, error) {
	// Asked FIRST, and of the Content-Type rather than the body: a multipart body
	// never parses as JSON, so every test below it would call an envelope in a
	// form part "not sealed" and forward it. See multipartNamesE2EEPart.
	contentType := ctx.Request.Header.Get("Content-Type")
	if multipartNamesE2EEPart(contentType, reqBody) {
		return nil, fmt.Errorf("multipart request must not carry a sealed envelope: a part is named %q. A sealed request is sent as JSON", e2eeBodyMarker)
	}
	// The other half of the same rule (SPEC §5.3.1), on the endpoints that now
	// accept two content types: a JSON body there MUST be a valid sealed envelope
	// or be REFUSED. It must not be forwarded as an unsealed JSON request "just in
	// case" — falling through is how "is this sealed?" stops being a question
	// anyone answers.
	//
	// Scoped to the service types that have a JSON-ified profile. Elsewhere a JSON
	// body is simply an ordinary request on a JSON endpoint.
	//
	// Keyed on the BODY's shape, not on the declared media type. Leading with
	// isJSONMediaType made the rule hold for a body LABELLED JSON rather than for
	// a JSON body: the same `{"model":…,"file_base64":…}` reached the
	// multipart-only upstream verbatim under `text/plain` or no Content-Type at
	// all, which is the fall-through the paragraph above says must not happen.
	// isSealedJSON already parses the body, so asking whether it is a JSON object
	// costs a failed unmarshal on the first byte of a multipart body (`-`).
	//
	// The asymmetry with the multipart half above is deliberate and stays: that
	// one MUST read the header, because the boundary lives there and there is no
	// other way to find the parts.
	//
	// This DOES refuse an unsealed `file_base64` JSON body, which the router's
	// OpenAPI spec documents on this endpoint — deliberately, and checked rather
	// than assumed. The broker has never implemented that shape (it forwarded the
	// JSON to an upstream that speaks only multipart), and the customer-facing
	// docs state the opposite: "this endpoint uses multipart/form-data instead of
	// a JSON body". So the refusal matches what is actually promoted and replaces
	// a silent upstream failure with a clear 400. Supporting it is small —
	// materializeSpeechRequest is profile-independent — but it is a product
	// decision, not a protocol one. See docs/design/e2ee-speech.md.
	// ORDER MATTERS, and it is not style. All four operands are pure, so `&&`
	// short-circuits left to right and the cheap ones lead: a string compare, then
	// a path suffix, and only then anything that touches the body. Put
	// isJSONObjectBody first — as this rule briefly was — and every request on
	// every service type pays a full unmarshal of its body before the service-type
	// check rules it out. Benchmarked on a 1 MiB chat body: 4.69 ms and 1,057,463 B
	// per request against 2.27 ns and zero allocations for this order, which also
	// defeats hasE2EEMarker below — a substring scan that exists precisely to keep
	// the parse off the non-sealed majority.
	if jsonIfiedServiceType(c.Service.Type) && isJSONIfiedRoute(targetPath) {
		// One parse, two answers. isSealedJSON would re-unmarshal the same bytes
		// into the same type, so asking it here doubled the work on exactly the
		// bodies that are largest — a sealed transcription carries the audio.
		if obj, isObject := jsonObjectBody(reqBody); isObject {
			if _, sealed := obj[e2eeBodyMarker]; !sealed {
				return nil, fmt.Errorf("this endpoint takes multipart/form-data, or a sealed JSON envelope carrying a top-level %q object (SPEC §5.3.1). A JSON body that is not an envelope is refused rather than forwarded", e2eeBodyMarker)
			}
		}
	}
	if !hasE2EEMarker(reqBody) {
		return reqBody, nil
	}
	if c.Service.Type == constant.ServiceTypeTool && toolMembersOverBound(reqBody) {
		// An object, refused even when its `_e2ee` is not a top-level member
		// (finding that needs a decode); only a direct caller can send one.
		return nil, fmt.Errorf("sealed tool request has more than %d top-level members; at most 16 KiB is allowed outside its ciphertext", maxToolCleartextMembers)
	}

	var env wire.Request
	if err := json.Unmarshal(reqBody, &env); err != nil {
		// Not a JSON object → cannot be a sealed envelope; forward unchanged.
		return reqBody, nil
	}
	if _, ok := env[e2eeBodyMarker]; !ok {
		// The substring matched inside content, not a real envelope; not sealed.
		return reqBody, nil
	}

	// Check the original controls before the envelope map is re-encoded.
	if c.Service.Type == "chatbot" && chatRouteFormat(targetPath) != "" {
		if err := checkSealedChatFields(reqBody, "model", "stream", "stream_options"); err != nil {
			return nil, err
		}
		if err := checkSealedChatFields(env["stream_options"], "include_usage"); err != nil {
			return nil, err
		}
	}

	// Confirmed sealed from here on: fail-closed on any error.
	e2ee, err := c.checkSealedEnvelope(env)
	if err != nil {
		return nil, err
	}

	// Everything the receiver is responsible for now runs inside
	// wire.OpenRequestFor below, or wire.OpenRequestForWithBinding on the tool
	// profile (SPEC §12): the sealed set covers this profile's
	// payload, and the pinned cleartext field is present, correctly valued, not
	// sealed away and not declared unbound. Resolve the profile here — the
	// protocol package cannot know which endpoint this broker serves.
	surface := apiFormatForPath(ctx.Request.URL.Path)
	profile, sealable := profileForRequest(c.Service.Type, surface)
	if !sealable {
		return nil, fmt.Errorf("sealed requests are not supported for service type %q on the %q API surface", c.Service.Type, surface)
	}
	// The speech profile is also scoped to its ROUTE, not just its service type.
	// Profile resolution is otherwise route-blind: it answers from the service
	// type alone, so before this check a sealed envelope POSTed to a free route
	// on a speech provider — /signature/{chatID}, /attestation/report — was
	// opened, materialized into multipart, and answered in the clear. Measured:
	// the body came back as a 499-byte multipart form with the context marked
	// sealed, on a route that serves no inference at all.
	//
	// Scoped to speech because this PR is what made that reachable: before it,
	// this arm returned ("", false) for the service type and the envelope was
	// refused. ProfileImage is route-blind in the same way and predates this
	// change: measured on a text-to-image provider, a sealed image envelope is
	// opened on every route including the free ones, with the sealed prompt
	// restored and the context marked sealed. Widening the rule wants a
	// per-profile route set rather than a second profile-specific `&&`, so it is
	// tracked as #734 rather than smuggled in here.
	if profile == wire.ProfileSpeech && !isJSONIfiedRoute(targetPath) {
		return nil, fmt.Errorf("a sealed %s request is only accepted on %s, not %q (SPEC §5.3)", profile, speechTranscriptionRoute, ctx.Request.URL.Path)
	}
	// Same for embedding: opened on any other route (/attestation/report,
	// /signature/{id}), the plaintext `input` would land in a body whose response
	// is never sealed. #734's per-profile route set should replace both checks.
	if profile == wire.ProfileEmbedding && targetPath != embeddingRoute {
		return nil, fmt.Errorf("a sealed %s request is only accepted on %s, not %q (SPEC §7.4)", profile, embeddingRoute, ctx.Request.URL.Path)
	}
	// And decisions, for the same reason (SPEC §7.7).
	if profile == wire.ProfileDecisions && targetPath != decisionsRoute {
		return nil, fmt.Errorf("a sealed %s request is only accepted on %s, not %q (SPEC §7.7)", profile, decisionsRoute, ctx.Request.URL.Path)
	}
	// And tool (SPEC §7.8).
	if profile == wire.ProfileTool && targetPath != toolRoute {
		// The path is not echoed: the caller chose it, at up to a megabyte.
		return nil, fmt.Errorf("a sealed %s request is only accepted on %s (SPEC §7.8)", profile, toolRoute)
	}

	reconstructed, clientEphPub, reqBindHash, err := c.openSealedEnvelope(profile, env, e2ee)
	if err != nil {
		return nil, err
	}
	// The response binding (SPEC §7.6): `_bind` is protocol metadata, not a model
	// parameter, so it comes out before the request is re-encoded or materialized
	// for the upstream, and the response is sealed with it.
	respBind, reconstructed, err := wire.TakeResponseBind(profile, reconstructed)
	if err != nil {
		return nil, fmt.Errorf("take the response binding: %w", err)
	}

	plaintext, err := json.Marshal(reconstructed)
	if err != nil {
		return nil, fmt.Errorf("re-encode unsealed request: %w", err)
	}

	// SPEC §5.3: a JSON-ified profile's upstream speaks only multipart, so the
	// request is materialized back here — inside the enclave, after the AAD has
	// been verified over the JSON form.
	//
	// The Content-Type has to move with the body. Everything downstream (form
	// parsing for the billed duration, the upstream request itself) reads the
	// boundary out of the header, so forwarding a multipart body under the
	// envelope's `application/json` would hand the upstream a body it cannot
	// parse. Content-Length too: the sealed envelope's length describes bytes that
	// no longer exist.
	forward := plaintext
	if profile == wire.ProfileSpeech {
		materialized, contentType, merr := materializeSpeechRequest(reconstructed)
		if merr != nil {
			return nil, fmt.Errorf("materialize the unsealed speech request: %w", merr)
		}
		ctx.Request.Header.Set("Content-Type", contentType)
		ctx.Request.Header.Set("Content-Length", strconv.Itoa(len(materialized)))
		ctx.Request.ContentLength = int64(len(materialized))
		forward = materialized
	}

	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, profile)
	ctx.Set(CtxKeyE2EEClientEphPub, clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, reqBindHash)
	if respBind != nil {
		ctx.Set(CtxKeyE2EERespBind, respBind)
	}
	if c.Service.Type == constant.ServiceTypeTool {
		// Nothing the caller chose: a tool service reads no sealed_fields before
		// the bound (checkSealedEnvelope), and accepts its key_id in any
		// spelling that decodes to the current key, CR/LF included.
		c.logger.Debugf("E2EE: unsealed tool request (key_id=%s, bound=%t)", base64.RawURLEncoding.EncodeToString(c.teeService.KeyID), respBind != nil)
		return forward, nil
	}
	c.logger.Debugf("E2EE: unsealed request (sealed_fields=%v, key_id=%s, bound=%t)", e2ee.SealedFields, e2ee.KeyID, respBind != nil)
	return forward, nil
}

// checkSealedChatFields runs only after wire.Request has validated the JSON.
// Inspect direct member names without retaining their values or copying the
// options object. Nested objects have their own independent field names.
func checkSealedChatFields(body []byte, controls ...string) error {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		return nil
	}
	depth, seen := 0, 0
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case '"':
			start := i + 1
			for i++; body[i] != '"'; i++ {
				if body[i] == '\\' {
					i++
				}
			}
			if depth != 1 || !bytes.HasPrefix(bytes.TrimLeft(body[i+1:], " \t\r\n"), []byte(":")) {
				continue
			}
			key := body[start:i]
			// Each control character takes at most six bytes as a Unicode escape.
			var buf [6 * len("stream_options")]byte
			if len(key) > len(buf) {
				continue
			}
			if bytes.IndexByte(key, '\\') >= 0 {
				key = sealedControlName(key, buf[:0])
			}
			for j, name := range controls {
				if !bytes.EqualFold(key, []byte(name)) {
					continue
				}
				if !bytes.Equal(key, []byte(name)) {
					return errors.NewBadRequest("expected lowercase chat control %s", name)
				}
				if seen&(1<<j) != 0 {
					if name == "include_usage" {
						return errors.NewBadRequest("repeated include_usage")
					}
					return errors.NewBadRequest("invalid or repeated chat controls")
				}
				seen |= 1 << j
			}
		}
	}
	return nil
}

// Only Unicode escapes can spell a character in a control name. JSON syntax
// and escape lengths have already been checked by the envelope decoder.
func sealedControlName(key, dst []byte) []byte {
	for len(key) > 0 {
		if key[0] != '\\' {
			dst = append(dst, key[0])
			key = key[1:]
			continue
		}
		if key[1] != 'u' {
			return nil
		}
		code, err := strconv.ParseUint(string(key[2:6]), 16, 16)
		if err != nil {
			return nil
		}
		dst = utf8.AppendRune(dst, rune(code))
		key = key[6:]
	}
	return dst
}

// checkSealedEnvelope runs the receiver checks that need no profile, on a body
// already confirmed to be an envelope: the enclave has an enc key, the `_e2ee`
// object parses, it selects this enclave's current key, and it is pinned to this
// enclave. Shared by the synchronous proxy (MaybeUnsealRequest) and the async
// submit (UnsealAsyncRequest), so the two cannot disagree about what an
// openable envelope is. A key_id mismatch wraps ErrE2EEKeyMismatch (→ 409); a
// missing enc key is ErrE2EEKeyUnavailable (→ 503 on a tool service). On a tool
// service a malformed key_id is a plain error (→ 400), and no error quotes the
// caller's envelope as sent: this runs before the protocol bounds its
// cleartext. The one exception is the 409, which names the stale key_id
// re-encoded from its 8 decoded bytes (11 characters).
//
// For the same reason a tool service decodes only key_id, signer_addr and
// client_eph_pub here (toolEnvelopeHead), and the returned E2EE carries only
// those: decoding all of `_e2ee` before the bound let a sealed_fields of
// millions of "" cost some 33x the body. OpenRequestFor decodes the rest once
// its 16 KiB bound has passed.
func (c *Ctrl) checkSealedEnvelope(env wire.Request) (wire.E2EE, error) {
	if len(c.teeService.EncPrivateKey) == 0 {
		return wire.E2EE{}, ErrE2EEKeyUnavailable
	}
	var e2ee wire.E2EE
	if c.Service.Type == constant.ServiceTypeTool {
		var head toolEnvelopeHead
		// The decoder's error can quote a value as sent (a number literal, say).
		if json.Unmarshal(env[e2eeBodyMarker], &head) != nil {
			return wire.E2EE{}, fmt.Errorf("sealed request has a malformed %q envelope", e2eeBodyMarker)
		}
		e2ee = wire.E2EE{KeyID: head.KeyID, SignerAddr: head.SignerAddr, ClientEphPub: head.ClientEphPub}
	} else {
		var err error
		if e2ee, err = env.E2EE(); err != nil {
			return wire.E2EE{}, fmt.Errorf("sealed request has a malformed %q envelope: %w", e2eeBodyMarker, err)
		}
	}

	// Select the enc key by key_id (SPEC §6). The broker holds a single current
	// enc key; a mismatch means the client sealed to a rotated/foreign key we
	// cannot open, so reject with a clear error rather than a raw HPKE failure.
	if err := c.verifyEncKeyID(e2ee.KeyID); err != nil {
		return wire.E2EE{}, err
	}

	// Enforce provider pinning (SPEC §5/§6): the enclave rejects a request pinned
	// to a different provider. The pin is the provider's TEE signer address
	// (renamed provider_id → signer_addr upstream in 0g-pc-e2ee #17; same value).
	// OpenRequest deliberately does not check this — the broker knows its own identity.
	if !strings.EqualFold(e2ee.SignerAddr, c.teeService.Address.Hex()) {
		if c.Service.Type == constant.ServiceTypeTool {
			return wire.E2EE{}, fmt.Errorf("sealed request signer_addr does not match this enclave (%s)", c.teeService.Address.Hex())
		}
		return wire.E2EE{}, fmt.Errorf("sealed request signer_addr %q does not match this enclave", e2ee.SignerAddr)
	}
	return e2ee, nil
}

// maxToolCleartextMembers is the protocol's bound on the top-level members of a
// tool message (wire.CheckToolMembers), named in the refusal.
const maxToolCleartextMembers = 16 << 10

// toolMembersOverBound reports whether body is a JSON object with more
// top-level members than the protocol allows a tool message, counted as sent
// and without decoding it (wire.CheckToolMembers, SPEC §7.8). Decoding
// millions of tiny members into a map first cost some 19x the body. A body
// that is not a valid JSON object is not over the bound: it is no envelope,
// and the decoder after this check returns it unsealed (encryption_required).
//
// CheckToolMembers counts and then validates the JSON, so a body under the
// bound is read twice more before it is decoded.
func toolMembersOverBound(body []byte) bool {
	err := wire.CheckToolMembers(body)
	// CheckToolMembers stops counting at the bound before it validates, so a
	// body over it may still be invalid JSON.
	return err != nil && !errors.Is(err, wire.ErrNotJSONObject) && json.Valid(body)
}

// toolEnvelopeHead is the part of a tool request's `_e2ee` the broker reads
// before the protocol bounds the cleartext. The decoder skips every other
// member without building it.
type toolEnvelopeHead struct {
	KeyID        string `json:"key_id"`
	SignerAddr   string `json:"signer_addr"`
	ClientEphPub string `json:"client_eph_pub"`
}

// openSealedEnvelope opens an envelope that passed checkSealedEnvelope under
// profile, returning the reconstructed request, the client's response key, and
// the §8 request binding hash. Shared by the sync and async entry points.
func (c *Ctrl) openSealedEnvelope(profile wire.Profile, env wire.Request, e2ee wire.E2EE) (wire.Request, pccrypto.PublicKey, [32]byte, error) {
	var reqBindHash [32]byte
	// Extract the client's response ephemeral key before opening, so the response
	// path can seal even though the field lives in the (now consumed) envelope.
	// Validate its length here, BEFORE the request is forwarded upstream: an
	// invalid key only breaks response sealing, which happens after inference has
	// already run — so a malformed key would otherwise buy free (unbilled) compute
	// and fail closed only at seal time. Reject it fail-closed pre-inference.
	clientEphPub, err := base64.RawURLEncoding.DecodeString(e2ee.ClientEphPub)
	if err != nil {
		return nil, nil, reqBindHash, fmt.Errorf("sealed request has invalid client_eph_pub: %w", err)
	}
	if len(clientEphPub) != clientEphPubLen {
		return nil, nil, reqBindHash, fmt.Errorf("sealed request client_eph_pub must be %d bytes (X25519), got %d", clientEphPubLen, len(clientEphPub))
	}
	// Length alone is not enough: a 32-byte value can still be a low-order/invalid
	// X25519 point that only fails at response-seal time (post-inference), which
	// would buy free unbilled compute. Probe HPKE setup now — fail closed here,
	// before forwarding upstream. The probe sealer is discarded; the response path
	// creates its own.
	if _, err := wire.NewResponseSealer(pccrypto.PublicKey(clientEphPub)); err != nil {
		return nil, nil, reqBindHash, fmt.Errorf("sealed request client_eph_pub is not a usable X25519 key: %w", err)
	}

	// §8 request binding: hash the on-wire aad‖ciphertext of the sealed request
	// NOW, while we still hold the envelope. The proxy replaces reqBody with the
	// reconstructed plaintext before forwarding upstream, so the response-signing
	// path (which runs post-inference) can no longer see these bytes. Stash the
	// 32-byte binding so signChatE2EE can combine it with the response hash.
	//
	// The hash canonicalizes the AAD with no size limit of its own, in time that
	// grows faster than linearly with an object's members. On the tool profile it
	// runs only once the open's size-bounded checks have passed (SPEC §7.8,
	// "Cleartext is bounded"), so a caller cannot make the enclave canonicalize
	// cleartext over the bound. There the open returns the hash itself, from the
	// AAD and ciphertext it has already decoded (wire.OpenRequestForWithBinding),
	// equal to FrameBindingHash(env); hashing the envelope apart decoded it all a
	// second time, at some 2.75x the body.
	if profile == wire.ProfileTool {
		reconstructed, reqBindHash, err := wire.OpenRequestForWithBinding(profile, c.teeService.EncPrivateKey, env)
		if err != nil {
			return nil, nil, reqBindHash, fmt.Errorf("unseal request: %w", err)
		}
		return reconstructed, pccrypto.PublicKey(clientEphPub), reqBindHash, nil
	}
	if reqBindHash, err = proof.FrameBindingHash(env); err != nil {
		return nil, nil, reqBindHash, fmt.Errorf("compute e2ee request binding: %w", err)
	}

	// Open (verifies v/kem_id, recomputes AAD, HPKE-Open fail-closed, checks
	// decrypted keys == sealed_fields with no cleartext collision, and reconstructs
	// the original request = cleartext ∪ decrypted). SPEC §6.
	reconstructed, err := wire.OpenRequestFor(profile, c.teeService.EncPrivateKey, env)
	if err != nil {
		return nil, nil, reqBindHash, fmt.Errorf("unseal request: %w", err)
	}
	return reconstructed, pccrypto.PublicKey(clientEphPub), reqBindHash, nil
}

// profileForRequest maps the endpoint this broker serves — service type AND the
// API surface the request arrived on — to the wire profile whose rules apply to a
// sealed request on it. sealable=false means "no sealed request is acceptable
// here".
//
// The SURFACE is half the key, not decoration. One chatbot service answers on two
// of them: /v1/chat/completions (OpenAI) and /v1/messages (Anthropic), whose
// payload and response shapes differ (a top-level `system` prompt; response
// frames typed by `type`, SPEC §7.2). Keyed on the service type alone,
// an Anthropic sealed request resolved to ProfileChat, which sealed an injected
// empty `choices` while the real `content`/`delta` rode in the clear — no error
// anywhere, since the wire format is identical and the frames look plausible.
//
// The mapping is an ALLOWLIST, and deliberately so. Everything absent either has
// no envelope format yet (the multipart service types — their request is
// multipart/form-data, which cannot be an envelope, so a JSON envelope arriving
// on one would unseal into a body the upstream cannot consume) or has simply not
// been specified (video-generation, and whatever service type is added next). A
// default arm that guessed ProfileChat for those would apply the wrong rule to a
// request shape nobody has analyzed — and would do it silently for a service type
// that does not exist yet. Refusing is the honest answer, and it is what SPEC §1
// requires.
//
// That allowlist discipline extends to the SURFACE, so an UNRECOGNIZED one
// (apiFormatForPath's "") is refused on the chatbot arm rather than read as
// chat's own case. It is the likelier of the two mistakes: adding a chat route
// means adding an entry to constant.TargetRoute, and teaching apiFormatForPath
// about it is a SEPARATE edit that nothing forces — so a new surface that
// resolved "" to ProfileChat would apply chat's rules to an unanalyzed request
// shape, silently, which is the exact bug the surface key was added to fix.
// Refusing costs nothing today: every chatbot route in TargetRoute (/messages,
// /v1/messages, /chat/completions) is matched by apiFormatForPath, and an
// unsealed request never reaches here at all — the profile is resolved only
// after the envelope is confirmed.
//
// The image and multipart endpoints are not chat surfaces, so the surface is
// whatever their path happened to be and only the chatbot arm consults it.
func profileForRequest(svcType, surface string) (p wire.Profile, sealable bool) {
	switch svcType {
	case constant.ServiceTypeChatbot:
		switch surface {
		case config.APIFormatAnthropic:
			return wire.ProfileAnthropic, true
		case config.APIFormatOpenAI:
			return wire.ProfileChat, true
		default:
			return "", false
		}
	case constant.ServiceTypeTextToImage:
		return wire.ProfileImage, true
	case constant.ServiceTypeSpeechToText:
		// The first JSON-ified profile (SPEC §5.3): the client seals a JSON object
		// and the enclave materializes multipart for the upstream. Nothing about
		// the envelope or the crypto is multipart-aware — see
		// materializeSpeechRequest.
		return wire.ProfileSpeech, true
	case constant.ServiceTypeEmbedding:
		// SPEC §7.4. Resolution here is route-blind, like every arm; the route is
		// scoped to /embeddings in MaybeUnsealRequest, next to speech's check.
		return wire.ProfileEmbedding, true
	case constant.ServiceTypeDecisions:
		// SPEC §7.7. Scoped to /decisions in MaybeUnsealRequest, as embedding is.
		return wire.ProfileDecisions, true
	case constant.ServiceTypeTool:
		// SPEC §7.8. Scoped to /tools/run in MaybeUnsealRequest, as embedding is.
		return wire.ProfileTool, true
	default:
		return "", false
	}
}

// verifyEncKeyID checks that a request's key_id (base64url) selects this
// enclave's current enc key (SPEC §4.3/§6). A mismatch returns an error wrapping
// ErrE2EEKeyMismatch (→ retriable 409). The current key_id is included as a
// NON-authoritative hint (a public hash, not the key material and not a trust
// source): the client must re-fetch and verify the enc key, not trust this value.
//
// On a tool service a key_id that is not 8 bytes of base64url is refused as
// malformed, a plain error the proxy answers 400, not as a mismatch.
func (c *Ctrl) verifyEncKeyID(b64KeyID string) error {
	// On a tool service a key_id that is no key id at all is a malformed request
	// (SPEC §7.8 refuses it as unanswerable), not a stale key: answering it with
	// the 409 would have the gateway re-seal to a key that was never the issue.
	// It is compared as the bytes it decodes to, as the protocol reads it, and the
	// 409 names it in its canonical 11 characters, whatever the caller sent.
	want := base64.RawURLEncoding.EncodeToString(c.teeService.KeyID)
	if c.Service.Type == constant.ServiceTypeTool {
		raw, err := base64.RawURLEncoding.DecodeString(b64KeyID)
		if err != nil || len(raw) != keyIDLen {
			return fmt.Errorf("sealed request key_id is not a key id (%d bytes, base64url)", keyIDLen)
		}
		if !bytes.Equal(raw, c.teeService.KeyID) {
			return fmt.Errorf("%w: sealed request key_id %q is not the enclave's current enc key (current %q); re-fetch the enc key and re-seal", ErrE2EEKeyMismatch, base64.RawURLEncoding.EncodeToString(raw), want)
		}
		return nil
	}
	if b64KeyID != want {
		return fmt.Errorf("%w: sealed request key_id %q is not the enclave's current enc key (current %q); re-fetch the enc key and re-seal", ErrE2EEKeyMismatch, b64KeyID, want)
	}
	return nil
}

// keyIDLen is the length of an enc key id (SPEC §4.3).
const keyIDLen = 8

// e2eeSealedRequest reports whether the current request was unsealed (so the
// response must be sealed), returning the client's response ephemeral key.
func e2eeSealedRequest(ctx *gin.Context) (pccrypto.PublicKey, bool) {
	sealed, _ := ctx.Get(CtxKeyE2EESealed)
	if b, ok := sealed.(bool); !ok || !b {
		return nil, false
	}
	v, ok := ctx.Get(CtxKeyE2EEClientEphPub)
	if !ok {
		return nil, false
	}
	pub, ok := v.(pccrypto.PublicKey)
	if !ok || len(pub) == 0 {
		return nil, false
	}
	return pub, true
}

// e2eeReqBindHash returns the §8 request binding hash (sha256 of the sealed
// request's aad‖ciphertext) captured at unseal time, used as the request half of
// the E2EE response signature.
func e2eeReqBindHash(ctx *gin.Context) ([32]byte, bool) {
	v, ok := ctx.Get(CtxKeyE2EEReqBindHash)
	if !ok {
		return [32]byte{}, false
	}
	h, ok := v.([32]byte)
	return h, ok
}

// e2eeRespBind returns the response-binding value the sealed request carried
// (SPEC §7.6), or nil when it carried none.
func e2eeRespBind(ctx *gin.Context) []byte {
	v, ok := ctx.Get(CtxKeyE2EERespBind)
	if !ok {
		return nil
	}
	b, _ := v.([]byte)
	return b
}

// newE2EEResponseSealer sets up the response context for a sealed request: in
// mode_psk keyed by the request's binding when it carried one (SPEC §7.6), in
// base mode otherwise. Every response sealer goes through here, so no path can
// answer a bound request in base mode — which the client would refuse anyway,
// but only after the upstream call was paid for.
func newE2EEResponseSealer(ctx *gin.Context, profile wire.Profile, ephPub pccrypto.PublicKey) (*wire.ResponseSealer, error) {
	if bind := e2eeRespBind(ctx); bind != nil {
		return wire.NewBoundResponseSealerFor(profile, ephPub, bind, responseUnboundFields(profile)...)
	}
	return wire.NewResponseSealerFor(profile, ephPub, responseUnboundFields(profile)...)
}

// e2eeProfile returns the wire profile the request was opened under, stashed at
// unseal time. Its absence on a sealed request means the response path ran
// without a prior unseal, which the seal paths treat as fail-closed rather than
// picking a profile of their own.
func e2eeProfile(ctx *gin.Context) (wire.Profile, bool) {
	v, ok := ctx.Get(CtxKeyE2EEProfile)
	if !ok {
		return "", false
	}
	p, ok := v.(wire.Profile)
	return p, ok && p != ""
}

// maybeSealNonStreamResponse seals a non-streaming response (SPEC §7) under the
// profile the request was opened with, when the request was sealed; otherwise it
// returns body unchanged with sealed=false. Fail-closed: when the request was
// sealed but sealing fails, it returns an error and the caller MUST NOT forward
// the plaintext body.
//
// The profile comes from the context rather than the call site. It implies the
// sealed-field list AND the profile-specific checks the sealer runs on the frame
// — for image, that it carries the cleartext `usage.output_images` the router
// bills on (§7.1) — so passing the list alone let the image path seal through the
// chat profile, which knows of no such requirement. A profile CONSTANT at the
// call site fixed that but had the same shape of flaw one level up: the chatbot
// handler serves both /v1/chat/completions and /v1/messages, so its `ProfileChat`
// literal was wrong for every sealed Anthropic request. Reading what the request
// was actually opened under is the only version of this that cannot drift.
func (c *Ctrl) maybeSealNonStreamResponse(ctx *gin.Context, body []byte) (out []byte, sealed bool, respBindHash [32]byte, err error) {
	ephPub, isSealed := e2eeSealedRequest(ctx)
	if !isSealed {
		return body, false, respBindHash, nil
	}
	profile, ok := e2eeProfile(ctx)
	if !ok {
		return nil, true, respBindHash, fmt.Errorf("seal response: the request's e2ee profile is missing from the context")
	}
	var resp wire.Response
	// A literal JSON `null` unmarshals into a nil map WITHOUT error;
	// ensureSealedFieldsPresent would then panic writing to it. Reject any
	// non-object body fail-closed.
	if uerr := json.Unmarshal(body, &resp); uerr != nil || resp == nil {
		return nil, true, respBindHash, fmt.Errorf("seal response: body is not a JSON object")
	}
	// Through the SAME preparation the streaming path uses, not a local copy of
	// it: resolved against the RESPONSE rather than the profile alone (a
	// frame-typed profile answers per frame shape, §7.2), plus the placeholders a
	// frame may legitimately omit and the failure-report rule. This path had its
	// own inlined pair of those first two steps, so when the third arrived it
	// applied to streams only and a non-streaming chat/image response with a
	// top-level `error` still shipped the message in its cleartext half — the
	// exact drift a shared step exists to prevent.
	sealedFields, err := prepareFrameForSealing(profile, resp)
	if err != nil {
		return nil, true, respBindHash, fmt.Errorf("seal response: %w", err)
	}
	// Declare the profile's unbound fields (model + x_0g_trace, or x_0g_trace alone
	// for tool) so the router may rewrite/inject them downstream (SPEC §5.2).
	rs, err := newE2EEResponseSealer(ctx, profile, ephPub)
	if err != nil {
		return nil, true, respBindHash, fmt.Errorf("seal response: %w", err)
	}
	frame, err := rs.SealFrame(resp, sealedFields, true)
	if err != nil {
		return nil, true, respBindHash, fmt.Errorf("seal response: %w", err)
	}
	// §8 response binding over the exact sealed frame the client receives.
	respBindHash, err = proof.FrameBindingHash(frame)
	if err != nil {
		return nil, true, respBindHash, fmt.Errorf("seal response binding: %w", err)
	}
	out, err = json.Marshal(frame)
	if err != nil {
		return nil, true, respBindHash, fmt.Errorf("encode sealed response: %w", err)
	}
	return out, true, respBindHash, nil
}

// responseFrameSealer seals a sequence of streaming SSE frames under one HPKE
// response context (SPEC §7). Frames are sealed in order; the client opens them
// in the same order.
type responseFrameSealer struct {
	sealer *wire.ResponseSealer
	binder *proof.StreamBinder
	// profile is the one the REQUEST was opened under (read off the context, not
	// re-derived), so the stream cannot be sealed under rules that were never
	// applied to the request. What each frame must seal is then resolved from the
	// frame: a frame-typed profile (Anthropic, §7.2) answers per event shape, and
	// holding one set for the whole stream is exactly the mistake — it would seal
	// nothing on every content frame.
	profile wire.Profile
	// synthFinal is what this profile's stream is CAPPED with when an upstream
	// drops off without sending a terminal event of its own. Zero for a
	// single-shape profile, whose synthetic final frame carries only empty
	// placeholders.
	//
	// It is deliberately NOT how a terminal frame is RECOGNIZED: which shapes end
	// a stream is the profile's business (Anthropic has two — a completed turn
	// ends with `message_stop`, a failed one with `error` and no `message_stop`),
	// so that question goes to wire.IsTerminalResponseFrame. Capping and
	// recognizing coincide for a normal turn and diverge for a failed one, which
	// is why they are separate.
	synthFinal   wire.Response
	emittedFinal bool
	frameCount   int
	// droppedAfterFinal counts the frames refused by handleFrameAfterFinal's drop
	// branch. Only the first is logged as it happens; the total is reported once,
	// so a chatty upstream cannot turn one stream into unbounded log volume.
	droppedAfterFinal int
	// logger reports what was dropped: a frame this broker declines to seal but
	// does not fail the request over leaves no other trace, since the client sees
	// a complete stream either way.
	logger log.Logger
}

// newResponseFrameSealer returns a per-stream frame sealer when the request was
// sealed, or (nil, nil) when it was not (the caller then forwards plaintext).
func (c *Ctrl) newResponseFrameSealer(ctx *gin.Context) (*responseFrameSealer, error) {
	ephPub, sealed := e2eeSealedRequest(ctx)
	if !sealed {
		return nil, nil
	}
	// The profile the REQUEST was opened under, so the stream cannot be sealed
	// under rules that were never applied to the request.
	profile, ok := e2eeProfile(ctx)
	if !ok {
		return nil, fmt.Errorf("e2ee stream: the request's e2ee profile is missing from the context")
	}
	// Declare model + x_0g_trace unbound on every frame so the router may
	// rewrite/inject them into the sealed stream downstream (SPEC §5.2). The whole
	// stream shares one context, so the unbound set is fixed once here.
	s, err := newE2EEResponseSealer(ctx, profile, ephPub)
	if err != nil {
		return nil, fmt.Errorf("set up response sealer: %w", err)
	}
	// Seed the §8 streaming binding with the request hash captured at unseal time.
	// Its absence means the response path ran without a prior unseal — fail closed
	// rather than sign a stream bound to a zero request hash.
	reqBindHash, ok := e2eeReqBindHash(ctx)
	if !ok {
		return nil, fmt.Errorf("e2ee stream: request binding hash missing from context")
	}
	// Prove now that the frame this stream would be CAPPED with is one the profile
	// can actually SEAL — by sealing it, through a throwaway HPKE context whose
	// output is discarded. The check is here rather than at EOF because EOF is the
	// one moment a failure cannot be reported: the caller can no longer answer the
	// request, so a profile whose synthetic frame does not seal would leave the
	// client a stream with no final frame, a truncation it rejects wholesale (§7).
	// Refusing at setup makes that a failed request instead, with the profile
	// named and the profile's own reason attached.
	//
	// A DRY SEAL rather than resolving the sealed set, because resolving proves
	// much less than it appears to: SealFrame also requires every declared field
	// to be present and, on a final frame, runs the profile's cleartext checks.
	// The image profile passed the resolve-only probe and then failed at EOF with
	// "sealed image response must carry cleartext usage.output_images" — its §7.1
	// requirement, which a synthesized placeholder cannot satisfy. That is the
	// honest answer for it (an image stream has no legal way to be capped), and it
	// is unreachable today since only the chatbot path streams; the point is that
	// the check now establishes the property it claims instead of a weaker one.
	synthFinal := synthFinalFrameFor(profile)
	if err := dryRunSealFinalFrame(profile, ephPub, synthFinal); err != nil {
		return nil, fmt.Errorf("e2ee stream: profile %q cannot seal the synthetic terminal frame that would cap a truncated stream: %w", profile, err)
	}
	return &responseFrameSealer{
		sealer:     s,
		binder:     proof.NewStreamBinderFromReqHash(reqBindHash),
		profile:    profile,
		synthFinal: synthFinal,
		logger:     c.logger,
	}, nil
}

// dryRunSealFinalFrame seals a copy of frame as a FINAL frame through a
// throwaway HPKE context and throws the result away, reporting only whether the
// profile accepted it. It exists so newResponseFrameSealer can establish that
// the frame it would cap a truncated stream with is actually sealable, which is
// strictly more than resolving its sealed set: SealFrame also demands every
// declared field be present and runs the profile's final-frame cleartext checks.
//
// The context is discarded rather than reused for the real stream: a sealer's
// sequence numbers and its §8 binding must cover exactly the frames the client
// receives, and this frame is never sent.
func dryRunSealFinalFrame(profile wire.Profile, clientEphPub pccrypto.PublicKey, frame wire.Response) error {
	probe, err := wire.NewResponseSealerFor(profile, clientEphPub, responseUnboundFields(profile)...)
	if err != nil {
		return err
	}
	dry := wire.Response{}
	for k, v := range frame {
		dry[k] = v
	}
	sealedFields, err := prepareFrameForSealing(profile, dry)
	if err != nil {
		return err
	}
	_, err = probe.SealFrame(dry, sealedFields, true)
	return err
}

// prepareFrameForSealing resolves what this frame must seal and fills in the
// placeholders a frame of this profile may legitimately omit, returning the
// sealed set to hand SealFrame. Shared by the real seal path and the dry run, so
// the dry run cannot drift from what it is meant to predict.
//
// It also SEALS A FAILURE REPORT the profile's own set does not name. `error` is
// content on either surface — an upstream error message can quote the request
// that produced it — but only the Anthropic taxonomy says so: chat's sealed set
// is ["choices"] whatever the frame holds, so an OpenAI-style `{"error": …}`
// chunk mid-stream had its message ride in the frame's cleartext half, reaching
// every intermediary on an otherwise sealed turn. Adding it is legal (a sealed
// SUPERSET is permitted; only the profile's required set is mandated) and it
// opens on a conforming client, verified end to end.
//
// Only for a profile with no discriminator, because a frame-typed one already
// governs the field and disagrees about where it belongs: its `error` shape
// seals `error` itself, and carrying it on any other shape is refused outright
// ("it is generated content under some frame shape, so a frame may carry it only
// by sealing it") — while adding it to a shape that seals nothing is refused
// too ("must seal nothing"). So there the taxonomy is both sufficient and the
// only correct answer.
//
// Its reach ends at the response body: nothing here runs when the upstream
// returns a NON-200, because ProcessHTTPRequest hands that to handleServiceError
// and returns before any charging handler. Such a body reaches the client in the
// clear on a sealed turn — the same content class this rule seals, on a path
// where the taxonomy has nothing to say (an upstream 500 body is not a frame of
// any profile), so closing it needs a wire shape for an HTTP-level failure
// rather than an improvised seal here. Boundary documented in
// docs/design/e2ee.md ("An upstream HTTP error body is NOT sealed").
func prepareFrameForSealing(profile wire.Profile, frame wire.Response) ([]string, error) {
	sealedFields, err := wire.ResponseSealedFieldsForFrame(profile, frame)
	if err != nil {
		return nil, err
	}
	if !profileHasFrameDiscriminator(profile) {
		if v, ok := frame[failureField]; ok && !isEmptyJSONValue(v) && !slices.Contains(sealedFields, failureField) {
			sealedFields = append(slices.Clone(sealedFields), failureField)
		}
	}
	ensureSealedFieldsPresent(profile, frame, sealedFields)
	return sealedFields, nil
}

// profileHasFrameDiscriminator reports whether this profile's response frames
// name their own shape in a cleartext field the wire package validates — which
// is what makes an `event:` line derivable from a frame, and what makes the
// derived value trustworthy (ResponseSealedFieldsForFrame refuses a shape outside
// the taxonomy, so the value can only be one of a fixed set of identifiers).
//
// It sits beside synthFinalFrameFor because it is the same kind of per-profile
// fact — what this profile's SSE stream looks like — and, like it, is a serving
// question the wire package does not expose an answer to. Both are the reason a
// frame-typed profile added without touching this file is refused at stream
// setup rather than served wrongly.
func profileHasFrameDiscriminator(p wire.Profile) bool {
	return p == wire.ProfileAnthropic
}

// synthFinalFrameFor returns the plaintext frame to cap a truncated stream of
// this profile with, or nil for a profile whose streams have no such event.
//
// It answers with the FRAME only, no event name beside it: sealFrame derives the
// SSE `event:` line from whatever frame it is sealing, reading the frame's own
// bound discriminator, so a synthesized event is announced exactly like a
// forwarded one and the name is not a second per-profile literal anywhere.
//
// Anthropic's stream ends with a `message_stop` event rather than a `[DONE]`
// sentinel, and that event is a legal frame of the profile — it seals nothing
// (§7.2) — so it is what an upstream that dropped off should have sent, and what
// this broker sends in its place. A chat stream has no equivalent event: its
// final frame is a placeholder with empty content, so it gets the zero value.
//
// A stream that failed partway ends with `error`, which is terminal too — but a
// broker never SYNTHESIZES one: it has no error to report, only a truncation,
// and inventing an `error` frame would attribute a failure to the model that the
// model did not produce.
//
// The capped turn is INCOMPLETE, deliberately visibly so. Anthropic's grammar
// ends a turn `content_block_stop` → `message_delta` (which carries `stop_reason`
// and `usage.output_tokens`) → `message_stop`, and a stream truncated
// mid-`content_block_delta` skips the first two: an SDK accumulating it gets a
// message with `stop_reason: null`, and the router sees no output-token count.
// Filling that gap with a synthesized `message_delta` would mean inventing both
// values — and §8 signs whatever is sent, so the broker would be attesting
// numbers the model never produced. A null `stop_reason` is the honest signal
// that the turn did not complete.
//
// This is the one per-profile literal left in this file, and the profile that
// needs it is the only one that can supply it: the wire package owns which
// shapes END a stream, but "which event should a broker invent when the upstream
// sent none" is a serving decision, not a wire rule (an enclave could
// legitimately choose to fail the request instead). A frame-typed profile added
// without an entry here therefore does not degrade quietly:
// newResponseFrameSealer proves the entry can be sealed before the first frame
// goes out, so the stream is refused up front rather than truncated at EOF.
func synthFinalFrameFor(p wire.Profile) wire.Response {
	if p == wire.ProfileAnthropic {
		return wire.Response{anthropicFrameType: json.RawMessage(`"` + anthropicMessageStop + `"`)}
	}
	return nil
}

// sealSSELine transforms one already-sanitized SSE line into its sealed form
// (SPEC §7). A "data: {json}" chunk is sealed as a NON-final frame, except an
// event a frame-typed profile defines as TERMINAL (for Anthropic `message_stop`
// closing a completed turn, or `error` closing a failed one), which is sealed AS
// the final frame — it is last by definition, so nothing synthetic follows it.
//
// For a chat stream, which has no such event, exactly one final frame is emitted
// synthetically at stream end — before a "data: [DONE]" sentinel here, or on EOF
// by the caller via finalFrameLine. Deriving `final` from per-frame usage is
// deliberately avoided: some upstreams emit empty "usage":{} mid-stream, and vLLM
// continuous_usage_stats puts usage on every chunk, either of which would mark a
// non-terminal frame final and truncate the client's stream.
//
// What passes through is an ALLOWLIST, because a sealed stream's every byte
// should be either sealed or accounted for: the blank line that separates SSE
// events, the `[DONE]` sentinel where the profile's own grammar has one, and
// `data:` frames (sealed). Every other line — `event:`, `id:`, `retry:`, an
// unknown field — is DROPPED, and a `data:` payload that is not a JSON object
// fails the stream closed.
//
// The reason is the same for all of them: they sit outside the frame JSON and so
// outside the AAD and the §8 binding, and while everything a sealed frame's
// cleartext half may contain is checked by the profile taxonomy, these lines are
// checked by nothing (sanitizeStreamLine's leak-field stripping, #184, only
// inspects `data:` JSON too). Forwarding one hands an upstream a channel for
// arbitrary text to the client and to every intermediary on an otherwise sealed
// turn. The `event:` line loses nothing by being dropped, since §7.2 already
// requires a receiver to ignore the received line and rebuild it from the bound
// discriminator — which is what sealFrame does.
func (rs *responseFrameSealer) sealSSELine(line string) (string, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return line, nil // preserve SSE event separators
	}
	after, ok := strings.CutPrefix(trimmed, "data:")
	if !ok {
		// Dropping is only correct for a line that IS an SSE field line. A line that
		// is not one means the upstream answered a STREAMING request with something
		// that is not an SSE stream at all — in practice a whole non-streaming JSON
		// body from a provider that ignored `stream: true`. Discarding that as if it
		// were an `id:` line throws away the ENTIRE answer, and the stream is then
		// capped with a synthetic terminal frame: the client receives a sealed,
		// signed, well-formed turn that reports as normally completed and contains
		// nothing, while billing reads the same bytes the client never got. So it
		// fails closed, exactly like the non-object `data:` payload below — on a
		// sealed turn plaintext cannot be forwarded, and silence must not be
		// reported as success.
		if !isSSEFieldLine(trimmed) {
			return "", fmt.Errorf("seal stream frame: upstream answered a streaming request with %s (%d bytes) rather than an SSE stream, so the response cannot be sealed", nonSSELineKind(trimmed), len(trimmed))
		}
		// A real SSE field line: `event:` (rebuilt by sealFrame from the bound
		// discriminator), `id:`, `retry:`, an SSE comment, or an unrecognized field
		// name the SSE spec has receivers ignore. None of them is inside the AAD,
		// none of them is checked by anything, and none carries content a sealed
		// receiver may act on — so none is forwarded. Debug rather than Warn: an
		// upstream that sends `id:` sends it on every frame, and this is a normal
		// thing to discard, not an incident.
		//
		// The NAME is logged, never the value: the name is a token by construction
		// (isSSEFieldLine just validated it), while the value is upstream-controlled
		// text of any length — the place a credential or a megabyte would sit.
		name, _, _ := strings.Cut(trimmed, ":")
		rs.logger.Debugf("e2ee stream: dropping a non-data SSE line (field %q, %d bytes), which no sealed receiver may trust", name, len(trimmed))
		return "", nil
	}
	// The sentinel is recognized from the PARSED payload, so the space after the
	// colon — which SSE makes OPTIONAL — cannot change the outcome. It used to be
	// matched against the raw line (`isStreamDone`, still used by the plaintext
	// path), which meant `data:[DONE]` fell through to the fail-closed branch
	// below and destroyed a turn that had already delivered every content frame:
	// the client got a stream with no final frame, which §7 makes it reject
	// wholesale, plus a JSON error body behind it.
	payload := strings.TrimSpace(after)
	if payload == doneSentinel {
		final, err := rs.finalFrameLine()
		if err != nil {
			return "", err
		}
		if profileHasFrameDiscriminator(rs.profile) {
			// Not part of this profile's stream grammar: `[DONE]` is an OpenAI
			// sentinel, and a Messages stream ends with a terminal EVENT instead. It
			// arrives with no `event:` line on the one profile where this broker
			// rebuilds every such line from the bound discriminator, and behind the
			// final frame it is exactly what handleFrameAfterFinal drops — a
			// trailing `ping` carries strictly more and is dropped with a Warn. So
			// dropping it is what makes the allowlist consistent; forwarding it left
			// one line outside the AAD and the §8 binding. Reachable: LiteLLM's
			// Anthropic passthrough emits it on some versions.
			//
			// finalFrameLine still runs first, and that is not a contradiction: the
			// sentinel is not part of the GRAMMAR but it is still a reliable
			// end-of-stream signal, and in the case that actually occurs the terminal
			// event came first, so it returns "" and nothing is synthesized. It
			// matters only for an upstream that sends the sentinel and no terminal
			// event, where capping here rather than at EOF is the same frame a moment
			// earlier.
			rs.logger.Debugf("e2ee stream: dropping a %s sentinel, which is not part of the %q stream grammar", doneSentinel, rs.profile)
			return final, nil
		}
		return final + line, nil // synthetic final frame (if any) precedes [DONE]
	}
	if payload == "" {
		// A `data:` line with no payload carries no frame and no content, so there
		// is nothing to seal and nothing to leak. Dropped like any other line a
		// sealed receiver cannot act on.
		rs.logger.Debugf("e2ee stream: dropping an empty `data:` line")
		return "", nil
	}
	if !strings.HasPrefix(payload, "{") {
		// Neither the sentinel nor a JSON object, so there is no frame to seal and
		// nothing that could check it — the same hole as a forwarded `event:`
		// line, one branch away, except that clients RENDER `data:` payloads. A
		// sealed stream fails closed rather than passing arbitrary text through to
		// the client and every intermediary in the clear.
		return "", fmt.Errorf("seal stream frame: upstream sent a `data:` payload that is neither %s nor a JSON object, so it cannot be sealed", doneSentinel)
	}
	var frame wire.Response
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		return "", fmt.Errorf("seal stream frame: %w", err)
	}
	// §7 puts the final frame LAST, so a frame arriving behind it is never
	// SEALED. Two things would otherwise go wrong, and the second is the serious
	// one: it would be sealed final=false behind a frame that already said final
	// (no receiver-side check catches that — OpenFrame has no post-final rule),
	// and sealFrame would fold it into the §8 streaming binding. A client stops
	// consuming at the frame marked final, so it would recompute the binding over
	// N frames while this broker signed N+1, and the signature would fail to
	// verify on a turn that otherwise succeeded.
	//
	// Handling it HERE, before sealFrame, is what keeps the binding equal to what
	// the client received.
	//
	// This became reachable with frame-typed profiles: a chat stream can only
	// emit its final frame at [DONE] or EOF, i.e. where nothing follows, but an
	// Anthropic terminal event (`error`, or a `message_stop` an upstream appends
	// anything to) can land mid-stream.
	if rs.emittedFinal {
		return rs.handleFrameAfterFinal(frame)
	}
	return rs.sealFrame(frame, rs.isTerminal(frame))
}

// isSSEFieldLine reports whether a line is an SSE field line: an SSE comment (a
// leading colon, i.e. an empty field name) or a field-NAME TOKEN, optionally
// followed by ":" and a value.
//
// The token rule is what separates a line a sealed stream may silently DISCARD
// from one it must refuse. "Has a colon" cannot do it: a bare JSON body's first
// colon makes `{"type"` look like a field name, which is how a whole
// non-streaming response passed for an `id:` line and was dropped. A real field
// name is a token, so anything with a brace, a quote or a space in it is not a
// field line at all but a body the upstream sent instead of a stream.
//
// An unrecognized NAME still counts: the SSE spec has receivers ignore unknown
// fields, so an upstream may legitimately send one, and dropping it is safe —
// nothing is forwarded and nothing is lost, because a field this broker does not
// know is not where an answer lives.
func isSSEFieldLine(trimmed string) bool {
	if strings.HasPrefix(trimmed, ":") {
		return true // an SSE comment (typically a keepalive): no field, no content
	}
	name, _, _ := strings.Cut(trimmed, ":")
	if name == "" {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			continue
		}
		return false
	}
	return true
}

// nonSSELineKind names what a non-SSE line looks like WITHOUT quoting any of it.
// The returned strings are this broker's own, so the error they end up in — which
// reaches the client — carries no upstream-controlled text; the line's length is
// reported separately and is enough to tell a stray byte from a whole body.
func nonSSELineKind(trimmed string) string {
	switch {
	case strings.HasPrefix(trimmed, "{"), strings.HasPrefix(trimmed, "["):
		return "a bare JSON body"
	case strings.HasPrefix(trimmed, "<"):
		return "a markup document"
	default:
		return "free-form text"
	}
}

// handleFrameAfterFinal decides what to do with a data frame that arrived behind
// the final one. Either way it is not sealed and not bound; the question is only
// whether the stream continues.
//
// It is DROPPED when the frame CARRIES no answer: a duplicate or trailing
// `message_stop`, a `ping`, or any frame holding none of the fields its shape
// would seal — EMPTY counting as absent, since `choices: []` is how this file
// itself writes "nothing here" (ensureSealedFieldsPresent manufactures exactly
// that as its placeholder). OpenAI's trailing usage-only chunk is the case that
// makes the distinction load-bearing: it carries `"choices": []`, so a
// presence-only test failed the very frame this branch was written for.
// That is the case actually seen in the wild — a proxy that appends
// `message_stop` after `error` or sends it twice, and a chat upstream's trailing
// usage-only chunk behind [DONE] — and the client is unharmed, having already
// received a complete final frame. Failing instead would be worse than the
// quirk: the stream is already committed and flushed, so the error path appends
// a JSON error body behind the sealed final frame and reports a turn that fully
// delivered as a broker error.
//
// It FAILS the stream when the frame does carry one of those fields, when it
// reports a FAILURE (a non-empty `error`, which is content on either surface
// even where the profile's sealed set does not name it), or when its shape is
// unknown and so might carry either. That is the one case where dropping loses data:
// something the client will never see, silently. Stopping is also all this
// broker can do about it — the frame cannot be sealed without breaking the §8
// binding the client verifies. Being TERMINAL is not an exemption: Anthropic's
// `error` is terminal AND carries content, so a trailing one reports a real
// downstream failure and must not be swallowed — and neither may chat's, which
// is why the failure check does not go through the sealed set.
//
// The decision is on what the frame HOLDS, not on what its shape may seal,
// because for a single-shape profile those differ: chat's sealed set is
// ["choices"] for every frame whatever it contains, and no chat frame is ever
// terminal, so a shape-based test failed the stream on every post-[DONE] chunk —
// including the usage-only one that legitimately carries no `choices` at all
// (the frame ensureSealedFieldsPresent exists to accommodate). For a frame-typed
// profile the two tests agree: a `content_block_delta` carries its `delta`, and
// `ping` / `message_stop` carry nothing to begin with.
func (rs *responseFrameSealer) handleFrameAfterFinal(frame wire.Response) (string, error) {
	const because = "§7 requires the final frame to be last, and sealing this one would break the §8 binding the client recomputes"
	sealed, err := wire.ResponseSealedFieldsForFrame(rs.profile, frame)
	if err != nil {
		return "", fmt.Errorf("seal stream frame: upstream sent a frame of unknown shape after the terminal frame, which may carry content: %s: %w", because, err)
	}
	for _, f := range sealed {
		v, ok := frame[f]
		if !ok || isEmptyJSONValue(v) {
			continue
		}
		// Carries an answer. Being TERMINAL does not exempt it: Anthropic's
		// `error` is both terminal and content-bearing, so a "terminal frames are
		// safe to drop" shortcut silently swallowed a downstream failure report
		// that arrived behind a `message_stop` — the exact case this branch exists
		// for. Whether a shape ends a stream says nothing about whether it carries
		// something the client needs.
		return "", fmt.Errorf("seal stream frame: upstream sent a frame (%s) carrying %q after the terminal frame: %s", frameDescriptionOf(frame, rs.profile), f, because)
	}
	// A failure REPORT is content too, whatever the profile's sealed set says.
	// The sealed-set loop above catches Anthropic's, because `error` is that
	// profile's content field for the `error` shape — but chat's sealed set is
	// only ["choices"], so an OpenAI-style `{"error": …}` behind [DONE] fell
	// through to the drop below and the client saw a normally-completed turn. The
	// asymmetry was accidental (a vocabulary difference, not a decision), and it
	// lands on exactly the frame this branch exists to protect: the one telling
	// the caller its turn did not really succeed.
	if errField, ok := frame[failureField]; ok && !isEmptyJSONValue(errField) {
		return "", fmt.Errorf("seal stream frame: upstream sent a frame (%s) carrying %q after the terminal frame: %s", frameDescriptionOf(frame, rs.profile), failureField, because)
	}
	// One Warn per stream, not per frame: the actionable signal is "this upstream
	// sends frames after the terminal one", which the first occurrence carries in
	// full. The rest are counted and reported once by logDroppedAfterFinal, so an
	// upstream emitting many of them cannot amplify into unbounded log volume —
	// this path returns ("", nil) and the caller keeps reading.
	rs.droppedAfterFinal++
	if rs.droppedAfterFinal == 1 {
		rs.logger.Warnf("e2ee stream: dropping a frame (%s) that arrived after the terminal frame and carries no answer; %s", frameDescriptionOf(frame, rs.profile), because)
	}
	return "", nil
}

// logDroppedAfterFinal reports, once, how many frames this stream dropped behind
// its terminal frame. Called by the caller after the stream loop, beside
// signedText: the first drop is logged as it happens, and this is what keeps the
// rest from being either silent or unbounded.
func (rs *responseFrameSealer) logDroppedAfterFinal() {
	if rs.droppedAfterFinal > 1 {
		rs.logger.Warnf("e2ee stream: dropped %d frames that arrived after the terminal frame (only the first is logged in full)", rs.droppedAfterFinal)
	}
}

// isEmptyJSONValue reports whether a raw JSON value carries nothing: `null`, an
// empty array, object or string. It is the counterpart of the empty-array
// placeholder ensureSealedFieldsPresent injects — a field holding `[]` and a
// field that is absent mean the same thing on this wire, so they must take the
// same branch wherever "does this frame carry an answer" is asked.
func isEmptyJSONValue(v json.RawMessage) bool {
	var decoded any
	if err := json.Unmarshal(v, &decoded); err != nil {
		return false // undecodable: treat as content rather than assume it is empty
	}
	switch t := decoded.(type) {
	case nil:
		return true
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	case string:
		return t == ""
	}
	return false
}

// frameKindOf returns a frame's bound discriminator value, or "" when it has
// none (a single-shape profile's frames, which their API sends without an
// `event:` line). It reads the same cleartext field the wire package keys its
// per-shape rules off, which is why the line built from it is trustworthy in a
// way the upstream's own line is not: this value is inside the AAD.
func frameKindOf(frame wire.Response) string {
	var kind string
	if err := json.Unmarshal(frame[anthropicFrameType], &kind); err != nil {
		return ""
	}
	return kind
}

// frameDescriptionOf names a frame for a log or an error: its shape for a
// frame-typed profile, and just the profile for a single-shape one, whose frames
// have no shape to name. It is for humans only — every decision reads the shape
// through the wire package.
//
// Gated on the same predicate as the `event:` line, and for the same reason. On a
// single-shape profile `type` is an ordinary cleartext field the wire package has
// no rule about, so it is arbitrary, unbounded upstream text — and these strings
// reach a broker log line and, on the fail path, an error that
// handleBrokerError hands to the CLIENT. That let an upstream write forged lines
// into the log ("chat FORGED\nERROR broker: …") and choose the text of a
// broker-attributed error. On a frame-typed profile the value is already
// validated: ResponseSealedFieldsForFrame refuses any shape outside the taxonomy
// before either caller reaches here.
//
// The gate is also the more accurate description: on chat a `type` field is not
// a shape name at all.
func frameDescriptionOf(frame wire.Response, profile wire.Profile) string {
	if profileHasFrameDiscriminator(profile) {
		if kind := frameKindOf(frame); kind != "" {
			return fmt.Sprintf("%s %s", profile, kind)
		}
	}
	return fmt.Sprintf("%s profile", profile)
}

// isTerminal reports whether this frame is an event that CLOSES this profile's
// stream, and so must be sealed with final=true.
//
// Which shapes those are is the profile's business, so it is asked, not
// hardcoded here: Anthropic has two — `message_stop` for a completed turn and
// `error` for one that failed partway, which sends no `message_stop` at all.
// Recognizing only the frame this broker would SYNTHESIZE (see synthFinalFrame)
// would mark an error-terminated stream non-final, and the EOF path would then
// append a `message_stop` after the `error` — a sequence no Anthropic stream
// produces, reading to a client as a turn that completed normally.
//
// A single-shape profile has no terminal event and answers false for every
// frame, which is what keeps the chat stream on its synthetic-final path. An
// unrecognized shape also answers false; sealFrame refuses it a moment later,
// which is where that belongs.
//
// It has no opinion about a SECOND terminal event, deliberately: nothing reaches
// it once one has been sealed, because sealSSELine refuses every data frame
// behind the final one. `final` appearing exactly once is that rule's job, not a
// duplicate check here.
func (rs *responseFrameSealer) isTerminal(frame wire.Response) bool {
	terminal, err := wire.IsTerminalResponseFrame(rs.profile, frame)
	return err == nil && terminal
}

// finalFrameLine returns a synthetic final SSE frame so the client always
// receives exactly one completion marker (SPEC §7). It returns "" if a final
// frame was already emitted, making it safe to call on both [DONE] and EOF — and
// on an Anthropic stream that already sent a terminal event, which IS the final
// frame, so the EOF path then adds nothing.
//
// What the frame contains comes from the profile, never a literal
// {"choices": []}: a single-shape profile gets empty placeholders for its sealed
// fields (every one of them is a JSON array, so an empty one merges to nothing on
// the client), and a frame-typed profile gets the event a healthy upstream would
// have closed with, which is a legal frame of that profile and seals nothing.
func (rs *responseFrameSealer) finalFrameLine() (string, error) {
	if rs.emittedFinal {
		return "", nil
	}
	frame := wire.Response{}
	for k, v := range rs.synthFinal {
		frame[k] = v
	}
	// sealFrame builds the `event:` line from this frame's own bound `type`, so a
	// synthesized event is announced exactly like a forwarded one.
	return rs.sealFrame(frame, true)
}

// sealFrame seals one frame object and returns a self-contained SSE event:
// "data: {json}\n\n". The trailing blank line is the SSE event terminator and is
// REQUIRED — the client's SSE reader concatenates consecutive "data:" lines that
// are not separated by a blank line into a single event, so without it a sealed
// frame would merge with the following frame or the "data: [DONE]" sentinel,
// yielding "{json}\n[DONE]" and a JSON decode error on the client. We terminate
// every frame ourselves rather than relying on the upstream's blank line (which
// an abrupt EOF may omit); an extra blank line the upstream also sends is
// harmless (ignored by SSE parsers).
func (rs *responseFrameSealer) sealFrame(frame wire.Response, final bool) (string, error) {
	// Resolved per frame, not once per stream: a frame-typed profile's answer is a
	// property of the frame (§7.2), and one set held for the whole stream would
	// seal nothing on every content frame.
	sealedFields, err := prepareFrameForSealing(rs.profile, frame)
	if err != nil {
		return "", fmt.Errorf("seal frame: %w", err)
	}
	out, err := rs.sealer.SealFrame(frame, sealedFields, final)
	if err != nil {
		return "", fmt.Errorf("seal frame: %w", err)
	}
	// The SSE `event:` line, rebuilt from the frame's own BOUND discriminator —
	// the upstream's was dropped (see sealSSELine), and this is the same
	// derivation §7.2 requires of a receiver.
	//
	// Only for a profile that HAS a discriminator, which is the load-bearing half.
	// On such a profile the value is already validated: ResponseSealedFieldsForFrame
	// above refuses any shape outside the taxonomy, so `kind` is one of a fixed set
	// of identifiers. On a single-shape profile nothing validates it — `type` is an
	// ordinary cleartext field the wire package has no rule about — so an upstream
	// could put anything there, INCLUDING a newline, and a line built from it would
	// end and start a fresh SSE line: an attacker-chosen, unsealed, unbound `data:`
	// frame written into a sealed stream, ahead of the real one. That is exactly the
	// channel dropping the upstream's own `event:` line closes, so it must not be
	// reopened here.
	eventLine := ""
	if profileHasFrameDiscriminator(rs.profile) {
		kind := frameKindOf(frame)
		if strings.ContainsAny(kind, "\r\n") {
			// Unreachable through the taxonomy, and fail-closed rather than
			// silently dropped: a shape identifier with a line break means an
			// assumption above this line stopped holding.
			return "", fmt.Errorf("seal frame: frame discriminator %q contains a line break", kind)
		}
		if kind != "" {
			eventLine = "event: " + kind + "\n"
		}
	}
	// Fold the exact on-wire frame into the §8 streaming binding, in send order
	// (the final frame last), so the signed aggregate matches what the client
	// recomputes over the frames it receives.
	if err := rs.binder.AddFrame(out); err != nil {
		return "", fmt.Errorf("bind sealed frame: %w", err)
	}
	rs.frameCount++
	b, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("encode sealed frame: %w", err)
	}
	if final {
		rs.emittedFinal = true
	}
	return eventLine + "data: " + string(b) + "\n\n", nil
}

// signedText finalizes the §8 streaming binding and returns the scheme-tagged
// signed text (proof.StreamBinder.Text). ok is false when no frame was sealed (a
// degenerate empty stream), so the caller skips caching a signature rather than
// binding sha256("").
func (rs *responseFrameSealer) signedText() (text string, ok bool, err error) {
	if rs.frameCount == 0 {
		return "", false, nil
	}
	text, err = rs.binder.Text()
	return text, err == nil, err
}

// placeholderSealedFields are, PER PROFILE, the sealed fields a legitimate frame
// of that profile can OMIT and whose value is a JSON array, so that an empty one
// merges to nothing on the client. Both halves must hold to be listed, and the
// first is the operative one: the placeholder is for a frame that is well-formed
// WITHOUT the field, never for one that should have carried it.
//
// Keyed on the profile because that is what the invariant is a property of — the
// field NAME alone does not carry it. A bare name set is correct only by
// coincidence of vocabulary: a frame-typed profile with a shape whose content
// field happened to be called `data` would inherit the image profile's
// permission and get a placeholder on a frame obliged to carry content, which is
// exactly the failure the Anthropic reasoning below rejects.
//
// Only chat and image have an entry. A trailing usage-only chat chunk
// legitimately carries no `choices`, and that is what this exists for.
//
// Anthropic has NO entry, for two separate reasons:
//   - its per-shape stream fields (`delta`, `content_block`, `error`) are OBJECTS,
//     where `[]` would not be a placeholder but a type error shipped to a client;
//   - its non-streaming `content` IS an array, but the Messages API always returns
//     it on a `message` response (an empty array at worst), so a placeholder there
//     could only ever fire on a broken upstream — and it would then seal, sign and
//     mark final a frame containing an empty answer, while the router bills the
//     output tokens the same response reported. Nothing would report a problem:
//     exactly the silent failure this profile's rules exist to remove.
//
// Embedding has NO entry either, although its sealed field is also an array
// named `data`. A response without the vectors is a broken upstream, and a
// placeholder would sign and bill (§7.4 `usage.prompt_tokens`) an empty answer.
//
// So a frame whose shape declares a field it does not carry fails closed here,
// with the sealer's own "sealed field not present in frame".
var placeholderSealedFields = map[wire.Profile]map[string]struct{}{
	wire.ProfileChat:  {"choices": {}},
	wire.ProfileImage: {"data": {}},
}

// ensureSealedFieldsPresent guarantees every field of sealedFields that a frame
// of THIS profile may legitimately omit (placeholderSealedFields) exists on it,
// so SealFrame — which errors on a declared-but-absent sealed field — never
// fails on a frame that is well-formed without one, e.g. a trailing usage-only
// chat chunk with no "choices".
//
// The profile travels with the field list because the list alone cannot answer
// the question; both callers resolved the list FROM a profile, so neither has to
// go looking for it.
//
// This is a shape guard, not a content fallback: a path where a missing sealed
// field would mean lost content must reject BEFORE sealing rather than rely on
// this (the image path refuses an undecodable response for exactly that reason).
// Anything not listed for this profile is left alone, so the sealer's own
// "sealed field not present in frame" is the answer for it.
func ensureSealedFieldsPresent(profile wire.Profile, frame wire.Response, sealedFields []string) {
	mayOmit := placeholderSealedFields[profile]
	for _, f := range sealedFields {
		if _, ok := mayOmit[f]; !ok {
			continue
		}
		if _, ok := frame[f]; !ok {
			frame[f] = json.RawMessage("[]")
		}
	}
}
