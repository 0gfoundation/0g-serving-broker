package teetls

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

const UpstreamsEnv = "TEETLS_UPSTREAMS"
const chatOperation = "/chat/completions"

// Only Egress receives this schema 2 projection from provider-ops.
type upstreamPolicy struct {
	Schema      int    `json:"schema_version"`
	Service     string `json:"service"`
	Environment string `json:"environment"`
	Scope       string `json:"scope"`
	Status      string `json:"status"`
	Version     int    `json:"version"`
	Upstreams   []struct {
		Identity   string            `json:"identity"`
		Channel    string            `json:"channel"`
		Enabled    *bool             `json:"enabled"`
		Origin     string            `json:"origin"`
		Protocol   string            `json:"protocol"`
		Operations map[string]string `json:"operations"`
		AuthType   string            `json:"auth_type"`
		Credential string            `json:"credential_alias"`
		BaseURL    string            `json:"base_url"`
	} `json:"upstreams"`
}

type chatGrant struct {
	identity, origin string
	auth             UpstreamAuth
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

func upstreamURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if !validOrigin(raw, u, err) || u.ForceQuery || strings.ContainsAny(raw, "#%\\") ||
		u.Host != u.Hostname() || strings.HasSuffix(u.Host, ".") ||
		(u.Path != "" && path.Clean(u.Path) != u.Path) || u.String() != raw {
		return nil, false
	}
	return u, true
}

func chatGrants(raw, environment string, unique map[string]bool) (map[string]chatGrant, error) {
	var p upstreamPolicy
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if !json.Valid([]byte(raw)) || !uniquePolicyFields(json.NewDecoder(strings.NewReader(raw))) ||
		dec.Decode(&p) != nil || p.Schema != 2 || p.Service != "teetls" || p.Environment != environment ||
		(p.Status != "candidate" && p.Status != "active") || p.Scope != "text-only-chat" || p.Version < 1 || len(p.Upstreams) == 0 {
		return nil, errors.New("missing or invalid TEETLS_UPSTREAMS policy")
	}
	grants := map[string]chatGrant{}
	aliases := map[string]bool{}
	channels := map[string]bool{}
	for i, row := range p.Upstreams {
		alias := "TEETLS_UPSTREAM_" + strings.ToUpper(strings.ReplaceAll(row.Channel, "-", "_")) + "_KEY"
		auth := UpstreamAuth{Type: row.AuthType, KeyEnv: row.Credential}
		base, bok := upstreamURL(row.BaseURL)
		origin, ok := upstreamURL(row.Origin)
		if !identifier.MatchString(row.Channel) || !identifier.MatchString(row.Identity) ||
			alias != row.Credential || len(alias) > 64 || aliases[alias] || alias == "TEETLS_UPSTREAM_0G_PC_KEY" ||
			row.Enabled == nil || !auth.valid() || row.Protocol != "openai-chat" ||
			!bok || !ok || origin.Host != base.Host || (origin.Path != base.Path && !strings.HasPrefix(origin.Path, base.Path+"/")) ||
			len(row.Operations) != 1 || row.Operations[chatOperation] != chatOperation {
			return nil, fmt.Errorf("invalid chat authorization at upstream index %d", i)
		}
		aliases[alias] = true
		// Resolve a public identity only when unique across the entire policy,
		// including disabled rows. Never choose a different live channel on failure.
		channel := row.Channel
		if unique[row.Identity] {
			channel = row.Identity
		} else if unique[channel] {
			return nil, errors.New("channel collides with identity selector")
		}
		if channels[channel] {
			return nil, errors.New("ambiguous channel identity")
		}
		channels[channel] = true
		if !*row.Enabled {
			continue
		}
		if len(row.Identity) > maxIdentityBytes {
			return nil, errors.New("chat identity exceeds Router limit")
		}
		if p.Status != "active" {
			return nil, errors.New("candidate policy cannot enable inference")
		}
		grants[channel] = chatGrant{row.Identity, row.Origin, auth}
	}
	return grants, nil
}

type configRole int

const (
	consumer configRole = iota
	egressRole
	offlineCheck
)

