package ctrl

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"

	teeutil "github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The model names these tests serve: a model and its canonical id, and a second
// model that is the service's default, so that a request resolved to the default
// shows.
const (
	typedModel       = "Org/Model-8B"
	typedCanonical   = "model-8b"
	defaultModel     = "Org/Default-1B"
	defaultCanonical = "default-1b"
)

var typedImage = []byte("image bytes")

// typedRequest is one way a client posts to a service type: as JSON or as a form.
type typedRequest struct {
	svcType  string
	path     string
	form     bool
	response string // %s is the model the engine names
	handle   func(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error
}

func (r typedRequest) name() string {
	if r.form {
		return r.svcType + " form"
	}
	return r.svcType
}

// body is a request naming each of names, beside fields a rewrite must leave alone.
func (r typedRequest) body(t *testing.T, names ...string) (body []byte, contentType string) {
	t.Helper()
	if !r.form {
		fields := `"seed":9007199254740993,"prompt":"a<b & c>d","response_format":"b64_json"`
		for _, name := range names {
			fields = `"model":"` + name + `",` + fields
		}
		return []byte("{" + fields + "}"), "application/json"
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, name := range names {
		require.NoError(t, w.WriteField("model", name))
	}
	require.NoError(t, w.WriteField("prompt", "a<b & c>d"))
	file, err := w.CreateFormFile("file", "a.bin")
	require.NoError(t, err)
	_, err = file.Write([]byte("\x00\xffname=\"model\"\r\n\r\nfake"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

func (r typedRequest) models(t *testing.T, contentType string, body []byte) []string {
	t.Helper()
	if !r.form {
		require.Equal(t, 1, strings.Count(string(body), `"model"`), "%s", body)
		return []string{modelOf(t, body)}
	}
	_, _, fields := readForm(t, contentType, body)
	return fields["model"]
}

func handleEmbedding(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleEmbeddingResponse(ctx, resp, model.User{}, "0", forwarded, whitelistReq())
}

func handleVideo(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	return c.handleVideoGenerationResponse(ctx, resp, model.User{}, "0", forwarded, whitelistReq())
}

func handleTextToImage(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	req := whitelistReq()
	req.OutputCount = 1
	return c.handleTextToImageResponse(ctx, resp, model.User{}, "0", forwarded, req)
}

func handleImageEditing(c *Ctrl, ctx *gin.Context, resp *http.Response, forwarded []byte) error {
	req := whitelistReq()
	req.OutputCount = 1
	return c.handleImageEditingResponse(ctx, resp, model.User{}, "0", forwarded, req)
}

func typedRequests() []typedRequest {
	image := `{"model":"%s","data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(typedImage) + `"}]}`
	video := `{"id":"job-1","model":"%s","status":"completed","seconds":"4","size":"1280x720"}`
	return []typedRequest{
		{constant.ServiceTypeEmbedding, "/embeddings", false, `{"model":"%s","data":[{"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`, handleEmbedding},
		{constant.ServiceTypeTextToImage, "/images/generations", false, image, handleTextToImage},
		{constant.ServiceTypeImageEditing, "/images/edits", false, image, handleImageEditing},
		{constant.ServiceTypeImageEditing, "/images/edits", true, image, handleImageEditing},
		{constant.ServiceTypeVideoGeneration, "/videos", false, video, handleVideo},
		{constant.ServiceTypeVideoGeneration, "/videos", true, video, handleVideo},
		{constant.ServiceTypeSpeechToText, "/audio/transcriptions", true, `{"model":"%s","text":"hello","usage":{"type":"duration","seconds":3}}`, handleSpeech},
	}
}

// servesSeveral reports whether service.modelPricing takes this type.
func (r typedRequest) servesSeveral() bool {
	return r.svcType != constant.ServiceTypeTextToImage && r.svcType != constant.ServiceTypeImageEditing
}

func severalModels(t *testing.T, svcType string, entries ...config.ModelPricingEntry) config.Service {
	t.Helper()
	svc := config.Service{Type: svcType, ModelType: defaultModel, ModelPricing: append([]config.ModelPricingEntry{
		{Model: defaultModel, CanonicalID: defaultCanonical, InputPrice: "1", OutputPrice: "1"},
	}, entries...)}
	require.NoError(t, svc.BuildModelPricingMap())
	return svc
}

// typedService is svcType serving typedModel, alone or beside the default model.
func typedService(t *testing.T, svcType string, several bool) config.Service {
	t.Helper()
	if !several {
		return config.Service{Type: svcType, ModelType: typedModel, CanonicalID: typedCanonical}
	}
	return severalModels(t, svcType, config.ModelPricingEntry{Model: typedModel, CanonicalID: typedCanonical, InputPrice: "1", OutputPrice: "1"})
}

func forEachTypedService(t *testing.T, test func(t *testing.T, r typedRequest, svc config.Service)) {
	for _, r := range typedRequests() {
		t.Run(r.name(), func(t *testing.T) { test(t, r, typedService(t, r.svcType, false)) })
		if r.servesSeveral() {
			t.Run(r.name()+" multi-model", func(t *testing.T) { test(t, r, typedService(t, r.svcType, true)) })
		}
	}
}

func TestTypedRequest_CanonicalIDReachesTheEngineAsTheModel(t *testing.T) {
	forEachTypedService(t, func(t *testing.T, r typedRequest, svc config.Service) {
		body, contentType := r.body(t, typedCanonical)
		c := newChatbotTestCtrl(t, svc)
		ctx, _ := newRenameCtx(r.path, contentType)
		forwarded, err := prepare(t, c, ctx, body)
		require.NoError(t, err)
		require.Equal(t, []string{typedModel}, r.models(t, contentType, forwarded))
		require.Equal(t, typedModel, ctx.GetString(CtxKeyResolvedModel))

		if r.form {
			file, filename, fields := readForm(t, contentType, forwarded)
			sentFile, _, _ := readForm(t, contentType, body)
			require.Equal(t, sentFile, file)
			require.Equal(t, "a.bin", filename)
			require.Equal(t, []string{"a<b & c>d"}, fields["prompt"])
			return
		}
		require.Equal(t, strings.Replace(string(body), typedCanonical, typedModel, 1), string(forwarded))
	})
}

func TestTypedRequest_UnknownModelIsRefused(t *testing.T) {
	forEachTypedService(t, func(t *testing.T, r typedRequest, svc config.Service) {
		body, contentType := r.body(t, "other")
		c := newChatbotTestCtrl(t, svc)
		ctx, _ := newRenameCtx(r.path, contentType)
		_, err := prepare(t, c, ctx, body)
		require.ErrorContains(t, err, "other")
		require.True(t, ctx.GetBool("ignoreError"), "a bad request is the caller's error, not the broker's")
		require.Equal(t, 1, mismatches(c, "other"))
	})
}

// A request that does not use a canonicalId goes upstream as it came, on a service
// that has none and on one serving several models. Images are left out: they are
// rewritten for response_format regardless.
func TestTypedRequest_OtherwiseForwardedVerbatim(t *testing.T) {
	for _, r := range typedRequests() {
		if !r.servesSeveral() || r.svcType == constant.ServiceTypeVideoGeneration && r.form { // the form gains `wait`
			continue
		}
		plain := typedService(t, r.svcType, false)
		plain.CanonicalID = ""
		for name, tc := range map[string]struct {
			svc   config.Service
			names []string
		}{
			"no canonicalId":             {plain, []string{"anything"}},
			"no canonicalId, no model":   {plain, nil},
			"multi-model by model":       {typedService(t, r.svcType, true), []string{typedModel}},
			"multi-model naming nothing": {typedService(t, r.svcType, true), nil},
		} {
			t.Run(r.name()+" "+name, func(t *testing.T) {
				body, contentType := r.body(t, tc.names...)
				c := newChatbotTestCtrl(t, tc.svc)
				ctx, _ := newRenameCtx(r.path, contentType)
				forwarded, err := prepare(t, c, ctx, body)
				require.NoError(t, err)
				require.Equal(t, string(body), string(forwarded))
				_, renamed := ctx.Get(CtxKeyResponseModel)
				require.False(t, renamed)
			})
		}
	}
}

// The price is read off one name, so a request may not hide another behind it. That
// holds whichever names it uses.
func TestTypedRequest_MultiModelNamingTwoModelsIsRefused(t *testing.T) {
	for _, r := range typedRequests() {
		if !r.servesSeveral() {
			continue
		}
		for _, first := range []string{typedCanonical, typedModel, defaultModel} {
			t.Run(r.name()+" "+first, func(t *testing.T) {
				body, contentType := r.body(t, first, defaultModel)
				bodies := [][]byte{body}
				if !r.form {
					bodies = append(bodies,
						[]byte(`{"model":"`+first+`","input":"s","Model":"`+defaultModel+`"}`),
						[]byte(`{"MODEL" : "`+first+`" , "input":{"model":"x"}, "model" : null}`))
				}
				for _, body := range bodies {
					c := newChatbotTestCtrl(t, typedService(t, r.svcType, true))
					ctx, _ := newRenameCtx(r.path, contentType)
					_, err := prepare(t, c, ctx, body)
					require.ErrorContains(t, err, "more than one model", "%s", body)
					require.True(t, ctx.GetBool("ignoreError"))
				}
			})
		}
	}
}

// Nor may a form hide its model where the broker does not read it, and be billed
// as the default one.
func TestTypedRequest_MultiModelFormWithAnUnreadableModelIsRefused(t *testing.T) {
	const head = "--b\r\nContent-Disposition: form-data; name=\"model\""
	for name, tc := range map[string]struct{ contentType, body string }{
		"as a file":      {"multipart/form-data; boundary=b", head + "; filename=\"m\"\r\n\r\n" + typedModel + "\r\n--b--\r\n"},
		"no end":         {"multipart/form-data; boundary=b", head + "\r\n\r\n" + typedModel},
		"two boundaries": {"multipart/form-data; boundary=b; boundary=c", head + "\r\n\r\n" + typedModel + "\r\n--b--\r\n"},
		"no boundary":    {"multipart/form-data", head + "\r\n\r\n" + typedModel + "\r\n--b--\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChatbotTestCtrl(t, typedService(t, constant.ServiceTypeSpeechToText, true))
			ctx, _ := newRenameCtx("/audio/transcriptions", tc.contentType)
			_, err := prepare(t, c, ctx, []byte(tc.body))
			require.Error(t, err)
			require.True(t, ctx.GetBool("ignoreError"))
		})
	}
}

// What Go cannot decode an upstream may: Python's json takes NaN. Billed as the
// default model, it would be served as the one it names.
func TestTypedRequest_MultiModelUnreadableJSONIsRefused(t *testing.T) {
	for _, body := range []string{
		`{"model":"` + typedModel + `","x":NaN}`,
		`{"model":"` + typedModel + `"`,
		`[{"model":"` + typedModel + `"}]`,
		`model=` + typedModel,
	} {
		c := newChatbotTestCtrl(t, typedService(t, constant.ServiceTypeEmbedding, true))
		ctx, _ := newRenameCtx("/embeddings", "application/json")
		_, err := prepare(t, c, ctx, []byte(body))
		require.ErrorContains(t, err, "not a JSON object", "%s", body)
		require.True(t, ctx.GetBool("ignoreError"))
	}
}

// Only the model changes, so a reader that resolves a repeated key its own way finds
// the same value in both bodies.
func TestSetJSONModel(t *testing.T) {
	for body, want := range map[string]string{
		`{"model":"a"}`: `{"model":"n\"<"}`,
		" {\n \"x\" : 1 ,\t\"model\" :\t\"a\" } ":                       " {\n \"x\" : 1 ,\t\"model\" :\t\"n\\\"<\" } ",
		`{"model":null,"size":"2","Size":"1"}`:                          `{"model":"n\"<","size":"2","Size":"1"}`,
		`{"m":{"model":"a"},"model":"b","Model":{"x":[1]},"model":"c"}`: `{"m":{"model":"a"},"model":"n\"<","Model":"n\"<","model":"n\"<"}`,
		`{ }`:                `{"model":"n\"<" }`,
		`{"x":1.50}`:         `{"model":"n\"<","x":1.50}`,
		`{"Model":"a"}`:      `{"model":"n\"<","Model":"n\"<"}`,
		`{"\u006dodel":"a"}`: `{"\u006dodel":"n\"<"}`,
	} {
		got, err := setJSONModel([]byte(body), `n"<`)
		require.NoError(t, err)
		require.Equal(t, strings.ReplaceAll(want, "<", `\u003c`), string(got), "%s", body)
	}
}

// serve runs one request for requested through r's handler on svc.
func (r typedRequest) serve(t *testing.T, svc config.Service, requested, answered string) (c *Ctrl, rec *httptest.ResponseRecorder, sent []byte) {
	t.Helper()
	body, contentType := r.body(t, requested)
	c = newChatbotTestCtrl(t, svc)
	c.reconciliationDB = &mockReconciliationDB{}
	c.videoJobOwnerDB = newMockVideoJobOwnerDB()
	ctx, rec := newRenameCtx(r.path, contentType)
	forwarded, err := prepare(t, c, ctx, body)
	require.NoError(t, err)
	require.NoError(t, r.handle(c, ctx, upstreamResponse("application/json", fmt.Sprintf(r.response, answered)), forwarded))
	return c, rec, body
}

func TestTypedResponse_NamesTheModelAsRequested(t *testing.T) {
	forEachTypedService(t, func(t *testing.T, r typedRequest, svc config.Service) {
		for _, requested := range []string{typedCanonical, typedModel} {
			c, rec, sent := r.serve(t, svc, requested, typedModel)
			require.Equal(t, requested, modelOf(t, rec.Body.Bytes()))
			if requested != typedCanonical {
				continue
			}

			// The signature covers the request as the client sent it. An image response
			// is signed over the decoded images, the others over the body.
			if !r.servesSeveral() {
				sig, err := c.GetChatSignature(rec.Header().Get("ZG-Res-Key"))
				require.NoError(t, err)
				require.Equal(t, sha256Hex(sent)+":"+sha256Hex(typedImage), sig.Text)
				continue
			}
			requireSignedAsReceived(t, c, rec, sent)
		}
	})
}

// An engine that answers for another model says something the client should see.
func TestTypedResponse_AnotherModelStays(t *testing.T) {
	forEachTypedService(t, func(t *testing.T, r typedRequest, svc config.Service) {
		_, rec, _ := r.serve(t, svc, typedCanonical, defaultModel)
		require.Equal(t, defaultModel, modelOf(t, rec.Body.Bytes()))
	})
}

func TestEmbeddingResponse_CompressedBodyIsRenamed(t *testing.T) {
	r := typedRequests()[0]
	body, contentType := r.body(t, typedCanonical)
	c := newChatbotTestCtrl(t, typedService(t, r.svcType, false))
	c.reconciliationDB = &mockReconciliationDB{}
	ctx, rec := newRenameCtx(r.path, contentType)
	forwarded, err := prepare(t, c, ctx, body)
	require.NoError(t, err)

	upstream := upstreamResponse("application/json", string(gzipped(t, fmt.Sprintf(r.response, typedModel))))
	upstream.Header.Set("Content-Encoding", "gzip")
	ctx.Header("Content-Encoding", "gzip") // copied from the upstream by ProcessHTTPRequest
	require.NoError(t, r.handle(c, ctx, upstream, forwarded))
	require.Empty(t, rec.Header().Get("Content-Encoding"))
	require.Equal(t, typedCanonical, modelOf(t, rec.Body.Bytes()))
	requireSignedAsReceived(t, c, rec, body)
}

// A sealed request names the model in its cleartext, and its frame answers in kind.
func TestTypedResponse_SealedFrameNamesTheModelAsRequested(t *testing.T) {
	embedding, image := typedRequests()[0], typedRequests()[1]
	for _, tc := range []struct {
		typedRequest
		profile wire.Profile
		fields  wire.Request
	}{
		{embedding, wire.ProfileEmbedding, wire.Request{"encoding_format": mustRaw(t, "float"), "input": mustRaw(t, "secret")}},
		{image, wire.ProfileImage, wire.Request{"n": mustRaw(t, 1), "response_format": mustRaw(t, "b64_json"), "prompt": mustRaw(t, "secret")}},
	} {
		t.Run(tc.name(), func(t *testing.T) {
			f := newE2EEFixture(t)
			f.c.Service = typedService(t, tc.svcType, false)
			f.c.reconciliationDB = &mockReconciliationDB{}
			f.c.serviceCache = newChatbotTestCtrl(t, f.c.Service).serviceCache

			tc.fields["model"] = mustRaw(t, typedCanonical)
			env, err := wire.SealRequestFor(tc.profile, f.encPub, tc.fields, nil, f.signerAddr, f.clientEphPub)
			require.NoError(t, err)
			sealed, err := json.Marshal(env)
			require.NoError(t, err)

			ctx, rec := newRenameCtx(tc.path, "application/json")
			opened, err := unsealOn(f.c, ctx, sealed)
			require.NoError(t, err)
			forwarded, err := prepare(t, f.c, ctx, opened)
			require.NoError(t, err)
			require.Equal(t, typedModel, modelOf(t, forwarded))
			require.NoError(t, tc.handle(f.c, ctx, upstreamResponse("application/json", fmt.Sprintf(tc.response, typedModel)), forwarded))

			var frame wire.Response
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &frame))
			require.Contains(t, frame, "_e2ee")
			require.Equal(t, `"`+typedCanonical+`"`, string(frame["model"]))
			sig, err := f.c.GetChatSignature(rec.Header().Get("ZG-Res-Key"))
			require.NoError(t, err)
			require.NoError(t, brokerChatSig(sig).VerifyE2EE(env, frame, f.signerAddr, ethRecover))
		})
	}
}

// The completed video is signed by the poller, over the request the client sent.
func TestVideoRequest_PollerSignsTheRequestAsSent(t *testing.T) {
	for _, r := range typedRequests() {
		if r.svcType != constant.ServiceTypeVideoGeneration {
			continue
		}
		t.Run(r.name(), func(t *testing.T) {
			body, contentType := r.body(t, typedCanonical)
			c := newChatbotTestCtrl(t, typedService(t, r.svcType, true))
			polls := newMockVideoPollDB()
			c.videoPollDB, c.videoJobOwnerDB = polls, newMockVideoJobOwnerDB()
			ctx, rec := newRenameCtx(r.path, contentType)
			forwarded, err := prepare(t, c, ctx, body)
			require.NoError(t, err)
			require.NoError(t, r.handle(c, ctx, upstreamResponse("application/json", `{"id":"job-1","model":"`+typedModel+`","status":"queued"}`), forwarded))
			require.Equal(t, typedCanonical, modelOf(t, rec.Body.Bytes()))

			require.Len(t, polls.jobs, 1)
			for _, job := range polls.jobs {
				require.Equal(t, string(body), string(job.RequestBody))
				require.Equal(t, typedModel, job.ResolvedModel)
			}
		})
	}
}

// What the poller bills when the vendor reports no size is the size the vendor was
// asked for, also when the request gives two.
func TestVideoRequest_PollerReadsTheSizeTheUpstreamReads(t *testing.T) {
	body := []byte(`{"model":"` + typedCanonical + `","size":"1080P","seconds":5,"Size":"720P"}`)
	c := newChatbotTestCtrl(t, typedService(t, constant.ServiceTypeVideoGeneration, true))
	polls := newMockVideoPollDB()
	c.videoPollDB, c.videoJobOwnerDB = polls, newMockVideoJobOwnerDB()
	ctx, _ := newRenameCtx("/videos", "application/json")
	forwarded, err := prepare(t, c, ctx, body)
	require.NoError(t, err)
	require.NoError(t, handleVideo(c, ctx, upstreamResponse("application/json", `{"id":"job-1","status":"queued"}`), forwarded))

	_, upstreamReads := videoSecondsSizeFromRequest(forwarded, "application/json")
	require.Len(t, polls.jobs, 1)
	for _, job := range polls.jobs {
		_, billed, _ := resolveVideoBilling([]byte(`{"status":"completed"}`), job.RequestBody, job.RequestContentType)
		require.Equal(t, upstreamReads, billed)
	}
}

// --- several chat models ---

func severalChatModels(t *testing.T) config.Service {
	return severalModels(t, constant.ServiceTypeChatbot,
		config.ModelPricingEntry{Model: onChainName, CanonicalID: canonicalName, UpstreamModel: engineName, ModelAliases: []string{"0gm-latest"}, InputPrice: "1", OutputPrice: "1"},
		config.ModelPricingEntry{Model: config.ModelWildcard, InputPrice: "9", OutputPrice: "9"})
}

func TestMultiModelChat_CanonicalID(t *testing.T) {
	stream := "data: {\"id\":\"up\",\"model\":\"" + engineName + "\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"up\",\"model\":\"" + engineName + "\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	for requested, want := range map[string]struct {
		forwarded, resolved, answered string
	}{
		canonicalName: {engineName, onChainName, canonicalName},
		// Under the names that worked before, the response is what it was.
		onChainName:  {engineName, onChainName, engineName},
		"0gm-latest": {engineName, onChainName, engineName},
		"unlisted":   {"unlisted", "unlisted", engineName},
	} {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%v", requested, streamed), func(t *testing.T) {
				e := chatExchange(requested, engineName)
				if streamed {
					e.upstream, e.handle = upstreamResponse("text/event-stream", stream), handleChatStream
				}
				c := newChatbotTestCtrl(t, severalChatModels(t))
				c.reconciliationDB = &mockReconciliationDB{}
				ctx, rec := newRenameCtx(e.path, e.contentType)
				forwarded, err := prepare(t, c, ctx, e.request)
				require.NoError(t, err)
				require.Equal(t, want.forwarded, modelOf(t, forwarded))
				require.Equal(t, want.resolved, ctx.GetString(CtxKeyResolvedModel))

				require.NoError(t, e.handle(c, ctx, e.upstream, forwarded))
				if !streamed {
					require.Equal(t, want.answered, modelOf(t, rec.Body.Bytes()))
					return
				}
				require.Equal(t, 2, strings.Count(rec.Body.String(), `"model":"`+want.answered+`"`), rec.Body.String())
			})
		}
	}
}

