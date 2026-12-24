package ctrl

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// The speech profile is the first JSON-ified one (SPEC §5.3): the client seals a
// JSON object and the enclave materializes multipart for the upstream. These
// tests go through the real seal — wire.SealRequestFor — rather than a
// hand-written envelope, so a change to the profile's rules fails here rather
// than being asserted around.

const speechAudio = "RIFF....some audio bytes...."

func speechFixture(t *testing.T) *e2eeTestFixture {
	t.Helper()
	f := newE2EEFixture(t)
	f.c.Service = config.Service{Type: constant.ServiceTypeSpeechToText}
	return f
}

// speechCtx is the gin context for a sealed transcription: a JSON Content-Type,
// because a sealed request on this endpoint IS JSON (§5.3.1).
func speechCtx() *gin.Context {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	ctx.Request.Header.Set("Content-Type", "application/json")
	return ctx
}

// speechSealedFields is the presence filter a conforming client applies: the
// profile's payload list, narrowed to the fields this request actually carries.
// Three of the four are optional (SPEC §5.3.2), so the profile's list is not
// itself a valid sealed set for every request — and the list is read from the
// library rather than restated here, so a change to the profile reaches these
// tests instead of being asserted around.
func speechSealedFields(req wire.Request) []string {
	var fields []string
	for _, f := range wire.DefaultSealedFieldsFor(wire.ProfileSpeech) {
		if _, ok := req[f]; ok {
			fields = append(fields, f)
		}
	}
	return fields
}

// sealSpeech seals a JSON-ified transcription request, sealing exactly the
// fields the profile requires for the fields present.
func sealSpeech(t *testing.T, f *e2eeTestFixture, req wire.Request) []byte {
	t.Helper()
	sealed, err := wire.SealRequestFor(wire.ProfileSpeech, f.encPub, req, speechSealedFields(req), f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatalf("SealRequestFor(speech): %v", err)
	}
	b, err := json.Marshal(sealed)
	if err != nil {
		t.Fatalf("marshal sealed speech request: %v", err)
	}
	return b
}

// readForm parses a materialized body the way the upstream would, returning the
// file part's bytes and filename plus every text field.
func readForm(t *testing.T, contentType string, body []byte) (audio []byte, filename string, fields map[string][]string) {
	t.Helper()
	mediatype, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("the materialized Content-Type does not parse: %v", err)
	}
	if mediatype != "multipart/form-data" {
		t.Fatalf("materialized media type = %q, want multipart/form-data", mediatype)
	}
	if params["boundary"] == "" {
		t.Fatal("the materialized Content-Type declares no boundary")
	}

	fields = map[string][]string{}
	r := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := r.NextPart()
		if err == io.EOF { //nolint:errorlint // a bare io.EOF is the clean end of parts
			break
		}
		if err != nil {
			t.Fatalf("the materialized body does not parse as multipart: %v", err)
		}
		content, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read part %q: %v", part.FormName(), err)
		}
		if part.FileName() != "" {
			audio, filename = content, part.FileName()
			if got := part.FormName(); got != speechUpstreamFileField {
				t.Errorf("the audio part is named %q, want %q — the upstream reads the audio from that field", got, speechUpstreamFileField)
			}
			continue
		}
		fields[part.FormName()] = append(fields[part.FormName()], string(content))
	}
	return audio, filename, fields
}

