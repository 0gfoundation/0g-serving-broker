package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0glabs/0g-serving-broker/teetls"
)

// The routing file is the single source for aliases, vendor destinations
// and endpoint metadata. Tariffs are explicit, never inferred from a model ID.
type modelPlan struct {
	Price        *float64
	Ratio        *float64
	Completion   *float64
	SpeechRatio  *float64
	Plugin       string
	Capabilities []string
}

type modelMetadata struct {
	Endpoints string
	Tags      string
}

// Router interprets other New API tags as pricing or routing instructions.
// Accept only named chat parameters, never raw tags from the profile.
func capabilityTags(caps []string, endpoints map[string]string) (string, error) {
	if len(caps) == 0 {
		return "", nil
	}
	if endpoints["openai"] != "/v1/chat/completions" {
		return "", errors.New("chat capabilities require Chat Completions")
	}
	seen := make(map[string]bool)
	var tags []string
	for _, c := range caps {
		switch c {
		case "tools", "tool_choice", "response_format":
		default:
			return "", errors.New("unsupported chat capability")
		}
		if seen[c] {
			return "", errors.New("duplicate chat capability")
		}
		seen[c] = true
		tags = append(tags, "cap:"+c)
	}
	if seen["tool_choice"] && !seen["tools"] {
		return "", errors.New("tool_choice requires tools")
	}
	sort.Strings(tags)
	return strings.Join(tags, ","), nil
}

type plan struct {
	adding   string // Non-empty only for a runtime addition scoped to one channel and alias.
	Channels map[string]channel
	Metadata map[string]modelMetadata
	Options  map[string]object
	Speech   map[string]float64
	Plugins  map[string]bool
}

type channel struct {
	ID      int    `json:"id,omitempty"`
	Name    string `json:"name"`
	Type    int    `json:"type"`
	Status  int    `json:"status,omitempty"`
	Group   string `json:"group"`
	Models  string `json:"models"`
	URL     string `json:"base_url"`
	Mapping string `json:"model_mapping"`
	Header  string `json:"header_override"`
	Setting string `json:"setting"`
	Key     string `json:"key,omitempty"`
}

func encode(v any) string { b, _ := json.Marshal(v); return string(b) }

var pluginName = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,63}$")

