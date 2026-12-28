package proxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/0glabs/0g-serving-broker/common/middleware"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// The provider the test sessions are for, and the router: the one whitelisted
// caller of newToolCallerCtrl.
const testToolProvider = "0x00000000000000000000000000000000000000aa"

var (
	testRouterKey  = mustKey()
	testRouterAddr = crypto.PubkeyToAddress(testRouterKey.PublicKey).Hex()
)

func mustKey() *ecdsa.PrivateKey {
	k, err := crypto.GenerateKey()
	if err != nil {
		panic(err)
	}
	return k
}

// newToolCallerCtrl is a ctrl that validates sessions for testToolProvider and
// whitelists only the router. It has no chain client, so a session check that
// read the chain would panic.
func newToolCallerCtrl() *ctrl.Ctrl {
	c := ctrl.NewSessionCtrlForTest(testToolProvider, true, testRouterAddr)
	c.SetLoggerForTest(noopLogger{})
	return c
}

// routerSession is a valid Authorization header of the router.
func routerSession(t *testing.T) string {
	return sessionHeader(t, testRouterKey, testRouterAddr, false)
}

// sessionHeader is an Authorization header whose token names addr, signed by
// key; with badSig the signature is over another token.
func sessionHeader(t *testing.T, key *ecdsa.PrivateKey, addr string, badSig bool) string {
	t.Helper()
	return sessionHeaderWith(t, key, addr, badSig, nil)
}

// sessionHeaderWith is sessionHeader with the token changed by edit before it
// is signed.
func sessionHeaderWith(t *testing.T, key *ecdsa.PrivateKey, addr string, badSig bool, edit func(*ctrl.SessionToken)) string {
	t.Helper()
	token := ctrl.SessionToken{
		Address:   addr,
		Provider:  testToolProvider,
		Timestamp: time.Now().UnixMilli(),
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Nonce:     fmt.Sprintf("n-%d", time.Now().UnixNano()),
		TokenId:   ctrl.EphemeralTokenId,
	}
	if edit != nil {
		edit(&token)
	}
	tokenJSON, err := json.Marshal(token)
	if err != nil {
		t.Fatal(err)
	}
	signed := tokenJSON
	if badSig {
		signed = append([]byte("x"), tokenJSON...)
	}
	hash := crypto.Keccak256Hash([]byte("\x19Ethereum Signed Message:\n32"), crypto.Keccak256(signed))
	sig, err := crypto.Sign(hash.Bytes(), key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	return "Bearer app-sk-" + base64.StdEncoding.EncodeToString([]byte(string(tokenJSON)+"|"+hexutil.Encode(sig)))
}

// readCounter counts the bytes read from a request body.
type readCounter struct {
	r io.Reader
	n int
}

func (b *readCounter) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += n
	return n, err
}

func (b *readCounter) Close() error { return nil }

