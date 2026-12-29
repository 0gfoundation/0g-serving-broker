package ctrl

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

// sealImageRequest builds a sealed /v1/images/generations envelope with the
// image profile (prompt sealed; model/n/size cleartext for routing and billing).
func (f *e2eeTestFixture) sealImageRequest(t *testing.T, sealedFields []string) []byte {
	t.Helper()
	req := wire.Request{
		"model":           mustRaw(t, "z-image"),
		"n":               mustRaw(t, 2),
		"size":            mustRaw(t, "1024x1024"),
		"response_format": mustRaw(t, "b64_json"),
		"prompt":          mustRaw(t, "top secret prompt"),
	}
	sealed, err := wire.SealRequestFor(wire.ProfileImage, f.encPub, req, sealedFields, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatalf("SealRequestFor(image): %v", err)
	}
	b, err := json.Marshal(sealed)
	if err != nil {
		t.Fatalf("marshal sealed image request: %v", err)
	}
	return b
}

func TestMaybeUnsealImageRequestReconstructsPrompt(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeTextToImage}
	ctx := newGinCtx()

	out, err := unsealOn(f.c, ctx, f.sealImageRequest(t, []string{"prompt"}))
	if err != nil {
		t.Fatalf("MaybeUnsealRequest: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal reconstructed request: %v", err)
	}
	if got["prompt"] != "top secret prompt" {
		t.Fatalf("prompt = %v, want the sealed prompt merged back", got["prompt"])
	}
	if got["model"] != "z-image" {
		t.Fatalf("model = %v, want the cleartext routing field preserved", got["model"])
	}
	if _, ok := got["_e2ee"]; ok {
		t.Fatal("the reconstructed request must not carry the envelope key")
	}
	if sealed, _ := ctx.Get(CtxKeyE2EESealed); sealed != true {
		t.Fatal("the response path must be told the request was sealed")
	}
}

// The enclave enforces the per-endpoint sealed-set policy itself, independently
// of the client-side guard: the reference client's SealRequestFor refuses to
// BUILD an image envelope that omits "prompt", but a third-party client is under
// no such obligation, so the enclave must refuse one too.
//
// The envelope here declares a sealed set the enclave must reject; the assertion
// on the message is what proves the policy check fired rather than the (later)
// AAD/Open failure any tampered envelope would also produce.
func TestMaybeUnsealImageRequestRejectsSealedSetWithoutPrompt(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeTextToImage}

	var env map[string]json.RawMessage
	if err := json.Unmarshal(f.sealImageRequest(t, []string{"prompt"}), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	var e2ee map[string]json.RawMessage
	if err := json.Unmarshal(env["_e2ee"], &e2ee); err != nil {
		t.Fatalf("unmarshal _e2ee: %v", err)
	}
	e2ee["sealed_fields"] = json.RawMessage(`["size"]`)
	env["_e2ee"] = mustRaw(t, e2ee)
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}

	_, err = unsealOn(f.c, newGinCtx(), body)
	if err == nil {
		t.Fatal("expected the enclave to refuse an image request that does not seal its prompt")
	}
	if !strings.Contains(err.Error(), `must include "prompt"`) {
		t.Fatalf("expected the sealed-set policy to reject it, got: %v", err)
	}
}

