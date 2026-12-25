// Command ingress forwards the dstack HTTP port to the isolated Shell. It
// holds no secrets, has no relay network, and does not parse or rewrite HTTP.
package main

import (
	"io"
	"log"
	"net"
	"time"
)

func forward(client net.Conn) {
	defer client.Close()
	backend, err := net.DialTimeout("tcp", "shell:3080", 5*time.Second)
	if err != nil {
		return
	}
	defer backend.Close()
	deadline := time.Now().Add(25 * time.Hour)
	client.SetDeadline(deadline)
	backend.SetDeadline(deadline)
	go func() {
		_, _ = io.Copy(backend, client)
		if tcp, ok := backend.(*net.TCPConn); ok {
			tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, backend)
}
func main() {
	l, err := net.Listen("tcp", ":3080")
	if err != nil {
		log.Fatal(err)
	}
	slots := make(chan struct{}, 1024)
	for {
		conn, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		select {
		case slots <- struct{}{}:
			go func() { defer func() { <-slots }(); forward(conn) }()
		default:
			conn.Close()
		}
	}
}
