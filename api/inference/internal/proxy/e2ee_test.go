package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pccrypto "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"

	teeutil "github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
)

// e2eeProxyEnv builds a Proxy whose ctrl has a working enc key, plus the raw
// key material a test needs to craft sealed request bodies.
type e2eeProxyEnv struct {
	p            *Proxy
	encPub       pccrypto.PublicKey
	signerHex    string
	clientEphPub pccrypto.PublicKey
}

func newE2EEProxyEnv(t *testing.T) *e2eeProxyEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	encPriv, encPub, err := pccrypto.GenerateRecipientKey()
	if err != nil {
		t.Fatalf("GenerateRecipientKey (enc): %v", err)
	}
	signerKey, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate signer: %v", err)
	}
	addr := ethcrypto.PubkeyToAddress(signerKey.PublicKey)
	kid := sha256.Sum256(encPub)

	ts := &teeutil.TeeService{
		ProviderSigner: signerKey,
		Address:        addr,
		EncPrivateKey:  encPriv,
		EncPublicKey:   encPub,
		KeyID:          kid[:8],
	}
	c := &ctrl.Ctrl{Service: config.Service{}}
	c.SetTeeServiceForTest(ts)
	c.SetLoggerForTest(noopLogger{})

	p := &Proxy{
		ctrl:          c,
		logger:        noopLogger{},
		serviceTarget: "http://upstream",
		serviceType:   "chatbot",
	}

	_, ephPub, err := pccrypto.GenerateRecipientKey()
	if err != nil {
		t.Fatalf("GenerateRecipientKey (eph): %v", err)
	}
	return &e2eeProxyEnv{p: p, encPub: encPub, signerHex: addr.Hex(), clientEphPub: ephPub}
}

func (e *e2eeProxyEnv) do(t *testing.T, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	return e.doPath(t, constant.ServicePrefix+"/chat/completions", body)
}

func (e *e2eeProxyEnv) doPath(t *testing.T, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	_, engine := gin.CreateTestContext(w)
	engine.Any(constant.ServicePrefix+"/*any", func(c *gin.Context) { e.p.proxyHTTPRequest(c) })
	req := httptest.NewRequest("POST", path, bytes.NewReader(body))
	engine.ServeHTTP(w, req)
	return w
}

func e2eeReq(t *testing.T) wire.Request {
	t.Helper()
	msg, _ := json.Marshal([]map[string]string{{"role": "user", "content": "hi"}})
	model, _ := json.Marshal("gpt-4o")
	return wire.Request{"model": model, "messages": msg}
}

// A sealed request whose key_id is not the enclave's current key must map to a
// retriable 409 with the "e2ee_key_mismatch" token — the self-heal signal.
func TestProxyE2EE_KeyMismatch_409(t *testing.T) {
	e := newE2EEProxyEnv(t)

	// Seal to a DIFFERENT enc key so the key_id will not match the broker's.
	_, otherPub, err := pccrypto.GenerateRecipientKey()
	if err != nil {
		t.Fatalf("GenerateRecipientKey: %v", err)
	}
	sealed, err := wire.SealRequest(otherPub, e2eeReq(t), []string{"messages"}, e.signerHex, e.clientEphPub)
	if err != nil {
		t.Fatalf("SealRequest: %v", err)
	}
	body, _ := json.Marshal(sealed)

	w := e.do(t, body)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse body: %v", err)
	}
	if !strings.HasPrefix(resp["error"], "e2ee_key_mismatch") {
		t.Errorf("error = %q, want prefix e2ee_key_mismatch", resp["error"])
	}
}

// A sealed request with the correct key but a wrong signer_addr (the provider
// pin) is a hard fail-closed condition (not retriable by re-fetching a key) → 400.
func TestProxyE2EE_SignerAddrMismatch_400(t *testing.T) {
	e := newE2EEProxyEnv(t)

	sealed, err := wire.SealRequest(e.encPub, e2eeReq(t), []string{"messages"},
		"0x000000000000000000000000000000000000dEaD", e.clientEphPub)
	if err != nil {
		t.Fatalf("SealRequest: %v", err)
	}
	body, _ := json.Marshal(sealed)

	w := e.do(t, body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "e2ee_key_mismatch") {
		t.Error("signer_addr mismatch must not be classified as e2ee_key_mismatch")
	}
}