// The broker's half of the policy: which endpoint maps to which wire profile,
// and which endpoints accept a sealed request at all. The RULE each profile
// then applies lives in the protocol package (wire.ValidateSealedFieldsFor,
// reached via wire.OpenRequestFor) — this only decides which rule to apply.
//
// The key is (service type, API SURFACE), not the service type alone: one
// chatbot service answers on both /v1/chat/completions and /v1/messages, whose
// payload and response shapes differ, so keyed on the type alone an Anthropic
// sealed request resolved to the chat profile and its content rode in the clear.
func TestProfileForRequest(t *testing.T) {
	tests := []struct {
		name         string
		svcType      string
		surface      string
		wantProfile  wire.Profile
		wantSealable bool
	}{
		{"chatbot on the openai surface", constant.ServiceTypeChatbot, config.APIFormatOpenAI, wire.ProfileChat, true},
		{"chatbot on the anthropic surface", constant.ServiceTypeChatbot, config.APIFormatAnthropic, wire.ProfileAnthropic, true},
		// An unrecognized path is REFUSED, not read as chat's own case. It is the
		// likelier mistake of the two: adding a chat route means adding to
		// constant.TargetRoute, and teaching apiFormatForPath about it is a
		// separate edit nothing forces — and chat's rules applied to an unanalyzed
		// request shape is the silent bug the surface key exists to prevent. It
		// costs nothing today: every chatbot route in TargetRoute is matched.
		{"chatbot on an unrecognized path", constant.ServiceTypeChatbot, "", "", false},
		{"chatbot on a surface that does not exist yet", constant.ServiceTypeChatbot, "some-future-format", "", false},
		// The image endpoint is not a chat surface at all, so the surface is
		// whatever the path happened to be and must not change the answer.
		{"text-to-image", constant.ServiceTypeTextToImage, "", wire.ProfileImage, true},
		{"text-to-image on a chat path", constant.ServiceTypeTextToImage, config.APIFormatOpenAI, wire.ProfileImage, true},
		// The first JSON-ified profile (SPEC §5.3). This row read `false` until
		// the profile existed, on the reasoning that "the multipart shapes cannot
		// be envelopes at all" — which was true of the wire format and never of
		// the endpoint: §5.3 converts the request to JSON before sealing and back
		// to multipart inside the enclave, so the envelope is ordinary and only
		// the materialization is new.
		{"speech-to-text", constant.ServiceTypeSpeechToText, "", wire.ProfileSpeech, true},
		// SPEC §7.4. The surface does not change the answer; the route is checked
		// in MaybeUnsealRequest.
		{"embedding", constant.ServiceTypeEmbedding, "", wire.ProfileEmbedding, true},
		{"embedding on a chat path", constant.ServiceTypeEmbedding, config.APIFormatOpenAI, wire.ProfileEmbedding, true},
		// SPEC §7.7, the same: route checked in MaybeUnsealRequest.
		{"decisions", constant.ServiceTypeDecisions, "", wire.ProfileDecisions, true},
		// SPEC §7.8, the same.
		{"tool", constant.ServiceTypeTool, "", wire.ProfileTool, true},
		// Still an ALLOWLIST, not a switch with a default. image-editing is the
		// other multipart endpoint and §5.3 does not cover it yet, so it has no
		// profile; video-generation and anything added later likewise. Guessing
		// one would apply the wrong rule to a request shape nobody has analyzed.
		{"image-editing", constant.ServiceTypeImageEditing, "", "", false},
		{"video-generation", constant.ServiceTypeVideoGeneration, "", "", false},
		{"a service type that does not exist yet", "some-future-type", "", "", false},
		{"unset", "", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotProfile, gotSealable := profileForRequest(tt.svcType, tt.surface)
			if gotSealable != tt.wantSealable {
				t.Fatalf("sealable = %v, want %v", gotSealable, tt.wantSealable)
			}
			if gotProfile != tt.wantProfile {
				t.Fatalf("profile = %q, want %q", gotProfile, tt.wantProfile)
			}
		})
	}
}

// What makes refusing an unrecognized surface free rather than a regression:
// every CHAT route the proxy serves is one apiFormatForPath recognizes. Adding a
// chat route means adding to constant.TargetRoute, and teaching apiFormatForPath
// about it is a separate edit nothing forces — so this is the guard that forces
// it. A new NON-chat route has to be listed here, which is a deliberate act.
func TestEveryChatRouteHasARecognizedSurface(t *testing.T) {
	nonChatRoutes := map[string]struct{}{
		"/images/edits":         {},
		"/images/generations":   {},
		"/audio/transcriptions": {},
		"/videos":               {},
		"/embeddings":           {}, // OpenAI Embeddings API — not chat-shaped; sealed under its own profile (SPEC §7.4), not a chat surface
		"/decisions":            {}, // OpenRouter Decisions API — not chat-shaped; sealed under its own profile (SPEC §7.7), not a chat surface
		"/tools/run":            {}, // server-side tools — not chat-shaped; sealed under its own profile (SPEC §7.8), not a chat surface
	}
	for route := range constant.TargetRoute {
		if _, nonChat := nonChatRoutes[route]; nonChat {
			continue
		}
		if surface := apiFormatForPath(route); surface == "" {
			t.Errorf("chat route %q resolves to no API surface: teach apiFormatForPath about it, "+
				"or list it above if it is not a chat route — a sealed request on it is refused today", route)
		}
	}
}

