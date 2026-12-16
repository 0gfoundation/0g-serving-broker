package teetls

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/0glabs/0g-serving-broker/common/videospec"
)

// The upstream task drivers accept JSON. Broker retains the original request
// for signing and settlement, including its original multipart boundary.
func videoInput(contentType string, body []byte, limit int64, format, model string) ([]byte, error) {
	media, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	switch media {
	case "application/json":
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if dec.Decode(&fields) != nil || fields == nil {
			return nil, errors.New("invalid video request")
		}
	case "multipart/form-data":
		fields = make(map[string]any)
		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for {
			part, err := reader.NextRawPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if part.Header.Get("Content-Transfer-Encoding") != "" {
				return nil, errors.New("encoded video form fields are unsupported")
			}
			key := part.FormName()
			if _, duplicate := fields[key]; duplicate || key == "" {
				return nil, errors.New("invalid video form field")
			}
			value, err := readBounded(part, limit)
			if err != nil {
				return nil, err
			}
			if part.FileName() != "" {
				kind := http.DetectContentType(value)
				if (key != "input_reference" && key != "image") || (kind != "image/png" && kind != "image/jpeg" && kind != "image/webp") {
					return nil, errors.New("unsupported video input attachment")
				}
				fields[key] = "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(value)
			} else if key == "input_reference" && bytes.HasPrefix(bytes.TrimSpace(value), []byte("{")) {
				var reference map[string]any
				if json.Unmarshal(value, &reference) != nil {
					return nil, errors.New("invalid input_reference")
				}
				fields[key] = reference
			} else if key == "metadata" {
				var metadata map[string]any
				if json.Unmarshal(value, &metadata) != nil {
					return nil, errors.New("invalid video metadata")
				}
				fields[key] = metadata
			} else {
				fields[key] = string(value)
			}
		}
	default:
		return nil, errors.New("unsupported video content type")
	}
	if media == "application/json" && !json.Valid(body) {
		return nil, errors.New("invalid video JSON")
	}
	for _, key := range []string{"seconds", "size"} {
		if value, ok := fields[key]; ok {
			switch v := value.(type) {
			case json.Number:
				if key != "seconds" || len(v) > 256 {
					return nil, errors.New("invalid video billing field")
				}
			case string:
				if len(v) > 256 {
					return nil, errors.New("video billing field too long")
				}
			default:
				return nil, errors.New("invalid video billing field")
			}
		}
	}
	delete(fields, "wait")
	metadata, ok := fields["metadata"].(map[string]any)
	if !ok && fields["metadata"] != nil {
		return nil, errors.New("invalid video metadata")
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	// The broker reserves only the top-level seconds field. Never let a
	// plugin obtain a different duration from aliases or a frame count.
	if fields["duration"] != nil || fields["frames"] != nil || metadata["frames"] != nil || metadata["duration"] != nil {
		return nil, errors.New("use seconds for video duration")
	}
	hasFrame := false
	if metadata["first_frame_file_id"] != nil {
		return nil, errors.New("use input_reference.file_id")
	}
	if items, ok := metadata["content"].([]any); ok {
		for _, item := range items {
			obj, _ := item.(map[string]any)
			// Seedance reserves output tokens only. A reference video also
			// incurs input tokens whose duration we cannot verify at admission.
			_, hasVideoURL := obj["video_url"]
			if format == "seedance" && (hasVideoURL || obj["type"] == "video_url" || obj["role"] == "reference_video") {
				return nil, errors.New("Seedance video references are unsupported until input duration can be reserved")
			}
			if obj["role"] == "first_frame" {
				hasFrame = true
			}
			for _, kind := range []string{"image_url", "video_url", "audio_url"} {
				if obj[kind] == nil {
					continue
				}
				source, _ := obj[kind].(map[string]any)
				link, _ := source["url"].(string)
				if !safeImage(link) && !strings.HasPrefix(link, "data:video/") && !strings.HasPrefix(link, "data:audio/") {
					return nil, errors.New("invalid video media reference")
				}
			}
		}
	}
	for _, name := range []string{"input_reference", "image"} {
		ref, exists := fields[name]
		if !exists {
			continue
		}
		if hasFrame {
			return nil, errors.New("multiple first frames")
		}
		hasFrame = true
		if obj, ok := ref.(map[string]any); ok {
			if file, ok := obj["file_id"].(string); ok && validTaskID(file) && obj["image_url"] == nil && model == "MiniMax-H3" {
				metadata["first_frame_file_id"] = file
				delete(fields, name)
				continue
			}
			ref = obj["image_url"]
		}
		if obj, ok := ref.(map[string]any); ok {
			ref = obj["url"]
		}
		link, ok := ref.(string)
		if !ok || !safeImage(link) {
			return nil, errors.New("invalid video image reference")
		}
		items, ok := metadata["content"].([]any)
		if !ok && metadata["content"] != nil {
			return nil, errors.New("invalid video content")
		}
		metadata["content"] = append(items, map[string]any{"type": "image_url", "role": "first_frame", "image_url": map[string]string{"url": link}})
		delete(fields, name)
	}
	if format == "openai" {
		seconds, err := strconv.ParseInt(fmt.Sprint(fields["seconds"]), 10, 32)
		if err != nil || seconds < 1 {
			return nil, errors.New("authenticated video requires positive seconds")
		}
		for key := range fields {
			switch key {
			case "seconds", "size", "metadata", "input_reference", "prompt", "model":
			default:
				return nil, fmt.Errorf("unsupported video field %q", key)
			}
		}
	}
	var spec videospec.Spec
	switch {
	case format == "seedance":
		spec = videospec.Seedance
		if hasFrame {
			metadata["ratio"] = "adaptive"
		}
		if strings.Contains(model, "seedance-2-0") {
			spec = videospec.Seedance20
		}
		if metadata["watermark"] == nil {
			metadata["watermark"] = false
		}
	case format == "minimax" && model == "MiniMax-H3":
		spec = videospec.MiniMax
	case format == "bailian" && strings.HasPrefix(model, "happyhorse-"):
		spec = videospec.DashScope
	}
	if spec != nil {
		size, _ := fields["size"].(string)
		if tier := spec.Tier(size); tier != "" {
			if other, ok := metadata["resolution"]; ok && !strings.EqualFold(fmt.Sprint(other), tier) {
				return nil, errors.New("conflicting video resolution")
			}
			metadata["resolution"] = tier
		}
		seconds, status := spec.NormalizeSeconds(fmt.Sprint(fields["seconds"]))
		switch status {
		case videospec.SecondsRejected:
			return nil, errors.New("video duration out of range")
		case videospec.SecondsResolved:
			fields["seconds"] = seconds
		case videospec.SecondsVendorDecides:
			delete(fields, "seconds")
		}
	}
	for _, key := range []string{"seed", "camera_fixed", "output_format"} {
		value, present := fields[key]
		nested, exists := metadata[key]
		if !present && !exists {
			continue
		}
		if present && exists {
			return nil, errors.New("ambiguous video parameter")
		}
		if exists {
			value = nested
		}
		switch key {
		case "seed":
			if format == "minimax" || (format == "bailian" && model != "wan3.0-video" && model != "happyhorse-1.1") {
				return nil, errors.New("seed unsupported for this video model")
			}
			value, err = strconv.ParseInt(fmt.Sprint(value), 10, 64)
		case "camera_fixed":
			if format != "seedance" {
				return nil, errors.New("camera_fixed unsupported for this video model")
			}
			value, err = strconv.ParseBool(fmt.Sprint(value))
		case "output_format":
			if format != "seedance" || strings.Contains(model, "seedance-2-0") {
				return nil, errors.New("output_format unsupported for this video model")
			}
			if s, ok := value.(string); !ok || s == "" {
				return nil, errors.New("invalid output_format")
			}
		}
		if err != nil {
			return nil, errors.New("invalid video parameter")
		}
		metadata[key] = value
		delete(fields, key)
	}
	if s, ok := fields["seconds"].(string); ok {
		seconds, err := strconv.Atoi(s)
		if err != nil {
			return nil, errors.New("invalid video seconds")
		}
		fields["seconds"] = seconds
	}
	// Some TokenHub poll replies contain only token totals. Broker needs
	// seconds for its fallback, so require a duration it can read at admission.
	tokenHub := format == "vidu" || format == "pixverse" || (format == "minimax" && model != "MiniMax-H3")
	if tokenHub {
		seconds, err := strconv.Atoi(fmt.Sprint(fields["seconds"]))
		if err != nil || seconds < 1 {
			return nil, errors.New("TokenHub video requires positive seconds")
		}
		// Supply one explicit tier to the driver and to settlement even when
		// the terminal payload only contains TokenHub usage totals.
		tier := ""
		for idx, raw := range []any{fields["size"], fields["resolution"], metadata["resolution"]} {
			if raw == nil {
				continue
			}
			value := strings.ToLower(strings.TrimSpace(fmt.Sprint(raw)))
			if value == "" {
				continue
			}
			if _, _, pixels := videospec.ParsePixelSize(value); pixels && idx == 0 {
				continue
			}
			if _, e := strconv.Atoi(value); e == nil {
				value += "p"
			}
			if tier != "" && tier != value {
				return nil, errors.New("conflicting video resolution")
			}
			tier = value
		}
		if tier == "" {
			tier = "720p"
			if format == "minimax" {
				tier = "768p"
			}
		}
		if format == "minimax" || strings.HasSuffix(tier, "k") {
			tier = strings.ToUpper(tier)
		}
		metadata["resolution"] = tier
		delete(fields, "resolution")
	}
	if size, ok := fields["size"].(string); ok && size != "" && format != "openai" {
		if metadata["resolution"] == nil && strings.HasSuffix(strings.ToLower(size), "p") {
			metadata["resolution"] = size
		}
		if metadata["ratio"] == nil {
			if ratio := videoRatio(size, format, spec != nil); ratio != "" {
				metadata["ratio"] = ratio
			}
		}
	}
	// Set a concrete duration on the wire so token-only poll replies
	// can still be finalized with the same duration used at admission.
	if (format == "bailian" || format == "seedance") && fields["seconds"] == nil {
		fields["seconds"] = 5
	}
	if format == "bailian" {
		tier := "1080P"
		if value := metadata["resolution"]; value != nil {
			tier = strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(fmt.Sprint(value))), "P") + "P"
			if tier != "480P" && tier != "720P" && tier != "1080P" {
				return nil, errors.New("invalid Bailian resolution")
			}
		}
		metadata["resolution"] = tier
	}
	if len(metadata) > 0 {
		fields["metadata"] = metadata
	}
	payload, err := json.Marshal(fields)
	if int64(len(payload)) > limit {
		return nil, errors.New("video request exceeds size limit")
	}
	return payload, err
}

