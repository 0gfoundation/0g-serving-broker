package teetls

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// UpstreamAuth is an opt-in replacement for New API's channel credential.
// Only Egress receives the referenced environment variable.
type UpstreamAuth struct {
	Type   string
	KeyEnv string
}

var upstreamEnv = regexp.MustCompile("^(TEETLS|NEWAPI)_UPSTREAM_[A-Z0-9_]+_KEY$")

func (a *UpstreamAuth) valid() bool {
	return a != nil && (a.Type == "bearer" || a.Type == "x-api-key") && upstreamEnv.MatchString(a.KeyEnv)
}

func (e *Egress) loadAuth() error {
	keys := map[string]string{}
	for name, v := range e.config.Vendors {
		if v.Auth == nil {
			continue
		}
		key := os.Getenv(v.Auth.KeyEnv)
		if !v.Auth.valid() || key == "" || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
			return fmt.Errorf("invalid upstream credential for %s", name)
		}
		keys[name] = key
	}
	e.upstreamKeys = keys
	return nil
}

// Never call this for a vendor-provided asset URL, even a same-host URL.
func (e *Egress) authorizeVendor(req *http.Request, name string) error {
	return authorizeDestination(req, e.config.Vendors[name], e.upstreamKeys[name])
}

func authorizeDestination(req *http.Request, v Vendor, key string) error {
	if v.Auth == nil {
		return nil
	}
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	u, err := url.Parse(v.Origin)
	if err != nil || !v.Auth.valid() || key == "" || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Host != u.Host || !strings.HasPrefix(req.URL.Path, u.Path+"/") {
		return errors.New("invalid authenticated upstream")
	}
	if v.Auth.Type == "bearer" {
		req.Header.Set("Authorization", "Bearer "+key)
	} else {
		req.Header.Set("X-Api-Key", key)
	}
	return nil
}
