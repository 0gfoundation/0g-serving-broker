package main

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSpeechPrices(t *testing.T) {
	const rates = `{"voice":15}`
	for _, ignore := range []bool{true, false} {
		values := []option{{"ModelPrice", `{"voice":0.001,"plugin":2}`}, {"ModelRatio", `{"chat":3}`}, {"AudioCompletionRatio", `{}`}, {"CompletionRatio", `{"voice":1}`}, {"RetryTimes", "0"}}
		var writes []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PUT" {
				var item option
				if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
					t.Error(err)
					return
				}
				writes = append(writes, item.Key)
				for i, v := range values {
					if v.Key == item.Key && !ignore {
						values[i] = item
					}
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true, "data": values})
		}))
		a := newAdmin(server.URL)
		err := a.configureSpeech(values, rates)
		require.Equal(t, []string{"CompletionRatio", "AudioCompletionRatio", "ModelRatio", "ModelPrice"}, writes)
		if ignore {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.JSONEq(t, `{"plugin":2}`, values[0].Value)
			require.JSONEq(t, `{"voice":15,"chat":3}`, values[1].Value)
			for _, i := range []int{2, 3} {
				require.JSONEq(t, `{"voice":0}`, values[i].Value)
			}
			require.NoError(t, a.configureSpeech(values, rates))
			require.Len(t, writes, 4)
		}
		server.Close()
	}
}
func TestSpeechInvalidConfig(t *testing.T) {
	require.NoError(t, newAdmin("").configureSpeech(nil, ""))
	for _, raw := range []string{"{}", "null", `{"*":1}`, `{"voice":0}`, `{"voice":-1}`, `{"voice":1}`} {
		require.Error(t, newAdmin("").configureSpeech(nil, raw))
	}
	_, err := speechUpdates([]option{{"CompletionRatio", "null"}}, map[string]float64{"x": 1})
	require.Error(t, err)
}
