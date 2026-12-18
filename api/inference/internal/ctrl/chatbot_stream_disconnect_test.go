package ctrl

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// disconnectedWriter is a client whose connection is already closed when the
// upstream answers.
type disconnectedWriter struct{ *httptest.ResponseRecorder }

func (disconnectedWriter) CloseNotify() <-chan bool          { c := make(chan bool, 1); c <- true; return c }
func (disconnectedWriter) Write([]byte) (int, error)         { return 0, syscall.EPIPE }
func (w disconnectedWriter) WriteString(string) (int, error) { return w.Write(nil) }

// An SPML stream, plain or sealed, is read to its end independently of the client
// connection: the usage the request is billed and paid out from comes last.
func TestSPMLStreamIsReadToTheEndWithoutAClient(t *testing.T) {
	const sse = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":60,\"completion_tokens\":40,\"total_tokens\":100}}\n\ndata: [DONE]\n\n"
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name   string
		sealed bool
	}{{"plain", false}, {"sealed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2EEFixture(t)
			f.c.reconciliationDB = &mockReconciliationDB{}
			f.c.Service.ProviderType = constant.ProviderTypeSPML
			f.c.serviceCache = cache.New(time.Minute, time.Minute)
			f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)
			ctx, _ := gin.CreateTestContext(disconnectedWriter{httptest.NewRecorder()})
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			if tc.sealed {
				if _, err := unsealOn(f.c, ctx, f.sealRequest(t, f.signerAddr)); err != nil {
					t.Fatal(err)
				}
			}
			body := strings.NewReader(sse)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}
			if err := f.c.handleChargingStreamResponse(ctx, resp, model.User{}, "0",
				[]byte(`{"model":"gpt-4o","stream":true,"messages":[]}`), whitelistReq()); err != nil {
				t.Fatal(err)
			}
			if body.Len() != 0 {
				t.Errorf("%d of %d bytes left unread", body.Len(), len(sse))
			}
		})
	}
}
