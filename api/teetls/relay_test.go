package teetls

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const (
	mockJSONMode = 26
	mockTimeout  = 27
	mockCacheHit = 28
)

type lab struct {
	cfg      *Config
	e        *Egress
	shell    *Shell
	hits     map[string]*atomic.Int32
	fp       map[string]string
	mode     atomic.Int32
	ordinal  atomic.Int32
	wireChat atomic.Value // []byte captured by the mock vendor
	swap     [2]chan string
}

func certificate(t *testing.T, host string, expired bool) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), DNSNames: []string{host}, NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if expired {
		tmpl.NotAfter = now.Add(-time.Hour)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	leaf, err := x509.ParseCertificate(der)
	must(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}
func newLab(t *testing.T, real bool) *lab {
	return newLabWithTasks(t, real, "")
}
func newLabWithTasks(t *testing.T, real bool, dir string) *lab {
	t.Helper()
	tmp, err := os.MkdirTemp("/tmp", "relay-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(tmp) })
	cfg := &Config{Socket: tmp + "/sock", TaskDirectory: tmp + "/tasks", MaxAttempts: 4096, TimeoutSeconds: 12, ReadySeconds: 30, VideoReadySeconds: 3600, MaxBodyBytes: 2 << 20, Vendors: map[string]Vendor{}}
	l := &lab{cfg: cfg, e: NewEgress(cfg), hits: map[string]*atomic.Int32{}, fp: map[string]string{}}
	l.swap = [2]chan string{make(chan string, 1), make(chan string, 1)}
	roots := x509.NewCertPool()
	addresses := map[string]string{}
	tokens := map[string]string{"alpha": "line-alpha", "beta": "line-beta"}
	if real {
		raw, err := os.ReadFile("/tmp/lines.json")
		must(t, err)
		must(t, json.Unmarshal(raw, &tokens))
	}
	var media *Config
	if real {
		media, err = Load("/deploy/plugins.example.json")
		must(t, err)
		t.Setenv("TEETLS_TASK_KEY", strings.Repeat("ac", 32))
		if dir != "" {
			cfg.TaskDirectory = dir
		}
	}
	for name := range tokens {
		host := name + ".test"
		cfg.Vendors[name] = Vendor{Origin: "https://" + host, AllowConversion: real, Models: map[string]string{"gpt-4o": "gpt-4o", "text-embedding-3-small": "text-embedding-3-small", "tts-1": "tts-1", "whisper-1": "whisper-1", "gpt-image-1": "gpt-image-1"}, Operations: map[string]string{"/messages": "/chat/completions", "/responses": "/responses", "/chat/completions": "/chat/completions", "/embeddings": "/embeddings", "/audio/speech": "/audio/speech", "/audio/transcriptions": "/audio/transcriptions", "/images/generations": "/images/generations", "/images/edits": "/images/edits"}}
		if media != nil {
			if v, ok := media.Vendors[name]; ok {
				v.Origin = "https://" + host
				v.AssetHosts = []string{host}
				cfg.Vendors[name] = v
			}
		}
		count := new(atomic.Int32)
		l.hits[name] = count
		cert := certificate(t, host, false)
		roots.AddCert(cert.Leaf)
		l.fp[name] = digest(cert.Leaf.Raw)
		other := certificate(t, "wrong.test", false)
		roots.AddCert(other.Leaf)
		expired := certificate(t, host, true)
		roots.AddCert(expired.Leaf)
		unknown := certificate(t, host, false)
		rotated := certificate(t, host, false)
		roots.AddCert(rotated.Leaf)
		l.fp[name+"2"] = digest(rotated.Leaf.Raw)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			if r.URL.Path == "/clip" {
				if r.Header.Get("Authorization") != "" {
					t.Error("credential sent to asset")
				}
				w.Header().Set("Content-Type", "video/mp4")
				fmt.Fprint(w, "mock-clip")
				return
			}
			if r.URL.Path == "/cdn-error" {
				w.Header().Set("Content-Type", "text/html")
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", "bytes */7")
					w.WriteHeader(416)
				} else {
					w.WriteHeader(403)
				}
				fmt.Fprint(w, "private vendor diagnostic")
				return
			}
			if r.URL.Path == "/expired" {
				w.WriteHeader(http.StatusGone)
				return
			}
			if r.URL.Path == "/picture" {
				w.Header().Set("Content-Type", "image/png")
				w.Write([]byte("\x89PNG\r\n\x1a\nmock"))
				return
			}
			expectedKey := "vendor-" + name
			if os.Getenv("TEETLS_RUNTIME_TEST") == "1" {
				expectedKey = "runtime-" + expectedKey
			}
			if strings.Contains(r.Header.Get("Accept"), "zg-attempt") || r.Header.Get(evidence.Header) != "" || r.Header.Get(taskHeader) != "" || r.Header.Get("Authorization") != "Bearer "+expectedKey {
				t.Errorf("%s header isolation", name)
			}
			mode := l.mode.Load()
			if mode == 1 {
				http.Redirect(w, r, "https://beta.test", 302)
				return
			}
			if mode == 2 {
				http.Error(w, "busy", 429)
				return
			}
			if mode == 3 {
				http.Error(w, "offline", 503)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(tee.HeaderUpstreamCertFingerprint, strings.Repeat("0", 64))
			body, _ := io.ReadAll(r.Body)
			if mode == mockTimeout {
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					t.Error("timed out POST was not cancelled")
				}
				return
			}
			if mode == 24 {
				// Drop the connection after consuming the whole POST.
				if r.ProtoMajor != 1 || len(body) == 0 {
					t.Error("expected HTTP/1.1 POST")
				}
				panic(http.ErrAbortHandler)
			}
			switch r.URL.Path {
			case "/videos":
				fmt.Fprint(w, `{"id":"job_42","status":"queued"}`)
			case "/videos/job_42":
				fmt.Fprint(w, `{"id":"job_42","status":"completed","url":"https://beta.test/clip"}`)
			case "/videos/job_42/content":
				if r.Header.Get("Range") != "bytes=0-3" {
					t.Error("missing range")
				}
				w.Header().Set("Content-Range", "bytes 0-3/8")
				w.Header().Set("Content-Type", "video/mp4")
				w.WriteHeader(206)
				fmt.Fprint(w, "clip")
			case "/responses":
				fmt.Fprint(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
			case "/decisions":
				fmt.Fprint(w, `{"answers":{"task":{"choice":"a"}},"usage":{"input_tokens":15,"output_tokens":0}}`)
			case "/embeddings":
				fmt.Fprint(w, `{"object":"list","model":"text-embedding-3-small","data":[{"index":0,"object":"embedding","embedding":[1,2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
			case "/audio/transcriptions":
				if mode == 17 || mode == 18 {
					w.Header().Set("Content-Type", "text/event-stream")
					usage := `{"type":"duration","seconds":12.5}`
					if mode == 18 {
						usage = `{"type":"tokens","input_tokens":18,"output_tokens":0,"total_tokens":18}`
					}
					fmt.Fprintf(w, "data: {\"type\":\"transcript.text.done\",\"text\":\"sample\",\"usage\":%s}\n\n", usage)
					return
				}
				fmt.Fprint(w, `{"text":"hello","usage":{"type":"duration","seconds":3}}`)
			case "/audio/speech":
				w.Header().Set("Content-Type", "audio/mpeg")
				fmt.Fprint(w, "mock-audio")
			case "/images/generations", "/images/edits":
				if mode == 21 {
					fmt.Fprint(w, `{"data":[{"url":"https://alpha.test/expired"}]}`)
					return
				}
				fmt.Fprint(w, `{"created":1711111111,"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}],"usage":{"total_tokens":2,"input_tokens":1,"output_tokens":1}}`)
			case "/chat/completions":
				var in struct {
					Stream   bool
					Messages []struct{ Content string }
				}
				json.Unmarshal(body, &in)
				id := name
				if len(in.Messages) > 0 {
					id += "-" + in.Messages[0].Content
				}
				if mode == mockJSONMode {
					l.wireChat.Store(body)
					id = `{"ok":true}`
				}
				if mode == 15 || mode == 16 {
					id = fmt.Sprintf("reply-%d", l.ordinal.Add(1))
				}
				if mode == 22 {
					in.Stream = !in.Stream
				}
				if in.Stream && mode == 25 {
					writeToolStream(w)
					return
				}
				usage := `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`
				if mode == mockCacheHit {
					usage = `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":8}}`
				}
				if in.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\n", id)
					w.(http.Flusher).Flush()
					if mode != 4 {
						fmt.Fprintf(w, `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":%s}`+"\n\ndata: [DONE]\n\n", usage)
					}
					return
				}
				fmt.Fprintf(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":%s}`, id, usage)
			default:
				mockMedia(w, r, cfg.Vendors[name])
			}
		}))
		server.TLS = &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			switch l.mode.Load() {
			case 5:
				return &other, nil
			case 6:
				return &expired, nil
			case 7:
				return &unknown, nil
			case 8:
				return &rotated, nil
			}
			return &cert, nil
		}}
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Cleanup(server.Close)
		addresses[host+":443"] = server.Listener.Addr().String()
	}
	if real {
		must(t, l.e.tasks.restore(cfg))
	}
	tr := l.e.client.Transport.(*http.Transport)
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		a, ok := addresses[addr]
		if !ok {
			return nil, fmt.Errorf("not a mock %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, a)
	}
	t.Cleanup(tr.CloseIdleConnections)
	sock, err := net.Listen("unix", cfg.Socket)
	must(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /video/{action}/{id}/{binding}", l.e.videoControl)
	mux.HandleFunc("GET /video/pending", l.e.pendingVideo)
	mux.HandleFunc("GET /content/{vendor}/{id}", l.e.videoContent)
	mux.HandleFunc("POST /image/{id}", l.e.takeImage)
	store := l.e.store.HandlerWithAdmission(l.e.admitReservation)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if l.mode.Load() == 14 && strings.HasPrefix(r.URL.Path, "/take/") {
			out := httptest.NewRecorder()
			store.ServeHTTP(out, r)
			var record evidence.Record
			if out.Code == 200 && json.Unmarshal(out.Body.Bytes(), &record) == nil {
				record.Vendor = "beta"
				_ = json.NewEncoder(w).Encode(record)
				return
			}
			w.WriteHeader(out.Code)
			return
		}
		store.ServeHTTP(w, r)
	})
	if os.Getenv("TEETLS_RUNTIME_TEST") == "1" {
		l.e.runtimeMux(t.Context(), mux)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(sock)
	t.Cleanup(func() { srv.Close() })
	if real {
		cfg.NewAPI = "http://new-api:3000"
		ln, err := net.Listen("tcp", ":8080")
		must(t, err)
		h := &http.Server{Handler: l.e}

		go h.Serve(ln)
		t.Cleanup(func() { h.Close() })
	} else {
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if l.mode.Load() != 23 {
				w.Header().Set("X-Oneapi-Request-Id", "local-123")
			}
			name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer line-")
			name = strings.TrimSuffix(name, "-router")
			r.Header.Set("Authorization", "Bearer vendor-"+name)
			// The New API plugin consumes the attempt parameter before egress.
			if l.mode.Load() == 21 {
				r.Header.Set("Accept", "application/json")
			}
			r.URL.Path = "/" + name + r.URL.Path
			if l.mode.Load() == 16 {
				out := httptest.NewRecorder()
				l.e.ServeHTTP(out, r)
				own := out.Body.String()
				i := 0
				if strings.Contains(own, "reply-2") {
					i = 1
				}
				l.swap[i] <- own
				select {
				case other := <-l.swap[1-i]:
					w.Header().Set("Content-Type", out.Header().Get("Content-Type"))
					_, _ = io.WriteString(w, other)
				case <-time.After(3 * time.Second):
					t.Error("second successful reply missing")
					w.WriteHeader(500)
				}
				return
			}
			if l.mode.Load() == 12 {
				r.Body = io.NopCloser(strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"changed"}]}`))
			}
			if l.mode.Load() == 13 || l.mode.Load() == 9 {
				w2 := httptest.NewRecorder()
				l.e.ServeHTTP(w2, r)
				w.Header().Set("Content-Type", w2.Header().Get("Content-Type"))
				// A converter may emit an explicit optional null field.
				fmt.Fprint(w, strings.ReplaceAll(w2.Body.String(), `"index":0`, `"index":0,"logprobs":null`))
				return
			}
			if l.mode.Load() == 10 {
				r.URL.Path = "/beta/v1/chat/completions"
			}
			if l.mode.Load() == 11 {
				r.Body = io.NopCloser(strings.NewReader(`{"model":"wrong"}`))
			}
			l.e.ServeHTTP(w, r)
		}))
		t.Cleanup(relay.Close)
		cfg.NewAPI = relay.URL
	}
	l.shell = &Shell{config: cfg, tokens: tokens, pluginTokens: map[string]string{"alpha": "line-alpha-router"}, client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect, Transport: &http.Transport{DisableCompression: true}}, control: evidence.Connect(cfg.Socket)}
	if real && os.Getenv("TEETLS_LINE_TEST") != "1" {
		plugin, err := os.ReadFile("/tmp/router-line")
		must(t, err)
		l.shell.pluginTokens["alpha"] = string(plugin)
	}
	t.Cleanup(l.shell.client.CloseIdleConnections)
	return l
}
func (l *lab) send(v, op, ct string, b []byte) (int, string, string, error) {
	r, err := http.NewRequest("POST", l.cfg.Vendors[v].Origin+op, bytes.NewReader(b))
	if err != nil {
		return 0, "", "", err
	}
	r.Header.Set("Content-Type", ct)
	r.Header.Set(evidence.Header, "forged")
	m, err := modelFromBody(ct, b)
	if err != nil {
		return 0, "", "", err
	}
	var fp string
	resp, err := l.shell.Forward(r, v, m, func(f string) { fp = f })
	if err != nil {
		return 0, "", fp, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), fp, err
}
func (l *lab) chat(v, id string, stream bool) (int, string, string, error) {
	return l.send(v, "/chat/completions", "application/json", []byte(fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"messages":[{"role":"user","content":%q}]}`, stream, id)))
}
func (l *lab) checkChat(t *testing.T, n int, stream bool) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			v := []string{"alpha", "beta"}[i%2]
			id := fmt.Sprintf("test-%04d", i)
			code, b, fp, err := l.chat(v, id, stream)
			if err != nil || code != 200 || fp != l.fp[v] || !strings.Contains(b, v+"-"+id) {
				t.Errorf("%s code=%d fp=%s err=%v body=%.240s", id, code, fp, err, b)
			}
		})
	}
	wg.Wait()
	if l.e.store.Stats().Active != 0 {
		t.Fatal(l.e.store.Stats())
	}
}