// Local model aliases are keyed by channel, while proofs use the public identity.
// The socket projection contains no addresses, credential aliases or credentials.
func (cfg *Config) resolveChatModels(role configRole) error {
	_, injected := os.LookupEnv(UpstreamsEnv)
	if cfg.ChatModels == nil && cfg.UpstreamEnvironment == "" && len(cfg.UniqueIdentities) == 0 {
		if cfg.VendorRegistry != nil || (role != offlineCheck && injected) {
			return errors.New("cannot combine upstream policy with static vendors")
		}
		return nil
	}
	if cfg.Line == nil || cfg.ChatModels == nil || cfg.Vendors != nil ||
		(cfg.UpstreamEnvironment != "staging" && cfg.UpstreamEnvironment != "production") {
		return errors.New("expected ChatModels and UpstreamEnvironment without static Vendors")
	}
	unique := map[string]bool{}
	for _, id := range cfg.UniqueIdentities {
		if unique[id] || len(cfg.ChatModels[id]) == 0 {
			return errors.New("invalid unique identity selector")
		}
		unique[id] = true
	}
	raw, _ := json.Marshal(cfg.ChatModels)
	if len(unique) > 0 {
		selectors, _ := json.Marshal(cfg.UniqueIdentities)
		raw = append(raw, selectors...)
	}
	cfg.projection = evidence.Catalog{Profile: digest(append(raw, cfg.UpstreamEnvironment...)), Hosts: map[string]string{}}
	var grants map[string]chatGrant
	switch role {
	case egressRole:
		var err error
		grants, err = chatGrants(os.Getenv(UpstreamsEnv), cfg.UpstreamEnvironment, unique)
		if err != nil {
			return err
		}
		// Include enabled grants without a local model in the startup check.
		cfg.runtimeGrants = grants
		cfg.grants = make(map[string]allowlist.Vendor, len(grants))
		for channel, grant := range grants {
			cfg.grants[channel] = allowlist.Vendor{Identity: grant.identity, Origin: grant.origin}
		}
	case consumer:
		if injected {
			return errors.New("upstream policy restricted to Egress")
		}
		snapshot, err := evidence.Connect(cfg.Socket).Catalog()
		if err != nil || snapshot.Profile != cfg.projection.Profile || snapshot.Hosts == nil {
			return errors.New("missing or mismatched Egress catalog")
		}
		cfg.projection = snapshot
	}
	cfg.Vendors = map[string]Vendor{}
	seen := map[string]bool{}
	for channel, models := range cfg.ChatModels {
		if !validChannel(channel) || len(models) == 0 {
			return errors.New("invalid chat channel")
		}
		v := Vendor{Models: models, AllowConversion: true, Operations: map[string]string{chatOperation: chatOperation}}
		for model, wire := range models {
			_, id, _ := strings.Cut(model, "@")
			if !validChatMapping(model, id, wire) || (unique[channel] && id != channel) || !identifier.MatchString(id) || (v.identity != "" && v.identity != id) ||
				seen[strings.ToLower(model)] {
				return errors.New("invalid or ambiguous model@identity mapping")
			}
			if target, exists := models[wire]; exists && target != wire {
				return errMappingConflict
			}
			seen[strings.ToLower(model)] = true
			v.identity = id
		}
		switch role {
		case egressRole:
			grant, ok := grants[channel]
			if !ok {
				continue
			}
			if grant.identity != v.identity {
				return errors.New("channel identity mismatch")
			}
			v.Origin = grant.origin
			v.Auth = &grant.auth
			u, _ := url.Parse(grant.origin)
			cfg.projection.Hosts[channel] = hostDigest(u.Hostname())
		case consumer:
			hash, ok := cfg.projection.Hosts[channel]
			if !ok {
				continue
			}
			if len(hash) != 64 {
				return errors.New("invalid upstream host digest")
			}
			v.hostDigest = hash
		}
		cfg.Vendors[channel] = v
	}
	if role == consumer && len(cfg.projection.Hosts) != len(cfg.Vendors) {
		return errors.New("unknown Egress channel")
	}
	return nil
}

func hostDigest(host string) string { return digest([]byte(strings.ToLower(host))) }

func (v Vendor) publicIdentity(channel string) string {
	if v.identity != "" {
		return v.identity
	}
	return channel
}