// On a tool service only a whitelisted caller (here the router), with a valid
// session, gets past the caller gate, and the handler gets its address. Anyone
// else is refused without reading a byte of the body or keeping a slot (that the
// gate comes before the slots is TestToolCallerRefusedWhenSlotsAreFull's), small or large, with the handler's own
// error, as the caller's fault; a stranger is refused on the address it claims,
// without a chain read (this ctrl has no chain client), and counted as
// not_whitelisted under no address, since its claim is unverified.
func TestToolCallerRefusedBeforeSlot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stranger := mustKey()
	strangerAddr := crypto.PubkeyToAddress(stranger.PublicKey).Hex()
	longClaim := strings.Repeat("z", 4096)
	for _, tc := range []struct {
		name     string
		auth     func(t *testing.T) string
		wantCode int
		wantBody string
		wantUser string // the address recorded as not_whitelisted, always none; "-" for no rejection
	}{
		{"router", routerSession, http.StatusOK, "", "-"},
		{"no session", func(*testing.T) string { return "" }, http.StatusBadRequest, "validate session: missing or invalid Authorization header", "-"},
		{"malformed session", func(*testing.T) string { return "Bearer app-sk-!!" }, http.StatusBadRequest, "validate session: invalid base64", "-"},
		{"header too long", func(*testing.T) string { return "Bearer app-sk-" + strings.Repeat("A", maxToolAuthHeader) }, http.StatusBadRequest, "validate session: Authorization header is too long", "-"},
		{"stranger", func(t *testing.T) string { return sessionHeader(t, stranger, strangerAddr, false) }, http.StatusForbidden, `"code":"tool_caller_not_allowed"`, ""},
		{"stranger claiming no address", func(t *testing.T) string { return sessionHeader(t, stranger, longClaim, false) }, http.StatusForbidden, `"code":"tool_caller_not_allowed"`, ""},
		{"stranger claiming the router", func(t *testing.T) string { return sessionHeader(t, stranger, testRouterAddr, false) }, http.StatusBadRequest, "validate session: signature verification failed", "-"},
		{"router, bad signature", func(t *testing.T) string { return sessionHeader(t, testRouterKey, testRouterAddr, true) }, http.StatusBadRequest, "validate session: signature verification failed", "-"},
	} {
		for _, size := range []int{512, 2 << 20} {
			t.Run(fmt.Sprintf("%s, %d bytes", tc.name, size), func(t *testing.T) {
				p := newLargeBodyProxy(constant.ServiceTypeTool)
				reached, caller := false, ""
				var ignored bool
				var reason any
				r := gin.New()
				r.Use(func(c *gin.Context) {
					c.Next()
					ignored = c.GetBool("ignoreError")
					reason, _ = c.Get(monitor.CtxKeyRejectionReason)
				})
				r.Use(p.globalConcurrencyMiddleware())
				r.POST("/v1/proxy/tools/run", func(c *gin.Context) {
					reached, caller = true, c.GetString(ctxKeyToolCaller)
					c.Status(http.StatusOK)
				})
				body := &readCounter{r: strings.NewReader(strings.Repeat("a", size))}
				req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
				req.Body, req.ContentLength = body, int64(size)
				if auth := tc.auth(t); auth != "" {
					req.Header.Set("Authorization", auth)
				}
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantBody) {
					t.Fatalf("answered %d %s, want %d containing %q", w.Code, w.Body, tc.wantCode, tc.wantBody)
				}
				if tc.wantCode == http.StatusOK {
					if !reached || caller != testRouterAddr {
						t.Errorf("the handler was reached (%v) with caller %q, want the router's address", reached, caller)
					}
					return
				}
				if !ignored {
					t.Error("a refused caller is not marked as its own fault (ignoreError)")
				}
				// The 403 says so on the response even without the metrics middleware.
				if got := w.Header().Get(monitor.FailureSourceHeader); tc.wantCode == http.StatusForbidden && got != monitor.FailureSourceClient {
					t.Errorf("%s = %q on the 403, want client", monitor.FailureSourceHeader, got)
				}
				b := p.rejections.buckets[monitor.RejectionNotWhitelisted]
				if tc.wantUser == "-" {
					if reason != nil || b != nil {
						t.Errorf("recorded a rejection (%v) for a session error", reason)
					}
				} else {
					if reason != monitor.RejectionNotWhitelisted || b == nil || b.total != 1 {
						t.Fatalf("rejection reason %v, want one %s", reason, monitor.RejectionNotWhitelisted)
					}
					if _, ok := b.users[tc.wantUser]; tc.wantUser != "" && (!ok || len(b.users) != 1) || tc.wantUser == "" && len(b.users) != 0 {
						t.Errorf("recorded users %v, want %q", b.users, tc.wantUser)
					}
				}
				if reached || body.n != 0 {
					t.Errorf("refused, yet the handler was reached (%v) or %d bytes were read", reached, body.n)
				}
				if p.concurrencyLimiter.GetActive() != 0 || p.fileParseLimiter.GetActive() != 0 {
					t.Error("a refused caller holds a slot")
				}
			})
		}
	}
}

