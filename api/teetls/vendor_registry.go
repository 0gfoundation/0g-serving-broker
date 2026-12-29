package teetls

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
)

var errRegistryUnavailable = errors.New("vendor registry unavailable")

// Only the refresh goroutine writes snapshots. The original configuration
// stays immutable so an approved route can be restored without reloading keys.
type activeRoutes struct {
	allowed map[string]bool
	stamp   allowlist.Stamp
	vendors map[string]Vendor
}

// Static managed mode requires every grant at startup.
func (e *Egress) checkAdmission(s *activeRoutes) error {
	if s == nil {
		return fmt.Errorf("%w: missing snapshot", errRegistryUnavailable)
	}
	for channel := range e.config.grants {
		if !s.allowed[channel] {
			return fmt.Errorf("vendor registry denied enabled channel %s", channel)
		}
	}
	return nil
}

func (e *Egress) activeVendor(channel string) (Vendor, bool) {
	if e.config.ChatModels == nil {
		v, ok := e.config.Vendors[channel]
		return v, ok
	}
	routes := e.routes.Load()
	if routes == nil || !routes.stamp.Fresh(time.Now()) {
		return Vendor{}, false
	}
	v, ok := routes.vendors[channel]
	return v, ok
}

func (e *Egress) startRegistry(ctx context.Context) error {
	// Static configurations cannot consume TEETLS_UPSTREAMS.
	if e.config.ChatModels == nil {
		return nil
	}
	cfg := e.config.VendorRegistry
	if cfg == nil || e.config.grants == nil {
		return errors.New("missing measured TeeTLS vendor registry or upstream grants")
	}
	reader, err := allowlist.New(*cfg, e.config.grants)
	if err != nil {
		return err
	}
	return e.watchRegistry(ctx, reader.Read, cfg.Interval())
}

type readRegistry func(context.Context, uint64) (allowlist.Snapshot, error)

func (e *Egress) watchRegistry(ctx context.Context, read readRegistry, interval time.Duration) error {
	height := e.registryHeight.Load()
	refresh := func(initial bool) error {
		s, err := read(ctx, height)
		if err != nil {
			return fmt.Errorf("%w: %w", errRegistryUnavailable, err)
		}
		if !s.Fresh(time.Now()) {
			return errRegistryUnavailable
		}
		next := &activeRoutes{allowed: s.Allowed, stamp: s.Stamp, vendors: map[string]Vendor{}}
		if initial {
			if err := e.checkAdmission(next); err != nil {
				return err
			}
		}
		for channel, v := range e.config.Vendors {
			if s.Allowed[channel] {
				next.vendors[channel] = v
			}
		}
		height = s.Height
		e.registryHeight.Store(height)
		e.routes.Store(next)
		logRegistry(s.Stamp)
		return nil
	}
	if err := refresh(true); err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := refresh(false); err != nil {
					if ctx.Err() != nil {
						return
					}
					stamp := e.routes.Load().stamp
					log.Printf("TeeTLS registry refresh failed height=%d expires_at=%s fresh=%t error=%v", height, stamp.ExpiresAt.UTC().Format(time.RFC3339), stamp.Fresh(time.Now()), err)
				}
			}
		}
	}()
	return nil
}

func logRegistry(s allowlist.Stamp) {
	log.Printf("TeeTLS registry verified height=%d block_time=%s read_at=%s expires_at=%s", s.Height, s.BlockTime.UTC().Format(time.RFC3339), s.ReadAt.UTC().Format(time.RFC3339), s.ExpiresAt.UTC().Format(time.RFC3339))
}