// Which profiles can be sealed as a STREAM, and what makes the answer
// trustworthy: the frame a truncated stream would be capped with must actually
// SEAL, which newResponseFrameSealer establishes by sealing it through a
// throwaway context. Resolving its sealed set — what this test used to assert —
// proves much less: SealFrame also requires every declared field to be present
// and runs the profile's final-frame cleartext checks, so the image profile
// passed the resolve-only probe and would have failed at EOF instead.
//
// So the expectation is per profile, and "image cannot" is the honest answer
// rather than a gap: §7.1 requires a cleartext `usage.output_images` on a sealed
// image response, which a synthesized placeholder has no way to carry. Only the
// chatbot path streams today, so it is unreachable — but if text-to-image ever
// gains a stream, it fails at setup with that reason instead of leaving a client
// a stream with no final frame.
func TestProfileStreamabilityIsProvenBySealing(t *testing.T) {
	f := newE2EEFixture(t)
	tests := []struct {
		profile    wire.Profile
		canCap     bool
		wantReason string
	}{
		{wire.ProfileChat, true, ""},
		{wire.ProfileAnthropic, true, ""},
		{wire.ProfileImage, false, "usage.output_images"},
	}
	for _, tt := range tests {
		t.Run(string(tt.profile), func(t *testing.T) {
			err := dryRunSealFinalFrame(tt.profile, f.clientEphPub, synthFinalFrameFor(tt.profile))
			if tt.canCap {
				if err != nil {
					t.Fatalf("profile %q must be able to seal the frame that caps a truncated stream: %v", tt.profile, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("profile %q has no legal way to cap a truncated stream, so setup must refuse it", tt.profile)
			}
			if !strings.Contains(err.Error(), tt.wantReason) {
				t.Errorf("error should carry the profile's own reason (%q), got: %v", tt.wantReason, err)
			}
		})
	}

	// And the profiles profileForRequest can hand a STREAM to are exactly the ones
	// that can cap one, so a frame-typed profile added there without an entry in
	// synthFinalFrameFor fails here rather than in production.
	for _, surface := range []string{config.APIFormatOpenAI, config.APIFormatAnthropic} {
		profile, sealable := profileForRequest(constant.ServiceTypeChatbot, surface)
		if !sealable {
			t.Fatalf("precondition: the chatbot service must be sealable on the %q surface", surface)
		}
		if err := dryRunSealFinalFrame(profile, f.clientEphPub, synthFinalFrameFor(profile)); err != nil {
			t.Errorf("profile %q is reachable as a stream but cannot cap one: %v", profile, err)
		}
	}
}

// The multipart service types have no envelope format yet (SPEC §1 scope note),
// so a JSON envelope arriving on one of them is refused rather than unsealed
// into a body the multipart upstream cannot consume.
func TestMaybeUnsealRejectsSealedRequestOnMultipartServiceTypes(t *testing.T) {
	for _, svcType := range []string{constant.ServiceTypeSpeechToText, constant.ServiceTypeImageEditing} {
		t.Run(svcType, func(t *testing.T) {
			f := newE2EEFixture(t)
			f.c.Service = config.Service{Type: svcType}
			if _, err := unsealOn(f.c, newGinCtx(), f.sealRequest(t, f.signerAddr)); err == nil {
				t.Fatalf("expected a sealed request on %q to be refused", svcType)
			}
		})
	}
}

// The chat path is unaffected by the new policy check.
func TestMaybeUnsealChatRequestUnaffectedByProfilePolicy(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeChatbot}
	if _, err := unsealOn(f.c, newGinCtx(), f.sealRequest(t, f.signerAddr)); err != nil {
		t.Fatalf("chat request must still unseal: %v", err)
	}
}

// End to end for the response half: the enclave seals data[] and publishes the
// delivered count as cleartext usage.output_images, so the router bills on a
// field it can read while the images stay sealed to the client.
func TestSealedImageResponseHidesImagesAndPublishesBillableCount(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeTextToImage}
	ctx := newGinCtx()
	if _, err := unsealOn(f.c, ctx, f.sealImageRequest(t, []string{"prompt"})); err != nil {
		t.Fatalf("unseal: %v", err)
	}

	// The provider clamped n=2 to one image; the delivered count is what bills.
	provider := `{"created":1700000000,"data":[{"b64_json":"aW1hZ2VieXRlcw"}]}`
	withUsage, err := withImageUsage([]byte(provider), 1)
	if err != nil {
		t.Fatalf("withImageUsage: %v", err)
	}
	out, isSealed, _, err := f.c.maybeSealNonStreamResponse(ctx, withUsage)
	if err != nil || !isSealed {
		t.Fatalf("seal image response: sealed=%v err=%v", isSealed, err)
	}

	if strings.Contains(string(out), "aW1hZ2VieXRlcw") {
		t.Fatal("image bytes must not appear in the sealed frame")
	}

	var frame wire.Response
	if err := json.Unmarshal(out, &frame); err != nil {
		t.Fatalf("unmarshal sealed frame: %v", err)
	}
	if _, ok := frame["data"]; ok {
		t.Fatal("data must be sealed, not cleartext")
	}
	// The router reads this without any key.
	var usage struct {
		OutputImages int `json:"output_images"`
	}
	if err := json.Unmarshal(frame["usage"], &usage); err != nil {
		t.Fatalf("usage must be readable cleartext: %v", err)
	}
	if usage.OutputImages != 1 {
		t.Fatalf("usage.output_images = %d, want the delivered count 1", usage.OutputImages)
	}

	// The client recovers the images.
	opened, err := wire.OpenResponseFor(wire.ProfileImage, f.clientEphSk, frame)
	if err != nil {
		t.Fatalf("client open: %v", err)
	}
	var data []struct {
		B64JSON string `json:"b64_json"`
	}
	if err := json.Unmarshal(opened["data"], &data); err != nil {
		t.Fatalf("decode opened data: %v", err)
	}
	if len(data) != 1 || data[0].B64JSON != "aW1hZ2VieXRlcw" {
		t.Fatalf("opened data = %+v", data)
	}
}

