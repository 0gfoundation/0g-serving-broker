package ctrl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	brokererrors "github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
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
					r.final = "data: {\"type\":\"transcript.text.done\",\"usage\":{\"type\":\"duration\",\"seconds\":7}}\n\n"
				}
				early, terminal, rejected := false, false, false
				ctx.Writer = proofWriter{ctx.Writer, func(b []byte) {
					if bytes.Contains(b, []byte("stream_unverified")) {
						rejected = true
						return
					}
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
				require.Equal(t, fail && kind != "sealed", rejected)
				calls := c.reconciliationDB.(*mockReconciliationDB).calls
				require.Len(t, calls, 1)
				require.EqualValues(t, 1, calls[0].RequestCount)
				if kind == "speech" {
					require.EqualValues(t, 7, calls[0].InputCount)
				} else {
					require.Zero(t, calls[0].InputCount)
				}
				if fail {
					require.Error(t, err)
					_, getErr := c.GetChatSignature(ctx.Writer.Header().Get("ZG-Res-Key"))
					require.Error(t, getErr)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

const testImageReply = `{"created":1,"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}]}`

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
					require.NotContains(t, string(body), id)
					_, lookupErr := c.GetImage(id, 0)
					require.Error(t, lookupErr)
					var result struct{ Data []struct{ URL string } }
					require.NoError(t, json.Unmarshal(body, &result))
					require.Len(t, result.Data, 1)
					handle := strings.TrimSuffix(strings.TrimPrefix(result.Data[0].URL, "https://broker.test/v1/proxy/images/"), "/0")
					img, getErr := c.GetImage(handle, 0)
					require.NoError(t, getErr)
					require.NotEmpty(t, img)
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

type oneSlotRoute struct{ testRoutedUpstream }

func (*oneSlotRoute) NativeProofLimit() int { return 1 }

func TestRoutedProofCapacity(t *testing.T) {
	c := newE2EEFixture(t).c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.chatCacheExpiration = -1
	route := &oneSlotRoute{}
	c.SetUpstream(route)
	key, err := c.reserveProof()
	require.NoError(t, err)
	ctx := newTestGinContext()
	require.Error(t, c.ProcessHTTPRequest(ctx, "chatbot", ctx.Request, model.Request{}, "0", true))
	require.Equal(t, 503, ctx.Writer.Status())
	require.False(t, route.called)
	c.releaseProof(key)
	id, err := c.reserveProof()
	require.NoError(t, err)
	require.NoError(t, c.cacheProof(c.chatCacheKey(id), ChatSignature{Text: "queued"}))
	c.releaseProof(id)
	_, expiry, found := c.svcCache.GetWithExpiration(c.chatCacheKey(id))
	require.True(t, found)
	require.True(t, expiry.After(time.Now()))
	_, err = c.reserveProof()
	require.Error(t, err)
	require.NoError(t, c.cacheProof(c.chatCacheKey(id), ChatSignature{Text: "terminal"}))
	require.Error(t, c.cacheProof("other", ChatSignature{}))
	c.svcCache.Delete(c.chatCacheKey(id))
	_, err = c.reserveProof()
	require.NoError(t, err)
}

func TestRoutedSTTUsage(t *testing.T) {
	for _, tc := range []struct {
		raw, unit     string
		input, output int64
	}{
		{`{"type":"duration","seconds":12.5}`, "seconds", 13, 0},
		{`{"type":"tokens","input_tokens":18,"output_tokens":3,"total_tokens":21}`, "tokens", 18, 3},
	} {
		t.Run(tc.unit, func(t *testing.T) {
			c := newE2EEFixture(t).c
			stats := &mockReconciliationDB{}
			c.reconciliationDB = stats
			c.Service.ProviderType = constant.ProviderTypeCentralized
			c.Service.ProviderIdentity = "alpha"
			c.Service.Type = "speech-to-text"
			c.SetUpstream(&testRoutedUpstream{})
			ctx, _ := gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool, 1)})
			ctx.Request = httptest.NewRequest("POST", "/", nil)
			r := &terminalReader{ctx: ctx, final: "data: {\"type\":\"transcript.text.done\",\"usage\":" + tc.raw + "}\n\n"}
			resp := &http.Response{Body: io.NopCloser(r), Header: http.Header{}, StatusCode: 200}
			require.NoError(t, c.handleStreamingSpeechToText(ctx, resp, nil, model.Request{IsWhitelisted: true, ServiceName: "speech-to-text"}))
			require.Len(t, stats.calls, 1)
			require.Equal(t, tc.unit, stats.calls[0].Unit)
			require.Equal(t, tc.input, stats.calls[0].InputCount)
			require.Equal(t, tc.output, stats.calls[0].OutputCount)
		})
	}
}

func TestEmptyDecodedImage(t *testing.T) {
	c := newE2EEFixture(t).c
	body := []byte(`{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="},{"b64_json":"\r\n"}]}`)
	images, err := c.deliveryImages(body, 2)
	require.NoError(t, err)
	require.Len(t, images, 2)
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.SetUpstream(&testRoutedUpstream{})
	images, err = c.deliveryImages(body, 2)
	require.Error(t, err)
	require.Empty(t, images)
	_, err = c.deliveryImages([]byte(`{"data":[{"b64_json":"YWJj"}]}`), 1)
	require.Error(t, err)
}