func safeImage(link string) bool {
	return strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "data:image/")
}

// Derive the expected vendor variant independently of the JS driver.
func horseVariant(payload []byte) string {
	var req struct {
		Metadata struct{ Content []struct{ Role string } }
	}
	if json.Unmarshal(payload, &req) == nil {
		for _, item := range req.Metadata.Content {
			switch item.Role {
			case "first_frame":
				return "-i2v"
			case "reference_image":
				return "-r2v"
			}
		}
	}
	return "-t2v"
}

// Match the legacy translators' nearest supported ratio for pixel sizes.
// Other drivers can enforce their own rules when there is no exact match.
func videoRatio(size, format string, nearest bool) string {
	w, h, ok := videospec.ParsePixelSize(size)
	if !ok {
		return ""
	}
	choices := [][2]int{{21, 9}, {16, 9}, {4, 3}, {1, 1}, {3, 4}, {9, 16}}
	if format == "bailian" && nearest {
		choices = append(choices, [2]int{4, 5}, [2]int{5, 4}, [2]int{9, 21})
	}
	target := float64(w) / float64(h)
	distance := math.MaxFloat64
	var result string
	for _, r := range choices {
		diff := math.Abs(target - float64(r[0])/float64(r[1]))
		if diff < distance && (nearest || diff == 0) {
			result = fmt.Sprintf("%d:%d", r[0], r[1])
			distance = diff
		}
	}
	return result
}

