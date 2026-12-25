// Command shell runs the TeeTLS supply line without a provider wallet or chain.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/common/config"
	applog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if dir := os.Getenv("TEETLS_INTERNAL_DIR"); dir != "" {
		if err := credentials.Load(dir, "TEETLS_JOBS_KEY"); err != nil {
			return err
		}
	}
	cfg, err := teetls.Load(os.Getenv(teetls.ConfigEnv))
	if err != nil {
		return err
	}
	if cfg.Line == nil {
		return errors.New("standalone Shell requires Line configuration")
	}
	if err := teetls.BootRuntime(cfg); err != nil {
		return err
	}
	if os.Getenv("TEETLS_INTERNAL_DIR") != "" {
		if err := credentials.Load("/tokens", "NEWAPI_LINE_TOKEN", "NEWAPI_READ_TOKEN"); err != nil {
			return err
		}
	}
	logger, err := applog.GetLogger(&config.LoggerConfig{Level: "info", Format: applog.JSONLogFormat})
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	identity, err := tee.NewTeeService(tee.Phala, logger)
	if err != nil {
		return err
	}
	identity.E2EEFeatures = []string{wire.FeatureResponseBind}
	if err = identity.SyncQuote(ctx, false); err != nil {
		return err
	}
	if identity.QuoteV2 == "" || len(identity.GetQuoteSignature(false)) != 65 {
		return errors.New("signed key-bound dstack quote required")
	}
	h, err := teetls.NewLine(ctx, cfg, identity)
	if err != nil {
		return err
	}
	go h.WatchRuntime(ctx, cancel)
	port := os.Getenv("PORT")
	if port == "" {
		port = "3080"
	}
	srv := &http.Server{Handler: h, Addr: ":" + port, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 90 * time.Second, WriteTimeout: time.Duration(cfg.TimeoutSeconds+60) * time.Second}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		deadline, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		srv.Shutdown(deadline)
		close(done)
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done
	return nil
}