// The case of the review (PR #819): connections without a session that declare
// a large body and send none are answered at once and hold no file-parse slot,
// so the router's file still gets one. Before the gate, the default 8 such
// connections held all eight slots for up to 37 s each.
func TestAnonymousConnectionsHoldNoFileParseSlot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const slots = 8 // the default MaxFileParseConcurrent
	p := newLargeBodyProxy(constant.ServiceTypeTool)
	p.fileParseLimiter = middleware.NewConcurrencyLimiter(slots)
	var held int64
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.POST("/v1/proxy/tools/run", func(c *gin.Context) {
		held = p.fileParseLimiter.GetActive()
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		c.Status(http.StatusOK)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	for i := 0; i < slots; i++ {
		conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(conn, "POST /v1/proxy/tools/run HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", middleware.MaxRequestSize)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("connection %d was not answered before sending its body: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("connection %d answered %d, want 400", i, resp.StatusCode)
		}
	}
	if got := p.fileParseLimiter.GetActive(); got != 0 {
		t.Fatalf("%d file-parse slots held by connections without a session", got)
	}

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/proxy/tools/run", strings.NewReader(strings.Repeat("a", 2<<20)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", routerSession(t))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || held != 1 {
		t.Errorf("the router's file: %d holding %d file-parse slots, want 200 holding 1", resp.StatusCode, held)
	}
}

// The gate is a tool service's alone: on any other service a request without a
// session still takes its global slot and reaches the handler, which validates
// the session as before.
func TestNonToolServiceHasNoCallerGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := newLargeBodyProxy(constant.ServiceTypeChatbot)
	var global int64 = -1
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.POST("/v1/proxy/chat/completions", func(c *gin.Context) {
		global = p.concurrencyLimiter.GetActive()
		c.Status(http.StatusOK)
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/proxy/chat/completions", strings.NewReader("{}")))
	if w.Code != http.StatusOK || global != 1 {
		t.Errorf("a chatbot request without a session: %d holding %d global slots, want 200 holding 1", w.Code, global)
	}
}

// A token that claims the router's address, which is public, but is not signed
// by its key is refused on its signature before anything reads the chain, even
// when the router's account is not cached. This ctrl has no chain client, so a
// read would panic.
func TestForgedRouterClaimReadsNoChain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := newLargeBodyProxy(constant.ServiceTypeTool)
	c := ctrl.NewSessionCtrlForTest(testToolProvider, false, testRouterAddr)
	c.SetLoggerForTest(noopLogger{})
	p.ctrl = c
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.POST("/v1/proxy/tools/run", func(c *gin.Context) { c.Status(http.StatusOK) })
	for name, auth := range map[string]string{
		"another key":   sessionHeader(t, mustKey(), testRouterAddr, false),
		"bad signature": sessionHeader(t, testRouterKey, testRouterAddr, true),
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", strings.NewReader("{}"))
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "validate session: signature verification failed") {
			t.Errorf("%s: answered %d %s, want 400 signature verification failed", name, w.Code, w.Body)
		}
	}
}

// On a tool service the gate is the only place a router-signed token's provider,
// expiry and revocation are checked: the handler uses the address it resolved.
// Each is refused there with ValidateSession's error, before any slot.
func TestToolCallerSessionChecks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		edit    func(*ctrl.SessionToken)
		revoked bool
		want    string
	}{
		{"expired", func(tok *ctrl.SessionToken) {
			tok.Timestamp = time.Now().Add(-2 * time.Hour).UnixMilli()
			tok.ExpiresAt = time.Now().Add(-time.Hour).UnixMilli()
		}, false, "validate session: session token expired"},
		{"for another provider", func(tok *ctrl.SessionToken) {
			tok.Provider = "0x00000000000000000000000000000000000000bb"
		}, false, "validate session: session token is for different provider"},
		{"revoked", nil, true, "validate session: session token has been revoked (generation expired)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLargeBodyProxy(constant.ServiceTypeTool)
			if tc.revoked {
				c := ctrl.NewSessionCtrlForTest(testToolProvider, false, testRouterAddr)
				c.SetLoggerForTest(noopLogger{})
				c.SeedContractAccountCache(testRouterAddr, &contract.Account{Generation: big.NewInt(1)})
				p.ctrl = c
			}
			reached := false
			r := gin.New()
			r.Use(p.globalConcurrencyMiddleware())
			r.POST("/v1/proxy/tools/run", func(c *gin.Context) {
				reached = true
				c.Status(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", strings.NewReader("{}"))
			req.Header.Set("Authorization", sessionHeaderWith(t, testRouterKey, testRouterAddr, false, tc.edit))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) || reached {
				t.Errorf("answered %d %s, handler reached %v; want 400 %q, not reached", w.Code, w.Body, reached, tc.want)
			}
		})
	}
}

