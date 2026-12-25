// Command healthprobe verifies the migrated Shell listener and live Egress.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls"
)

func probe(socket, port string) error {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second)
	if err != nil {
		return err
	}
	conn.Close()
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	client := http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get("http://evidence/stats")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var stats struct{ Active *int }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&stats) != nil || stats.Active == nil {
		return fmt.Errorf("invalid evidence status")
	}
	return nil
}

func main() {
	loader := teetls.Load
	port := os.Getenv("PORT")
	if len(os.Args) == 2 && os.Args[1] == "egress" {
		loader = teetls.CheckProfile
		port = "8080"
	}
	cfg, err := loader(os.Getenv(teetls.ConfigEnv))
	if err != nil {
		log.Fatal(err)
	}
	if port == "" {
		port = "3080"
	}
	if err := probe(cfg.Socket, port); err != nil {
		log.Fatal(err)
	}
}
