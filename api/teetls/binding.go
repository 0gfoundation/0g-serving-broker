package teetls

import "encoding/json"

// Conversion runs inside the measured CVM. Check the envelope on each
// side independently, without requiring the same JSON representation.
func validChatMessages(data []byte) bool {
	var req struct{ Messages []json.RawMessage }
	return json.Unmarshal(data, &req) == nil && len(req.Messages) != 0
}

func validChatChoices(data []byte) bool {
	var resp struct{ Choices []json.RawMessage }
	return json.Unmarshal(data, &resp) == nil && len(resp.Choices) != 0
}
