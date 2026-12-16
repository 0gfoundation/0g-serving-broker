package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/0glabs/0g-serving-broker/teetls"
)

func main() {
	cfg, err := teetls.Load(os.Getenv(teetls.ConfigEnv))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := teetls.NewEgress(cfg).Run(ctx); err != nil {
		log.Fatal(err)
	}
}