// The whole point of the profile, end to end: the client sends JSON, the
// upstream gets multipart, and the audio survives the round trip byte for byte.
func TestSealedSpeechRequestIsMaterializedAsMultipart(t *testing.T) {
	f := speechFixture(t)
	body := sealSpeech(t, f, wire.Request{
		"model":           mustRaw(t, "whisper-large-v3"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
		"filename":        mustRaw(t, "board-meeting-2026Q3.m4a"),
		"language":        mustRaw(t, "en"),
		"prompt":          mustRaw(t, "attendees are named in the recording"),
	})

	ctx := speechCtx()
	out, err := unsealOn(f.c, ctx, body)
	if err != nil {
		t.Fatalf("MaybeUnsealRequest: %v", err)
	}

	// The Content-Type must move with the body: everything downstream reads the
	// boundary out of the header, so a multipart body under `application/json`
	// reaches the upstream unparseable.
	contentType := ctx.Request.Header.Get("Content-Type")
	audio, filename, fields := readForm(t, contentType, out)

	if string(audio) != speechAudio {
		t.Errorf("audio round-tripped as %q, want %q", audio, speechAudio)
	}
	// Forwarded deliberately (SPEC §5.3): some backends sniff the container from
	// the extension. It is sealed on the way in, so this is the first point it
	// exists in the clear, and that point is inside the enclave.
	if filename != "board-meeting-2026Q3.m4a" {
		t.Errorf("filename = %q, want the sealed one forwarded", filename)
	}
	for field, want := range map[string]string{
		"model":           "whisper-large-v3",
		"response_format": "json",
		"language":        "en",
		"prompt":          "attendees are named in the recording",
	} {
		if got := fields[field]; len(got) != 1 || got[0] != want {
			t.Errorf("field %q = %v, want [%q]", field, got, want)
		}
	}
	// The base64 field itself must NOT survive as a form field: it is the audio's
	// encoding, not a field of the request the upstream serves.
	if v, ok := fields[speechFileField]; ok {
		t.Errorf("%q leaked into the form as %v", speechFileField, v)
	}
	// Nor may the envelope's own marker.
	if v, ok := fields[e2eeBodyMarker]; ok {
		t.Errorf("%q leaked into the form as %v", e2eeBodyMarker, v)
	}

	// Content-Length describes the forwarded bytes, not the envelope's.
	if ctx.Request.ContentLength != int64(len(out)) {
		t.Errorf("ContentLength = %d, want %d", ctx.Request.ContentLength, len(out))
	}

	// The boundary is generated here — none crosses the sealed channel (§5.3), so
	// it cannot be one the client chose.
	if bytes.Contains(body, []byte(strings.TrimPrefix(contentType, "multipart/form-data; boundary="))) {
		t.Error("the materialized boundary appears in the sealed request, so it was carried rather than generated")
	}
}

// Only `file_base64` is required unconditionally; the other three payload fields
// are optional, and a request omitting them must still materialize.
func TestSealedSpeechRequestWithOnlyTheAudio(t *testing.T) {
	f := speechFixture(t)
	body := sealSpeech(t, f, wire.Request{
		"model":           mustRaw(t, "whisper-large-v3"),
		"response_format": mustRaw(t, "verbose_json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
	})

	ctx := speechCtx()
	out, err := unsealOn(f.c, ctx, body)
	if err != nil {
		t.Fatalf("MaybeUnsealRequest: %v", err)
	}
	audio, filename, fields := readForm(t, ctx.Request.Header.Get("Content-Type"), out)
	if string(audio) != speechAudio {
		t.Errorf("audio = %q, want %q", audio, speechAudio)
	}
	// A part needs SOME filename to read as a file upload rather than a text
	// field, so an absent one becomes a placeholder rather than nothing.
	if filename != speechFallbackFilename {
		t.Errorf("filename = %q, want the %q placeholder", filename, speechFallbackFilename)
	}
	if got := fields["response_format"]; len(got) != 1 || got[0] != "verbose_json" {
		t.Errorf("response_format = %v, want [verbose_json]", got)
	}
}

// §5.3.1's other half: on this endpoint a JSON body MUST be a valid envelope or
// be refused. Forwarding it "just in case" is how "is this sealed?" stops being
// a question anyone answers.
func TestJSONBodyOnTheSpeechEndpointMustBeAnEnvelope(t *testing.T) {
	f := speechFixture(t)
	for _, tt := range []struct {
		name string
		body string
		// The rule is keyed on the body being a JSON OBJECT, so what it refuses is
		// "a request shape this endpoint could plausibly have meant as a request".
		refused bool
	}{
		{"an ordinary JSON request", `{"model":"whisper-large-v3","file_base64":"AA=="}`, true},
		{"a body that merely mentions the marker", `{"model":"m","prompt":"what is _e2ee?"}`, true},
		// Not object shapes, so not this rule's business: no request on this
		// endpoint has ever been a bare array or an empty body, sealed or not, and
		// the upstream's own refusal is the clearer error. Refusing them was a
		// side effect of keying on the Content-Type header, and it was the same
		// over-reach that took out GET /v1/proxy/signature/{chatID}.
		{"not an object at all", `[1,2,3]`, false},
		{"empty", ``, false},
		{"a bare string", `"hello"`, false},
		{"JSON null", `null`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := unsealOn(f.c, speechCtx(), []byte(tt.body))
			if tt.refused != (err != nil) {
				t.Errorf("refused = %v, want %v (err: %v)", err != nil, tt.refused, err)
			}
		})
	}

	// The rule follows the BODY, not the label. A client that mislabels a JSON
	// object as text/plain, or sends no Content-Type at all, gets the same answer
	// — otherwise the rule holds for a body labelled JSON rather than for a JSON
	// body, and the very shape it exists to refuse reaches the multipart-only
	// upstream verbatim.
	for _, contentType := range []string{"text/plain", "application/octet-stream", ""} {
		t.Run("mislabelled as "+contentType, func(t *testing.T) {
			ctx := speechCtx()
			ctx.Request.Header.Set("Content-Type", contentType)
			body := []byte(`{"model":"whisper-large-v3","file_base64":"AA=="}`)
			if _, err := unsealOn(f.c, ctx, body); err == nil {
				t.Error("a JSON object here must be refused whatever the Content-Type claims")
			}
		})
	}

	// And the endpoint's ordinary shape is untouched: a multipart transcription
	// carrying no envelope is forwarded exactly as before.
	body, contentType := transcriptionBody(t, nil)
	ctx := speechCtx()
	ctx.Request.Header.Set("Content-Type", contentType)
	got, err := unsealOn(f.c, ctx, body)
	if err != nil {
		t.Fatalf("an ordinary multipart transcription must be forwarded, got %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Error("forwarded means forwarded unchanged")
	}
}

// The same rule must NOT fire on a service type with no JSON-ified profile: an
// ordinary JSON request on a JSON endpoint is not an envelope and never was.
func TestTheJSONRuleIsScopedToJSONIfiedEndpoints(t *testing.T) {
	f := newE2EEFixture(t) // chatbot
	plain := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`)
	got, err := unsealOn(f.c, ginCtxWithContentType("application/json"), plain)
	if err != nil {
		t.Fatalf("an ordinary chat request must be forwarded, got %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Error("forwarded unchanged")
	}
}

// The §5.3.1 rule is about ONE ENDPOINT, and scoping it by service type alone
// was a live break rather than a loose edge: MaybeUnsealRequest runs before the
// route is classified, and `serviceGroup.Any("*any", …)` puts every method and
// path under /v1/proxy through it. So on a speech provider every one of these
// was a 400 — measured — including the endpoint a sealed client must call to
// fetch the §8 signature this very profile emits. Clients that set a JSON
// content type on every request (the OpenAI SDKs among them) would have lost the
// signature fetch to the change that started producing signatures.
func TestTheJSONRuleFiresOnlyOnTheTranscriptionRoute(t *testing.T) {
	for _, tt := range []struct {
		path    string
		refused bool
	}{
		{"/v1/proxy/audio/transcriptions", true},
		// The proxy collapses a redundant /v1, so SDKs reach the same endpoint
		// through either spelling and both must be covered.
		{"/v1/proxy/v1/audio/transcriptions", true},
		{"/v1/proxy/audio/transcriptions/", true},
		{"/v1/proxy/audio/transcriptions?foo=bar", true},
		// A percent-encoded `?` is part of the PATH, not a query, so this is a
		// different endpoint and the rule must not fire. It did while
		// isJSONIfiedRoute stripped at the first '?' — a strip that was
		// unreachable for a real query and wrong for this one.
		{"/v1/proxy/audio/transcriptions%3Ffoo=bar", false},
		// Everything else on the same provider must pass through untouched.
		{"/v1/proxy/signature/some-chat-id", false},
		{"/v1/proxy/attestation/report", false},
		{"/v1/proxy/models", false},
		{"/v1/proxy/chat/completions", false},
		{"/v1/proxy/", false},
	} {
		for _, method := range []string{"GET", "POST"} {
			t.Run(method+" "+tt.path, func(t *testing.T) {
				f := speechFixture(t)
				gin.SetMode(gin.TestMode)
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest(method, tt.path, nil)
				ctx.Request.Header.Set("Content-Type", "application/json")

				// A real non-envelope JSON object: the rule is keyed on the body, so a
				// nil one would make every row pass for the wrong reason.
				_, err := unsealOn(f.c, ctx, []byte(`{"model":"whisper-large-v3","file_base64":"AA=="}`))
				if tt.refused != (err != nil) {
					t.Fatalf("refused = %v, want %v (err: %v)", err != nil, tt.refused, err)
				}
			})
		}
	}
}

// A form field name and a filename reach the multipart writer straight from the
// opened envelope, and multipart.Writer writes header values verbatim — it
// escapes `\` and `"` and does nothing at all about CR/LF. So a sealed field
// name could inject header lines into the body the BROKER builds.
//
// The boundary never leaves this process, so a whole extra part cannot be
// injected; the reachable damage is a parser differential on a duplicated
// Content-Disposition, which is the broker and the upstream disagreeing about
// which model was requested. That is what the profile exists to prevent.
func TestSealedSpeechRefusesHeaderInjectionInNamesAndFilename(t *testing.T) {
	for _, tt := range []struct {
		name string
		req  wire.Request
	}{
		{
			"a field name carrying CRLF and a second Content-Disposition",
			wire.Request{"zz\r\nContent-Disposition: form-data; name=model\r\n\r\nexpensive-model\r\nX": mustRaw(t, "v")},
		},
		{"a field name carrying a bare LF", wire.Request{"a\nb": mustRaw(t, "v")}},
		{"a field name carrying a bare CR", wire.Request{"a\rb": mustRaw(t, "v")}},
		// Escaped by Go as \" and resolved correctly by Go's own ParseMediaType,
		// but a parser that does not process backslash escapes reads a second
		// `name` parameter out of it. Measured both halves.
		{"a field name carrying a quote", wire.Request{`a"; name="model`: mustRaw(t, "v")}},
		{"a filename carrying CRLF", wire.Request{"filename": mustRaw(t, "a.mp3\r\nX-Injected-Header: yes")}},
		{"a filename carrying a quote", wire.Request{"filename": mustRaw(t, `a.mp3"; name="model`)}},
		// The semicolon is a THIRD mechanism, not a variation: inside a quoted
		// parameter it is RFC-legal and the writer emits it verbatim, so nothing is
		// escaped and Go's own reader is right to keep it. What breaks is a parser
		// that splits the disposition on `;` before honouring the quotes. Measured,
		// both halves of the damage the quote is refused for.
		{"a field name carrying a semicolon and a second name=", wire.Request{`zz; name=model`: mustRaw(t, "expensive-model")}},
		{"a field name smuggling a second file part", wire.Request{`zz; name=file; filename=decoy.mp3`: mustRaw(t, "v")}},
		// A semicolon and NOTHING else: no quote to carry the refusal, and the
		// filename is one speechFilename accepts, so this row reaches
		// speechHeaderSafe and can only be refused by the semicolon itself.
		{"a filename carrying a semicolon", wire.Request{"filename": mustRaw(t, `a;b.mp3`)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			req := wire.Request{
				"model":           mustRaw(t, "cheap-model"),
				"response_format": mustRaw(t, "json"),
				"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
			}
			maps.Copy(req, tt.req)

			ctx := speechCtx()
			out, err := unsealOn(f.c, ctx, sealSpeech(t, f, req))
			if err == nil {
				t.Fatalf("a name that cannot appear in a multipart header must be refused; body was:\n%s", out)
			}
			// And refused for THIS reason, not incidentally by some other rule.
			if !strings.Contains(err.Error(), "cannot appear in a multipart part header") {
				t.Errorf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// The §5.3.1 predicate's operand ORDER is load-bearing, not style. All four are
// pure, so `&&` short-circuits left to right; with the body test first, every
// request on every service type pays a full unmarshal before the service-type
// check rules it out — defeating hasE2EEMarker, the substring scan that exists
// to keep the parse off the non-sealed majority.
//
// Asserted as bytes allocated per request rather than time, which is what makes
// it a test rather than a benchmark — and bytes rather than allocation COUNT,
// because the count does not separate the two orders cleanly: measured on a
// 1 MiB chat body, the bad order costs 4.69 ms / 1,057,463 B / 14 allocs and the
// good one 20 µs / 48 B / 1 alloc. That one remaining 48-byte allocation is
// pre-existing and not this rule's; the megabyte is.
func TestTheJSONRuleDoesNotParseBodiesItWillNotJudge(t *testing.T) {
	const bodySize = 1 << 20
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"` + strings.Repeat("x", bodySize) + `"}]}`)

	res := testing.Benchmark(func(b *testing.B) {
		f := newE2EEFixture(&testing.T{}) // chatbot: jsonIfiedServiceType is false
		ctx := ginCtxWithContentType("application/json")
		ctx.Request = httptest.NewRequest("POST", "/v1/proxy/chat/completions", nil)
		ctx.Request.Header.Set("Content-Type", "application/json")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := unsealOn(f.c, ctx, body); err != nil {
				b.Fatalf("an ordinary chat request must be forwarded: %v", err)
			}
		}
	})
	// Two orders of magnitude below the body, so it cannot be passing by parsing
	// something smaller — and far enough above 48 B not to fail on an unrelated
	// small allocation appearing later.
	if got := res.AllocedBytesPerOp(); got > bodySize/1024 {
		t.Errorf("MaybeUnsealRequest allocated %d B for a non-sealed %d B chat body; the §5.3.1 rule is parsing a body it will not judge", got, bodySize)
	}
}

// The same property on the service type the rule DOES apply to, which the chat
// case cannot see: there jsonIfiedServiceType short-circuits first, so any
// ordering of the remaining three passes. On a speech provider the route check
// is what rules out a free route, and it must come BEFORE the body test or every
// large request to /signature, /attestation and the rest pays a parse it will
// never use. Found by a mutation that moved the body test to second and survived
// the chat test.
func TestTheJSONRuleDoesNotParseBodiesOnRoutesItWillNotJudge(t *testing.T) {
	const bodySize = 1 << 20
	body := []byte(`{"model":"whisper-large-v3","prompt":"` + strings.Repeat("x", bodySize) + `"}`)

	res := testing.Benchmark(func(b *testing.B) {
		f := speechFixture(&testing.T{})
		gin.SetMode(gin.TestMode)
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/v1/proxy/signature/some-chat-id", nil)
		ctx.Request.Header.Set("Content-Type", "application/json")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := unsealOn(f.c, ctx, body); err != nil {
				b.Fatalf("a non-sealed body on a free route must be forwarded: %v", err)
			}
		}
	})
	if got := res.AllocedBytesPerOp(); got > bodySize/1024 {
		t.Errorf("MaybeUnsealRequest allocated %d B for a %d B body on a route the rule does not cover", got, bodySize)
	}
}

// And the body the rule DOES judge is parsed ONCE. The two tests above pin the
// operand order, which keeps the parse off bodies the rule will not judge; they
// are blind to how many times it parses the body it will. Asking isSealedJSON
// for the marker after jsonObjectBody had already decoded the same bytes into
// the same type was a second full unmarshal — wire.Request IS
// map[string]json.RawMessage — of exactly the largest bodies the broker sees, a
// sealed transcription carrying its audio inline as base64 (SPEC §5.3.2).
//
// The body here carries the marker but is otherwise a malformed envelope, and
// both halves of that are load-bearing:
//
//   - WITH the marker, because isSealedJSON leads with hasE2EEMarker, a substring
//     scan. A marker-free body short-circuits there and never reaches the second
//     parse, so measuring the plain refusal path cannot see this mutation at all —
//     it passed under it.
//   - MALFORMED, so unsealing bails immediately and the parses are what is left
//     to measure. On a real sealed envelope the HPKE open, the base64 decode and
//     the multipart build dominate: measured on a 1.86 MB envelope, 30.2 MB/op
//     single-parse against 31.8 MB/op double. A 5% margin is not a test.
//
// Bounded as a MULTIPLE of the body rather than a small constant, because two
// passes over it are legitimate here (this rule's, then the envelope's own).
// Measured: 2.02× single-parse against 3.03× double, so 2.5× separates them with
// roughly a quarter of the body to spare on each side.
func TestTheJSONRuleParsesTheBodyItJudgesOnce(t *testing.T) {
	const bodySize = 1 << 20
	body := []byte(`{"_e2ee":{},"file_base64":"` + strings.Repeat("A", bodySize) + `"}`)

	res := testing.Benchmark(func(b *testing.B) {
		f := speechFixture(&testing.T{})
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ctx := speechCtx()
			if _, err := unsealOn(f.c, ctx, body); err == nil {
				b.Fatal("an envelope this malformed must be refused")
			}
		}
	})
	if got, limit := res.AllocedBytesPerOp(), int64(bodySize)*5/2; got > limit {
		t.Errorf("the §5.3.1 rule allocated %d B judging a %d B body (limit %d B); it is parsing the body more than once", got, bodySize, limit)
	}
}

// A field the ROUTER injected is materialized like any other cleartext field,
// and that makes the object refusal a constraint on the router rather than only
// on the client. The request's cleartext half is rewritable in transit by design
// — `unbound_fields` exists for it, and the protocol package's own
// DefaultUnboundFields doc names `x_0g_trace` as a field a client may declare
// unbound so the router can inject it. On a JSON endpoint that is inert; here it
// reaches the multipart body.
//
// Pinned because docs/design/e2ee-speech.md now tells the router "a scalar is
// fine, an object is a 400 the client cannot act on and the provider cannot
// fix", and an unpinned claim in a design doc rots. Not a hole either way: the
// object refusal is right, there being no one rendering of a nested object in
// a form.
func TestSealedSpeechMaterializesAnInjectedCleartextField(t *testing.T) {
	for _, tt := range []struct {
		name      string
		injected  any
		wantRefus string
	}{
		{"a scalar the router injected is forwarded", "abc123", ""},
		{"an object the router injected is refused", map[string]string{"req_id": "abc123"}, "composite value"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			req := wire.Request{
				"model":           mustRaw(t, "whisper-large-v3"),
				"response_format": mustRaw(t, "json"),
				"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
			}
			// Sealed with x_0g_trace unbound, which is what makes the injection
			// survive the AAD check — i.e. the shape the router would actually use.
			sealed, err := wire.SealRequestFor(wire.ProfileSpeech, f.encPub, req, speechSealedFields(req), f.signerAddr, f.clientEphPub, "model", "x_0g_trace")
			if err != nil {
				t.Fatalf("SealRequestFor with x_0g_trace unbound: %v", err)
			}
			sealed["x_0g_trace"] = mustRaw(t, tt.injected)
			body, err := json.Marshal(sealed)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			ctx := speechCtx()
			out, err := unsealOn(f.c, ctx, body)
			if tt.wantRefus != "" {
				if err == nil {
					t.Fatalf("an object-valued injected field must be refused; body was:\n%s", out)
				}
				if !strings.Contains(err.Error(), tt.wantRefus) {
					t.Errorf("refused for the wrong reason: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("a scalar injected field must be forwarded, not refused: %v", err)
			}
			_, _, fields := readForm(t, ctx.Request.Header.Get("Content-Type"), out)
			if got := fields["x_0g_trace"]; !slices.Equal(got, []string{"abc123"}) {
				t.Errorf("the injected field reached the upstream as %v, want [abc123]", got)
			}
		})
	}
}

// A sealed envelope is only opened on the route its profile serves. Profile
// resolution answers from the service type alone, so without this a sealed
// speech envelope POSTed to a FREE route — /signature/{chatID},
// /attestation/report — was opened, materialized into multipart and answered in
// the clear on a route that serves no inference. Measured before the fix: a
// 499-byte multipart body with the context marked sealed.
func TestSealedSpeechIsOnlyOpenedOnItsOwnRoute(t *testing.T) {
	for _, tt := range []struct {
		path   string
		opened bool
	}{
		{"/v1/proxy/audio/transcriptions", true},
		{"/v1/proxy/v1/audio/transcriptions", true},
		{"/v1/proxy/audio/transcriptions/", true},
		{"/v1/proxy/audio/transcriptions?foo=bar", true},
		{"/v1/proxy/signature/some-chat-id", false},
		{"/v1/proxy/attestation/report", false},
		{"/v1/proxy/chat/completions", false},
		// A free route with the endpoint's spelling APPENDED. Every row above uses
		// a well-formed path, which is why a suffix match passed five review
		// passes: any path at all, plus the route, ends with the route. These
		// opened, materialized, and marked the context sealed — and traced to the
		// end on a TargetSeparated non-forwarder provider, handleSignatureRoute
		// declines, FreePrefixes matches, and the plain passthrough forwards the
		// decoded audio unbilled with the reply in the clear.
		{"/v1/proxy/signature/audio/transcriptions", false},
		{"/v1/proxy/attestation/audio/transcriptions", false},
		{"/v1/proxy/models/audio/transcriptions", false},
		{"/v1/proxy/chat/completions/audio/transcriptions", false},
		// And the same trick on the spellings the two legitimate rows use, so a
		// fix that only special-cases `/signature/` does not pass.
		{"/v1/proxy/videos/v1/audio/transcriptions", false},
		{"/v1/proxy/embeddings/audio/transcriptions/", false},
	} {
		t.Run(tt.path, func(t *testing.T) {
			f := speechFixture(t)
			req := wire.Request{
				"model":           mustRaw(t, "whisper-large-v3"),
				"response_format": mustRaw(t, "json"),
				"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
			}
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", tt.path, nil)
			ctx.Request.Header.Set("Content-Type", "application/json")

			out, err := unsealOn(f.c, ctx, sealSpeech(t, f, req))
			if tt.opened != (err == nil) {
				t.Fatalf("opened = %v, want %v (err: %v)", err == nil, tt.opened, err)
			}
			if tt.opened {
				return
			}
			// Refused means refused: nothing materialized, nothing marked sealed.
			if strings.HasPrefix(string(out), "--") {
				t.Errorf("the envelope was materialized into multipart on a route that serves no inference: %s", out[:60])
			}
			if sealed, ok := ctx.Get(CtxKeyE2EESealed); ok && sealed == true {
				t.Error("the context was marked sealed on a refused route, so the response path would try to seal")
			}
		})
	}
}

// A filename is a NAME, not a path. Go's ReadForm never uses the client
// filename as a disk path, but a backend that joins it onto an upload directory
// (Werkzeug without secure_filename, several faster-whisper wrappers) does — and
// on the sealed path the broker is the one writing the part header, so it owns
// what goes in it. Refused rather than reduced to a base name, which is this
// file's standing rule: a rewritten name is not the name the client sealed.
func TestSealedSpeechRefusesAPathAsTheFilename(t *testing.T) {
	for _, name := range []string{
		"../../etc/cron.d/x",
		"/etc/passwd",
		"a/b.mp3",
		"..",
		".",
	} {
		t.Run(name, func(t *testing.T) {
			f := speechFixture(t)
			req := wire.Request{
				"model":           mustRaw(t, "cheap-model"),
				"response_format": mustRaw(t, "json"),
				"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
				"filename":        mustRaw(t, name),
			}
			out, err := unsealOn(f.c, speechCtx(), sealSpeech(t, f, req))
			if err == nil {
				t.Fatalf("a path must be refused as a filename; body was:\n%s", out)
			}
			if !strings.Contains(err.Error(), "is a path, not a filename") {
				t.Errorf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// The refused set stays as narrow as it can: an `=` is NOT refused, measured for
// the same reason the backslash is not. `zz=model` is written `name="zz=model"`,
// and a parser that splits on `;` still sees one segment — there is no second
// parameter to read out of it, so there is nothing to refuse.
func TestSealedSpeechAcceptsAnEqualsInAFieldName(t *testing.T) {
	f := speechFixture(t)
	req := wire.Request{
		"model":           mustRaw(t, "cheap-model"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
		`zz=model`:        mustRaw(t, "v"),
	}
	ctx := speechCtx()
	out, err := unsealOn(f.c, ctx, sealSpeech(t, f, req))
	if err != nil {
		t.Fatalf("an `=` in a field name must be forwarded: %v", err)
	}
	// And it did not become a second `model`.
	if got := ExtractModelName(out, ctx.Request.Header.Get("Content-Type")); got != "cheap-model" {
		t.Errorf("model = %q, want cheap-model", got)
	}
}

// A backslash is deliberately NOT refused, and that now covers the path question
// too: on the POSIX upstreams this runs against a backslash is an ordinary
// filename character rather than a separator, so `C:\recordings\a.mp3` is one
// name and is forwarded. Only the forward slash makes it a path.
func TestSealedSpeechAcceptsABackslashInAFilename(t *testing.T) {
	f := speechFixture(t)
	req := wire.Request{
		"model":           mustRaw(t, "cheap-model"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
		"filename":        mustRaw(t, `C:\recordings\a.mp3`),
	}
	ctx := speechCtx()
	out, err := unsealOn(f.c, ctx, sealSpeech(t, f, req))
	if err != nil {
		t.Fatalf("an ordinary Windows-style filename must be forwarded: %v", err)
	}
	_, filename, _ := readForm(t, ctx.Request.Header.Get("Content-Type"), out)
	if filename != `C:\recordings\a.mp3` {
		t.Errorf("filename reached the upstream as %q", filename)
	}
}

// `file` is the name the audio part is written under, so a sealed field of the
// same name materializes TWO parts called `file`. Measured: Go's ReadForm keeps
// both, sorting them by kind, while a backend reading `form["file"]` or taking
// the last match gets the decoy text and transcribes nothing.
//
// Refused rather than skipped: nothing in the profile legitimately seals `file`,
// and silently dropping a field the client sealed is the one outcome a profile
// whose whole claim is "the upstream gets what the client sealed" must not have.
func TestSealedSpeechRefusesAFieldNamedFile(t *testing.T) {
	f := speechFixture(t)
	req := wire.Request{
		"model":           mustRaw(t, "cheap-model"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
		"file":            mustRaw(t, "decoy"),
	}
	ctx := speechCtx()
	out, err := unsealOn(f.c, ctx, sealSpeech(t, f, req))
	if err == nil {
		t.Fatalf("a sealed %q field must be refused; body was:\n%s", speechUpstreamFileField, out)
	}
	if !strings.Contains(err.Error(), "reserved for the materialized audio part") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
}

// §5.3.3: the profile defines no streaming frames, so a streaming request is
// refused rather than answered with a shape the SPEC does not describe. The rule
// is a PERMITTED SET compared by materialized rendering, so every spelling a form
// would read as true fails — including the string and numeric ones a blacklist by
// JSON type let through in the first implementation.
//
// WHICH HALF this test covers, measured rather than assumed: the SENDER's. §5.3.3
// binds both halves, and the enclave's own check (wire's validatePinnedIfPresent,
// reached through OpenRequestFor) is NOT reachable from here — the AAD covers the
// whole cleartext envelope, so any tampering that would put `stream: true` in
// front of the enclave fails the AAD first, and producing a correctly-AAD'd
// non-conforming envelope means reimplementing the sealer. That half guards a
// third-party client that does not implement §5.3.3 (SPEC §12) and is covered by
// the protocol package's tests.
//
// An earlier version of this test looped over the spellings and treated a sealer
// refusal as a pass, which made it assert nothing about either half: the sealer
// refuses all five, so the enclave branch never ran.
func TestSealedSpeechStreamingIsRefusedBySender(t *testing.T) {
	f := speechFixture(t)
	audio := mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio)))
	for _, stream := range []any{true, "true", 1, "1", "yes"} {
		req := wire.Request{
			"model":           mustRaw(t, "whisper-large-v3"),
			"response_format": mustRaw(t, "json"),
			"file_base64":     audio,
			"stream":          mustRaw(t, stream),
		}
		if _, err := wire.SealRequestFor(wire.ProfileSpeech, f.encPub, req, speechSealedFields(req), f.signerAddr, f.clientEphPub); err == nil {
			t.Errorf("stream=%#v sealed; the profile defines no streaming response shape", stream)
			continue
		}
	}
}

// The conditional half of the pin: ABSENCE is compliant, and so is the permitted
// value. An implementation that reused the unconditional machinery would reject
// every conforming request, which is the trap §5.3.3 names.
func TestSealedSpeechAcceptsAbsentAndFalseStream(t *testing.T) {
	f := speechFixture(t)
	audio := mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio)))
	for _, tt := range []struct {
		name string
		req  wire.Request
	}{
		{"absent", wire.Request{
			"model": mustRaw(t, "whisper-large-v3"), "response_format": mustRaw(t, "json"), "file_base64": audio,
		}},
		{"false", wire.Request{
			"model": mustRaw(t, "whisper-large-v3"), "response_format": mustRaw(t, "json"), "file_base64": audio,
			"stream": mustRaw(t, false),
		}},
		// A sender carrying form fields across as strings is doing nothing wrong —
		// the form they came from had no types (§5.3.3).
		{"the string false", wire.Request{
			"model": mustRaw(t, "whisper-large-v3"), "response_format": mustRaw(t, "json"), "file_base64": audio,
			"stream": mustRaw(t, "false"),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := speechCtx()
			out, err := unsealOn(f.c, ctx, sealSpeech(t, f, tt.req))
			if err != nil {
				t.Fatalf("must be accepted: %v", err)
			}
			// And `stream` is DROPPED rather than rendered: a field that is not
			// written cannot be misread, and the values a form parser reads as true
			// are an open set.
			_, _, fields := readForm(t, ctx.Request.Header.Get("Content-Type"), out)
			if v, ok := fields[speechStreamField]; ok {
				t.Errorf("%q was materialized as %v; it is dropped so no rendering of it can read as true", speechStreamField, v)
			}
		})
	}
}

// The materializer's own edges, at the level where they are decidable.
func TestSpeechFormValues(t *testing.T) {
	for _, tt := range []struct {
		name       string
		field      string
		json       string
		wantField  string
		wantValues []string
		wantErr    bool
	}{
		{name: "string", field: "language", json: `"en"`, wantField: "language", wantValues: []string{"en"}},
		{name: "bool", field: "b", json: `true`, wantField: "b", wantValues: []string{"true"}},
		// Shortest round-trip, so an integral value does not reach the upstream as
		// `12.0` where the client wrote `12`.
		{name: "integral number", field: "n", json: `12`, wantField: "n", wantValues: []string{"12"}},
		{name: "fractional number", field: "temperature", json: `0.25`, wantField: "temperature", wantValues: []string{"0.25"}},
		// A number is relayed as the LITERAL the client sealed — decoded with
		// UseNumber, never through float64 — so there is no formatting choice to
		// pin and no precision to lose. These two used to be about 'f' rather than
		// 'g' (which renders 1000000 as "1e+06"); they now hold because nothing is
		// re-rendered at all.
		{name: "a large integral number keeps its literal", field: "n", json: `1000000`, wantField: "n", wantValues: []string{"1000000"}},
		{name: "a small fractional number keeps its literal", field: "n", json: `0.00001`, wantField: "n", wantValues: []string{"0.00001"}},
		// Beyond 2^53, which a float64 round trip silently changes: this value came
		// out as 12345678901234567168. No ProfileSpeech field reaches this range
		// today; the row exists because "the upstream gets what the client sealed"
		// is the profile's whole claim, and a rewritten number breaks it as surely
		// as a rewritten name would.
		{name: "an integer beyond float64 precision is not rounded", field: "n", json: `12345678901234567890`, wantField: "n", wantValues: []string{"12345678901234567890"}},
		// And an exponent the client chose is kept rather than expanded, for the
		// same reason — an unsealed multipart request would relay it verbatim too.
		{name: "an exponent the client wrote is preserved", field: "n", json: `1e3`, wantField: "n", wantValues: []string{"1e3"}},
		// The OpenAI surface's multipart spelling for a repeated field.
		{
			name: "array", field: "timestamp_granularities", json: `["word","segment"]`,
			wantField: "timestamp_granularities[]", wantValues: []string{"word", "segment"},
		},
		{name: "empty array", field: "a", json: `[]`, wantField: "a[]", wantValues: []string{}},
		// No field at all, rather than the four letters: absence is a value the
		// endpoint understands, `"null"` is a string it would try to parse.
		{name: "null", field: "x", json: `null`, wantField: "x", wantValues: nil},
		// Refused rather than guessed: bracket paths, JSON-in-a-field and dotted
		// keys are all in use, so there is no one rendering to pick.
		{name: "object", field: "o", json: `{"a":1}`, wantErr: true},
		{name: "array holding an object", field: "a", json: `[{"a":1}]`, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			field, values, err := speechFormValues(tt.field, json.RawMessage(tt.json))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if field != tt.wantField {
				t.Errorf("field = %q, want %q", field, tt.wantField)
			}
			if len(values) != len(tt.wantValues) {
				t.Fatalf("values = %v, want %v", values, tt.wantValues)
			}
			for i := range values {
				if values[i] != tt.wantValues[i] {
					t.Errorf("values[%d] = %q, want %q", i, values[i], tt.wantValues[i])
				}
			}
		})
	}
}

// The audio field is the one thing the profile cannot do without, and its
// encoding is fixed by §5.3 at STANDARD base64 with padding — not §3's
// base64url-without-padding, because the same field name already has an unsealed
// contract on the router's JSON surface and one name must not have two decoders.
func TestSpeechAudioBytes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		req     wire.Request
		want    string
		wantErr bool
	}{
		{
			name: "standard base64 with padding",
			req:  wire.Request{speechFileField: json.RawMessage(`"` + base64.StdEncoding.EncodeToString([]byte("hi")) + `"`)},
			want: "hi",
		},
		{name: "absent", req: wire.Request{}, wantErr: true},
		{name: "not a string", req: wire.Request{speechFileField: json.RawMessage(`123`)}, wantErr: true},
		{name: "not base64", req: wire.Request{speechFileField: json.RawMessage(`"not!base64"`)}, wantErr: true},
		// Decodes to nothing: an empty audio part would reach the upstream as a
		// request to transcribe silence and be billed for it.
		{name: "empty", req: wire.Request{speechFileField: json.RawMessage(`""`)}, wantErr: true},
		// base64url without padding is §3's encoding for the fields that travel in
		// the clear, and is NOT this field's.
		{
			name:    "base64url without padding",
			req:     wire.Request{speechFileField: json.RawMessage(`"` + base64.RawURLEncoding.EncodeToString([]byte{0xfb, 0xff}) + `"`)},
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := speechAudioBytes(tt.req)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && string(got) != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// §7.3: the response sealed set is NOT a constant. `text` always, plus each of
// `segments` / `words` / `language` the frame carries — a profile-wide constant
// would reject a plain `json` transcription (no segments) or leak a
// `verbose_json` one (segments in the clear). The resolution lives in the wire
// package and this path reaches it through the same prepareFrameForSealing the
// chat and image paths use; these rows are what proves the speech handler is on
// that path rather than beside it.
func TestSealedSpeechResponseSealsWhatTheFrameCarries(t *testing.T) {
	for _, tt := range []struct {
		name       string
		body       string
		wantSealed []string
		// The billable quantity MUST stay cleartext, as EITHER usage.seconds or the
		// top-level duration (§7.3). Billing reads it out of the plaintext, and the
		// router reads it off the wire, so a seal that swallowed it would bill zero.
		cleartext []string
	}{
		{
			name:       "json carries only the transcript",
			body:       `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":12.5},"text":"the transcript"}`,
			wantSealed: []string{"text"},
			cleartext:  []string{"usage"},
		},
		{
			name:       "verbose_json carries segments and an inferred language",
			body:       `{"model":"whisper-large-v3","task":"transcribe","duration":12.5,"language":"english","text":"the transcript","segments":[{"id":0,"text":"the transcript"}]}`,
			wantSealed: []string{"language", "segments", "text"},
			cleartext:  []string{"duration"},
		},
		{
			name:       "word granularity adds words",
			body:       `{"model":"whisper-large-v3","duration":1.0,"text":"hi","segments":[],"words":[{"word":"hi"}]}`,
			wantSealed: []string{"segments", "text", "words"},
			cleartext:  []string{"duration"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			ctx := newGinCtx()
			ctx.Set(CtxKeyE2EESealed, true)
			ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
			ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
			ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

			out, isSealed, _, err := f.c.maybeSealNonStreamResponse(ctx, []byte(tt.body))
			if err != nil {
				t.Fatalf("maybeSealNonStreamResponse: %v", err)
			}
			if !isSealed {
				t.Fatal("a sealed request must get a sealed response")
			}

			var frame map[string]json.RawMessage
			if err := json.Unmarshal(out, &frame); err != nil {
				t.Fatalf("sealed frame is not a JSON object: %v", err)
			}
			for _, field := range tt.wantSealed {
				if _, ok := frame[field]; ok {
					t.Errorf("%q is still in the frame's cleartext half", field)
				}
			}
			for _, field := range tt.cleartext {
				if _, ok := frame[field]; !ok {
					t.Errorf("%q must stay cleartext — it is the billable quantity (§7.3)", field)
				}
			}

			// And it opens, so the sealing is real rather than a deletion.
			opened, err := wire.OpenResponseFor(wire.ProfileSpeech, f.clientEphSk, frame)
			if err != nil {
				t.Fatalf("a conforming client must be able to open it: %v", err)
			}
			for _, field := range tt.wantSealed {
				if _, ok := opened[field]; !ok {
					t.Errorf("%q did not come back out of the seal", field)
				}
			}
		})
	}
}

// One request must materialize to one field order. Go's map iteration is
// randomized, so without the sort the forwarded bytes — and anything downstream
// that hashes them — differ run to run for identical input.
func TestSpeechMaterializationFieldOrderIsStable(t *testing.T) {
	f := speechFixture(t)
	req := wire.Request{
		"model":           mustRaw(t, "whisper-large-v3"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
		"language":        mustRaw(t, "en"),
		"prompt":          mustRaw(t, "a hint"),
		"temperature":     mustRaw(t, 0.2),
	}

	order := func() []string {
		ctx := speechCtx()
		out, err := unsealOn(f.c, ctx, sealSpeech(t, f, req))
		if err != nil {
			t.Fatalf("MaybeUnsealRequest: %v", err)
		}
		_, params, err := mime.ParseMediaType(ctx.Request.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("Content-Type: %v", err)
		}
		var names []string
		r := multipart.NewReader(bytes.NewReader(out), params["boundary"])
		for {
			part, err := r.NextPart()
			if err == io.EOF { //nolint:errorlint // a bare io.EOF is the clean end of parts
				break
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			names = append(names, part.FormName())
			if _, err := io.Copy(io.Discard, part); err != nil {
				t.Fatalf("drain part: %v", err)
			}
		}
		return names
	}

	first := order()
	// Repeated, because one run cannot distinguish a sort from a map that happened
	// to iterate that way.
	for i := 0; i < 8; i++ {
		if got := order(); !slices.Equal(got, first) {
			t.Fatalf("field order varies between materializations: %v then %v", first, got)
		}
	}
	// The audio leads, as a real client sends it; the rest are sorted.
	rest := first[1:]
	if !slices.IsSorted(rest) {
		t.Errorf("fields after the audio are not sorted: %v", rest)
	}
}

// The handler WIRING, not the sealer. maybeSealNonStreamResponse is covered
// above at unit level, and that is structurally unable to catch this handler
// failing to use the result: two mutations — never sealing at all, and writing
// the plaintext transcript instead of the sealed frame — passed every test in
// this file until this one existed. The same shape as PR 1's Content-Type gap,
// one layer up.
func TestSpeechHandlerWritesTheSealedFrame(t *testing.T) {
	f := speechFixture(t)
	// TargetSeparated so the signing RPC is out of scope here, and whitelisted so
	// billing is skipped — what is under test is seal-then-write.
	f.c.Service.TargetSeparated = true
	f.c.reconciliationDB = &mockReconciliationDB{}

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

	const transcript = "the transcript nobody else may read"
	upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":12.5},"text":"` + transcript + `"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	}

	if err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
		t.Fatalf("handleNonStreamingSpeechToText: %v", err)
	}

	written := rec.Body.Bytes()
	if bytes.Contains(written, []byte(transcript)) {
		t.Fatal("the plaintext transcript reached the client on a sealed turn")
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(written, &frame); err != nil {
		t.Fatalf("what was written is not a JSON object: %v", err)
	}
	if _, ok := frame[e2eeBodyMarker]; !ok {
		t.Fatalf("what was written carries no %q envelope, so it was not sealed: %s", e2eeBodyMarker, written)
	}
	// The billable quantity stays cleartext (§7.3) — billing and the router both
	// read it off the frame.
	if _, ok := frame["usage"]; !ok {
		t.Error("usage must stay cleartext")
	}
	opened, err := wire.OpenResponseFor(wire.ProfileSpeech, f.clientEphSk, frame)
	if err != nil {
		t.Fatalf("a conforming client must be able to open it: %v", err)
	}
	var got string
	if err := json.Unmarshal(opened["text"], &got); err != nil {
		t.Fatalf("unmarshal the opened transcript: %v", err)
	}
	if got != transcript {
		t.Errorf("opened transcript = %q, want %q", got, transcript)
	}
}

// The §8 signature must reach the client on a sealed turn WHATEVER the provider
// topology. chat and image already relax the ZG-Res-Key / signing gate to
// `... || e2eeSealed`; speech kept a bare `!TargetSeparated`, so on a
// TargetSeparated or centralized provider a sealed transcription got no
// signature at all and an E2EE client had a sealed response it could not verify.
//
// The PR's own note — "no test for the signed text, because the fixture runs
// TargetSeparated" — was the symptom: that is exactly the configuration where
// signing did not run.
func TestSealedSpeechIsSignedOnEveryProviderTopology(t *testing.T) {
	for _, tt := range []struct {
		name            string
		targetSeparated bool
	}{
		{"in-network", false},
		{"TargetSeparated", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			f.c.Service.TargetSeparated = tt.targetSeparated
			f.c.reconciliationDB = &mockReconciliationDB{}

			rec := httptest.NewRecorder()
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			ctx.Set(CtxKeyE2EESealed, true)
			ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
			ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
			ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

			upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"secret"}`
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(upstream)),
			}
			if err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
				t.Fatalf("handleNonStreamingSpeechToText: %v", err)
			}

			// The client needs the handle...
			chatKey := rec.Header().Get("ZG-Res-Key")
			if chatKey == "" {
				t.Fatal("no ZG-Res-Key on a sealed turn: the client cannot fetch the §8 signature")
			}
			// ...and the handle must resolve to a signature, or it is a promise of
			// nothing.
			cached, ok := f.c.svcCache.Get(f.c.chatCacheKey(chatKey))
			if !ok {
				t.Fatal("ZG-Res-Key was emitted but no signature was cached for it")
			}
			sig, ok := cached.(ChatSignature)
			if !ok {
				t.Fatalf("cached value is %T, want ChatSignature", cached)
			}
			// §8 binds the ON-WIRE ciphertext, so the signed text must not be a
			// digest of the plaintext transcript.
			if sig.Text == "" {
				t.Error("the signed text is empty")
			}
			if strings.Contains(sig.Text, "secret") {
				t.Error("the signed text carries the plaintext transcript")
			}
		})
	}
}

// A sealed request must never take the streaming branch, and the reason it could
// is that the branch was chosen by a substring scan over the materialized
// multipart rather than by the protocol. handleStreamingSpeechToText is
// E2EE-unaware and forwards the transcript line by line in the clear.
func TestSealedSpeechNeverTakesTheStreamingBranch(t *testing.T) {
	f := speechFixture(t)
	f.c.Service.TargetSeparated = true
	f.c.reconciliationDB = &mockReconciliationDB{}

	// A prompt a user could plausibly dictate, carrying both substrings the old
	// detector scanned for. Sealed, so it is the enclave that materializes it.
	const decoy = "the form field is written name=\"stream\" and the value is\ntrue"
	sealedBody := sealSpeech(t, f, wire.Request{
		"model":           mustRaw(t, "whisper-large-v3"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
		"prompt":          mustRaw(t, decoy),
	})

	unsealCtx := speechCtx()
	materialized, err := unsealOn(f.c, unsealCtx, sealedBody)
	if err != nil {
		t.Fatalf("MaybeUnsealRequest: %v", err)
	}
	// The premise: the decoy really is in the body the handler will inspect.
	if !bytes.Contains(materialized, []byte(`name="stream"`)) {
		t.Fatal("fixture no longer carries the decoy, so it proves nothing")
	}

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = unsealCtx.Request
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

	const transcript = "the transcript nobody else may read"
	upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"` + transcript + `"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	}

	// Through the DISPATCH, not the non-streaming handler directly — the choice of
	// branch is what is under test.
	if err := f.c.handleSpeechToTextResponse(ctx, resp, model.User{}, "", materialized, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
		t.Fatalf("handleSpeechToTextResponse: %v", err)
	}

	written := rec.Body.Bytes()
	if bytes.Contains(written, []byte(transcript)) {
		t.Fatal("the plaintext transcript reached the client: the streaming branch was taken on a sealed turn")
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(written, &frame); err != nil {
		t.Fatalf("what was written is not a sealed JSON frame: %v", err)
	}
	if _, ok := frame[e2eeBodyMarker]; !ok {
		t.Fatalf("what was written carries no %q envelope: %s", e2eeBodyMarker, written)
	}
}

// The other side of the dispatch: an UNSEALED streaming request must still
// stream. Failing closed for sealed traffic must not cost real streaming STT
// clients their branch — and nothing covered that until a mutation inverting the
// condition (`e2eeSealed && ...`) survived every test in this file.
//
// The branches are told apart by whether the response was FLUSHED: the streaming
// handler goes through ctx.Stream, which flushes per line; the non-streaming one
// does a single plain Write.
func TestUnsealedStreamingSpeechStillStreams(t *testing.T) {
	body, contentType := transcriptionBody(t, func(w *multipart.Writer) {
		if err := w.WriteField("stream", "true"); err != nil {
			t.Fatalf("WriteField: %v", err)
		}
	})

	for _, tt := range []struct {
		name        string
		sealed      bool
		wantFlushed bool
	}{
		{"unsealed stream=true streams", false, true},
		// And the sealed case does not, however the body reads.
		{"sealed never streams", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			f.c.reconciliationDB = &mockReconciliationDB{}

			// ctx.Stream needs a CloseNotifier, which the bare recorder is not —
			// and the streaming branch reaching that requirement is itself part of
			// what distinguishes the two paths.
			rec := httptest.NewRecorder()
			w := &closeNotifyRecorder{ResponseRecorder: rec, closed: make(chan bool, 1)}
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			ctx.Request.Header.Set("Content-Type", contentType)
			if tt.sealed {
				ctx.Set(CtxKeyE2EESealed, true)
				ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
				ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
				ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))
			}

			upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"hi"}`
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(upstream)),
			}
			// Errors are not the subject here — which branch ran is.
			_ = f.c.handleSpeechToTextResponse(ctx, resp, model.User{}, "", body, model.Request{IsWhitelisted: true, RequestHash: "req-1"})

			if rec.Flushed != tt.wantFlushed {
				t.Errorf("flushed = %v, want %v (flushed means the streaming branch ran)", rec.Flushed, tt.wantFlushed)
			}
		})
	}
}

// When the frame CANNOT be sealed, the transcript must not be forwarded anyway.
//
// This is reachable, not hypothetical: `response_format=text` (and srt/vtt) makes
// the upstream answer with a bare transcript rather than a JSON object, and
// maybeSealNonStreamResponse refuses a non-object body fail-closed. Erroring the
// request is the right answer — a sealed client that asked for a plaintext format
// asked for two incompatible things — but only if the handler honours the refusal.
// A mutation that dropped the `sealErr != nil` arm and fell through with the
// plaintext `body` survived every other test here.
func TestSealedSpeechFailsClosedWhenTheFrameCannotBeSealed(t *testing.T) {
	f := speechFixture(t)
	f.c.Service.TargetSeparated = true
	f.c.reconciliationDB = &mockReconciliationDB{}
	// Seeded because the mutant this test exists to kill runs ON past the seal into
	// the plaintext-billing fallback, and an unseeded cache makes that path panic on
	// a nil cache instead of reaching the assertion below. A panic and a failed
	// assertion are not the same result: the second proves the transcript was
	// forwarded, the first only proves the fixture is thin.
	f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
	f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

	const transcript = "the transcript nobody else may read"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/plain"}},
		Body:       io.NopCloser(strings.NewReader(transcript)),
	}

	err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"})
	if err == nil {
		t.Error("a seal failure on a sealed turn must fail the request")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(transcript)) {
		t.Fatalf("the plaintext transcript reached the client after the seal failed: %s", rec.Body.Bytes())
	}
	// And no dangling handle. ZG-Res-Key is set before the body is read, so a
	// fail-closed arm that leaves it in place hands the client a chatID that will
	// never resolve — the same "do not publish a handle that resolves to nothing"
	// rule the sign-before-flush ordering enforces, one error path over.
	if got := rec.Header().Get("ZG-Res-Key"); got != "" {
		t.Errorf("ZG-Res-Key = %q on a failed sealed turn; the signature it names will never exist", got)
	}
}

