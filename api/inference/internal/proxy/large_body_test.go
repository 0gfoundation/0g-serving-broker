package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/middleware"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

func newLargeBodyProxy(svcType string) *Proxy {
	return &Proxy{
		serviceType:        svcType,
		concurrencyLimiter: middleware.NewConcurrencyLimiter(1),
		fileParseLimiter:   middleware.NewConcurrencyLimiter(1),
		rejections:         newTestAggregator(&captureLogger{}),
		logger:             &captureLogger{},
		largeBodyMinRate:   largeBodyMinRate,
		largeBodyGrace:     largeBodyReadGrace,
	}
}

// Which slot a request takes: only a tool request with a body over 1 MiB, or of
// unknown length, takes a file-parse slot; everything else takes a global one.
func TestLargeToolBodyAdmission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name     string
		svcType  string
		method   string
		length   int64
		wantFile bool
	}{
		{"tool, body over 1 MiB", constant.ServiceTypeTool, http.MethodPost, largeToolBodyBytes + 1, true},
		{"tool, chunked body", constant.ServiceTypeTool, http.MethodPost, -1, true},
		{"tool, body of exactly 1 MiB", constant.ServiceTypeTool, http.MethodPost, largeToolBodyBytes, false},
		{"tool, small body", constant.ServiceTypeTool, http.MethodPost, 512, false},
		{"tool, GET without a body", constant.ServiceTypeTool, http.MethodGet, 0, false},
		{"chatbot, body over 1 MiB", constant.ServiceTypeChatbot, http.MethodPost, largeToolBodyBytes + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLargeBodyProxy(tc.svcType)
			var global, file int64
			r := gin.New()
			r.Use(p.globalConcurrencyMiddleware())
			r.Any("/x", func(c *gin.Context) {
				global, file = p.concurrencyLimiter.GetActive(), p.fileParseLimiter.GetActive()
				c.Status(http.StatusOK)
			})
			req := httptest.NewRequest(tc.method, "/x", nil)
			req.ContentLength = tc.length
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d", w.Code)
			}
			wantGlobal, wantFile := int64(1), int64(0)
			if tc.wantFile {
				wantGlobal, wantFile = 0, 1
			}
			if global != wantGlobal || file != wantFile {
				t.Errorf("global, file-parse slots held = %d, %d; want %d, %d", global, file, wantGlobal, wantFile)
			}
			if p.concurrencyLimiter.GetActive() != 0 || p.fileParseLimiter.GetActive() != 0 {
				t.Error("a slot was not released")
			}
		})
	}
}

// On a real connection a large tool body that stops arriving is cut off at its
// read deadline, and its file-parse slot comes back; a small body is not held
// to it.
func TestLargeToolBodyReadDeadline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := newLargeBodyProxy(constant.ServiceTypeTool)
	p.largeBodyMinRate = 1 << 30 // the length adds nothing: the deadline is the grace
	p.largeBodyGrace = 300 * time.Millisecond
	readErr := make(chan error, 1)
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.POST("/x", func(c *gin.Context) {
		_, err := io.ReadAll(c.Request.Body)
		readErr <- err
		c.Status(http.StatusOK)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "POST /x HTTP/1.1\r\nHost: x\r\nContent-Length: 2000000\r\n\r\nabc")
	select {
	case err := <-readErr:
		if err == nil {
			t.Error("a large body that stopped arriving was read without error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a large body that stopped arriving was not cut off at its read deadline")
	}
	deadline := time.Now().Add(2 * time.Second)
	for p.fileParseLimiter.GetActive() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := p.fileParseLimiter.GetActive(); got != 0 {
		t.Errorf("file-parse slots after the cut-off = %d, want 0", got)
	}

	// A small body sent slower than the grace is not held to it.
	conn2, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	_, _ = io.WriteString(conn2, "POST /x HTTP/1.1\r\nHost: x\r\nContent-Length: 6\r\n\r\nabc")
	time.Sleep(600 * time.Millisecond)
	_, _ = io.WriteString(conn2, "def")
	select {
	case err := <-readErr:
		if err != nil {
			t.Errorf("a small body sent over 600ms: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a small body was never read")
	}
}

// A tool body declared over the size cap is refused with 413 before it takes a
// slot, so its claimed length cannot stretch a read deadline.
func TestLargeToolBodyOverCapRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := newLargeBodyProxy(constant.ServiceTypeTool)
	var reached bool
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.POST("/x", func(c *gin.Context) { reached = true })
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.ContentLength = middleware.MaxRequestSize + 1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge || reached {
		t.Errorf("status %d, handler reached %v; want 413, not reached", w.Code, reached)
	}
	if p.fileParseLimiter.GetActive() != 0 || p.concurrencyLimiter.GetActive() != 0 {
		t.Error("a refused body took a slot")
	}
}

// Once a large body has arrived the read deadline is gone: a call that then
// waits past it for its tool is neither cut off nor cancelled.
func TestLargeToolBodyDeadlineClearedAfterBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	p := newLargeBodyProxy(constant.ServiceTypeTool)
	p.largeBodyMinRate = 1 << 30
	p.largeBodyGrace = 300 * time.Millisecond
	r := gin.New()
	r.Use(p.globalConcurrencyMiddleware())
	r.POST("/x", func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		select {
		case <-c.Request.Context().Done():
			c.Status(http.StatusInternalServerError)
			return
		case <-time.After(3 * p.largeBodyGrace):
		}
		c.String(http.StatusOK, "done")
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/x", "application/octet-stream", strings.NewReader(strings.Repeat("a", 2<<20)))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "done" {
		t.Errorf("a call waiting past the read deadline after its body: %d %q, want 200 done", resp.StatusCode, body)
	}
}

