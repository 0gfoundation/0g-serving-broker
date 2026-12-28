package handler

import (
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
)

// The spml routes exist only on a spml broker: a teeml broker must serve exactly the
// routes it served before spml was merged.
func TestSpmlRoutesOnlyForSPML(t *testing.T) {
	gin.SetMode(gin.TestMode)
	spml := []string{"/v1/attestation/spml", "/v1/attestation/spml/scan", "/v1/payout/voucher"}
	for _, tc := range []struct {
		providerType string
		want         bool
	}{
		{constant.ProviderTypeDecentralized, false},
		{constant.ProviderTypeSPML, true},
	} {
		h := &Handler{
			ctrl:        &ctrl.Ctrl{Service: config.Service{ProviderType: tc.providerType}},
			rateLimiter: middleware.NewRateLimiter(rate.Limit(10), 20),
		}
		r := gin.New()
		h.Register(r)
		have := map[string]bool{}
		for _, rt := range r.Routes() {
			have[rt.Path] = true
		}
		for _, p := range spml {
			if have[p] != tc.want {
				t.Errorf("providerType %q: route %s registered = %v, want %v", tc.providerType, p, have[p], tc.want)
			}
		}
	}
}

// A tool service has /v1/tools and no async or LoRA routes, which read a body
// before they know the caller; every other service type keeps them and has no
// /v1/tools, as on main.
func TestToolServiceRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	async := []string{"/v1/async/images/generations", "/v1/async/images/edits", "/v1/async/jobs/:jobID", "/v1/lora/adapters/deploy", "/v1/lora/adapters", "/v1/lora/adapters/:name"}
	for _, svcType := range []string{constant.ServiceTypeTool, constant.ServiceTypeChatbot, constant.ServiceTypeTextToImage, constant.ServiceTypeSpeechToText} {
		h := &Handler{
			ctrl:        &ctrl.Ctrl{Service: config.Service{Type: svcType}},
			rateLimiter: middleware.NewRateLimiter(rate.Limit(10), 20),
		}
		r := gin.New()
		h.Register(r)
		have := map[string]bool{}
		for _, rt := range r.Routes() {
			have[rt.Path] = true
		}
		tool := svcType == constant.ServiceTypeTool
		for _, p := range async {
			if have[p] == tool {
				t.Errorf("%s: route %s registered = %v, want %v", svcType, p, have[p], !tool)
			}
		}
		if have["/v1/tools"] != tool || !have["/v1/e2ee/pubkey"] {
			t.Errorf("%s: /v1/tools registered = %v, /v1/e2ee/pubkey %v", svcType, have["/v1/tools"], have["/v1/e2ee/pubkey"])
		}
	}
}
