package teetls

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"strings"
)

// Maintain a bounded line buffer for terminal-event detection. A clean TCP
// EOF alone does not indicate that an SSE generation has completed.
type streamDigest struct {
	operation      string
	sum            hash.Hash
	line           []byte
	oversized      bool
	terminal       bool
	eventOpen      bool
	finishSeen     bool
	standaloneDone bool
	chat           bool
	invalid        bool
	payload        hash.Hash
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
	if d.oversized {
		d.invalid = true
	}
	d.standaloneDone = false
	line := d.line
	d.line = d.line[:0]
	d.oversized = false
	if d.invalid {
		return
	}
	if len(line) == 0 || bytes.Equal(line, []byte("\r")) {
		d.eventOpen = false
		return
	}
	// The sealed parser trims whitespace. Reject ambiguous field names
	// so it cannot see a terminal that the evidence parser missed.
	if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && trimmed[0] != line[0] && (bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))) {
		d.invalid = true
		return
	}
	if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		d.eventOpen = true
		if failureEvent(string(bytes.TrimSpace(name))) {
			d.invalid = true
		}
		return
	}
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	newEvent := !d.eventOpen
	d.eventOpen = true
	payload := bytes.TrimSpace(data)
	if bytes.Equal(payload, []byte("[DONE]")) {
		// Generic sentinels cannot complete a typed protocol.
		if d.operation == "/chat/completions" || d.operation == "" {
			d.standaloneDone = newEvent && !d.terminal && d.finishSeen && bytes.Equal(bytes.TrimSuffix(line, []byte("\r")), []byte("data: [DONE]"))
			d.terminal = true
		}
		if !d.terminal {
			d.invalid = true
		}
		return
	}
	var event struct {
		Type    string
		Error   json.RawMessage
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		}
	}
	if d.terminal || json.Unmarshal(payload, &event) != nil || failureEvent(event.Type) || (len(event.Error) > 0 && string(event.Error) != "null") {
		d.invalid = true
		return
	}
	if d.chat {
		choices, err := chatPayload(payload, "choices", true)
		if err != nil {
			d.invalid = true
			return
		}
		if len(choices) > 0 {
			if d.payload == nil {
				d.payload = sha256.New()
			}
			d.payload.Write(choices)
			d.payload.Write([]byte{'\n'})
		}
	}
	for _, choice := range event.Choices {
		if choice.FinishReason != "" {
			d.finishSeen = true
		}
		if failureEvent(choice.FinishReason) {
			d.invalid = true
		}
	}
	switch event.Type {
	case "message_stop":
		d.terminal = d.operation == "/messages" || d.operation == "/v1/messages"
	case "response.completed", "response.incomplete":
		d.terminal = d.operation == "/responses"
	case "transcript.text.done":
		d.terminal = d.operation == "/audio/transcriptions"
	default:
		return
	}
	if !d.terminal {
		d.invalid = true
	}
}

func failureEvent(name string) bool {
	switch name {
	case "error", "failed", "response.failed", "response.error", "transcript.text.error", "transcript.text.failed":
		return true
	}
	return false
}

func (d *streamDigest) finish() (string, bool) {
	// Only a blank line dispatches an SSE event. EOF cannot synthesize
	// the missing delimiter or finish a partial data line.
	if len(d.line) > 0 || d.oversized || d.eventOpen || !d.terminal || d.invalid || (d.chat && d.payload == nil) || d.sum == nil {
		return "", false
	}
	return hex.EncodeToString(d.sum.Sum(nil)), true
}

func isStream(contentType string) bool {
	return strings.EqualFold(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]), "text/event-stream")
}

// verifiedBody streams complete lines up to the first terminal marker. Read
// through EOF and validate the evidence BEFORE exposing any success marker.
// Bound both partial lines and the held tail, including post-terminal data.
type verifiedBody struct {
	guard *streamGuard
	io.ReadCloser
	reader           *bufio.Reader
	stream           streamDigest
	finish           func(string, string) error
	cancel           func()
	beforeRelease    func(string) error
	normalizeChatEnd bool
	miniMaxEnd       bool
	ready            []byte
	done             bool
	failure          error
}

const maxSSELine = 1 << 20

func (b *verifiedBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.failure != nil {
		return 0, b.failure
	}
	for len(b.ready) == 0 {
		if b.done {
			return 0, io.EOF
		}
		if err := b.next(); err != nil {
			b.failure = err
			b.cancel()
			return 0, err
		}
	}
	n := copy(p, b.ready)
	b.ready = b.ready[n:]
	return n, nil
}