func TestVendorPostNoReplay(t *testing.T) {
	l := newLab(t, false)
	tr := l.e.client.Transport
	var reused atomic.Int32
	l.e.client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
		if r.GetBody != nil {
			t.Error("vendor POST is rewindable")
		}
		trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
			if i.Reused {
				reused.Add(1)
			}
		}}
		res, err := tr.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
		if err == nil && res.ProtoMajor != 1 {
			t.Error("negotiated HTTP/2")
		}
		return res, err
	})
	for range 2 {
		code, _, fp, err := l.chat("alpha", "warm", false)
		if err != nil || code != 200 || fp != l.fp["alpha"] {
			t.Fatal(code, err)
		}
	}
	l.mode.Store(24)
	code, _, fp, err := l.chat("alpha", "drop", false)
	if (err == nil && code < 400) || fp != "" || l.hits["alpha"].Load() != 3 || reused.Load() != 2 || l.e.store.Stats().Active != 0 {
		t.Fatal("unexpected replay, connection usage or receipt", code, err, l.hits["alpha"].Load(), reused.Load())
	}
}

func TestTransport(t *testing.T) {
	l := newLab(t, false)
	for _, n := range []int{1, 10, 50, 100} {
		l.checkChat(t, n, false)
	}
	l.checkChat(t, 50, true)
	for mode := int32(1); mode <= 11; mode++ {
		l.mode.Store(mode)
		l.e.client.CloseIdleConnections()
		code, b, fp, err := l.chat("alpha", "original", mode == 4)
		if mode == 4 && err == nil {
			t.Fatal("accepted truncated stream")
		}
		if mode == 8 {
			if fp != l.fp["alpha2"] {
				t.Fatal("rotation", fp, err)
			}
			continue
		}
		if fp != "" || err == nil && code == 200 {
			t.Errorf("mode %d signed invalid request: %d %q %v", mode, code, b, err)
		}
	}
	if l.e.store.Stats().Active != 0 {
		t.Fatal(l.e.store.Stats())
	}
}
func TestNewAPI(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("requires isolated Docker network")
	}
	l := newLab(t, true)
	l.checkChat(t, 100, false)
	l.checkChat(t, 50, true)
	for _, mode := range []int32{2, 3} {
		a, b := l.hits["alpha"].Load(), l.hits["beta"].Load()
		l.mode.Store(mode)
		code, _, fp, _ := l.chat("alpha", "busy", false)
		if code < 400 || fp != "" || l.hits["alpha"].Load() != a+1 || l.hits["beta"].Load() != b {
			t.Error("retry/fallback", mode, code)
		}
	}
}

