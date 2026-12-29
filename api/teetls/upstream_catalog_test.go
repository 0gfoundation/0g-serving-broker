package teetls

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const catalogHeader = `{"schema_version":2,"service":"teetls","environment":"staging","scope":"text-only-chat","status":"active","version":1,"upstreams":[`
const grantA = `{"channel":"one","identity":"a","enabled":true,"base_url":"https://a.example","origin":"https://a.example/v1","auth_type":"bearer","credential_alias":"TEETLS_UPSTREAM_ONE_KEY","operations":{"/chat/completions":"/chat/completions"},"protocol":"openai-chat"}`
const grantB = `{"channel":"two","identity":"a","enabled":true,"base_url":"https://b.example","origin":"https://b.example/v2","auth_type":"x-api-key","credential_alias":"TEETLS_UPSTREAM_TWO_KEY","operations":{"/chat/completions":"/chat/completions"},"protocol":"openai-chat"}`
const chatFile = `{"NewAPI":"http://new-api:3000","Line":{"AccessEnv":"TEETLS_LINE_TOKEN","TokenEnv":"NEWAPI_LINE_TOKEN","Group":"teetls"},"UpstreamEnvironment":"staging","ChatModels":{"one":{"chat@a":"wire-a"},"two":{"other@a":"wire-b"}}}`

func chatProfile(t *testing.T, data string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "line.json")
	require.NoError(t, os.WriteFile(f, []byte(data), 0600))
	return f
}

func TestChatPolicyRouting(t *testing.T) {
	file := chatProfile(t, chatFile)
	t.Setenv(UpstreamsEnv, catalogHeader+grantA+","+grantB+"]}")
	t.Setenv("TEETLS_UPSTREAM_ONE_KEY", "")
	t.Setenv("TEETLS_UPSTREAM_TWO_KEY", "")
	cfg, err := LoadEgress(file)
	require.NoError(t, err)
	require.Len(t, cfg.Vendors, 2)
	require.Equal(t, "a", cfg.Vendors["two"].publicIdentity("two"))
	require.Equal(t, "https://b.example/v2", cfg.Vendors["two"].Origin)
	projection, err := json.Marshal(cfg.projection)
	require.NoError(t, err)
	for _, raw := range []string{"example", "TEETLS_", "bearer", "wire-a", "chat@a"} {
		require.NotContains(t, string(projection), raw)
	}
	require.Equal(t, hostDigest("b.example"), cfg.projection.Hosts["two"])
	e := NewEgress(cfg)
	require.Error(t, e.loadAuth())
	t.Setenv("TEETLS_UPSTREAM_ONE_KEY", "test-a")
	t.Setenv("TEETLS_UPSTREAM_TWO_KEY", "test-b")
	require.NoError(t, e.loadAuth())
	for _, id := range []string{"one", "two"} {
		req := httptest.NewRequest("POST", cfg.Vendors[id].Origin+chatOperation, nil)
		require.NoError(t, e.authorizeVendor(req, id))
		if id == "one" {
			require.Equal(t, "Bearer test-a", req.Header.Get("Authorization"))
		} else {
			require.Equal(t, "test-b", req.Header.Get("X-Api-Key"))
		}
	}
}

func TestDisabledCatalog(t *testing.T) {
	file := chatProfile(t, chatFile)
	example, err := os.ReadFile("deploy/managed/upstreams.example.json")
	require.NoError(t, err)
	for _, raw := range []string{string(example), strings.ReplaceAll(strings.Replace(catalogHeader, "active", "candidate", 1)+grantA+","+grantB+"]}", "true", "false")} {
		t.Setenv(UpstreamsEnv, raw)
		cfg, err := LoadEgress(file)
		require.NoError(t, err)
		require.Empty(t, cfg.Vendors)
		require.NoError(t, NewEgress(cfg).loadAuth())
		routes, err := lineCatalog(cfg)
		require.NoError(t, err)
		require.Empty(t, routes)
	}
	t.Setenv(UpstreamsEnv, catalogHeader+grantA+","+strings.Replace(grantB, "true", "false", 1)+"]}")
	cfg, err := LoadEgress(file)
	require.NoError(t, err)
	require.Len(t, cfg.Vendors, 1)
	require.Contains(t, cfg.Vendors, "one")
}

