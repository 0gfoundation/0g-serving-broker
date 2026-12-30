package ctrl

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

const contentSalt = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

// contentTurn is one sealed turn driven through the real unseal and response
// handlers, with what each side ends up holding.
type contentTurn struct {
	f *e2eeTestFixture
	// sent is the request the person wrote; forwarded is what goes on to the
	// upstream; received is the response text the person ends up with.
	sent, forwarded, received string
	sig                       *ChatSignature
	expires                   time.Time
	// err is what the response handler returned; status and reply are the HTTP
	// response as the router sees it, logged is what the broker logged.
	err           error
	status        int
	reply, logged string
	// fee is what was written to the request's row.
	fee string
	// source is whose failure it was, for the router (ZG-Failure-Source).
	source string
}

type contentCase struct {
	path     string
	request  string
	upstream string
	stream   bool
	// noProof leaves the content proof out of the request.
	noProof bool
	// body replaces upstream, for a body that fails while being read.
	body io.Reader
	// writes, when positive, is how many writes reach the client before it leaves.
	writes int
	// whitelisted requests are not billed, and take another path through a stream.
	whitelisted bool
	// signatures, when positive, is how many the controller makes before it fails.
	signatures int
}

// signThroughController moves f's signing key behind a controller's socket, as in a
// deployment that sets TEE_SOCKET. It signs only the first n texts.
func signThroughController(t *testing.T, f *e2eeTestFixture, n int) {
	t.Helper()
	local := f.c.teeService
	reply := func(w http.ResponseWriter, field, value string) {
		_ = json.NewEncoder(w).Encode(map[string]string{field: value})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/SignerAddress", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, "address", f.signerAddr)
	})
	mux.HandleFunc("/Sign", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Hash string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		hash, _ := hex.DecodeString(req.Hash)
		sig, err := local.SignHash(hash)
		if n--; n < 0 || err != nil {
			http.Error(w, "out of order", http.StatusInternalServerError)
			return
		}
		reply(w, "signature", hex.EncodeToString(sig))
	})
	dir, err := os.MkdirTemp("", "tee") // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(mux)
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	t.Setenv("TEE_SOCKET", socket)
	remote, err := tee.NewTeeService(tee.Phala, &testAsyncLoggerImpl{})
	if err != nil {
		t.Fatal(err)
	}
	_ = remote.SyncQuote(context.Background(), false) // fails at the quote, after finding the signer
	if remote.Address != local.Address || remote.ProviderSigner != nil {
		t.Fatalf("not signing through the controller: %+v", remote)
	}
	remote.EncPrivateKey, remote.EncPublicKey, remote.KeyID = local.EncPrivateKey, local.EncPublicKey, local.KeyID
	remote.E2EEFeatures = local.E2EEFeatures
	f.c.teeService = remote
}

// leavingWriter is a client that disconnects after a number of writes.
type leavingWriter struct {
	*closeNotifyRecorder
	left int
}

func (w *leavingWriter) Write(b []byte) (int, error) {
	if w.left == 0 {
		return 0, syscall.EPIPE
	}
	w.left--
	return w.closeNotifyRecorder.Write(b)
}

