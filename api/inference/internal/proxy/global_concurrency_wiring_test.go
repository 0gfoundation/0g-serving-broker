package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// Pins the wiring, which is the only part of this gate that does real work and
// was previously untested: every other test exercised one side against a stub —
// the middleware against a counter closure, record() called directly, the
// failure-source table with the context key set by hand — so nothing held the
// three together. Two mutations left the entire suite green: passing a nil
// callback (a functional revert of the whole change), and passing the per-user
// RejectionConcurrency constant instead of the global one, which merges a
// broker-wide shed into the per-user series.
//
// New() and this test both construct the middleware via
// globalConcurrencyMiddleware, so neither mutation survives here.
func TestGlobalConcurrencyMiddlewareRecordsTheGlobalReason(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logger := &captureLogger{}
	p := &Proxy{
		concurrencyLimiter: middleware.NewConcurrencyLimiter(1),
		rejections:         newTestAggregator(logger),
	}

	var reason interface{}
	var reasonFound bool
	var ignore interface{}

	release := make(chan struct{})
	r := gin.New()
	// Stands in for TrackMetrics, which wraps this gate and reads both keys
	// after the chain unwinds — that read is how the real metric labels are
	// derived, so asserting through it is asserting the production path.
	r.Use(func(c *gin.Context) {
		c.Next()
		if c.Writer.Status() != http.StatusServiceUnavailable {
			return
		}
		reason, reasonFound = c.Get(monitor.CtxKeyRejectionReason)
		ignore, _ = c.Get("ignoreError")
	})
	r.Use(p.globalConcurrencyMiddleware())
	r.GET("/x", func(c *gin.Context) {
		<-release
		c.String(http.StatusOK, "ok")
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	}()

	deadline := time.Now().Add(3 * time.Second)
	for p.concurrencyLimiter.GetActive() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the holding request never occupied the only slot")
		}
		time.Sleep(time.Millisecond)
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))

	close(release)
	wg.Wait()

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
	if !reasonFound {
		t.Fatal("no rejection reason stamped — the callback is not wired, so this 503 is an unattributed broker 5xx")
	}
	if reason != monitor.RejectionGlobalConcurrency {
		t.Errorf("reason = %v, want %q (not the per-user %q)",
			reason, monitor.RejectionGlobalConcurrency, monitor.RejectionConcurrency)
	}
	if ignore != true {
		t.Errorf("ignoreError = %v, want true — the shed would count as a broker service error", ignore)
	}

	// The same call must also reach the aggregator, which owns the metric and
	// the periodic summary.
	p.rejections.flush()
	out := logger.all()
	if !strings.Contains(out, monitor.RejectionGlobalConcurrency) {
		t.Errorf("aggregator summary does not name the reason: %q", out)
	}
	if !strings.Contains(out, "1 in last") {
		t.Errorf("aggregator did not count the rejection: %q", out)
	}
}

