//go:build integration

package ctrl

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

type meteredSpeechRoute struct {
	Upstream
	format string
	file   string
}

func (r *meteredSpeechRoute) Forward(req *http.Request, _, _ string, publish func(string)) (*http.Response, error) {
	if err := req.ParseMultipartForm(1024); err != nil {
		return nil, err
	}
	defer req.MultipartForm.RemoveAll()
	r.format = req.FormValue("response_format")
	part, header, err := req.FormFile("file")
	if err != nil {
		return nil, err
	}
	defer part.Close()
	audio, err := io.ReadAll(part)
	if err != nil {
		return nil, err
	}
	r.file = header.Filename + ":" + string(audio)
	publish(strings.Repeat("a", 64))
	reply := `{"text":"Hello there","duration":12.5}`
	if r.format == "text" {
		reply = "Hello there"
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(reply))}, nil
}

func TestRoutedWhisperTextCharge(t *testing.T) {
	c := newE2EEFixture(t).c
	c.db = setupReconcileCtrl(t).db
	require.NoError(t, c.db.Migrate())
	c.contract = &providercontract.ProviderContract{ProviderAddress: "provider"}
	c.Service.ProviderType = constant.ProviderTypeCentralized
	c.Service.Type = "speech-to-text"
	c.Service.ProviderIdentity = "alpha"
	c.Service.ModelType = "whisper-1"
	c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "whisper-1", ProviderIdentity: "alpha", InputPrice: "1000", OutputPrice: "0"}}
	require.NoError(t, c.Service.BuildModelPricingMap())
	route := new(meteredSpeechRoute)
	c.SetUpstream(route)
	row := model.Request{RequestHash: "transcript", UserAddress: "alice", ServiceName: c.Service.Type, Upstream: "alpha", InputFee: "0", Fee: "0", Nonce: "1"}
	require.NoError(t, c.db.CreateUserAccounts([]model.User{{User: "alice"}}))
	require.NoError(t, c.db.CreateRequest(row))
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	require.NoError(t, writer.WriteField("model", "whisper-1"))
	require.NoError(t, writer.WriteField("response_format", "text"))
	part, err := writer.CreateFormFile("file", "test.wav")
	require.NoError(t, err)
	_, err = part.Write([]byte("test-audio\x00"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	raw, ct := form.Bytes(), writer.FormDataContentType()
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest("POST", "/audio/transcriptions", bytes.NewReader(raw))
	ctx.Request.Header.Set("Content-Type", ct)
	ctx.Set(CtxKeyResolvedModel, "whisper-1")
	ctx.Set(CtxKeyResolvedIdentity, "alpha")
	require.NoError(t, c.ProcessHTTPRequest(ctx, c.Service.Type, ctx.Request, row, "0", true))
	require.Equal(t, "verbose_json", route.format)
	require.Equal(t, "test.wav:test-audio\x00", route.file)
	require.Equal(t, "Hello there", w.Body.String())
	sig, err := c.GetChatSignature(w.Header().Get("ZG-Res-Key"))
	require.NoError(t, err)
	require.Equal(t, sha256Hex(raw)+":"+sha256Hex(w.Body.Bytes())+":centralized:alpha:"+strings.Repeat("a", 64), sig.Text)
	saved, err := c.db.GetRequest(row.RequestHash)
	require.NoError(t, err)
	require.EqualValues(t, 13, saved.InputCount)
	require.Equal(t, "13000", saved.Fee)
}
