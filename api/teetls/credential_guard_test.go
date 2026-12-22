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

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/require"
)

type guardTransport func(*http.Request) (*http.Response, error)

func (f guardTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type guardBody struct {
	io.Reader
	closed bool
}

func (b *guardBody) Close() error {
	b.closed = true
	return nil
}

func TestCredentialGuardReply(t *testing.T) {
	const key = "vendor-alpha"
	const good = `{ "choices":[{"message":{"content":"hello"}}] }`
	const request = `{"model":"gpt-4o","messages":[{"content":"hello"}],"stream":false}`
	l := newLab(t, false)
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
		{"sse", 200, `data: {"choices":[{"delta":{"content":"vendor-"}}]}` + "\n\n" + `data: {"choices":[{"delta":{"content":"alpha"}}]}` + "\n\ndata: [DONE]\n\n", "Content-Type", "text/event-stream"},
		{"encoded", 200, good, "Content-Encoding", "gzip"},
		{"large", 200, good + strings.Repeat(" ", 4<<20), "", ""},
		{"oversize", 200, good + strings.Repeat(" ", 8<<20), "", ""},
		{"duplicate", 200, `{"choices":[],"extra":"vendor-\u0061lpha","extra":"OK"}`, "", ""},
		{"timeout", 200, good, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.cfg.MaxBodyBytes = 8 << 20
			body := &guardBody{Reader: strings.NewReader(tc.body)}
			if tc.name == "success" {
				body.Reader = iotest.OneByteReader(body.Reader)
			}
			if tc.name == "timeout" {
				body.Reader = io.MultiReader(body.Reader, iotest.ErrReader(context.DeadlineExceeded))
			}
			l.e.client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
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
			if tc.name == "sse" {
				require.PanicsWithValue(t, http.ErrAbortHandler, func() { l.e.ServeHTTP(w, req) })
				require.Empty(t, w.Body.String())
				require.True(t, body.closed)
				_, err := l.e.store.Take(id)
				require.ErrorIs(t, err, evidence.ErrConflict)
				return
			}
			l.e.ServeHTTP(w, req)
			require.True(t, body.closed)
			record, err := l.e.store.Take(id)
			if tc.name == "clean" || tc.name == "large" {
				require.NoError(t, err)
				require.Equal(t, tc.body, w.Body.String())
				require.Equal(t, digest([]byte(tc.body)), record.ResponseHash)
				return
			}
			require.ErrorIs(t, err, evidence.ErrConflict)
			if tc.name == "error" {
				require.Equal(t, 401, w.Code)
				require.NotContains(t, w.Body.String(), key)
				return
			}
			require.Equal(t, 502, w.Code)
			require.Empty(t, w.Header().Get("X-Request-Id"))
			require.Equal(t, "vendor response rejected\n", w.Body.String())
			require.NotContains(t, logs.String(), key)
		})
	}
	require.Zero(t, l.hits["beta"].Load())
}

func TestCredentialGuardStream(t *testing.T) {
	const end = "data: [DONE]\n\n"
	chunk := func(delta string) string { return `data: {"choices":[{"index":0,"delta":{` + delta + `}}]}` + "\n\n" }
	content := func(text string) string { return chunk(`"content":"` + text + `"`) }
	tool := func(text string) string {
		return chunk(`"tool_calls":[{"index":0,"function":{"arguments":"` + text + `"}}]`)
	}
	const key = "vendor-alpha"
	safe := content("hello")
	for name, body := range map[string]string{
		"single":      content(key),
		"split":       content("vendor-") + content("alpha"),
		"escaped":     content(`vendor-\u0061`) + content("lpha"),
		"tools":       tool("vendor-") + tool("alpha"),
		"reasoning":   chunk(`"reasoning_content":"vendor-"`) + chunk(`"reasoning_content":"alpha"`),
		"interleaved": content("vendor-") + tool("ignored") + content("alpha"),
		"tail":        "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n" + content(key),
		"other":       content("secret-beta"),
		"clean":       content("vendor-") + content("gamma"),
		"partial":     content("vendor-"),
	} {
		t.Run(name, func(t *testing.T) {
			e := &Egress{upstreamKeys: map[string]string{"alpha": key, "beta": "secret-beta"}}
			wire := safe + body + end
			var completed, cancelled bool
			b := &verifiedBody{
				ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(wire))),
				stream:     streamDigest{operation: "/chat/completions"},
				guard:      &streamGuard{e: e, partial: make(map[deltaField]string)},
				finish: func(hash, _ string) error {
					completed = true
					require.Equal(t, digest([]byte(wire)), hash)
					return nil
				},
				cancel: func() { cancelled = true },
			}
			got, err := io.ReadAll(b)
			if name == "clean" || name == "partial" {
				require.NoError(t, err)
				require.Equal(t, wire, string(got))
				require.True(t, completed)
				require.False(t, cancelled)
				return
			}
			require.ErrorIs(t, err, errUnsafeReply)
			require.Equal(t, safe, string(got))
			require.False(t, completed)
			require.True(t, cancelled)
		})
	}
}