// usage.output_images is BOUND (not in unbound_fields), so a router that
// inflates the count to over-bill breaks the client's Open instead of going
// unnoticed.
func TestSealedImageResponseDetectsTamperedBillableCount(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeTextToImage}
	ctx := newGinCtx()
	if _, err := unsealOn(f.c, ctx, f.sealImageRequest(t, []string{"prompt"})); err != nil {
		t.Fatalf("unseal: %v", err)
	}

	withUsage, err := withImageUsage([]byte(`{"data":[{"b64_json":"aW1n"}]}`), 1)
	if err != nil {
		t.Fatalf("withImageUsage: %v", err)
	}
	out, _, _, err := f.c.maybeSealNonStreamResponse(ctx, withUsage)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	var frame wire.Response
	if err := json.Unmarshal(out, &frame); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	frame["usage"] = json.RawMessage(`{"output_images":99}`)
	if _, err := wire.OpenResponseFor(wire.ProfileImage, f.clientEphSk, frame); err == nil {
		t.Fatal("an inflated usage.output_images must fail the client's Open")
	}
}

func TestWithImageUsage(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		imageNum  int64
		wantUsage string
		wantErr   bool
		wantKeeps string // a top-level key that must survive
	}{
		{
			name:      "adds usage to a response that has none",
			body:      `{"created":1,"data":[]}`,
			imageNum:  2,
			wantUsage: `{"output_images":2}`,
			wantKeeps: "created",
		},
		{
			name:      "preserves other usage keys and overrides images",
			body:      `{"data":[],"usage":{"output_images":9,"input_tokens":7}}`,
			imageNum:  3,
			wantUsage: `{"output_images":3,"input_tokens":7}`,
			wantKeeps: "data",
		},
		{
			name:      "replaces a non-object usage rather than failing",
			body:      `{"data":[],"usage":"weird"}`,
			imageNum:  1,
			wantUsage: `{"output_images":1}`,
			wantKeeps: "data",
		},
		{
			// The one non-object value that does NOT make Unmarshal return an
			// error: `null` decodes into a map's ZERO VALUE, silently. Decoding in
			// place therefore left a nil map and the write below panicked — and the
			// inference engine runs without gin.Recovery(), so that killed the
			// connection instead of returning an error. The "weird" case above
			// passes either way, which is exactly why it never caught this.
			name:      "replaces a null usage rather than panicking",
			body:      `{"data":[],"usage":null}`,
			imageNum:  1,
			wantUsage: `{"output_images":1}`,
			wantKeeps: "data",
		},
		{
			// Same trap, one level down: a null count inside a real usage object.
			name:      "overrides a null output_images",
			body:      `{"data":[],"usage":{"output_images":null,"input_tokens":7}}`,
			imageNum:  2,
			wantUsage: `{"output_images":2,"input_tokens":7}`,
			wantKeeps: "data",
		},
		{
			name:    "rejects a non-object body",
			body:    `[1,2,3]`,
			wantErr: true,
		},
		{
			name:    "rejects a null body",
			body:    `null`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := withImageUsage([]byte(tt.body), tt.imageNum)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("withImageUsage: %v", err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("unmarshal result: %v", err)
			}
			var gotUsage, wantUsage map[string]any
			if err := json.Unmarshal(got["usage"], &gotUsage); err != nil {
				t.Fatalf("decode usage: %v", err)
			}
			if err := json.Unmarshal([]byte(tt.wantUsage), &wantUsage); err != nil {
				t.Fatalf("decode want: %v", err)
			}
			if len(gotUsage) != len(wantUsage) {
				t.Fatalf("usage = %s, want %s", got["usage"], tt.wantUsage)
			}
			for k, v := range wantUsage {
				if gotUsage[k] != v {
					t.Fatalf("usage[%s] = %v, want %v", k, gotUsage[k], v)
				}
			}
			if _, ok := got[tt.wantKeeps]; !ok {
				t.Fatalf("top-level field %q was dropped", tt.wantKeeps)
			}
		})
	}
}

