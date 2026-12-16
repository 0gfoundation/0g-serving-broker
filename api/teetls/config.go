// Package teetls inserts an attested New API hop at the inference broker's
// upstream boundary. Broker authentication, E2EE and billing stay upstream of it.
package teetls

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const ConfigEnv = "ZG_TEETLS_CONFIG"

type Config struct {
	TaskDirectory     string
	PluginAccessEnv   string
	NewAPI            string
	Socket            string
	Listen            string
	MaxAttempts       int
	MaxVideoTasks     int
	MaxCachedProofs   int
	TimeoutSeconds    int
	ReadySeconds      int
	VideoReadySeconds int
	MaxBodyBytes      int64
	Vendors           map[string]Vendor
}

type Vendor struct {
	InlineImage bool
	VideoFormat string
	Origin      string
	TokenEnv    string
	// Only enable for an audited, measured New API conversion.
	AllowConversion bool
	// Paths relative to the New API origin, for native plugin routes.
	PluginPaths      map[string]string
	PluginModels     []string
	PluginTokenEnv   string
	PluginGroup      string
	VideoPollPrefix  string
	VideoSubmitPaths []string
	AssetHosts       []string
	// Models maps the model sent by the broker to the allowed vendor model.
	Models map[string]string
	// Operations maps a broker path relative to its base to an exact vendor path.
	Operations map[string]string
}