// §7.3 requires a numeric cleartext duration, and real upstreams often send
// none. The shapes below are what whisper-1, self-hosted faster-whisper and
// gpt-4o-transcribe actually return, measured against the pinned protocol
// package — so sealing demands MORE of an upstream than proxying does, and
// this file's own updateSpeechToTextFallback exists because upstreams so often
// report no usage.
//
// Fail-closed is right (a synthesized duration would have §8 sign a number the
// model never produced), so what is under test is that the refusal is attributed
// UPSTREAM — the transcript was produced and the provider's shape is what makes
// it unusable, so it must not land in the broker's alert bucket.
//
// The attribution is taken at the SEAL FAILURE, not by a pre-check restating
// §7.3. There was such a pre-check and it was a strict subset: the last three
// rows below are shapes that walked straight past it and were then refused with
// no attribution at all. A second copy of a rule is a subset of it by default.
func TestSealedSpeechRefusesAnUnbillableUpstreamShape(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		// refused: does the request fail, and with the duration-specific error
		// attributed upstream?
		refused bool
	}{
		{"no usage at all (whisper-1, response_format=json)", `{"text":"hello"}`, true},
		{"token usage, no seconds (gpt-4o-transcribe)", `{"text":"hello","usage":{"type":"tokens","input_tokens":14,"output_tokens":4,"total_tokens":18}}`, true},
		// A quoted string that is not a JSON number stays refused: the broker
		// writes the upstream's value as a number (speechNumericQuantityEncoding)
		// only when the string IS one, so there is no value here it could vouch
		// for. The quoted NUMBER cases are served, in
		// TestSealedSpeechSealsAQuotedDurationAsANumber.
		{"duration as a quoted non-number", `{"text":"hello","duration":"abc"}`, true},
		{"duration as a quoted infinity", `{"text":"hello","duration":"Inf"}`, true},
		{"duration as a quoted hex float", `{"text":"hello","duration":"0x1p2"}`, true},
		{"duration as an empty string", `{"text":"hello","duration":""}`, true},
		// Rewritten to -1, and then refused by the sealer as negative: the range
		// check stays in the protocol package.
		{"duration as a quoted negative", `{"text":"hello","duration":"-1"}`, true},
		// The three the removed pre-check let through, measured one by one.
		{"a negative duration", `{"text":"hello","duration":-1}`, true},
		{"two locators that disagree", `{"text":"hello","duration":3.5,"usage":{"seconds":9.9}}`, true},
		{"a null usage.seconds beside a valid duration", `{"text":"hello","duration":3.5,"usage":{"seconds":null}}`, true},
		// A non-object `usage` the pre-check DID catch, kept so the class stays covered.
		{"a non-object usage", `{"text":"hello","usage":3.5}`, true},
		// And the shapes that DO satisfy §7.3 must still go through, or the guard
		// would be a blanket refusal rather than a shape check.
		{"numeric usage.seconds", `{"text":"hello","usage":{"type":"duration","seconds":3.2}}`, false},
		{"numeric top-level duration", `{"text":"hello","duration":3.2}`, false},
		// A genuine ZERO is a value §7.3 accepts, but it no longer reaches the
		// sealer: the broker answers it with 400 audio_too_short first, in
		// TestEmptyAudioIsRefusedAsAudioTooShort.
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			f.c.Service.TargetSeparated = true
			f.c.reconciliationDB = &mockReconciliationDB{}
			f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
			f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

			rec := httptest.NewRecorder()
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			ctx.Set(CtxKeyE2EESealed, true)
			ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
			ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
			ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}
			err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"})

			if !tt.refused {
				if err != nil {
					t.Fatalf("a §7.3-conforming shape must be served, got: %v", err)
				}
				// Served means sealed, not passed through in the clear.
				if bytes.Contains(rec.Body.Bytes(), []byte("hello")) {
					t.Errorf("the plaintext transcript reached the client: %s", rec.Body.Bytes())
				}
				return
			}

			if err == nil {
				t.Fatal("an upstream shape with no cleartext duration must be refused")
			}
			if bytes.Contains(rec.Body.Bytes(), []byte("hello")) {
				t.Errorf("the plaintext transcript reached the client: %s", rec.Body.Bytes())
			}
			// The sealer's own message, which names the exact problem more precisely
			// than the removed pre-check did — asserted as a class rather than
			// verbatim, so the protocol package may reword it.
			if !strings.Contains(err.Error(), "seal response:") {
				t.Errorf("the refusal did not come from sealing: %v", err)
			}
			// Attributed upstream. Without the override resolveFailureSource returns
			// "broker" for an un-flagged 4xx, which would fire the broker alert for a
			// provider degradation.
			src, _ := ctx.Get(monitor.CtxKeyFailureSource)
			if src != monitor.FailureSourceUpstream {
				t.Errorf("failure source = %v, want %q", src, monitor.FailureSourceUpstream)
			}
			// And the status agrees with the attribution. This was a 400, which
			// everything that classifies by status — the router, the gateway,
			// dashboards — read as the caller's fault for a valid request whose
			// upstream response could not be relayed.
			if rec.Code != http.StatusBadGateway {
				t.Errorf("status = %d, want %d: the caller's request was valid, the upstream's response is what failed", rec.Code, http.StatusBadGateway)
			}
		})
	}
}