func TestRoutedImageCountAndSignerFailure(t *testing.T) {
	for _, fail := range []bool{true, false} {
		c := newE2EEFixture(t).c
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.Service.ProviderIdentity = "alpha"
		c.Service.Type = "image-editing"
		c.SetUpstream(&testRoutedUpstream{})
		stats := &mockReconciliationDB{}
		c.reconciliationDB = stats
		if fail {
			c.teeService.ProviderSigner = nil
		}
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest("POST", "/", nil)
		ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
		err := c.handleImageEditingResponse(ctx, imageReply(), model.User{}, "100", nil, model.Request{OutputCount: 4, IsWhitelisted: true, ServiceName: "image-editing"})
		if fail {
			require.Error(t, err)
			require.Len(t, stats.calls, 1)
			require.EqualValues(t, 1, stats.calls[0].OutputCount)
			require.Empty(t, w.Header().Get("ZG-Res-Key"))
			require.NotContains(t, w.Body.String(), "b64_json")
		} else {
			require.NoError(t, err)
			require.Len(t, stats.calls, 1)
			require.Equal(t, int64(1), stats.calls[0].OutputCount)
		}
	}
}

func TestAcceptedVideoSurvivesSignerFailure(t *testing.T) {
	store := newMockVideoPollDB()
	c := newTestVideoPollCtrlWithSigning(t, store, "https://alpha.test")
	c.videoJobOwnerDB = newMockVideoJobOwnerDB()
	c.videoPollEnabled.Store(true)
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.Service.Type = "video-generation"
	c.SetUpstream(&testRoutedUpstream{})
	c.teeService.ProviderSigner = nil
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest("POST", "/", nil)
	ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
	reply := imageReply()
	reply.Body = io.NopCloser(strings.NewReader(`{"id":"task123","status":"queued"}`))
	received := time.Now().UTC().Add(-2 * time.Hour)
	require.NoError(t, c.handleVideoGenerationResponse(ctx, reply, model.User{}, "1", nil, model.Request{Model: model.Model{CreatedAt: &received}, IsWhitelisted: true, Upstream: "alpha"}))
	stats := &mockReconciliationDB{}
	c.reconciliationDB = stats
	c.recordWhitelistedVideoPollUsage(store.get(1), 3, "")
	require.Equal(t, received.Truncate(time.Hour), stats.calls[0].Hour)
	require.Equal(t, 202, w.Code)
	require.Empty(t, w.Header().Get("ZG-Res-Key"))
	require.Equal(t, "pending", w.Header().Get("ZG-Proof-Status"))
	require.NotEmpty(t, store.get(1).ChatKey)
}

type busyRoute struct{ Upstream }

func (busyRoute) Forward(*http.Request, string, string, func(string)) (*http.Response, error) {
	return nil, brokererrors.NewServiceUnavailable("local evidence capacity exhausted")
}
func TestRoutedEvidenceCapacity(t *testing.T) {
	c := newE2EEFixture(t).c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.SetUpstream(busyRoute{})
	ctx := newTestGinContext()
	require.Error(t, c.ProcessHTTPRequest(ctx, "chatbot", ctx.Request, model.Request{}, "0", true))
	require.Equal(t, 503, ctx.Writer.Status())
	require.Equal(t, monitor.FailureSourceBroker, ctx.GetString(monitor.CtxKeyFailureSource))
}

type pendingRoute struct {
	Upstream
	job model.VideoPollJob
	err error
}

func (u *pendingRoute) SaveRegistration(_ string, j model.VideoPollJob, _, _ string) error {
	u.job = j
	return u.err
}
func (*pendingRoute) ReplayRegistrations(context.Context, string, func(model.VideoPollJob, string, string) error) error {
	return nil
}
func TestRoutedVideoPending(t *testing.T) {
	for _, fail := range []bool{true, false} {
		store := newMockVideoPollDB()
		store.errOnCreate = errors.New("private DB detail")
		c := newTestVideoPollCtrlWithSigning(t, store, "https://alpha.test")
		c.contract = &providercontract.ProviderContract{ProviderAddress: "provider"}
		c.videoPollEnabled.Store(true)
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.Service.ProviderIdentity = "alpha"
		c.Service.Type = "video-generation"
		stats := &mockReconciliationDB{}
		c.reconciliationDB = stats
		route := new(pendingRoute)
		if fail {
			route.err = errors.New("cannot save")
		}
		c.SetUpstream(route)
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest("POST", "/", nil)
		ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
		reply := imageReply()
		reply.Body = io.NopCloser(strings.NewReader(`{"id":"task123","status":"queued"}`))
		err := c.handleVideoGenerationResponse(ctx, reply, model.User{}, "1", nil, model.Request{RequestHash: "hash", UserAddress: "owner", IsWhitelisted: true, Upstream: "alpha"})
		require.Equal(t, "task123", route.job.ProviderJobID)
		require.NotContains(t, w.Body.String(), "private DB detail")
		if fail {
			require.Error(t, err)
			require.Equal(t, 500, w.Code)
			require.Len(t, stats.calls, 1)
		} else {
			require.NoError(t, err)
			require.Equal(t, 202, w.Code)
			require.Equal(t, "pending", w.Header().Get("ZG-Registration-Status"))
			require.Empty(t, stats.calls)
		}
	}
}

type imageTransportError struct{ error }

