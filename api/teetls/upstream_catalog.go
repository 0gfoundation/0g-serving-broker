package teetls

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
)

const UpstreamsEnv = "TEETLS_UPSTREAMS_JSON"
const chatOperation = "/chat/completions"

// This is an Owner-issued deployment policy, not the candidate discovery response.
// Reference models and New API adapter hints never determine routing.
type upstreamPolicy struct {
	Schema      int    `json:"schema_version"`
	Service     string `json:"service"`
	Environment string `json:"environment"`
	Scope       string `json:"scope"`
	Status      string `json:"status"`
	Version     int    `json:"version"`
	Upstreams   []struct {
		Identity    string            `json:"identity"`
		Channel     string            `json:"channel"`
		Enabled     bool              `json:"enabled"`
		Origin      string            `json:"origin"`
		Protocol    string            `json:"protocol"`
		Operations  map[string]string `json:"operations"`
		AuthType    string            `json:"auth_type"`
		Credential  string            `json:"credential_alias"`
		BaseURL     string            `json:"base_url"`
		Models      json.RawMessage   `json:"models"`
		ChannelType int               `json:"newapi_channel_type"`
	} `json:"upstreams"`
}

type chatGrant struct {
	origin string
	auth   UpstreamAuth
}

// encoding/json accepts repeated fields, including case variants. Reject
// ambiguous grants before decoding them (especially enabled and origin).
func uniquePolicyFields(d *json.Decoder) bool {
	token, err := d.Token()
	if err != nil {
		return false
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		if token == json.Delim('{') {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[strings.ToLower(name)] {
				return false
			}
			seen[strings.ToLower(name)] = true
		}
		if !uniquePolicyFields(d) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

func chatGrants(raw, environment string) (map[string]chatGrant, error) {
	var p upstreamPolicy
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if !json.Valid([]byte(raw)) || !uniquePolicyFields(json.NewDecoder(strings.NewReader(raw))) ||
		dec.Decode(&p) != nil || p.Schema != 1 || p.Service != "teetls" ||
		p.Environment != environment || p.Status != "active" || p.Scope != "text-only-chat" || p.Version < 1 {
		return nil, errors.New("missing or invalid active TEETLS_UPSTREAMS_JSON policy")
	}
	grants := map[string]chatGrant{}
	channels := map[string]bool{}
	credentials := map[string]string{}
	for i, row := range p.Upstreams {
		if row.Channel == "" || channels[row.Channel] {
			return nil, errors.New("missing or repeated upstream channel")
		}
		channels[row.Channel] = true
		if !row.Enabled {
			continue
		}
		u, err := url.Parse(row.Origin)
		auth := UpstreamAuth{Type: row.AuthType, KeyEnv: row.Credential}
		if !validOrigin(row.Origin, u, err) || u.ForceQuery || strings.ContainsAny(row.Origin, "#%\\") ||
			(u.Path != "" && path.Clean(u.Path) != u.Path) ||
			!identifier.MatchString(row.Identity) || row.Protocol != "openai-chat" ||
			len(row.Operations) != 1 || row.Operations[chatOperation] != chatOperation || len(row.Credential) > 64 || !auth.valid() {
			return nil, fmt.Errorf("invalid chat authorization at upstream index %d", i)
		}
		// Multiple Standard channels may share one vendor. Collapse only identical
		// grants, since the public model suffix uniquely identifies that vendor.
		grant := chatGrant{row.Origin, auth}
		if prior, ok := grants[row.Identity]; ok && prior != grant {
			return nil, errors.New("conflicting upstream identity")
		}
		if prior := credentials[row.Credential]; prior != "" && prior != row.Identity {
			return nil, errors.New("shared credential across upstream identities")
		}
		credentials[row.Credential] = row.Identity
		grants[row.Identity] = grant
	}
	return grants, nil
}

func (cfg *Config) resolveChatModels(raw string, offline bool) error {
	if cfg.ChatModels == nil && cfg.UpstreamEnvironment == "" {
		if raw != "" {
			return errors.New("cannot combine upstream policy with static vendors")
		}
		return nil
	}
	if cfg.Line == nil || len(cfg.ChatModels) == 0 || cfg.Vendors != nil ||
		(cfg.UpstreamEnvironment != "staging" && cfg.UpstreamEnvironment != "production") {
		return errors.New("expected ChatModels and UpstreamEnvironment without static Vendors")
	}
	var grants map[string]chatGrant
	if !offline {
		var err error
		grants, err = chatGrants(raw, cfg.UpstreamEnvironment)
		if err != nil {
			return err
		}
	}
	cfg.Vendors = make(map[string]Vendor, len(cfg.ChatModels))
	for id, models := range cfg.ChatModels {
		for model := range models {
			if !strings.HasSuffix(model, "@"+id) {
				return fmt.Errorf("expected model@identity for %s", id)
			}
		}
		v := Vendor{Models: models, AllowConversion: true, Operations: map[string]string{chatOperation: chatOperation}}
		if !offline {
			grant, ok := grants[id]
			if !ok {
				return fmt.Errorf("missing enabled chat authorization for %s", id)
			}
			v.Origin = grant.origin
			v.Auth = &grant.auth
		}
		cfg.Vendors[id] = v
	}
	return nil
}