// The router names the upstream it priced, and the canonical id must reach that one.
func TestMultiModelChat_CanonicalIDAtTheNamedUpstream(t *testing.T) {
	svc := severalModels(t, constant.ServiceTypeChatbot,
		config.ModelPricingEntry{Model: onChainName, CanonicalID: canonicalName, ProviderIdentity: "cheap", UpstreamModel: "cheap/0gm", InputPrice: "1", OutputPrice: "1"},
		config.ModelPricingEntry{Model: onChainName, CanonicalID: canonicalName, ProviderIdentity: "dear", UpstreamModel: "dear/0gm", InputPrice: "5", OutputPrice: "5"})
	for identity, upstream := range map[string]string{"": "cheap/0gm", "cheap": "cheap/0gm", "dear": "dear/0gm"} {
		t.Run(upstream+" for "+identity, func(t *testing.T) {
			c := newChatbotTestCtrl(t, svc)
			ctx, _ := newRenameCtx("/chat/completions", "application/json")
			if identity != "" {
				ctx.Request.Header.Set(config.UpstreamIdentityHeader, identity)
			}
			forwarded, err := prepare(t, c, ctx, []byte(`{"model":"`+canonicalName+`","messages":[]}`))
			require.NoError(t, err)
			require.Equal(t, upstream, modelOf(t, forwarded))
			require.Equal(t, canonicalName, modelOf(t, c.rewriteResponseModel(ctx, []byte(`{"model":"`+upstream+`"}`))))
		})
	}
}

