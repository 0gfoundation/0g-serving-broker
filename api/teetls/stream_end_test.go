package teetls

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConvertedChatEnd(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"
	const finish = "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n"
	const usage = "data: {\"choices\":[],\"usage\":{\"completion_tokens\":1}}\n\n"
	const end = "data: [DONE]\n"
	for _, tc := range []struct {
		name, tail    string
		convert, pass bool
	}{
		{"relay", finish + usage + end, true, true},
		{"crlf", strings.ReplaceAll(finish+end, "\n", "\r\n"), true, true},
		{"normal", finish + end + "\n", true, true},
		{"shell", finish + end, false, false},
		{"missing finish", end, true, false},
		{"missing delimiter", strings.TrimSuffix(finish, "\n") + end, true, false},
		{"partial line", finish + "data: [DONE]", true, false},
		{"no sentinel", finish + usage, true, false},
		{"partial suffix", finish + end + "x", true, false},
		{"error", finish + "data: {\"error\":{}}\n\n" + end, true, false},
		{"after done", finish + end + "\n" + delta, true, false},
		{"event field", finish + "event: message\n" + end, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := delta + tc.tail
			published, cancelled := false, false
			b := verifiedBody{
				ReadCloser:       io.NopCloser(strings.NewReader(raw)),
				stream:           streamDigest{operation: "/chat/completions", chat: true},
				normalizeChatEnd: tc.convert,
				cancel:           func() { cancelled = true },
				finish: func(sum, choices string) error {
					require.Equal(t, digest([]byte(raw)), sum)
					require.NotEmpty(t, choices)
					published = true
					return nil
				},
			}
			got, err := io.ReadAll(&b)
			require.Equal(t, tc.pass, published)
			require.Equal(t, !tc.pass, cancelled)
			if !tc.pass {
				require.Error(t, err)
				require.NotContains(t, string(got), "[DONE]")
				return
			}
			require.NoError(t, err)
			want := raw
			if !strings.HasSuffix(raw, "\n\n") {
				want += "\n"
			}
			require.Equal(t, want, string(got))
		})
	}
}

func TestMiniMaxStreamEnd(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"
	const finish = `data: {"choices":[{"index":0,"finish_reason":"stop"}]}` + "\n\n"
	const counts = `"usage":{"prompt_tokens":4,"completion_tokens":7,"total_tokens":11}`
	const usage = `data: {"choices":[],` + counts + "}\n\n"
	const combined = `data: {"choices":[{"index":0,"finish_reason":"length"}],` + counts + "}\n\n"
	for _, tc := range []struct {
		name, tail string
		pass       bool
	}{
		{"combined", combined, true},
		{"separate", finish + usage, true},
		{"crlf", strings.ReplaceAll(combined, "\n", "\r\n"), true},
		{"missing usage", finish, false},
		{"missing finish", usage, false},
		{"missing delimiter", strings.TrimSuffix(combined, "\n"), false},
		{"partial done", combined + "data: [DONE]", false},
		{"post finish data", finish + delta + usage, false},
		{"bad counts", strings.Replace(combined, "11", "12", 1), false},
		{"error", strings.Replace(combined, "length", "error", 1), false},
		{"unexpected finish", strings.Replace(combined, "length", "unknown", 1), false},
		{"extra usage", combined + usage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := delta + tc.tail
			for _, enabled := range []bool{true, false} {
				published, cancelled := false, false
				b := verifiedBody{ReadCloser: io.NopCloser(strings.NewReader(raw)), stream: streamDigest{operation: "/chat/completions", chat: true}, normalizeChatEnd: true, miniMaxEnd: enabled, cancel: func() { cancelled = true }, finish: func(sum, choices string) error {
					require.Equal(t, digest([]byte(raw)), sum)
					require.NotEmpty(t, choices)
					published = true
					return nil
				}}
				got, err := io.ReadAll(&b)
				require.Equal(t, enabled && tc.pass, published)
				require.Equal(t, !published, cancelled)
				if published {
					require.NoError(t, err)
					require.Equal(t, raw+"data: [DONE]\n\n", string(got))
				} else {
					require.Error(t, err)
					require.NotContains(t, string(got), "[DONE]")
				}
			}
		})
	}
}