func TestChatPolicyRefusesInvalidGrants(t *testing.T) {
	file := chatProfile(t, chatFile)
	good := catalogHeader + grantA + "," + grantB + "]}"
	for _, change := range [][2]string{
		{`"enabled":true`, `"enabled":false,"Enabled":true`}, {"schema_version\":2", "schema_version\":1"},
		{"staging", "production"}, {"active", "candidate"}, {"one", "two"}, {"https://a", "http://a"},
		{"/v1", "/../secret"}, {"bearer", "invalid"}, {"https://a", "https://b"},
		{"TEETLS_UPSTREAM_ONE_KEY", "TEETLS_READ_TOKEN"}, {"TEETLS_UPSTREAM_ONE_KEY", "TEETLS_UPSTREAM_TWO_KEY"},
		{"/chat/completions", "/videos"}, {"openai-chat", "other"}, {`"identity":"a"`, `"identity":"b"`},
		{`"auth_type"`, `"key":"never-log-this","auth_type"`}, {`"auth_type"`, `"models":{},"auth_type"`},
	} {
		t.Setenv(UpstreamsEnv, strings.Replace(good, change[0], change[1], 1))
		_, err := LoadEgress(file)
		require.Error(t, err, change)
		require.NotContains(t, err.Error(), "never-log-this")
	}
	for _, raw := range []string{"", "{}", good + good, catalogHeader + "]}"} {
		t.Setenv(UpstreamsEnv, raw)
		_, err := LoadEgress(file)
		require.Error(t, err)
	}
	t.Setenv(UpstreamsEnv, good)
	for _, f := range []string{strings.Replace(chatFile, "chat@a", "chat", 1), strings.Replace(chatFile, "other@a", "chat@a", 1), strings.Replace(chatFile, `"ChatModels"`, `"Vendors":{},"ChatModels"`, 1)} {
		_, err := LoadEgress(chatProfile(t, f))
		require.Error(t, err)
	}
}

// A managed Shell has no vendor URL. It should reject a valid TLS observation
// for a different host without publishing a proof.
func TestChatShellHostBinding(t *testing.T) {
	for _, expected := range []string{"alpha.test", "other.test"} {
		t.Run(expected, func(t *testing.T) {
			h, lab := setupLine(t, false)
			// Separate the local relay fixture's Egress configuration from Shell.
			egressCfg := *lab.cfg
			egressCfg.ChatModels = map[string]map[string]string{"alpha": {"gpt-4o": "gpt-4o"}}
			lab.e.config = &egressCfg
			// This fixture constructs Egress directly without Run's initial registry read.
			lab.e.routes.Store(&activeRoutes{stamp: freshStamp(1), vendors: egressCfg.Vendors})
			shellCfg := *lab.cfg
			shellCfg.ChatModels = egressCfg.ChatModels
			v := shellCfg.Vendors["alpha"]
			v.Origin = ""
			v.hostDigest = hostDigest(expected)
			v.identity = "vendor"
			shellCfg.Vendors = map[string]Vendor{"alpha": v}
			h.shell.config = &shellCfg
			const raw = `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
			w := invoke(h, "/v1/chat/completions", raw, lineSecret, "vendor")
			if expected == "alpha.test" {
				require.Equal(t, 200, w.Code)
				text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
				require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(raw))+":"+digest(w.Body.Bytes())+":vendor", text)
				expired := freshStamp(2)
				expired.ExpiresAt = expired.ReadAt
				lab.e.routes.Store(&activeRoutes{stamp: expired, vendors: egressCfg.Vendors})
				w = invoke(h, "/v1/chat/completions", raw, lineSecret, "vendor")
				require.Equal(t, 503, w.Code)
				require.Empty(t, w.Header().Get("X-Oneapi-Request-Id"))
				require.Empty(t, w.Header().Get("ZG-Res-Key"))
			} else {
				require.Equal(t, 502, w.Code)
				require.Empty(t, w.Header().Get("ZG-Res-Key"))
			}
		})
	}
}

func TestUniqueIdentitySelector(t *testing.T) {
	file := chatProfile(t, strings.Replace(strings.Replace(chatFile, `"ChatModels"`, `"UniqueIdentities":["a"],"ChatModels"`, 1), `"one"`, `"a"`, 1))
	t.Setenv(UpstreamsEnv, catalogHeader+grantA+"]}")
	cfg, err := LoadEgress(file)
	require.NoError(t, err)
	require.Equal(t, "TEETLS_UPSTREAM_ONE_KEY", cfg.Vendors["a"].Auth.KeyEnv)
	for _, other := range []string{grantB, strings.Replace(grantB, "true", "false", 1)} {
		t.Setenv(UpstreamsEnv, catalogHeader+grantA+","+other+"]}")
		_, err = LoadEgress(file)
		require.ErrorContains(t, err, "ambiguous")
	}
}