// The production shape: vLLM's verbose_json types `duration` as a string, so
// both mainnet whisper providers send it quoted on every verbose_json response
// (bodies below are verbatim from the staging providers, which run the same
// build). Sealing refused all of them — 64 requests in ten minutes on mainnet —
// after the transcription had already run. The broker now writes the value as
// the JSON number §7.3 requires, and must do so without changing the number:
// the cleartext the router bills on is compared here as a literal, not a float.
func TestSealedSpeechSealsAQuotedDurationAsANumber(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		// locator and want: where the cleartext quantity must end up, and the
		// exact literal it must carry there.
		locator    func(frame map[string]json.RawMessage) json.RawMessage
		want       string
		transcript string
	}{
		{
			name:       "vLLM verbose_json",
			body:       `{"duration":"0.05","language":"en","segments":[{"avg_logprob":-0.968432346979777,"compression_ratio":0.3333333333333333,"end":0.62,"id":0,"no_speech_prob":null,"seek":0,"start":0,"temperature":0,"text":" you","tokens":[291]}],"text":" you","words":null}`,
			locator:    func(f map[string]json.RawMessage) json.RawMessage { return f["duration"] },
			want:       "0.05",
			transcript: " you",
		},
		{
			name: "a quoted usage.seconds",
			body: `{"text":"hello","usage":{"type":"duration","seconds":"12.5"}}`,
			locator: func(f map[string]json.RawMessage) json.RawMessage {
				var u map[string]json.RawMessage
				_ = json.Unmarshal(f["usage"], &u)
				return u["seconds"]
			},
			want:       "12.5",
			transcript: "hello",
		},
		{
			// Both locators quoted and agreeing: both rewritten, so the agreement
			// rule compares two numbers rather than refusing a string.
			name:       "both locators quoted",
			body:       `{"text":"hello","duration":" 3.0 ","usage":{"type":"duration","seconds":"3"}}`,
			locator:    func(f map[string]json.RawMessage) json.RawMessage { return f["duration"] },
			want:       "3.0",
			transcript: "hello",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := speechFixture(t)
			f.c.Service.TargetSeparated = true
			f.c.reconciliationDB = &mockReconciliationDB{}

			rec := httptest.NewRecorder()
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			ctx.Set(CtxKeyE2EESealed, true)
			ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
			ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
			ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}
			if err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
				t.Fatalf("a quoted JSON number must be sealed as a number, got: %v", err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.Bytes())
			}

			var frame map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &frame); err != nil {
				t.Fatalf("what was written is not a JSON object: %v", err)
			}
			if _, ok := frame[e2eeBodyMarker]; !ok {
				t.Fatalf("not sealed: %s", rec.Body.Bytes())
			}
			if got := string(tt.locator(frame)); got != tt.want {
				t.Errorf("cleartext quantity = %s, want the JSON number %s", got, tt.want)
			}
			// The conforming client half (§7.3 is enforced on both sides) must open
			// it, and get the transcript the upstream produced.
			opened, err := wire.OpenResponseFor(wire.ProfileSpeech, f.clientEphSk, frame)
			if err != nil {
				t.Fatalf("a conforming client must be able to open it: %v", err)
			}
			var text string
			if err := json.Unmarshal(opened["text"], &text); err != nil {
				t.Fatalf("unmarshal the opened transcript: %v", err)
			}
			if text != tt.transcript {
				t.Errorf("opened transcript = %q, want %q", text, tt.transcript)
			}
		})
	}
}