func (imageTransportError) UpstreamResponseReceived() bool { return true }

type rawImageRoute struct {
	failure error
	Upstream
	data string
}

func (r rawImageRoute) Forward(_ *http.Request, _, _ string, publish func(string)) (*http.Response, error) {
	if r.failure != nil {
		return nil, r.failure
	}
	publish(strings.Repeat("a", 64))
	resp := imageReply()
	resp.Body = io.NopCloser(strings.NewReader(r.data))
	return resp, nil
}
func TestRoutedAsyncDataProof(t *testing.T) {
	for _, data := range []string{"invalid", `{"data":[{"url":"https://example.com/"}]}`, ` { "data" : [{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=","revised_prompt":"<a&b>"}] }
`} {
		store := newMockDB()
		c := newTestCtrl(store, "https://alpha.test")
		f := newE2EEFixture(t)
		c.teeService, c.svcCache = f.c.teeService, f.c.svcCache
		c.Service.Type = "text-to-image"
		c.Service.ModelType = "image"
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.Service.ProviderIdentity = "alpha"
		c.SetUpstream(rawImageRoute{data: data})
		c.reconciliationDB = &mockReconciliationDB{}
		id, err := c.SubmitAsyncJob(newTestGinContext(), "user", c.Service.Type, []byte(`{"Content-Type":["application/json"]}`), []byte(`{"model":"image","prompt":"cat","response_format":"b64_json"}`), true, nil)
		require.NoError(t, err)
		c.processAsyncJob(<-c.asyncJobQueue)
		job, err := store.GetAsyncJob(id)
		require.NoError(t, err)
		stats := c.reconciliationDB.(*mockReconciliationDB)
		require.Len(t, stats.calls, 1)
		require.EqualValues(t, 1, stats.calls[0].RequestCount)
		if !strings.Contains(data, "b64_json") {
			require.Zero(t, stats.calls[0].OutputCount)
			require.Equal(t, model.AsyncJobStatusFailed, job.Status)
			continue
		}
		require.Equal(t, model.AsyncJobStatusCompleted, job.Status, job.ErrorMessage)
		require.EqualValues(t, 1, stats.calls[0].OutputCount)
		var headers map[string][]string
		require.NoError(t, json.Unmarshal(job.ResponseHeaders, &headers))
		sig, err := c.GetChatSignature(headers["ZG-Res-Key"][0])
		require.NoError(t, err)
		expected, err := json.Marshal(json.RawMessage(data))
		require.NoError(t, err)
		require.Equal(t, expected, job.ResponseBody)
		require.Equal(t, sha256Hex(expected), strings.Split(sig.Text, ":")[1])
	}
}

func TestRoutedVideoStorageBoundary(t *testing.T) {
	c := newTestCtrl(newMockDB(), "https://alpha.test")
	c.Service.Type = constant.ServiceTypeVideoGeneration
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ModelType = "video"
	route := &testRoutedUpstream{}
	c.SetUpstream(route)
	body := make([]byte, model.MaxVideoPollRequestBytes+1)
	for _, tc := range []struct {
		size, header int
		ok           bool
	}{
		{len(body) - 1, 255, true}, {len(body), 16, false}, {1024, 256, false},
	} {
		ctx := newTestGinContext()
		ctx.Request.Header.Set("Content-Type", strings.Repeat("a", tc.header))
		req, err := c.PrepareHTTPRequest(ctx, "https://alpha.test/videos", body[:tc.size], c.Service.Type)
		if tc.ok {
			require.NoError(t, err)
			require.NotNil(t, req)
			continue
		}
		require.Nil(t, req)
		require.Error(t, err)
		brokererrors.Response(ctx, err)
		require.Equal(t, http.StatusRequestEntityTooLarge, ctx.Writer.Status())
		require.Equal(t, monitor.FailureSourceClient, ctx.GetString(monitor.CtxKeyFailureSource))
	}
	require.False(t, route.called)
}