// The converter is trusted for chat content, but never for routing or evidence.
func TestConversionBoundary(t *testing.T) {
	l := newLab(t, false)
	v := l.cfg.Vendors["alpha"]
	v.AllowConversion = true
	l.cfg.Vendors["alpha"] = v
	for _, mode := range []int32{9, 12, 13} {
		l.mode.Store(mode)
		code, data, fp, err := l.chat("alpha", "original", mode == 13)
		if err != nil || code != 200 || fp != l.fp["alpha"] || (mode == 13 && !strings.Contains(data, "[DONE]")) {
			t.Fatalf("conversion %d: %d %v", mode, code, err)
		}
	}
	for _, mode := range []int32{4, 10, 11, 14} {
		l.mode.Store(mode)
		code, data, fp, err := l.chat("alpha", "original", true)
		if (err == nil && code == 200) || fp != "" || strings.Contains(data, "[DONE]") || strings.Contains(data, `"finish_reason":"stop"`) {
			t.Fatalf("mode %d: invalid evidence accepted", mode)
		}
	}
}

func TestBilledModelMismatch(t *testing.T) {
	l := newLab(t, false)
	req, err := http.NewRequest("POST", "https://alpha.test/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"x"}]}`))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	if _, err = l.shell.Forward(req, "alpha", "tts-1", func(string) {}); err == nil || l.hits["alpha"].Load() != 0 {
		t.Fatal("dispatched mismatched model")
	}
}

