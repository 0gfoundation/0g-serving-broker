package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"

	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
)

func (a *adminClient) provision(p *plan) (err error) {
	password, err := credentials.Read("/admin/root")
	if err != nil {
		return err
	}
	if err = a.login(password); err != nil {
		return err
	}
	defer func() {
		if logout := a.call("POST", "user/auth/logout", object{}, nil); err == nil {
			err = logout
		}
	}()
	if err = a.syncOptions(p, true); err != nil {
		return err
	}
	for plugin := range p.Plugins {
		if err = a.install(plugin); err != nil {
			return err
		}
	}
	if err = a.catalog(p, true); err != nil {
		return err
	}
	if err = a.catalog(p, false); err != nil {
		return err
	}
	// A persisted metadata row alone does not establish what Router sees.
	if p.managedChat {
		if err = a.verifyPrices(p); err != nil {
			return err
		}
	}
	token, err := a.lineToken("teetls")
	if err != nil {
		return err
	}
	if err = a.readToken(password, "/tokens/NEWAPI_READ_TOKEN"); err != nil {
		return err
	}
	return credentials.Write("/tokens/NEWAPI_LINE_TOKEN", token)
}

func (a *adminClient) syncOptions(p *plan, enforceRetries bool) error {
	values, err := a.options()
	if err != nil {
		return err
	}
	for pass := 0; pass < 2; pass++ {
		current := map[string]string{}
		for _, v := range values {
			current[v.Key] = v.Value
		}
		updates := []option{}
		if enforceRetries && current["RetryTimes"] != "0" {
			updates = append(updates, option{"RetryTimes", "0"})
		}
		for key, changes := range p.Options {
			if len(changes) == 0 {
				continue
			}
			var obj map[string]json.RawMessage
			if json.Unmarshal([]byte(current[key]), &obj) != nil || obj == nil {
				return fmt.Errorf("invalid option %s", key)
			}
			changed := false
			for k, v := range changes {
				if v == nil {
					if _, ok := obj[k]; ok {
						delete(obj, k)
						changed = true
					}
					continue
				}
				var old any
				want := encode(v)
				if json.Unmarshal(obj[k], &old) != nil || encode(old) != want {
					obj[k] = json.RawMessage(want)
					changed = true
				}
			}
			if changed {
				updates = append(updates, option{key, encode(obj)})
			}
		}
		if len(updates) == 0 {
			if len(p.Speech) > 0 {
				return a.configureSpeech(values, encode(p.Speech))
			}
			return nil
		}
		if pass == 1 {
			return fmt.Errorf("New API option mismatch: %s", updates[0].Key)
		}
		for _, update := range updates {
			if err = a.setOption(update); err != nil {
				return fmt.Errorf("update %s: %w", update.Key, err)
			}
		}
		values, err = a.options()
		if err != nil {
			return err
		}
	}
	return errors.New("option verification failed")
}

func (a *adminClient) install(key string) error {
	source, err := os.ReadFile("/etc/teetls/plugins/" + key + ".js")
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(source))
	path := "plugin/task/" + key + "/"
	var versions []struct {
		Hash    string `json:"source_hash"`
		Version string
		Active  bool
	}
	if err = a.call("PUT", "plugin/task", object{"source": string(source), "sourceSha256": hash, "enabled": true}, nil); err != nil {
		return err
	}
	for pass := 0; pass < 2; pass++ {
		if err = a.call("GET", path+"versions", nil, &versions); err != nil {
			return err
		}
		for _, v := range versions {
			if v.Hash == hash {
				if v.Active {
					return nil
				}
				if pass == 0 {
					if err = a.call("POST", path+"activate", object{"version": v.Version}, nil); err != nil {
						return err
					}
				}
			}
		}
	}
	return fmt.Errorf("plugin activation failed for %s", key)
}

func sameJSON(x, y string) bool {
	if x == y {
		return true
	}
	var a, b any
	return json.Unmarshal([]byte(x), &a) == nil && json.Unmarshal([]byte(y), &b) == nil && reflect.DeepEqual(a, b)
}

// Only add missing resources. Drift on the dedicated relay is a deployment
// error, never silently adopt an extra route or fall back to another channel.
func (a *adminClient) catalog(p *plan, create bool) error {
	if err := a.catalogChannels(p, create); err != nil {
		return err
	}
	return a.catalogModels(p, create)
}

func (a *adminClient) catalogChannels(p *plan, create bool) error {
	var channels struct {
		Total int
		Items []channel
	}
	if err := a.call("GET", "channel/?p=1&page_size=100", nil, &channels); err != nil {
		return err
	}
	if channels.Total != len(channels.Items) {
		return errors.New("partial channel catalog")
	}
	seen := map[string]bool{}
	for _, c := range channels.Items {
		want, ok := p.Channels[c.Name]
		if !ok && p.adding != "" {
			continue
		}
		if !ok || seen[c.Name] || c.Status != 1 || c.Type != want.Type || c.Group != want.Group || c.URL != want.URL || c.Models != want.Models || !sameJSON(c.Mapping, want.Mapping) || !sameJSON(c.Header, want.Header) || !sameJSON(c.Setting, want.Setting) {
			return errors.New("unexpected channel configuration")
		}
		seen[c.Name] = true
	}
	for name, c := range p.Channels {
		if seen[name] {
			continue
		}
		if !create {
			return errors.New("missing channel")
		}
		if err := a.createChannel(c); err != nil {
			return err
		}
	}
	return nil
}

func (a *adminClient) createChannel(c channel) error {
	c.Key = "egress-managed"
	return a.call("POST", "channel/", object{"mode": "single", "channel": c}, nil)
}

type relayModel struct {
	ID        int
	Name      string `json:"model_name"`
	Endpoints string
	Tags      string
	Status    int
}

func (a *adminClient) modelPage() ([]relayModel, error) {
	var models struct {
		Total int
		Items []relayModel
	}
	if err := a.call("GET", "models/?p=1&page_size=100", nil, &models); err != nil {
		return nil, err
	}
	if models.Total != len(models.Items) {
		return nil, errors.New("partial model catalog")
	}
	return models.Items, nil
}

func (a *adminClient) catalogModels(p *plan, create bool) error {
	rows, err := a.modelPage()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, m := range rows {
		target, ok := p.Metadata[m.Name]
		if !ok && p.adding != "" {
			continue
		}
		if !ok || known[m.Name] || m.Status != 1 || m.Tags != target.Tags || !sameJSON(m.Endpoints, target.Endpoints) {
			return errors.New("unexpected model metadata")
		}
		known[m.Name] = true
	}
	for model, meta := range p.Metadata {
		if known[model] {
			continue
		}
		if !create {
			return errors.New("missing model metadata")
		}
		body := object{"model_name": model, "status": 1, "sync_official": 0, "endpoints": meta.Endpoints}
		if meta.Tags != "" {
			body["tags"] = meta.Tags
		}
		if err := a.call("POST", "models/", body, nil); err != nil {
			return err
		}
	}
	return nil
}
