package teetls

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
)

// Only Shell can reach the control socket. A session lasts until restart, not
// until the next edit. No model directory or pricing is sent to Egress.
type credentialUpdate struct {
	Session, Channel, Key string
	Height                uint64
	Vendor                RuntimeVendor
	Base                  map[string]RuntimeVendor `json:",omitempty"`
}

type registryQuery struct {
	Session string
	Floor   uint64
	Vendors map[string]allowlist.Vendor
	Refresh bool
}

type destination struct {
	vendor  Vendor
	key     string
	blocked bool
	stamp   allowlist.Stamp
}

type destinations struct {
	mu      sync.RWMutex
	session string
	entries map[string]destination
	// A credential write may use only the matching Egress-side preflight.
	pending   registryQuery
	admission allowlist.Snapshot
}

func validRuntimeKey(key string) bool {
	return len(key) >= 16 && len(key) <= 8192 && strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

func (d *destinations) admitted(name string, v RuntimeVendor) bool {
	return d.admission.Allowed[name] && d.pending.Vendors[name] == (allowlist.Vendor{Identity: v.Identity, Origin: v.Origin})
}

func (d *destinations) set(u credentialUpdate, stamp allowlist.Stamp) bool {
	v := u.Vendor
	if !validChannel(u.Channel) || !v.valid() || !validRuntimeKey(u.Key) {
		return false
	}
	if old, ok := d.entries[u.Channel]; ok {
		if old.vendor.identity != v.Identity || old.vendor.Origin != v.Origin || old.vendor.Auth.Type != v.AuthType {
			return false
		}
	} else if len(d.entries) >= 100 {
		return false
	}
	auth := &UpstreamAuth{Type: v.AuthType, KeyEnv: "TEETLS_UPSTREAM_" + strings.ToUpper(strings.ReplaceAll(u.Channel, "-", "_")) + "_KEY"}
	d.entries[u.Channel] = destination{vendor: Vendor{identity: v.Identity, Origin: v.Origin, Auth: auth, AllowConversion: true,
		Operations: map[string]string{chatOperation: chatOperation}}, key: u.Key, stamp: stamp}
	return true
}

func (d *destinations) lookup(name, session string) (destination, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	dest, ok := d.entries[name]
	return dest, ok && session != "" && session == d.session && !dest.blocked && dest.stamp.Fresh(time.Now())
}

func (e *Egress) runtimeMux(ctx context.Context, mux *http.ServeMux) {
	d := &destinations{}
	e.runtime = d
	mux.HandleFunc("POST /runtime/{action}", func(w http.ResponseWriter, r *http.Request) {
		raw, err := readBounded(r.Body, 1<<20)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		if r.PathValue("action") == "registry" {
			var q registryQuery
			if !strictRuntime(raw, &q) || len(q.Vendors) > 100 || e.config.VendorRegistry == nil {
				w.WriteHeader(400)
				return
			}
			// Shell has no internet route. Only this fixed contract and its
			// measured RPCs are reachable here, never caller-supplied URLs.
			reader, err := allowlist.New(*e.config.VendorRegistry, q.Vendors)
			if err != nil {
				w.WriteHeader(503)
				return
			}
			s, err := reader.Read(ctx, max(q.Floor, e.registryHeight.Load()))
			if err != nil {
				if errors.Is(err, allowlist.ErrBehind) {
					w.WriteHeader(409)
				} else {
					w.WriteHeader(503)
				}
				return
			}
			// Record every verified height before replying. A lost reply or a Shell
			// restart cannot let an older RPC undo an observed revocation.
			d.mu.Lock()
			if s.Height < e.registryHeight.Load() {
				d.mu.Unlock()
				w.WriteHeader(409)
				return
			}
			e.registryHeight.Store(s.Height)
			if q.Refresh {
				for name, grant := range q.Vendors {
					// A refresh in flight across a Shell restart can still
					// revoke the same destination, but cannot re-enable it.
					if q.Session != d.session && s.Allowed[name] {
						continue
					}
					if dest, ok := d.entries[name]; ok && dest.vendor.Origin == grant.Origin && dest.vendor.identity == grant.Identity {
						dest.blocked = !s.Allowed[name]
						dest.stamp = s.Stamp
						d.entries[name] = dest
					}
				}
			} else {
				d.pending, d.admission = q, s
			}
			d.mu.Unlock()
			lineJSON(w, s)
			return
		}
		var u credentialUpdate
		if !strictRuntime(raw, &u) {
			w.WriteHeader(400)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		action := r.PathValue("action")
		// Admission and the credential write are separate socket calls.
		// Compare under the same lock as refresh before replacing any entry.
		if (action == "reset" || action == "key") && (u.Height != e.registryHeight.Load() ||
			u.Height != d.admission.Height || u.Session != d.pending.Session || !d.admission.Fresh(time.Now())) {
			w.WriteHeader(412)
			return
		}
		switch action {
		case "status":
			lineJSON(w, d.session)
			return
		case "base":
			vendors := map[string]RuntimeVendor{}
			for name, g := range e.config.runtimeGrants {
				vendors[name] = RuntimeVendor{g.identity, g.origin, g.auth.Type, true}
			}
			lineJSON(w, vendors)
			return
		case "reset":
			if u.Session == "" || len(u.Base) != len(e.config.runtimeGrants) {
				w.WriteHeader(400)
				return
			}
			base := destinations{entries: map[string]destination{}}
			for name, g := range e.config.runtimeGrants {
				def := RuntimeVendor{g.identity, g.origin, g.auth.Type, true}
				if !d.admitted(name, def) {
					w.WriteHeader(412)
					return
				}
				if u.Base[name] != def || !base.set(credentialUpdate{Channel: name, Vendor: def, Key: os.Getenv(g.auth.KeyEnv)}, d.admission.Stamp) {
					w.WriteHeader(422)
					return
				}
			}
			d.session, d.entries = u.Session, base.entries
		case "key":
			if u.Session == "" || u.Session != d.session {
				w.WriteHeader(409)
				return
			}
			// Re-authorizing a blocked channel can reuse its existing secret.
			if u.Key == "" {
				u.Key = d.entries[u.Channel].key
			}
			if !d.admitted(u.Channel, u.Vendor) {
				w.WriteHeader(412)
				return
			}
			if !d.set(u, d.admission.Stamp) {
				w.WriteHeader(422)
				return
			}
		default:
			w.WriteHeader(404)
			return
		}
		d.pending, d.admission = registryQuery{}, allowlist.Snapshot{}
		w.WriteHeader(204)
	})
}