// The cap is on the header as sent: 8 KiB passes on to be decoded, a byte more is
// refused unread. The router's header is a few hundred bytes.
func TestToolAuthHeaderCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		length  int
		tooLong bool
	}{{8192, false}, {8193, true}} {
		p := newLargeBodyProxy(constant.ServiceTypeTool)
		r := gin.New()
		r.Use(p.globalConcurrencyMiddleware())
		r.POST("/v1/proxy/tools/run", func(c *gin.Context) { c.Status(http.StatusOK) })
		req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", strings.NewReader("{}"))
		prefix := "Bearer app-sk-"
		req.Header.Set("Authorization", prefix+strings.Repeat("A", tc.length-len(prefix)))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		refused := strings.Contains(w.Body.String(), "Authorization header is too long")
		if w.Code != http.StatusBadRequest || refused != tc.tooLong {
			t.Errorf("%d bytes: answered %d %s, want 400 and too long %t", tc.length, w.Code, w.Body, tc.tooLong)
		}
	}
}

// With every slot taken, a caller the gate refuses still gets the gate's answer,
// not 429: the gate comes before the slots. Only a whitelisted caller waits for one.
func TestToolCallerRefusedWhenSlotsAreFull(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stranger := mustKey()
	strangerAddr := crypto.PubkeyToAddress(stranger.PublicKey).Hex()
	for _, size := range []int{512, 2 << 20} {
		for _, tc := range []struct {
			name     string
			auth     func(t *testing.T) string
			wantCode int
			wantBody string
		}{
			{"no session", func(*testing.T) string { return "" }, http.StatusBadRequest, "validate session:"},
			{"stranger", func(t *testing.T) string { return sessionHeader(t, stranger, strangerAddr, false) }, http.StatusForbidden, `"code":"tool_caller_not_allowed"`},
			{"router", routerSession, http.StatusTooManyRequests, `"code":"tool_busy"`},
		} {
			p := newLargeBodyProxy(constant.ServiceTypeTool)
			p.concurrencyLimiter.Acquire()
			p.fileParseLimiter.Acquire()
			var metricModel any
			r := gin.New()
			r.Use(func(c *gin.Context) {
				c.Next()
				metricModel, _ = c.Get(monitor.CtxKeyMetricModel)
			})
			r.Use(p.globalConcurrencyMiddleware())
			r.POST("/v1/proxy/tools/run", func(c *gin.Context) { c.Status(http.StatusOK) })
			req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", strings.NewReader(strings.Repeat("a", size)))
			if auth := tc.auth(t); auth != "" {
				req.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Errorf("%s, %d bytes: answered %d %s, want %d containing %q", tc.name, size, w.Code, w.Body, tc.wantCode, tc.wantBody)
			}
			// A busy tool is the upstream's to the router, read from the header
			// (no metrics middleware here); a full file cap is labelled file-parse.
			if tc.wantCode == http.StatusTooManyRequests {
				if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceUpstream {
					t.Errorf("%s, %d bytes: %s = %q, want upstream", tc.name, size, monitor.FailureSourceHeader, got)
				}
				wantModel := any(nil)
				if size > int(largeToolBodyBytes) {
					wantModel = constant.ToolFileParse
				}
				if metricModel != wantModel {
					t.Errorf("%s, %d bytes: metric model %v, want %v", tc.name, size, metricModel, wantModel)
				}
			}
		}
	}
}

// How long a large tool body may take: 5 s, plus a second per MiB declared; a body
// of unknown length is counted as 16 MiB. The largest the broker takes, 32 MiB,
// gets 37 s, the slowest a tool may take.
func TestLargeBodyReadTime(t *testing.T) {
	p := newLargeBodyProxy(constant.ServiceTypeTool)
	for n, want := range map[int64]time.Duration{
		-1:       21 * time.Second,
		1 << 20:  6 * time.Second,
		12 << 20: 17 * time.Second,
		32 << 20: 37 * time.Second,
		3 << 19:  6500 * time.Millisecond,
	} {
		if got := p.largeBodyReadTime(n); got != want {
			t.Errorf("largeBodyReadTime(%d) = %v, want %v", n, got, want)
		}
	}
}

