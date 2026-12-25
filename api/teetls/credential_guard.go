package teetls

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Authenticated chat adapters opt into identity encoding. Never pass an
// opaque response to an adapter which could decode it after inspection.
var chatMedia = regexp.MustCompile(`(?i)^(application/json|text/event-stream)[ \t]*(;[ \t]*charset[ \t]*=[ \t]*(utf-8|"utf-8")[ \t]*)?$`)
var errUnsafeReply = errors.New("vendor response rejected")

func (e *Egress) echoed(s string) bool {
	for _, key := range e.upstreamKeys {
		if key != "" && strings.Contains(s, key) {
			return true
		}
	}
	return false
}

// Check both the wire form and every JSON string, including escaped keys
// and duplicate fields. Successful replies are never re-encoded.
func (e *Egress) safeJSON(data []byte) bool {
	if e.echoed(string(data)) || !json.Valid(data) {
		return false
	}
	if bytes.IndexByte(data, '\\') < 0 {
		return true
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	for {
		t, err := d.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		if s, ok := t.(string); ok && e.echoed(s) {
			return false
		}
	}
}

func (e *Egress) guardChat(resp *http.Response) error {
	for name, values := range resp.Header {
		if e.echoed(name) {
			return errUnsafeReply
		}
		for _, v := range values {
			if e.echoed(v) {
				return errUnsafeReply
			}
		}
	}
	if resp.StatusCode/100 != 2 {
		// Do not let vendor diagnostics reach adapter logs. Preserve status for
		// retry/billing decisions without copying opaque headers or body.
		resp.Header = http.Header{"Content-Type": {"application/json"}}
		resp.Body = io.NopCloser(strings.NewReader(`{"error":{"message":"upstream rejected request","type":"upstream_error"}}`))
		return nil
	}
	ct := resp.Header.Get("Content-Type")
	if len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values("Content-Encoding")) != 0 || !chatMedia.MatchString(ct) {
		return errUnsafeReply
	}
	return nil
}

type deltaField struct {
	choice, tool int
	name         string
}

// Keep matching per field even after its output window expires. A late
// continuation can expose a prefix, but the completing frame is rejected.
// A stalled name or ID must not hold an entire stream of tool arguments.
type streamGuard struct {
	e       *Egress
	partial map[deltaField]string
	window  int
	decoded int64
	matched bool
	held    []byte
	pending []holdPoint
}

type holdPoint struct {
	start     int
	releaseAt int64
}

func (g *streamGuard) appendDelta(field deltaField, text string) error {
	if text == "" {
		return nil
	}
	g.decoded += int64(len(text))
	s := g.partial[field] + text
	delete(g.partial, field)
	if g.e.echoed(s) {
		return errUnsafeReply
	}
	for _, key := range g.e.upstreamKeys {
		for i := min(len(key)-1, len(s)); i > len(g.partial[field]); i-- {
			if strings.HasSuffix(s, key[:i]) {
				if len(g.partial) >= 256 {
					return errUnsafeReply
				}
				g.partial[field] = strings.Clone(key[:i])
				g.matched = true
				break
			}
		}
	}
	return nil
}

// Only lines ending in a possible prefix start a hold. Count decoded delta
// bytes, not SSE framing. Keep earlier lines in wire order until safe to emit.
func (g *streamGuard) release(line []byte) ([]byte, error) {
	if len(g.partial) == 0 {
		g.pending = nil
	}
	for len(g.pending) > 0 && g.pending[0].releaseAt <= g.decoded {
		g.pending = g.pending[1:]
	}
	if g.matched && len(g.partial) > 0 {
		if g.window == 0 {
			for _, key := range g.e.upstreamKeys {
				g.window = max(g.window, len(key))
			}
		}
		g.pending = append(g.pending, holdPoint{len(g.held), g.decoded + int64(g.window)})
	}
	if len(g.pending) == 0 {
		if len(g.held) == 0 {
			return line, nil
		}
		ready := append(g.held, line...)
		g.held = nil
		return ready, nil
	}
	n := g.pending[0].start
	ready := g.held[:n:n]
	if n > 0 {
		g.held = g.held[n:]
		for i := range g.pending {
			g.pending[i].start -= n
		}
	}
	if len(g.held)+len(line) > maxSSELine {
		return nil, errUnsafeReply
	}
	g.held = append(g.held, line...)
	return ready, nil
}

func (g *streamGuard) check(line []byte) error {
	g.matched = false
	if g.e.echoed(string(line)) {
		return errUnsafeReply
	}
	raw, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("[DONE]")) {
		return nil
	}
	var chunk struct {
		Choices []struct {
			Index int
			Delta struct {
				Content, Reasoning, Refusal string
				ReasoningContent            string                           `json:"reasoning_content"`
				Function                    struct{ Name, Arguments string } `json:"function_call"`
				Tools                       []struct {
					Index    int
					ID       string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
		}
	}
	if !g.e.safeJSON(raw) || json.Unmarshal(raw, &chunk) != nil {
		return errUnsafeReply
	}
	for _, choice := range chunk.Choices {
		d := choice.Delta
		for name, value := range map[string]string{
			"content": d.Content, "reasoning": d.Reasoning,
			"reasoning_content": d.ReasoningContent, "refusal": d.Refusal,
			"function": d.Function.Name, "arguments": d.Function.Arguments,
		} {
			if err := g.appendDelta(deltaField{choice.Index, -1, name}, value); err != nil {
				return err
			}
		}
		for _, tool := range d.Tools {
			for name, value := range map[string]string{"id": tool.ID, "tool_name": tool.Function.Name, "tool_arguments": tool.Function.Arguments} {
				if err := g.appendDelta(deltaField{choice.Index, tool.Index, name}, value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
