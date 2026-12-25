package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
)

// Only the isolated Configure process holds New API management credentials.
// Commands arrive on the read-only token mount of Shell, never a TCP port.
func serveRuntime() error {
	const path = "/tokens/configure.sock"
	if os.Getenv("NEWAPI_URL") != "http://new-api:3000" {
		return errors.New("invalid New API URL")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer l.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	srv := http.Server{Handler: runtimeHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second}
	return srv.Serve(l)
}

func runtimeHandler() http.Handler {
	var mu sync.Mutex
	a := newAdmin(os.Getenv("NEWAPI_URL"))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "POST" || (r.URL.Path != "/reset" && r.URL.Path != "/apply" && r.URL.Path != "/price") {
			w.WriteHeader(404)
			return
		}
		if err := r.Context().Err(); err != nil {
			w.WriteHeader(503)
			return
		}
		var input teetls.RelayUpdate
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		if _, err := input.RuntimeRoutes(); err != nil {
			w.WriteHeader(422)
			return
		}
		var confirmed bool
		if err := a.applyRuntime(input, r.URL.Path, &confirmed); err != nil {
			log.Printf("TeeTLS catalog update refused: %v", err)
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/reset" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(confirmed)
			return
		}
		w.WriteHeader(204)
	})
}

func (a *adminClient) applyRuntime(input teetls.RelayUpdate, op string, confirmed *bool) error {
	reset := op == "/reset"
	if reset {
		if _, err := readPlan(os.Getenv(teetls.ConfigEnv), "/etc/teetls", true); err != nil {
			return errors.New("invalid baseline pricing or capabilities")
		}
	}
	cfg, err := teetls.CheckProfile(os.Getenv(teetls.ConfigEnv))
	if err != nil || cfg.ChatModels == nil {
		return errors.New("expected managed chat profile")
	}
	cfg.Vendors, err = input.RelayRoutes()
	if err != nil {
		return err
	}
	models := map[string]modelPlan{}
	for _, v := range cfg.Vendors {
		for alias := range v.Models {
			m := input.Models[alias]
			models[alias] = modelPlan{Ratio: &m.Pricing.Ratio, Completion: m.Pricing.Completion, Capabilities: m.Capabilities}
		}
	}
	p, err := buildPlan(cfg, models)
	if err != nil {
		return err
	}

	password, err := credentials.Read("/admin/root")
	if err != nil {
		return err
	}
	if err = a.ensureSession(password); err != nil {
		return err
	}
	if op == "/price" {
		if len(p.Metadata) != 1 {
			return errors.New("expected one price")
		}
		return a.updatePrice(p)
	}
	if !reset {
		// Do not rewrite an unrelated or unconfirmed price during a catalog edit.
		for _, key := range []string{"ModelRatio", "ModelPrice", "CompletionRatio"} {
			for alias := range p.Options[key] {
				if alias != input.NewAlias {
					delete(p.Options[key], alias)
				}
			}
		}
	}
	if err = a.reconcile(p, reset, input.NewAlias); err != nil {
		return err
	}
	if !reset {
		return nil
	}
	token, err := a.lineToken("teetls")
	if err != nil {
		return err
	}
	if err = a.readToken(password, "/tokens/NEWAPI_READ_TOKEN"); err != nil {
		return err
	}
	if err = credentials.Write("/tokens/NEWAPI_LINE_TOKEN", token); err != nil {
		return err
	}
	// The options and catalog have already been verified. A stale public cache
	// must not prevent Shell from serving the measured baseline.
	*confirmed = a.verifyPrices(p) == nil
	return nil
}

// Reconcile only the dedicated chat relay. Do not truncate the database,
// rotate the line token or touch usage logs when a channel disappears.
func (a *adminClient) reconcile(p *plan, reset bool, added string) error {
	var channels struct {
		Total int
		Items []channel
	}
	if err := a.call("GET", "channel/?p=1&page_size=100", nil, &channels); err != nil {
		return err
	}
	if len(channels.Items) != channels.Total {
		return errors.New("incomplete channel list")
	}
	var meta struct {
		Total int
		Items []struct {
			ID              int
			Name            string `json:"model_name"`
			Tags, Endpoints string
			Status          int
		}
	}
	if err := a.call("GET", "models/?p=1&page_size=100", nil, &meta); err != nil {
		return err
	}
	if len(meta.Items) != meta.Total {
		return errors.New("incomplete metadata")
	}
	missing := maps.Clone(p.Channels)
	for _, c := range channels.Items {
		delete(missing, c.Name)
		if c.ID <= 0 || !strings.HasPrefix(c.Name, "line-") || c.Group != "teetls" || c.Type != 1 || c.URL != "http://egress:8080/"+strings.TrimPrefix(c.Name, "line-") {
			return errors.New("unexpected existing channel")
		}
	}
	for _, m := range meta.Items {
		if m.ID <= 0 || !strings.Contains(m.Name, "@") {
			return errors.New("unexpected existing model")
		}
	}
	if reset || added != "" {
		if err := ensureOptions(p); err != nil {
			return err
		}
	}
	// When moving an alias to an empty channel, create the destination
	// before touching the source. A reset can replace the entire catalog,
	// so defer its creates until retired channels free up the page limit.
	if !reset {
		for _, want := range missing {
			if err := a.createChannel(want); err != nil {
				return err
			}
		}
	}
	// rc.45 requires status to be absent on PUT. Keep existing channel IDs
	// and credentials intact, including when clearing the last mapping.
	for _, c := range channels.Items {
		want, keep := p.Channels[c.Name]
		if !keep || (c.Models == want.Models && sameJSON(c.Mapping, want.Mapping)) {
			continue
		}
		want.ID, want.Status = c.ID, 0
		if err := a.call("PUT", "channel/", want, nil); err != nil {
			return err
		}
	}
	for _, c := range channels.Items {
		if _, keep := p.Channels[c.Name]; !keep {
			if err := a.call("DELETE", fmt.Sprintf("channel/%d", c.ID), nil, nil); err != nil {
				return err
			}
		}
	}
	if err := a.catalogChannels(p, reset); err != nil {
		return err
	}
	for _, m := range meta.Items {
		if _, ok := p.Metadata[m.Name]; !ok {
			if err := a.call("DELETE", fmt.Sprintf("models/%d", m.ID), nil, nil); err != nil {
				return err
			}
		}
	}

	for _, m := range meta.Items {
		target, ok := p.Metadata[m.Name]
		if !ok {
			continue
		}
		if m.Tags != target.Tags || !sameJSON(m.Endpoints, target.Endpoints) || m.Status != 1 {
			body := object{"id": m.ID, "model_name": m.Name, "status": 1, "sync_official": 0, "endpoints": target.Endpoints, "tags": target.Tags}
			if err := a.call("PUT", "models/", body, nil); err != nil {
				return err
			}
		}
	}
	if err := a.catalogModels(p, true); err != nil {
		return err
	}
	if err := a.catalog(p, false); err != nil {
		return err
	}
	if !reset && added != "" {
		return a.verifyPrices(&plan{Options: p.Options, Metadata: map[string]modelMetadata{added: p.Metadata[added]}})
	}
	return nil
}

// Update just one alias in New API's shared option maps. A partial write
// must be reported to the operator, never compensated with a stale snapshot.
func (a *adminClient) updatePrice(p *plan) error {
	if err := syncOptions(&plan{Options: map[string]object{"ModelRatio": p.Options["ModelRatio"], "CompletionRatio": p.Options["CompletionRatio"]}}, false); err != nil {
		return err
	}
	return a.verifyPrices(p)
}
