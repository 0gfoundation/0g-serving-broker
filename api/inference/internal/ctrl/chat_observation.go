package ctrl

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
)

// chatObservation reads the result of the existing billing path. Inspect extra
// response fields only when input is missing, after forwarding and billing.
type chatObservation struct {
	whitelisted                          bool
	disconnected, interrupted, processed bool
	body                                 []byte
	usage                                *Usage
	output                               string
}

func (c *Ctrl) observeChat(ctx *gin.Context, o *chatObservation) {
	defer func() { _ = recover() }() // Diagnostics must never change the request result.
	if o.processed && o.usage != nil && o.usage.PromptTokens != 0 {
		return
	}
	outcome := "complete"
	switch {
	case o.disconnected || (ctx.Request != nil && ctx.Request.Context().Err() != nil):
		outcome = "client_disconnected"
	case o.interrupted || !hasChatEnd(o.body):
		outcome = "upstream_interrupted"
	case !o.processed:
		outcome = "processing_error"
	}
	report := func(reason string) {
		if c.metrics != nil && c.metrics.ChatUsageAnomalies != nil {
			c.metrics.ChatUsageAnomalies.WithLabelValues(reason, outcome, c.metricModel(ctx)).Inc()
		}
		c.logger.Warnf("chat usage anomaly reason=%s outcome=%s", reason, outcome)
	}
	reportedOutput := o.usage != nil && o.usage.CompletionTokens > 0
	if (o.usage == nil || o.usage.PromptTokens == 0) &&
		(outcome == "complete" || reportedOutput || o.output != "" || hasChatOutput(o.body)) {
		report("missing_input")
	}
	// Whitelist reconciliation records only reported counts. For billed
	// requests without usage the text counter returns zero for blank output.
	zeroOutput := o.whitelisted || strings.TrimSpace(o.output) == ""
	if o.usage != nil {
		zeroOutput = o.usage.CompletionTokens == 0
	}
	if !o.processed || zeroOutput {
		report("zero_counts")
	}
}

func hasChatEnd(body []byte) bool {
	for line := range bytes.Lines(body) {
		line = bytes.TrimSpace(line)
		if isStreamDone(line) || (detectStreamFormat(line) == FormatLiteLLM &&
			bytes.Equal(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("event:"))), []byte("message_stop"))) {
			return true
		}
	}
	return false
}

func hasChatOutput(body []byte) bool {
	for line := range bytes.Lines(body) {
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok && hasOutputFrame(data) {
			return true
		}
	}
	return false
}

func hasOutputFrame(data []byte) bool {
	type part struct {
		Content, Reasoning, Text, Thinking, Type string
		ReasoningContent                         string            `json:"reasoning_content"`
		ToolCalls                                []json.RawMessage `json:"tool_calls"`
		PartialJSON                              string            `json:"partial_json"`
	}
	produced := func(p part) bool {
		return p.Content != "" || p.Reasoning != "" || p.ReasoningContent != "" || len(p.ToolCalls) > 0 ||
			p.Text != "" || p.Thinking != "" || p.Type == "tool_use" || p.PartialJSON != ""
	}
	var frame struct {
		Choices []struct{ Message, Delta part }
		Delta   part
		Block   part `json:"content_block"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return false
	}
	for _, choice := range frame.Choices {
		if produced(choice.Message) || produced(choice.Delta) {
			return true
		}
	}

	return produced(frame.Delta) || produced(frame.Block)
}
