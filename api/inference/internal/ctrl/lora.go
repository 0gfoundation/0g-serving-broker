package ctrl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/inference/internal/lora"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// ErrLoRAUnavailable marks a LoRA ownership-check failure caused by the broker's
// own adapter lifecycle or configuration — serving disabled, the adapter still
// loading or restoring, a failed deploy, or an unknown state — rather than by
// the client. The proxy uses errors.Is(err, ErrLoRAUnavailable) to attribute
// these to the broker (not the client) in the unified failure metric, so a
// broken LoRA backend still trips the broker-fault alert instead of hiding in
// the client bucket. Client-caused branches (unknown ft model, not the owner,
// adapter downloaded-but-not-deployed) are returned unwrapped.
var ErrLoRAUnavailable = errors.New("lora unavailable")

// SetLoRAManager injects the LoRA manager into the Ctrl.
func (c *Ctrl) SetLoRAManager(m *lora.Manager) {
	c.loraManager = m
}

// GetLoRAManager returns the LoRA manager (may be nil if not enabled).
func (c *Ctrl) GetLoRAManager() *lora.Manager {
	return c.loraManager
}

// CheckLoRAOwnership verifies that userAddress is the owner of the LoRA model.
// Returns nil for non-LoRA models (no prefix "ft-").
func (c *Ctrl) CheckLoRAOwnership(modelName, userAddress string) error {
	if !lora.IsLoRAModel(modelName) {
		return nil
	}

	if c.loraManager == nil {
		// Broker config fault: LoRA serving isn't enabled on this broker.
		return fmt.Errorf("%w: LoRA serving not enabled", ErrLoRAUnavailable)
	}

	adapter := c.loraManager.GetAdapter(modelName)
	if adapter == nil {
		return fmt.Errorf("fine-tuned model not found: %s", modelName)
	}

	if !strings.EqualFold(adapter.UserAddress, userAddress) {
		return fmt.Errorf("access denied: you are not the owner of model %s", modelName)
	}

	// Check adapter state. Active/Ready are client-resolvable; the remaining
	// states are broker-side adapter lifecycle (loading/restoring/failed/unknown)
	// and are wrapped in ErrLoRAUnavailable so the proxy attributes them to the
	// broker rather than the client.
	switch adapter.State {
	case model.AdapterStateActive:
		c.loraManager.RecordAccess(modelName)
		return nil
	case model.AdapterStateReady:
		return fmt.Errorf("model %s is downloaded but not deployed; call deploy-adapter first", modelName)
	case model.AdapterStateLoading:
		return fmt.Errorf("%w: model %s is still loading, please retry later", ErrLoRAUnavailable, modelName)
	case model.AdapterStateOffloaded, model.AdapterStateArchived:
		go c.loraManager.RestoreAdapter(modelName)
		return fmt.Errorf("%w: model %s is restoring, please retry in 30 seconds", ErrLoRAUnavailable, modelName)
	case model.AdapterStateFailed:
		return fmt.Errorf("%w: model %s failed to deploy", ErrLoRAUnavailable, modelName)
	default:
		return fmt.Errorf("%w: model %s is in unknown state: %s", ErrLoRAUnavailable, modelName, adapter.State)
	}
}

// RewriteLoRARequest detects ft-* model names and rewrites the request body
// for ServerlessLLM: replaces "model" with base model name and adds "lora_adapter_name".
// Returns the modified body and the original model name.
func (c *Ctrl) RewriteLoRARequest(body []byte) ([]byte, string, error) {
	if len(body) == 0 {
		return body, "", nil
	}

	var bodyMap map[string]interface{}
	if err := json.Unmarshal(body, &bodyMap); err != nil {
		return body, "", nil
	}

	modelName, _ := bodyMap["model"].(string)
	if !lora.IsLoRAModel(modelName) {
		return body, modelName, nil
	}

	if c.loraManager == nil {
		return nil, modelName, errors.New("LoRA serving not enabled")
	}

	// Rewrite: model → base model, add lora_adapter_name
	bodyMap["model"] = c.Service.ModelType
	bodyMap["lora_adapter_name"] = modelName

	modified, err := json.Marshal(bodyMap)
	if err != nil {
		return body, modelName, errors.Wrap(err, "marshal rewritten LoRA request")
	}

	c.logger.Debugf("LoRA rewrite: %s → model=%s, lora_adapter_name=%s", modelName, c.Service.ModelType, modelName)
	return modified, modelName, nil
}

// CreateAdapterKey stores a pre-pushed adapter key from the fine-tuning broker.
func (c *Ctrl) CreateAdapterKey(key *model.AdapterKey) error {
	return c.db.CreateAdapterKey(key)
}

// GetAdapterKey retrieves a pre-pushed adapter key by task ID.
func (c *Ctrl) GetAdapterKey(taskID string) (*model.AdapterKey, error) {
	return c.db.GetAdapterKeyByTaskID(taskID)
}