func TestRoutedAsyncWhitelistFailure(t *testing.T) {
	for _, kind := range []string{"image-editing", "text-to-image"} {
		for _, failure := range []string{"url", "empty", "sign", "store", "before", "after"} {
			t.Run(kind+"/"+failure, func(t *testing.T) {
				store := newMockDB()
				c := newTestCtrl(store, "https://alpha.test")
				f := newE2EEFixture(t)
				c.teeService, c.svcCache = f.c.teeService, f.c.svcCache
				c.Service.Type = kind
				c.Service.ModelType = "image"
				c.Service.ProviderType = constant.ProviderTypeCentralized
				c.Service.ProviderIdentity = "alpha"
				data, format, want := testImageReply, "b64_json", 1
				if failure == "empty" {
					data, want = `{"data":[{"b64_json":"\r\n"}]}`, 0
				}
				if failure == "url" {
					data, format, want = `{"data":[{"url":"https://bad.test"}]}`, "url", 0
				}
				if failure == "sign" || failure == "store" {
					format = "url"
					c.Service.ServingURL = "https://broker.test"
					require.NoError(t, c.SetupImageStoreForTest(t.TempDir()))
				}
				if failure == "sign" {
					c.teeService.ProviderSigner = nil
				}
				route := rawImageRoute{data: data}
				switch failure {
				case "before":
					route.failure = errors.New("route unavailable")
				case "after":
					route.failure = imageTransportError{errors.New("image receipt unavailable")}
					want = 0
				}
				c.SetUpstream(route)
				stats := &mockReconciliationDB{}
				c.reconciliationDB = stats
				id, err := c.SubmitAsyncJob(newTestGinContext(), "user", kind, []byte(`{"Content-Type":["application/json"]}`), []byte(`{"model":"image","n":4,"prompt":"cat","response_format":"`+format+`"}`), true, nil)
				require.NoError(t, err)
				params := <-c.asyncJobQueue
				received := time.Now().UTC().Add(-2 * time.Hour)
				params.BillingReq.CreatedAt = &received
				if failure == "store" {
					c.asyncDB = &countingMockDB{inner: store, callCount: new(int32), failUpdateOnCall: 2}
				}
				c.processAsyncJob(params)
				if failure == "sign" || failure == "store" {
					_, lookupErr := c.GetImage(id, 0)
					require.Error(t, lookupErr)
				}
				_, cached := c.svcCache.Get(c.chatCacheKey(params.ProofKey))
				require.False(t, cached)
				job, err := store.GetAsyncJob(id)
				require.NoError(t, err)
				require.Equal(t, model.AsyncJobStatusFailed, job.Status)
				if failure == "before" {
					require.Empty(t, stats.calls)
					return
				}
				require.Len(t, stats.calls, 1)
				require.EqualValues(t, 1, stats.calls[0].RequestCount)
				require.EqualValues(t, want, stats.calls[0].OutputCount)
				require.Equal(t, received.Truncate(time.Hour), stats.calls[0].Hour)
			})
		}
	}
}

func TestRoutedWhitelistSigningFailure(t *testing.T) {
	for _, tc := range []struct {
		kind, body string
		input      int
	}{
		{"chatbot", `{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":3}}`, 12},
		{"embedding", `{"data":[],"usage":{"total_tokens":13}}`, 13},
		{"embedding", `{"data":[]}`, 0},
		{"speech-to-text", `{"text":"hello","duration":14}`, 14},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			c := newE2EEFixture(t).c
			c.serviceCache = newTestCtrl(newMockDB(), "https://alpha.test").serviceCache
			c.reconciliationDB = &mockReconciliationDB{}
			c.Service.Type = tc.kind
			c.Service.ProviderType = constant.ProviderTypeCentralized
			c.Service.ProviderIdentity = "alpha"
			c.SetUpstream(&testRoutedUpstream{})
			c.teeService.ProviderSigner = nil
			ctx := newTestGinContext()
			ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			req := whitelistReq()
			req.ServiceName, req.Upstream = tc.kind, "beta"
			var err error
			switch tc.kind {
			case "chatbot":
				err = c.handleChargingResponse(ctx, resp, model.User{}, "0", nil, req)
			case "embedding":
				err = c.handleEmbeddingResponse(ctx, resp, model.User{}, "0", []byte(`{"input":"test"}`), req)
			case "speech-to-text":
				err = c.handleNonStreamingSpeechToText(ctx, resp, nil, req)
			}
			require.Error(t, err)
			calls := c.reconciliationDB.(*mockReconciliationDB).calls
			require.Len(t, calls, 1)
			require.EqualValues(t, 1, calls[0].RequestCount)
			require.EqualValues(t, tc.input, calls[0].InputCount)
			require.Equal(t, "beta", calls[0].Upstream)
		})
	}
}

func TestRoutedSingleVendor(t *testing.T) {
	c := newTestCtrl(newMockDB(), "https://alpha.test")
	c.Service.Type = "text-to-image"
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.SetUpstream(imageRoute{})
	ctx := newTestGinContext()
	ctx.Request.Header.Set("X-0G-Upstream", "beta")
	body := []byte(`{"model":"image","prompt":"x"}`)
	_, err := c.PrepareHTTPRequest(ctx, "https://alpha.test/images/generations", body, c.Service.Type)
	require.ErrorContains(t, err, "unsupported upstream")
	_, err = c.SubmitAsyncJob(ctx, "user", c.Service.Type, nil, body, true, nil)
	require.ErrorContains(t, err, "unsupported upstream")
	require.Empty(t, c.asyncJobQueue)
	ctx.Request.Header.Set("X-0G-Upstream", "alpha")
	require.NoError(t, c.validateRoutedIdentity(ctx))
}

func TestSyncImageTransportReconciliation(t *testing.T) {
	for _, received := range []bool{true, false} {
		c := newE2EEFixture(t).c
		c.Service.ProviderType = constant.ProviderTypeCentralized
		stats := &mockReconciliationDB{}
		c.reconciliationDB = stats
		var err error = errors.New("transport")
		if received {
			err = imageTransportError{err}
		}
		c.SetUpstream(rawImageRoute{failure: err})
		ctx := newTestGinContext()
		ctx.Request = httptest.NewRequest("POST", "/", strings.NewReader("{}"))
		ctx.Request.Header.Set("X-0G-Local-Job", "external")
		require.Error(t, c.ProcessHTTPRequest(ctx, "text-to-image", ctx.Request, model.Request{IsWhitelisted: true, Upstream: "alpha", ServiceName: "text-to-image"}, "0", true))
		require.Empty(t, ctx.Request.Header.Get("X-0G-Local-Job"))
		if received {
			require.Len(t, stats.calls, 1)
			require.Zero(t, stats.calls[0].OutputCount)
		} else {
			require.Empty(t, stats.calls)
		}
	}
}