// A signature fetch takes no slot on a tool service, and still takes one
// elsewhere: with the caps full, it reaches the handler only on a tool service.
func TestToolSignatureFetchTakesNoSlot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, svcType, method, path string
		length                      int64
		wantThrough                 bool
	}{
		{"tool, signature fetch", constant.ServiceTypeTool, http.MethodGet, "/v1/proxy/signature/abc", 0, true},
		{"tool, signature fetch with the router's query", constant.ServiceTypeTool, http.MethodGet, "/v1/proxy/signature/abc?model=web-search", 0, true},
		{"tool, signature path with a dot segment", constant.ServiceTypeTool, http.MethodGet, "/v1/proxy/signature/..", 0, false},
		{"tool, signature path with a path parameter", constant.ServiceTypeTool, http.MethodGet, "/v1/proxy/signature/abc;x", 0, false},
		{"tool, bodyless POST to signature", constant.ServiceTypeTool, http.MethodPost, "/v1/proxy/signature/abc", 0, false},
		{"tool, signature GET with a body", constant.ServiceTypeTool, http.MethodGet, "/v1/proxy/signature/abc", 5, false},
		{"tool, chunked signature GET", constant.ServiceTypeTool, http.MethodGet, "/v1/proxy/signature/abc", -1, false},
		{"chatbot, signature fetch", constant.ServiceTypeChatbot, http.MethodGet, "/v1/proxy/signature/abc", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLargeBodyProxy(tc.svcType)
			// Fill both caps: a chunked body would otherwise take a file-parse slot.
			if !p.concurrencyLimiter.Acquire() || !p.fileParseLimiter.Acquire() {
				t.Fatal("could not fill the caps")
			}
			defer p.concurrencyLimiter.Release()
			defer p.fileParseLimiter.Release()
			reached := false
			r := gin.New()
			// A refused tool call is answered through ctrl, which this proxy has
			// not got: count the panic as the refusal it stands for.
			r.Use(func(c *gin.Context) {
				defer func() {
					if recover() != nil {
						c.AbortWithStatus(http.StatusServiceUnavailable)
					}
				}()
				c.Next()
			})
			r.Use(p.globalConcurrencyMiddleware())
			r.Any("/v1/proxy/*any", func(c *gin.Context) {
				reached = true
				c.Status(http.StatusOK)
			})
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.ContentLength = tc.length
			r.ServeHTTP(httptest.NewRecorder(), req)
			if reached != tc.wantThrough {
				t.Errorf("reached the handler with the cap full = %v, want %v", reached, tc.wantThrough)
			}
		})
	}
}