var identifier = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
var attemptPattern = regexp.MustCompile("^[0-9a-f]{32}$")

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{MaxAttempts: 4096, MaxCachedProofs: 65536, TimeoutSeconds: 600, ReadySeconds: 30, VideoReadySeconds: 3600, MaxBodyBytes: 64 << 20,
		Socket: "/run/teetls/evidence.sock", Listen: ":8080"}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) {
		return nil, errors.New("invalid TeeTLS config JSON")
	}
	if err := dec.Decode(cfg); err != nil {
		return nil, err
	}
	if cfg.MaxVideoTasks < 0 || cfg.MaxVideoTasks > 100000 || cfg.MaxCachedProofs < 1 || cfg.MaxCachedProofs > 1000000 || cfg.MaxAttempts < 1 || cfg.MaxAttempts > 100000 || cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > 86400 ||
		cfg.ReadySeconds < 1 || cfg.ReadySeconds > 3600 || cfg.MaxBodyBytes < 1 || cfg.MaxBodyBytes > 1<<30 ||
		cfg.VideoReadySeconds < 1 || cfg.VideoReadySeconds > 86400 ||
		!strings.HasPrefix(cfg.Socket, "/") || len(cfg.Vendors) == 0 {
		return nil, errors.New("invalid TeeTLS bounds or socket")
	}
	u, err := url.Parse(cfg.NewAPI)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() == "" || u.RequestURI() != "/" || u.Fragment != "" {
		return nil, errors.New("expected internal New API HTTP origin")
	}
	cfg.NewAPI = "http://" + u.Host
	for name, v := range cfg.Vendors {
		origin, err := url.Parse(v.Origin)
		if len(name) > 64 || !identifier.MatchString(name) || err != nil || origin.User != nil || origin.Scheme != "https" ||
			origin.Hostname() == "" || net.ParseIP(origin.Hostname()) != nil || origin.Fragment != "" || origin.RawQuery != "" ||
			strings.TrimSuffix(v.Origin, "/") != v.Origin || v.TokenEnv == "" || len(v.Models) == 0 || len(v.Operations) == 0 {
			return nil, fmt.Errorf("invalid TeeTLS vendor %q", name)
		}
		if cfg.PluginAccessEnv != "" && len(v.PluginModels) > 0 && (v.PluginTokenEnv == "" || v.PluginTokenEnv == v.TokenEnv) {
			return nil, fmt.Errorf("separate PluginTokenEnv required for %s", name)
		}
		for _, model := range v.PluginModels {
			if v.Models[model] == "" {
				return nil, fmt.Errorf("unknown plugin model for %s", name)
			}
		}
		for _, host := range v.AssetHosts {
			u, err := url.Parse("https://" + host)
			if err != nil || host == "" || u.Host != host || u.User != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil || strings.Contains(host, "*") {
				return nil, fmt.Errorf("invalid asset host for %s", name)
			}
		}
		if v.InlineImage && (!v.AllowConversion || len(v.AssetHosts) == 0 || v.Operations["/images/generations"] == "") {
			return nil, fmt.Errorf("invalid image policy for %s", name)
		}
		for op, destination := range v.Operations {
			if !validPath(op) || !validPath(destination) {
				return nil, fmt.Errorf("invalid vendor path for %s", name)
			}
		}
		for op, destination := range v.PluginPaths {
			if v.Operations[op] == "" || !validPath(destination) {
				return nil, fmt.Errorf("invalid plugin route for %s", name)
			}
		}
		if v.Operations["/videos"] != "" && (cfg.TaskDirectory == "" || !strings.HasPrefix(cfg.TaskDirectory, "/")) {
			return nil, errors.New("TeeTLS video requires an absolute TaskDirectory for encrypted receipts")
		}
		if v.VideoFormat == "openai" {
			if v.Operations["/videos"] != "/videos" || v.VideoPollPrefix != "/videos/" || len(v.VideoSubmitPaths) != 0 || origin.ForceQuery || origin.RawPath != "" || strings.Contains(v.Origin, "#") || !v.AllowConversion {
				return nil, fmt.Errorf("invalid authenticated video route for %s", name)
			}
		} else if v.Operations["/videos"] != "" && (v.VideoPollPrefix == "" || len(v.AssetHosts) == 0 || !slices.Contains([]string{"", "vidu", "minimax", "pixverse", "bailian", "seedance"}, v.VideoFormat) || !v.AllowConversion) {
			return nil, fmt.Errorf("invalid video plugin policy for %s", name)
		}
		if v.VideoPollPrefix != "" && (!validPath(v.VideoPollPrefix) || !strings.HasSuffix(v.VideoPollPrefix, "/")) {
			return nil, fmt.Errorf("invalid poll prefix for %s", name)
		}
		for _, p := range v.VideoSubmitPaths {
			if !validPath(p) {
				return nil, fmt.Errorf("invalid submit path for %s", name)
			}
		}
		for model, actual := range v.Models {
			if model == "" || actual == "" || len(model) > 256 || len(actual) > 255 {
				return nil, fmt.Errorf("invalid model for %s", name)
			}
		}
	}
	return cfg, nil
}

func validPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "?#%\\") && !strings.Contains(p, "..") && !strings.Contains(p, "//")
}

func (c *Config) timeout() time.Duration { return time.Duration(c.TimeoutSeconds) * time.Second }

// ServiceOperation keeps the endpoint used for admission, pricing and routing
// consistent when multiple Broker services share the same New API token.
func ServiceOperation(kind string) string {
	switch kind {
	case "text-to-image":
		return "/images/generations"
	case "image-editing":
		return "/images/edits"
	case "video-generation":
		return "/videos"
	case "speech-to-text":
		return "/audio/transcriptions"
	case "embedding":
		return "/embeddings"
	}
	return ""
}

func AllowsOperation(kind, path string) bool {
	required := ServiceOperation(kind)
	if required != "" {
		return required == path
	}
	switch path {
	case "/videos", "/images/generations", "/images/edits", "/audio/transcriptions", "/embeddings":
		return false
	}
	return true
}

func (*Shell) AllowsOperation(kind, path string) bool { return AllowsOperation(kind, path) }

func (cfg *Config) videoTaskLimit() int {
	if cfg.MaxVideoTasks > 0 {
		return cfg.MaxVideoTasks
	}
	return cfg.MaxAttempts
}