type retainedRoute struct{ testRoutedUpstream }

func (*retainedRoute) VideoProofRetention() time.Duration { return time.Hour }

func TestRoutedReserveAndRecoveryWindow(t *testing.T) {
	c, ctx := newEstimatedTokenReserveTestCtrl(t)
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.SetUpstream(&retainedRoute{})
	want, err := c.VideoCreateReserve(ctx, []byte(`{"seconds":12,"size":"720p"}`))
	require.NoError(t, err)
	require.NotEqual(t, "0", want)
	got, err := c.VideoCreateReserve(ctx, []byte(`{"seconds":"12","size":"720p"}`))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.NoError(t, c.InitVideoPollScheduler(config.VideoPollConfig{RetentionTTL: 10 * time.Second}))
	require.Equal(t, time.Hour, c.videoPollCfg.RetentionTTL)
}

func TestRoutedQuoteSignatures(t *testing.T) {
	c := newE2EEFixture(t).c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.teeService.Quote = "legacy"
	c.teeService.QuoteV2 = "bound"
	c.teeService.QuoteState = "state"
	_, err := c.GetQuote(context.Background(), true)
	require.NoError(t, err)
	c.SetUpstream(&testRoutedUpstream{})
	for _, legacy := range []bool{false, true} {
		_, err = c.GetQuote(context.Background(), legacy)
		require.Error(t, err)
	}
	state, _ := c.StateQuote()
	require.Empty(t, state)
	c.teeService.QuoteV2Sig = []byte("signed")
	quote, err := c.GetQuote(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, "bound", quote)
}

type captureModel struct {
	Upstream
	sent string
}

func (u *captureModel) Forward(_ *http.Request, _, model string, _ func(string)) (*http.Response, error) {
	u.sent = model
	return nil, errors.New("test stop")
}
func TestRoutedWildcard(t *testing.T) {
	c := newE2EEFixture(t).c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "*", InputPrice: "1", OutputPrice: "2"}}
	require.NoError(t, c.Service.BuildModelPricingMap())
	u := &captureModel{}
	c.SetUpstream(u)
	ctx := newTestGinContext()
	ctx.Set(CtxKeyResolvedModel, "concrete")
	require.Error(t, c.ProcessHTTPRequest(ctx, "chatbot", ctx.Request, whitelistReq(), "0", true))
	require.Equal(t, "concrete", u.sent)
}

func TestVideoWildcardOwner(t *testing.T) {
	c := newE2EEFixture(t).c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "*", ProviderIdentity: "beta", InputPrice: "0", OutputPrice: "2"}}
	require.NoError(t, c.Service.BuildModelPricingMap())
	job := model.VideoPollJob{Upstream: "beta", ResolvedModel: "concrete"}
	require.True(t, c.videoRouteAvailable(job))
	job.Upstream = "alpha"
	require.False(t, c.videoRouteAvailable(job))
}

func (u *pendingRoute) Forward(_ *http.Request, _, _ string, publish func(string)) (*http.Response, error) {
	publish(strings.Repeat("a", 64))
	reply := imageReply()
	reply.Body = io.NopCloser(strings.NewReader(`{"id":"task123","status":"queued"}`))
	return reply, nil
}

func TestPaidVideoRegistrationOutage(t *testing.T) {
	store := newMockVideoPollDB()
	store.errOnCreate = errors.New("registration database offline")
	c := newTestVideoPollCtrlWithSigning(t, store, "https://alpha.test")
	c.contract = &providercontract.ProviderContract{ProviderAddress: "provider"}
	c.videoPollEnabled.Store(true)
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.Service.Type = constant.ServiceTypeVideoGeneration
	route := new(pendingRoute)
	c.SetUpstream(route)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest("POST", "/videos", strings.NewReader(`{"model":"m","seconds":5}`))
	ctx.Set(CtxKeyResolvedModel, "m")
	ctx.Set(CtxKeyVideoReserveFee, "5")
	req := model.Request{RequestHash: "paid", UserAddress: "owner", Upstream: "alpha"}
	require.NoError(t, c.ProcessHTTPRequest(ctx, c.Service.Type, ctx.Request, req, "1", true))
	require.Equal(t, 202, w.Code)
	require.Equal(t, "pending", w.Header().Get("ZG-Registration-Status"))
	require.Contains(t, w.Body.String(), "task123")
	require.Equal(t, "paid", route.job.RequestHash)
	require.False(t, route.job.IsWhitelisted)
}

func TestWhitelistImageLimit(t *testing.T) {
	for _, kind := range []string{"text-to-image", "image-editing"} {
		c := newE2EEFixture(t).c
		c.contract = &providercontract.ProviderContract{ProviderAddress: "provider"}
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.Service.ProviderIdentity = "alpha"
		c.Service.Type = kind
		stats := &mockReconciliationDB{}
		c.reconciliationDB = stats
		c.SetUpstream(rawImageRoute{data: `{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="},{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}]}`})
		ctx := newTestGinContext()
		ctx.Request = httptest.NewRequest("POST", "/", strings.NewReader(`{"model":"image","n":1}`))
		ctx.Request.Header.Set("Content-Type", "application/json")
		require.Error(t, c.ProcessHTTPRequest(ctx, kind, ctx.Request, model.Request{IsWhitelisted: true, Upstream: "alpha", ServiceName: kind}, "0", true))
		require.Len(t, stats.calls, 1)
		require.Zero(t, stats.calls[0].OutputCount)
		require.Empty(t, ctx.Writer.Header().Get("ZG-Res-Key"))
		_, _, err := c.GetTextToImageInputFeeAndImageNum([]byte(`{"n":0}`))
		require.Error(t, err)
	}
}

