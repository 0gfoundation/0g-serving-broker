package teetls

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"strings"
)

// Maintain a bounded line buffer for terminal-event detection. A clean TCP
// EOF alone does not indicate that an SSE generation has completed.
type streamDigest struct {
	sum       hash.Hash
	line      []byte
	oversized bool
	terminal  bool
}

func (d *streamDigest) add(data []byte) {
	if d.sum == nil {
		d.sum = sha256.New()
	}
	d.sum.Write(data)
	for len(data) > 0 {
		part, rest, found := bytes.Cut(data, []byte{'\n'})
		if len(d.line)+len(part) > 1<<20 {
			d.oversized = true
		}
		if !d.oversized {
			d.line = append(d.line, part...)
		}
		if !found {
			return
		}
		d.endLine()
		data = rest
	}
}

func (d *streamDigest) endLine() {
	if !d.oversized && bytes.HasPrefix(d.line, []byte("data:")) {
		payload := bytes.TrimSpace(d.line[5:])
		if bytes.Equal(payload, []byte("[DONE]")) {
			d.terminal = true
		} else {
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(payload, &event) == nil {
				switch event.Type {
				case "message_stop", "response.completed", "response.incomplete", "transcript.text.done":
					d.terminal = true
				}
			}
		}
	}
	d.line = d.line[:0]
	d.oversized = false
}

func (d *streamDigest) finish() (string, bool) {
	d.endLine()
	if !d.terminal || d.sum == nil {
		return "", false
	}
	return hex.EncodeToString(d.sum.Sum(nil)), true
}

func isStream(contentType string) bool {
	return strings.EqualFold(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]), "text/event-stream")
}