// Empty audio is refused with 400 audio_too_short, not served.
//
// vLLM transcribes a clip with no samples and reports zero seconds for it:
// `usage.seconds: 0` on json, `"duration": "0.0"` on verbose_json. What it
// returns as the transcript is a hallucination (" you"), and sealed, the zero
// reached the router as a quantity it would not bill — 34 of the mainnet 502s.
// OpenAI refuses audio under 0.1s with 400 audio_too_short; so does the broker
// now, for a reported zero, on both paths.
//
// ZG-Res-Key is emitted on every row (TargetSeparated is off, so even the
// unsealed path sets it), so its absence afterwards is the refusal dropping it.
func TestEmptyAudioIsRefusedAsAudioTooShort(t *testing.T) {
	const (
		vllmJSON        = `{"text":" you","usage":{"type":"duration","seconds":0}}`
		vllmVerboseJSON = `{"duration":"0.0","language":"en","segments":[],"text":" you","words":null}`
		numericDuration = `{"text":" you","duration":0}`
	)
	for _, sealed := range []bool{false, true} {
		for _, whitelisted := range []bool{true, false} {
			for _, tt := range []struct{ name, body string }{
				{"vLLM json", vllmJSON},
				{"vLLM verbose_json", vllmVerboseJSON},
				{"numeric zero duration", numericDuration},
			} {
				name := fmt.Sprintf("sealed=%v/whitelisted=%v/%s", sealed, whitelisted, tt.name)
				t.Run(name, func(t *testing.T) {
					f := speechFixture(t)
					rdb := &mockReconciliationDB{}
					f.c.reconciliationDB = rdb
					f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
					f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

					rec := httptest.NewRecorder()
					gin.SetMode(gin.TestMode)
					ctx, _ := gin.CreateTestContext(rec)
					ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
					if sealed {
						ctx.Set(CtxKeyE2EESealed, true)
						ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
						ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
						ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))
					}

					resp := &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tt.body)),
					}
					reqModel := model.Request{IsWhitelisted: whitelisted, RequestHash: "req-1", InputFee: "0"}

					// A non-whitelisted request that reaches billing dereferences the
					// unset *db.DB. Caught, so the row fails on the assertion that
					// names it rather than taking the package down.
					var err error
					func() {
						defer func() {
							if r := recover(); r != nil {
								t.Fatalf("an empty transcription reached billing: %v", r)
							}
						}()
						err = f.c.handleNonStreamingSpeechToText(ctx, resp, nil, reqModel)
					}()

					if !stderrors.Is(err, errSpeechAudioTooShort) {
						t.Fatalf("err = %v, want errSpeechAudioTooShort", err)
					}
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.Bytes())
					}
					var got struct {
						Error struct {
							Message string `json:"message"`
							Type    string `json:"type"`
							Param   string `json:"param"`
							Code    string `json:"code"`
						} `json:"error"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
						t.Fatalf("the refusal is not a JSON error object: %v: %s", err, rec.Body.Bytes())
					}
					if got.Error.Code != speechAudioTooShortCode || got.Error.Type != "invalid_request_error" || got.Error.Param != "file" || got.Error.Message == "" {
						t.Errorf("error = %+v, want code %q, type invalid_request_error, param file, a message", got.Error, speechAudioTooShortCode)
					}
					// No transcript, sealed or in the clear.
					var top map[string]json.RawMessage
					_ = json.Unmarshal(rec.Body.Bytes(), &top)
					if len(top) != 1 || bytes.Contains(rec.Body.Bytes(), []byte(e2eeBodyMarker)) || bytes.Contains(rec.Body.Bytes(), []byte(`" you"`)) {
						t.Errorf("the refusal carries more than the error: %s", rec.Body.Bytes())
					}
					if key := rec.Header().Get("ZG-Res-Key"); key != "" {
						t.Errorf("ZG-Res-Key = %q on a refusal: a handle to a signature that will never exist", key)
					}
					// The caller's error, not the provider's: an upstream or broker
					// attribution would count against the provider's health.
					if src, _ := ctx.Get(monitor.CtxKeyFailureSource); src != monitor.FailureSourceClient {
						t.Errorf("failure source = %v, want %q", src, monitor.FailureSourceClient)
					}
					if ignore, _ := ctx.Get("ignoreError"); ignore != true {
						t.Errorf("ignoreError = %v, want true: a client error is not a broker error", ignore)
					}
					// It hit the upstream, so a whitelisted one is still counted for
					// reconciliation, as the served path counts a zero-second request.
					wantRows := 0
					if whitelisted {
						wantRows = 1
					}
					if len(rdb.calls) != wantRows {
						t.Fatalf("reconciliation rows = %d, want %d", len(rdb.calls), wantRows)
					}
					if whitelisted {
						row := rdb.calls[0]
						if row.RequestCount != 1 || row.InputCount != 0 || row.Unit != constant.BillingUnitSeconds {
							t.Errorf("reconciliation row = %+v, want one request of zero seconds", row)
						}
					}
				})
			}
		}
	}
}

// Short is not empty: 0.05s of audio is reported as such and served. vLLM's
// json rounds it UP to one second, so only the exact zero is refused.
func TestShortAudioIsStillServed(t *testing.T) {
	for _, body := range []string{
		`{"duration":"0.05","language":"en","segments":[],"text":" you","words":null}`,
		`{"text":" you","usage":{"type":"duration","seconds":1}}`,
	} {
		t.Run(body, func(t *testing.T) {
			f := speechFixture(t)
			f.c.Service.TargetSeparated = true
			f.c.reconciliationDB = &mockReconciliationDB{}

			rec := httptest.NewRecorder()
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
			if err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
				t.Fatalf("short audio must be served: %v", err)
			}
			if rec.Code != http.StatusOK || rec.Body.String() != body {
				t.Errorf("status %d, body %s: want 200 and the upstream body", rec.Code, rec.Body.Bytes())
			}
		})
	}
}

// What counts as a report of zero seconds: exact zero at every locator present,
// and nothing that could be read as audio having been processed.
func TestSpeechReportsNoAudio(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want bool
	}{
		{"vLLM json", `{"text":" you","usage":{"type":"duration","seconds":0}}`, true},
		{"vLLM verbose_json", `{"duration":"0.0","segments":[],"text":" you","words":null}`, true},
		{"numeric duration", `{"duration":0}`, true},
		{"quoted usage.seconds", `{"usage":{"seconds":" 0 "}}`, true},
		{"both locators zero", `{"duration":0.0,"usage":{"seconds":"0"}}`, true},
		{"zero token counts beside zero seconds", `{"usage":{"seconds":0,"input_tokens":0,"output_tokens":0,"total_tokens":0}}`, true},
		{"null usage beside a zero duration", `{"duration":0,"usage":null}`, true},

		{"short audio", `{"duration":"0.05"}`, false},
		{"rounded-up seconds", `{"usage":{"seconds":1}}`, false},
		{"a positive locator beside a zero one", `{"duration":0,"usage":{"seconds":3}}`, false},
		{"a negative duration", `{"duration":-1}`, false},
		{"tokens counted beside zero seconds", `{"usage":{"seconds":0,"input_tokens":14}}`, false},
		{"tokens counted beside a zero duration", `{"duration":0,"usage":{"total_tokens":5}}`, false},
		{"token usage alone", `{"usage":{"type":"tokens","input_tokens":0,"output_tokens":0}}`, false},
		{"null duration", `{"duration":null}`, false},
		{"empty-string duration", `{"duration":""}`, false},
		{"non-numeric duration", `{"duration":"abc"}`, false},
		{"quoted infinity", `{"duration":"Inf"}`, false},
		{"a non-number beside a zero", `{"duration":"abc","usage":{"seconds":0}}`, false},
		{"a null seconds beside a zero duration", `{"duration":0,"usage":{"seconds":null}}`, false},
		{"a non-object usage", `{"duration":0,"usage":3.5}`, false},
		{"no locator", `{"text":" you"}`, false},
		{"not an object", `[0]`, false},
		{"null", `null`, false},
		{"not JSON", `0`, false},
		{"plain text", ` you`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := speechReportsNoAudio([]byte(tt.body)); got != tt.want {
				t.Errorf("speechReportsNoAudio(%s) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}

// The rewrite itself: only the two locators, only a JSON number literal, the
// literal kept verbatim, and everything else left as the upstream sent it.
func TestSpeechNumericQuantityEncoding(t *testing.T) {
	for _, tt := range []struct {
		name, in, want string
	}{
		// Nothing to rewrite returns the input byte for byte — not a re-marshal
		// that happens to be equivalent.
		{"already numeric", `{"text":"a",  "duration":3.2}`, `{"text":"a",  "duration":3.2}`},
		{"no locator at all", `{"text":"a"}`, `{"text":"a"}`},
		{"not an object", `[1,2]`, `[1,2]`},
		{"not JSON", `hello`, `hello`},
		{"null usage left for the sealer to refuse", `{"usage":null}`, `{"usage":null}`},
		{"non-number strings left for the sealer to refuse", `{"duration":"Inf"}`, `{"duration":"Inf"}`},
		{"a quoted JSON value that is not a number", `{"duration":"true"}`, `{"duration":"true"}`},
		{"two numbers in one string", `{"duration":"1 2"}`, `{"duration":"1 2"}`},
		{"other usage keys are not rewritten", `{"usage":{"input_tokens":"7"}}`, `{"usage":{"input_tokens":"7"}}`},

		// The literal is kept, not re-rendered through a float.
		{"duration", `{"duration":"3.0","text":"a"}`, `{"duration":3.0,"text":"a"}`},
		{"exponent", `{"duration":"1e3"}`, `{"duration":1e3}`},
		{"surrounding whitespace", `{"duration":"  0.05\n"}`, `{"duration":0.05}`},
		{"usage.seconds, siblings kept", `{"usage":{"type":"duration","seconds":"12"}}`, `{"usage":{"seconds":12,"type":"duration"}}`},
		// Not HTML-escaped: a transcript that says "<b> & </b>" keeps its bytes.
		{"html in an untouched field", `{"duration":"1","text":"<b> & </b>"}`, `{"duration":1,"text":"<b> & </b>"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(speechNumericQuantityEncoding([]byte(tt.in))); got != tt.want {
				t.Errorf("speechNumericQuantityEncoding(%s) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

// signatureProbeWriter runs a probe at the moment of the FIRST Write, which is
// the only place an ordering property like "signed before flushed" can be
// asserted. Reading the cache after the handler returns cannot see it: the
// signature is there either way by then, which is exactly why the ordering bug
// survived the test that checks it.
type signatureProbeWriter struct {
	gin.ResponseWriter
	probe func()
	fired bool
}

func (w *signatureProbeWriter) Write(b []byte) (int, error) {
	if !w.fired {
		w.fired = true
		w.probe()
	}
	return w.ResponseWriter.Write(b)
}

// warnCapturingLogger records Warn calls and discards everything else, so a test
// can assert on a log line that is the only observable difference between two
// otherwise equivalent behaviours.
type warnCapturingLogger struct {
	*testAsyncLoggerImpl
	warns []string
}

func (l *warnCapturingLogger) Warn(args ...interface{}) {
	l.warns = append(l.warns, fmt.Sprint(args...))
}

func (l *warnCapturingLogger) Warnf(format string, args ...interface{}) {
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}

// A sealed turn must have its §8 signature cached BEFORE the frame is flushed.
//
// The client learns the chatID from ZG-Res-Key, which goes out with the flushed
// headers, so a sealed client that immediately fetches
// GET /v1/proxy/signature/{chatID} would otherwise race a cache write ~70 lines
// later and get a 404 on the signature it cannot proceed without (issue #619).
// Chat and image both already sign before the write and say so; speech signed
// after it.
func TestSealedSpeechSignsBeforeFlushingTheFrame(t *testing.T) {
	// Both topologies: the ordering must hold on each, and the `!signedEarly`
	// guard is only OBSERVABLE on the in-network one — where TargetSeparated is
	// false the unsealed gate would also be true, so a missing guard runs the
	// second signing call. On a TargetSeparated provider that gate is false
	// anyway and the guard makes no difference, which is exactly how a
	// single-topology version of this test let the mutation survive.
	for _, targetSeparated := range []bool{false, true} {
		name := "in-network"
		if targetSeparated {
			name = "TargetSeparated"
		}
		t.Run(name, func(t *testing.T) {
			runSealedSpeechFlushOrderCase(t, targetSeparated)
		})
	}
}

func runSealedSpeechFlushOrderCase(t *testing.T, targetSeparated bool) {
	t.Helper()
	f := speechFixture(t)
	logger := &warnCapturingLogger{testAsyncLoggerImpl: &testAsyncLoggerImpl{}}
	f.c.logger = logger
	f.c.Service.TargetSeparated = targetSeparated
	f.c.reconciliationDB = &mockReconciliationDB{}
	f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
	f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", "/v1/proxy/audio/transcriptions", nil)
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

	var keyAtFlush string
	var resolvedAtFlush bool
	ctx.Writer = &signatureProbeWriter{ResponseWriter: ctx.Writer, probe: func() {
		keyAtFlush = ctx.Writer.Header().Get("ZG-Res-Key")
		if keyAtFlush != "" {
			_, resolvedAtFlush = f.c.svcCache.Get(f.c.chatCacheKey(keyAtFlush))
		}
	}}

	upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"hi"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	}
	if err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
		t.Fatalf("handleNonStreamingSpeechToText: %v", err)
	}

	if keyAtFlush == "" {
		t.Fatal("no ZG-Res-Key on the flushed headers")
	}
	if !resolvedAtFlush {
		t.Error("the §8 signature was not cached when the sealed frame was flushed: a client reading ZG-Res-Key and fetching it immediately races the cache write")
	}
	// And the unsealed branch must not run a SECOND time for this turn. That
	// second call passes an empty e2eeSignedText, which signChatResponse's sealed
	// arm answers by warning "no signable content" and returning without touching
	// the cache — so the damage is not a wrong signature but a warning that flatly
	// contradicts what happened, on every sealed transcription. It is the only
	// observable difference the `!signedEarly` guard makes, which is why it is
	// asserted on the log rather than on the cache.
	for _, w := range logger.warns {
		if strings.Contains(w, "no signable content") {
			t.Errorf("the unsealed signing branch ran for a sealed turn: %q", w)
		}
	}
}

// And a signing failure on a sealed turn must fail the request, not be logged
// past. Signed after the write it could only ever be logged — the frame is
// already on the wire and the client holds a response it can never verify.
func TestSealedSpeechFailsClosedWhenSigningFails(t *testing.T) {
	f := speechFixture(t)
	f.c.Service.TargetSeparated = true
	f.c.reconciliationDB = &mockReconciliationDB{}
	f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
	f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)
	// No signer: SignHash refuses, which is the deployment fault this guards.
	f.c.teeService.ProviderSigner = nil

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", "/v1/proxy/audio/transcriptions", nil)
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

	const transcript = "the transcript nobody else may read"
	upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"` + transcript + `"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	}
	err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"})
	if err == nil {
		t.Error("a signing failure on a sealed turn must fail the request")
	}
	// The whole point of signing first: nothing verifiable-less went out.
	if body := rec.Body.Bytes(); bytes.Contains(body, []byte(e2eeBodyMarker)) {
		t.Errorf("a sealed frame was flushed although signing failed: %s", body)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(transcript)) {
		t.Errorf("the plaintext transcript was flushed: %s", rec.Body.Bytes())
	}
	if got := rec.Header().Get("ZG-Res-Key"); got != "" {
		t.Errorf("ZG-Res-Key = %q although signing failed, so the signature it names will never exist", got)
	}
}