type statusRoute struct {
	Upstream
	status int
}

func (r statusRoute) Forward(_ *http.Request, _, _ string, _ func(string)) (*http.Response, error) {
	resp := imageReply()
	resp.StatusCode = r.status
	return resp, nil
}
func TestRoutedIncompleteUsage(t *testing.T) {
	for _, kind := range []string{"chatbot", "speech-to-text", "text-to-image", "image-editing"} {
		for _, status := range []int{200, 201, 429} {
			if status == 200 && strings.Contains(kind, "image") {
				continue
			}
			c := newE2EEFixture(t).c
			c.contract = &providercontract.ProviderContract{ProviderAddress: "provider"}
			c.Service.ProviderType = constant.ProviderTypeCentralized
			c.Service.ProviderIdentity = "alpha"
			c.Service.Type = kind
			stats := &mockReconciliationDB{}
			c.reconciliationDB = stats
			c.SetUpstream(statusRoute{status: status})
			ctx, _ := gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool, 1)})
			ctx.Request = httptest.NewRequest("POST", "/", strings.NewReader("{}"))
			received := time.Now().UTC().Add(-2 * time.Hour)
			req := model.Request{Model: model.Model{CreatedAt: &received}, IsWhitelisted: true, ServiceName: kind, Upstream: "alpha"}
			if status == 200 {
				resp := imageReply()
				resp.Body = io.NopCloser(strings.NewReader("data: {}\n\n"))
				if kind == "chatbot" {
					require.Error(t, c.handleChargingStreamResponse(ctx, resp, model.User{}, "0", nil, req))
				} else {
					require.Error(t, c.handleStreamingSpeechToText(ctx, resp, nil, req))
				}
			} else {
				_ = c.ProcessHTTPRequest(ctx, kind, ctx.Request, req, "0", true)
				if status == 201 {
					require.Equal(t, 502, ctx.Writer.Status())
				} else {
					require.Equal(t, status, ctx.Writer.Status())
				}
			}
			require.Len(t, stats.calls, 1, kind, status)
			require.Equal(t, received.Truncate(time.Hour), stats.calls[0].Hour)
			require.Zero(t, stats.calls[0].InputCount)
			require.Zero(t, stats.calls[0].OutputCount)
			_, cached := c.svcCache.Get(c.chatCacheKey(ctx.Writer.Header().Get("ZG-Res-Key")))
			require.False(t, cached)
		}
	}
}

type recoveredOwner struct{ *mockVideoJobOwnerDB }

func (r recoveredOwner) GetVideoJobOwner(id string) (model.VideoJobOwner, error) {
	return model.VideoJobOwner{ProviderJobID: id, Upstream: "beta"}, r.getErr
}
func TestRoutedTimeoutOwner(t *testing.T) {
	store := newMockVideoPollDB()
	c := newTestVideoPollCtrlWithSigning(t, store, "")
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.SetUpstream(&retainedRoute{})
	owner := recoveredOwner{newMockVideoJobOwnerDB()}
	c.videoJobOwnerDB = owner
	owner.getErr = errors.New("temporarily unavailable")
	stats := c.reconciliationDB.(*mockReconciliationDB)
	job := newPendingJob(1, "")
	job.IsWhitelisted = true
	job.ExpiresAt = time.Now().Add(-time.Minute)
	store.jobs[1] = &job
	c.pollVideoJob(job)
	require.Empty(t, stats.calls)
	require.Equal(t, 1, store.rescheduleCalled)
	owner.getErr = nil
	job.Status = model.VideoPollStatusPolling
	c.pollVideoJob(job)
	require.Len(t, stats.calls, 1)
	require.Equal(t, "beta", stats.calls[0].Upstream)
	require.Zero(t, stats.calls[0].OutputCount)
}

func TestRoutedExpiredOwner(t *testing.T) {
	store := newMockVideoPollDB()
	c := newTestVideoPollCtrlWithSigning(t, store, "")
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.SetUpstream(&retainedRoute{})
	c.videoJobOwnerDB = newMockVideoJobOwnerDB()
	job := newPendingJob(1, "")
	job.IsWhitelisted = true
	job.ExpiresAt = time.Now().Add(-config.VideoJobOwnerRetention - time.Hour)
	store.jobs[1] = &job
	c.pollVideoJob(job)
	calls := c.reconciliationDB.(*mockReconciliationDB).calls
	require.Len(t, calls, 1)
	require.Equal(t, "unknown", calls[0].Upstream)
}

