package ctrl

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The async worker historically uses the service target even when a default
// chat model has a different target. Only an injected adapter may change that.
func TestDefaultAsyncDestination(t *testing.T) {
	for _, kind := range []string{constant.ProviderTypeDecentralized, constant.ProviderTypeStandard, constant.ProviderTypeSPML} {
		t.Run(kind, func(t *testing.T) {
			store := newMockDB()
			c := newTestCtrl(store, "http://engine:8200/v1")
			c.Service.ProviderType = kind
			c.Service.Type = constant.ServiceTypeChatbot
			c.Service.ModelType = "one"
			if kind == constant.ProviderTypeSPML {
				c.hooks = &spmlHooks{}
			} else {
				c.Service.ModelPricing = []config.ModelPricingEntry{{Model: "one", TargetURL: "http://other:8200/v1", InputPrice: "10", OutputPrice: "20"}}
				require.NoError(t, c.Service.BuildModelPricingMap())
			}
			require.Nil(t, c.upstream())
			require.Panics(t, func() { c.SetUpstream(&testRoutedUpstream{}) })
			require.Nil(t, c.upstream())
			for _, op := range []string{"text-to-image", "image-editing"} {
				require.NoError(t, store.CreateAsyncJob(model.AsyncJob{JobID: op, Status: model.AsyncJobStatusPending, ServiceType: op}))
				dst := new(captureDestination)
				c.httpClient.Transport = dst
				c.processAsyncJob(asyncJobParams{JobID: op, ServiceType: op, RequestBody: []byte(`{"prompt":"sample","n":1}`), IsWhitelisted: true})
				require.Equal(t, "engine:8200", dst.host)
			}
		})
	}
}

type captureDestination struct{ host string }

func (d *captureDestination) RoundTrip(r *http.Request) (*http.Response, error) {
	d.host = r.URL.Host
	return nil, errors.New("stop before network")
}

type testRoutedUpstream struct {
	Upstream
	called bool
}

func (u *testRoutedUpstream) Forward(*http.Request, string, string, func(string)) (*http.Response, error) {
	u.called = true
	return nil, errors.New("adapter called")
}

func TestRoutedHooksAreInstanceLocal(t *testing.T) {
	c := &Ctrl{Service: config.Service{ProviderType: constant.ProviderTypeCentralized}, hooks: refusingHooks{blocked: true}}
	other := &Ctrl{Service: c.Service}
	u := new(testRoutedUpstream)
	c.SetUpstream(u)
	require.Nil(t, other.upstream())
	blocked, _ := c.providerHooks().settlementBlocked()
	require.True(t, blocked)
	_, err := c.sendUpstream(nil, "", "", nil)
	require.ErrorContains(t, err, "adapter called")
	require.True(t, u.called)
	require.Panics(t, func() { c.SetUpstream(u) })
}
