package allowlist

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"
)

func settings() Config {
	return Config{ChainID: 16602, Address: "0x" + strings.Repeat("b", 40), RPCs: []string{"https://rpc.example"}}
}

func TestMeasuredConfig(t *testing.T) {
	require.Equal(t, time.Minute, settings().Interval())
	for _, change := range []func(*Config){
		func(c *Config) { c.Address = "0x" + strings.Repeat("0", 40) },
		func(c *Config) { c.Address = "missing" },
		func(c *Config) { c.RPCs = nil },
		func(c *Config) { c.RPCs = []string{"http://rpc.example"} },
		func(c *Config) { c.RPCs = []string{"https://user:pass@rpc.example"} },
		func(c *Config) { c.ChainID = 0 },
		func(c *Config) { c.RefreshSeconds = -1 },
		func(c *Config) { c.RefreshSeconds = 241 },
		func(c *Config) { c.MaxAgeSeconds = -1 },
		func(c *Config) { c.MaxAgeSeconds = 301 },
		func(c *Config) { c.MaxAgeSeconds = 94 },
		func(c *Config) { c.MaxAgeSeconds = 95; c.RPCs = append(c.RPCs, "https://backup.example") },
	} {
		c := settings()
		change(&c)
		_, err := New(c, nil)
		require.Error(t, err)
	}
}

func TestFinalizedBatch(t *testing.T) {
	for _, mode := range []string{"allow", "deny", "wrong chain", "stale", "stale fallback", "both stale", "restart", "future", "rollback", "missing", "bad flags", "bad length", "bad offset", "fallback", "lag fallback", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			cfg := settings()
			var hits int
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     int
					Method string
					Params []json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path == "/redirect" {
					http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
					return
				}
				if r.URL.Path == "/down" {
					w.WriteHeader(503)
					return
				}
				var result any
				switch req.Method {
				case "eth_chainId":
					result = hexutil.EncodeUint64(cfg.ChainID)
					if mode == "wrong chain" {
						result = "0x1"
					}
				case "eth_getBlockByNumber":
					if string(req.Params[0]) != `"finalized"` {
						t.Error("not finalized")
					}
					now := time.Now()
					switch mode {
					case "stale", "restart":
						now = now.Add(-24 * time.Hour)
					case "future":
						now = now.Add(time.Hour)
					}
					if r.URL.Path == "/frozen" {
						now = now.Add(-121 * time.Second)
					}
					height := "0x2a"
					if r.URL.Path == "/lag" {
						height = "0x29"
					}
					result = map[string]string{"number": height, "timestamp": hexutil.EncodeUint64(uint64(now.Unix()))}
				case "eth_call":
					if r.URL.Path == "/frozen" {
						t.Error("stale endpoint used to read registry")
					}
					hits++
					if string(req.Params[1]) != `"0x2a"` {
						t.Error("wrong block")
					}
					raw := make([]byte, 96)
					raw[31], raw[63], raw[95] = 32, 1, 1
					switch mode {
					case "deny":
						raw[95] = 0
					case "bad flags":
						raw[95] = 2
					case "bad length":
						raw[63] = 2
					case "bad offset":
						raw[31] = 64
					case "missing":
						raw = nil
					}
					result = hexutil.Encode(raw)
				default:
					t.Errorf("unexpected method %s", req.Method)
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}))
			defer srv.Close()
			cfg.RPCs = []string{srv.URL}
			switch mode {
			case "both stale":
				cfg.RPCs = []string{srv.URL + "/frozen", srv.URL + "/frozen"}
			case "stale fallback":
				cfg.RPCs = []string{srv.URL + "/frozen", srv.URL}
			case "lag fallback":
				cfg.RPCs = []string{srv.URL + "/lag", srv.URL}
			case "fallback":
				cfg.RPCs = []string{srv.URL + "/down", srv.URL}
			case "redirect":
				cfg.RPCs = []string{srv.URL + "/redirect"}
			case "deny":
				cfg.RPCs = []string{srv.URL, srv.URL}
			}
			reader, err := New(cfg, map[string]Vendor{"one": {"a", "https://a.example/v1"}})
			require.NoError(t, err)
			reader.client.Transport = srv.Client().Transport
			floor := uint64(42)
			if mode == "rollback" {
				floor++
			}
			if mode == "restart" {
				floor = 0
			}
			snapshot, err := reader.Read(t.Context(), floor)
			srv.Close()
			if mode == "rollback" {
				require.ErrorIs(t, err, ErrBehind)
			}
			if mode == "stale fallback" || mode == "allow" || mode == "deny" || mode == "fallback" || mode == "lag fallback" {
				require.NoError(t, err)
				require.True(t, snapshot.Fresh(time.Now()))
				require.Equal(t, mode != "deny", snapshot.Allowed["one"])
				require.Equal(t, 1, hits)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestRegistryFreshnessBounds(t *testing.T) {
	cfg := settings()
	now := time.Unix(1800000000, 0)
	block := uint64(now.Unix())
	require.Equal(t, 5*time.Minute, cfg.maxAge())
	require.Equal(t, 2*time.Minute, cfg.blockAgeLimit())
	first, err := cfg.stamp(7, block, now)
	require.NoError(t, err)
	later, err := cfg.stamp(7, block, now.Add(2*time.Minute))
	require.NoError(t, err)
	require.Equal(t, first.ExpiresAt, later.ExpiresAt)
	require.True(t, later.Fresh(first.ExpiresAt.Add(-time.Nanosecond)))
	require.False(t, later.Fresh(first.ExpiresAt))
	require.False(t, later.Fresh(now))
	require.False(t, Stamp{}.Fresh(now))
	_, err = cfg.stamp(8, block, now.Add(121*time.Second))
	require.Error(t, err)
	fast, err := cfg.stamp(8, block+30, now)
	require.NoError(t, err)
	require.Equal(t, now.Add(5*time.Minute), fast.ExpiresAt)
	cfg.MaxAgeSeconds = 95
	_, err = New(cfg, nil)
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, cfg.blockAgeLimit())
	custom, err := cfg.stamp(9, block-30, now)
	require.NoError(t, err)
	require.Equal(t, now.Add(65*time.Second), custom.ExpiresAt)
	_, err = cfg.stamp(9, block-31, now)
	require.Error(t, err)
}
