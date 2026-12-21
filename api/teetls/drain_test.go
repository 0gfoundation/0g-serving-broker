package teetls

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pc "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/stretchr/testify/require"
)

const drainToken = "operator-fixture-0123456789abcdef012345"
const readToken = "read-fixture-0123456789abcdef012345"
const proofToken = "proof-fixture-0123456789abcdef012345"

func drainFixture(t *testing.T) *Line {
	t.Helper()
	t.Setenv("TEETLS_DRAIN_DIR", t.TempDir())
	t.Setenv("TEETLS_DRAIN_TOKEN", drainToken)
	h, _ := setupLine(t, false)
	h.readKey = readToken
	h.proofKey = proofToken
	return h
}

func control(h *Line, method, key string) *httptest.ResponseRecorder {
	path := "/internal/drain"
	if method == "GET" {
		path += "-status"
	}
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func statusOf(t *testing.T, h *Line) drainStatus {
	t.Helper()
	w := control(h, "GET", readToken)
	require.Equal(t, 200, w.Code)
	var s drainStatus
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &s))
	return s
}

func TestDrainAuthAndPersistence(t *testing.T) {
	h := drainFixture(t)
	for _, key := range []string{"", lineSecret, proofToken, readToken} {
		for _, m := range []string{"PUT", "DELETE"} {
			require.Equal(t, 401, control(h, m, key).Code)
		}
		if key != readToken {
			require.Equal(t, 401, control(h, "GET", key).Code)
		}
	}
	require.Equal(t, 405, control(h, "POST", drainToken).Code)
	require.Equal(t, 400, invoke(h, "/internal/drain-status?token=x", "", readToken, "").Code)
	require.False(t, statusOf(t, h).Drained)
	for range 2 {
		require.Equal(t, 200, control(h, "PUT", drainToken).Code)
	}
	require.True(t, statusOf(t, h).Drained)
	require.Equal(t, 200, invoke(h, "/v1/e2ee/pubkey", "", "", "").Code)
	require.Equal(t, 200, invoke(h, "/v1/quote?legacy=false", "", "", "").Code)
	require.Equal(t, 401, invoke(h, "/api/log/", "", "", "").Code)
	restarted, _ := setupLine(t, false)
	require.Equal(t, 503, invoke(restarted, "/v1/chat/completions", "{}", lineSecret, "").Code)
	for range 2 {
		require.Equal(t, 200, control(restarted, "DELETE", drainToken).Code)
	}
	require.Equal(t, 200, invoke(restarted, "/v1/chat/completions", `{"model":"gpt-4o"}`, lineSecret, "").Code)
	require.Nil(t, statusOf(t, h).LastInference)
}

func TestDrainConfig(t *testing.T) {
	t.Setenv("TEETLS_DRAIN_DIR", "")
	t.Setenv("TEETLS_DRAIN_TOKEN", "")
	h, _ := setupLine(t, false)
	require.Equal(t, 401, control(h, "PUT", drainToken).Code)
	dir := t.TempDir()
	t.Setenv("TEETLS_DRAIN_DIR", dir)
	for _, key := range []string{"", "short", lineSecret, "sk-" + lineSecret} {
		t.Setenv("TEETLS_DRAIN_TOKEN", key)
		_, err := NewLine(t.Context(), h.shell.config, h.signer)
		require.Error(t, err)
	}
	t.Setenv("TEETLS_DRAIN_TOKEN", drainToken)
	h, err := NewLine(t.Context(), h.shell.config, h.signer)
	require.NoError(t, err)
	require.NoError(t, os.Rename(dir, filepath.Join(t.TempDir(), "gone")))
	require.Equal(t, 503, control(h, "PUT", drainToken).Code)
	require.False(t, h.drain.draining)
}

type pausedWriter struct {
	*httptest.ResponseRecorder
	once             sync.Once
	entered, release chan struct{}
}

func (w *pausedWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.entered); <-w.release })
	return w.ResponseRecorder.Write(b)
}

