package ctrl

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The three names a single-model service goes by, as production has them: the
// router's catalog id, the on-chain name, and the one the engine was started with.
const (
	canonicalName = "0gm-1.0"
	onChainName   = "0GM-1.0-35B-A3B"
	engineName    = "0GM-1.0-35B-A3B-0427"

	velaCanonical    = "vela-2.0-9b"
	velaOnChain      = "vllm-sr/Vela-2.0-9B"
	whisperCanonical = "whisper-large-v3"
	whisperOnChain   = "openai/whisper-large-v3"
)

func chatService() config.Service {
	return config.Service{Type: constant.ServiceTypeChatbot, ModelType: onChainName, UpstreamModel: engineName, CanonicalID: canonicalName}
}

func decisionsService() config.Service {
	return config.Service{Type: constant.ServiceTypeDecisions, ModelType: velaOnChain, CanonicalID: velaCanonical}
}

func whisperService() config.Service {
	return config.Service{Type: constant.ServiceTypeSpeechToText, ModelType: whisperOnChain, CanonicalID: whisperCanonical}
}

// newRenameCtx is a request to path from one (not whitelisted) user, with a writer
// the streaming handlers accept.
func newRenameCtx(path, contentType string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: rec, closed: make(chan bool, 1)})
	ctx.Request = httptest.NewRequest(http.MethodPost, constant.ServicePrefix+path, nil)
	ctx.Request.Header.Set("Content-Type", contentType)
	ctx.Set("userAddress", "0xuser")
	return ctx, rec
}

// prepare runs the request through PrepareHTTPRequest and returns the body that
// goes upstream.
func prepare(t *testing.T, c *Ctrl, ctx *gin.Context, body []byte) ([]byte, error) {
	t.Helper()
	req, err := c.PrepareHTTPRequest(ctx, "http://engine.invalid", body, c.Service.Type)
	if err != nil {
		return nil, err
	}
	forwarded, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, int64(len(forwarded)), req.ContentLength)
	return forwarded, nil
}

func modelOf(t *testing.T, body []byte) string {
	t.Helper()
	var named struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal(body, &named), "%s", body)
	return named.Model
}

func mismatches(c *Ctrl, name string) int {
	limiter := c.MismatchLimiter()
	limiter.mu.RLock()
	defer limiter.mu.RUnlock()
	total := 0
	for key, info := range limiter.users {
		if key.model == name {
			total += info.Count
		}
	}
	return total
}

func upstreamResponse(contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// requireSignedAsReceived checks that the published signature covers exactly the
// request the client sent and the bytes it got back.
func requireSignedAsReceived(t *testing.T, c *Ctrl, rec *httptest.ResponseRecorder, sent []byte) {
	t.Helper()
	chatKey := rec.Header().Get("ZG-Res-Key")
	require.NotEmpty(t, chatKey)
	sig, err := c.GetChatSignature(chatKey)
	require.NoError(t, err)
	require.Equal(t, sha256Hex(sent)+":"+sha256Hex(rec.Body.Bytes()), sig.Text)
}

// --- requests ---

func TestDecisionsRequest_AcceptedNamesReachTheEngineUnderItsOwn(t *testing.T) {
	// The integer is one float64 cannot hold, and the text has the characters
	// encoding/json escapes by default.
	const rest = `"state":{"id":9007199254740993,"text":"a<b & c>d"},"questions":{"q":{"type":"noul"}}`
	for name, field := range map[string]string{
		"canonical id":  `"model":"` + velaCanonical + `",`,
		"on-chain name": `"model":"` + velaOnChain + `",`,
		"no model":      ``,
	} {
		t.Run(name, func(t *testing.T) {
			c := newChatbotTestCtrl(t, decisionsService())
			ctx, _ := newRenameCtx("/decisions", "application/json")
			forwarded, err := prepare(t, c, ctx, []byte(`{`+field+rest+`}`))
			require.NoError(t, err)
			require.Equal(t, velaOnChain, modelOf(t, forwarded))

			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(forwarded, &fields))
			require.Equal(t, `{"id":9007199254740993,"text":"a<b & c>d"}`, string(fields["state"]))
			require.Equal(t, `{"q":{"type":"noul"}}`, string(fields["questions"]))
		})
	}
}

