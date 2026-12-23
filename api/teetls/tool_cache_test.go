package teetls

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	pc "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/stretchr/testify/require"
)

func TestRejectToolCacheControl(t *testing.T) {
	h, lab := setupLine(t, false)
	testRejectToolCacheControl(t, h, lab, "gpt-4o")
}

func testRejectToolCacheControl(t *testing.T, h *Line, lab *lab, model string) {
	t.Helper()
	tr := h.shell.client.Transport
	defer func() { h.shell.client.Transport = tr }()
	h.shell.client.Transport = guardTransport(func(r *http.Request) (*http.Response, error) {
		t.Error("unexpected dispatch to New API")
		return nil, fmt.Errorf("unexpected dispatch")
	})
	before := lab.hits["alpha"].Load() + lab.hits["beta"].Load()
	for _, sealed := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("sealed=%t/stream=%t", sealed, stream), func(t *testing.T) {
				raw := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"private"}],"tools":[{"type":"function","function":{"name":"first"}},{"type":"function","function":{"name":"weather","parameters":{"type":"object"}},"cache_control":{"type":"ephemeral"}}]}`, model, stream)
				if sealed {
					priv, pub, err := pc.GenerateRecipientKey()
					require.NoError(t, err)
					var msg wire.Request
					require.NoError(t, json.Unmarshal([]byte(raw), &msg))
					msg, err = wire.AttachResponseBind(wire.ProfileChat, msg, priv)
					require.NoError(t, err)
					env, err := sealSyncTestRequest(h, wire.ProfileChat, msg, "alpha", pub)
					require.NoError(t, err)
					require.NotContains(t, env, "tools")
					b, err := json.Marshal(env)
					require.NoError(t, err)
					raw = string(b)
				}
				w := invoke(h, "/v1/chat/completions", raw, lineSecret, "")
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Empty(t, w.Header().Get("ZG-Res-Key"))
				require.JSONEq(t, `{"error":{"code":"unsupported_tool_cache_control","message":"tools[].cache_control is not supported on /v1/chat/completions","param":"tools[].cache_control","type":"invalid_request_error","upstream_response_received":false}}`, w.Body.String())
			})
		}
	}
	require.Equal(t, before, lab.hits["alpha"].Load()+lab.hits["beta"].Load())
}

func TestToolCacheControlScope(t *testing.T) {
	const body = `{"model":"m","tools":[{"cache_control":null}]}`
	for _, op := range []string{"", "/messages", "/responses"} {
		_, err := requestModel("application/json", []byte(body), op)
		require.NoError(t, err)
	}
	for _, raw := range []string{body, `{"model":"m","tools":[{"cache\u005fcontrol":{}}]}`, `{"model":"m","tools":[{"cache_control":{}}],"tools":[]}`} {
		_, err := requestModel("application/json", []byte(raw), chatOperation)
		require.ErrorIs(t, err, errToolCacheControl)
	}
	_, err := requestModel("application/json", []byte(`{"model":"m","messages":[{"role":"tool","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}],"tools":[{"type":"function","function":{"name":"example","parameters":{"properties":{"cache_control":{"type":"string"}}}}}]}`), chatOperation)
	require.NoError(t, err)
}