// The other direction, and it is the common case rather than an edge: an
// UNSEALED transcription with no duration must still be SERVED. `{"text":…}` is
// what whisper-1 and most self-hosted builds answer `response_format=json`
// with, and updateSpeechToTextFallback exists for exactly that — so a guard that
// forgot to scope itself to sealed traffic would refuse ordinary non-E2EE
// requests wholesale.
//
// Nothing covered this until a mutation widening the guard to
// `!isSealed || …` survived every other test in this file — the same shape as
// the inverted-dispatch survivor one round earlier, in the same `!sealed`
// direction.
func TestUnsealedTranscriptionWithNoDurationIsStillServed(t *testing.T) {
	f := speechFixture(t)
	f.c.Service.TargetSeparated = true
	f.c.reconciliationDB = &mockReconciliationDB{}
	f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
	f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	// No CtxKeyE2EESealed: an ordinary client.

	const upstream = `{"text":"hello"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	}
	if err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
		t.Fatalf("an unsealed transcription with no duration must still be served: %v", err)
	}
	if got := rec.Body.String(); got != upstream {
		t.Errorf("body forwarded = %q, want the upstream body %q", got, upstream)
	}
	if src, ok := ctx.Get(monitor.CtxKeyFailureSource); ok {
		t.Errorf("a served request must not be attributed as a failure, got %v", src)
	}
}

// The gate change is wire-visible for UNSEALED traffic too, and that half had no
// test. Relaxing the gate to `… || IsCentralized()` and routing through
// signChatResponse means a centralized STT provider now emits ZG-Res-Key and
// caches a ROUTING PROOF where before it emitted nothing — the same evidence
// chat and image already give, but a real behaviour change for non-E2EE clients.
//
// Both branches, because the streaming half kept the old `!TargetSeparated` gate
// and signChatWithKey after the non-streaming half was fixed: an unsealed
// centralized provider got the proof on a non-streaming transcription and
// nothing on a streaming one, a difference in the client's evidence that the
// streaming flag has no business making.
func TestUnsealedCentralizedSpeechIsSignedOnBothBranches(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "non-streaming"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			f := speechFixture(t)
			f.c.Service.TargetSeparated = true
			f.c.Service.ProviderType = constant.ProviderTypeCentralized
			f.c.reconciliationDB = &mockReconciliationDB{}
			f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
			f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

			body, contentType := transcriptionBody(t, func(w *multipart.Writer) {
				if streaming {
					if err := w.WriteField("stream", "true"); err != nil {
						t.Fatalf("WriteField: %v", err)
					}
				}
			})

			rec := httptest.NewRecorder()
			w := &closeNotifyRecorder{ResponseRecorder: rec, closed: make(chan bool, 1)}
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest("POST", "/v1/proxy/audio/transcriptions", nil)
			ctx.Request.Header.Set("Content-Type", contentType)
			// No E2EE keys set: an ordinary, unsealed client.
			//
			// The upstream TLS fingerprint the proxy captures for a centralized 200.
			// Without it routingProofOverHashes refuses to sign — deliberately, since
			// a proof with no TLS evidence gives verifiers false confidence — so a
			// fixture that omitted it would show "no signature" for a reason that has
			// nothing to do with the gate under test.
			ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("ab", 32))

			upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"hi"}`
			if streaming {
				upstream = "data: " + `{"type":"transcript.text.done","text":"hi","usage":{"type":"duration","seconds":3.5}}` + "\n\n"
			}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(upstream)),
			}
			_ = f.c.handleSpeechToTextResponse(ctx, resp, model.User{}, "", body, model.Request{IsWhitelisted: true, RequestHash: "req-1"})

			// The branch under test actually ran.
			if rec.Flushed != streaming {
				t.Fatalf("flushed = %v, want %v — the wrong branch ran", rec.Flushed, streaming)
			}
			chatKey := rec.Header().Get("ZG-Res-Key")
			if chatKey == "" {
				t.Fatal("a centralized provider must emit ZG-Res-Key: it is the broker that signs")
			}
			cached, ok := f.c.svcCache.Get(f.c.chatCacheKey(chatKey))
			if !ok {
				t.Fatal("ZG-Res-Key was emitted but nothing was cached for it")
			}
			sig, ok := cached.(ChatSignature)
			if !ok {
				t.Fatalf("cached value is %T, want ChatSignature", cached)
			}
			// A routing proof, not signChatWithKey's plain sha256(req):sha256(resp)
			// binding — ProviderType is set only by the centralized path.
			if sig.ProviderType == "" {
				t.Error("a centralized provider must cache a routing proof, not a plain request/response binding")
			}
		})
	}
}