// The route the E2EE profile guard is given is the DISPATCHER'S path, and this
// is the only test that can prove it: the guard lives in ctrl, the derivation in
// constant, and the wiring — which of the two paths in scope gets passed — only
// exists here, in proxyHTTPRequest.
//
// It was not a hypothetical. The guard used to ask
// strings.HasSuffix(ctx.Request.URL.Path, "/audio/transcriptions") while the
// dispatcher classified free routes from its own normalized path, so
// /v1/proxy/signature/audio/transcriptions was a free route to one and the
// transcription endpoint to the other: the envelope was opened, the audio decoded
// out of it, and — on a TargetSeparated non-forwarder provider, where
// handleSignatureRoute declines and FreePrefixes matches — forwarded to a
// caller-chosen upstream path unbilled, with the reply answered in the clear.
//
// Both directions are asserted, because each catches a different mistake. The
// appended-suffix path must be REFUSED as off-route (a too-generous match), and
// the real endpoint must NOT be (a mismatched string refusing everything). The
// second is what a plausible "fix" gets wrong: passing ctx.Request.URL.Path here
// closes the bypass and breaks sealed speech entirely, and every ctrl-level test
// still passes, because none of them goes through the proxy.
func TestProxyE2EESpeechRouteScopingUsesTheDispatcherPath(t *testing.T) {
	audio, _ := json.Marshal("UklGRg==")
	model, _ := json.Marshal("whisper-large-v3")
	format, _ := json.Marshal("json")

	for _, tt := range []struct {
		path      string
		offRoute  bool
		whyItsRun string
	}{
		{constant.ServicePrefix + "/audio/transcriptions", false, "the endpoint itself"},
		{constant.ServicePrefix + "/v1/audio/transcriptions", false, "the /v1 spelling the SDKs send"},
		{constant.ServicePrefix + "/signature/audio/transcriptions", true, "a free route with the endpoint appended"},
		{constant.ServicePrefix + "/attestation/audio/transcriptions", true, "the other free prefix"},
	} {
		t.Run(tt.whyItsRun, func(t *testing.T) {
			e := newE2EEProxyEnv(t)
			e.p.serviceType = constant.ServiceTypeSpeechToText
			e.p.ctrl.Service = config.Service{Type: constant.ServiceTypeSpeechToText}

			req := wire.Request{"model": model, "response_format": format, "file_base64": audio}
			sealed, err := wire.SealRequestFor(wire.ProfileSpeech, e.encPub, req,
				[]string{"file_base64"}, e.signerHex, e.clientEphPub)
			if err != nil {
				t.Fatalf("SealRequestFor(speech): %v", err)
			}
			body, _ := json.Marshal(sealed)

			w := e.doPath(t, tt.path, body)
			// The off-route message is the discriminator, not the status: an
			// on-route request also fails here (serviceTarget is a dead host), so
			// asserting on 2xx would test the fixture's network, not the guard.
			const offRoute = "is only accepted on"
			if got := strings.Contains(w.Body.String(), offRoute); got != tt.offRoute {
				t.Errorf("refused as off-route = %v, want %v (status %d)\n%s",
					got, tt.offRoute, w.Code, w.Body.String())
			}
		})
	}
}

