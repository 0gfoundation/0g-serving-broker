// Package teetls serves an attested, off-chain New API supply line.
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

	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

const ConfigEnv = "ZG_TEETLS_CONFIG"

type Config struct {
	operator      *runtimeAdmin
	runtimeGrants map[string]chatGrant
	revision      string

	projection          evidence.Catalog
	grants              map[string]allowlist.Vendor
	VendorRegistry      *allowlist.Config `json:",omitempty"`
	UpstreamEnvironment string
	ChatModels          map[string]map[string]string
	UniqueIdentities    []string `json:",omitempty"`

	Line                  *LineConfig
	TaskDirectory         string
	PluginAccessEnv       string
	NewAPI                string
	Socket                string
	Listen                string
	MaxAttempts           int
	MaxVideoTasks         int
	MaxCachedProofs       int
	TimeoutSeconds        int
	ControlTimeoutSeconds int `json:",omitempty"`
	ReadySeconds          int
	VideoReadySeconds     int
	MaxBodyBytes          int64
	Vendors               map[string]Vendor
}

type Vendor struct {
	identity, hostDigest string

	Auth         *UpstreamAuth       `json:",omitempty"`
	Capabilities map[string][]string `json:",omitempty"`
	InlineImage  bool
	VideoFormat  string
	Origin       string
	TokenEnv     string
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
	return loadConfig(path, consumer)
}

func LoadEgress(path string) (*Config, error) {
	return loadConfig(path, egressRole)
}

// CheckProfile validates a release without deployment secrets. The resulting
// chat routes have no destination or credentials and are only for offline checks.
func CheckProfile(path string) (*Config, error) {
	return loadConfig(path, offlineCheck)
}

func loadConfig(path string, role configRole) (*Config, error) {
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
	if err := cfg.resolveChatModels(role); err != nil {
		return nil, err
	}
	if cfg.Line != nil {
		if err := validateSyncLine(cfg); err != nil {
			return nil, err
		}
	}
	if cfg.ControlTimeoutSeconds != 0 && (cfg.ControlTimeoutSeconds < 25 || cfg.ControlTimeoutSeconds > 3600) {
		return nil, errors.New("ControlTimeoutSeconds must cover all registry retries (25 to 3600 seconds)")
	}
	if cfg.MaxVideoTasks < 0 || cfg.MaxVideoTasks > 100000 || cfg.MaxCachedProofs < 1 || cfg.MaxCachedProofs > 1000000 || cfg.MaxAttempts < 1 || cfg.MaxAttempts > 100000 || cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > 86400 ||
		cfg.ReadySeconds < 1 || cfg.ReadySeconds > 3600 || cfg.MaxBodyBytes < 1 || cfg.MaxBodyBytes > 1<<30 ||
		cfg.VideoReadySeconds < 1 || cfg.VideoReadySeconds > 86400 ||
		!strings.HasPrefix(cfg.Socket, "/") || (len(cfg.Vendors) == 0 && cfg.ChatModels == nil) {
		return nil, errors.New("invalid TeeTLS bounds or socket")
	}
	u, err := url.Parse(cfg.NewAPI)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() == "" || u.RequestURI() != "/" || u.Fragment != "" {
		return nil, errors.New("expected internal New API HTTP origin")
	}
	cfg.NewAPI = "http://" + u.Host
	for name, v := range cfg.Vendors {
		if v.Auth != nil && !v.Auth.valid() {
			return nil, fmt.Errorf("invalid authentication policy for %s", name)
		}
		origin, err := url.Parse(v.Origin)
		if len(name) > 64 || !identifier.MatchString(name) || (!(role != egressRole && cfg.ChatModels != nil) && !validOrigin(v.Origin, origin, err)) || (cfg.Line == nil && v.TokenEnv == "") || len(v.Models) == 0 || len(v.Operations) == 0 {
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
	if cfg.Line != nil {
		if _, err := lineCatalog(cfg); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func validOrigin(raw string, origin *url.URL, err error) bool {
	return err == nil && origin.User == nil && origin.Scheme == "https" && origin.Hostname() != "" &&
		net.ParseIP(origin.Hostname()) == nil && origin.Fragment == "" && origin.RawQuery == "" && !strings.HasSuffix(raw, "/")
}

func validPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "?#%\\") && !strings.Contains(p, "..") && !strings.Contains(p, "//")
}

// Runtime control has its own budget, independent of vendor inference.
func (c *Config) controlTimeout() time.Duration {
	if c.ControlTimeoutSeconds == 0 {
		return 150 * time.Second
	}
	return time.Duration(c.ControlTimeoutSeconds) * time.Second
}

func (c *Config) timeout() time.Duration { return time.Duration(c.TimeoutSeconds) * time.Second }

func (cfg *Config) videoTaskLimit() int {
	if cfg.MaxVideoTasks > 0 {
		return cfg.MaxVideoTasks
	}
	return cfg.MaxAttempts
}
