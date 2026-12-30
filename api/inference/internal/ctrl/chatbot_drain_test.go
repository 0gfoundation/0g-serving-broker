package ctrl

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The summary of a stream is accounted like the full stream, wherever it starts:
// the same usage, the same word count and the same parse result.
func TestDrainStreamMatchesTheFullStream(t *testing.T) {
	const (
		text = "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n: ping\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"lo  big\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\" wor\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"ld \\n\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"end\"}}]}\n\n"
		usage1 = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":1}}\n\n"
		usage2 = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":4,\"prompt_tokens_details\":{\"cached_tokens\":2}}}\n\n"
		start  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":1,\"cache_read_input_tokens\":3,\"cache_creation_input_tokens\":5,\"cache_creation\":{\"ephemeral_1h_input_tokens\":5}}}}\n\n"
		delta  = "event: content_block_delta\ndata: {\"delta\":{\"text\":\"hel\"}}\n\nevent: ping\ndata: {}\n\nevent: content_block_delta\ndata: {\"delta\":{\"text\":\"lo you \"}}\n\nevent: content_block_delta\ndata: {\"delta\":{\"text\":\"there\"}}\n\n"
		end    = "event: message_delta\ndata: {\"usage\":{\"output_tokens\":9}}\n\n"
		stop   = "event: message_stop\ndata: {}\n\n"
	)
	c := newE2EEFixture(t).c
	c.reconciliationDB = &mockReconciliationDB{}
	c.serviceCache = cache.New(time.Minute, 0)
	c.serviceCache.Set("current_service", model.Service{InputPrice: "1", OutputPrice: "1"}, cache.DefaultExpiration)
	for name, stream := range map[string]string{
		"openai usage":           text + usage1 + usage2 + "data: [DONE]\n\n",
		"openai no usage":        text + "data: [DONE]\n\n",
		"openai no end":          text + usage2,
		"openai unterminated":    text + usage2 + "data: [DONE]",
		"openai rejected":        text + "id: 1\n" + text + "data: [DONE]\n\n",
		"openai rejected, usage": text + "event: x\n" + usage2 + "data: [DONE]\n\n",
		"openai crlf":            text + "\r\n" + usage2 + "data: [DONE]\n\n",
		"openai no space":        text + "data:{}\n\n" + usage2,
		"openai rejected, cut":   text + "id: 1\n" + usage2 + "data: {\"cho",
		"openai cut":             text + usage2 + "data: {\"cho",
		"openai cut, no usage":   text + "data: {\"cho",
		"openai after end":       usage1 + "data: [DONE]\n\n" + usage2,
		"anthropic usage":        start + delta + end + stop,
		"anthropic no usage":     delta + stop,
		"anthropic no end":       start + delta + end,
		"anthropic cut":          start + delta + end + "event: message_delta\ndata: {\"us",
		"anthropic after end":    start + end + stop + end,
		"anthropic unterminated": start + delta + strings.TrimRight(end, "\n"),
	} {
		t.Run(name, func(t *testing.T) {
			// charge is the accounting update of a direct request, without its time.
			charge := func(body []byte) string {
				db, stmts := dryRunDB(t)
				c.db = db
				_ = c.decodeAndProcess(context.Background(), body, "", &chatObservation{}, "1", true, model.Request{RequestHash: "h"})
				if len(*stmts) == 0 {
					return ""
				}
				fields := strings.Fields((*stmts)[0])
				return strings.Join(fields[max(0, len(fields)-7):], " ")
			}
			bill := func(body []byte) (int, *Usage, bool) {
				var o chatObservation
				err := c.decodeAndProcess(context.Background(), body, "", &o, "0", true, whitelistReq())
				if err != nil {
					return 0, nil, true
				}
				return len(strings.Fields(o.output)), o.usage, false
			}
			words, usage, failed := bill([]byte(stream))
			for at := 1; at < len(stream); at++ {
				if stream[at-1] != '\n' {
					continue
				}
				rest, err := c.drainStream(strings.NewReader(stream[at:]), []byte(stream[:at]), func(string) {})
				if err != nil {
					t.Fatal(err)
				}
				summary := append([]byte(stream[:at]), rest...)
				if got, want := charge(summary), charge([]byte(stream)); got != want {
					t.Errorf("split after %q: update %q, want %q", stream[:at], got, want)
				}
				gotWords, gotUsage, gotFailed := bill(summary)
				if gotFailed != failed || !reflect.DeepEqual(gotUsage, usage) || usage == nil && gotWords != words {
					t.Errorf("split after %q: words %d usage %+v failed %t, want %d %+v %t", stream[:at], gotWords, gotUsage, gotFailed, words, usage, failed)
				}
			}
		})
	}
}

// An incomplete last line is a parse error when no usage precedes it.
func TestOpenAIStreamCutInsideALine(t *testing.T) {
	c := newE2EEFixture(t).c
	for _, whitelisted := range []bool{false, true} {
		var out string
		var usage *Usage
		lines := bytes.Split([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"cho"), []byte("\n"))
		if err := c.processOpenAIStream(context.Background(), lines, "5", &out, &usage, "h", whitelisted); err == nil {
			t.Errorf("whitelisted=%t: an incomplete last line was accepted", whitelisted)
		}
	}
}

type repeatReader struct{ left int }

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.left -= n
	return n, nil
}

// A line of any length is read to its end within the limit, and the next is intact.
func TestReadCappedLine(t *testing.T) {
	r := bufio.NewReader(io.MultiReader(&repeatReader{64 << 20}, strings.NewReader("\nnext\ntail")))
	for _, want := range []struct {
		line string
		err  error
	}{{"", nil}, {"next\n", nil}, {"tail", io.EOF}} {
		line, err := readCappedLine(r, 8<<10)
		if string(line) != want.line || err != want.err || cap(line) > 16<<10 {
			t.Fatalf("got %d bytes (cap %d), %v; want %q, %v", len(line), cap(line), err, want.line, want.err)
		}
	}
}
