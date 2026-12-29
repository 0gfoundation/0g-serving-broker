package teetls

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/require"
)

func freshStamp(height uint64) allowlist.Stamp {
	now := time.Now()
	return allowlist.Stamp{Height: height, BlockTime: now, ReadAt: now, ExpiresAt: now.Add(5 * time.Minute)}
}

func managedEgress(t *testing.T) *Egress {
	t.Helper()
	t.Setenv(UpstreamsEnv, catalogHeader+grantA+","+grantB+"]}")
	cfg, err := LoadEgress(chatProfile(t, chatFile))
	require.NoError(t, err)
	return NewEgress(cfg)
}

func TestStaleRequestCannotReachNewGeneration(t *testing.T) {
	e := managedEgress(t)
	e.config.revision = "current"
	e.routes.Store(&activeRoutes{stamp: freshStamp(1), vendors: e.config.Vendors})
	t.Setenv("TEETLS_UPSTREAM_ONE_KEY", "local-test-key-one")
	t.Setenv("TEETLS_UPSTREAM_TWO_KEY", "local-test-key-two")
	require.NoError(t, e.loadAuth())
	calls := 0
	e.client.Transport = guardTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("test vendor") })
	send := func(id, revision string) int {
		require.NoError(t, e.store.Reserve(id, evidence.Expectation{Revision: revision, Vendor: "one", Model: "chat@a", WireModel: "wire-a", Operation: chatOperation}))
		req := httptest.NewRequest("POST", "/one/chat/completions", strings.NewReader(`{"model":"wire-a","messages":[{"role":"user","content":"test"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(evidence.Header, id)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w.Code
	}
	require.Equal(t, 503, send(strings.Repeat("1", 32), "old"))
	require.Zero(t, calls)
	require.Zero(t, e.store.Stats().Active)
	require.Equal(t, 502, send(strings.Repeat("2", 32), "current"))
	require.Equal(t, 1, calls)
}

func TestRegistryAdmission(t *testing.T) {
	e := managedEgress(t)
	require.Error(t, e.startRegistry(t.Context()))
	read := func(ctx context.Context, floor uint64) (allowlist.Snapshot, error) {
		return allowlist.Snapshot{Stamp: freshStamp(10), Allowed: map[string]bool{"one": true}}, nil
	}
	require.Error(t, e.watchRegistry(t.Context(), read, time.Minute))
	delete(e.config.Vendors, "two")
	require.Error(t, e.watchRegistry(t.Context(), read, time.Minute), "enabled channels without models must be approved too")
	_, ok := e.activeVendor("one")
	require.False(t, ok)
	require.ErrorIs(t, e.checkAdmission(nil), errRegistryUnavailable)
}

func TestRegistryLagKeepsLastAuthorization(t *testing.T) {
	e := managedEgress(t)
	var behind atomic.Int32
	read := func(ctx context.Context, floor uint64) (allowlist.Snapshot, error) {
		if floor == 0 {
			return allowlist.Snapshot{Stamp: freshStamp(41), Allowed: map[string]bool{"one": true, "two": true}}, nil
		}
		if floor == 41 {
			return allowlist.Snapshot{Stamp: freshStamp(42), Allowed: map[string]bool{"two": true}}, nil
		}
		behind.Add(1)
		return allowlist.Snapshot{}, allowlist.ErrBehind
	}
	require.NoError(t, e.watchRegistry(t.Context(), read, 10*time.Millisecond))
	require.Eventually(t, func() bool { return behind.Load() >= 2 }, time.Second, time.Millisecond)
	_, ok := e.activeVendor("one")
	require.False(t, ok)
	_, ok = e.activeVendor("two")
	require.True(t, ok)
	require.EqualValues(t, 42, e.registryHeight.Load())
}

func TestRegistryOutageRetainsVerifiedRoutes(t *testing.T) {
	e := managedEgress(t)
	var stage atomic.Int32
	var failures atomic.Int32
	read := func(ctx context.Context, floor uint64) (allowlist.Snapshot, error) {
		switch stage.Load() {
		case 1, 3:
			failures.Add(1)
			return allowlist.Snapshot{}, context.DeadlineExceeded
		case 2:
			return allowlist.Snapshot{Stamp: freshStamp(43), Allowed: map[string]bool{"one": false, "two": true}}, nil
		}
		return allowlist.Snapshot{Stamp: freshStamp(42), Allowed: map[string]bool{"one": true, "two": true}}, nil
	}
	stage.Store(1)
	require.Error(t, e.watchRegistry(t.Context(), read, time.Minute))
	stage.Store(0)
	require.NoError(t, e.watchRegistry(t.Context(), read, 10*time.Millisecond))
	stage.Store(1)
	require.Eventually(t, func() bool { return failures.Load() >= 3 }, time.Second, time.Millisecond)
	_, ok := e.activeVendor("one")
	require.True(t, ok)
	stage.Store(2)
	require.Eventually(t, func() bool { _, ok := e.activeVendor("one"); return !ok }, time.Second, time.Millisecond)
	stage.Store(3)
	before := failures.Load()
	require.Eventually(t, func() bool { return failures.Load() >= before+2 }, time.Second, time.Millisecond)
	_, ok = e.activeVendor("one")
	require.False(t, ok)
	_, ok = e.activeVendor("two")
	require.True(t, ok)
	require.EqualValues(t, 43, e.registryHeight.Load())
}

// Run only through contracts/script/test-local.sh in a fresh process so the
// local TLS bridge's temporary CA cannot affect other tests.
func TestVendorRegistryAnvil(t *testing.T) {
	raw := os.Getenv("TEETLS_TEST_ANVIL")
	if raw == "" {
		t.Skip("run contracts/script/test-local.sh")
	}
	rpc, err := url.Parse(raw)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", rpc.Hostname())
	require.Equal(t, "http", rpc.Scheme)
	addr := os.Getenv("TEETLS_TEST_CONTRACT")
	proxy := httputil.NewSingleHostReverseProxy(rpc)
	proxy.Transport = &http.Transport{}
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	x509.SetFallbackRoots(roots)
	e := managedEgress(t)
	cfg := &allowlist.Config{ChainID: 31337, Address: addr, RPCs: []string{srv.URL}, RefreshSeconds: 1}
	e.config.VendorRegistry = cfg
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, e.startRegistry(ctx))
	require.Equal(t, int32(3), calls.Load())
	for range 100 {
		v, ok := e.activeVendor("one")
		require.True(t, ok)
		require.Equal(t, "https://a.example/v1", v.Origin)
	}
	require.Equal(t, int32(3), calls.Load(), "no per-request RPC")
	cast := func(args ...string) {
		cmd := exec.CommandContext(ctx, "cast", append(args, "--rpc-url", raw)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	change := func(action, role string, want bool) {
		cast("send", addr, action+"Vendor(string,string)", "a", "https://a.example/v1", "--unlocked", "--from", role)
		cast("rpc", "anvil_mine", "0x4")
		require.Eventually(t, func() bool {
			_, one := e.activeVendor("one")
			_, two := e.activeVendor("two")
			return one == want && two
		}, 6*time.Second, 10*time.Millisecond)
	}
	// Exercise real Egress admission with a terminal fake transport. No DNS or
	// external vendor traffic. A transport error proves that admission succeeded.
	t.Setenv("TEETLS_UPSTREAM_ONE_KEY", "local-only-one")
	t.Setenv("TEETLS_UPSTREAM_TWO_KEY", "local-only-two")
	require.NoError(t, e.loadAuth())
	sent := 0
	e.client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
		sent++
		require.Equal(t, "https://a.example/v1/chat/completions", r.URL.String())
		require.Equal(t, "Bearer local-only-one", r.Header.Get("Authorization"))
		return nil, errors.New("stop before external traffic")
	})
	send := func(n int) int {
		id := fmt.Sprintf("%032x", n)
		require.NoError(t, e.store.Reserve(id, evidence.Expectation{Vendor: "one", Model: "chat@a", WireModel: "wire-a", Operation: chatOperation}))
		req := httptest.NewRequest("POST", "/one/chat/completions", strings.NewReader(`{"model":"wire-a","messages":[{"role":"user","content":"test"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(evidence.Header, id)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w.Code
	}
	require.Equal(t, 502, send(1))
	require.Equal(t, 1, sent)
	// A registered destination can be added even when it was not injected
	// under this channel. Neither a different path nor a revoked entry may pass.
	mux := http.NewServeMux()
	eg := NewEgress(e.config)
	eg.runtimeMux(ctx, mux)
	a := &runtimeAdmin{call: func(_, op string, in, out any) error {
		b, _ := json.Marshal(in)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/"+op, bytes.NewReader(b)))
		if w.Code/100 != 2 {
			return fmt.Errorf("status %d", w.Code)
		}
		if out != nil {
			return json.Unmarshal(w.Body.Bytes(), out)
		}
		return nil
	}}
	t.Setenv("TEETLS_UPSTREAM_ONE_KEY", "local-test-key-one")
	t.Setenv("TEETLS_UPSTREAM_TWO_KEY", "local-test-key-two")
	cfgRuntime := *e.config
	cfgRuntime.revision = "boot"
	var base map[string]RuntimeVendor
	require.NoError(t, a.call("", "runtime/base", credentialUpdate{}, &base))
	s, err := a.registry(&cfgRuntime, (RuntimeConfig{Vendors: base}).grants(), false)
	require.NoError(t, err)
	require.NoError(t, a.call("", "runtime/reset", credentialUpdate{Session: "boot", Base: base, Height: s.Height}, nil))
	candidate := credentialUpdate{Channel: "extra", Session: "boot", Key: strings.Repeat("x", 16), Vendor: RuntimeVendor{"a", "https://a.example/v1", "bearer", true}}
	require.NoError(t, a.admit(&cfgRuntime, candidate, false))
	_, allowed := eg.runtime.lookup("extra", "boot")
	require.True(t, allowed)
	wrong := candidate
	wrong.Vendor.Origin = "https://a.example/other"
	require.ErrorIs(t, a.admit(&cfgRuntime, wrong, false), errInvalidRuntime)
	change("disable", os.Getenv("GUARDIAN"), false)
	a.refresh(&cfgRuntime)
	require.False(t, a.grantSnapshot().authorized()["extra"])
	_, allowed = eg.runtime.lookup("extra", "boot")
	require.False(t, allowed)
	require.ErrorIs(t, a.admit(&cfgRuntime, candidate, false), errInvalidRuntime)

	require.Equal(t, 503, send(2))
	require.Equal(t, 1, sent)
	require.ErrorContains(t, NewEgress(e.config).startRegistry(ctx), "denied enabled channel")
	change("enable", os.Getenv("PUBLISHER"), true)
	require.Equal(t, 502, send(3))
	require.Equal(t, 2, sent)
}

func TestRuntimeEgressRequiresOneExactReservation(t *testing.T) {
	e := managedEgress(t)
	e.runtime = &destinations{session: "boot", entries: map[string]destination{}}
	u := credentialUpdate{Session: "boot", Channel: "extra", Vendor: RuntimeVendor{"a", "https://a.example/v1", "bearer", true}, Key: "synthetic-first-key"}
	require.True(t, e.runtime.set(u, freshStamp(1)))
	sent := 0
	e.client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
		sent++
		require.Equal(t, "https://a.example/v1/chat/completions", r.URL.String())
		require.Equal(t, "Bearer "+u.Key, r.Header.Get("Authorization"))
		return nil, errors.New("local transport")
	})
	send := func(id, channel, path, model string) int {
		t.Helper()
		r := httptest.NewRequest("POST", "/"+channel+path, strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hello"}]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(evidence.Header, id)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w.Code
	}
	exp := evidence.Expectation{Revision: "boot", Vendor: "extra", Model: "new@a", WireModel: "wire", Operation: chatOperation}
	require.Equal(t, 409, send(strings.Repeat("0", 32), "extra", chatOperation, "wire"))
	for i, tc := range []struct {
		session, channel, path, model string
		status                        int
	}{
		{"old", "extra", chatOperation, "wire", 503},
		{"boot", "other", chatOperation, "wire", 409},
		{"boot", "extra", "/messages", "wire", 403},
		{"boot", "extra", chatOperation, "other", 403},
		{"boot", "extra", "/v1/chat/completions", "wire", 502},
	} {
		id := fmt.Sprintf("%032x", i+1)
		exp.Revision = tc.session
		require.NoError(t, e.store.Reserve(id, exp))
		if tc.status == 502 {
			require.Zero(t, sent)
			u.Key = "synthetic-rotated-key"
			require.True(t, e.runtime.set(u, freshStamp(1)))
		}
		require.Equal(t, tc.status, send(id, tc.channel, tc.path, tc.model))
		require.Equal(t, 409, send(id, "extra", chatOperation, "wire"))
	}
	require.Equal(t, 1, sent)
}

func TestRegistryExpirationWithoutSuccessfulRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := managedEgress(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var offline atomic.Bool
		read := func(context.Context, uint64) (allowlist.Snapshot, error) {
			if offline.Load() {
				return allowlist.Snapshot{}, context.DeadlineExceeded
			}
			return allowlist.Snapshot{Stamp: freshStamp(1), Allowed: map[string]bool{"one": true, "two": true}}, nil
		}
		require.NoError(t, e.watchRegistry(ctx, read, time.Minute))
		synctest.Wait()
		offline.Store(true)
		time.Sleep(5*time.Minute - time.Second)
		synctest.Wait()
		_, ok := e.activeVendor("one")
		require.True(t, ok)
		time.Sleep(time.Second)
		synctest.Wait()
		_, ok = e.activeVendor("one")
		require.False(t, ok)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("POST", "/one/chat/completions", nil))
		require.Equal(t, 503, w.Code)
		offline.Store(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		_, ok = e.activeVendor("one")
		require.True(t, ok)
		cancel()
		synctest.Wait()
		// No tick or management operation is needed to enforce expiration.
		time.Sleep(5 * time.Minute)
		_, ok = e.activeVendor("one")
		require.False(t, ok)
	})
}

func TestRegistryExpiresDuringRequestBody(t *testing.T) {
	for _, runtime := range []bool{false, true} {
		t.Run(fmt.Sprintf("runtime=%v", runtime), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := managedEgress(t)
				e.config.revision = "boot"
				stamp := freshStamp(1)
				if runtime {
					e.runtime = &destinations{session: "boot", entries: map[string]destination{}}
					u := credentialUpdate{Channel: "one", Vendor: RuntimeVendor{"a", "https://a.example/v1", "bearer", true}, Key: "synthetic-first-key"}
					require.True(t, e.runtime.set(u, stamp))
				} else {
					e.routes.Store(&activeRoutes{stamp: stamp, vendors: e.config.Vendors})
				}
				e.client.Transport = guardTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("expired route reached transport")
					return nil, nil
				})
				id := strings.Repeat("1", 32)
				require.NoError(t, e.store.Reserve(id, evidence.Expectation{Vendor: "one", Revision: "boot", Model: "chat@a", WireModel: "wire-a", Operation: chatOperation}))
				r, w := io.Pipe()
				defer r.Close()
				go func() {
					defer w.Close()
					time.Sleep(5 * time.Minute)
					io.WriteString(w, `{"model":"wire-a","messages":[{"role":"user","content":"test"}]}`)
				}()
				req := httptest.NewRequest("POST", "/one/chat/completions", r)
				req.Header.Set(evidence.Header, id)
				req.Header.Set("Content-Type", "application/json")
				reply := httptest.NewRecorder()
				e.ServeHTTP(reply, req)
				require.Equal(t, 503, reply.Code)
				require.Zero(t, e.store.Stats().Active)
			})
		})
	}
}