// --- async images ---

// asyncImageCtrl is a signing image service whose engine records what it receives.
func asyncImageCtrl(t *testing.T, svcType string) (c *Ctrl, store *mockDB, received *[]byte) {
	t.Helper()
	received = new([]byte)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*received, _ = io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, `{"model":"%s","data":[{"b64_json":"%s"}]}`, typedModel, base64.StdEncoding.EncodeToString(typedImage))
	}))
	t.Cleanup(engine.Close)

	store = newMockDB()
	c = newTestCtrl(store, engine.URL)
	c.Service.Type, c.Service.ModelType, c.Service.CanonicalID = svcType, typedModel, typedCanonical
	c.Service.TargetSeparated = false
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	c.teeService = &teeutil.TeeService{ProviderSigner: key, Address: crypto.PubkeyToAddress(key.PublicKey)}
	c.svcCache = cache.New(cache.NoExpiration, 0)
	return c, store, received
}

func TestAsyncImage_CanonicalID(t *testing.T) {
	for _, r := range typedRequests() {
		if r.servesSeveral() {
			continue
		}
		for requested, want := range map[string]string{typedCanonical: typedCanonical, typedModel: typedModel, "": typedModel} {
			t.Run(r.name()+" "+requested, func(t *testing.T) {
				var names []string
				if requested != "" {
					names = []string{requested}
				}
				body, contentType := r.body(t, names...)
				headers, err := json.Marshal(map[string][]string{"Content-Type": {contentType}})
				require.NoError(t, err)

				c, store, received := asyncImageCtrl(t, r.svcType)
				jobID, err := c.SubmitAsyncJob(newTestGinContext(), "0xuser", r.svcType, headers, body, true, nil)
				require.NoError(t, err)
				c.processAsyncJob(<-c.asyncJobQueue)

				job, err := store.GetAsyncJob(jobID)
				require.NoError(t, err)
				require.Equal(t, model.AsyncJobStatusCompleted, job.Status, job.ErrorMessage)
				require.Equal(t, []string{typedModel}, r.models(t, contentType, *received))
				require.Equal(t, want, modelOf(t, job.ResponseBody))

				var stored map[string][]string
				require.NoError(t, json.Unmarshal(job.ResponseHeaders, &stored))
				require.Len(t, stored["ZG-Res-Key"], 1)
				sig, err := c.GetChatSignature(stored["ZG-Res-Key"][0])
				require.NoError(t, err)
				require.Equal(t, sha256Hex(body)+":"+sha256Hex(typedImage), sig.Text)
			})
		}
	}
}