// The gate as the server runs it, in the chain proxy.New builds: refusals carry
// the caller's attribution and the rejection reason, and a busy tool is the
// upstream's, as the router reads them.
func TestToolCallerGateInTheServerChain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stranger := mustKey()
	strangerAddr := crypto.PubkeyToAddress(stranger.PublicKey).Hex()
	c := newToolCallerCtrl()
	c.Service = config.Service{Type: constant.ServiceTypeTool, ModelType: constant.ToolFileParse, TargetURL: "http://127.0.0.1:1"}
	metrics := monitor.NewMetrics("test", testToolProvider, prometheus.NewRegistry())
	c.SetMetricsForTest(metrics)
	engine := gin.New()
	p := New(c, engine, nil, config.ConcurrencyLimitConfig{MaxGlobalConcurrent: 1}, noopLogger{})
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	if got := p.fileParseLimiter; got == nil {
		t.Fatal("no file-parse limiter")
	}
	for _, tc := range []struct {
		name       string
		auth       func(t *testing.T) string
		fill       bool
		wantCode   int
		wantSource string
		wantReason string
	}{
		{"no session", func(*testing.T) string { return "" }, false, http.StatusBadRequest, monitor.FailureSourceClient, ""},
		{"stranger", func(t *testing.T) string { return sessionHeader(t, stranger, strangerAddr, false) }, false, http.StatusForbidden, monitor.FailureSourceClient, monitor.RejectionNotWhitelisted},
		{"router, global slots full", routerSession, true, http.StatusTooManyRequests, monitor.FailureSourceUpstream, monitor.RejectionGlobalConcurrency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.fill {
				p.concurrencyLimiter.Acquire()
				defer p.concurrencyLimiter.Release()
			}
			before := testutil.ToFloat64(metrics.RequestRejectedTotal.WithLabelValues(tc.wantReason))
			req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", strings.NewReader("{}"))
			if auth := tc.auth(t); auth != "" {
				req.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			if w.Code != tc.wantCode || w.Header().Get(monitor.FailureSourceHeader) != tc.wantSource {
				t.Errorf("answered %d with %s %q, want %d and %q", w.Code, monitor.FailureSourceHeader, w.Header().Get(monitor.FailureSourceHeader), tc.wantCode, tc.wantSource)
			}
			if tc.wantReason != "" {
				if got := testutil.ToFloat64(metrics.RequestRejectedTotal.WithLabelValues(tc.wantReason)) - before; got != 1 {
					t.Errorf("%s rejections went up by %v, want 1", tc.wantReason, got)
				}
			}
		})
	}
	// The default file-parse cap, when the config sets none.
	for range 8 {
		if !p.fileParseLimiter.Acquire() {
			t.Fatal("fewer than 8 file-parse slots by default")
		}
	}
	if p.fileParseLimiter.Acquire() {
		t.Error("more than 8 file-parse slots by default")
	}
}

// cutBody gives some bytes and then ends early, as a caller that hangs up does.
type cutBody struct{ sent bool }

func (b *cutBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, `{"tool":`), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (b *cutBody) Close() error { return nil }

// resetBody gives some bytes and then the error a reset connection gives, which is
// not io.ErrUnexpectedEOF: only the request's context tells that the caller left.
type resetBody struct{ sent bool }

func (b *resetBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, `{"tool":`), nil
	}
	return 0, errors.New("read: connection reset by peer")
}

func (b *resetBody) Close() error { return nil }

// stalledBody gives some bytes and then the error a passed read deadline gives.
type stalledBody struct{ sent bool }

func (b *stalledBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, `{"tool":`), nil
	}
	return 0, os.ErrDeadlineExceeded
}

func (b *stalledBody) Close() error { return nil }