func TestVideoReplayDigest(t *testing.T) {
	c := newE2EEFixture(t).c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.SetUpstream(&retainedRoute{})
	final := `{"id":"task","status":"completed"}`
	for _, signed := range []string{`{"id":"task","status":"queued"}`, final} {
		ctx := newTestGinContext()
		ctx.Set(CtxKeyReplayResKey, "key")
		require.NoError(t, c.cacheProof(c.chatCacheKey("key"), ChatSignature{Text: "req:" + sha256Hex([]byte(signed)) + ":centralized:alpha:cert"}))
		resp := imageReply()
		resp.Body = io.NopCloser(strings.NewReader(final))
		require.NoError(t, c.handleResponse(ctx, resp))
		require.Equal(t, signed == final, ctx.Writer.Header().Get("ZG-Res-Key") == "key")
	}
}
func TestRoutedStreamMode(t *testing.T) {
	for _, kind := range []string{"chatbot", "speech-to-text"} {
		for _, want := range []bool{true, false} {
			c := newE2EEFixture(t).c
			c.Service.ProviderType = constant.ProviderTypeCentralized
			c.SetUpstream(&retainedRoute{})
			stats := &mockReconciliationDB{}
			c.reconciliationDB = stats
			ctx := newTestGinContext()
			resp := imageReply()
			req := model.Request{IsWhitelisted: true, ServiceName: kind}
			raw := []byte("{}")
			if !want {
				resp.Header.Set("Content-Type", "text/event-stream; charset=utf-8")
			} else {
				raw = []byte(`{"stream":true}`)
			}
			var err error
			if kind == "chatbot" {
				err = c.handleChatbotResponse(ctx, resp, model.User{}, "0", raw, req)
			} else {
				if want {
					ctx.Request.Header.Set("Content-Type", "multipart/form-data; boundary=b")
					raw = []byte("--b\r\nContent-Disposition: form-data; name=\"stream\"\r\n\r\ntrue\r\n--b--\r\n")
				}
				err = c.handleSpeechToTextResponse(ctx, resp, model.User{}, "0", raw, req)
			}
			require.Error(t, err)
			require.Equal(t, 502, ctx.Writer.Status())
			require.Len(t, stats.calls, 1)
			require.Zero(t, stats.calls[0].InputCount)
		}
	}
}

type statementRoute struct{ imageRoute }

func (statementRoute) StatementModel(identity, name, _ string, _ []byte) string {
	return identity + "-" + name
}
func TestStatementRollup(t *testing.T) {
	c := newTestCtrl(newMockDB(), "https://alpha.test")
	c.Service.Type = "text-to-image"
	c.Service.ModelType = "image"
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	require.Equal(t, "image", c.StatementModel("image", "alpha", "", nil))
	c.SetUpstream(statementRoute{})
	stats := &mockReconciliationDB{}
	c.reconciliationDB = stats
	f := newE2EEFixture(t)
	c.teeService, c.svcCache = f.c.teeService, f.c.svcCache
	_, err := c.SubmitAsyncJob(newTestGinContext(), "user", c.Service.Type, []byte(`{"Content-Type":["application/json"]}`), []byte(`{"model":"image","prompt":"cat"}`), true, nil)
	require.NoError(t, err)
	params := <-c.asyncJobQueue
	require.Equal(t, "image", params.RouteModel)
	require.Equal(t, "alpha-image", params.BillingReq.ModelName)
	c.processAsyncJob(params)
	require.Len(t, stats.calls, 1)
	require.Equal(t, "alpha-image", stats.calls[0].Model)
	c.Service.ModelType = "doubao"
	c.recordWhitelistedVideoPollUsage(model.VideoPollJob{ResolvedModel: "doubao", Upstream: "beta"}, 5, "")
	require.Equal(t, "beta-doubao", stats.calls[1].Model)
}

type binaryRoute struct {
	Upstream
	status int
}

func (b binaryRoute) RouteVideoRead(*http.Request, string, string) error { return nil }
func (b binaryRoute) Forward(*http.Request, string, string, func(string)) (*http.Response, error) {
	resp := imageReply()
	resp.StatusCode = b.status
	resp.Header.Set("Content-Type", "video/mp4")
	resp.Header.Set("Content-Range", "bytes 1-3/4")
	resp.Body = io.NopCloser(strings.NewReader("a\x00b"))
	return resp, nil
}
func TestRoutedContentRange(t *testing.T) {
	for _, code := range []int{200, 206} {
		c := newE2EEFixture(t).c
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.SetUpstream(binaryRoute{status: code})
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest("GET", "/videos/task/content", nil)
		ctx.Set(ctxVideoID, "task")
		ctx.Set(ctxVideoVendor, "alpha")
		require.NoError(t, c.ProcessHTTPRequest(ctx, "video-generation", ctx.Request, model.Request{}, "0", false))
		require.Equal(t, code, w.Code)
		require.Equal(t, "a\x00b", w.Body.String())
		require.Equal(t, "bytes 1-3/4", w.Header().Get("Content-Range"))
		require.Empty(t, w.Header().Get("ZG-Res-Key"))
		require.Empty(t, ctx.GetString(monitor.CtxKeyFailureSource))
	}
}