func TestDecisionsRequest_Refused(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		counted string
	}{
		"unknown model":      {`{"model":"other","state":"s"}`, "other"},
		"other letter case":  {`{"model":"Vela-2.0-9B","state":"s"}`, "Vela-2.0-9B"},
		"model not a string": {`{"model":7,"state":"s"}`, ""},
		"null body":          {`null`, ""},
		"array body":         {`[{"model":"` + velaCanonical + `"}]`, ""},
		"not JSON":           {`model=` + velaCanonical, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChatbotTestCtrl(t, decisionsService())
			ctx, _ := newRenameCtx("/decisions", "application/json")
			_, err := prepare(t, c, ctx, []byte(tc.body))
			require.Error(t, err)
			require.True(t, ctx.GetBool("ignoreError"), "a bad request is the caller's error, not the broker's")
			if tc.counted != "" {
				require.Equal(t, 1, mismatches(c, tc.counted))
			}
		})
	}
}

// Without a canonicalId neither type looks at the name, as before.
func TestRequestWithoutCanonicalID_ForwardedVerbatim(t *testing.T) {
	form, formType := transcriptionBody(t, nil)
	for _, tc := range []struct {
		svc         config.Service
		path        string
		contentType string
		body        []byte
	}{
		{decisionsService(), "/decisions", "application/json", []byte(`{ "model" : "anything", "state":"s" }`)},
		{whisperService(), "/audio/transcriptions", formType, form},
	} {
		t.Run(tc.svc.Type, func(t *testing.T) {
			tc.svc.CanonicalID = ""
			c := newChatbotTestCtrl(t, tc.svc)
			ctx, _ := newRenameCtx(tc.path, tc.contentType)
			forwarded, err := prepare(t, c, ctx, tc.body)
			require.NoError(t, err)
			require.Equal(t, string(tc.body), string(forwarded))
			_, renamed := ctx.Get(CtxKeyResponseModel)
			require.False(t, renamed)
		})
	}
}