// A name the service does not go by is answered on the submit, with nothing stored
// and nothing queued.
func TestAsyncImage_UnknownModelIsRefusedOnSubmit(t *testing.T) {
	for _, r := range typedRequests() {
		if r.servesSeveral() {
			continue
		}
		t.Run(r.name(), func(t *testing.T) {
			body, contentType := r.body(t, "other")
			headers, err := json.Marshal(map[string][]string{"Content-Type": {contentType}})
			require.NoError(t, err)
			c, store, _ := asyncImageCtrl(t, r.svcType)
			ctx := newTestGinContext()
			_, err = c.SubmitAsyncJob(ctx, "0xuser", r.svcType, headers, body, true, nil)
			require.ErrorContains(t, err, "other")
			require.True(t, ctx.GetBool("ignoreError"))
			require.Empty(t, store.jobs)
			require.Empty(t, c.asyncJobQueue)
			require.Equal(t, 1, mismatches(c, "other"))
		})
	}
}

// A sealed job is renamed like a plain one; its envelope and its binding are not.
func TestAsyncImage_SealedCanonicalID(t *testing.T) {
	f := newAsyncE2EEFixture(t, http.StatusOK, `{"model":"`+typedModel+`",`+strings.TrimPrefix(asyncImageResponse(1), "{"))
	f.c.Service.ModelType, f.c.Service.CanonicalID = typedModel, "z-image" // what sealSubmit asks for
	envelope := f.sealSubmit(t, 1)
	jobID := f.submitAndRun(t, envelope, true)

	job, err := f.store.GetAsyncJob(jobID)
	require.NoError(t, err)
	require.Equal(t, model.AsyncJobStatusCompleted, job.Status, job.ErrorMessage)
	require.Equal(t, typedModel, modelOf(t, f.received))
	require.Equal(t, string(envelope), string(job.RequestBody))

	raw, err := AssembleSealedAsyncFrame(job.SealedFrame, job.SealedResult)
	require.NoError(t, err)
	var frame wire.Response
	require.NoError(t, json.Unmarshal(raw, &frame))
	opened, err := wire.OpenAsyncImageResult(f.clientEphSk, frame, jobID)
	require.NoError(t, err)
	require.Equal(t, "z-image", modelOf(t, opened["data"]))
}