func TestBoundVideoDownload(t *testing.T) {
	l := newLab(t, false)
	l.cfg.Vendors["alpha"].Operations["/videos"] = "/jobs"
	id := strings.Repeat("a", 32)
	l.e.tasks.entries[taskKey("alpha", taskPrefix+id)] = &videoBinding{Asset: "https://alpha.test/clip", Expires: time.Now().Add(time.Hour)}
	req, err := http.NewRequest("GET", "https://alpha.test/videos/"+id+"/content", nil)
	must(t, err)
	resp, err := l.shell.Forward(req, "alpha", "", nil)
	must(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	must(t, err)
	if resp.StatusCode != 200 || string(body) != "mock-clip" {
		t.Fatal(resp.StatusCode, string(body))
	}
}

func TestVideoOptions(t *testing.T) {
	for _, tc := range []struct{ format, model, field string }{
		{"minimax", "MiniMax-H3", `"seed":0`},
		{"bailian", "happywan", `"metadata":{"seed":0}`},
		{"vidu", "v", `"camera_fixed":false`},
		{"seedance", "seedance-2-0", `"output_format":"mp4"`},
		{"seedance", "seedance-2-5", `"seed":2,"metadata":{"seed":1}`},
	} {
		if _, err := videoInput("application/json", []byte(`{"prompt":"x","seconds":6,`+tc.field+`}`), 4096, tc.format, tc.model); err == nil {
			t.Error(tc)
		}
	}
}
func TestChatExample(t *testing.T) {
	cfg, err := Load("deploy/routes.example.json")
	must(t, err)
	for _, v := range cfg.Vendors {
		if !v.AllowConversion || v.Operations["/chat/completions"] != "/chat/completions" {
			t.Fatal("incompatible New API chat policy")
		}
	}
}

func TestConcurrentIdenticalRequests(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, swap := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%v/swap=%v", stream, swap), func(t *testing.T) {
				l := newLab(t, false)
				v := l.cfg.Vendors["alpha"]
				// Only byte-preserving routes promise to detect a converter
				// swapping two otherwise valid payloads.
				v.AllowConversion = !swap
				l.cfg.Vendors["alpha"] = v
				if swap {
					l.mode.Store(16)
				} else {
					l.mode.Store(15)
				}
				var wg sync.WaitGroup
				for range 2 {
					wg.Go(func() {
						code, body, fp, err := l.chat("alpha", "identical", stream)
						if swap {
							if err == nil || fp != "" || strings.Contains(body, "[DONE]") {
								t.Error("crossed replies verified")
							}
						} else if err != nil || code != 200 || fp != l.fp["alpha"] || !strings.Contains(body, "reply-") {
							t.Error("valid response lost", err)
						}
					})
				}
				wg.Wait()
				if l.ordinal.Load() != 2 || l.e.store.Stats().Active != 0 {
					t.Fatal("did not exercise two distinct completions")
				}
			})
		}
	}
}

