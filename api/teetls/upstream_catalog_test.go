package teetls

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const catalogHeader = `{"schema_version":1,"service":"teetls","environment":"staging","scope":"text-only-chat","status":"active","version":1,"upstreams":[`
const grantA = `{"channel":"one","identity":"a","enabled":true,"origin":"https://a.example/v1","auth_type":"bearer","credential_alias":"NEWAPI_UPSTREAM_A_KEY","operations":{"/chat/completions":"/chat/completions"},"protocol":"openai-chat","models":{"unwanted":"ignored"},"newapi_channel_type":45}`
const grantB = `{"channel":"two","identity":"b","enabled":true,"origin":"https://b.example/v2","auth_type":"x-api-key","credential_alias":"TEETLS_UPSTREAM_B_KEY","operations":{"/chat/completions":"/chat/completions"},"protocol":"openai-chat"}`
const chatFile = `{"NewAPI":"http://new-api:3000","Line":{"AccessEnv":"TEETLS_LINE_TOKEN","TokenEnv":"NEWAPI_LINE_TOKEN","Group":"teetls"},"UpstreamEnvironment":"staging","ChatModels":{"a":{"chat@a":"wire-a"},"b":{"chat@b":"wire-b"}}}`

func chatProfile(t *testing.T, data string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "line.json")
	require.NoError(t, os.WriteFile(f, []byte(data), 0600))
	return f
}

func TestChatPolicyRouting(t *testing.T) {
	file := chatProfile(t, chatFile)
	t.Setenv(UpstreamsEnv, catalogHeader+grantA+","+grantB+","+strings.Replace(grantA, "one", "three", 1)+`,{"channel":"four","enabled":false}]}`)
	for _, key := range []string{"NEWAPI_UPSTREAM_A_KEY", "TEETLS_UPSTREAM_B_KEY"} {
		t.Setenv(key, "")
	}
	cfg, err := Load(file)
	require.NoError(t, err)
	require.Len(t, cfg.Vendors, 2)
	require.Equal(t, map[string]string{"chat@a": "wire-a"}, cfg.Vendors["a"].Models)
	require.Equal(t, "https://b.example/v2", cfg.Vendors["b"].Origin)
	e := &Egress{config: cfg}
	require.Error(t, e.loadAuth())
	t.Setenv("NEWAPI_UPSTREAM_A_KEY", "test-a")
	t.Setenv("TEETLS_UPSTREAM_B_KEY", "test-b")
	require.NoError(t, e.loadAuth())
	for _, id := range []string{"a", "b"} {
		req := httptest.NewRequest("POST", cfg.Vendors[id].Origin+chatOperation, nil)
		require.NoError(t, e.authorizeVendor(req, id))
		if id == "a" {
			require.Equal(t, "Bearer test-a", req.Header.Get("Authorization"))
		} else {
			require.Equal(t, "test-b", req.Header.Get("X-Api-Key"))
		}
	}
}

func TestChatPolicyRefusesInvalidGrants(t *testing.T) {
	file := chatProfile(t, chatFile)
	good := catalogHeader + grantA + "," + grantB + "]}"
	for _, change := range [][2]string{
		{`"enabled":true`, `"enabled":false,"Enabled":true`},
		{"staging", "production"}, {"active", "candidate"}, {"true", "false"}, {"one", "two"},
		{"https://a", "http://a"}, {"/v1", "/../secret"}, {"bearer", "invalid"},
		{"NEWAPI_UPSTREAM_A_KEY", "TEETLS_PROOF_TOKEN"}, {"NEWAPI_UPSTREAM_A_KEY", "TEETLS_UPSTREAM_B_KEY"},
		{"/chat/completions", "/videos"}, {"openai-chat", "other"}, {`"identity":"a"`, `"identity":"b"`},
		{`"auth_type"`, `"key":"never-log-this","auth_type"`},
	} {
		t.Setenv(UpstreamsEnv, strings.Replace(good, change[0], change[1], 1))
		_, err := Load(file)
		require.Error(t, err, change)
		require.NotContains(t, err.Error(), "never-log-this")
	}
	for _, raw := range []string{"", "{}", good + good, catalogHeader + grantA + "]}"} {
		t.Setenv(UpstreamsEnv, raw)
		_, err := Load(file)
		require.Error(t, err)
	}
	t.Setenv(UpstreamsEnv, good)
	for _, f := range []string{strings.Replace(chatFile, "chat@a", "chat", 1), strings.Replace(chatFile, `"ChatModels"`, `"Vendors":{},"ChatModels"`, 1)} {
		_, err := Load(chatProfile(t, f))
		require.Error(t, err)
	}
}