// A signature fetch must get through while the global cap is full: the response
// it verifies has already completed and been paid for upstream. Everything else
// is still capped, including requests that only look like a signature fetch.
func TestGlobalConcurrencyMiddlewareLetsSignatureFetchesThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := &Proxy{
		concurrencyLimiter: middleware.NewConcurrencyLimiter(1),
		rejections:         newTestAggregator(&captureLogger{}),
	}
	release := make(chan struct{})
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.Any("/v1/proxy/*any", func(c *gin.Context) {
		if c.Param("any") == "/hold" {
			<-release
		}
		c.String(http.StatusOK, "ok")
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/proxy/hold", nil))
	}()
	defer func() {
		close(release)
		wg.Wait()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for p.concurrencyLimiter.GetActive() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the holding request never occupied the only slot")
		}
		time.Sleep(time.Millisecond)
	}

	chunked := func(req *http.Request) { req.ContentLength = -1 }
	for _, tc := range []struct {
		name   string
		method string
		target string
		body   string
		adjust func(*http.Request)
		want   int
	}{
		{"signature fetch", http.MethodGet, "/v1/proxy/signature/chat-1?model=web-search", "", nil, http.StatusOK},
		{"signature fetch without a query", http.MethodGet, "/v1/proxy/signature/chat-1", "", nil, http.StatusOK},
		{"signature fetch under /v1", http.MethodGet, "/v1/proxy/v1/signature/chat-1", "", nil, http.StatusOK},
		{"signature fetch, upper case", http.MethodGet, "/v1/proxy/v1/Signature/chat-1", "", nil, http.StatusOK},
		{"inference request", http.MethodPost, "/v1/proxy/v1/chat/completions", "{}", nil, http.StatusServiceUnavailable},
		{"other GET", http.MethodGet, "/v1/proxy/v1/models", "", nil, http.StatusServiceUnavailable},
		{"attestation report", http.MethodGet, "/v1/proxy/attestation/report", "", nil, http.StatusServiceUnavailable},
		{"POST to the signature path", http.MethodPost, "/v1/proxy/signature/chat-1", "", nil, http.StatusServiceUnavailable},
		{"GET with a body", http.MethodGet, "/v1/proxy/signature/chat-1", "x", nil, http.StatusServiceUnavailable},
		{"GET with a chunked body", http.MethodGet, "/v1/proxy/signature/chat-1", "x", chunked, http.StatusServiceUnavailable},
		{"signature path with no id", http.MethodGet, "/v1/proxy/signature", "", nil, http.StatusServiceUnavailable},
		{"signature path with two segments", http.MethodGet, "/v1/proxy/signature/a/b", "", nil, http.StatusServiceUnavailable},
		{"dot segments", http.MethodGet, "/v1/proxy/signature/x/../../chat/completions", "", nil, http.StatusServiceUnavailable},
		{"path parameter", http.MethodGet, "/v1/proxy/signature/x;y", "", nil, http.StatusServiceUnavailable},
		{"percent-encoded id", http.MethodGet, "/v1/proxy/signature/x%2f..%2fchat", "", nil, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(tc.method, tc.target, body)
			if tc.adjust != nil {
				tc.adjust(req)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("status = %d, want %d", w.Code, tc.want)
			}
		})
	}

	if got := p.concurrencyLimiter.GetActive(); got != 1 {
		t.Errorf("global active = %d, want 1: a signature fetch took or released a global slot", got)
	}
}

// A signature fetch forwarded upstream needs a slot of its own cap. Without one
// it gets 503, recorded as signature_concurrency and kept out of the error count.
func TestAcquireSignatureForward(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := &Proxy{
		signatureLimiter: middleware.NewConcurrencyLimiter(1),
		rejections:       newTestAggregator(&captureLogger{}),
	}

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/proxy/signature/x", nil)
	if !p.acquireSignatureForward(ctx) {
		t.Fatal("refused with the cap empty")
	}
	if got := p.signatureLimiter.GetActive(); got != 1 {
		t.Fatalf("active = %d after a granted forward, want 1", got)
	}

	w := httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/proxy/signature/x", nil)
	if p.acquireSignatureForward(ctx) {
		t.Fatal("granted with the cap full")
	}
	if w.Code != http.StatusServiceUnavailable || !ctx.IsAborted() {
		t.Errorf("status = %d, aborted = %v; want 503, aborted", w.Code, ctx.IsAborted())
	}
	if reason, _ := ctx.Get(monitor.CtxKeyRejectionReason); reason != monitor.RejectionSignatureConcurrency {
		t.Errorf("reason = %v, want %q", reason, monitor.RejectionSignatureConcurrency)
	}
	if ignore, _ := ctx.Get("ignoreError"); ignore != true {
		t.Errorf("ignoreError = %v, want true", ignore)
	}
	if got := p.signatureLimiter.GetActive(); got != 1 {
		t.Errorf("active = %d after a refusal, want 1", got)
	}
}

