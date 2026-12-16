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
