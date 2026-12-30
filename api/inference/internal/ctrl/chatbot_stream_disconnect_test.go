package ctrl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// disconnectedWriter is a client whose connection is already closed when the
// upstream answers.
type disconnectedWriter struct{ *httptest.ResponseRecorder }

func (disconnectedWriter) CloseNotify() <-chan bool          { c := make(chan bool, 1); c <- true; return c }
func (disconnectedWriter) Write([]byte) (int, error)         { return 0, syscall.EPIPE }
func (w disconnectedWriter) WriteString(string) (int, error) { return w.Write(nil) }

// An SPML stream, plain or sealed, is read to its end independently of the client
// connection: the usage the request is billed and paid out from comes last.
func TestSPMLStreamIsReadToTheEndWithoutAClient(t *testing.T) {
	const sse = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":60,\"completion_tokens\":40,\"total_tokens\":100}}\n\ndata: [DONE]\n\n"
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name   string
		sealed bool
	}{{"plain", false}, {"sealed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2EEFixture(t)
			f.c.reconciliationDB = &mockReconciliationDB{}
			f.c.Service.ProviderType = constant.ProviderTypeSPML
			f.c.serviceCache = cache.New(time.Minute, time.Minute)
			f.c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)
			ctx, _ := gin.CreateTestContext(disconnectedWriter{httptest.NewRecorder()})
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			if tc.sealed {
				if _, err := unsealOn(f.c, ctx, f.sealRequest(t, f.signerAddr)); err != nil {
					t.Fatal(err)
				}
			}
			body := strings.NewReader(sse)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}
			if err := f.c.handleChargingStreamResponse(ctx, resp, model.User{}, "0",
				[]byte(`{"model":"gpt-4o","stream":true,"messages":[]}`), whitelistReq()); err != nil {
				t.Fatal(err)
			}
			if body.Len() != 0 {
				t.Errorf("%d of %d bytes left unread", body.Len(), len(sse))
			}
		})
	}
}

// Hold the upstream tail until net/http has observed the client leaving.
type delayedUsage struct {
	done <-chan struct{}
	*strings.Reader
}

func (r delayedUsage) Read(p []byte) (int, error) {
	select {
	case <-r.done:
		return r.Reader.Read(p)
	case <-time.After(5 * time.Second):
		return 0, fmt.Errorf("client did not disconnect")
	}
}

func TestChatStreamFinalUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, path, start, delta, tail, end string
	}{
		{"openai", "/v1/chat/completions", "",
			"data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n",
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":60,\"completion_tokens\":40}}\n\ndata: [DONE]\n\n", "[DONE]"},
		{"anthropic", "/v1/messages",
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":60}}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":40}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "message_stop"},
	} {
		for _, mode := range []string{"early", "plain", "sealed", "sealed-h1", "large", "partial", "partial-gone", "half", "half-sealed", "half-spml", "stall", "stall-h2", "idle", "idle-h2"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				f := newE2EEFixture(t)
				if mode == "half-spml" {
					f.c.Service.ProviderType = constant.ProviderTypeSPML
				}
				sealed := strings.Contains(mode, "sealed")
				stall := strings.HasPrefix(mode, "stall")
				idle := strings.HasPrefix(mode, "idle")
				db, stmts := dryRunDB(t)
				f.c.db = db
				f.c.serviceCache = cache.New(time.Minute, 0)
				f.c.serviceCache.Set("current_service", model.Service{InputPrice: "2", OutputPrice: "5"}, cache.DefaultExpiration)
				body := []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
				if sealed {
					var req wire.Request
					if err := json.Unmarshal(body, &req); err != nil {
						t.Fatal(err)
					}
					sealed, err := wire.SealRequest(f.encPub, req, []string{"messages"}, f.signerAddr, f.clientEphPub)
					if err != nil {
						t.Fatal(err)
					}
					body, err = json.Marshal(sealed)
					if err != nil {
						t.Fatal(err)
					}
				}
				result := make(chan error, 1)
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stall || idle {
						w = shortDeadlineWriter{w}
					}
					ctx, _ := gin.CreateTestContext(w)
					ctx.Request = r
					data, err := io.ReadAll(r.Body)
					if err == nil && sealed {
						data, err = unsealOn(f.c, ctx, data)
					}
					if err != nil {
						result <- err
						return
					}
					done := r.Context().Done()
					if mode == "early" {
						// Disconnect while the broker is waiting for upstream headers.
						ctx.Writer.Flush()
						<-done
					}
					// Keep usage beyond bufio's read-ahead, so that it is read
					// after the connection closed.
					tail := strings.Repeat(tc.delta, 100) + tc.tail
					var upstream io.Reader = io.MultiReader(strings.NewReader(tc.start+tc.delta), delayedUsage{done, strings.NewReader(tail)})
					switch mode {
					case "large":
						// More than 10 MiB, including one oversized line.
						tail = strings.Repeat(tc.delta, 100) + "data: {\"padding\":\"" + strings.Repeat("x", 11<<20) + "\"}\n\n" + strings.Repeat(tc.delta, 100) + tc.tail
						upstream = io.MultiReader(strings.NewReader(tc.start+tc.delta), delayedUsage{done, strings.NewReader(tail)})
					case "partial":
						upstream = strings.NewReader(tc.start + tc.delta + strings.Split(tc.tail, "\n\n")[0] + "\n\ndata: {")
					case "partial-gone":
						tail = strings.Repeat(tc.delta, 100) + strings.Split(tc.tail, "\n\n")[0] + "\n\ndata: {"
						upstream = io.MultiReader(strings.NewReader(tc.start+tc.delta), delayedUsage{done, strings.NewReader(tail)})
					case "idle", "idle-h2":
						// Quiet for longer than the write deadline while the client waits.
						upstream = io.MultiReader(strings.NewReader(tc.start+tc.delta), slowReader{strings.NewReader(strings.Repeat(tc.delta, 100) + tc.tail)})
					case "stall", "stall-h2":
						// More than the loopback socket buffers hold.
						big := strings.Replace(tc.delta, "hello", strings.Repeat("x", 32<<10), 1)
						upstream = strings.NewReader(tc.start + strings.Repeat(big, 400) + tc.tail)
					}
					full := new(bytes.Buffer)
					if mode == "plain" {
						upstream = io.TeeReader(upstream, full)
					}
					resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(upstream)}
					err = f.c.handleChargingStreamResponse(ctx, resp, model.User{}, "5", data, model.Request{RequestHash: "h"})
					if mode == "plain" {
						// The signature still covers the whole response.
						sig, sErr := f.c.GetChatSignature(w.Header().Get("ZG-Res-Key"))
						if want := sha256Hex(data) + ":" + sha256Hex(full.Bytes()); sErr != nil || sig.Text != want {
							t.Errorf("signature = %+v, %v; want text %s", sig, sErr, want)
						}
					}
					result <- err
				}))
				if mode != "plain" && mode != "sealed" && !strings.HasSuffix(mode, "-h2") {
					server.Start()
				} else {
					server.EnableHTTP2 = true
					server.StartTLS()
				}
				defer server.Close()
				complete := func(got []byte) bool {
					if sealed {
						return bytes.Count(got, []byte("data:")) >= 101 && bytes.Contains(got, []byte(tc.end))
					}
					return bytes.Count(got, []byte("hello")) == 101 && bytes.Contains(got, []byte(tc.tail))
				}
				client := server.Client()
				if !stall { // a timeout would close the stalled connection
					client.Timeout = 5 * time.Second
				}
				if strings.HasPrefix(mode, "half") {
					conn, err := net.Dial("tcp", server.Listener.Addr().String())
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					conn.SetDeadline(time.Now().Add(5 * time.Second))
					fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", tc.path, len(body), body)
					resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
					if err != nil {
						t.Fatal(err)
					}
					if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
						t.Fatal(err)
					}
					got, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil || !complete(got) {
						t.Errorf("incomplete half-close response: %d bytes, %v, ending %q", len(got), err, got[max(0, len(got)-300):])
					}
				} else {
					resp, err := client.Post(server.URL+tc.path, "application/json", bytes.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					if stall {
						defer resp.Body.Close()
						select {
						case err := <-result:
							result <- err
						case <-time.After(10 * time.Second):
							t.Fatal("handler did not return")
						}
					} else if mode == "partial" {
						_, _ = io.Copy(io.Discard, resp.Body)
					} else if idle {
						if got, err := io.ReadAll(resp.Body); err != nil || !complete(got) {
							t.Errorf("incomplete response: %d bytes, %v", len(got), err)
						}
					} else if mode != "early" {
						reader := bufio.NewReader(resp.Body)
						// Read through the first content delta, including the
						// preceding message_start on the Messages endpoint.
						for left := 1 + strings.Count(tc.start, "data:"); left > 0; {
							line, err := reader.ReadString('\n')
							if err != nil {
								resp.Body.Close()
								t.Fatal(err)
							}
							if strings.HasPrefix(line, "data:") {
								left--
							}
						}
					}
					resp.Body.Close()
				}
				if err := <-result; err != nil {
					t.Error(err)
				}
				if len(*stmts) != 1 || !strings.Contains((*stmts)[0], "120 200 320 60 40 tokens h]") {
					t.Fatalf("want one update for 60 input and 40 output tokens, got %v", *stmts)
				}
			})
		}
	}
}

type slowReader struct{ io.Reader }

func (r slowReader) Read(p []byte) (int, error) {
	time.Sleep(400 * time.Millisecond)
	return r.Reader.Read(p)
}

// Compress real socket deadlines in tests without changing production settings.
type shortDeadlineWriter struct{ http.ResponseWriter }