// With maxSignatureForwardPerIP on, one direct peer gets at most that many
// forwards: past it a 429 recorded as signature_peer_concurrency, charged to
// the caller, while another peer still gets a slot. A forward refused by the
// overall cap gives back the peer slot it took.
func TestAcquireSignatureForwardPerPeer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := &Proxy{
		signatureLimiter:     middleware.NewConcurrencyLimiter(3),
		signaturePeerLimiter: middleware.NewPerUserConcurrencyLimiter(2, nil),
		rejections:           newTestAggregator(&captureLogger{}),
	}
	from := func(peer string) (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/proxy/signature/x", nil)
		ctx.Request.RemoteAddr = peer + ":4000"
		// A forwarding header is not the peer.
		ctx.Request.Header.Set("X-Forwarded-For", "203.0.113.9")
		return ctx, w
	}

	for i := 0; i < 2; i++ {
		if ctx, _ := from("198.51.100.1"); !p.acquireSignatureForward(ctx) {
			t.Fatalf("forward %d of a peer under its cap was refused", i+1)
		}
	}
	ctx, w := from("198.51.100.1")
	if p.acquireSignatureForward(ctx) {
		t.Fatal("a peer over its cap was granted")
	}
	if w.Code != http.StatusTooManyRequests || !ctx.IsAborted() {
		t.Errorf("status = %d, aborted = %v; want 429, aborted", w.Code, ctx.IsAborted())
	}
	if reason, _ := ctx.Get(monitor.CtxKeyRejectionReason); reason != monitor.RejectionSignaturePeerConcurrency {
		t.Errorf("reason = %v, want %q", reason, monitor.RejectionSignaturePeerConcurrency)
	}
	if src, _ := ctx.Get(monitor.CtxKeyFailureSource); src != monitor.FailureSourceClient {
		t.Errorf("failure source = %v, want %q", src, monitor.FailureSourceClient)
	}
	if got := p.signatureLimiter.GetActive(); got != 2 {
		t.Errorf("overall active = %d after a per-peer refusal, want 2", got)
	}

	if ctx, _ := from("198.51.100.2"); !p.acquireSignatureForward(ctx) {
		t.Fatal("another peer was refused")
	}
	// The overall cap (3) is now full: a third peer is refused with 503 and
	// keeps no peer slot.
	ctx, w = from("198.51.100.3")
	if p.acquireSignatureForward(ctx) || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a forward over the overall cap: status %d, want 503", w.Code)
	}
	if got := p.signaturePeerLimiter.GetActiveForUser("198.51.100.3"); got != 0 {
		t.Errorf("peer slots after an overall refusal = %d, want 0", got)
	}

	ctx, _ = from("198.51.100.1")
	p.releaseSignatureForward(ctx.Request)
	if got := p.signaturePeerLimiter.GetActiveForUser("198.51.100.1"); got != 1 {
		t.Errorf("peer slots after a release = %d, want 1", got)
	}
	if got := p.signatureLimiter.GetActive(); got != 2 {
		t.Errorf("overall active after a release = %d, want 2", got)
	}
}

// The per-peer key: an IPv4 peer by its address (an IPv4-mapped IPv6 address
// is the same peer), an IPv6 peer by its /64, never a forwarding header.
func TestDirectPeer(t *testing.T) {
	for _, tc := range []struct{ remote, want string }{
		{"198.51.100.1:4000", "198.51.100.1"},
		{"[::ffff:198.51.100.1]:4000", "198.51.100.1"},
		{"[2001:db8:1:2:aaaa::1]:4000", "2001:db8:1:2::/64"},
		{"[2001:db8:1:2:bbbb::9]:4000", "2001:db8:1:2::/64"},
		{"[2001:db8:1:3::1]:4000", "2001:db8:1:3::/64"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.remote
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		if got := directPeer(r); got != tc.want {
			t.Errorf("directPeer(%s) = %q, want %q", tc.remote, got, tc.want)
		}
	}
}
