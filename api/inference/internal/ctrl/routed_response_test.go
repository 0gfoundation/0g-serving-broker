package ctrl

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type proofWriter struct {
	gin.ResponseWriter
	onWrite func([]byte)
}

func (w proofWriter) Write(b []byte) (int, error) { w.onWrite(b); return w.ResponseWriter.Write(b) }

type terminalReader struct {
	first, final string
	ctx          *gin.Context
}

func (r *terminalReader) Read(p []byte) (int, error) {
	if r.first != "" {
		n := copy(p, r.first)
		r.first = r.first[n:]
		return n, nil
	}
	if r.final == "" {
		return 0, io.EOF
	}
	r.ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
	n := copy(p, r.final)
	r.final = r.final[n:]
	return n, nil
}

func TestRoutedTerminalPublication(t *testing.T) {
	for _, kind := range []string{"chat", "sealed", "speech"} {
		for _, fail := range []bool{false, true} {
			t.Run(kind+map[bool]string{true: "/failure", false: "/success"}[fail], func(t *testing.T) {
				f := newE2EEFixture(t)
				c := f.c
				ctx, _, _ := f.newSealedHandlerCtx(t)
				if kind != "sealed" {
					ctx, _ = gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool, 1)})
					ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				}
				c.Service.ProviderType = constant.ProviderTypeCentralized
				c.Service.ProviderIdentity = "alpha"
				c.SetUpstream(&testRoutedUpstream{})
				if fail {
					c.teeService.ProviderSigner = nil
				}
				r := &terminalReader{ctx: ctx, first: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n", final: "data: [DONE]\n\n"}
				if kind == "speech" {
					c.Service.Type = "speech-to-text"
					r.first = "data: {\"type\":\"transcript.text.delta\",\"delta\":\"hi\"}\n\n"
					r.final = "data: {\"type\":\"transcript.text.done\"}\n\n"
				}
				early, terminal := false, false
				ctx.Writer = proofWriter{ctx.Writer, func(b []byte) {
					if ctx.GetString(CtxKeyUpstreamCertFingerprint) == "" {
						early = true
						return
					}
					terminal = true
					require.False(t, fail)
					sig, err := c.GetChatSignature(ctx.Writer.Header().Get("ZG-Res-Key"))
					require.NoError(t, err)
					if kind == "sealed" {
						require.NotNil(t, sig.RoutingProof)
					} else {
						require.Equal(t, "alpha", sig.ProviderIdentity)
					}
				}}
				resp := &http.Response{Body: io.NopCloser(r), Header: http.Header{}, StatusCode: 200}
				var err error
				if kind == "speech" {
					err = c.handleStreamingSpeechToText(ctx, resp, nil, whitelistReq())
				} else {
					err = c.handleChargingStreamResponse(ctx, resp, model.User{}, "0", nil, whitelistReq())
				}
				require.True(t, early)
				require.Equal(t, !fail, terminal)
				if fail {
					require.Error(t, err)
					require.Empty(t, c.reconciliationDB.(*mockReconciliationDB).calls)
					_, getErr := c.GetChatSignature(ctx.Writer.Header().Get("ZG-Res-Key"))
					require.Error(t, getErr)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

const testImageReply = `{"created":1,"data":[{"b64_json":"iVBORw0KGgoAAAAB"}]}`

func imageReply() *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(testImageReply))}
}

type imageRoute struct{ Upstream }

func (imageRoute) Forward(_ *http.Request, _, _ string, publish func(string)) (*http.Response, error) {
	publish(strings.Repeat("a", 64))
	return imageReply(), nil
}

func TestRoutedURLProof(t *testing.T) {
	for _, kind := range []string{"text-to-image", "image-editing"} {
		for _, async := range []bool{false, true} {
			t.Run(kind+map[bool]string{true: "/async", false: "/sync"}[async], func(t *testing.T) {
				store := newMockDB()
				c := newTestCtrl(store, "https://alpha.test")
				f := newE2EEFixture(t)
				c.teeService, c.svcCache, c.chatCacheExpiration = f.c.teeService, f.c.svcCache, time.Minute
				c.Service.Type = kind
				c.Service.ModelType = "image"
				c.Service.ProviderType = constant.ProviderTypeCentralized
				c.Service.ProviderIdentity = "alpha"
				c.Service.ServingURL = "https://broker.test"
				c.SetUpstream(imageRoute{})
				stats := &mockReconciliationDB{}
				c.reconciliationDB = stats
				require.NoError(t, c.SetupImageStoreForTest(t.TempDir()))
				ctx := newTestGinContext()
				req := []byte(`{"model":"image","prompt":"cat","response_format":"url"}`)
				var body []byte
				var key string
				if async {
					id, err := c.SubmitAsyncJob(ctx, "user", kind, []byte(`{"Content-Type":["application/json"]}`), req, true, nil)
					require.NoError(t, err)
					params := <-c.asyncJobQueue
					require.NotNil(t, params.BillingReq.CreatedAt)
					received := time.Now().UTC().Add(-2 * time.Hour)
					*params.BillingReq.CreatedAt = received
					c.processAsyncJob(params)
					job, err := store.GetAsyncJob(id)
					require.NoError(t, err)
					require.Equal(t, model.AsyncJobStatusCompleted, job.Status, job.ErrorMessage)
					var headers map[string][]string
					require.NoError(t, json.Unmarshal(job.ResponseHeaders, &headers))
					key = headers["ZG-Res-Key"][0]
					body = job.ResponseBody
					require.Len(t, stats.calls, 1)
					require.Equal(t, received.Truncate(time.Hour), stats.calls[0].Hour)
				} else {
					w := httptest.NewRecorder()
					ctx, _ = gin.CreateTestContext(w)
					ctx.Request = httptest.NewRequest("POST", "/", bytes.NewReader(req))
					ctx.Set("clientResponseFormat", "url")
					ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
					handler := c.handleTextToImageResponse
					if kind == "image-editing" {
						handler = c.handleImageEditingResponse
					}
					require.NoError(t, handler(ctx, imageReply(), model.User{}, "0", req, model.Request{OutputCount: 1, IsWhitelisted: true, ServiceName: kind}))
					body = w.Body.Bytes()
					key = w.Header().Get("ZG-Res-Key")
				}
				require.Contains(t, string(body), `"url"`)
				sig, err := c.GetChatSignature(key)
				require.NoError(t, err)
				require.Equal(t, sha256Hex(body), strings.Split(sig.Text, ":")[1])
			})
		}
	}
}

func TestRoutedChatRequestProof(t *testing.T) {
	f := newE2EEFixture(t)
	c := f.c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.Service.ModelType = "chat"
	c.serviceCache = newTestCtrl(newMockDB(), "").serviceCache
	c.Service.TargetSeparated = true
	c.SetUpstream(&testRoutedUpstream{})
	c.reconciliationDB = &mockReconciliationDB{}
	original := []byte(`{"model":"chat","messages":[{"role":"developer","content":"test"}]}`)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(original))
	req, err := c.PrepareHTTPRequest(ctx, "https://alpha.test/chat/completions", original, "chatbot")
	require.NoError(t, err)
	forwarded, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.NotEqual(t, original, forwarded)
	ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`))}
	require.NoError(t, c.handleChatbotResponse(ctx, resp, model.User{}, "0", forwarded, whitelistReq()))
	sig, err := c.GetChatSignature(w.Header().Get("ZG-Res-Key"))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(sig.Text, sha256Hex(original)+":"+sha256Hex(w.Body.Bytes())+":"))
}