// whisperForm is a transcription whose audio contains what a byte scanner would
// take for the model field, with one model part per name.
func whisperForm(t *testing.T, names ...string) (body []byte, contentType string, audio []byte) {
	t.Helper()
	audio = []byte("RIFF\x00\xff\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nfake\r\n")
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	file, err := w.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="a.wav"`},
		"Content-Type":        {"audio/wav"},
		"X-Client":            {"kept"},
	})
	require.NoError(t, err)
	_, err = file.Write(audio)
	require.NoError(t, err)
	for _, name := range names {
		require.NoError(t, w.WriteField("model", name))
	}
	require.NoError(t, w.WriteField("language", "en"))
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType(), audio
}

func TestSpeechRequest_AcceptedNamesReachTheEngineUnderItsOwn(t *testing.T) {
	aliased := whisperService()
	aliased.UpstreamModel, aliased.ModelAliases = "/models/whisper", []string{"whisper-1"}
	for name, tc := range map[string]struct {
		svc   config.Service
		names []string
		want  []string
	}{
		"canonical id":  {whisperService(), []string{whisperCanonical}, []string{whisperOnChain}},
		"on-chain name": {whisperService(), []string{whisperOnChain}, []string{whisperOnChain}},
		"no model":      {whisperService(), nil, []string{whisperOnChain}},
		"repeated":      {whisperService(), []string{whisperOnChain, whisperCanonical}, []string{whisperOnChain, whisperOnChain}},
		"alias":         {aliased, []string{"whisper-1"}, []string{"/models/whisper"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChatbotTestCtrl(t, tc.svc)
			body, contentType, audio := whisperForm(t, tc.names...)
			ctx, _ := newRenameCtx("/audio/transcriptions", contentType)
			forwarded, err := prepare(t, c, ctx, body)
			require.NoError(t, err)

			gotAudio, filename, fields := readForm(t, contentType, forwarded)
			require.Equal(t, audio, gotAudio)
			require.Equal(t, "a.wav", filename)
			require.Equal(t, map[string][]string{"model": tc.want, "language": {"en"}}, fields)
			require.Contains(t, string(forwarded), "Content-Type: audio/wav")
			require.Contains(t, string(forwarded), "X-Client: kept")
		})
	}
}

func TestSpeechRequest_Refused(t *testing.T) {
	for name, names := range map[string][]string{
		"unknown model":               {"whisper-tiny"},
		"unknown model behind a good": {whisperCanonical, "whisper-tiny"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChatbotTestCtrl(t, whisperService())
			body, contentType, _ := whisperForm(t, names...)
			ctx, _ := newRenameCtx("/audio/transcriptions", contentType)
			_, err := prepare(t, c, ctx, body)
			require.ErrorContains(t, err, `"whisper-tiny"`)
			require.True(t, ctx.GetBool("ignoreError"))
			require.Equal(t, 1, mismatches(c, "whisper-tiny"))
		})
	}
}

// --- responses ---

// exchange is one served request: prepared, answered by the engine, and written
// back by the handler that owns the response shape.
type exchange struct {
	svc         config.Service
	path        string
	contentType string
	request     []byte
	upstream    *http.Response
	handle      func(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error
}

func (e exchange) run(t *testing.T) (*Ctrl, *httptest.ResponseRecorder) {
	t.Helper()
	c := newChatbotTestCtrl(t, e.svc)
	c.reconciliationDB = &mockReconciliationDB{}
	ctx, rec := newRenameCtx(e.path, e.contentType)
	forwarded, err := prepare(t, c, ctx, e.request)
	require.NoError(t, err)
	require.NoError(t, e.handle(c, ctx, e.upstream, forwarded))
	return c, rec
}

func handleChat(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleChargingResponse(ctx, resp, model.User{}, "0", forwarded, whitelistReq())
}

func handleChatStream(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleChargingStreamResponse(ctx, resp, model.User{}, "0", forwarded, whitelistReq())
}

func handleDecisions(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleDecisionsResponse(ctx, resp, model.User{}, "0", forwarded, whitelistReq())
}

func handleSpeech(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleNonStreamingSpeechToText(ctx, resp, forwarded, whitelistReq())
}

func handleSpeechStream(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleStreamingSpeechToText(ctx, resp, forwarded, whitelistReq())
}

func chatExchange(requested, answered string) exchange {
	return exchange{
		svc: chatService(), path: "/chat/completions", contentType: "application/json",
		request: []byte(`{"messages":[{"content":"hi","role":"user"}],"model":"` + requested + `"}`),
		upstream: upstreamResponse("application/json",
			`{"id":"up","model":"`+answered+`","choices":[{"index":0,"message":{"role":"assistant","content":"a<b"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`),
		handle: handleChat,
	}
}

func TestChatResponse_NamesTheModelAsRequested(t *testing.T) {
	for _, requested := range []string{canonicalName, onChainName} {
		t.Run(requested, func(t *testing.T) {
			_, rec := chatExchange(requested, engineName).run(t)
			require.Equal(t, requested, modelOf(t, rec.Body.Bytes()))
			require.Contains(t, rec.Body.String(), `"content":"a<b"`)
		})
	}
	t.Run("a name the broker did not forward stays", func(t *testing.T) {
		_, rec := chatExchange(canonicalName, engineName+"-snapshot").run(t)
		require.Equal(t, engineName+"-snapshot", modelOf(t, rec.Body.Bytes()))
	})
	t.Run("no model requested", func(t *testing.T) {
		e := chatExchange(canonicalName, engineName)
		e.request = []byte(`{"messages":[]}`)
		_, rec := e.run(t)
		require.Equal(t, engineName, modelOf(t, rec.Body.Bytes()))
	})
}

func TestChatResponse_RenamedBodyIsTheSignedOne(t *testing.T) {
	c, rec := chatExchange(canonicalName, engineName).run(t)
	sig, err := c.GetChatSignature(rec.Header().Get("ZG-Res-Key"))
	require.NoError(t, err)
	_, response, _ := strings.Cut(sig.Text, ":")
	require.Equal(t, sha256Hex(rec.Body.Bytes()), response)
}

// The remote TEE signed these bytes, so the client can only check them unchanged.
func TestChatResponse_RemotelySignedBodyIsLeftAlone(t *testing.T) {
	e := chatExchange(canonicalName, engineName)
	e.svc.TargetSeparated = true
	_, rec := e.run(t)
	require.Equal(t, engineName, modelOf(t, rec.Body.Bytes()))
}

func TestChatStream_NamesTheModelAsRequested(t *testing.T) {
	for name, tc := range map[string]struct {
		path, events string
		want         int
	}{
		"openai": {"/chat/completions",
			"data: {\"id\":\"up\",\"model\":\"" + engineName + "\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"id\":\"up\",\"model\": \"" + engineName + "\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n" +
				"data: [DONE]\n\n", 2},
		"anthropic": {"/messages",
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"up\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + engineName + "\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := chatExchange(canonicalName, "")
			e.path, e.upstream, e.handle = tc.path, upstreamResponse("text/event-stream", tc.events), handleChatStream
			c, rec := e.run(t)
			require.NotContains(t, rec.Body.String(), engineName)
			require.Equal(t, tc.want, strings.Count(rec.Body.String(), `"`+canonicalName+`"`), rec.Body.String())

			sig, err := c.GetChatSignature(rec.Header().Get("ZG-Res-Key"))
			require.NoError(t, err)
			_, response, _ := strings.Cut(sig.Text, ":")
			require.Equal(t, sha256Hex(rec.Body.Bytes()), response)
		})
	}
}

func decisionsExchange() exchange {
	return exchange{
		svc: decisionsService(), path: "/decisions", contentType: "application/json",
		request: []byte(`{"model":"` + velaCanonical + `","state":"s","questions":{}}`),
		upstream: upstreamResponse("application/json",
			`{"id":"up","model":"`+velaOnChain+`","answers":{"model":{"type":"noul","noul":0.9007199254740993}},"usage":{"input_tokens":12}}`),
		handle: handleDecisions,
	}
}

func TestDecisionsResponse_NamesTheModelAsRequested(t *testing.T) {
	t.Run("plain", func(t *testing.T) {
		e := decisionsExchange()
		c, rec := e.run(t)
		require.Equal(t, velaCanonical, modelOf(t, rec.Body.Bytes()))
		require.Contains(t, rec.Body.String(), `"answers":{"model":{"type":"noul","noul":0.9007199254740993}}`)
		requireSignedAsReceived(t, c, rec, e.request)
	})
	t.Run("compressed", func(t *testing.T) {
		e := decisionsExchange()
		plain, err := io.ReadAll(e.upstream.Body)
		require.NoError(t, err)
		e.upstream = upstreamResponse("application/json", string(gzipped(t, string(plain))))
		e.upstream.Header.Set("Content-Encoding", "gzip")
		handle := e.handle
		e.handle = func(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
			ctx.Header("Content-Encoding", "gzip") // copied from the upstream by ProcessHTTPRequest
			return handle(c, ctx, resp, forwarded)
		}
		c, rec := e.run(t)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Equal(t, velaCanonical, modelOf(t, rec.Body.Bytes()))
		requireSignedAsReceived(t, c, rec, e.request)
	})
}

// A sealed reply is signed here even when the remote TEE signs plain ones, so it is
// renamed on that topology too.
func TestDecisionsResponse_SealedFrameNamesTheModelAsRequested(t *testing.T) {
	for _, separated := range []bool{false, true} {
		f := newE2EEFixture(t)
		f.c.Service = decisionsService()
		f.c.Service.TargetSeparated = separated
		f.c.reconciliationDB = &mockReconciliationDB{}
		f.c.serviceCache = newChatbotTestCtrl(t, f.c.Service).serviceCache

		plain := decisionsPlainRequest(t)
		plain["model"] = mustRaw(t, velaCanonical)
		env, err := wire.SealRequestFor(wire.ProfileDecisions, f.encPub, plain, nil, f.signerAddr, f.clientEphPub)
		require.NoError(t, err)
		sealed, err := json.Marshal(env)
		require.NoError(t, err)

		ctx, rec := newRenameCtx("/decisions", "application/json")
		opened, err := unsealOn(f.c, ctx, sealed)
		require.NoError(t, err)
		forwarded, err := prepare(t, f.c, ctx, opened)
		require.NoError(t, err)
		require.Equal(t, velaOnChain, modelOf(t, forwarded))
		require.NoError(t, handleDecisions(f.c, ctx, decisionsExchange().upstream, forwarded))

		var frame wire.Response
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &frame))
		require.Equal(t, `"`+velaCanonical+`"`, string(frame["model"]))
		reply, err := wire.OpenResponseFor(wire.ProfileDecisions, f.clientEphSk, frame)
		require.NoError(t, err)
		require.Contains(t, string(reply["answers"]), "noul")

		sig, err := f.c.GetChatSignature(rec.Header().Get("ZG-Res-Key"))
		require.NoError(t, err)
		require.NoError(t, brokerChatSig(sig).VerifyE2EE(env, frame, f.signerAddr, ethRecover))
	}
}

func TestSpeechResponse_NamesTheModelAsRequested(t *testing.T) {
	form, contentType, _ := whisperForm(t, whisperCanonical)
	t.Run("json", func(t *testing.T) {
		c, rec := exchange{
			svc: whisperService(), path: "/audio/transcriptions", contentType: contentType, request: form,
			upstream: upstreamResponse("application/json", `{"model":"`+whisperOnChain+`","text":"hello","usage":{"type":"duration","seconds":3}}`),
			handle:   handleSpeech,
		}.run(t)
		require.Equal(t, whisperCanonical, modelOf(t, rec.Body.Bytes()))
		requireSignedAsReceived(t, c, rec, form)
	})
	t.Run("stream", func(t *testing.T) {
		c, rec := exchange{
			svc: whisperService(), path: "/audio/transcriptions", contentType: contentType, request: form,
			upstream: upstreamResponse("text/event-stream",
				"data: {\"id\":\"t\",\"model\":\""+whisperOnChain+"\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"+
					"data: {\"id\":\"t\",\"model\":\""+whisperOnChain+"\",\"choices\":[],\"usage\":{\"type\":\"duration\",\"seconds\":3}}\n\n"+
					"data: [DONE]\n\n"),
			handle: handleSpeechStream,
		}.run(t)
		require.NotContains(t, rec.Body.String(), whisperOnChain)
		require.Equal(t, 2, strings.Count(rec.Body.String(), `"`+whisperCanonical+`"`))
		requireSignedAsReceived(t, c, rec, form)
	})
}

// An adapter's name was set aside before the swap to its base model; the base model
// being renamed on the way out must not replace it.
func TestSetResponseModel_KeepsTheAdapterName(t *testing.T) {
	c := newChatbotTestCtrl(t, chatService())
	ctx, _ := newRenameCtx("/chat/completions", "application/json")
	ctx.Set(CtxKeyResponseModel, "ft-adapter")
	c.setResponseModel(ctx, onChainName, engineName)
	require.Equal(t, "ft-adapter", ctx.GetString(CtxKeyResponseModel))
}

// An upstream that reads keys regardless of case, as Go does, must find no other
// model behind the one that was checked.
func TestDecisionsRequest_NoSecondModelReachesTheEngine(t *testing.T) {
	for _, body := range []string{
		`{"model":"` + velaOnChain + `","Model":"other","state":"s"}`,
		`{"model":"other","state":"s","model":"` + velaOnChain + `"}`,
	} {
		c := newChatbotTestCtrl(t, decisionsService())
		ctx, _ := newRenameCtx("/decisions", "application/json")
		forwarded, err := prepare(t, c, ctx, []byte(body))
		require.NoError(t, err)
		require.Equal(t, velaOnChain, modelOf(t, forwarded), "%s", forwarded)
		require.Equal(t, 1, strings.Count(string(forwarded), `"model"`))
	}
}

// Refused names are logged, echoed and kept by the mismatch limiter for a day, so an
// oversized one must not get that far.
func TestRequest_OversizedModelNameIsNotKept(t *testing.T) {
	long := strings.Repeat("x", maxModelNameBytes+1)
	form, formType, _ := whisperForm(t, long)
	for _, tc := range []struct {
		svc         config.Service
		path        string
		contentType string
		body        []byte
	}{
		{chatService(), "/chat/completions", "application/json", []byte(`{"model":"` + long + `","messages":[]}`)},
		{decisionsService(), "/decisions", "application/json", []byte(`{"model":"` + long + `","state":"s"}`)},
		{whisperService(), "/audio/transcriptions", formType, form},
		{multiModelService(t, chatService()), "/chat/completions", "application/json", []byte(`{"model":"` + long + `","messages":[]}`)},
		{multiModelService(t, config.Service{Type: constant.ServiceTypeEmbedding, ModelType: "embed"}), "/embeddings", "application/json", []byte(`{"model":"` + long + `","input":"s"}`)},
	} {
		name := tc.svc.Type
		if tc.svc.HasMultiModelPricing() {
			name += " multi-model"
		}
		t.Run(name, func(t *testing.T) {
			c := newChatbotTestCtrl(t, tc.svc)
			ctx, _ := newRenameCtx(tc.path, tc.contentType)
			_, err := prepare(t, c, ctx, tc.body)
			require.Error(t, err)
			require.NotContains(t, err.Error(), long)
			require.Zero(t, mismatches(c, long))
		})
	}
}

// multiModelService is svc serving its one model through an allowlist.
func multiModelService(t *testing.T, svc config.Service) config.Service {
	t.Helper()
	svc.UpstreamModel, svc.CanonicalID = "", ""
	svc.ModelPricing = []config.ModelPricingEntry{{Model: svc.ModelType}}
	require.NoError(t, svc.BuildModelPricingMap())
	return svc
}

// A name of ordinary length is still counted there.
func TestMultiModelRequest_RefusedNameIsCounted(t *testing.T) {
	c := newChatbotTestCtrl(t, multiModelService(t, chatService()))
	ctx, _ := newRenameCtx("/chat/completions", "application/json")
	_, err := prepare(t, c, ctx, []byte(`{"model":"other","messages":[]}`))
	require.ErrorContains(t, err, "other")
	require.Equal(t, 1, mismatches(c, "other"))
}

// Go's multipart reader takes boundaries its writer refuses. A form that needs no
// change must go through under any the reader takes.
func TestMultipartRequest_UnusualBoundaryPassesWhenNothingChanges(t *testing.T) {
	image := config.Service{Type: constant.ServiceTypeImageEditing, ModelType: "edit"}
	for _, boundary := range []string{"a#b", "{a}", strings.Repeat("b", 80)} {
		for _, tc := range []struct {
			svc                config.Service
			path, field, value string
		}{
			{image, "/images/edits", "response_format", "b64_json"},
			{whisperService(), "/audio/transcriptions", "model", whisperOnChain},
		} {
			t.Run(tc.svc.Type+" "+boundary, func(t *testing.T) {
				body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"" + tc.field + "\"\r\n\r\n" +
					tc.value + "\r\n--" + boundary + "--\r\n"
				c := newChatbotTestCtrl(t, tc.svc)
				ctx, _ := newRenameCtx(tc.path, "multipart/form-data; boundary="+boundary)
				forwarded, err := prepare(t, c, ctx, []byte(body))
				require.NoError(t, err)
				require.Equal(t, body, string(forwarded))
			})
		}
	}
}

// LoRA serving must not bring back the rename that a remote signature rules out.
func TestChatRequest_LoRAKeepsRemotelySignedBody(t *testing.T) {
	for _, requested := range []string{canonicalName, "ft-adapter"} {
		for _, separated := range []bool{false, true} {
			svc := chatService()
			svc.TargetSeparated = separated
			c := newChatbotTestCtrl(t, svc)
			c.loraManager = newTestCtrlWithLoRA(t).loraManager
			ctx, _ := newRenameCtx("/chat/completions", "application/json")
			_, err := prepare(t, c, ctx, []byte(`{"model":"`+requested+`","messages":[]}`))
			require.NoError(t, err)

			engine := []byte(`{"model":"` + engineName + `"}`)
			want := requested
			if separated {
				want = engineName
			}
			require.Equal(t, want, modelOf(t, c.rewriteResponseModel(ctx, engine)))
		}
	}
}

// Image forms run to tens of megabytes, so a rewrite may hold one copy, not several.
func TestRewriteMultipartResponseFormat_CopiesTheFormOnce(t *testing.T) {
	const size = 8 << 20
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("response_format", "url"))
	image, err := w.CreateFormFile("image", "a.png")
	require.NoError(t, err)
	_, err = image.Write(make([]byte, size))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := rewriteMultipartResponseFormat(buf.Bytes(), w.FormDataContentType()); err != nil {
				b.Fatal(err)
			}
		}
	})
	require.Less(t, result.AllocedBytesPerOp(), int64(size*3/2))
}