// ensureSealedFieldsPresent must cover whichever profile's fields it is given,
// so a frame legitimately missing one (a usage-only chat chunk) still seals.
func TestEnsureSealedFieldsPresent(t *testing.T) {
	frame := wire.Response{"usage": json.RawMessage(`{}`)}
	ensureSealedFieldsPresent(wire.ProfileChat, frame, wire.DefaultResponseSealedFieldsFor(wire.ProfileChat))
	if string(frame["choices"]) != "[]" {
		t.Fatalf("choices = %s, want an injected empty array", frame["choices"])
	}

	frame = wire.Response{"data": json.RawMessage(`[{"b64_json":"x"}]`)}
	ensureSealedFieldsPresent(wire.ProfileImage, frame, wire.DefaultResponseSealedFieldsFor(wire.ProfileImage))
	if string(frame["data"]) != `[{"b64_json":"x"}]` {
		t.Fatalf("an existing sealed field must not be overwritten, got %s", frame["data"])
	}

	// The permission belongs to (profile, field), not to the name: the same name
	// under a profile that did not grant it gets no placeholder. `data` is the
	// image profile's, and a frame-typed profile with a `data`-shaped content
	// field must fail closed rather than inherit it.
	frame = wire.Response{"type": json.RawMessage(`"content_block_delta"`)}
	ensureSealedFieldsPresent(wire.ProfileAnthropic, frame, []string{"data", "delta"})
	for _, f := range []string{"data", "delta"} {
		if _, injected := frame[f]; injected {
			t.Errorf("%q must not be placeholdered under the %q profile", f, wire.ProfileAnthropic)
		}
	}
}

