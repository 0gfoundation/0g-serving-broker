package server

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestBrokerServerTimeouts(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler(), brokerServerTimeouts())
	if srv.ReadHeaderTimeout != 10*time.Second || srv.ReadTimeout != 5*time.Minute || srv.IdleTimeout != 16*time.Minute {
		t.Errorf("timeouts = %s, %s, %s; want 10s, 5m, 16m", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
}

// The timeouts, scaled down, on a real server: a slow header or body is cut
// off; a response streamed past the read timeout after the body was read is
// neither cut nor has its request cancelled; an idle keep-alive connection
// outlives the read timeout.
func TestServerTimeoutsBehaviour(t *testing.T) {
	const read = time.Second
	bodyErr := make(chan error, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if r.URL.Path == "/slow-body" {
			bodyErr <- err
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/stream" {
			// Six chunks over twice the read timeout; a cancelled request
			// (what the proxy's upstream call would see) ends the stream short.
			for i := 0; i < 6; i++ {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(read / 3):
				}
				_, _ = io.WriteString(w, "chunk\n")
				w.(http.Flusher).Flush()
			}
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer("", handler, serverTimeouts{readHeader: read / 5, read: read, idle: 4 * read})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	addr := ln.Addr().String()

	t.Run("slow header", func(t *testing.T) {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(3 * read))
		start := time.Now()
		_, err = bufio.NewReader(conn).ReadString('\n')
		if err == nil || time.Since(start) > read*3/4 {
			t.Errorf("a connection that stops mid-header: err %v after %s, want closed within the header timeout", err, time.Since(start))
		}
	})

	t.Run("slow body", func(t *testing.T) {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "POST /slow-body HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n0123456789")
		select {
		case err := <-bodyErr:
			if err == nil {
				t.Error("a body that stops arriving was read without error")
			}
		case <-time.After(3 * read):
			t.Error("a body that stops arriving was not cut off at the read timeout")
		}
	})

	client := &http.Client{Transport: &http.Transport{IdleConnTimeout: time.Minute}}
	post := func(path string, reused *bool) (int, string, error) {
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) { *reused = i.Reused },
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, strings.NewReader(strings.Repeat("a", 1<<20)))
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(body), err
	}

	var reused bool
	code, body, err := post("/stream", &reused)
	if err != nil || code != http.StatusOK || strings.Count(body, "chunk") != 6 {
		t.Fatalf("a response streamed past the read timeout: %d, %d chunks, %v; want 200, 6", code, strings.Count(body, "chunk"), err)
	}
	time.Sleep(2 * read)
	if code, _, err := post("/", &reused); err != nil || code != http.StatusOK {
		t.Fatalf("a request on a connection idle past the read timeout: %d %v, want 200", code, err)
	}
	if !reused {
		t.Error("the idle connection was closed at the read timeout, not kept to the idle timeout")
	}
}