// The embedding profile's route scoping, through the real dispatcher: what the
// guard compares against is the path the proxy computes, so a free route with the
// endpoint name appended must still read as off-route.
func TestProxyE2EEEmbeddingRouteScopingUsesTheDispatcherPath(t *testing.T) {
	input, _ := json.Marshal([]string{"patient chart 4471"})
	model, _ := json.Marshal("qwen3.7-text-embedding")

	for _, tt := range []struct {
		path      string
		offRoute  bool
		whyItsRun string
	}{
		{constant.ServicePrefix + "/embeddings", false, "the endpoint itself"},
		{constant.ServicePrefix + "/v1/embeddings", false, "the /v1 spelling the SDKs send"},
		{constant.ServicePrefix + "/signature/embeddings", true, "a free route with the endpoint appended"},
		{constant.ServicePrefix + "/attestation/report", true, "the attestation route"},
	} {
		t.Run(tt.whyItsRun, func(t *testing.T) {
			e := newE2EEProxyEnv(t)
			e.p.serviceType = constant.ServiceTypeEmbedding
			e.p.ctrl.Service = config.Service{Type: constant.ServiceTypeEmbedding}

			req := wire.Request{"model": model, "input": input}
			sealed, err := wire.SealRequestFor(wire.ProfileEmbedding, e.encPub, req,
				nil, e.signerHex, e.clientEphPub)
			if err != nil {
				t.Fatalf("SealRequestFor(embedding): %v", err)
			}
			body, _ := json.Marshal(sealed)

			w := e.doPath(t, tt.path, body)
			// The off-route message is the discriminator, not the status: an
			// on-route request also fails here (serviceTarget is a dead host).
			const offRoute = "is only accepted on"
			if got := strings.Contains(w.Body.String(), offRoute); got != tt.offRoute {
				t.Errorf("refused as off-route = %v, want %v (status %d)\n%s",
					got, tt.offRoute, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "patient chart 4471") {
				t.Errorf("the decrypted input reached the response on %s", tt.path)
			}
		})
	}
}

// A decentralized TargetSeparated provider forwards /signature/ upstream, where
// the remote TEE signs. A sealed reply is signed HERE instead, under the chatKey
// returned as ZG-Res-Key, so that lookup must be answered from the broker cache:
// forwarded, the upstream knows no such id and the client fails the request.
func TestSignatureRouteServesBrokerSignedChatKeyOnSeparatedProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name     string
		svc      config.Service
		seeded   bool
		wantHere bool
	}{
		{"separated, broker-signed (sealed) chatKey", config.Service{ProviderType: "decentralized", TargetSeparated: true}, true, true},
		{"separated, upstream id goes upstream", config.Service{ProviderType: "decentralized", TargetSeparated: true}, false, false},
		{"same network, cache is authoritative", config.Service{ProviderType: "decentralized"}, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &ctrl.Ctrl{Service: tt.svc}
			c.SetLoggerForTest(noopLogger{})
			c.SeedChatSignatureForTest("other", ctrl.ChatSignature{Text: "x"})
			if tt.seeded {
				c.SeedChatSignatureForTest("3f1c2e", ctrl.ChatSignature{Text: "zg-sig-v1/e2ee-ct:a:b"})
			}
			p := &Proxy{ctrl: c, logger: noopLogger{}}

			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodGet, constant.ServicePrefix+"/signature/3f1c2e", nil)
			ctx.Params = gin.Params{{Key: "any", Value: "/signature/3f1c2e"}}

			if got := p.handleSignatureRoute(ctx, "/signature/3f1c2e"); got != tt.wantHere {
				t.Fatalf("handled here = %v, want %v", got, tt.wantHere)
			}
			if tt.seeded && (w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "e2ee-ct")) {
				t.Fatalf("got %d %s, want the cached §8 signature", w.Code, w.Body.String())
			}
		})
	}
}

