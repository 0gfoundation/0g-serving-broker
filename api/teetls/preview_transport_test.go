package teetls

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreviewPhysicalPOST(t *testing.T) {
	const payload = `{"model":"gpt-4o","stream":false}`
	for _, mode := range []string{"success", "refused", "disconnect", "redirect", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			preview := mode != "ordinary"
			var connections, posts atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || string(b) != payload {
					t.Error("expected complete original POST")
					return
				}
				posts.Add(1)
				if preview {
					assert.Equal(t, "HTTP/1.1", r.Proto)
					assert.True(t, r.Close)
					assert.Equal(t, []string{"application/json"}, r.Header.Values("Accept"))
					assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
					assert.Empty(t, r.Header.Values("X-DashScope-SSE"))
					assert.Empty(t, r.Header.Values("X-DashScope-Async"))
				} else {
					assert.Equal(t, "HTTP/2.0", r.Proto)
					assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
					assert.Equal(t, "enable", r.Header.Get("X-DashScope-SSE"))
				}
				switch mode {
				case "refused":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "disconnect":
					panic(http.ErrAbortHandler)
				case "redirect":
					http.Redirect(w, r, "/retry", http.StatusTemporaryRedirect)
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"choices":[{}]}`)
				}
			}))
			server.EnableHTTP2 = true
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			server.StartTLS()
			defer server.Close()

			cfg := &Config{Line: &LineConfig{PrivatePreview: preview}, MaxAttempts: 2, TimeoutSeconds: 5, ReadySeconds: 5, MaxBodyBytes: 4096,
				Vendors: map[string]Vendor{"alpha": {
					Origin: "https://example.com", Auth: &UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_ALPHA_KEY"},
					Models: map[string]string{"gpt-4o": "gpt-4o"}, Operations: map[string]string{chatOperation: chatOperation},
				}}}
			e := NewEgress(cfg)
			e.upstreamKeys = map[string]string{"alpha": "synthetic-test-value"}
			tr := e.client.Transport.(*http.Transport)
			defer tr.CloseIdleConnections()
			tr.TLSClientConfig.RootCAs = x509.NewCertPool()
			tr.TLSClientConfig.RootCAs.AddCert(server.Certificate())
			tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			e.client.Transport = previewTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, preview, r.GetBody == nil)
				return tr.RoundTrip(r)
			})
			for i := int32(1); i <= 2; i++ {
				id := strings.Repeat("b", 32)
				must(t, e.store.Reserve(id, evidence.Expectation{Vendor: "alpha", Model: "gpt-4o", WireModel: "gpt-4o", Operation: chatOperation}))
				req := httptest.NewRequest("POST", "/alpha/v1/chat/completions", strings.NewReader(payload))
				req.Header.Set(evidence.Header, id)
				req.Header.Set("Content-Type", "application/json; charset=utf-8")
				req.Header.Set("Accept", "text/event-stream")
				req.Header.Set("X-DashScope-SSE", "enable")
				req.Header.Set("X-DashScope-Async", "enable")
				w := httptest.NewRecorder()
				e.ServeHTTP(w, req)
				require.Equal(t, i, posts.Load())
				_, err := e.store.Take(id)
				if mode == "success" || mode == "ordinary" {
					require.Equal(t, 200, w.Code)
					require.NoError(t, err)
				} else {
					require.Equal(t, 502, w.Code)
					require.ErrorIs(t, err, evidence.ErrConflict)
				}
			}
			if preview {
				require.EqualValues(t, 2, connections.Load())
			} else {
				require.EqualValues(t, 1, connections.Load())
			}
		})
	}
}

func TestPrivatePreviewShellHeaders(t *testing.T) {
	line, lab := setupLine(t, false)
	lab.cfg.Line.PrivatePreview = true
	h, err := NewLine(t.Context(), lab.cfg, line.signer)
	require.NoError(t, err)
	var calls int
	h.shell.client.Transport = previewTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		assert.Equal(t, []string{"application/json"}, r.Header.Values("Accept"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Empty(t, r.Header.Values("X-DashScope-SSE"))
		assert.Empty(t, r.Header.Values("X-DashScope-Async"))
		assert.Empty(t, r.Header.Values("Anthropic-Beta"))
		_ = r.Body.Close()
		return nil, io.EOF
	})
	const path = "/v1/chat/completions"
	require.Equal(t, 400, invoke(h, path, `{"model":"gpt-4o","background":true}`, lineSecret, "").Code)
	require.Zero(t, calls)
	req := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer "+lineSecret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-DashScope-SSE", "enable")
	req.Header.Set("X-DashScope-Async", "enable")
	req.Header.Set("Anthropic-Beta", "synthetic")
	h.ServeHTTP(httptest.NewRecorder(), req)
	require.Equal(t, 1, calls)
}