func TestIndependentLineCredentials(t *testing.T) {
	cfg := &Config{PluginAccessEnv: "ACCESS", Vendors: map[string]Vendor{"alpha": {TokenEnv: "NATIVE", PluginTokenEnv: "PLUGIN", PluginModels: []string{"tts-1"}}}}
	t.Setenv("NATIVE", "sk-test")
	for _, token := range []string{"", "test", "sk-test"} {
		t.Setenv("PLUGIN", token)
		if _, err := NewShell(cfg); err == nil {
			t.Fatal("accepted missing or reused plugin credential")
		}
	}
	t.Setenv("PLUGIN", "sk-separate")
	s, err := NewShell(cfg)
	must(t, err)
	if s.pluginTokens["alpha"] == s.tokens["alpha"] {
		t.Fatal("mixed credentials")
	}
}

func TestInvalidVideoOptionsAreClientErrors(t *testing.T) {
	l := newLab(t, false)
	v := l.cfg.Vendors["alpha"]
	v.VideoFormat = "minimax"
	v.Operations["/videos"] = "/jobs"
	v.Models["MiniMax-H3"] = "MiniMax-H3"
	l.cfg.Vendors["alpha"] = v
	_, _, _, err := l.send("alpha", "/videos", "application/json", []byte(`{"model":"MiniMax-H3","prompt":"hi","seconds":6,"seed":1}`))
	if e, ok := err.(interface{ Status() int }); !ok || e.Status() != 400 || l.hits["alpha"].Load() != 0 {
		t.Fatal("expected local validation error", err)
	}
}

