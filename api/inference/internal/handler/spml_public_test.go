package handler

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
)

// spmlHandler is a spml broker's handler whose spml is the given URL.
func spmlHandler(t *testing.T, spmlURL string) *Handler {
	t.Helper()
	gin.SetMode(gin.TestMode)
	l, err := log.GetLogger(&commonconfig.LoggerConfig{Format: "text", Level: "error"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Service.ProviderType = constant.ProviderTypeSPML
	cfg.Spml.VerifierURL = spmlURL
	cfg.Spml.VerifierAddress = "0x1111111111111111111111111111111111111111"
	cfg.Spml.Payout.Enabled = true
	cfg.ProviderHttp.TotalTimeout = 5 * time.Second
	contract := &providercontract.ProviderContract{ProviderAddress: "0xf92082dC0268623849e35c9B62BD05047d27191e"}
	return &Handler{ctrl: ctrl.New(nil, contract, cfg, nil, nil, nil, l), logger: l}
}

// R08 (mutation campaign): a voucher fetch that does not authenticate is
// refused with 401 and never reaches the spml — the relay would otherwise hand
// any caller a node's earnings, and be an open door to the spml besides.
func TestGetPayoutVoucherRefusesUnauthenticated(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"nodes":{}}`))
	}))
	defer srv.Close()
	h := spmlHandler(t, srv.URL)
	now := strconv.FormatInt(time.Now().Unix(), 10)
	for name, hdr := range map[string][2]string{
		"no headers":    {"", ""},
		"bad signature": {now, "0x" + strings.Repeat("00", 65)},
		"not hex":       {now, "zz"},
	} {
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/payout/voucher", nil)
		if hdr[0] != "" {
			ctx.Request.Header.Set(constant.HeaderZGNodeTs, hdr[0])
			ctx.Request.Header.Set(constant.HeaderZGNodeSig, hdr[1])
		}
		h.GetPayoutVoucher(ctx)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401 (%s)", name, w.Code, w.Body.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("an unauthenticated fetch reached the spml %d time(s)", hits.Load())
	}
}

// Review item 2: the relay's error body is public. It says the spml could not
// be reached, not where the spml is.
func TestGetSpmlAttestationErrorNamesNoUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream detail", http.StatusInternalServerError)
	}))
	defer srv.Close()
	h := spmlHandler(t, srv.URL)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/attestation/spml", nil)
	h.GetSpmlAttestation(ctx)
	host := strings.TrimPrefix(srv.URL, "http://")
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), host) || strings.Contains(w.Body.String(), "upstream detail") {
		t.Fatalf("status %d body %s (must be 502 and name neither %s nor the upstream's answer)", w.Code, w.Body.String(), host)
	}
}