func buildPlan(cfg *teetls.Config, models map[string]modelPlan) (*plan, error) {
	l := cfg.Line
	if l == nil || l.AccessEnv != "TEETLS_LINE_TOKEN" || l.ReadEnv != "TEETLS_READ_TOKEN" || l.TokenEnv != "NEWAPI_LINE_TOKEN" || l.AdminEnv != "NEWAPI_READ_TOKEN" || l.Group != "teetls" || cfg.NewAPI != "http://new-api:3000" || cfg.Listen != ":8080" {
		return nil, errors.New("unexpected managed line layout")
	}
	p := &plan{Channels: map[string]channel{}, Metadata: map[string]modelMetadata{}, Speech: map[string]float64{}, Plugins: map[string]bool{},
		Options: map[string]object{"GroupRatio": {l.Group: 1}, "UserUsableGroups": {l.Group: l.Group}, "ModelRatio": {}, "ModelPrice": {}, "CompletionRatio": {}}}
	seen := map[string]bool{}
	for name, v := range cfg.Vendors {
		if cfg.ChatModels == nil {
			if v.Auth == nil || seen[v.Auth.KeyEnv] {
				return nil, fmt.Errorf("missing or repeated vendor credential for %s", name)
			}
			seen[v.Auth.KeyEnv] = true
		}
		aliases := make(map[string]map[string]string)
		for model, actual := range v.Models {
			m, ok := models[model]
			if !ok || strings.ContainsAny(model, ",*") || strings.TrimSpace(model) != model {
				return nil, fmt.Errorf("missing tariff or invalid model %s", model)
			}
			if cfg.ChatModels != nil && (m.Ratio == nil || m.Completion == nil || !teetls.ValidChatPrice(*m.Ratio, *m.Completion) || m.Plugin != "") {
				return nil, fmt.Errorf("expected token pricing with nonzero Router input and output prices and no plugins for %s", model)
			}
			if m.Plugin != "" {
				if !pluginName.MatchString(m.Plugin) {
					return nil, errors.New("invalid plugin name")
				}
				p.Plugins[m.Plugin] = true
			}
			if aliases[m.Plugin] == nil {
				aliases[m.Plugin] = map[string]string{}
			}
			aliases[m.Plugin][model] = actual
			endpoints, err := teetls.ModelEndpoints(v, model)
			if err != nil {
				return nil, err
			}
			tags, err := capabilityTags(m.Capabilities, endpoints)
			if err != nil {
				return nil, fmt.Errorf("invalid capabilities for %s: %w", model, err)
			}
			p.Metadata[model] = modelMetadata{Endpoints: encode(endpoints), Tags: tags}
			switch {
			case m.SpeechRatio != nil && *m.SpeechRatio > 0 && m.Price == nil && m.Ratio == nil && m.Completion == nil && m.Plugin == "" && endpoints["audio-speech"] != "" && len(endpoints) == 1:
				p.Speech[model] = *m.SpeechRatio
			case m.Price != nil && *m.Price > 0 && m.Ratio == nil && m.Completion == nil && m.SpeechRatio == nil:
				p.Options["ModelPrice"][model] = *m.Price
			case m.Ratio != nil && *m.Ratio > 0 && m.Price == nil && m.SpeechRatio == nil && m.Completion != nil && *m.Completion >= 0:
				p.Options["ModelRatio"][model] = *m.Ratio
				p.Options["CompletionRatio"][model] = *m.Completion
				p.Options["ModelPrice"][model] = nil
			default:
				return nil, fmt.Errorf("invalid pricing for %s", model)
			}
		}
		for plugin, group := range aliases {
			var names []string
			mapping := map[string]string{}
			for alias, actual := range group {
				names = append(names, alias)
				if alias != actual {
					mapping[alias] = actual
				}
			}
			sort.Strings(names)
			c := channel{Name: "line-" + name, Type: 1, Group: l.Group, Models: strings.Join(names, ","), URL: "http://egress:8080/" + name, Status: 1, Header: encode(map[string]string{"X-0G-Proof-Request-Id": "{client_header:X-0G-Proof-Request-Id}"})}
			if len(mapping) > 0 {
				c.Mapping = encode(mapping)
			}
			if plugin != "" {
				c.Name += "." + plugin
				c.Type = 61
				c.Header = ""
				c.Setting = encode(object{"task_plugin_key": plugin})
			}
			p.Channels[c.Name] = c
		}
	}
	if len(models) != len(p.Metadata) || len(models) > 100 || len(p.Channels) > 100 {
		return nil, errors.New("unexpected or oversized managed catalog")
	}
	return p, nil
}

func readPlan(routes, dir string, offline bool) (*plan, error) {
	loader := teetls.Load
	if offline {
		loader = teetls.CheckProfile
	}
	cfg, err := loader(routes)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "pricing.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var models map[string]modelPlan
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err = dec.Decode(&models); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing pricing data")
	}
	if !offline && cfg.ChatModels != nil {
		// Validate the whole release first, including tariffs for disabled models.
		full, err := teetls.CheckProfile(routes)
		if err != nil {
			return nil, err
		}
		if _, err = buildPlan(full, models); err != nil {
			return nil, err
		}
		active := map[string]modelPlan{}
		for _, v := range cfg.Vendors {
			for m := range v.Models {
				active[m] = models[m]
			}
		}
		models = active
	}
	p, err := buildPlan(cfg, models)
	if err != nil {
		return nil, err
	}
	for name := range p.Plugins {
		if _, err := os.Stat(filepath.Join(dir, "plugins", name+".js")); err != nil {
			return nil, err
		}
	}
	return p, nil
}
