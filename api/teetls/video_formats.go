package teetls

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Poll replies carry different status and asset fields even when the frontend
// uses the same OpenAI video API. Only inspect the configured dialect.
type videoReply struct {
	id        string
	completed bool
	video     string
	lastFrame string
}

func videoResponse(format string, data []byte) (videoReply, error) {
	var obj map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !json.Valid(data) || decoder.Decode(&obj) != nil || obj == nil {
		return videoReply{}, errors.New("invalid task JSON")
	}
	field := func(keys ...string) string {
		var value any = obj
		for _, key := range keys {
			parent, _ := value.(map[string]any)
			value = parent[key]
		}
		switch v := value.(type) {
		case string:
			return v
		case json.Number:
			return v.String()
		}
		return ""
	}
	var out videoReply
	switch format {
	case "openai":
		out.id, _ = obj["id"].(string)
		if !validTaskID(out.id) {
			return videoReply{}, errors.New("invalid video id")
		}
		switch field("status") {
		case "completed":
			out.completed = true
		case "queued", "in_progress", "failed", "cancelled", "canceled", "expired":
		default:
			return videoReply{}, errors.New("invalid video status")
		}
	case "bailian":
		out.id = field("output", "task_id")
		out.completed = field("output", "task_status") == "SUCCEEDED"
		out.video = field("output", "video_url")
		if out.video == "" {
			out.video = field("output", "results", "video_url")
		}
	case "seedance":
		out.id = field("id")
		out.completed = field("status") == "succeeded"
		out.video = field("content", "video_url")
		out.lastFrame = field("content", "last_frame_url")
	case "minimax":
		out.id = field("task_id")
		if out.id == "" {
			out.id = field("task", "task_id")
			if out.id == "" {
				out.id = field("task", "id")
			}
		}
		out.completed = field("task", "status") == "succeeded"
		out.video = field("task", "content", "url")
	case "pixverse":
		out.id = field("Resp", "video_id")
		code := field("ErrCode")
		if code != "" && code != "0" {
			return videoReply{}, errors.New("video vendor rejected request")
		}
		out.completed = field("Resp", "status") == "1"
		out.video = field("Resp", "url")
	case "", "vidu":
		out.id = field("task_id")
		if out.id == "" {
			out.id = field("id")
		}
		out.completed = field("state") == "success" || field("status") == "completed"
		creations, _ := obj["creations"].([]any)
		if len(creations) > 0 {
			first, _ := creations[0].(map[string]any)
			out.video, _ = first["url"].(string)
		}
	default:
		return videoReply{}, fmt.Errorf("unknown video format %q", format)
	}
	return out, nil
}
