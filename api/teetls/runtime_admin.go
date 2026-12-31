package teetls

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
	"github.com/google/uuid"
)

const AdminEnv = "TEETLS_ADMIN_TOKEN"
const managedPricingPath = "/etc/teetls/pricing.json"
const configureSocket = "/tokens/configure.sock"

type controlCall func(string, string, any, any) error

func (cfg *Config) socketCall(socket, path string, body, out any) error {
	timeout := cfg.controlTimeout()
	if path == "runtime/status" {
		timeout = 3 * time.Second
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	cl := http.Client{Transport: tr, Timeout: timeout, CheckRedirect: noRedirect}
	resp, err := cl.Post("http://control/"+path, "application/json", bytes.NewReader(data))
	if err != nil {
		return errors.New("control unavailable")
	}
	defer resp.Body.Close()
	if path == "runtime/registry" && resp.StatusCode == 409 {
		return allowlist.ErrBehind
	}
	if path == "runtime/registry" && resp.StatusCode == 503 {
		return errRegistryUnavailable
	}
	if (path == "runtime/reset" || path == "runtime/key") && resp.StatusCode == 412 {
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

type channelGrant struct {
	allowlist.Stamp
	Allowed bool `json:"allowed"`
}

type channelAccess map[string]channelGrant

type runtimeAdmin struct {
	live               atomic.Pointer[lineSnapshot]
	token              string
	current            RuntimeConfig
	call               controlCall
	edits              sync.Mutex // Serialize admin requests separately from in-flight inference.
	registryMu         sync.Mutex // Never held for inference or New API calls.
	grants             map[string]allowlist.Vendor
	height             uint64
	access             atomic.Pointer[channelAccess]
	unconfirmed        map[string]*pendingPrice
	unverifiedBaseline map[string]bool // Baseline has never passed public price verification.
}

// RelayUpdate contains no credentials. Only a newly provisioned alias needs initial prices.
type RelayUpdate struct {
	RuntimeConfig
	NewAlias string `json:"new_alias,omitempty"`
}

// Only startup resets the private relay. Live additions never delete resources.
func (a *runtimeAdmin) resetCatalog(c RuntimeConfig) error {
	var confirmed map[string]bool
	if err := a.call(configureSocket, "reset", RelayUpdate{RuntimeConfig: c}, &confirmed); err != nil {
		return err
	}
	a.unverifiedBaseline = make(map[string]bool)
	for name := range c.Models {
		if !confirmed[name] {
			a.unverifiedBaseline[name] = true
			log.Printf("TeeTLS baseline price unconfirmed model=%q", name)
		}
	}
	return nil
}

func (a *runtimeAdmin) registry(cfg *Config, grants map[string]allowlist.Vendor, refresh bool) (allowlist.Snapshot, error) {
	var s allowlist.Snapshot
	q := registryQuery{Session: cfg.revision, Floor: a.height, Vendors: grants, Refresh: refresh}
	if err := a.call(cfg.Socket, "runtime/registry", q, &s); err != nil {
		return s, err
	}
	if s.Height < a.height || !s.Fresh(time.Now()) || len(s.Allowed) != len(grants) {
		return s, errRegistryUnavailable
	}
	for name := range grants {
		if _, ok := s.Allowed[name]; !ok {
			return s, errRegistryUnavailable
		}
	}
	// Remember a verified height even if admission is denied, only simulated,
	// or followed by a failed credential write.
	a.height = s.Height
	return s, nil
}

// Use the same read for all channels on a timer. A lagging node cannot
// override a verified block. An outage on a management preflight is local.
func (a *runtimeAdmin) refresh(cfg *Config) {
	a.registryMu.Lock()
	defer a.registryMu.Unlock()
	s, err := a.registry(cfg, a.grants, true)
	if err != nil {
		expired := 0
		now := time.Now()
		for _, g := range a.grantSnapshot() {
			if !g.Fresh(now) {
				expired++
			}
		}
		log.Printf("TeeTLS registry refresh failed height=%d expired_channels=%d", a.height, expired)
		return
	}
	a.publishGrants(s, false)
	logRegistry(s.Stamp)
}

func (a *runtimeAdmin) admit(cfg *Config, u credentialUpdate, dry bool) error {
	a.registryMu.Lock()
	defer a.registryMu.Unlock()
	v := allowlist.Vendor{Identity: u.Vendor.Identity, Origin: u.Vendor.Origin}
	s, err := a.registry(cfg, map[string]allowlist.Vendor{u.Channel: v}, false)
	if err != nil {
		return errRegistryUnavailable
	}
	if !s.Allowed[u.Channel] {
		return errInvalidRuntime
	}
	if dry {
		return nil
	}
	// A lost refresh reply can leave Egress blocked even if Shell still
	// considers the channel authorized. Confirm every admission before publish.
	u.Height = s.Height
	if err := a.call(cfg.Socket, "runtime/key", u, nil); err != nil {
		return err
	}
	if a.grants == nil {
		a.grants = map[string]allowlist.Vendor{}
	}
	a.grants[u.Channel] = v
	a.publishGrants(s, true)
	return nil
}

func sameMapping(a, b RuntimeModel) bool {
	return a.Channel == b.Channel && a.Upstream == b.Upstream && slices.Equal(a.Capabilities, b.Capabilities)
}

// Runtime edits clone the model map before changing it. Pending prices are
// updated in place under edits, so take a copy for lock-free catalog reads.
func (l *Line) publishCatalog(shell *Shell, catalog map[string]lineRoute) {
	a := l.operator
	a.live.Store(&lineSnapshot{
		shell: shell, catalog: catalog, models: a.current.Models,
		pending: maps.Clone(a.unconfirmed), unverified: maps.Clone(a.unverifiedBaseline),
	})
}

// A price never changes the proof route. Keep its administrative ETag
// independent of the Egress revision and never wait on a stream to change it.
func (l *Line) reprice(w http.ResponseWriter, next RuntimeConfig, alias string, dry, confirm bool) {
	a := l.operator
	m := next.Models[alias]
	old := a.current.Models[alias].Pricing
	prior := a.unconfirmed[alias]
	removed := priceRemovals(old, m.Pricing, prior)
	if dry || len(removed) > 0 && !confirm {
		from, _ := old.Tariff(m.Capabilities)
		to, _ := m.Pricing.Tariff(m.Capabilities)
		preview := map[string]any{"version": a.current.Version, "dry_run": dry, "old_tags": from.Tags, "new_tags": to.Tags, "removed_fields": removed}
		w.Header().Set("ETag", `"`+a.current.Version+`"`)
		if !dry {
			preview["error"] = "price_removal_confirmation_required"
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(409)
		}
		lineJSON(w, preview)
		return
	}
	live := l.snapshot()
	one := RuntimeConfig{Models: map[string]RuntimeModel{alias: m}, Vendors: map[string]RuntimeVendor{m.Channel: next.Vendors[m.Channel]}}
	err := a.call(configureSocket, "price", one, nil)
	oldJSON, _ := json.Marshal(old)
	newJSON, _ := json.Marshal(m.Pricing)
	log.Printf("TeeTLS price model=%q previous_configured=%s previous_verified=%t requested=%s confirmed=%t version=%s", alias, oldJSON, !a.unverifiedBaseline[alias], newJSON, err == nil, next.Version)
	if err != nil {
		if a.unconfirmed == nil {
			a.unconfirmed = make(map[string]*pendingPrice)
		}
		target := &pendingPrice{RuntimePrice: m.Pricing, removed: removed}
		if prior != nil {
			target.observed.Store(prior.observed.Load())
		}
		a.unconfirmed[alias] = target
		a.current.Version = next.Version
		l.publishCatalog(live.shell, live.catalog)
		w.Header().Set("ETag", `"`+next.Version+`"`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		lineJSON(w, map[string]string{"error": "price_unconfirmed", "version": next.Version})
		return
	}
	delete(a.unconfirmed, alias)
	delete(a.unverifiedBaseline, alias)
	a.current = next
	l.publishCatalog(live.shell, live.catalog)
	w.Header().Set("ETag", `"`+a.current.Version+`"`)
	lineJSON(w, map[string]any{"version": a.current.Version, "dry_run": dry})
}

func (c *RuntimeConfig) loadBaseline(cfg *Config, path string) error {
	prices, err := ReadPricing(path)
	if err != nil {
		return err
	}
	c.Models = make(map[string]RuntimeModel)
	for channel, v := range cfg.Vendors {
		for alias, wire := range v.Models {
			p, ok := prices[alias]
			if !ok {
				return fmt.Errorf("%w: missing pricing for %q", errInvalidRuntime, alias)
			}
			if cfg.ChatModels == nil && !p.Configured() {
				continue // Legacy flat and non-chat prices remain relay-owned.
			}
			if p.Ratio == nil {
				return fmt.Errorf("%w: missing ratio for %q", errInvalidRuntime, alias)
			}
			slices.Sort(p.Capabilities)
			price := RuntimePrice{ChatPricing: p.ChatPricing, Ratio: *p.Ratio, Completion: p.Completion}
			m := RuntimeModel{channel, wire, true, price, p.Capabilities}
			if _, err := price.Tariff(m.Capabilities); err != nil {
				return fmt.Errorf("%w: invalid tariff for %q: %w", errInvalidRuntime, alias, err)
			}
			if price.Completion == nil || !ValidChatPrice(price.Ratio, *price.Completion) {
				return fmt.Errorf("%w: invalid token price for %q", errInvalidRuntime, alias)
			}
			c.Models[alias] = m
		}
	}
	return nil
}

// BootRuntime runs before Shell reads the internal tokens. A new Shell always
// discards runtime edits, including any left in the relay's database.
func BootRuntime(cfg *Config) error {
	token := os.Getenv(AdminEnv)
	if os.Getenv("TEETLS_RUNTIME") != "1" {
		return nil
	}
	if len(token) < 32 || strings.TrimSpace(token) != token || cfg.ChatModels == nil || cfg.Line == nil || cfg.VendorRegistry == nil {
		return errors.New("runtime requires managed chat, vendor registry and independent admin token")
	}
	a := &runtimeAdmin{token: token, call: cfg.socketCall}
	c := RuntimeConfig{Version: uuid.NewString()}
	if err := a.call(cfg.Socket, "runtime/base", credentialUpdate{}, &c.Vendors); err != nil {
		return err
	}
	if err := c.loadBaseline(cfg, managedPricingPath); err != nil {
		return fmt.Errorf("load runtime baseline: %w", err)
	}
	routes, err := c.RuntimeRoutes()
	if err != nil {
		return err
	}
	cfg.revision = c.Version
	a.grants = c.grants()
	s, err := a.registry(cfg, a.grants, false)
	if err != nil {
		return err
	}
	for name := range a.grants {
		if !s.Allowed[name] {
			return errInvalidRuntime
		}
	}
	a.publishGrants(s, false)
	logRegistry(s.Stamp)
	if err := a.call(cfg.Socket, "runtime/reset", credentialUpdate{Session: cfg.revision, Base: c.Vendors, Height: s.Height}, nil); err != nil {
		return err
	}
	if err := a.resetCatalog(c); err != nil {
		return err
	}
	cfg.Vendors = routes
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
	// Vendor edits can make two sequential calls (registry and key).
	// Only authenticated management requests override the inference deadline.
	budget := 2*l.shell.config.controlTimeout() + time.Minute
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(budget))
	if r.URL.Path == "/internal/config" {
		if r.Method != "GET" || r.URL.RawQuery != "" {
			rejectEdit(w, 405, "method_not_allowed")
			return
		}
		a.edits.Lock()
		defer a.edits.Unlock()
		w.Header().Set("ETag", `"`+a.current.Version+`"`)
		grants := a.grantSnapshot()
		lineJSON(w, struct {
			RuntimeConfig
			Registry           channelAccess           `json:"registry,omitempty"`
			Authorized         map[string]bool         `json:"authorized"`
			Unconfirmed        map[string]RuntimePrice `json:"unconfirmed_prices,omitempty"`
			UnverifiedBaseline map[string]bool         `json:"unverified_baseline,omitempty"`
		}{a.current, grants, grants.authorized(), a.pendingPrices(), a.unverifiedBaseline})
		return
	}
	if r.Method != "PUT" {
		rejectEdit(w, 405, "method_not_allowed")
		return
	}
	dry := r.URL.RawQuery == "dry_run=true"
	confirm := r.URL.RawQuery == "confirm_price_removal=true" && strings.HasPrefix(r.URL.Path, "/internal/models/")
	if !dry && !confirm && r.URL.RawQuery != "" {
		rejectEdit(w, 400, "invalid_query")
		return
	}
	raw, err := readBounded(r.Body, 64<<10)
	if err != nil {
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
	var grant *credentialUpdate
	var add bool
	alias := ""
	name, isVendor := strings.CutPrefix(r.URL.Path, "/internal/vendors/")
	if isVendor {
		var v vendorInput
		if !validChannel(name) || !validEdit(raw, &v) || !v.valid() {
			rejectEdit(w, 400, "invalid_vendor")
			return
		}
		old, exists := next.Vendors[name]
		if exists && (v.Identity != old.Identity || v.Origin != old.Origin || v.AuthType != old.AuthType) {
			rejectEdit(w, 409, "immutable_vendor")
			return
		}
		if !exists && v.Key == nil {
			rejectEdit(w, 400, "api_key_required")
			return
		}
		if v.Key != nil && !validRuntimeKey(*v.Key) {
			rejectEdit(w, 422, "invalid_api_key_format")
			return
		}
		if exists && v.Key != nil && old.Enabled != v.Enabled {
			rejectEdit(w, 409, "separate_key_update_required")
			return
		}
		if v.Key != nil || !old.Enabled && v.Enabled {
			grant = &credentialUpdate{Session: previous.config.revision, Channel: name, Vendor: v.RuntimeVendor}
			if v.Key != nil {
				grant.Key = *v.Key
			}
		}
		next.Vendors[name] = v.RuntimeVendor
	} else {
		alias = strings.TrimPrefix(r.URL.Path, "/internal/models/")
		if len(alias) > maxAliasBytes {
			rejectEdit(w, 400, "model_alias_too_long")
			return
		}
		old, exists := next.Models[alias]
		var m RuntimeModel
		if !validEdit(raw, &m) || !m.validPrice() {
			rejectEdit(w, 400, "invalid_model_or_price")
			return
		}
		slices.Sort(m.Capabilities)
		next.Models[alias] = m
		add = !exists
		if exists {
			if !sameMapping(old, m) {
				rejectEdit(w, 409, "immutable_model")
				return
			}
			uncertain := a.unconfirmed[alias] != nil || a.unverifiedBaseline[alias]
			if !old.Pricing.Equal(m.Pricing) || uncertain && old.Enabled == m.Enabled {
				if old.Enabled != m.Enabled {
					rejectEdit(w, 409, "separate_price_update_required")
					return
				}
				l.reprice(w, next, alias, dry, confirm)
				return
			}
		}
	}
	if confirm {
		rejectEdit(w, 400, "invalid_query")
		return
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
	if grant != nil {
		err = a.admit(&cfg, *grant, dry)
		if err != nil {
			switch {
			case errors.Is(err, errRegistryUnavailable):
				rejectEdit(w, 503, "registry_unavailable")
			case errors.Is(err, errInvalidRuntime):
				rejectEdit(w, 422, "route_not_admitted")
			default:
				if !dry {
					a.current.Version = next.Version
					w.Header().Set("ETag", "\""+next.Version+"\"")
				}
				rejectEdit(w, 503, "key_update_unconfirmed")
			}
			return
		}
	}
	if !isVendor {
		m := next.Models[alias]
		if next.active(m) {
			g := a.grantSnapshot()[m.Channel]
			if !g.Fresh(time.Now()) {
				rejectEdit(w, 503, "registry_unavailable")
				return
			}
			if !g.Allowed {
				rejectEdit(w, 422, "route_not_admitted")
				return
			}
		}
		if add && !dry {
			if err := a.call(configureSocket, "add", RelayUpdate{RuntimeConfig: next, NewAlias: alias}, nil); err != nil {
				rejectEdit(w, 503, "catalog_update_failed")
				return
			}
		}
	}
	if !dry {
		a.current = next
		l.publishCatalog(shell, catalog)
		log.Printf("TeeTLS runtime mutation version=%s method=%s vendor=%t", next.Version, r.Method, isVendor)
	}
	w.Header().Set("ETag", `"`+a.current.Version+`"`)
	lineJSON(w, map[string]any{"version": a.current.Version, "dry_run": dry})
}

// Writers hold registryMu after startup. A single-channel admission must
// not renew the authorization of any other destination.
func (a *runtimeAdmin) publishGrants(s allowlist.Snapshot, partial bool) {
	next := make(channelAccess, len(s.Allowed))
	if partial {
		maps.Copy(next, a.grantSnapshot())
	}
	for channel, allowed := range s.Allowed {
		next[channel] = channelGrant{Stamp: s.Stamp, Allowed: allowed}
	}
	a.access.Store(&next)
}

func (a *runtimeAdmin) grantSnapshot() channelAccess {
	if s := a.access.Load(); s != nil {
		return *s
	}
	return nil
}

func (grants channelAccess) authorized() map[string]bool {
	now := time.Now()
	result := make(map[string]bool, len(grants))
	for name, g := range grants {
		result[name] = g.Allowed && g.Fresh(now)
	}
	return result
}

// Only an actual Egress restart loses the in-memory keys. Ordinary edits,
// rejected writes and lost control replies never change the session.
func (l *Line) WatchRuntime(ctx context.Context, stop context.CancelFunc) {
	a := l.operator
	if a == nil {
		return
	}
	cfg := l.shell.config
	// A slow registry RPC (or pending vendor admission) must not delay
	// detection of an Egress restart. Only one scheduled read runs at a time.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		refresh := time.NewTicker(cfg.VendorRegistry.Interval())
		defer refresh.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-refresh.C:
				a.refresh(cfg)
			}
		}
	}()
	status := time.NewTicker(5 * time.Second)
	defer status.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-status.C:
			if l.runtimeLost() {
				log.Print("TeeTLS credential session lost, restarting Shell")
				stop()
				return
			}
		}
	}
}

func (l *Line) runtimeLost() bool {
	var session string
	cfg := l.shell.config
	return l.operator.call(cfg.Socket, "runtime/status", credentialUpdate{}, &session) == nil && session != cfg.revision
}
