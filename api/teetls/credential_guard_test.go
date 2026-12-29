package teetls

import (
	"bytes"
	"context"
	"fmt"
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
	l.e.upstreamKeys["beta"] = "application/json"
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
				require.Nil(t, r.GetBody, "vendor POST must not be rewindable")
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
			must(t, l.e.store.Reserve(id, evidence.Expectation{Vendor: "alpha", Model: "gpt-4o", WireModel: "gpt-4o", Operation: chatOperation}))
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
			wire := safe + body + end
			var completed, cancelled bool
			b := &verifiedBody{
				ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(wire))),
				stream:     streamDigest{operation: "/chat/completions"},
				guard:      &streamGuard{key: key, partial: make(map[deltaField]string)},
				finish: func(hash string) error {
					completed = true
					require.Equal(t, digest([]byte(wire)), hash)
					return nil
				},
				cancel: func() { cancelled = true },
			}
			got, err := io.ReadAll(b)
			if name == "clean" || name == "partial" || name == "other" {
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

func TestCredentialGuardWindow(t *testing.T) {
	const key = "sk-abcdef"
	name := func(s string) string {
		return `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"` + s + `"}}]}}]}` + "\n\n"
	}
	arg := func(s string) string {
		return `data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"` + s + `"}}]}}]}` + "\n\n"
	}
	const end = "data: [DONE]\n\n"
	first := name("list_files")
	newBody := func(raw string) *verifiedBody {
		return &verifiedBody{
			ReadCloser: io.NopCloser(strings.NewReader(raw)), stream: streamDigest{operation: chatOperation, chat: true},
			guard:  &streamGuard{key: key, partial: make(map[deltaField]string)},
			finish: func(sum string) error { require.Equal(t, digest([]byte(raw)), sum); return nil }, cancel: func() {},
		}
	}
	// Count decoded bytes only, not the JSON, SSE delimiters or escape bytes.
	for _, size := range []int{len(key) - 1, len(key), len(key) + 1} {
		middle := arg(strings.Repeat(`\u0061`, size))
		b := newBody(first + middle + name(key[1:]) + end)
		got, err := io.ReadAll(b)
		require.ErrorIs(t, err, errUnsafeReply)
		if size < len(key) {
			require.Empty(t, got)
		} else {
			require.Equal(t, first+middle, string(got))
		}
	}
	// Each new partial gets its own hold, even as an older one expires.
	b := newBody(first + arg(strings.Repeat("a", len(key))+"sk-") + arg("abcdef") + end)
	got, err := io.ReadAll(b)
	require.ErrorIs(t, err, errUnsafeReply)
	require.Equal(t, first, string(got))
	// A stale name must not block ongoing arguments or require a terminal.
	raw := first + strings.Repeat(arg(strings.Repeat("a", 4096)), 300) + end
	b = newBody(raw)
	for i := 0; i < 3; i++ {
		require.NoError(t, b.next())
	}
	require.NotEmpty(t, b.ready)
	require.False(t, b.done)
	got, err = io.ReadAll(b)
	require.NoError(t, err)
	require.Equal(t, raw, string(got))
	// Framing alone may not bypass the raw buffer limit.
	got, err = io.ReadAll(newBody(first + ":" + strings.Repeat(" ", maxSSELine-2) + "\n" + end))
	require.ErrorIs(t, err, errUnsafeReply)
	require.Empty(t, got)
}

func TestCredentialGuardParallelTools(t *testing.T) {
	const key = "sk-test-value"
	const end = "data: [DONE]\n\n"
	delta := func(choice, tool int, args string) string {
		return fmt.Sprintf("data: "+`{"choices":[{"index":%d,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":"%s"}}]}}]}`+"\n\n", choice, tool, args)
	}
	for split := 1; split < len(key); split++ {
		prefix, tail := key[:split], key[split:]
		// Encode the first byte after each split as a JSON escape.
		escaped := fmt.Sprintf("\\u%04x%s", tail[0], tail[1:])
		for _, tc := range []struct {
			choice, tool int
			reject       bool
		}{
			{0, 0, true}, {0, 1, false}, {1, 0, false},
		} {
			wire := delta(0, 0, prefix) + delta(0, 2, "x") + delta(tc.choice, tc.tool, escaped) + end
			var completed, cancelled bool
			b := verifiedBody{
				ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(wire))),
				stream:     streamDigest{operation: chatOperation, chat: true},
				guard:      &streamGuard{key: key, partial: make(map[deltaField]string)},
				finish:     func(string) error { completed = true; return nil }, cancel: func() { cancelled = true },
			}
			got, err := io.ReadAll(&b)
			if tc.reject {
				require.ErrorIs(t, err, errUnsafeReply)
				require.Empty(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, wire, string(got))
			}
			require.Equal(t, tc.reject, cancelled)
			require.Equal(t, !tc.reject, completed)
		}
	}
}

func TestRuntimeRotationGuardsWithTheKeyActuallySent(t *testing.T) {
	l := newLab(t, false)
	t.Setenv("TEETLS_RUNTIME_TEST", "1")
	e := l.e
	const old = "runtime-vendor-alpha"
	u := credentialUpdate{Channel: "alpha", Vendor: RuntimeVendor{"alpha", "https://alpha.test", "bearer", true}, Key: old}
	e.runtime = &destinations{session: "boot", entries: map[string]destination{}}
	require.True(t, e.runtime.set(u, freshStamp(1)))
	transport := e.client.Transport
	e.client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "Bearer "+old, r.Header.Get("Authorization"))
		resp, err := transport.RoundTrip(r)
		require.NoError(t, err)
		resp.Body.Close()
		u.Key = "replacement-vendor-alpha"
		require.True(t, e.runtime.set(u, freshStamp(1)))
		resp.Body = io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"` + old + `"}}]}`))
		return resp, nil
	})
	id := strings.Repeat("1", 32)
	require.NoError(t, e.store.Reserve(id, evidence.Expectation{Revision: "boot", Vendor: "alpha", Model: "gpt-4o@alpha", WireModel: "gpt-4o", Operation: chatOperation}))
	req := httptest.NewRequest("POST", "/alpha/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(evidence.Header, id)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	require.Equal(t, 502, w.Code)
	require.Equal(t, "vendor response rejected\n", w.Body.String())
	require.NotContains(t, w.Body.String(), old)
	require.EqualValues(t, 1, l.hits["alpha"].Load())
}