func (w *leavingWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func runContentCase(t *testing.T, tc contentCase) contentTurn {
	t.Helper()
	f := newE2EEFixture(t)
	logger := &captureLogger{Logger: f.c.logger}
	f.c.logger = logger
	f.c.reconciliationDB = &mockReconciliationDB{}
	db, updates := dryRunDB(t)
	f.c.db = db
	f.c.serviceCache = cache.New(time.Minute, time.Minute)
	f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)
	f.c.teeService.E2EEFeatures = []string{wire.FeatureResponseBind, wire.FeatureContentProof}
	if tc.signatures > 0 {
		signThroughController(t, f, tc.signatures)
	}
	profile := wire.ProfileChat
	if strings.HasSuffix(tc.path, "/messages") {
		profile = wire.ProfileAnthropic
	}

	// The gateway: resolve the model, turn usage reporting on, bind the response,
	// ask for the content proof, seal.
	var req wire.Request
	if err := json.Unmarshal([]byte(tc.request), &req); err != nil {
		t.Fatal(err)
	}
	req["model"] = mustRaw(t, "served-model")
	if tc.stream && profile == wire.ProfileChat {
		req["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	req, err := wire.AttachResponseBind(profile, req, f.clientEphSk)
	if err != nil {
		t.Fatal(err)
	}
	if !tc.noProof {
		if req, err = wire.AttachContentProof(profile, req, contentSalt); err != nil {
			t.Fatal(err)
		}
	}
	sealed, err := wire.SealRequestFor(profile, f.encPub, req, nil, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatal(err)
	}
	env, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	left := -1
	if tc.writes > 0 {
		left = tc.writes
	}
	ctx, _ := gin.CreateTestContext(&leavingWriter{&closeNotifyRecorder{ResponseRecorder: rec, closed: make(chan bool, 1)}, left})
	ctx.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
	forwarded, err := unsealOn(f.c, ctx, env)
	if err != nil {
		t.Fatalf("MaybeUnsealRequest: %v", err)
	}

	body := tc.body
	if body == nil {
		body = strings.NewReader(tc.upstream)
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}
	handle := f.c.handleChargingResponse
	if tc.stream {
		handle = f.c.handleChargingStreamResponse
	}
	reqModel := model.Request{RequestHash: "h"}
	if tc.whitelisted {
		reqModel = whitelistReq()
	}
	turn := contentTurn{f: f, sent: tc.request, forwarded: string(forwarded)}
	turn.err = handle(ctx, resp, model.User{}, "0", forwarded, reqModel)
	turn.status, turn.reply, turn.logged = rec.Code, rec.Body.String(), strings.Join(logger.lines, "\n")
	turn.fee = strings.Join(*updates, "\n")
	turn.source = ctx.GetString(monitor.CtxKeyFailureSource)
	chatKey := rec.Header().Get("ZG-Res-Key")
	if turn.sig, err = f.c.GetChatSignature(chatKey); err != nil || turn.status != http.StatusOK {
		return turn // no answer was sent; the test looks at err
	}
	_, turn.expires, _ = f.c.svcCache.GetWithExpiration(f.c.chatCacheKey(chatKey))

	// The router puts the caller's model name back and adds its trace. The gateway
	// then opens each frame and hands it on as an event of the same stream.
	var out strings.Builder
	var opener *wire.ResponseOpener
	var frames []map[string]json.RawMessage
	events := []string{rec.Body.String()}
	if tc.stream {
		events = nil
		for _, line := range strings.Split(rec.Body.String(), "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				events = append(events, data)
			}
		}
	}
	for _, ev := range events {
		if ev == doneSentinel {
			out.WriteString("data: [DONE]\n\n")
			continue
		}
		var frame wire.Response
		if err := json.Unmarshal([]byte(ev), &frame); err != nil {
			t.Fatalf("frame %q: %v", ev, err)
		}
		if _, sealed := frame["_e2ee"]; !sealed {
			continue // a broker error written behind the answer
		}
		frame["model"] = json.RawMessage(`"0g/auto"`)
		frame["x_0g_trace"] = json.RawMessage(`{"request_id":"r-1"}`)
		if opener == nil {
			if opener, err = wire.NewBoundResponseOpenerFor(profile, f.clientEphSk, frame); err != nil {
				t.Fatal(err)
			}
		}
		opened, err := opener.OpenFrame(frame)
		if err != nil {
			t.Fatalf("OpenFrame: %v", err)
		}
		frames = append(frames, frame)
		plain, err := json.Marshal(opened)
		if err != nil {
			t.Fatal(err)
		}
		if tc.stream {
			var event struct{ Type string }
			if err := json.Unmarshal(plain, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type != "" { // the gateway names an Anthropic event after its type
				out.WriteString("event: " + event.Type + "\n")
			}
			out.WriteString("data: " + string(plain) + "\n\n")
		} else {
			out.Write(plain)
		}
	}
	turn.received = out.String()

	// The ciphertext signature is the gateway's own check, content proof or not.
	// A client that left early never got all the frames it covers.
	if tc.writes == 0 {
		cs := brokerChatSig(turn.sig)
		if tc.stream {
			err = cs.VerifyE2EEStream(sealed, frames, f.signerAddr, ethRecover)
		} else {
			err = cs.VerifyE2EE(sealed, frames[0], f.signerAddr, ethRecover)
		}
		if err != nil {
			t.Errorf("the ciphertext signature does not verify: %v", err)
		}
	}
	return turn
}

// verify is what an outside party does with the person's copy of the turn. The
// signature goes through its JSON, as served by the signature endpoint.
func (turn contentTurn) verify(t *testing.T) error {
	t.Helper()
	b, err := json.Marshal(turn.sig)
	if err != nil {
		t.Fatal(err)
	}
	var served proof.ChatSignature
	if err := json.Unmarshal(b, &served); err != nil {
		t.Fatal(err)
	}
	if served.ContentProof == nil {
		return errors.New("no content_proof")
	}
	req, err := proof.ParseContentRequest([]byte(turn.sent))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := proof.ParseContentResponse([]byte(turn.received))
	if err != nil {
		t.Fatal(err)
	}
	return served.ContentProof.Verify(contentSalt, req, resp, turn.f.signerAddr, ethRecover)
}

const (
	openAIRequest = `{"model":"my-alias","messages":[{"role":"user","content":"1+1=?"}],"temperature":0.70,"seed":12345678901234567890,"verify_tee":true}`
	openAIStream  = `{"model":"my-alias","messages":[{"role":"user","content":"1+1=?"}],"stream":true}`
	claudeRequest = `{"model":"my-alias","max_tokens":64,"system":"be short","messages":[{"role":"user","content":"1+1=?"}]}`
	claudeStream  = `{"model":"my-alias","max_tokens":64,"messages":[{"role":"user","content":"1+1=?"}],"stream":true}`

	openAIAnswer = `{"id":"up-1","object":"chat.completion","created":1767000000,"model":"served-model","choices":[{"index":0,"message":{"role":"assistant","content":"2 < 3"},"logprobs":{"content":[{"token":"2","logprob":-1.1e-7}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":1,"total_tokens":10}}`
	claudeAnswer = `{"id":"msg_1","type":"message","role":"assistant","model":"served-model","content":[{"type":"text","text":"2"}],"stop_reason":"end_turn","usage":{"input_tokens":9,"output_tokens":1}}`

	openAIEvents = "data: {\"id\":\"up-1\",\"model\":\"served-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"2\"}}]}\n\n" +
		"data: {\"id\":\"up-1\",\"model\":\"served-model\",\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":1,\"total_tokens\":10}}\n\n"
	claudeEvents = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"served-model\",\"content\":[],\"usage\":{\"input_tokens\":9,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"2\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
	claudeEnd = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	openAIEnd = "data: [DONE]\n\n"

	chatPath     = "/v1/chat/completions"
	messagesPath = "/v1/messages"
)

// A request that asks for a content signature gets one that an outside party can
// check with only the person's request, response and salt, in both formats,
// streaming or not. The upstream never sees the protocol fields.
func TestContentSignature(t *testing.T) {
	for name, tc := range map[string]contentCase{
		"openai":           {path: chatPath, request: openAIRequest, upstream: openAIAnswer},
		"openai stream":    {path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd, stream: true},
		"anthropic":        {path: messagesPath, request: claudeRequest, upstream: claudeAnswer},
		"anthropic stream": {path: messagesPath, request: claudeStream, upstream: claudeEvents + claudeEnd, stream: true},
	} {
		t.Run(name, func(t *testing.T) {
			turn := runContentCase(t, tc)
			if turn.err != nil {
				t.Fatal(turn.err)
			}
			for _, f := range []string{"_proof", "_bind", contentSalt} {
				if strings.Contains(turn.forwarded, f) {
					t.Errorf("%s reached the upstream request: %s", f, turn.forwarded)
				}
			}
			if err := turn.verify(t); err != nil {
				t.Fatalf("the content signature does not verify: %v\nreceived: %s", err, turn.received)
			}
			if left := time.Until(turn.expires); left < 23*time.Hour {
				t.Errorf("the signature is kept for %v, want about 24h", left)
			}

			changed := turn
			changed.sent = strings.Replace(turn.sent, "1+1=?", "1+2=?", 1)
			if err := changed.verify(t); !errors.Is(err, proof.ErrContentRequest) || errors.Is(err, proof.ErrContentResponse) {
				t.Errorf("another request: err = %v, want only ErrContentRequest", err)
			}
			changed = turn
			changed.received = strings.Replace(turn.received, `"output_tokens":1`, `"output_tokens":2`, 1)
			changed.received = strings.Replace(changed.received, `"completion_tokens":1`, `"completion_tokens":2`, 1)
			if err := changed.verify(t); !errors.Is(err, proof.ErrContentResponse) || errors.Is(err, proof.ErrContentRequest) {
				t.Errorf("another response: err = %v, want only ErrContentResponse", err)
			}
		})
	}
}

// Nothing changes for a request that does not ask.
func TestNoContentSignatureUnlessAsked(t *testing.T) {
	for name, tc := range map[string]contentCase{
		"plain":  {path: chatPath, request: openAIRequest, upstream: openAIAnswer, noProof: true},
		"stream": {path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd, stream: true, noProof: true},
	} {
		t.Run(name, func(t *testing.T) {
			turn := runContentCase(t, tc)
			if turn.err != nil {
				t.Fatal(turn.err)
			}
			b, err := json.Marshal(turn.sig)
			if err != nil || strings.Contains(string(b), "content_proof") {
				t.Errorf("signature = %s, %v", b, err)
			}
			if left := time.Until(turn.expires); left > 5*time.Minute {
				t.Errorf("the signature is kept for %v, want the configured 5m", left)
			}
		})
	}
}

// Only an answer the client got in full is content-signed. The ciphertext
// signature is made either way (runContentCase checks it).
func TestContentSignatureNeedsACompleteAnswer(t *testing.T) {
	late := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"more\"}}]}\n\n"
	for name, tc := range map[string]struct {
		contentCase
		want bool
		// reset, when set, is what arrives before the upstream connection breaks.
		reset string
	}{
		"openai ends without [DONE]":           {contentCase{path: chatPath, request: openAIStream, upstream: openAIEvents}, false, ""},
		"anthropic ends without message_stop":  {contentCase{path: messagesPath, request: claudeStream, upstream: claudeEvents}, false, ""},
		"the upstream connection breaks":       {contentCase{path: chatPath, request: openAIStream}, false, openAIEvents},
		"more of the answer follows its end":   {contentCase{path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd + late}, false, ""},
		"it follows after the client left":     {contentCase{path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd + late, writes: 5}, false, ""},
		"the client leaves during the answer":  {contentCase{path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd, writes: 1}, false, ""},
		"the client leaves after the answer":   {contentCase{path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd, writes: 5}, true, ""},
		"the connection breaks after its end":  {contentCase{path: chatPath, request: openAIStream}, true, openAIEvents + openAIEnd},
		"anthropic reports an error and stops": {contentCase{path: messagesPath, request: claudeStream, upstream: claudeEvents + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"}, true, ""},
	} {
		for _, tc.whitelisted = range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/whitelisted=%t", name, tc.whitelisted), func(t *testing.T) {
				tc.stream = true
				if tc.reset != "" {
					tc.body = io.MultiReader(strings.NewReader(tc.reset), &failingReader{syscall.ECONNRESET})
				}
				turn := runContentCase(t, tc.contentCase)
				if turn.sig == nil {
					t.Fatalf("no signature at all: %v", turn.err)
				}
				if !tc.want {
					if turn.sig.ContentProof != nil {
						t.Fatalf("an incomplete answer was content-signed: %+v", turn.sig.ContentProof)
					}
					return
				}
				if err := turn.verify(t); err != nil {
					t.Fatalf("a complete answer: %v", err)
				}
			})
		}
	}
}

type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

// Content that has no canonical form cannot be signed. Before anything is sent,
// that fails the request; in a stream the answer goes out, unsigned.
func TestContentThatCannotBeHashed(t *testing.T) {
	const huge = `{"id":"up-1","model":"served-model","choices":[{"index":0,"logprob":1e999}]}`
	// A prompt can bring such an answer about, so the work is billed.
	for name, tc := range map[string]contentCase{
		"openai": {path: chatPath, request: openAIRequest,
			upstream: strings.Replace(openAIAnswer, "-1.1e-7", "1e999", 1)},
		"anthropic": {path: messagesPath, request: claudeRequest,
			upstream: strings.Replace(claudeAnswer, `{"type":"text","text":"2"}`, `{"type":"tool_use","id":"t","name":"f","input":{"n":1e999}}`, 1)},
	} {
		turn := runContentCase(t, tc)
		if turn.err == nil || turn.sig != nil || turn.status == http.StatusOK {
			t.Errorf("%s: a response with no content hash was answered: status %d, err = %v, signature = %+v", name, turn.status, turn.err, turn.sig)
		}
		if !strings.Contains(turn.fee, " 9 1 10 9 1 tokens") {
			t.Errorf("%s: the fee written is %q, want 9 tokens in and 1 out", name, turn.fee)
		}
		if turn.source != monitor.FailureSourceClient || turn.status != http.StatusBadRequest {
			t.Errorf("%s: status %d, attributed to %q, want 400 and the client", name, turn.status, turn.source)
		}
		tc.noProof = true
		if turn = runContentCase(t, tc); turn.err != nil || !strings.Contains(turn.fee, " 9 1 10 9 1 tokens") {
			t.Errorf("%s, no content proof: err = %v, the fee written is %q, want 9 tokens in and 1 out", name, turn.err, turn.fee)
		}
	}
	turn := runContentCase(t, contentCase{path: chatPath, request: openAIStream, stream: true,
		upstream: "data: " + huge + "\n\n" + openAIEvents + openAIEnd})
	if turn.err != nil || !strings.Contains(turn.received, `"content":"2"`) {
		t.Errorf("the stream was cut: err = %v, received %s", turn.err, turn.received)
	}
	if turn.sig == nil || turn.sig.ContentProof != nil {
		t.Errorf("signature = %+v, want the ciphertext signature only", turn.sig)
	}
}

// What makes sealed content impossible to hash is not told to the router, which reads
// the error reply, nor to the log: the canonicalizer's own error quotes the content.
func TestAnUnhashableContentIsNotQuoted(t *testing.T) {
	const repeated = `{"patient_smith":1,"patient_smith":2}`
	const huge = `{"id":"up-1","model":"served-model","choices":[{"index":0,"logprob":4111111e999}]}`
	quoted := func(t *testing.T, where, text string) {
		t.Helper()
		if strings.Contains(text, "patient_smith") || strings.Contains(text, "4111111") {
			t.Errorf("%s quotes what was sealed: %s", where, text)
		}
	}

	f := newE2EEFixture(t)
	f.c.teeService.E2EEFeatures = []string{wire.FeatureContentProof}
	req, err := wire.AttachContentProof(wire.ProfileChat, wire.Request{
		"model":    mustRaw(t, "served-model"),
		"messages": json.RawMessage(`[{"role":"user","content":[` + repeated + `]}]`),
	}, contentSalt)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := wire.SealRequestFor(wire.ProfileChat, f.encPub, req, nil, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unsealOn(f.c, newGinCtx(), body); err == nil {
		t.Error("a request with no content hash was accepted")
	} else {
		quoted(t, "the refusal", err.Error())
	}

	turn := runContentCase(t, contentCase{path: chatPath, request: openAIRequest, upstream: huge})
	if turn.err == nil || !strings.Contains(turn.err.Error(), "content") {
		t.Errorf("a response with no content hash was answered: err = %v", turn.err)
	} else {
		quoted(t, "the error", turn.err.Error())
	}
	quoted(t, "the error reply", turn.reply)
	quoted(t, "the log", turn.logged)

	turn = runContentCase(t, contentCase{path: chatPath, request: openAIStream, stream: true,
		upstream: "data: " + huge + "\n\n" + openAIEvents + openAIEnd})
	if turn.err != nil || turn.sig == nil || turn.sig.ContentProof != nil {
		t.Errorf("err = %v, signature = %+v, want the ciphertext signature only", turn.err, turn.sig)
	}
	quoted(t, "the log", turn.logged)
	if !strings.Contains(turn.logged, "no content signature") {
		t.Errorf("the log does not say why there is no content signature: %s", turn.logged)
	}
}

// Signing the content can fail after the ciphertext was signed. A stream has gone out
// by then and keeps its ciphertext signature, which the gateway needs to accept it.
// Anything else fails before it is sent.
func TestContentThatCannotBeSigned(t *testing.T) {
	for name, tc := range map[string]contentCase{
		"openai stream":    {path: chatPath, request: openAIStream, upstream: openAIEvents + openAIEnd, stream: true},
		"anthropic stream": {path: messagesPath, request: claudeStream, upstream: claudeEvents + claudeEnd, stream: true},
		"openai":           {path: chatPath, request: openAIRequest, upstream: openAIAnswer},
		"anthropic":        {path: messagesPath, request: claudeRequest, upstream: claudeAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			tc.signatures = 2
			if err := runContentCase(t, tc).verify(t); err != nil {
				t.Fatalf("a controller that makes both signatures: %v", err)
			}
			tc.signatures = 1
			turn := runContentCase(t, tc)
			if !tc.stream {
				if turn.err == nil || turn.status != http.StatusInternalServerError {
					t.Errorf("answered without the content signature: status %d, err = %v", turn.status, turn.err)
				}
				return
			}
			if turn.err != nil || turn.sig == nil {
				t.Fatalf("the ciphertext signature was lost with the content signature: err = %v", turn.err)
			}
			if turn.sig.ContentProof != nil {
				t.Errorf("content_proof = %+v, want none", turn.sig.ContentProof)
			}
			if left := time.Until(turn.expires); left > 5*time.Minute {
				t.Errorf("the signature is kept for %v, want the configured 5m", left)
			}
		})
	}
}

// An enclave that does not list content-proof refuses the request rather than
// answering without the signature that was asked for.
func TestContentProofIsRefusedWhenNotOffered(t *testing.T) {
	f := newE2EEFixture(t)
	f.c.teeService.E2EEFeatures = []string{wire.FeatureResponseBind}
	req, err := wire.AttachContentProof(wire.ProfileChat, wire.Request{
		"model":    mustRaw(t, "gpt-4o"),
		"messages": mustRaw(t, []map[string]string{{"role": "user", "content": "hi"}}),
	}, contentSalt)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := wire.SealRequestFor(wire.ProfileChat, f.encPub, req, nil, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := unsealOn(f.c, newGinCtx(), body); err == nil || !strings.Contains(err.Error(), wire.FeatureContentProof) {
		t.Errorf("err = %v, forwarded %s", err, out)
	}
	f.c.teeService.E2EEFeatures = append(f.c.teeService.E2EEFeatures, wire.FeatureContentProof)
	if _, err := unsealOn(f.c, newGinCtx(), body); err != nil {
		t.Errorf("offered, and still refused: %v", err)
	}
}

// Every field this broker lets the router change must be one the content hash
// leaves out, or the person's copy would not match what was signed.
func TestUnboundFieldsAreNotContentSigned(t *testing.T) {
	hash := func(frame map[string]json.RawMessage) [32]byte {
		h, err := proof.ContentResponseHash(contentSalt, []map[string]json.RawMessage{frame})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	want := hash(map[string]json.RawMessage{"id": json.RawMessage(`"1"`)})
	for _, f := range e2eeResponseUnboundFields {
		if got := hash(map[string]json.RawMessage{"id": json.RawMessage(`"1"`), f: json.RawMessage(`"changed"`)}); got != want {
			t.Errorf("the router may change %q, but the content signature covers it", f)
		}
	}
}
