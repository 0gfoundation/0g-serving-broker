package teetls

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/require"
)

type previewTransport func(*http.Request) (*http.Response, error)

func (f previewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type previewBody struct {
	io.Reader
	closed bool
}

func (b *previewBody) Close() error {
	b.closed = true
	return nil
}

func TestPrivatePreviewReply(t *testing.T) {
	const key = "vendor-alpha"
	const good = `{ "choices":[{"message":{"content":"hello"}}] }`
	const request = `{"model":"gpt-4o","messages":[{"content":"hello"}],"stream":false}`
	l := newLab(t, false)
	l.cfg.Line = &LineConfig{PrivatePreview: true}
	v := l.cfg.Vendors["alpha"]
	v.Auth = &UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_ALPHA_KEY"}
	l.cfg.Vendors["alpha"] = v
	t.Setenv(v.Auth.KeyEnv, key)
	require.NoError(t, l.e.loadAuth())
	base := l.e.client.Transport
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		header, value string
	}{
		{"clean", 200, good, "", ""},
		{"error", 401, "Bearer " + key, "", ""},
		{"success", 200, strings.Replace(good, "hello", key, 1), "", ""},
		{"escaped", 200, strings.Replace(good, "hello", `vendor-\u0061lpha`, 1), "", ""},
		{"header", 200, good, "X-Request-Id", key},
		{"sse", 200, "data: vendor-\n\ndata: alpha\n\n", "Content-Type", "text/event-stream"},
		{"encoded", 200, good, "Content-Encoding", "gzip"},
		{"large", 200, good + strings.Repeat(" ", 4<<20), "", ""},
		{"timeout", 200, good, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.cfg.MaxBodyBytes = 8 << 20
			body := &previewBody{Reader: strings.NewReader(tc.body)}
			if tc.name == "success" || tc.name == "sse" {
				body.Reader = iotest.OneByteReader(body.Reader)
			}
			if tc.name == "timeout" {
				body.Reader = io.MultiReader(body.Reader, iotest.ErrReader(context.DeadlineExceeded))
			}
			l.e.client.Transport = previewTransport(func(r *http.Request) (*http.Response, error) {
				deadline, ok := r.Context().Deadline()
				require.True(t, ok && time.Until(deadline) <= time.Minute)
				resp, err := base.RoundTrip(r)
				require.NoError(t, err)
				resp.Body.Close()
				resp.StatusCode = tc.status
				resp.Body = body
				if tc.header != "" {
					resp.Header.Set(tc.header, tc.value)
				}
				return resp, nil
			})
			id := strings.Repeat("b", 32)
			hash, err := chatHash([]byte(request), "messages")
			require.NoError(t, err)
			must(t, l.e.store.Reserve(id, evidence.Expectation{Vendor: "alpha", Model: "gpt-4o", WireModel: "gpt-4o", Operation: chatOperation, ChatHash: hash}))
			req := httptest.NewRequest("POST", "/alpha/v1/chat/completions", strings.NewReader(request))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(evidence.Header, id)
			w := httptest.NewRecorder()
			l.e.ServeHTTP(w, req)
			require.True(t, body.closed)
			record, err := l.e.store.Take(id)
			if tc.name == "clean" {
				require.NoError(t, err)
				require.Equal(t, good, w.Body.String())
				require.Equal(t, digest([]byte(good)), record.ResponseHash)
				return
			}
			require.ErrorIs(t, err, evidence.ErrConflict)
			require.Equal(t, 502, w.Code)
			require.Empty(t, w.Header().Get("X-Request-Id"))
			require.Equal(t, "vendor response rejected\n", w.Body.String())
			require.NotContains(t, logs.String(), key)
		})
	}
	require.Zero(t, l.hits["beta"].Load())
}

func TestPrivatePreviewAdmission(t *testing.T) {
	cfg, err := CheckProfile("deploy/profiles/staging-preview/line.json")
	require.NoError(t, err)
	require.True(t, cfg.Line.PrivatePreview)
	line, lab := setupLine(t, false)
	lab.cfg.Line.PrivatePreview = true
	h, err := NewLine(t.Context(), lab.cfg, line.signer)
	require.NoError(t, err)
	const path = "/v1/chat/completions"
	const stream = `{"model":"gpt-4o","stream":true,"stream":false}`
	require.Equal(t, 401, invoke(h, path, stream, "", "").Code)
	h.drain.requests = 2
	require.Equal(t, 429, invoke(h, path, stream, lineSecret, "").Code)
	h.drain.requests = 0
	require.Equal(t, 400, invoke(h, path, stream, lineSecret, "").Code)
	require.Equal(t, 400, invoke(h, path, `{"model":"gpt-4o","stream":true}`, lineSecret, "").Code)
	require.Equal(t, 429, invoke(h, path, stream, lineSecret, "").Code)
	require.Zero(t, lab.hits["alpha"].Load())
}