// A tool service forwards nothing that did not come sealed, whatever the route. The
// env has no HTTP client, so a request that got past the guard would panic.
func TestProxyToolServiceRefusesUnsealedRequests(t *testing.T) {
	e := newE2EEProxyEnv(t)
	e.p.serviceType = constant.ServiceTypeTool
	e.p.ctrl.Service.Type = constant.ServiceTypeTool
	for path, status := range map[string]int{
		"/tools/run":          http.StatusBadRequest,
		"/v1/tools/run":       http.StatusBadRequest,
		"/chat/completions":   http.StatusBadRequest,
		"/images/generations": http.StatusBadRequest,
		"/attestation/report": http.StatusNotFound,
		"/videos/x":           http.StatusNotFound,
	} {
		w := e.doPath(t, constant.ServicePrefix+path, []byte(`{"tool":"web-search","input":{"query":"q"}}`))
		if w.Code != status || (status == http.StatusBadRequest) != strings.Contains(w.Body.String(), `"code":"encryption_required"`) {
			t.Errorf("%s answered %d %s, want %d", path, w.Code, w.Body, status)
		}
	}
}

// A tool broker holding no enc key is at fault itself: 503 without the "e2ee:"
// prefix the router reads as a caller error, and not marked as an expected client
// error. Other service types keep the fail-closed 400.
func TestProxyE2EE_NoEncKey(t *testing.T) {
	for _, tt := range []struct {
		svcType    string
		path       string
		profile    wire.Profile
		payload    string
		req        func(t *testing.T) wire.Request
		wantStatus int
		wantBody   string
		wantIgnore bool
	}{
		{"chatbot", "/chat/completions", wire.ProfileChat, "messages", e2eeReq,
			http.StatusBadRequest, `{"error":"e2ee: received a sealed request but the enclave enc key is not available"}`, true},
		{constant.ServiceTypeTool, "/tools/run", wire.ProfileTool, "input", func(*testing.T) wire.Request {
			return wire.Request{"tool": json.RawMessage(`"web-search"`), "input": json.RawMessage(`{"query":"q"}`)}
		}, http.StatusServiceUnavailable, `{"error":"received a sealed request but the enclave enc key is not available"}`, false},
	} {
		t.Run(tt.svcType, func(t *testing.T) {
			e := newE2EEProxyEnv(t)
			e.p.serviceType = tt.svcType
			e.p.ctrl.Service.Type = tt.svcType
			e.p.ctrl.SetTeeServiceForTest(&teeutil.TeeService{})

			sealed, err := wire.SealRequestFor(tt.profile, e.encPub, tt.req(t), []string{tt.payload}, e.signerHex, e.clientEphPub)
			if err != nil {
				t.Fatalf("SealRequestFor: %v", err)
			}
			body, _ := json.Marshal(sealed)

			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+tt.path, bytes.NewReader(body))
			e.p.proxyHTTPRequest(ctx)

			if w.Code != tt.wantStatus || w.Body.String() != tt.wantBody {
				t.Errorf("answered %d %s, want %d %s", w.Code, w.Body, tt.wantStatus, tt.wantBody)
			}
			if got := ctx.GetBool("ignoreError"); got != tt.wantIgnore {
				t.Errorf("ignoreError = %v, want %v", got, tt.wantIgnore)
			}
		})
	}
}

