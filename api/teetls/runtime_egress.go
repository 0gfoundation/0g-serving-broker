package teetls

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
)

// Only Shell can reach this control socket. The New API HTTP listener
// never exposes these methods. Nothing here returns a key.
type routeUpdate struct {
	Previous        string
	Config          RuntimeConfig
	KeyChannel, Key string
}
type routeGeneration struct {
	// Retain inactive credentials only for later edits. The serving handler
	// and its response guard see only channels with enabled models.
	credentials map[string]string
	config      RuntimeConfig
	handler     *Egress
	cancel      context.CancelFunc
}
type routeControl struct {
	mu            sync.Mutex
	base          *Egress
	live, pending *routeGeneration
}

func (e *Egress) runtimeMux(ctx context.Context, mux *http.ServeMux) {
	c := &routeControl{base: e}
	c.register(ctx, mux)
}

func (c *routeControl) register(ctx context.Context, mux *http.ServeMux) {
	e := c.base
	mux.HandleFunc("POST /runtime/{action}", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		var u routeUpdate
		raw, err := readBounded(r.Body, 1<<20)
		if err != nil || !strictRuntime(raw, &u) {
			w.WriteHeader(400)
			return
		}
		switch r.PathValue("action") {
		case "status":
			if c.live == nil {
				lineJSON(w, "")
				return
			}
			lineJSON(w, c.live.config.Version)
			return
		case "base":
			vendors := map[string]RuntimeVendor{}
			for name, g := range e.config.runtimeGrants {
				vendors[name] = RuntimeVendor{g.identity, g.origin, g.auth.Type, true}
			}
			lineJSON(w, vendors)
			return
		case "prepare":
			if c.pending != nil {
				c.pending.cancel()
				c.pending = nil
			}
			if u.Previous != "" && (c.live == nil || u.Previous != c.live.config.Version) {
				w.WriteHeader(409)
				return
			}
			candidate, err := c.prepare(ctx, u)
			if errors.Is(err, errRegistryUnavailable) {
				log.Print("TeeTLS prepare failed: no usable finalized vendor registry snapshot")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if err != nil {
				w.WriteHeader(422)
				return
			}
			c.pending = candidate
		case "abort":
			if c.pending != nil && c.pending.config.Version == u.Config.Version {
				c.pending.cancel()
				c.pending = nil
			}
		case "commit":
			if c.pending == nil || c.pending.config.Version != u.Config.Version {
				w.WriteHeader(409)
				return
			}
			next := c.pending
			routes := next.handler.routes.Load()
			if err := next.handler.checkAdmission(routes); err != nil {
				if errors.Is(err, errRegistryUnavailable) {
					w.WriteHeader(http.StatusServiceUnavailable)
				} else {
					w.WriteHeader(http.StatusUnprocessableEntity)
				}
				return
			}
			if c.live != nil && routes.height < c.live.handler.registryHeight.Load() {
				w.WriteHeader(409)
				return
			}
			if c.live != nil {
				c.live.cancel()
			}
			c.live, c.pending = next, nil
			e.runtime.Store(next.handler)
		default:
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(204)
	})
}

func (c *Config) routeVersion(alias string) string {
	if version := c.routeVersions[alias]; version != "" {
		return version
	}
	return c.revision
}

// Both processes derive the same version per active alias. Keep the version
// only if this request would use the same channel, credential and mapping.
// The global version still orders management writes and detects restarts.
func (u routeUpdate) bindRoutes(cfg, previous *Config, old RuntimeConfig) map[string]bool {
	cfg.revision = u.Config.Version
	cfg.routeVersions = make(map[string]string)
	required := map[string]bool{}
	for name, v := range u.Config.Vendors {
		if name == u.KeyChannel || v.Enabled && old.Vendors[name] != v {
			required[name] = true
		}
	}
	for name, m := range u.Config.Models {
		if !u.Config.active(m) {
			continue
		}
		prev, exists := old.Models[name]
		if !exists || !old.active(prev) || !sameMapping(prev, m) {
			required[m.Channel] = true
		} else if m.Channel != u.KeyChannel && old.Vendors[m.Channel] == u.Config.Vendors[m.Channel] {
			cfg.routeVersions[name] = previous.routeVersion(name)
		}
	}
	return required
}

func validRuntimeKey(key string) bool {
	return len(key) >= 16 && len(key) <= 8192 && strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

func (c *routeControl) prepare(ctx context.Context, u routeUpdate) (*routeGeneration, error) {
	if u.Config.Version == "" {
		return nil, errInvalidRuntime
	}
	vendors, err := u.Config.RuntimeRoutes()
	if err != nil {
		return nil, err
	}
	cfg := *c.base.config
	cfg.Vendors = vendors
	cfg.grants = u.Config.grants()
	cfg.revision, cfg.routeVersions = u.Config.Version, nil
	e := &Egress{config: &cfg, client: c.base.client, store: c.base.store, upstreamKeys: map[string]string{}}
	if c.live != nil {
		e.registryHeight.Store(c.live.handler.registryHeight.Load())
		if u.Previous != "" {
			e.required = u.bindRoutes(&cfg, c.live.handler.config, c.live.config)
		}
	}
	keys := make(map[string]string, len(u.Config.Vendors))
	for name, def := range u.Config.Vendors {
		var key string
		switch {
		case u.Previous == "":
			g, ok := cfg.runtimeGrants[name]
			if !ok || g.identity != def.Identity || g.origin != def.Origin || g.auth.Type != def.AuthType {
				return nil, errInvalidRuntime
			}
			key = os.Getenv(g.auth.KeyEnv)
		case name == u.KeyChannel:
			key = u.Key
		default:
			old, ok := c.live.config.Vendors[name]
			if !ok || old.Identity != def.Identity || old.Origin != def.Origin || old.AuthType != def.AuthType {
				return nil, errInvalidRuntime
			}
			key = c.live.credentials[name]
		}
		if !validRuntimeKey(key) {
			return nil, errors.New("invalid credential")
		}
		keys[name] = key
		if v, ok := vendors[name]; ok {
			e.upstreamKeys[name] = key
			v.Origin = def.Origin
			// Credentials are already in memory. Never resolve a caller-supplied env name.
			v.Auth = &UpstreamAuth{Type: def.AuthType, KeyEnv: "TEETLS_UPSTREAM_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_KEY"}
			vendors[name] = v
		}
	}
	// Even a newly added disabled vendor must have an authorized destination.
	if u.KeyChannel != "" {
		def := u.Config.Vendors[u.KeyChannel]
		cfg.grants[u.KeyChannel] = allowlist.Vendor{Identity: def.Identity, Origin: def.Origin}
	}
	child, cancel := context.WithCancel(ctx)
	if err := e.startRegistry(child); err != nil {
		cancel()
		return nil, err
	}
	return &routeGeneration{credentials: keys, config: u.Config, handler: e, cancel: cancel}, nil
}

func (e *Egress) dispatchRuntime(w http.ResponseWriter, r *http.Request) {
	if child := e.runtime.Load(); child != nil {
		child.ServeHTTP(w, r)
		return
	}
	http.Error(w, "runtime not initialized", 503)
}