// A remote TEE signs the engine's answer, so the client can only check it unchanged.
func TestAsyncImage_RemotelySignedResponseIsLeftAlone(t *testing.T) {
	r := typedRequests()[1]
	body, contentType := r.body(t, typedCanonical)
	headers, err := json.Marshal(map[string][]string{"Content-Type": {contentType}})
	require.NoError(t, err)
	c, store, received := asyncImageCtrl(t, r.svcType)
	c.Service.TargetSeparated = true
	jobID, err := c.SubmitAsyncJob(newTestGinContext(), "0xuser", r.svcType, headers, body, true, nil)
	require.NoError(t, err)
	c.processAsyncJob(<-c.asyncJobQueue)
	job, err := store.GetAsyncJob(jobID)
	require.NoError(t, err)
	require.Equal(t, typedModel, modelOf(t, *received))
	require.Equal(t, typedModel, modelOf(t, job.ResponseBody))
}

func TestTypedResponse_RemotelySignedBodyIsLeftAlone(t *testing.T) {
	forEachTypedService(t, func(t *testing.T, r typedRequest, svc config.Service) {
		svc.TargetSeparated = true
		_, rec, _ := r.serve(t, svc, typedCanonical, typedModel)
		require.Equal(t, typedModel, modelOf(t, rec.Body.Bytes()))
	})
}
