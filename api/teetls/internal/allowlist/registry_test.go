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
	} {
		c := settings()
		change(&c)
		_, err := New(c, nil)
		require.Error(t, err)
	}
}

func TestFinalizedBatch(t *testing.T) {
	for _, mode := range []string{"allow", "deny", "wrong chain", "stale", "future", "rollback", "missing", "bad flags", "bad length", "bad offset", "fallback", "lag fallback", "redirect"} {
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
					case "stale":
						now = now.Add(-24 * time.Hour)
					case "future":
						now = now.Add(time.Hour)
					}
					height := "0x2a"
					if r.URL.Path == "/lag" {
						height = "0x29"
					}
					result = map[string]string{"number": height, "timestamp": hexutil.EncodeUint64(uint64(now.Unix()))}
				case "eth_call":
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
			snapshot, err := reader.Read(t.Context(), floor)
			srv.Close()
			if mode == "rollback" {
				require.ErrorIs(t, err, ErrBehind)
			}
			if mode == "stale" || mode == "allow" || mode == "deny" || mode == "fallback" || mode == "lag fallback" {
				require.NoError(t, err)
				require.Equal(t, mode != "deny", snapshot.Allowed["one"])
				require.Equal(t, 1, hits)
			} else {
				require.Error(t, err)
			}
		})
	}
}
