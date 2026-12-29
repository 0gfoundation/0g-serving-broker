package ctrl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/common/errors"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// This file serves the "tool" service type (0g-pc SPEC §7.8): a sealed request is
// opened, run by a tool server in this CVM, and answered sealed and signed.
//
// A tool's arguments and results are the caller's content. Errors can pass the router
// in the clear and logs are readable by the operator, so neither may quote anything the
// caller, the tool server or its backend sent. Every message below is fixed text, and
// an error returned from here is safe to log. Two lines quote what is bounded and
// carries no content: AcceptTool logs the tool name a refused call asked for (quoted,
// its first 64 characters), and checkToolResponse's error gives the tool server's
// integer units.

// ToolRoute is the one route a sealed tool request is accepted on (see
// MaybeUnsealRequest).
const ToolRoute = "/tools/run"

// toolServerTimeout is the longest the broker waits for a tool server, as the
// contract's budget sets it: above the slowest tool (file-parse, 37 s) and below
// the router's wait for the broker. A longer providerHttp timeout does not raise
// it; a shorter one still applies.
const toolServerTimeout = 50 * time.Second

// toolIdleConnTimeout is how long a tool service keeps an idle connection to the
// tool server: under the tool server's own IdleTimeout of a minute.
const toolIdleConnTimeout = 30 * time.Second

// maxToolErrorBody bounds how much of a tool server's error body is read for its code.
const maxToolErrorBody = 64 << 10

// maxToolResponseBody bounds a tool server's result, as the tool server bounds the
// file-parser's reply (contract 10). The largest is a file-parse with pages as
// pictures (ocr_pages): up to 3.5 MiB of JPEG, 4.9 MB once base64'd, plus
// 200,000 bytes of text that JSON escaping can make six times longer (1.2 MB), so
// about 6.1 MB. 16 MiB leaves room for that and bounds what a broken tool server
// can make the broker hold, several copies a call.
const maxToolResponseBody = 16 << 20