func TestDrainDuringDelivery(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			h := drainFixture(t)
			w := &pausedWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(w.release) })
			defer release()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"messages":[{"role":"user","content":"hello"}]}`, stream)))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+lineSecret)
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(w, r) }()
			select {
			case <-w.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("no response")
			}
			require.Equal(t, 200, control(h, "PUT", drainToken).Code)
			s := statusOf(t, h)
			require.True(t, s.Draining)
			require.False(t, s.Drained)
			require.NotNil(t, s.LastInference)
			require.Equal(t, 1, s.ActiveRequests)
			require.Equal(t, stream, s.ActiveStreams == 1)
			var wg sync.WaitGroup
			for range 32 {
				wg.Go(func() {
					got := invoke(h, "/v1/chat/completions", "{}", lineSecret, "")
					if got.Code != 503 || !strings.Contains(got.Body.String(), "teetls_draining") {
						t.Error("admitted after drain")
					}
				})
			}
			wg.Wait()
			require.Equal(t, uint64(32), statusOf(t, h).Rejected)
			require.NotNil(t, statusOf(t, h).LastRejected)
			release()
			<-done
			require.Equal(t, 200, w.Code)
			if stream {
				require.Contains(t, w.Body.String(), "[DONE]")
			}
			require.True(t, statusOf(t, h).Drained)
			require.Equal(t, 0, statusOf(t, h).ActiveStreams)
		})
	}
}

type failedFlush struct{ *httptest.ResponseRecorder }

func (failedFlush) FlushError() error { return errors.New("client disconnected") }

func TestDrainProofLifecycle(t *testing.T) {
	h := drainFixture(t)
	add := func(id string) {
		require.True(t, h.reserveProof(time.Now()))
		h.storeProof(id, []byte(`{"signature":"test"}`), true)
	}
	add("sealed")
	require.Equal(t, 200, control(h, "PUT", drainToken).Code)
	path := "/v1/signature/sealed"
	require.Equal(t, 200, invoke(h, path, "", lineSecret, "").Code)
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+proofToken)
	h.ServeHTTP(failedFlush{httptest.NewRecorder()}, req)
	require.Equal(t, 1, statusOf(t, h).PendingProofs)
	require.False(t, statusOf(t, h).Drained)
	for range 2 {
		require.Equal(t, 200, invoke(h, path, "", proofToken, "").Code)
	}
	require.True(t, statusOf(t, h).Drained)
	add("expired")
	h.proofs["expired"] = cachedProof{pending: true, expires: time.Now().Add(-time.Minute)}
	require.Equal(t, uint64(1), statusOf(t, h).ExpiredProofs)
	require.True(t, h.reserveProof(time.Now().Add(2*time.Second)))
	h.releaseProof()
	require.Equal(t, uint64(1), statusOf(t, h).ExpiredProofs)
}

// Exercise the real HTTP server, E2EE and the fixture's TLS upstream. A
// signature GET must still work after admission has been closed.
func TestDrainSealedHTTP(t *testing.T) {
	h := drainFixture(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 10 * time.Second
	call := func(method, path, key string, data []byte, code int) (http.Header, []byte) {
		t.Helper()
		r, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(data))
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(r)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, code, resp.StatusCode)
		return resp.Header, body
	}
	for _, stream := range []bool{false, true} {
		priv, pub, err := pc.GenerateRecipientKey()
		require.NoError(t, err)
		msg := wire.Request{"model": json.RawMessage(`"gpt-4o"`), "messages": json.RawMessage(`[{"role":"user","content":"private-message"}]`), "stream": json.RawMessage(fmt.Sprint(stream))}
		msg, err = wire.AttachResponseBind(wire.ProfileChat, msg, priv)
		require.NoError(t, err)
		sealed, err := wire.SealRequestFor(wire.ProfileChat, h.signer.EncPublicKey, msg, nil, h.signer.Address.Hex(), pub)
		require.NoError(t, err)
		data, err := json.Marshal(sealed)
		require.NoError(t, err)
		headers, body := call("POST", "/v1/chat/completions", lineSecret, data, 200)
		require.NotContains(t, string(body), "private-message")
		id := headers.Get("ZG-Res-Key")
		require.NotEmpty(t, id)
		call("PUT", "/internal/drain", drainToken, nil, 200)
		call("POST", "/v1/chat/completions", lineSecret, data, 503)
		require.Equal(t, 1, statusOf(t, h).PendingProofs)
		_, body = call("GET", "/v1/signature/"+id, proofToken, nil, 200)
		require.Contains(t, string(body), "routing_proof")
		_, body = call("GET", "/internal/drain-status", readToken, nil, 200)
		var s drainStatus
		require.NoError(t, json.Unmarshal(body, &s))
		require.True(t, s.Drained)
		call("DELETE", "/internal/drain", drainToken, nil, 200)
	}
}

func TestPreviewDrain(t *testing.T) {
	t.Setenv("TEETLS_DRAIN_TOKEN", "")
	t.Setenv("TEETLS_DRAIN_DIR", "")
	t.Setenv("TEETLS_PREVIEW_DRAIN", "")
	h, _ := setupLine(t, false)
	cfg := h.shell.config
	cfg.Line.ProofEnv = "TEST_PREVIEW_PROOF"
	cfg.Line.ReadEnv = "TEST_PREVIEW_READ"
	cfg.Line.AdminEnv = "TEST_PREVIEW_ADMIN"
	t.Setenv(cfg.Line.AdminEnv, "new-api-admin")
	t.Setenv(cfg.Line.ProofEnv, proofToken)
	t.Setenv(cfg.Line.ReadEnv, readToken)
	makeLine := func() (*Line, error) { return NewLine(t.Context(), cfg, h.signer) }
	t.Setenv("TEETLS_DRAIN_DIR", t.TempDir())
	t.Setenv("TEETLS_PREVIEW_DRAIN", "true")
	_, err := makeLine()
	require.Error(t, err, "must reject preview in a normal profile")
	cfg.Line.AllowPreviewDrain = true
	preview, err := makeLine()
	require.NoError(t, err)
	// Independent Python hmac fixture using the readToken and proofToken constants.
	const combined = "83b38eef7d81f57bf4f159410d772b12386cfc3579b2fb246087d5d8158c73dd"
	for _, key := range []string{"", lineSecret, readToken, proofToken, drainToken} {
		require.Equal(t, 401, control(preview, "PUT", key).Code)
	}
	require.Equal(t, 200, control(preview, "PUT", combined).Code)
	require.True(t, statusOf(t, preview).Draining)
	require.Equal(t, 200, control(preview, "DELETE", combined).Code)
	cfg.Line.ProofEnv = ""
	_, err = makeLine()
	require.Error(t, err)
	cfg.Line.ProofEnv = "TEST_PREVIEW_PROOF"
	t.Setenv("TEETLS_DRAIN_TOKEN", drainToken)
	_, err = makeLine()
	require.Error(t, err, "must not override dedicated credentials")
	t.Setenv("TEETLS_PREVIEW_DRAIN", "yes")
	_, err = makeLine()
	require.Error(t, err)
	t.Setenv("TEETLS_PREVIEW_DRAIN", "false")
	dedicated, err := makeLine()
	require.NoError(t, err)
	require.Equal(t, 401, control(dedicated, "PUT", combined).Code)
	require.Equal(t, 200, control(dedicated, "PUT", drainToken).Code)
}

func TestPreviewDrainProfiles(t *testing.T) {
	paths, err := filepath.Glob("deploy/profiles/*/line.json")
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		var cfg Config
		require.NoError(t, json.Unmarshal(raw, &cfg))
		require.NotNil(t, cfg.Line)
		require.Equal(t, filepath.Base(filepath.Dir(path)) == "staging-preview", cfg.Line.AllowPreviewDrain, path)
	}
}