func (b *verifiedBody) next() error {
	if b.reader == nil {
		b.reader = bufio.NewReader(b.ReadCloser)
	}
	var line []byte
	var err error
	for {
		var part []byte
		part, err = b.reader.ReadSlice('\n')
		if len(line)+len(part) > maxSSELine {
			return errors.New("event line too large")
		}
		line = append(line, part...)
		if err != bufio.ErrBufferFull {
			break
		}
	}
	if err != nil && err != io.EOF {
		return err
	}
	if b.guard != nil {
		if err := b.guard.check(line); err != nil {
			return err
		}
	}
	newEvent := !b.stream.eventOpen
	b.stream.add(line)
	if b.stream.invalid {
		return errors.New("invalid upstream event stream")
	}
	if err == io.EOF && len(line) > 0 {
		return io.ErrUnexpectedEOF
	}
	if !b.stream.terminal && !b.stream.finishSeen && !terminalHint(line) && err != io.EOF {
		if g := b.guard; g != nil {
			if len(g.partial) > 0 {
				if len(g.held)+len(line) > maxSSELine {
					return errUnsafeReply
				}
				g.held = append(g.held, line...)
				return nil
			}
			if len(g.held) > 0 {
				line = append(g.held, line...)
				g.held = nil
			}
		}
		b.ready = line
		return nil
	}
	rest, err := readBounded(b.reader, maxSSELine)
	if err != nil {
		return err
	}
	if g := b.guard; g != nil {
		for part := range bytes.Lines(rest) {
			if err := g.check(part); err != nil {
				return err
			}
		}
		if len(g.held) > 0 {
			line = append(g.held, line...)
			g.held = nil
		}
	}
	b.stream.add(rest)
	// Some OpenAI-compatible relays close after a newline-terminated [DONE]
	// line. Only the converting egress may delimit that exact standalone
	// sentinel, after a finish_reason and clean HTTP EOF. Keep the evidence
	// hash over the actual vendor bytes. Never complete a partial line.
	if b.normalizeChatEnd && b.stream.chat && b.stream.operation == "/chat/completions" &&
		b.stream.standaloneDone && len(b.stream.line) == 0 && !b.stream.invalid {
		b.stream.endLine()
		rest = append(rest, '\n')
	}
	// MiniMax can end with a complete finish + usage and clean HTTP EOF.
	// Synthesize the delimiter only for New API. The receipt covers the
	// original bytes, and the shell still requires an explicit [DONE].
	if b.miniMaxEnd && b.normalizeChatEnd && b.stream.chat && b.stream.operation == "/chat/completions" &&
		newEvent && !b.stream.terminal && b.stream.finishSeen && !b.stream.invalid && !b.stream.eventOpen &&
		miniMaxComplete(line, rest) {
		b.stream.terminal = true
		rest = append(rest, "data: [DONE]\n\n"...)
	}
	sum, ok := b.stream.finish()
	if !ok {
		return io.ErrUnexpectedEOF
	}
	if err := b.finish(sum, b.stream.payloadHash()); err != nil {
		return err
	}
	if b.beforeRelease != nil {
		if err := b.beforeRelease(sum); err != nil {
			return err
		}
	}
	b.done = true
	b.ready = append(line, rest...)
	return nil
}

func terminalHint(line []byte) bool {
	if bytes.HasPrefix(line, []byte("event:")) {
		switch string(bytes.TrimSpace(line[6:])) {
		case "message_stop", "response.completed", "response.incomplete", "transcript.text.done":
			return true
		}
	}
	return false
}

func (b *verifiedBody) Close() error {
	if !b.done && b.failure == nil {
		b.cancel()
	}
	return b.ReadCloser.Close()
}

func (d *streamDigest) payloadHash() string {
	if d.payload == nil {
		return ""
	}
	return hex.EncodeToString(d.payload.Sum(nil))
}

// Accept exactly one finished choice with usage on that event or in
// a separate usage-only event. Never repair a partial SSE event.
func miniMaxComplete(line, rest []byte) bool {
	type usage struct {
		Prompt     int64 `json:"prompt_tokens"`
		Completion int64 `json:"completion_tokens"`
		Total      int64 `json:"total_tokens"`
	}
	type chunk struct {
		Choices []struct {
			Index  int    `json:"index"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Usage *usage `json:"usage"`
	}
	parse := func(data []byte, c *chunk) bool {
		body, ok := bytes.CutPrefix(data, []byte("data:"))
		return ok && json.Unmarshal(body, c) == nil
	}
	var end chunk
	if !parse(line, &end) || len(end.Choices) != 1 || end.Choices[0].Index != 0 {
		return false
	}
	switch end.Choices[0].Finish {
	case "stop", "length", "tool_calls":
	default:
		return false
	}
	delim, tail, ok := bytes.Cut(rest, []byte("\n"))
	if !ok || len(bytes.TrimSuffix(delim, []byte("\r"))) != 0 {
		return false
	}
	u := end.Usage
	if len(tail) > 0 {
		data, blank, ok := bytes.Cut(tail, []byte("\n"))
		var last chunk
		if !ok || u != nil || !(bytes.Equal(blank, []byte("\n")) || bytes.Equal(blank, []byte("\r\n"))) || !parse(data, &last) || len(last.Choices) != 0 {
			return false
		}
		u = last.Usage
	}
	return u != nil && u.Prompt > 0 && u.Completion >= 0 && u.Total >= u.Prompt && u.Total-u.Prompt == u.Completion
}