// toolError is an error as the caller sees it: {"error":{"message","type","code"}}.
type toolError struct {
	status  int
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

var (
	errToolEncryptionRequired = toolError{http.StatusBadRequest, "The tool request must be encrypted.", "invalid_request_error", "encryption_required"}
	errUnknownTool            = toolError{http.StatusNotFound, "Unknown tool.", "invalid_request_error", "unknown_tool"}
	errToolBackendFailed      = toolError{http.StatusBadGateway, "The tool backend failed.", "api_error", "tool_backend_failed"}
	// errToolModelField answers a request naming its tool by `model`, the field
	// `tool` replaced (contract 3.1).
	errToolModelField = toolError{http.StatusBadRequest, "Name the tool with the tool field, not model.", "invalid_request_error", "invalid_tool_input"}
	// errToolNameInvalid answers a request whose `tool` is missing, empty or not a
	// string. It is malformed, not a tool this broker lacks: the router pauses a
	// provider that answers unknown_tool (contract 3.1).
	errToolNameInvalid    = toolError{http.StatusBadRequest, "The tool field must name a tool.", "invalid_request_error", "invalid_tool_input"}
	errToolRequestTimeout = toolError{http.StatusRequestTimeout, "The request body did not arrive in time.", "invalid_request_error", "request_timeout"}
	// errToolCallerNotAllowed answers an account outside the whitelist: a tool is
	// priced 0 on chain because the router charges for it, so the broker serves
	// only the router (contract 8).
	errToolCallerNotAllowed = toolError{http.StatusForbidden, "This account may not call this tool service.", "permission_error", "tool_caller_not_allowed"}

	// toolServerErrors are the errors a tool server may report. Only the code is taken
	// from its body, and only if it is one of these: an unknown code is text the
	// broker cannot vouch for. unknown_tool is not among them: AcceptTool has
	// already found the tool on this broker, so a tool server that does not know
	// it is misconfigured (or a version behind), the provider's fault, and the
	// broker answers 404 unknown_tool only for a tool it does not offer itself
	// (contract 3.1).
	toolServerErrors = map[string]toolError{
		"invalid_tool_input":          {http.StatusBadRequest, "The tool input is invalid.", "invalid_request_error", "invalid_tool_input"},
		"query_empty_after_redaction": {http.StatusBadRequest, "Nothing is left to search for after redaction.", "invalid_request_error", "query_empty_after_redaction"},
		"unsupported_file_type":       {http.StatusBadRequest, "The file type is not supported.", "invalid_request_error", "unsupported_file_type"},
		"file_parse_failed":           {http.StatusBadRequest, "The file could not be parsed.", "invalid_request_error", "file_parse_failed"},
		"tool_busy":                   {http.StatusTooManyRequests, "The tool is busy. Try again later.", "rate_limit_error", "tool_busy"},
		errToolBackendFailed.Code:     errToolBackendFailed,
	}
)

// writeToolError answers with e and attributes the failure to source, one of the
// monitor.FailureSource* values. The router reads that attribution from the
// ZG-Failure-Source header (contract 10), so it is set here as well as by the
// middleware: a failure written after ProcessHTTPRequest's ctx.Status(200) has
// already been stamped there would otherwise keep the 200's attribution.
func writeToolError(ctx *gin.Context, e toolError, source string) {
	if source == monitor.FailureSourceClient || e.status < http.StatusInternalServerError {
		ctx.Set("ignoreError", true)
	}
	ctx.Set(monitor.CtxKeyFailureSource, source)
	ctx.Header(monitor.FailureSourceHeader, source)
	ctx.JSON(e.status, gin.H{"error": e})
	ctx.Abort()
}

// IsSealedToolRequest reports whether MaybeUnsealRequest opened this request under the
// tool profile.
func IsSealedToolRequest(ctx *gin.Context) bool {
	_, sealed := e2eeSealedRequest(ctx)
	profile, ok := e2eeProfile(ctx)
	return sealed && ok && profile == wire.ProfileTool
}

// RefuseUnsealedTool answers a request that reached a tool service in the clear.
func (c *Ctrl) RefuseUnsealedTool(ctx *gin.Context) {
	writeToolError(ctx, errToolEncryptionRequired, monitor.FailureSourceClient)
}

// RefuseNonWhitelistedTool answers 403 tool_caller_not_allowed, the caller's fault,
// to a session that names an account outside the whitelist. The proxy's caller
// gate calls it on the claimed, unverified address.
func (c *Ctrl) RefuseNonWhitelistedTool(ctx *gin.Context) {
	writeToolError(ctx, errToolCallerNotAllowed, monitor.FailureSourceClient)
}

// RefuseBusyTool answers 429 tool_busy, as a tool server short of capacity does, and
// sets the failure's model label to the tool.
func (c *Ctrl) RefuseBusyTool(ctx *gin.Context) {
	ctx.Set(monitor.CtxKeyMetricModel, c.metricModel(ctx))
	writeToolError(ctx, toolServerErrors["tool_busy"], monitor.FailureSourceUpstream)
}

// RefuseSlowToolBody answers 408 request_timeout, the caller's fault, to a tool
// call whose body did not arrive before the connection's read deadline. It is in
// the tool error format: the router takes any other body from a broker as the
// broker refusing it, and counts it against the provider.
//
// The body is unread, so no tool is known: the failure's model label is left to
// the caller (file-parse for a large body), never derived here.
func (c *Ctrl) RefuseSlowToolBody(ctx *gin.Context) {
	writeToolError(ctx, errToolRequestTimeout, monitor.FailureSourceClient)
}

// RefuseBusyToolUnread answers 429 tool_busy, attributed to the upstream, to a
// tool call refused before its body was read. No tool is known yet, so the
// failure has no model label, and none is derived: RefuseBusyTool's derivation
// would fall back to the service's default tool, and log a broken invariant, on
// every refusal of a burst.
func (c *Ctrl) RefuseBusyToolUnread(ctx *gin.Context) {
	writeToolError(ctx, toolServerErrors["tool_busy"], monitor.FailureSourceUpstream)
}

// AcceptTool records which tool an opened request names, and returns false after
// answering when it cannot be run: 400 invalid_tool_input for a request that still
// carries `model` or names no tool by a non-empty string `tool`, and 404
// unknown_tool only for a well-formed name this service does not offer.
//
// The name is the request's `tool`, read by its exact key as the protocol binds it
// and as the tool server gets it (toolServerRequest). The request row and metrics
// read it from here (RequestedModel), never from the body; the usage of a finished
// call is the tool checkToolResponse matched in the response, which equals it.
func (c *Ctrl) AcceptTool(ctx *gin.Context, reqBody []byte) bool {
	var req map[string]json.RawMessage
	if json.Unmarshal(reqBody, &req) != nil {
		writeToolError(ctx, errToolNameInvalid, monitor.FailureSourceClient)
		return false
	}
	if _, ok := req["model"]; ok {
		writeToolError(ctx, errToolModelField, monitor.FailureSourceClient)
		return false
	}
	tool, err := wire.ToolName(req)
	if err != nil {
		writeToolError(ctx, errToolNameInvalid, monitor.FailureSourceClient)
		return false
	}
	if !c.Service.ServesTool(tool) {
		// Logged: the broker's catalog is out of step with what the router lists,
		// and the 404 carries no reason label on the broker, so the log is what
		// names the tool.
		c.logger.Warnf("refused a call for tool %.64q, which this broker does not offer", tool)
		// The router sent it here because this provider lists the tool (contract
		// 10): a catalog out of step with this broker is the provider's fault.
		writeToolError(ctx, errUnknownTool, monitor.FailureSourceUpstream)
		return false
	}
	ctx.Set(CtxKeyResolvedModel, tool)
	return true
}

// RefuseUnnamedSealedTool answers 400 invalid_tool_input, and returns true, for a
// sealed tool request on /tools/run whose cleartext `tool` is missing, empty or not
// a string. The proxy asks only once opening it has failed, so a request that
// opens pays for no second parse. The protocol refuses such an envelope on
// opening, as an e2ee error the router reads as a bad envelope; contract 3.1
// makes it invalid_tool_input instead, unless the broker has no enc key (503)
// or the key is stale (409), which the proxy answers first. One that names its
// tool by `model`, as before v2, is told so. Anything else is left to the e2ee
// error, as is a request with more top-level members than the protocol's bound
// can hold (toolMembersOverBound), which is refused without being decoded.
func (c *Ctrl) RefuseUnnamedSealedTool(ctx *gin.Context, targetPath string, reqBody []byte) bool {
	if targetPath != ToolRoute || !hasE2EEMarker(reqBody) || toolMembersOverBound(reqBody) {
		return false
	}
	var env map[string]json.RawMessage
	if json.Unmarshal(reqBody, &env) != nil {
		return false
	}
	if _, sealed := env[e2eeBodyMarker]; !sealed {
		return false
	}
	if _, err := wire.ToolName(env); err == nil {
		return false
	}
	if _, model := env["model"]; model {
		writeToolError(ctx, errToolModelField, monitor.FailureSourceClient)
		return true
	}
	writeToolError(ctx, errToolNameInvalid, monitor.FailureSourceClient)
	return true
}

// RequestedModel is the model a request names, for usage rows, metrics and the
// per-model spam block: on a tool service the tool AcceptTool recorded, elsewhere
// the body's `model` as ExtractModelName reads it. Empty when none is named.
func (c *Ctrl) RequestedModel(ctx *gin.Context, reqBody []byte) string {
	if c.Service.Type == constant.ServiceTypeTool {
		return ctx.GetString(CtxKeyResolvedModel)
	}
	return ExtractModelName(reqBody, ctx.Request.Header.Get("Content-Type"))
}

// toolServerRequest is the body a tool server gets: the two fields of the contract.
// Any other field came in the clear and may say who is calling, so it is dropped.
func toolServerRequest(reqBody []byte) ([]byte, error) {
	var req map[string]json.RawMessage
	if json.Unmarshal(reqBody, &req) != nil {
		return nil, errors.New("tool request is not a JSON object")
	}
	for field := range req {
		if field != "tool" && field != "input" {
			delete(req, field)
		}
	}
	body, err := json.Marshal(req)
	return body, errors.Wrap(err, "encode tool request")
}

// failToolTransport answers a call the tool server never replied to. The transport
// error itself is dropped: net/http quotes the bytes of a malformed reply in it.
func (c *Ctrl) failToolTransport(ctx *gin.Context, err error) error {
	cause := "request failed"
	var op *net.OpError
	switch {
	case errors.Is(err, context.Canceled): // only the caller hanging up cancels a tool call (ProcessHTTPRequest)
		// Answered and logged here, once, at Warn: the caller's doing, not a
		// failure for the operator to chase.
		c.logger.Warnf("call tool server: caller disconnected")
		writeToolError(ctx, errToolBackendFailed, monitor.FailureSourceClient)
		return nil
	case isUpstreamTimeout(err):
		cause = "timeout"
	case errors.As(err, &op) && op.Op == "dial":
		cause = "cannot connect"
	}
	c.logger.Errorf("call tool server failed: %s", cause)
	writeToolError(ctx, errToolBackendFailed, monitor.FailureSourceUpstream)
	return fmt.Errorf("call tool server: %s", cause)
}

// handleToolServiceError relays a tool server's non-200 reply: the status and code of
// an error it is known to report, with the broker's own message. Anything else is
// tool_backend_failed.
func (c *Ctrl) handleToolServiceError(ctx *gin.Context, resp *http.Response) error {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxToolErrorBody))
	if errors.Is(err, context.Canceled) {
		// The caller hung up while the reply was read (the call follows its request).
		c.logger.Warnf("call tool server failed: caller disconnected")
		writeToolError(ctx, errToolBackendFailed, monitor.FailureSourceClient)
		return nil
	}
	if err == nil {
		_ = json.Unmarshal(raw, &body) // an unreadable body has no known code
	}
	// A code is taken only with the status the tool server reports it under: a 500
	// carrying a 4xx code is the tool server failing, not the caller's input.
	e, known := toolServerErrors[body.Error.Code]
	if !known || e.status != resp.StatusCode {
		e, known = errToolBackendFailed, false
	}
	// A 429 is the tool server short of capacity, not the caller's fault (as in
	// handleServiceError).
	source := monitor.FailureSourceUpstream
	if e.status < http.StatusInternalServerError && e.status != http.StatusTooManyRequests {
		source = monitor.FailureSourceClient
	}
	c.logger.Errorf("Tool server returned an error: model=%s, status=%d, code=%s, recognized=%t", c.metricModel(ctx), resp.StatusCode, e.Code, known)
	writeToolError(ctx, e, source)
	return nil
}

