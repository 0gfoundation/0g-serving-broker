package teetls

import (
	"bytes"
	"encoding/json"
	"errors"
)

// A measured converter may rewrite envelope metadata, provider model aliases
// and usage. Chat messages and assistant choices must survive reserialization.
// This is an additional invariant within the CVM, not a vendor signature.
func chatPayload(body []byte, key string, streaming bool) ([]byte, error) {
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if !json.Valid(body) || dec.Decode(&obj) != nil {
		return nil, errors.New("invalid chat envelope")
	}
	values, ok := obj[key].([]any)
	if !ok || len(values) == 0 {
		// A converter can add a final usage-only frame.
		if streaming && obj["usage"] != nil && (ok || obj[key] == nil) {
			return nil, nil
		}
		return nil, errors.New("missing chat " + key)
	}
	if key == "messages" {
		return json.Marshal([]any{values, obj["tools"], obj["functions"]})
	}
	return json.Marshal(values)
}

func chatHash(body []byte, key string) (string, error) {
	data, err := chatPayload(body, key, false)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}