func TestEvidenceFullIsLocal(t *testing.T) {
	l := newLab(t, false)
	for i := range l.cfg.MaxAttempts {
		must(t, l.e.store.Reserve(fmt.Sprintf("%032x", i), evidence.Expectation{}))
	}
	_, _, _, err := l.chat("alpha", "busy", false)
	if e, ok := err.(interface{ Status() int }); !ok || e.Status() != 503 {
		t.Fatal(err)
	}
	v := l.cfg.Vendors["alpha"]
	v.PluginModels = []string{"tts-1"}
	v.Operations["/audio/speech"] = "/audio/speech"
	v.Models["tts-1"] = "tts-1"
	l.cfg.Vendors["alpha"] = v
	l.shell.pluginTokens = map[string]string{"alpha": "plugin"}
	p := &pluginHandler{allowed: map[string]bool{"alpha": true}, shell: l.shell, secret: "line"}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/teetls/alpha/v1/audio/speech", strings.NewReader(`{"model":"tts-1","input":"test"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer line")
	p.ServeHTTP(w, r)
	if w.Code != 503 || p.reserved != 0 || l.hits["alpha"].Load() != 0 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestImageResponseErrorBoundary(t *testing.T) {
	l := newLab(t, false)
	v := l.cfg.Vendors["alpha"]
	v.InlineImage = true
	v.AssetHosts = []string{"alpha.test"}
	l.cfg.Vendors["alpha"] = v
	l.mode.Store(21)
	for _, model := range []string{"unknown", "gpt-image-1"} {
		_, _, fp, err := l.send("alpha", "/images/generations", "application/json", []byte(`{"model":"`+model+`","prompt":"cat"}`))
		if err == nil || fp != "" {
			t.Fatalf("unexpected published result: %q %v", fp, err)
		}
		seen, ok := err.(interface{ UpstreamResponseReceived() bool })
		if (ok && seen.UpstreamResponseReceived()) != (model == "gpt-image-1") {
			t.Fatalf("incorrect response marker for %s: %v", model, err)
		}
	}
	if l.hits["alpha"].Load() != 2 {
		t.Fatal("expected generation followed by failed asset download")
	}
}

