package teetls

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEgressCredentials(t *testing.T) {
	const env = "TEETLS_UPSTREAM_A_KEY"
	v := Vendor{Origin: "https://vendor.test/v1", Auth: &UpstreamAuth{Type: "bearer", KeyEnv: env}}
	cfg := &Config{Vendors: map[string]Vendor{"a": v}}
	e := &Egress{config: cfg}
	for _, bad := range []string{"", "key\nvalue", "bad key"} {
		t.Setenv(env, bad)
		require.Error(t, e.loadAuth())
	}
	for _, url := range []string{"https://elsewhere.test/v1/models", "https://vendor.test:8443/v1/models", "http://vendor.test/v1/models", "https://vendor.test/asset"} {
		t.Setenv(env, "secret")
		require.NoError(t, e.loadAuth())
		req := httptest.NewRequest("GET", url, nil)
		require.Error(t, e.authorizeVendor(req, "a"))
	}
	for _, key := range []string{"initial", "rotated"} {
		t.Setenv(env, key)
		for _, kind := range []string{"bearer", "x-api-key"} {
			v.Auth.Type = kind
			require.NoError(t, e.loadAuth())
			req := httptest.NewRequest("POST", "https://vendor.test/v1/chat/completions", nil)
			req.Header.Set("Authorization", "Bearer client")
			req.Header.Set("X-Api-Key", "other")
			require.NoError(t, e.authorizeVendor(req, "a"))
			if kind == "bearer" {
				require.Equal(t, "Bearer "+key, req.Header.Get("Authorization"))
				require.Empty(t, req.Header.Get("X-Api-Key"))
			} else {
				require.Equal(t, key, req.Header.Get("X-Api-Key"))
				require.Empty(t, req.Header.Get("Authorization"))
			}
		}
	}
	v.Auth.KeyEnv = "TEETLS_TASK_KEY"
	require.Error(t, e.loadAuth())
}