// ExtractModelName extracts the requested "model" from a request body. Handles
// JSON bodies and multipart/form-data (used by audio endpoints, where "model" is
// a form field). Returns "" when the model is absent or the body is unparseable.
// contentType is the request Content-Type header; an empty/non-multipart value
// is treated as JSON.
func ExtractModelName(body []byte, contentType string) string {
	if len(body) == 0 {
		return ""
	}
	if isMultipart(contentType) {
		return extractModelFromMultipart(body, contentType)
	}
	// Decoder over a NARROW struct, not Unmarshal over a map, because the upstream reads
	// this same body with a Decoder and Unmarshal is stricter: it validates the WHOLE
	// input, so a body the upstream reads fine is one this side reads as naming no model
	// at all. `{"model":"premium-4k","seconds":5} x` fails here on the trailing byte while
	// videotranslator/internal/handler/video.go's json.NewDecoder(r.Body).Decode reads
	// premium-4k and renders it.
	//
	// That is a money divergence, not a cosmetic one. "" means "use the default model" —
	// ResolveModelForBilling substitutes c.Service.ModelType (proxy.go:1597) — so the
	// pre-flight reserve and the bill both price the DEFAULT tier while the upstream
	// renders the premium one, and ResolveRequestedModel's per-model allowlist is bypassed
	// along with the price. Nothing downstream catches it: the video path forwards the body
	// verbatim (renameForUpstream replaces only a canonicalId), so the request the vendor
	// reads still names the premium model.
	//
	// This is the same correction videoSecondsSizeFromRequest already carries for the
	// DURATION reader, on the axis that decides the PRICE instead. See its note for the
	// four earlier variants of one defect: the broker and the upstream reading the same
	// request with different strictness, and billing taking the cheaper answer.
	var narrow struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&narrow); err != nil {
		return ""
	}
	return narrow.Model
}

// isMultipart reports whether a request Content-Type header declares a form.
func isMultipart(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/")
}

// extractModelFromMultipart reads the "model" form field from a multipart/form-data
// body. Returns "" if the boundary can't be parsed, the field is missing, or any
// read error occurs — callers treat "" as "use the default model".
func extractModelFromMultipart(body []byte, contentType string) string {
	return multipartFormField(body, contentType, "model")
}

// multipartFormField returns the value of a named non-file form field from a
// multipart/form-data body using a real MIME reader (NOT a substring scan), so
// adversarial content in another field — e.g. a prompt body containing the
// literal name="seconds" — cannot be mistaken for the field. Returns "" when the
// content type isn't multipart, the boundary is missing, or the field is absent.
// The read is capped so a mislabeled file part can't pull unbounded memory; used
// for short scalar fields (model, seconds, size).
func multipartFormField(body []byte, contentType, name string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	boundary, ok := params["boundary"]
	if !ok {
		return ""
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := reader.NextPart()
		if err != nil {
			return "" // io.EOF (field absent) or a malformed body
		}
		if part.FormName() == name && part.FileName() == "" {
			val, _ := io.ReadAll(io.LimitReader(part, 1024))
			part.Close()
			return strings.TrimSpace(string(val))
		}
		part.Close()
	}
}

// rewriteResponseModel patches the top-level "model" field in a non-streaming JSON
// response to return the name the client requested (see CtxKeyResponseModel) instead
// of the one the engine goes by.
// Uses JSON unmarshal/marshal to handle any JSON whitespace formatting.
func (c *Ctrl) rewriteResponseModel(ctx *gin.Context, body []byte) []byte {
	target := ctx.GetString(CtxKeyResponseModel)
	if target == "" {
		return body
	}
	return renameResponseModel(body, target, c.vllmModelNames(ctx))
}

// renameResponseModel sets the top-level "model" of a JSON body to target when it is
// one of candidates. Any other body comes back unchanged.
func renameResponseModel(body []byte, target string, candidates []string) []byte {
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(body, &resp); err != nil {
		return body
	}

	modelRaw, ok := resp["model"]
	if !ok {
		return body
	}

	var modelVal string
	if err := json.Unmarshal(modelRaw, &modelVal); err != nil {
		return body
	}

	for _, candidate := range candidates {
		if modelVal == candidate {
			out, err := withModel(resp, target)
			if err != nil {
				return body
			}
			return out
		}
	}
	return body
}

// rewriteResponseModelLine patches the "model" field in a single SSE streaming line.
// Handles both compact ("model":"...") and spaced ("model": "...") JSON formatting.
func (c *Ctrl) rewriteResponseModelLine(ctx *gin.Context, line string) string {
	originalModel, exists := ctx.Get(CtxKeyResponseModel)
	if !exists {
		return line
	}
	target, ok := originalModel.(string)
	if !ok {
		return line
	}
	for _, candidate := range c.vllmModelNames(ctx) {
		// Try both compact and spaced JSON formats
		for _, pattern := range []string{
			fmt.Sprintf(`"model":"%s"`, candidate),
			fmt.Sprintf(`"model": "%s"`, candidate),
		} {
			if strings.Contains(line, pattern) {
				return strings.Replace(line, pattern, fmt.Sprintf(`"model": "%s"`, target), 1)
			}
		}
	}
	return line
}

// vllmModelNames returns candidate model names that vLLM may use in responses.
// vLLM returns the model path it was started with (e.g., "/models/Qwen2.5-0.5B-Instruct"),
// which may differ from service.model config. We try the lora baseModel, the service model
// and the name the request was forwarded under. On a multi-model service the last two are
// those of the model the request resolved to: a response naming another one means it.
func (c *Ctrl) vllmModelNames(ctx *gin.Context) []string {
	candidates := []string{c.Service.ModelType}
	if c.Service.UpstreamModel != "" {
		candidates = append(candidates, c.Service.UpstreamModel)
	}
	if c.Service.HasMultiModelPricing() {
		candidates = nil
		if entry := c.resolveModelPricing(ctx); entry != nil {
			candidates = []string{entry.Model, entry.UpstreamModelFor()}
		}
	}
	if c.loraManager != nil {
		base := c.loraManager.GetBaseModel()
		if base != "" && base != c.Service.ModelType {
			candidates = append([]string{base}, candidates...)
		}
	}
	return candidates
}