func TestPrivatePreviewProof(t *testing.T) {
	line, lab := setupLine(t, false)
	lab.cfg.Line.PrivatePreview = true
	v := lab.cfg.Vendors["alpha"]
	v.Auth = &UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_ALPHA_KEY"}
	v.AllowConversion = true
	lab.cfg.Vendors["alpha"] = v
	t.Setenv(v.Auth.KeyEnv, "vendor-alpha")
	require.NoError(t, lab.e.loadAuth())
	h, err := NewLine(t.Context(), lab.cfg, line.signer)
	require.NoError(t, err)
	const req = `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],"stream":false}`
	w := invoke(h, "/v1/chat/completions", req, lineSecret, "alpha")
	require.Equal(t, 200, w.Code)
	text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	require.Contains(t, text, digest(w.Body.Bytes()))
	lab.mode.Store(22) // Vendor unexpectedly streams.
	w = invoke(h, "/v1/chat/completions", req, lineSecret, "alpha")
	require.GreaterOrEqual(t, w.Code, 400)
	require.Empty(t, w.Header().Get("ZG-Res-Key"))
	require.EqualValues(t, 2, lab.hits["alpha"].Load())
}

// Change only the response metadata at one hop, keeping the vendor body intact.
func TestPrivatePreviewNewAPIResponse(t *testing.T) {
	for _, tc := range []struct {
		name               string
		status             int
		types              []string
		encoding           string
		ordinary, accepted bool
	}{
		{"accepted status", 202, []string{"application/json"}, "", false, false},
		{"html", 200, []string{"text/html"}, "", false, false},
		{"duplicate", 200, []string{"application/json", "application/json"}, "", false, false},
		{"missing", 200, nil, "", false, false},
		{"encoded", 200, []string{"application/json"}, "gzip", false, false},
		{"invalid charset", 200, []string{"application/json; charset=latin1"}, "", false, false},
		{"conflict", 200, []string{"application/json; charset=latin1; charset*=UTF-8''utf-8"}, "", false, false},
		{"repeated charset", 200, []string{"application/json; charset=utf-8; CHARSET=utf-8"}, "", false, false},
		{"extended", 200, []string{"application/json; charset*=latin1''foo"}, "", false, false},
		{"continuation", 200, []string{"application/json; charset*0=utf-; charset*1=8"}, "", false, false},
		{"unknown", 200, []string{"application/json; format=plain"}, "", false, false},
		{"non ASCII", 200, []string{"application/json; charſet=utf-8"}, "", false, false},
		{"trailing delimiter", 200, []string{"application/json;"}, "", false, false},
		{"unbalanced quote", 200, []string{`application/json; charset="utf-8`}, "", false, false},
		{"mixed case", 200, []string{"Application/JSON \t;\tChArSeT=UtF-8"}, "", false, true},
		{"json", 200, []string{"application/json"}, "", false, true},
		{"charset", 200, []string{`application/json; charset="UTF-8"`}, "", false, true},
		{"ordinary", 202, []string{"text/html"}, "", true, true},
	} {
		for _, hop := range []string{"vendor", "adapter"} {
			t.Run(hop+"/"+tc.name, func(t *testing.T) {
				line, lab := setupLine(t, false)
				lab.cfg.Line.PrivatePreview = !tc.ordinary
				v := lab.cfg.Vendors["alpha"]
				v.AllowConversion = true
				v.Auth = &UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_ALPHA_KEY"}
				lab.cfg.Vendors["alpha"] = v
				lab.e.upstreamKeys = map[string]string{"alpha": "vendor-alpha"}
				h, err := NewLine(t.Context(), lab.cfg, line.signer)
				require.NoError(t, err)
				client := h.shell.client
				if hop == "vendor" {
					client = lab.e.client
				}
				base := client.Transport
				body := new(previewBody)
				client.Transport = previewTransport(func(r *http.Request) (*http.Response, error) {
					resp, err := base.RoundTrip(r)
					require.NoError(t, err)
					require.Equal(t, 200, resp.StatusCode)
					require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
					b, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					require.NoError(t, err)
					body.Reader = bytes.NewReader(b)
					resp.Body = body
					resp.StatusCode = tc.status
					resp.Header["Content-Type"] = tc.types
					if tc.encoding != "" {
						resp.Header.Set("Content-Encoding", tc.encoding)
					}
					return resp, nil
				})
				const req = `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],"stream":false}`
				w := invoke(h, "/v1/chat/completions", req, lineSecret, "alpha")
				require.EqualValues(t, 1, lab.hits["alpha"].Load())
				require.True(t, body.closed)
				stats := lab.e.store.Stats()
				require.Zero(t, stats.Active)
				require.Zero(t, h.reserved)
				if tc.accepted {
					require.Equal(t, tc.status, w.Code)
					require.Equal(t, tc.types, w.Header().Values("Content-Type"))
					require.EqualValues(t, 1, stats.Consumed)
					text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
					require.Contains(t, text, digest(w.Body.Bytes()))
					return
				}
				require.Equal(t, 502, w.Code)
				if hop == "adapter" {
					require.Contains(t, w.Body.String(), "upstream_response_unverified")
				} else {
					require.Contains(t, w.Body.String(), "upstream_rejected")
				}
				require.NotContains(t, w.Body.String(), "choices")
				require.Empty(t, w.Header().Get("ZG-Res-Key"))
				require.Empty(t, h.proofs)
				require.Zero(t, stats.Consumed)
				require.EqualValues(t, 1, stats.Cancelled)
			})
		}
	}
}