// gzipped is a transcription as an upstream that ignores `Accept-Encoding:
// identity` delivers it.
func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return b.Bytes()
}

// The seal must run on PLAINTEXT. The sync path asks for identity, but an
// upstream that ignores it delivers compressed bytes — and the decode used to
// live below the seal, and only for forwarders, so on any other provider the
// sealer got gzip. Measured before the hoist: `seal response: body is not a JSON
// object` → a 400 attributed `upstream`, after the GPU time was already spent, on
// a shape the billing parse two screens down handled fine.
//
// Asserted through the client rather than on the status: the frame must OPEN with
// the client's key and carry the transcript, which is the property a 200 alone
// does not establish.
func TestSealedSpeechSealsACompressedTranscription(t *testing.T) {
	f := speechFixture(t)
	f.c.reconciliationDB = &mockReconciliationDB{}

	sealedBody := sealSpeech(t, f, wire.Request{
		"model":           mustRaw(t, "whisper-large-v3"),
		"response_format": mustRaw(t, "json"),
		"file_base64":     mustRaw(t, base64.StdEncoding.EncodeToString([]byte(speechAudio))),
	})
	unsealCtx := speechCtx()
	materialized, err := unsealOn(f.c, unsealCtx, sealedBody)
	if err != nil {
		t.Fatalf("MaybeUnsealRequest: %v", err)
	}

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = unsealCtx.Request
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	ctx.Set(CtxKeyE2EEReqBindHash, f.reqBindHash(t))

	const transcript = "the transcript nobody else may read"
	upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"` + transcript + `"}`
	h := http.Header{}
	h.Set("Content-Encoding", "gzip")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(gzipped(t, upstream))),
	}

	if err := f.c.handleSpeechToTextResponse(ctx, resp, model.User{}, "", materialized,
		model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
		t.Fatalf("a compressed transcription must still be sealed, not refused: %v", err)
	}

	written := rec.Body.Bytes()
	if bytes.Contains(written, []byte(transcript)) {
		t.Fatal("the plaintext transcript reached the client")
	}
	var frame wire.Response
	if err := json.Unmarshal(written, &frame); err != nil {
		t.Fatalf("the response is not a sealed frame: %v\n%s", err, written)
	}
	opened, err := wire.OpenResponseFor(wire.ProfileSpeech, f.clientEphSk, frame)
	if err != nil {
		t.Fatalf("the client cannot open the frame: %v", err)
	}
	var got string
	if err := json.Unmarshal(opened["text"], &got); err != nil {
		t.Fatalf("no text in the opened frame: %v", err)
	}
	if got != transcript {
		t.Errorf("transcript = %q, want %q", got, transcript)
	}
	// And the Content-Encoding the client was going to be told about is gone, so
	// it does not try to gunzip an identity-encoded frame.
	if enc := rec.Header().Get("Content-Encoding"); enc != "" {
		t.Errorf("Content-Encoding = %q on a sealed identity frame, want empty", enc)
	}
}

// And the unsealed path bills a compressed transcription from its USAGE BLOCK,
// not from a word-count estimate.
//
// The forwarder branch decoded the body but cleared Content-Encoding only on
// ctx.Writer, never on resp.Header, so the billing reader below it decoded a
// second time. That failure is not a clean error: gzip.NewReader consumes its
// 10-byte header probe before returning one, and initializeSpeechReader fell back
// to that same drained reader — measured, 81 of 91 bytes survived, the JSON parse
// failed on the truncation, and the request billed by estimate. Silent, and wrong
// by an amount that depends on the transcript.
//
// The discriminator is the fallback's own warning, because the estimate and the
// real charge can coincide: a test asserting only the fee would pass on a
// transcript whose word count happens to match.
func TestCompressedTranscriptionIsBilledFromItsUsageBlock(t *testing.T) {
	for _, providerType := range []string{constant.ProviderTypeCentralized, ""} {
		name := providerType
		if name == "" {
			name = "in-network"
		}
		t.Run(name, func(t *testing.T) {
			f := speechFixture(t)
			f.c.reconciliationDB = &mockReconciliationDB{}
			f.c.Service.ProviderType = providerType
			logger := &warnCapturingLogger{testAsyncLoggerImpl: &testAsyncLoggerImpl{}}
			f.c.logger = logger

			rec := httptest.NewRecorder()
			gin.SetMode(gin.TestMode)
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/proxy/audio/transcriptions", nil)

			const upstream = `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"one two three four five"}`
			h := http.Header{}
			h.Set("Content-Encoding", "gzip")
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     h,
				Body:       io.NopCloser(bytes.NewReader(gzipped(t, upstream))),
			}
			if err := f.c.handleSpeechToTextResponse(ctx, resp, model.User{}, "", []byte("ignored"),
				model.Request{IsWhitelisted: true, RequestHash: "req-1"}); err != nil {
				t.Fatalf("handleSpeechToTextResponse: %v", err)
			}

			for _, w := range logger.warns {
				if strings.Contains(w, "Failed to parse speech-to-text response") ||
					strings.Contains(w, "Failed to decompress") {
					t.Errorf("billed by estimate instead of from the usage block: %s", w)
				}
			}
			if !strings.Contains(rec.Body.String(), "one two three four five") {
				t.Errorf("the client did not receive the decoded transcription:\n%s", rec.Body.String())
			}
			if enc := rec.Header().Get("Content-Encoding"); enc != "" {
				t.Errorf("Content-Encoding = %q after the broker decoded the body, want empty", enc)
			}
		})
	}
}

// The THIRD fail-closed exit of the sealed block drops the handle too.
//
// Not reachable in production: MaybeUnsealRequest sets CtxKeyE2EEReqBindHash on
// the same lines as CtxKeyE2EESealed, so a sealed turn has the hash. The arm
// exists because that invariant could stop holding, and the handler's contract is
// stated in terms of the context it is given — which is exactly what a test can
// hand it. Its two neighbours are covered by the fail-closed tests above; without
// this one, the arm between them was the only exit that still answered with a
// ZG-Res-Key naming a signature that will never exist.
func TestSealedSpeechDropsTheHandleWhenTheBindingHashIsMissing(t *testing.T) {
	f := speechFixture(t)
	f.c.reconciliationDB = &mockReconciliationDB{}
	// Seeded for the same reason the seal-failure test seeds it: a mutant that
	// drops this arm's return runs on into the billing path, and an unseeded cache
	// panics there instead of reaching the assertion. A panic is not a kill.
	f.c.serviceCache = cache.New(5*time.Minute, 10*time.Minute)
	f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)

	rec := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	ctx.Set(CtxKeyE2EESealed, true)
	ctx.Set(CtxKeyE2EEProfile, wire.ProfileSpeech)
	ctx.Set(CtxKeyE2EEClientEphPub, f.clientEphPub)
	// CtxKeyE2EEReqBindHash deliberately NOT set: that is the arm under test.

	const transcript = "the transcript nobody else may read"
	upstream := `{"model":"whisper-large-v3","usage":{"type":"duration","seconds":3.5},"text":"` + transcript + `"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	}

	err := f.c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, RequestHash: "req-1"})
	if err == nil {
		t.Fatal("a missing request binding hash on a sealed turn must fail the request")
	}
	// The premise: this is the binding-hash arm, not one of its neighbours.
	if !strings.Contains(err.Error(), "request binding hash missing") {
		t.Fatalf("failed on a different arm than the one under test: %v", err)
	}
	if got := rec.Header().Get("ZG-Res-Key"); got != "" {
		t.Errorf("ZG-Res-Key = %q on the binding-hash arm; the other two exits of this block drop it", got)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(transcript)) {
		t.Errorf("the plaintext transcript was flushed: %s", rec.Body.Bytes())
	}
}