func TestCredentialWriteRequiresLiveMatchingAdmission(t *testing.T) {
	e := managedEgress(t)
	mux := http.NewServeMux()
	e.runtimeMux(t.Context(), mux)
	d := e.runtime
	d.session = "boot"
	d.entries = map[string]destination{}
	e.registryHeight.Store(10)
	u := credentialUpdate{Channel: "extra", Session: "boot", Height: 10, Vendor: RuntimeVendor{"a", "https://a.example/v1", "bearer", true}, Key: "synthetic-first-key"}
	d.pending = registryQuery{Session: "boot", Vendors: map[string]allowlist.Vendor{"extra": {Identity: "a", Origin: u.Vendor.Origin}}}
	d.admission = allowlist.Snapshot{Stamp: freshStamp(10), Allowed: map[string]bool{"extra": true}}
	write := func(action string, u credentialUpdate) int {
		b, err := json.Marshal(u)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/runtime/"+action, bytes.NewReader(b)))
		return w.Code
	}
	d.admission.ExpiresAt = d.admission.ReadAt
	require.Equal(t, 412, write("key", u))
	require.Equal(t, 412, write("reset", u))
	d.admission.Stamp = freshStamp(10)
	wrong := u
	wrong.Vendor.Origin = "https://other.example/v1"
	require.Equal(t, 412, write("key", wrong))
	d.admission.Allowed["extra"] = false
	require.Equal(t, 412, write("key", u))
	require.Empty(t, d.entries)
	d.admission.Allowed["extra"] = true
	require.Equal(t, 204, write("key", u))
	require.Equal(t, 412, write("key", u), "one preflight cannot be replayed")
	_, ok := d.lookup("extra", "boot")
	require.True(t, ok)
}