// VideoBillingRequest projects the same normalized fields used by dispatch.
// A nil projection leaves the original vendor rules in force. Never replace
// the request bytes used for signing, recovery or forwarding.
func (s *Shell) VideoBillingRequest(identity, model, ct string, body []byte, reserve bool) ([]byte, error) {
	v := s.config.Vendors[identity]
	if v.VideoFormat == "" {
		return nil, nil
	}
	wire := v.Models[model]
	payload, err := videoInput(ct, body, s.config.MaxBodyBytes, v.VideoFormat, wire)
	if err != nil {
		return nil, err
	}
	var req struct {
		Seconds  int64
		Size     string
		Metadata struct {
			Resolution string
			Content    []struct{ Role string }
		}
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	// Reference inputs and auto duration use the driver's maximum for
	// admission only. Never settle the maximum as delivered output.
	if reserve && (wire == "wan3.0-video" || wire == "happywan") {
		maximum := int64(30)
		if wire == "happywan" {
			maximum = 45
		}
		if req.Seconds == -1 {
			req.Seconds = maximum
		}
		for _, item := range req.Metadata.Content {
			if item.Role == "reference_video" {
				req.Seconds = maximum
			}
		}
	}
	if v.VideoFormat == "openai" && req.Size != "" {
		req.Metadata.Resolution = req.Size
	}
	return json.Marshal(map[string]any{"seconds": req.Seconds, "size": req.Metadata.Resolution})
}
