package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return newAdmin(os.Getenv("NEWAPI_URL")).serve(ctx, l)
}

// Drain before touching the session. Leave time for logout within Docker's
// default stop grace period. A forced exit cannot guarantee cleanup.
func (a *adminClient) serve(ctx context.Context, l net.Listener) error {
	srv := http.Server{Handler: a.runtimeHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(deadline); err != nil {
		return err
	}
	if a.token == "" {
		return nil
	}
	a.http.Timeout = 2 * time.Second
	if time.Now().Unix() >= a.expiresAt {
		// Refresh the existing cookie only. Never create a new login on shutdown.
		if err := a.authenticate("user/auth/refresh", object{}); err != nil {
			return err
		}
	}
	return a.call("POST", "user/auth/logout", object{}, nil)
}

func (a *adminClient) runtimeHandler() http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "POST" || (r.URL.Path != "/reset" && r.URL.Path != "/add" && r.URL.Path != "/price") {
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
		var confirmed map[string]bool
		if err := a.applyRuntime(r.Context(), input, r.URL.Path, &confirmed); err != nil {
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

func runtimePlan(input teetls.RelayUpdate, op string) (*plan, error) {
	cfg, err := teetls.CheckProfile(os.Getenv(teetls.ConfigEnv))
	if err != nil || cfg.ChatModels == nil {
		return nil, errors.New("expected managed chat profile")
	}
	cfg.Vendors, err = input.RelayRoutes()
	if err != nil {
		return nil, err
	}
	models := map[string]modelPlan{}
	for _, v := range cfg.Vendors {
		for alias := range v.Models {
			m := input.Models[alias]
			models[alias] = modelPlan{ChatPricing: m.Pricing.ChatPricing, Ratio: &m.Pricing.Ratio, Completion: m.Pricing.Completion, Capabilities: m.Capabilities}
		}
	}
	p, err := buildPlan(cfg, models)
	if err != nil {
		return nil, err
	}

	if op == "/price" {
		if len(p.Metadata) != 1 {
			return nil, errors.New("expected one price")
		}
		return p, nil
	}
	if op != "/reset" {
		m, ok := input.Models[input.NewAlias]
		if !ok || op != "/add" {
			return nil, errors.New("expected a single new alias")
		}
		// Restrict runtime writes to one channel, one alias and its prices.
		name := "line-" + m.Channel
		p.Channels = map[string]channel{name: p.Channels[name]}
		p.Metadata = map[string]modelMetadata{input.NewAlias: p.Metadata[input.NewAlias]}
		p.adding = input.NewAlias
		opts := make(map[string]object)
		for _, key := range []string{"ModelRatio", "CompletionRatio", "ModelPrice", "CacheRatio", "CreateCacheRatio"} {
			opts[key] = object{input.NewAlias: p.Options[key][input.NewAlias]}
		}
		p.Options = opts
	}
	return p, nil
}

func (a *adminClient) applyRuntime(ctx context.Context, input teetls.RelayUpdate, op string, confirmed *map[string]bool) error {
	reset := op == "/reset"
	if reset {
		if _, err := readPlan(os.Getenv(teetls.ConfigEnv), filepath.Join(a.rootDir, "etc/teetls"), true); err != nil {
			return fmt.Errorf("invalid baseline pricing or capabilities: %w", err)
		}
	}
	p, err := runtimePlan(input, op)
	if err != nil {
		return err
	}
	password, err := credentials.Read(filepath.Join(a.rootDir, "admin/root"))
	if err != nil {
		return err
	}
	if err = a.ensureSession(password); err != nil {
		return err
	}
	if op == "/price" {
		return a.updatePrice(p)
	}
	if err = a.reconcile(p); err != nil {
		return err
	}
	if !reset {
		return nil
	}
	if err = a.writeLineTokens(password); err != nil {
		return err
	}
	// The options and catalog have already been verified. A stale public cache
	// must not prevent Shell from serving the measured baseline.
	*confirmed, err = a.startupPrices(ctx, p)
	if err != nil {
		log.Printf("TeeTLS startup pricing verification incomplete confirmed=%d total=%d error=%v", len(*confirmed), len(p.Metadata), err)
	}
	return nil
}

// Accept an exact retry or an append. Never repair or replace a live mapping.
func canAppend(c, want channel, alias string) bool {
	if c.Models == want.Models && sameJSON(c.Mapping, want.Mapping) {
		return true
	}
	names := slices.DeleteFunc(strings.Split(want.Models, ","), func(v string) bool { return v == alias })
	if c.Models != strings.Join(names, ",") {
		return false
	}
	expected := map[string]string{}
	if want.Mapping != "" && json.Unmarshal([]byte(want.Mapping), &expected) != nil {
		return false
	}
	delete(expected, alias)
	if len(expected) == 0 && c.Mapping == "" {
		return true
	}
	return sameJSON(c.Mapping, encode(expected))
}

// Only a startup reset can prune or repair the relay's dedicated catalog.
func (a *adminClient) reconcile(p *plan) error {
	reset := p.adding == ""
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
	meta, err := a.modelPage()
	if err != nil {
		return err
	}
	// Count unconfirmed rows too. Do not grow a partial write past the
	// single page that can be verified or cleaned up at the next startup.
	channelSpace, modelSpace := channels.Total < 100, len(meta) < 100
	for _, c := range channels.Items {
		if !reset {
			want, target := p.Channels[c.Name]
			if !target {
				for _, name := range strings.Split(c.Models, ",") {
					if strings.EqualFold(name, p.adding) {
						return errors.New("alias already assigned")
					}
				}
				continue
			}
			channelSpace = true
			if c.Status != 1 || !canAppend(c, want, p.adding) || !sameJSON(c.Header, want.Header) || !sameJSON(c.Setting, want.Setting) {
				return errors.New("existing channel would change")
			}
		}
		if c.ID <= 0 || !strings.HasPrefix(c.Name, "line-") || c.Group != "teetls" || c.Type != 1 || c.URL != "http://egress:8080/"+strings.TrimPrefix(c.Name, "line-") {
			return errors.New("unexpected existing channel")
		}
	}
	for _, m := range meta {
		if m.Name == p.adding {
			modelSpace = true
		}
		if m.ID <= 0 || !strings.Contains(m.Name, "@") {
			return errors.New("unexpected existing model")
		}
	}
	if !reset && (!channelSpace || !modelSpace) {
		return errors.New("relay catalog full")
	}
	if err := a.syncOptions(p, reset); err != nil {
		return err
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
		if _, keep := p.Channels[c.Name]; reset && !keep {
			if err := a.call("DELETE", fmt.Sprintf("channel/%d", c.ID), nil, nil); err != nil {
				return err
			}
		}
	}
	if err := a.catalogChannels(p, true); err != nil {
		return err
	}
	for _, m := range meta {
		if _, ok := p.Metadata[m.Name]; reset && !ok {
			if err := a.call("DELETE", fmt.Sprintf("models/%d", m.ID), nil, nil); err != nil {
				return err
			}
		}
	}

	for _, m := range meta {
		target, ok := p.Metadata[m.Name]
		if !ok || !reset {
			continue
		}
		if m.Tags != target.Tags || !sameJSON(m.Endpoints, target.Endpoints) || m.Status != 1 {
			if err := a.putMetadata(m, target); err != nil {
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
	if !reset {
		return a.verifyPrices(p)
	}
	return nil
}

func (a *adminClient) putMetadata(m relayModel, target modelMetadata) error {
	body := object{"id": m.ID, "model_name": m.Name, "status": 1, "sync_official": 0, "endpoints": target.Endpoints, "tags": target.Tags}
	return a.call("PUT", "models/", body, nil)
}

func (a *adminClient) priceModel(p *plan) (*relayModel, error) {
	rows, err := a.modelPage()
	if err != nil {
		return nil, err
	}
	var found *relayModel
	for i, m := range rows {
		target, ok := p.Metadata[m.Name]
		if !ok {
			continue
		}
		if found != nil || m.ID <= 0 || m.Status != 1 || !sameJSON(m.Endpoints, target.Endpoints) {
			return nil, errors.New("unexpected model metadata")
		}
		found = &rows[i]
	}
	if found == nil {
		return nil, errors.New("missing model metadata")
	}
	return found, nil
}

// A partial write must be reported to the operator, never compensated with
// a stale snapshot. A retry rereads both the shared maps and the metadata.
func (a *adminClient) updatePrice(p *plan) error {
	found, err := a.priceModel(p)
	if err != nil {
		return err
	}
	opts := make(map[string]object)
	for _, key := range []string{"ModelRatio", "CompletionRatio", "CacheRatio", "CreateCacheRatio"} {
		opts[key] = p.Options[key]
	}
	if err := a.syncOptions(&plan{Options: opts}, false); err != nil {
		return err
	}
	target := p.Metadata[found.Name]
	if found.Tags != target.Tags {
		if err := a.putMetadata(*found, target); err != nil {
			return err
		}
		// Public pricing can drop all tags even when the old discount
		// remains persisted. Check the same managed row before publishing.
		if target.Tags == "" {
			current, err := a.priceModel(p)
			if err != nil {
				return err
			}
			if current.ID != found.ID || current.Tags != "" {
				return errors.New("model tag removal unconfirmed")
			}
		}
	}
	return a.verifyPrices(p)
}