// The enclave half of the §7.1 pin: sealing the prompt does not stop a cleartext
// response_format from telling this broker to publish the images from a plain
// URL. Checked pre-inference, and required rather than merely "not url" — the
// OpenAI default for the DALL·E family IS url, so silence is the leak.
func TestMaybeUnsealImageRequestRequiresExplicitB64ResponseFormat(t *testing.T) {
	tests := []struct {
		name           string
		responseFormat json.RawMessage // nil = field omitted entirely
		wantErr        bool
	}{
		{"explicit b64_json", mustRawJSON(t, `"b64_json"`), false},
		{"explicit url", mustRawJSON(t, `"url"`), true},
		{"omitted — the server default is url", nil, true},
		{"null", mustRawJSON(t, `null`), true},
		{"non-string", mustRawJSON(t, `7`), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newE2EEFixture(t)
			f.c.Service = config.Service{Type: constant.ServiceTypeTextToImage}

			// Build the envelope, then set response_format on the CLEARTEXT half —
			// it is not sealed, so this is exactly what a non-conforming client can
			// put on the wire.
			var env map[string]json.RawMessage
			if err := json.Unmarshal(f.sealImageRequest(t, []string{"prompt"}), &env); err != nil {
				t.Fatalf("unmarshal envelope: %v", err)
			}
			if tt.responseFormat == nil {
				delete(env, "response_format")
			} else {
				env["response_format"] = tt.responseFormat
			}
			body, err := json.Marshal(env)
			if err != nil {
				t.Fatalf("marshal envelope: %v", err)
			}

			_, err = unsealOn(f.c, newGinCtx(), body)
			if !tt.wantErr {
				// Mutating a bound cleartext field breaks the AAD, so the only case
				// that can succeed is the untouched b64_json one.
				if err != nil {
					t.Fatalf("a conforming sealed image request must unseal: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected the enclave to refuse this sealed image request")
			}
			if !strings.Contains(err.Error(), "response_format") {
				t.Fatalf("expected the response_format pin to reject it, got: %v", err)
			}
		})
	}
}

// Chat is unaffected: it has no pinned cleartext field, and a chat request
// carrying its own response_format (JSON mode) must pass through.
func TestMaybeUnsealChatRequestHasNoResponseFormatPin(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeChatbot}
	if _, err := unsealOn(f.c, newGinCtx(), f.sealRequest(t, f.signerAddr)); err != nil {
		t.Fatalf("a chat request without response_format must still unseal: %v", err)
	}
}

func mustRawJSON(t *testing.T, s string) json.RawMessage {
	t.Helper()
	if !json.Valid([]byte(s)) {
		t.Fatalf("invalid test JSON %q", s)
	}
	return json.RawMessage(s)
}

// The image response path must seal under the IMAGE profile, not the chat one.
// Both profiles produce the same wire format, so a mix-up is invisible in the
// output — what differs is that the image profile refuses a final frame with no
// cleartext usage.output_images (SPEC §7.1), and the chat profile knows of no
// such rule. Sealing images through the chat profile therefore ships a frame the
// router bills as zero images, silently.
func TestSealedImageResponseWithoutBillableCountIsRefused(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeTextToImage}
	ctx := newGinCtx()
	if _, err := unsealOn(f.c, ctx, f.sealImageRequest(t, []string{"prompt"})); err != nil {
		t.Fatalf("unseal: %v", err)
	}

	// withImageUsage was skipped (or the count could not be determined).
	noCount := []byte(`{"created":1700000000,"data":[{"b64_json":"aW1hZ2VieXRlcw"}]}`)
	out, isSealed, _, err := f.c.maybeSealNonStreamResponse(ctx, noCount)
	if err == nil {
		t.Fatal("an image response with no billable count must not be sealed")
	}
	if !strings.Contains(err.Error(), "output_images") {
		t.Fatalf("error should name the missing count, got: %v", err)
	}
	// Fail-closed: the caller must have nothing forwardable, since the plaintext
	// body still holds the images.
	if out != nil {
		t.Fatal("a failed seal must not hand back a body to forward")
	}
	if !isSealed {
		t.Fatal("the request WAS sealed; reporting otherwise would let the caller forward plaintext")
	}
}