func (w shortDeadlineWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }
func (w shortDeadlineWriter) SetWriteDeadline(d time.Time) error {
	if !d.IsZero() {
		d = time.Now().Add(200 * time.Millisecond)
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(d)
}

// deadlineSpy reports the write deadlines set through it.
type deadlineSpy struct {
	http.ResponseWriter
	set func(time.Time)
}

func (w deadlineSpy) Flush() { w.ResponseWriter.(http.Flusher).Flush() }
func (w deadlineSpy) SetWriteDeadline(d time.Time) error {
	w.set(d)
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(d)
}

// The writes of one stream share a time budget. The stream is read to its end in
// every case, and a client within the budget receives all of it.
func TestChatStreamWriteBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	frame := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", 16<<10) + "\"}}]}\n\n"
	const tail = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":60,\"completion_tokens\":40}}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		frames   int
		complete bool
	}{
		{"over budget", 3 * time.Second, 250, false}, // 4 MB at 1 MB/s
		{"within budget", 3 * time.Second, 40, true}, // 0.6 MB, with 4s of upstream silence
		{"zero timeout", 0, 40, true},
		{"negative timeout", -time.Second, 40, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2EEFixture(t)
			db, stmts := dryRunDB(t)
			f.c.db = db
			f.c.httpClient = &http.Client{Timeout: tc.timeout}
			f.c.serviceCache = cache.New(time.Minute, 0)
			f.c.serviceCache.Set("current_service", model.Service{InputPrice: "2", OutputPrice: "5"}, cache.DefaultExpiration)
			result := make(chan error, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, _ := gin.CreateTestContext(deadlineSpy{w, func(d time.Time) {
					if left := time.Until(d); tc.timeout <= 0 && !d.IsZero() && (left < time.Minute || left > clientWriteTimeout) {
						t.Errorf("write deadline in %s without a total timeout", left)
					}
				}})
				ctx.Request = r
				var upstream io.Reader = strings.NewReader(strings.Repeat(frame, tc.frames) + tail)
				if tc.complete {
					quiet := []io.Reader{upstream}
					for range 5 {
						quiet = append(quiet, slowReader{strings.NewReader(": wait\n\n")})
					}
					upstream = io.MultiReader(append(quiet, strings.NewReader(tail))...)
				} else {
					upstream = expiringReader{upstream, time.Now().Add(tc.timeout)}
				}
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(upstream)}
				result <- f.c.handleChargingStreamResponse(ctx, resp, model.User{}, "5", []byte("{}"), model.Request{RequestHash: "h"})
			}))
			// Small socket buffers, so that the pace of the client is that of the writes.
			server.Config.ConnState = func(c net.Conn, s http.ConnState) {
				if s == http.StateNew {
					_ = c.(*net.TCPConn).SetWriteBuffer(64 << 10)
				}
			}
			server.Start()
			defer server.Close()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.(*net.TCPConn).SetReadBuffer(64 << 10)
			fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
			got := make(chan []byte, 1)
			go func() {
				var all bytes.Buffer
				for {
					if _, err := io.CopyN(&all, conn, 64<<10); err != nil {
						got <- all.Bytes()
						return
					}
					time.Sleep(64 * time.Millisecond)
				}
			}()
			if err := <-result; err != nil {
				t.Error(err)
			}
			if len(*stmts) != 1 || !strings.Contains((*stmts)[0], "120 200 320 60 40 tokens h]") {
				t.Errorf("want one update for 60 input and 40 output tokens, got %v", *stmts)
			}
			if body := <-got; tc.complete != bytes.HasSuffix(body, []byte("\r\n0\r\n\r\n")) {
				t.Errorf("complete response = %t, want %t (%d bytes)", !tc.complete, tc.complete, len(body))
			}
		})
	}
}

// expiringReader fails like an http.Client body past its total timeout.
type expiringReader struct {
	io.Reader
	at time.Time
}

func (r expiringReader) Read(p []byte) (int, error) {
	if time.Now().After(r.at) {
		return 0, context.DeadlineExceeded
	}
	return r.Reader.Read(p)
}

// The write deadline of one response must not outlive it on a kept-alive connection.
// On HTTP/1 net/http also clears it between requests, so the deadline itself is checked.
func TestChatStreamWriteDeadlineIsCleared(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const sse = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	f := newE2EEFixture(t)
	f.c.reconciliationDB = &mockReconciliationDB{}
	f.c.Service.ProviderType = constant.ProviderTypeSPML
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			fmt.Fprint(w, sse)
			return
		}
		var last time.Time
		sets := 0
		ctx, _ := gin.CreateTestContext(deadlineSpy{shortDeadlineWriter{w}, func(d time.Time) { last, sets = d, sets+1 }})
		ctx.Request = r
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}
		if err := f.c.handleChargingStreamResponse(ctx, resp, model.User{}, "0", []byte("{}"), whitelistReq()); err != nil {
			t.Error(err)
		}
		if sets == 0 || !last.IsZero() {
			t.Errorf("write deadline left at %v after %d changes", last, sets)
		}
	}))
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	for _, path := range []string{"/", "/next"} {
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", path)
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(resp.Body); err != nil || string(got) != sse {
			t.Fatalf("got %q, %v", got, err)
		}
		time.Sleep(400 * time.Millisecond)
	}
}