// handleToolResponse answers a sealed tool request with the tool server's result.
//
// It writes nothing until the frame is sealed and its signature is cached, so a
// failure at any step leaves the caller with an error, no result and no ZG-Res-Key.
// The usage is the tool server's own count, never an estimate: a response without a
// valid one is refused.
func (c *Ctrl) handleToolResponse(ctx *gin.Context, resp *http.Response, reqBody []byte, reqModel model.Request) error {
	defer resp.Body.Close()

	fail := func(step string, err error, source string) error {
		err = errors.Wrap(err, step)
		writeToolError(ctx, errToolBackendFailed, source)
		if source == monitor.FailureSourceClient {
			// Answered and logged here, once, at Warn; no error for the proxy
			// to log again, as in failToolTransport.
			c.logger.Warnf("tool response not sent: %v: caller disconnected", err)
			return nil
		}
		c.logger.Errorf("tool response refused: %v", err)
		return err
	}

	// The proxy already refuses these; a result must not leave unsealed by any path.
	if !IsSealedToolRequest(ctx) {
		c.RefuseUnsealedTool(ctx)
		return errors.New("tool response for a request that was not sealed")
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxToolResponseBody+1))
	if err == nil && len(body) > maxToolResponseBody {
		return fail("read tool response", fmt.Errorf("the body is over %d bytes", maxToolResponseBody), monitor.FailureSourceUpstream)
	}
	if err != nil {
		// Not err: net/http quotes the bytes of a malformed trailer in it.
		source := monitor.FailureSourceUpstream
		if errors.Is(err, context.Canceled) {
			source = monitor.FailureSourceClient
		}
		return fail("read tool response", errors.New("the body is broken or was cut off"), source)
	}
	tool, units, frame, err := checkToolResponse(ctx.GetString(CtxKeyResolvedModel), body)
	if err != nil {
		return fail("check tool response", err, monitor.FailureSourceUpstream)
	}

	sealed, _, respBindHash, err := c.maybeSealNonStreamResponse(ctx, frame)
	if err != nil {
		return fail("seal tool response", err, monitor.FailureSourceBroker)
	}
	reqBindHash, ok := e2eeReqBindHash(ctx)
	if !ok {
		return fail("sign tool response", errors.New("request binding hash missing from context"), monitor.FailureSourceBroker)
	}
	chatKey := uuid.NewString()
	signedText := proof.SignedTextE2EEFromHashes(reqBindHash, respBindHash)
	if err := c.signChatResponse(ctx, reqBody, sealed, chatKey, signedText, reqModel.Upstream); err != nil {
		return fail("sign tool response", err, monitor.FailureSourceBroker)
	}

	ctx.Writer.Header().Set("ZG-Res-Key", chatKey)
	ctx.Writer.Header().Set("Content-Type", "application/json")
	// With its length declared the answer is complete once written and flushed,
	// not only when the handler returns.
	ctx.Writer.Header().Set("Content-Length", strconv.Itoa(len(sealed)))
	if _, err := ctx.Writer.Write(sealed); err != nil {
		// The tool ran, so the usage below still counts.
		c.logger.Warnf("write tool response (%d bytes): %v", len(sealed), err)
	}
	ctx.Writer.Flush()

	// Only a whitelisted caller is served (the proxy refuses anyone else before the
	// body is read), and its calls are not billed here: they are counted in the
	// hourly rollup, never written as request rows. On a tool service the count is
	// summed in memory and written in the background (toolUsage), so a slow
	// database holds neither this call's slot nor its connection.
	reqModel.ModelName = tool
	reqModel.Unit = constant.BillingUnitUnits
	c.recordWhitelistedUsage(reqModel, 0, units, 0, 0, "")
	return nil
}

