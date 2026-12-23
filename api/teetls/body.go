package teetls

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
)

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("TeeTLS body limit exceeded")
	}
	return data, nil
}

var errMissingModel = errors.New("missing model")

var errToolCacheControl = errors.New("tools[].cache_control is not supported on /v1/chat/completions")

// New API rc.45 omits tool-level cache_control when it rebuilds Chat
// Completions. Check only tool objects, never message content or JSON schemas.
type toolCacheGuard struct{ enforce bool }

func (g *toolCacheGuard) UnmarshalJSON(raw []byte) error {
	if !g.enforce {
		return nil
	}
	var tools []struct {
		CacheControl json.RawMessage `json:"cache_control"`
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		return err
	}
	for _, tool := range tools {
		if tool.CacheControl != nil {
			return errToolCacheControl
		}
	}
	return nil
}

// Read only the routing field. File parts are left byte-for-byte unchanged.
func modelFromBody(contentType string, body []byte) (string, error) {
	return requestModel(contentType, body, "")
}

// The public line checks execution flags after opening sealed requests.
// Internal vendor payloads can have different field semantics.
func requestModel(contentType string, body []byte, op string) (string, error) {
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", err
	}
	var model string
	switch kind {
	case "application/json":
		var obj struct {
			Model      json.RawMessage `json:"model"`
			Tools      toolCacheGuard  `json:"tools"`
			Async      syncFlag        `json:"async"`
			Background syncFlag        `json:"background"`
		}
		obj.Tools.enforce = op == chatOperation
		obj.Async.enforce = op != ""
		// On image requests "background" controls rendering.
		obj.Background.enforce = op == "/responses"
		if err := json.Unmarshal(body, &obj); err != nil {
			return "", err
		}
		if obj.Model == nil {
			return "", errMissingModel
		}
		if err := json.Unmarshal(obj.Model, &model); err != nil {
			return "", err
		}
	case "multipart/form-data":
		seen := false
		parts := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for {
			part, err := parts.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			if op != "" && strings.EqualFold(part.FormName(), "async") {
				value, err := readBounded(part, 5)
				if err != nil || string(value) != "false" {
					return "", errAsyncRequest
				}
				continue
			}
			if part.FormName() != "model" {
				continue
			}
			if seen {
				return "", errors.New("duplicate model field")
			}
			seen = true
			data, err := readBounded(part, 256)
			if err != nil {
				return "", err
			}
			model = string(data)
		}
		if !seen {
			return "", errMissingModel
		}
	}
	if model == "" || len(model) > 256 {
		return "", errors.New("missing or invalid model")
	}
	return model, nil
}

func copySelected(dest, src http.Header, keys ...string) {
	for _, key := range keys {
		for _, value := range src.Values(key) {
			dest.Add(key, value)
		}
	}
}

// Some single-model services accept a media request without a model field.
// Insert the model resolved by admission, preserving all multipart file bytes.
func defaultMediaModel(contentType string, body []byte, model string) ([]byte, error) {
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "application/json":
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || fields == nil || fields["model"] != nil {
			return nil, errors.New("invalid media model")
		}
		fields["model"], err = json.Marshal(model)
		if err != nil {
			return nil, err
		}
		return json.Marshal(fields)
	case "multipart/form-data":
		boundary := params["boundary"]
		if !bytes.HasPrefix(body, []byte("--"+boundary+"\r\n")) {
			return nil, errors.New("invalid multipart start")
		}
		var out bytes.Buffer
		writer := multipart.NewWriter(&out)
		if err := writer.SetBoundary(boundary); err != nil {
			return nil, err
		}
		if err := writer.WriteField("model", model); err != nil {
			return nil, err
		}
		out.WriteString("\r\n")
		out.Write(body)
		return out.Bytes(), nil
	}
	return nil, errors.New("unsupported media input")
}

// The async journal stores image bytes. Only an inline adapter can redeem
// a URL. Omission is for providers whose native default already supplies bytes.
func validAsyncImageFormat(ct string, body []byte, inline bool) bool {
	kind, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	var format string
	switch kind {
	case "application/json":
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil {
			return false
		}
		raw, found := fields["response_format"]
		if !found {
			return true
		}
		if json.Unmarshal(raw, &format) != nil {
			return false
		}
	case "multipart/form-data":
		parts := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		seen := false
		for {
			part, err := parts.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return false
			}
			if part.FormName() != "response_format" {
				continue
			}
			if seen || part.FileName() != "" {
				return false
			}
			seen = true
			value, err := readBounded(part, 32)
			if err != nil {
				return false
			}
			format = string(value)
		}
		if !seen {
			return true
		}
	default:
		return false
	}
	return format == "b64_json" || inline && format == "url"
}