// newServerChain builds svcType's chain as the server does, with monitoring on
// or off.
func newServerChain(t *testing.T, svcType string, monitoring bool) (*gin.Engine, *Proxy) {
	engine, p, _ := newServerChainMetrics(t, svcType, monitoring)
	return engine, p
}

// newServerChainMetrics is newServerChain, and also returns the metrics (nil with
// monitoring off).
func newServerChainMetrics(t *testing.T, svcType string, monitoring bool) (*gin.Engine, *Proxy, *monitor.Metrics) {
	t.Helper()
	c := newToolCallerCtrl()
	c.Service = config.Service{Type: svcType, ModelType: constant.ToolFileParse, TargetURL: "http://127.0.0.1:1"}
	var metrics *monitor.Metrics
	if monitoring {
		metrics = monitor.NewMetrics("test", testToolProvider, prometheus.NewRegistry())
		c.SetMetricsForTest(metrics)
	}
	engine := gin.New()
	p := New(c, engine, nil, config.ConcurrencyLimitConfig{MaxGlobalConcurrent: 1}, noopLogger{})
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	return engine, p, metrics
}

// Every answer a tool service gives says whose fault it was on the response, with
// monitoring on or off: the broker's own errors (validate session, 413, 404) as
// well as the tool errors. The router reads it from there.
func TestToolServiceAttributesEveryRefusal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stranger := mustKey()
	strangerAddr := crypto.PubkeyToAddress(stranger.PublicKey).Hex()
	for _, monitoring := range []bool{true, false} {
		for _, tc := range []struct {
			name       string
			path       string
			auth       func(t *testing.T) string
			length     int64
			stall      bool
			cut        bool
			fill       bool
			wantCode   int
			wantSource string
		}{
			{"no session", "/v1/proxy/tools/run", func(*testing.T) string { return "" }, 2, false, false, false, http.StatusBadRequest, monitor.FailureSourceClient},
			{"header too long", "/v1/proxy/tools/run", func(*testing.T) string { return "Bearer app-sk-" + strings.Repeat("A", 8192) }, 2, false, false, false, http.StatusBadRequest, monitor.FailureSourceClient},
			{"stranger", "/v1/proxy/tools/run", func(t *testing.T) string { return sessionHeader(t, stranger, strangerAddr, false) }, 2, false, false, false, http.StatusForbidden, monitor.FailureSourceClient},
			{"router, global slots full", "/v1/proxy/tools/run", routerSession, 2, false, false, true, http.StatusTooManyRequests, monitor.FailureSourceUpstream},
			{"router, body over the cap", "/v1/proxy/tools/run", routerSession, 32<<20 + 1, false, false, false, http.StatusRequestEntityTooLarge, monitor.FailureSourceClient},
			{"router, a route a tool service does not serve", "/v1/proxy/attestation/report", routerSession, 2, false, false, false, http.StatusNotFound, monitor.FailureSourceClient},
			{"router, body too slow", "/v1/proxy/tools/run", routerSession, 1000, true, false, false, http.StatusRequestTimeout, monitor.FailureSourceClient},
			{"router, hangs up mid-body", "/v1/proxy/tools/run", routerSession, 1000, false, true, false, http.StatusBadRequest, monitor.FailureSourceClient},
		} {
			t.Run(fmt.Sprintf("%s, monitoring %t", tc.name, monitoring), func(t *testing.T) {
				engine, p := newServerChain(t, constant.ServiceTypeTool, monitoring)
				if tc.fill {
					p.concurrencyLimiter.Acquire()
				}
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{}"))
				req.ContentLength = tc.length
				if tc.stall {
					req.Body = &stalledBody{}
				}
				if tc.cut {
					req.Body = &cutBody{}
				}
				if auth := tc.auth(t); auth != "" {
					req.Header.Set("Authorization", auth)
				}
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)
				if w.Code != tc.wantCode || w.Header().Get(monitor.FailureSourceHeader) != tc.wantSource {
					t.Errorf("answered %d %s with %s %q, want %d and %q", w.Code, w.Body, monitor.FailureSourceHeader, w.Header().Get(monitor.FailureSourceHeader), tc.wantCode, tc.wantSource)
				}
			})
		}
	}
}

