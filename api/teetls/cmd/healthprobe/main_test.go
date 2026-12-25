package main

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

func TestReadiness(t *testing.T) {
	shell, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	_, port, _ := net.SplitHostPort(shell.Addr().String())
	socket := filepath.Join(t.TempDir(), "e.sock")
	open := func() *net.UnixListener {
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := open()
	defer l.Close()
	server := http.Server{Handler: evidence.New(1, time.Minute, time.Minute).Handler(), ReadHeaderTimeout: time.Second}
	defer server.Close()
	go server.Serve(l)
	if err := probe(socket, port); err != nil {
		t.Fatal(err)
	}
	if err := probe(socket, "0"); err == nil {
		t.Fatal("missing Shell accepted")
	}
	l.SetUnlinkOnClose(false)
	server.Close()
	if err := probe(socket, port); err == nil {
		t.Fatal("stale socket accepted")
	}
}
