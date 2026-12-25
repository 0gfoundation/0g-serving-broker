package teetls

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const AdminEnv = "TEETLS_ADMIN_TOKEN"
const configureSocket = "/tokens/configure.sock"

var errCatalogUpdate = errors.New("relay catalog update failed")

type controlCall func(string, string, any, any) error

func socketCall(socket, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	cl := http.Client{Transport: tr, Timeout: 150 * time.Second, CheckRedirect: noRedirect}
	resp, err := cl.Post("http://control/"+path, "application/json", bytes.NewReader(data))
	if err != nil {
		return errors.New("control unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 503 && (path == "runtime/prepare" || path == "runtime/commit") {
		return errRegistryUnavailable
	}
	if resp.StatusCode == 422 {
		return errInvalidRuntime
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("control status %d", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

type runtimeAdmin struct {
	live               atomic.Pointer[lineSnapshot]
	token              string
	current            RuntimeConfig
	call               controlCall
	edits              sync.Mutex // Serialize admin requests separately from in-flight inference.
	catalogDirty       bool       // A failed relay write may have changed the live mappings.
	repairsLeft        int
	unconfirmed        map[string]RuntimePrice
	unverifiedBaseline map[string]bool // Baseline has never passed public price verification.
}

// RelayUpdate contains no credentials. Only a newly provisioned alias needs initial prices.
type RelayUpdate struct {
	RuntimeConfig
	NewAlias string `json:"new_alias,omitempty"`
}

// Repair only the relay mappings. An empty NewAlias leaves every price intact.
func (a *runtimeAdmin) repairCatalog() error {
	err := a.call(configureSocket, "apply", RelayUpdate{RuntimeConfig: a.current}, nil)
	a.catalogDirty = err != nil
	if err != nil {
		log.Print("TeeTLS relay catalog recovery pending")
	}
	return err
}

// Only mapping changes touch the relay catalog. The caller publishes Shell's
// new snapshot after Egress confirms the same revision.
func (a *runtimeAdmin) stage(socket string, u routeUpdate, op string) error {
	marker := routeUpdate{Config: RuntimeConfig{Version: u.Config.Version}}
	if a.catalogDirty {
		if err := a.repairCatalog(); err != nil {
			_ = a.call(socket, "runtime/abort", marker, nil)
			return err
		}
	}
	if op != "" {
		// One immediate rollback, then at most three more attempts on the
		// existing status ticker. Never replay the requested change.
		a.repairsLeft = 3
		update := RelayUpdate{RuntimeConfig: u.Config}
		if op == "add" {
			for name := range u.Config.Models {
				if _, existing := a.current.Models[name]; !existing {
					update.NewAlias = name
					break
				}
			}
			op = "apply"
		}
		var result any
		var confirmed bool
		if op == "reset" {
			result = &confirmed
		}
		if err := a.call(configureSocket, op, update, result); err != nil {
			_ = a.call(socket, "runtime/abort", marker, nil)
			if op == "apply" {
				_ = a.repairCatalog()
				return fmt.Errorf("%w: %w", errCatalogUpdate, err)
			}
			return err
		}
		if op == "reset" && !confirmed {
			a.unconfirmed = make(map[string]RuntimePrice, len(u.Config.Models))
			a.unverifiedBaseline = make(map[string]bool, len(u.Config.Models))
			for name, m := range u.Config.Models {
				a.unconfirmed[name] = m.Pricing
				a.unverifiedBaseline[name] = true
			}
			log.Print("TeeTLS baseline prices unconfirmed, retry via model PUT")
		}
	}
	if err := a.call(socket, "runtime/commit", marker, nil); err != nil {
		var live string
		// Serialize abort with any outstanding commit before deciding which
		// generation is live. Never revert a successfully committed generation.
		_ = a.call(socket, "runtime/abort", marker, nil)
		if a.call(socket, "runtime/status", routeUpdate{}, &live) != nil {
			a.catalogDirty = op == "apply"
			return err
		}
		if live != u.Config.Version {
			if op == "apply" {
				_ = a.repairCatalog()
			}
			return err
		}
	}
	return nil
}

func sameMapping(a, b RuntimeModel) bool {
	return a.Channel == b.Channel && a.Upstream == b.Upstream && slices.Equal(a.Capabilities, b.Capabilities)
}

// A price never changes the proof route. Keep its administrative ETag
// independent of the Egress revision and never wait on a stream to change it.
func (a *runtimeAdmin) reprice(w http.ResponseWriter, next RuntimeConfig, alias string, dry bool) {
	if !dry {
		m := next.Models[alias]
		old := a.current.Models[alias].Pricing
		one := RuntimeConfig{Models: map[string]RuntimeModel{alias: m}, Vendors: map[string]RuntimeVendor{m.Channel: next.Vendors[m.Channel]}}
		err := a.call(configureSocket, "price", one, nil)
		log.Printf("TeeTLS price model=%q previous_configured=%g/%g previous_verified=%t requested=%g/%g confirmed=%t version=%s", alias, old.Ratio, *old.Completion, !a.unverifiedBaseline[alias], m.Pricing.Ratio, *m.Pricing.Completion, err == nil, next.Version)
		if err != nil {
			if a.unconfirmed == nil {
				a.unconfirmed = make(map[string]RuntimePrice)
			}
			a.unconfirmed[alias] = m.Pricing
			a.current.Version = next.Version
			w.Header().Set("ETag", `"`+next.Version+`"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			lineJSON(w, map[string]string{"error": "price_unconfirmed", "version": next.Version})
			return
		}
		delete(a.unconfirmed, alias)
		delete(a.unverifiedBaseline, alias)
		a.current = next
	}
	w.Header().Set("ETag", `"`+a.current.Version+`"`)
	lineJSON(w, map[string]any{"version": a.current.Version, "dry_run": dry})
}

// BootRuntime runs before Shell reads the internal tokens. A new Shell always
// discards runtime edits, including any left in the relay's database.
func BootRuntime(cfg *Config) error {
	token := os.Getenv(AdminEnv)
	if os.Getenv("TEETLS_RUNTIME") != "1" {
		return nil
	}
	if len(token) < 32 || strings.TrimSpace(token) != token || cfg.ChatModels == nil || cfg.Line == nil {
		return errors.New("runtime requires managed chat and independent admin token")
	}
	a := &runtimeAdmin{token: token, call: socketCall}
	c := RuntimeConfig{Version: uuid.NewString(), Models: map[string]RuntimeModel{}}
	if err := a.call(cfg.Socket, "runtime/base", routeUpdate{}, &c.Vendors); err != nil {
		return err
	}
	var prices map[string]struct {
		Ratio        float64
		Completion   *float64
		Capabilities []string
	}
	data, err := os.ReadFile("/etc/teetls/pricing.json")
	if err != nil || json.Unmarshal(data, &prices) != nil {
		return errInvalidRuntime
	}
	for channel, v := range cfg.Vendors {
		for alias, wire := range v.Models {
			p := prices[alias]
			c.Models[alias] = RuntimeModel{channel, wire, true, RuntimePrice{p.Ratio, p.Completion}, p.Capabilities}
		}
	}
	routes, err := c.RuntimeRoutes()
	if err != nil {
		return err
	}
	u := routeUpdate{Config: c}
	if err := a.call(cfg.Socket, "runtime/prepare", u, nil); err != nil {
		return err
	}
	if err := a.stage(cfg.Socket, u, "reset"); err != nil {
		return err
	}
	cfg.Vendors = routes
	cfg.revision, cfg.routeVersions = c.Version, nil
	a.current = c
	cfg.operator = a
	return nil
}

// Expose only fixed reason codes. Neither vendor inputs nor control errors
// are safe to echo to a caller.
func rejectEdit(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	lineJSON(w, map[string]string{"error": reason})
}

func (l *Line) manage(w http.ResponseWriter, r *http.Request) {
	a := l.operator
	if !authorized(r, a.token) {
		rejectEdit(w, 401, "unauthorized")
		return
	}
	if r.URL.Path == "/internal/config" {
		if r.Method != "GET" || r.URL.RawQuery != "" {
			rejectEdit(w, 405, "method_not_allowed")
			return
		}
		a.edits.Lock()
		defer a.edits.Unlock()
		w.Header().Set("ETag", `"`+a.current.Version+`"`)
		lineJSON(w, struct {
			RuntimeConfig
			CatalogDirty       bool                    `json:"catalog_repair_pending"`
			Unconfirmed        map[string]RuntimePrice `json:"unconfirmed_prices,omitempty"`
			UnverifiedBaseline map[string]bool         `json:"unverified_baseline,omitempty"`
		}{a.current, a.catalogDirty, a.unconfirmed, a.unverifiedBaseline})
		return
	}
	if r.Method != "PUT" && r.Method != "DELETE" {
		rejectEdit(w, 405, "method_not_allowed")
		return
	}
	dry := r.URL.RawQuery == "dry_run=true"
	if !dry && r.URL.RawQuery != "" {
		rejectEdit(w, 400, "invalid_query")
		return
	}
	raw, err := readBounded(r.Body, 64<<10)
	if err != nil || r.Method == "DELETE" && len(raw) != 0 {
		rejectEdit(w, 400, "invalid_request")
		return
	}
	a.edits.Lock()
	defer a.edits.Unlock()
	if r.Context().Err() != nil {
		return
	}
	if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") != `"`+a.current.Version+`"` {
		rejectEdit(w, 412, "version_mismatch")
		return
	}
	next := a.current.clone()
	next.Version = uuid.NewString()
	previous := l.snapshot().shell
	u := routeUpdate{Previous: previous.config.revision}
	op := ""
	alias := ""
	name, isVendor := strings.CutPrefix(r.URL.Path, "/internal/vendors/")
	if isVendor {
		if !validChannel(name) {
			rejectEdit(w, 400, "invalid_channel")
			return
		}
		old, exists := next.Vendors[name]
		if r.Method == "DELETE" {
			if !exists {
				rejectEdit(w, 404, "vendor_not_found")
				return
			}
			for _, m := range next.Models {
				if m.Channel == name {
					rejectEdit(w, 409, "vendor_has_models")
					return
				}
			}
			delete(next.Vendors, name)
		} else {
			var v vendorInput
			if !validEdit(raw, &v) || !v.valid() {
				rejectEdit(w, 400, "invalid_vendor")
				return
			}
			if v.Key != nil {
				if !validRuntimeKey(*v.Key) {
					rejectEdit(w, 422, "invalid_api_key_format")
					return
				}
				u.KeyChannel, u.Key = name, *v.Key
			} else if !exists || v.Identity != old.Identity || v.Origin != old.Origin || v.AuthType != old.AuthType {
				rejectEdit(w, 400, "api_key_required")
				return
			}
			next.Vendors[name] = v.RuntimeVendor
		}
	} else {
		alias = strings.TrimPrefix(r.URL.Path, "/internal/models/")
		if len(alias) > maxAliasBytes {
			rejectEdit(w, 400, "model_alias_too_long")
			return
		}
		old, exists := next.Models[alias]
		if r.Method == "DELETE" {
			if !exists {
				rejectEdit(w, 404, "model_not_found")
				return
			}
			if old.Enabled {
				rejectEdit(w, 409, "model_still_enabled")
				return
			}
			op = "apply"
			delete(next.Models, alias)
		} else {
			var m RuntimeModel
			if !validEdit(raw, &m) || !m.Pricing.valid() {
				rejectEdit(w, 400, "invalid_model_or_price")
				return
			}
			next.Models[alias] = m
			if !exists {
				op = "add"
			} else {
				_, uncertain := a.unconfirmed[alias]
				if !old.Pricing.equal(m.Pricing) || uncertain && sameMapping(old, m) && old.Enabled == m.Enabled {
					if !sameMapping(old, m) || old.Enabled != m.Enabled {
						rejectEdit(w, 409, "separate_price_update_required")
						return
					}
					if !dry && a.catalogDirty && !l.recoverCurrent() {
						rejectEdit(w, 503, "catalog_repair_pending")
						return
					}
					a.reprice(w, next, alias, dry)
					return
				}
				if !sameMapping(old, m) {
					op = "apply"
				}
			}
		}
	}
	vendors, err := next.RuntimeRoutes()
	if errors.Is(err, errMappingConflict) {
		rejectEdit(w, 400, "model_mapping_conflict")
		return
	}
	if err != nil {
		rejectEdit(w, 400, "invalid_model_configuration")
		return
	}
	cfg := *previous.config
	for _, id := range cfg.UniqueIdentities {
		for ch, v := range next.Vendors {
			if (ch == id) != (v.Identity == id) {
				rejectEdit(w, 400, "identity_mismatch")
				return
			}
		}
	}
	cfg.Vendors = vendors
	u.Config = next
	u.bindRoutes(&cfg, previous.config, a.current)
	catalog, err := lineCatalog(&cfg)
	if err != nil {
		rejectEdit(w, 400, "invalid_catalog")
		return
	}
	shell, err := NewShell(&cfg)
	if err != nil {
		rejectEdit(w, 503, "shell_unavailable")
		return
	}
	// Reuse the connection pool. The old snapshot remains usable until its
	// last in-flight request completes, with no list of retired generations.
	shell.client, shell.control = previous.client, previous.control
	if r.Context().Err() != nil {
		return
	}
	err = a.call(cfg.Socket, "runtime/prepare", u, nil)
	if err == nil {
		if dry {
			err = a.call(cfg.Socket, "runtime/abort", routeUpdate{Config: RuntimeConfig{Version: next.Version}}, nil)
		} else {
			if r.Context().Err() != nil {
				_ = a.call(cfg.Socket, "runtime/abort", routeUpdate{Config: RuntimeConfig{Version: next.Version}}, nil)
				return
			}
			err = a.stage(cfg.Socket, u, op)
		}
	}
	if err != nil {
		status, reason := 503, "route_update_unconfirmed"
		switch {
		case errors.Is(err, errRegistryUnavailable):
			reason = "registry_unavailable"
		case errors.Is(err, errCatalogUpdate):
			reason = "catalog_update_failed"
		case errors.Is(err, errInvalidRuntime):
			status, reason = 422, "route_not_admitted"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		lineJSON(w, map[string]any{"error": reason, "catalog_repair_pending": a.catalogDirty})
		return
	}
	if _, exists := next.Models[alias]; !dry && !exists {
		delete(a.unconfirmed, alias)
		delete(a.unverifiedBaseline, alias)
	}
	if !dry {
		a.live.Store(&lineSnapshot{shell, catalog})
		a.current = next
		log.Printf("TeeTLS runtime mutation version=%s method=%s vendor=%t", next.Version, r.Method, isVendor)
	}
	w.Header().Set("ETag", `"`+a.current.Version+`"`)
	lineJSON(w, map[string]any{"version": a.current.Version, "dry_run": dry})
}

// Repair only the catalog for a confirmed live revision. A lost commit
// acknowledgement must never cause an old mapping to overwrite a newer one.
// The caller holds edits. No Shell or Egress state is replaced here.
func (l *Line) recoverCurrent() bool {
	a := l.operator
	var revision string
	return a.call(l.shell.config.Socket, "runtime/status", routeUpdate{}, &revision) == nil &&
		revision == l.snapshot().shell.config.revision && a.repairCatalog() == nil
}

// Egress keeps runtime credentials only in memory. If it was independently
// restarted, let Compose restart Shell and restore the measured baseline.
// An unreachable socket alone is not evidence that credentials were lost.
func (l *Line) WatchRuntime(ctx context.Context, stop context.CancelFunc) {
	a := l.operator
	if a == nil {
		return
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if l.runtimeLost() {
				log.Print("TeeTLS route generation lost, restarting Shell")
				stop()
				return
			}
		}
	}
}

// Skip a tick during an edit. A transport failure is not a lost generation.
func (l *Line) runtimeLost() bool {
	a := l.operator
	if !a.edits.TryLock() {
		return false
	}
	defer a.edits.Unlock()
	var revision string
	if a.call(l.shell.config.Socket, "runtime/status", routeUpdate{}, &revision) != nil {
		return false
	}
	if revision != l.snapshot().shell.config.revision {
		return true
	}
	if a.catalogDirty && a.repairsLeft > 0 {
		a.repairsLeft--
		_ = a.repairCatalog()
	}
	return false
}