// A body that stalls past its read deadline is the caller's 408 on a tool service
// only. Another service answers it as main does: 400 "read request body", the
// broker's error, and with monitoring off no attribution header at all.
func TestBodyReadTimeoutIs408OnlyOnToolService(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, monitoring := range []bool{true, false} {
		for name, body := range map[string]func() io.ReadCloser{
			"stalls":   func() io.ReadCloser { return &stalledBody{} },
			"hangs up": func() io.ReadCloser { return &cutBody{} },
		} {
			engine, _ := newServerChain(t, constant.ServiceTypeChatbot, monitoring)
			req := httptest.NewRequest(http.MethodPost, "/v1/proxy/chat/completions", nil)
			req.Body, req.ContentLength = body(), 1000
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			wantSource := ""
			if monitoring {
				wantSource = monitor.FailureSourceBroker
			}
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "read request body:") || w.Header().Get(monitor.FailureSourceHeader) != wantSource {
				t.Errorf("chatbot, body %s, monitoring %t: answered %d %s with %s %q, want 400 read request body and %q", name, monitoring, w.Code, w.Body, monitor.FailureSourceHeader, w.Header().Get(monitor.FailureSourceHeader), wantSource)
			}
		}
	}
}

// A tool caller that hangs up mid-upload is the caller's, whether the read says so
// (io.ErrUnexpectedEOF) or only the request's context does (a reset), and it is
// not counted as a broker error.
func TestToolCallerHangUpIsTheCallers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, mk := range map[string]func() (*http.Request, func()){
		"cut": func() (*http.Request, func()) {
			req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
			req.Body = &cutBody{}
			return req, func() {}
		},
		"reset, context done": func() (*http.Request, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil).WithContext(ctx)
			req.Body = &resetBody{}
			return req, func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, _, metrics := newServerChainMetrics(t, constant.ServiceTypeTool, true)
			req, done := mk()
			defer done()
			req.ContentLength = 1000
			req.Header.Set("Authorization", routerSession(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "read request body:") || w.Header().Get(monitor.FailureSourceHeader) != monitor.FailureSourceClient {
				t.Errorf("answered %d %s with %s %q, want 400 read request body and client", w.Code, w.Body, monitor.FailureSourceHeader, w.Header().Get(monitor.FailureSourceHeader))
			}
			if n := testutil.CollectAndCount(metrics.ErrorCount); n != 0 {
				t.Errorf("the hang-up was counted as %d broker error series", n)
			}
		})
	}
	// A large upload cut off is counted under file-parse, as a slow one is.
	engine, _, metrics := newServerChainMetrics(t, constant.ServiceTypeTool, true)
	req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
	req.Body, req.ContentLength = &cutBody{}, 2<<20
	req.Header.Set("Authorization", routerSession(t))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !hasModelLabel(t, metrics.RequestCount, constant.ToolFileParse) {
		t.Errorf("a large upload cut off: answered %d, counted under file-parse %t; want 400 and true", w.Code, hasModelLabel(t, metrics.RequestCount, constant.ToolFileParse))
	}

	// A reset the caller did not cause stays the broker's, as on main.
	engine, _, metrics = newServerChainMetrics(t, constant.ServiceTypeTool, true)
	req = httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
	req.Body, req.ContentLength = &resetBody{}, 1000
	req.Header.Set("Authorization", routerSession(t))
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || w.Header().Get(monitor.FailureSourceHeader) != monitor.FailureSourceBroker || testutil.CollectAndCount(metrics.ErrorCount) != 1 {
		t.Errorf("a read error with the caller still there: answered %d with %q, %d error series; want 400, broker, 1", w.Code, w.Header().Get(monitor.FailureSourceHeader), testutil.CollectAndCount(metrics.ErrorCount))
	}
}

// hasModelLabel reports whether vec has a series whose model label is model.
func hasModelLabel(t *testing.T, vec *prometheus.CounterVec, model string) bool {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	vec.Collect(ch)
	close(ch)
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		for _, l := range pb.GetLabel() {
			if l.GetName() == "model" && l.GetValue() == model {
				return true
			}
		}
	}
	return false
}
