package teetls

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
)

// Both hops build fresh headers. Do not forward caller or adapter
// preferences that can select streaming or asynchronous vendor execution.
func previewHeaders(h http.Header) {
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
}

// Reject every occurrence other than false, including duplicate fields.
func nonStreaming(body []byte) bool {
	var req struct {
		Stream, Async, Background syncFlag
	}
	req.Stream.enforce = true
	req.Async.enforce = true
	req.Background.enforce = true
	return json.Unmarshal(body, &req) == nil
}

func validPreviewMetadata(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Type")) != 1 ||
		len(resp.Header.Values("Content-Encoding")) != 0 {
		return false
	}
	ct := resp.Header.Get("Content-Type")
	media, params, err := mime.ParseMediaType(ct)
	if err != nil || media != "application/json" || len(params) > 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8")) {
		return false
	}
	return true
}

// Inspect the complete bounded reply before exposing any bytes to New API,
// its logs or evidence. Never redact or reserialize a successful body.
func (e *Egress) safePreviewReply(resp *http.Response) bool {
	if !validPreviewMetadata(resp) {
		return false
	}
	for _, values := range resp.Header {
		for _, value := range values {
			if e.echoed(value) {
				return false
			}
		}
	}
	body, err := readBounded(resp.Body, min(e.config.MaxBodyBytes, 4<<20))
	if err != nil || e.echoed(string(body)) || !json.Valid(body) {
		return false
	}
	// Decode strings (including duplicate fields) to catch JSON escapes.
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	for {
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false
		}
		if s, ok := token.(string); ok && e.echoed(s) {
			return false
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return true
}

func (e *Egress) echoed(s string) bool {
	for _, key := range e.upstreamKeys {
		if strings.Contains(s, key) {
			return true
		}
	}
	return false
}