// checkToolResponse validates a tool server's response against the tool the request
// named, as AcceptTool resolved it (not decoding the request again: it may hold a
// file of several MB), and returns the tool that ran, its billable units, and the
// plaintext frame to seal.
//
// The frame is rebuilt from the three fields of the contract. Whatever else the tool
// server sent is dropped: everything but `output` travels in the clear.
func checkToolResponse(requested string, respBody []byte) (tool string, units int64, frame []byte, err error) {
	var resp, usage map[string]json.RawMessage
	if requested == "" {
		return "", 0, nil, errors.New("request names no tool")
	}
	if json.Unmarshal(respBody, &resp) != nil {
		return "", 0, nil, errors.New("response is not a JSON object")
	}

	if tool, err = wire.ToolName(resp); err != nil || tool != requested {
		return "", 0, nil, errors.New("response tool is not the requested tool")
	}
	maxUnits, ok := constant.ToolMaxUnits[tool]
	if !ok {
		return "", 0, nil, errors.New("no unit limit is known for the requested tool")
	}

	var count *int64
	if json.Unmarshal(resp["usage"], &usage) != nil || json.Unmarshal(usage["units"], &count) != nil || count == nil {
		return "", 0, nil, errors.New("usage.units is missing or not a whole number")
	}
	if *count < 0 || *count > maxUnits {
		return "", 0, nil, fmt.Errorf("usage.units is %d, want 0 to %d", *count, maxUnits)
	}

	var output map[string]json.RawMessage
	if json.Unmarshal(resp["output"], &output) != nil || output == nil {
		return "", 0, nil, errors.New("output is missing or not an object")
	}

	frame, err = json.Marshal(map[string]any{
		"tool":   tool,
		"output": resp["output"],
		"usage":  map[string]int64{"units": *count},
	})
	return tool, *count, frame, errors.Wrap(err, "encode response")
}
