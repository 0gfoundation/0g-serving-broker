package ctrl

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
	"unicode"
)

const (
	// clientWriteTimeout bounds one write and flush to a streaming client. A write
	// blocks while the socket (or HTTP/2 window) buffers are full, and resumes once
	// the client has freed a good part of them. Two minutes is twice nginx's default
	// send_timeout. The writes of one stream also share a budget, see
	// handleChargingStreamResponse.
	clientWriteTimeout = 2 * time.Minute

	// maxDrainedLine bounds the one line held in memory while draining. A longer
	// line is skipped.
	maxDrainedLine = 10 << 20

	// maxDrainedWords bounds the placeholder text standing in for drained output.
	maxDrainedWords = 5 << 20
)

// drainedStream is what usage accounting needs of the part of a stream read after
// its client disconnected: the usage, the end marker, and how many words were produced (the
// existing count for an upstream that reports no usage). None of the text is kept.
type drainedStream struct {
	c         *Ctrl
	format    ResponseFormat
	event     string        // Anthropic: the event the next data line belongs to
	usageLine []byte        // OpenAI: the last line that carried usage
	usage     *LiteLLMUsage // Anthropic: usage merged over the events

	words           int
	started, inWord bool
	joined          bool // the first word continues the text before the drain

	done      bool // end marker seen; nothing is parsed after it
	malformed bool // OpenAI: a line the parser rejects
	cut       bool // that line is the last one, cut off before its newline
}

// drainStream reads r to its end and returns lines that, appended to seen,
// are accounted like the full stream. seen ends with the last line read before the drain.
// onLine gets every complete line that was not skipped for its length.
func (c *Ctrl) drainStream(r io.Reader, seen []byte, onLine func(string)) ([]byte, error) {
	d := drainedStream{c: c, format: detectStreamFormat(bytes.TrimLeft(seen, "\n"))}
	last := bytes.TrimSuffix(seen, []byte("\n"))
	last = last[bytes.LastIndexByte(last, '\n')+1:]
	if d.format == FormatLiteLLM && bytes.HasPrefix(last, []byte("event:")) {
		d.add(last)
	}
	reader := bufio.NewReader(r)
	for {
		line, err := readCappedLine(reader, maxDrainedLine)
		rejected := d.malformed
		d.add(bytes.TrimSuffix(line, []byte("\n")))
		d.cut = err != nil && d.malformed && !rejected
		if err == io.EOF {
			return d.lines(), nil
		}
		if err != nil {
			return d.lines(), err
		}
		onLine(string(line))
	}
}

// readCappedLine is ReadBytes('\n') holding at most limit bytes: a longer line is
// read to its end and returned empty.
func readCappedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for skip := false; ; {
		part, err := r.ReadSlice('\n')
		if skip = skip || len(line)+len(part) > limit; skip {
			line = nil
		} else {
			line = append(line, part...)
		}
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}

// add takes one line. It follows processOpenAIStream and processLiteLLMStream.
func (d *drainedStream) add(line []byte) {
	event := d.event
	d.event = ""
	if d.done || isLineEmpty(line) || isSSEComment(line) {
		return
	}
	if d.format == FormatLiteLLM {
		if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			d.event = strings.TrimSpace(string(name))
		} else if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			d.addEvent(event, data)
		}
		return
	}
	if isStreamDone(line) {
		d.done = true
	} else if d.c.extractUsageFromLine(line) != nil {
		d.usageLine = line
	} else if text, err := d.c.processLine(line); err != nil {
		d.malformed = true
	} else {
		d.count(text)
	}
}

func (d *drainedStream) addEvent(event string, data []byte) {
	switch event {
	case "message_stop":
		d.done = true
		return
	case "message_start", "message_delta", "content_block_delta":
	default:
		return
	}
	var e LiteLLMStreamEvent
	if json.Unmarshal(data, &e) != nil {
		return
	}
	usage := e.Usage
	switch event {
	case "content_block_delta":
		if e.Delta != nil {
			d.count(e.Delta.Text)
		}
		return
	case "message_start":
		usage = nil
		if e.Message != nil {
			usage = e.Message.Usage
		}
	}
	if usage != nil {
		if d.usage == nil {
			d.usage = &LiteLLMUsage{}
		}
		mergeLiteLLMUsage(d.usage, usage)
	}
}

// count adds text to the word count the way strings.Fields splits the whole output.
func (d *drainedStream) count(text string) {
	for _, r := range text {
		space := unicode.IsSpace(r)
		if !space && !d.inWord {
			d.words++
			d.joined = d.joined || !d.started
		}
		d.started, d.inWord = true, !space
	}
}

// lines renders the summary in the stream's own format.
func (d *drainedStream) lines() []byte {
	var b bytes.Buffer
	// Closes an "event:" line whose data line was drained.
	b.WriteString("\n")
	text := ""
	if d.words > 0 && d.usageLine == nil && d.usage == nil {
		text = strings.Repeat("x ", min(d.words, maxDrainedWords))
		if !d.joined {
			text = " " + text
		}
	}
	if d.format == FormatLiteLLM {
		if text != "" {
			b.WriteString("event: content_block_delta\ndata: {\"delta\":{\"text\":\"" + text + "\"}}\n")
		}
		if d.usage != nil {
			usage, _ := json.Marshal(d.usage) // integers only, cannot fail
			b.WriteString("event: message_delta\ndata: {\"usage\":" + string(usage) + "}\n")
		}
		if d.done {
			b.WriteString("event: message_stop\ndata: {}\n")
		}
		return b.Bytes()
	}
	if text != "" {
		b.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"" + text + "\"}}]}\n")
	}
	b.Write(d.usageLine)
	b.WriteString("\n")
	if d.malformed {
		// Handled by the parser as in the full stream, where a last line without
		// its newline is told apart from a complete one.
		b.WriteString("data: {")
		if !d.cut {
			b.WriteString("\n")
		}
	} else if d.done {
		b.WriteString("data: [DONE]\n")
	}
	return b.Bytes()
}