func TestRoutedExpiredImage(t *testing.T) {
	info := &config.ModelInfo{Name: "expired", Description: "retired model", ContextLength: 1, Architecture: &config.ModelArchitecture{Modality: "text->image", InputModalities: []string{"text"}, OutputModalities: []string{"image"}}, SupportedParameters: []string{"n"}, ExpirationDate: "2000-01-01T00:00:00Z"}
	require.NoError(t, info.Validate("text-to-image"))
	for _, multi := range []bool{false, true} {
		c := newTestCtrl(newMockDB(), "https://alpha.test")
		c.Service.Type = "text-to-image"
		c.Service.ModelType = "image"
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.Service.ProviderIdentity = "alpha"
		c.SetUpstream(imageRoute{})
		if multi {
			c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "image", ProviderIdentity: "beta", ModelInfo: info, OutputPrice: "2"}, {Model: "image", ProviderIdentity: "alpha", OutputPrice: "1"}}
			require.NoError(t, c.Service.BuildModelPricingMap())
		} else {
			c.Service.ModelInfo = info
		}
		for _, white := range []bool{false, true} {
			ctx := newTestGinContext()
			if multi {
				ctx.Request.Header.Set("X-0G-Upstream", "beta")
			}
			_, err := c.SubmitAsyncJob(ctx, "user", c.Service.Type, []byte(`{"Content-Type":["application/json"]}`), []byte(`{"model":"image","prompt":"cat"}`), white, nil)
			require.Error(t, err)
			brokererrors.Response(ctx, brokererrors.Wrap(err, "submit async job"))
			require.Equal(t, http.StatusGone, ctx.Writer.Status())
			require.Equal(t, "no-store", ctx.Writer.Header().Get("Cache-Control"))
			require.Equal(t, monitor.RejectionModelExpired, ctx.GetString(monitor.CtxKeyRejectionReason))
			require.Empty(t, c.asyncJobQueue)
		}
	}
}

func TestRoutedSealedFrameFailure(t *testing.T) {
	f := newE2EEFixture(t)
	ctx, w, _ := f.newSealedHandlerCtx(t)
	c := f.c
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ProviderIdentity = "alpha"
	c.SetUpstream(&testRoutedUpstream{})
	reader := &terminalReader{ctx: ctx, first: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"private\"}}]}\n\ndata: invalid\n\n"}
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(reader)}
	err := c.handleChargingStreamResponse(ctx, resp, model.User{}, "0", nil, whitelistReq())
	require.ErrorContains(t, err, "seal stream frame")
	require.Contains(t, w.Body.String(), "data:")
	require.NotContains(t, w.Body.String(), "private")
	require.NotContains(t, w.Body.String(), "[DONE]")
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if line != "" {
			require.True(t, strings.HasPrefix(line, "data:"), "unexpected plaintext appended to sealed stream")
		}
	}
	_, err = c.GetChatSignature(w.Header().Get("ZG-Res-Key"))
	require.Error(t, err)
	calls := c.reconciliationDB.(*mockReconciliationDB).calls
	require.Len(t, calls, 1)
	require.Zero(t, calls[0].OutputCount)
}

func TestRoutedImageReserve(t *testing.T) {
	c := newTestCtrl(newMockDB(), "https://alpha.test")
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "image", ProviderIdentity: "alpha", OutputPrice: "100"}, {Model: "image", ProviderIdentity: "beta", OutputPrice: "200"}}
	require.NoError(t, c.Service.BuildModelPricingMap())
	ctx := newTestGinContext()
	ctx.Set(CtxKeyResolvedModel, "image")
	ctx.Set(CtxKeyResolvedIdentity, "beta")
	req := model.Request{ServiceName: "text-to-image", OutputCount: 3, InputFee: "0"}
	_, hold, err := c.MediaReserve(ctx, req)
	require.NoError(t, err)
	require.Empty(t, hold)
	c.SetUpstream(imageRoute{})
	for _, kind := range []string{"image-editing", "text-to-image"} {
		req.ServiceName = kind
		price, hold, err := c.MediaReserve(ctx, req)
		require.NoError(t, err)
		require.Equal(t, "200", price)
		require.Equal(t, "600", hold)
	}
	unlock := c.LockMediaAdmission("0xAB")
	acquired := make(chan struct{})
	go func() { defer c.LockMediaAdmission("0xab")(); close(acquired) }()
	select {
	case <-acquired:
		t.Fatal("concurrent reserve passed the same wallet")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("admission remained locked")
	}
}

func TestRoutedUnmeteredSpeech(t *testing.T) {
	for _, stream := range []bool{true, false} {
		f := newE2EEFixture(t)
		c := f.c
		c.Service.ProviderType = constant.ProviderTypeCentralized
		c.Service.Type = "speech-to-text"
		c.Service.ProviderIdentity = "alpha"
		c.SetUpstream(&testRoutedUpstream{})
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(&closeNotifyRecorder{ResponseRecorder: w, closed: make(chan bool, 1)})
		ctx.Request = httptest.NewRequest("POST", "/", nil)
		ctx.Set(CtxKeyUpstreamCertFingerprint, strings.Repeat("a", 64))
		resp := imageReply()
		resp.Body = io.NopCloser(strings.NewReader("Hello there"))
		var err error
		if stream {
			resp.Body = io.NopCloser(strings.NewReader("data: {\"type\":\"transcript.text.done\",\"text\":\"Hello there\"}\n\n"))
			err = c.handleStreamingSpeechToText(ctx, resp, nil, model.Request{})
		} else {
			err = c.handleNonStreamingSpeechToText(ctx, resp, nil, model.Request{})
		}
		require.Error(t, err)
		require.NotContains(t, w.Body.String(), "Hello there")
		if stream {
			require.Contains(t, w.Body.String(), "stream_unverified")
		} else {
			require.Equal(t, 502, w.Code)
		}
		_, err = c.GetChatSignature(w.Header().Get("ZG-Res-Key"))
		require.Error(t, err)
	}
}
