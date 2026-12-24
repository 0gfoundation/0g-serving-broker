package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
)

func main() {
	if dir := os.Getenv("TEETLS_INTERNAL_DIR"); dir != "" {
		if err := credentials.Load(dir, "TEETLS_TASK_KEY"); err != nil {
			log.Fatal(err)
		}
	}
	cfg, err := teetls.LoadEgress(os.Getenv(teetls.ConfigEnv))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := teetls.NewEgress(cfg).Run(ctx); err != nil {
		log.Fatal(err)
	}
}