func TestSeedanceReferenceReservation(t *testing.T) {
	for _, model := range []string{"doubao-seedance-2-0", "doubao-seedance-2-5-260628"} {
		for _, ref := range []string{`{"type":"video_url","video_url":{"url":"https://cdn.test/ref.mp4"}}`, `{"video_url":{"url":"data:video/mp4;base64,YQ=="}}`, `{"type":"video_url"}`} {
			body := []byte(`{"seconds":6,"metadata":{"content":[` + ref + `]}}`)
			if _, err := videoInput("application/json", body, 4096, "seedance", model); err == nil {
				t.Fatalf("accepted %s", ref)
			}
		}
		_, err := videoInput("application/json", []byte(`{"seconds":6,"prompt":"cat","input_reference":"https://cdn.test/frame.png"}`), 4096, "seedance", model)
		must(t, err)
	}
}

type terminalObserver struct {
	*httptest.ResponseRecorder
	onTerminal func()
}

func (w terminalObserver) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("[DONE]")) {
		w.onTerminal()
	}
	return w.ResponseRecorder.Write(data)
}
func TestEgressTerminalReceipt(t *testing.T) {
	l := newLab(t, false)
	id := strings.Repeat("a", 32)
	must(t, l.e.store.Reserve(id, evidence.Expectation{Vendor: "alpha", Model: "gpt-4o", WireModel: "gpt-4o", Operation: "/chat/completions"}))
	req := httptest.NewRequest("POST", "/alpha/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(evidence.Header, id)
	req.Header.Set("Authorization", "Bearer vendor-alpha")
	seen := false
	recorder := httptest.NewRecorder()
	w := terminalObserver{recorder, func() {
		if !strings.Contains(recorder.Body.String(), "delta") {
			t.Error("no incremental output")
		}
		record, err := l.e.store.Take(id)
		must(t, err)
		if record.Fingerprint != l.fp["alpha"] {
			t.Fatal("wrong receipt")
		}
		seen = true
	}}
	l.e.ServeHTTP(w, req)
	if !seen {
		t.Fatal(recorder.Code, recorder.Body.String())
	}
}

func TestVendorConcurrentPostFailure(t *testing.T) {
	for name, mode := range map[string]int32{"disconnect": 24, "timeout": mockTimeout} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, false)
			l.e.client.Timeout = time.Second
			l.checkChat(t, 8, false)
			l.mode.Store(mode)
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Go(func() {
					vendor := []string{"alpha", "beta"}[i%2]
					code, _, fp, err := l.chat(vendor, fmt.Sprintf("failure-%d", i), i%4 < 2)
					if (err == nil && code < 400) || fp != "" {
						t.Errorf("unexpected success or proof for request %d: %d", i, code)
					}
				})
			}
			wg.Wait()
			for _, vendor := range []string{"alpha", "beta"} {
				if hits := l.hits[vendor].Load(); hits != 8 {
					t.Errorf("%s: got %d POSTs, want 4 warmup + 4 failed", vendor, hits)
				}
			}
			if l.e.store.Stats().Active != 0 {
				t.Fatal("failed attempt left active evidence")
			}
			l.mode.Store(0)
			l.checkChat(t, 2, true)
		})
	}
}