// A tool this service does not offer is refused by the broker itself, before
// anything is stored or forwarded. This drives the handler alone: in the server
// the caller gate has validated the session by then.
func TestProxyRefusesAToolItDoesNotOffer(t *testing.T) {
	e := newE2EEProxyEnv(t)
	e.p.serviceType = constant.ServiceTypeTool
	e.p.ctrl.Service = config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search"}
	sealed, err := wire.SealRequestFor(wire.ProfileTool, e.encPub, wire.Request{
		"tool": json.RawMessage(`"file-parse"`), "input": json.RawMessage(`{"filename":"f"}`),
	}, nil, e.signerHex, e.clientEphPub)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(sealed)
	if w := e.doPath(t, constant.ServicePrefix+"/tools/run", body); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"code":"unknown_tool"`) {
		t.Errorf("answered %d %s, want 404 unknown_tool", w.Code, w.Body)
	}
}

// A sealed tool request naming no tool is checked only once opening it has failed:
// a broker without its key still answers its own 503, and a stale key the 409 the
// router re-seals on. With a good key it is 400 invalid_tool_input, the caller's.
func TestProxyE2EE_UnnamedToolEnvelope(t *testing.T) {
	for _, tt := range []struct {
		name       string
		noKey      bool
		foreignKey bool
		chatbot    bool
		wantStatus int
		wantBody   string // prefix
		wantIgnore bool
	}{
		{"good key", false, false, false, http.StatusBadRequest, `{"error":{"message":"The tool field must name a tool.","type":"invalid_request_error","code":"invalid_tool_input"}}`, true},
		{"no enc key", true, false, false, http.StatusServiceUnavailable, `{"error":"received a sealed request but the enclave enc key is not available"}`, false},
		{"stale key", false, true, false, http.StatusConflict, `{"error":"e2ee_key_mismatch`, true},
		// Not a tool service: the e2ee 400 it always gave.
		{"chatbot service", false, false, true, http.StatusBadRequest, `{"error":"e2ee: `, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newE2EEProxyEnv(t)
			if !tt.chatbot {
				e.p.serviceType = constant.ServiceTypeTool
				e.p.ctrl.Service = config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search"}
			}
			to := e.encPub
			if tt.foreignKey {
				_, other, err := pccrypto.GenerateRecipientKey()
				if err != nil {
					t.Fatal(err)
				}
				to = other
			}
			sealed, err := wire.SealRequestFor(wire.ProfileTool, to, wire.Request{
				"tool": json.RawMessage(`"web-search"`), "input": json.RawMessage(`{"query":"q"}`),
			}, nil, e.signerHex, e.clientEphPub)
			if err != nil {
				t.Fatalf("SealRequestFor: %v", err)
			}
			delete(sealed, "tool")
			body, _ := json.Marshal(sealed)
			if tt.noKey {
				e.p.ctrl.SetTeeServiceForTest(&teeutil.TeeService{})
			}

			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+"/tools/run", bytes.NewReader(body))
			e.p.proxyHTTPRequest(ctx)
			if w.Code != tt.wantStatus || !strings.HasPrefix(w.Body.String(), tt.wantBody) {
				t.Errorf("answered %d %s, want %d %s…", w.Code, w.Body, tt.wantStatus, tt.wantBody)
			}
			if got := ctx.GetBool("ignoreError"); got != tt.wantIgnore {
				t.Errorf("ignoreError = %v, want %v", got, tt.wantIgnore)
			}
		})
	}
}

// A tool request naming its tool but carrying a key_id that is no key id is the
// caller's e2ee fault (400), not the stale key the gateway re-seals on (409).
func TestProxyE2EE_MalformedToolKeyID(t *testing.T) {
	e := newE2EEProxyEnv(t)
	e.p.serviceType = constant.ServiceTypeTool
	e.p.ctrl.Service = config.Service{Type: constant.ServiceTypeTool, ModelType: "web-search"}
	sealed, err := wire.SealRequestFor(wire.ProfileTool, e.encPub, wire.Request{
		"tool": json.RawMessage(`"web-search"`), "input": json.RawMessage(`{"query":"q"}`),
	}, nil, e.signerHex, e.clientEphPub)
	if err != nil {
		t.Fatalf("SealRequestFor: %v", err)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(sealed["_e2ee"], &meta); err != nil {
		t.Fatal(err)
	}
	meta["key_id"] = json.RawMessage(`"!!!!!!!!!!!"`)
	sealed["_e2ee"], _ = json.Marshal(meta)
	body, _ := json.Marshal(sealed)

	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest("POST", constant.ServicePrefix+"/tools/run", bytes.NewReader(body))
	e.p.proxyHTTPRequest(ctx)
	if want := `{"error":"e2ee: sealed request key_id is not a key id (8 bytes, base64url)"}`; w.Code != http.StatusBadRequest || w.Body.String() != want {
		t.Errorf("answered %d %s, want 400 %s", w.Code, w.Body, want)
	}
	if !ctx.GetBool("ignoreError") {
		t.Error("ignoreError = false, want the caller's fault")
	}
}
