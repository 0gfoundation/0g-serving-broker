package teetls

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

var endpointOps = map[string]string{
	"openai": "/chat/completions", "anthropic": "/messages", "openai-response": "/responses",
	"image-edit": "/images/edits", "image-generation": "/images/generations", "openai-video": "/videos",
	"audio-speech": "/audio/speech", "audio-transcription": "/audio/transcriptions", "embedding": "/embeddings", "decisions": "/decisions",
}

func (l *Line) meta(w http.ResponseWriter, r *http.Request) {
	// All channels use the same immutable New API tenant and token.
	cfg := l.shell.config
	path := r.URL.Path
	token := l.shell.tokens[l.tokenVendor]
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	if cfg.ChatModels != nil && len(l.snapshot().catalog) == 0 {
		switch path {
		case "/v1/models":
			lineJSON(w, map[string]any{"object": "list", "data": []string{}})
			return
		case "/api/pricing":
			lineJSON(w, map[string]any{"success": true, "group_ratio": map[string]int{cfg.Line.Group: 1}, "data": []string{}, "supported_endpoint": fields{}})
			return
		}
	}
	name := ""
	switch path {
	case "/api/usage/token/", "/api/log/":
		name, err = l.tokenName(r, l.tokenVendor)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		if path == "/api/usage/token/" {
			lineJSON(w, map[string]any{"code": true, "data": map[string]string{"name": name}})
			return
		}
		if !validLogQuery(q, name) {
			w.WriteHeader(400)
			return
		}
		q.Set("token_name", name)
		token = l.admin
	case "/api/task":
		job, ok := l.jobs.get(q.Get("task_id"))
		if !ok || !job.Video || len(q) != 3 || q.Get("p") != "1" || q.Get("page_size") != "20" || len(q["task_id"])+len(q["p"])+len(q["page_size"]) != 3 {
			w.WriteHeader(404)
			return
		}
		token = l.admin
	case "/api/pricing":
		token = ""
		q = nil
	case "/v1/models":
		q = nil
	default:
		w.WriteHeader(404)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), "GET", cfg.NewAPI+path, nil)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	req.URL.RawQuery = q.Encode()
	start := l.liveCatalog()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := l.shell.client.Do(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		w.WriteHeader(502)
		return
	}
	data, err := readBounded(resp.Body, 8<<20)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	result, err := l.filterResponse(path, data, name, q, start)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	lineJSON(w, result)
}

type fields map[string]json.RawMessage

func only(obj fields, keys string) fields {
	dst := fields{}
	for _, k := range strings.Fields(keys) {
		if raw, ok := obj[k]; ok {
			dst[k] = raw
		}
	}
	return dst
}
func str(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }

// Configure writes options and tags separately. Publish both from one
// snapshot, including when a read started before the price edit finished.
// After a lost acknowledgement the relay can already be serving the entire
// target. Accept that quote only when every Router price field matches.
func (s lineSnapshot) chatQuote(alias string, row fields) quoteState {
	m, ok := s.models[alias]
	if !ok {
		return quoteMissing
	}
	var mode string
	if string(row["quota_type"]) != "0" ||
		(row["billing_mode"] != nil && json.Unmarshal(row["billing_mode"], &mode) != nil) || mode != "" {
		return quoteBilling
	}
	matches := func(price RuntimePrice, tags string) bool {
		var input, output float64
		var actual string
		return json.Unmarshal(row["model_ratio"], &input) == nil && input == price.Ratio &&
			json.Unmarshal(row["completion_ratio"], &output) == nil && output == *price.Completion &&
			(row["tags"] == nil || json.Unmarshal(row["tags"], &actual) == nil) && actual == tags
	}
	t, err := m.Pricing.Tariff(m.Capabilities)
	if err != nil {
		return quoteUnverified
	}
	if matches(m.Pricing, t.Tags) {
		return quoteMatched
	}
	if target, pending := s.pending[alias]; pending {
		next, err := target.Tariff(m.Capabilities)
		// A partial public response can omit all tags. Only Configure can
		// confirm removal of the last tag, even if both ratios match.
		if err == nil && (next.Tags != "" || t.Tags == "" && len(target.removed) == 0) && matches(target.RuntimePrice, next.Tags) {
			return quotePending
		}
		if previous := target.observed.Load(); previous != nil {
			price, err := previous.Tariff(m.Capabilities)
			if err == nil && matches(*previous, price.Tags) {
				return quotePrevious
			}
		}
	}
	// With no confirmed baseline there is no safe fallback. A failed
	// subsequent edit may already have replaced the pending target.
	if s.unverified[alias] {
		return quoteUnverified
	}
	row["model_ratio"], _ = json.Marshal(m.Pricing.Ratio)
	row["completion_ratio"], _ = json.Marshal(m.Pricing.Completion)
	row["tags"], _ = json.Marshal(t.Tags)
	return quoteFallback
}

func (l *Line) filter(path string, raw []byte, name string, q url.Values) (any, error) {
	return l.filterResponse(path, raw, name, q, l.liveCatalog())
}

func (l *Line) filterResponse(path string, raw []byte, name string, q url.Values, start *lineSnapshot) (any, error) {
	bad := errors.New("invalid New API metadata")
	var obj fields
	if json.Unmarshal(raw, &obj) != nil {
		return nil, bad
	}
	if path == "/api/log/" || path == "/api/task" {
		var page struct {
			Total int      `json:"total"`
			Items []fields `json:"items"`
		}
		if string(obj["success"]) != "true" || json.Unmarshal(obj["data"], &page) != nil {
			return nil, bad
		}
		for i, item := range page.Items {
			if path == "/api/task" {
				if str(item["task_id"]) != q.Get("task_id") {
					return nil, bad
				}
				row := only(item, "task_id status quota finish_time")
				if str(item["fail_reason"]) != "" {
					row["fail_reason"] = json.RawMessage(`"video_task_failed"`)
				}
				page.Items[i] = row
			} else {
				if str(item["token_name"]) != name || q.Get("request_id") != "" && q.Get("request_id") != str(item["request_id"]) {
					return nil, bad
				}
				row := only(item, "request_id quota model_name created_at channel channel_name prompt_tokens completion_tokens token_name")
				var extra fields
				if json.Unmarshal([]byte(str(item["other"])), &extra) == nil {
					filtered, _ := json.Marshal(only(extra, "cache_tokens cache_creation_tokens ws is_task matched_tier model_price group_ratio"))
					row["other"], _ = json.Marshal(string(filtered))
				}
				page.Items[i] = row
			}
		}
		return map[string]any{"success": true, "data": page}, nil
	}
	var rows []fields
	if json.Unmarshal(obj["data"], &rows) != nil || rows == nil {
		return nil, bad
	}
	snapshot := l.snapshot()
	out := make([]fields, 0, len(rows))
	if path == "/v1/models" {
		for _, row := range rows {
			if _, ok := snapshot.catalog[str(row["id"])]; ok {
				out = append(out, only(row, "id object created"))
			}
		}
		return map[string]any{"object": "list", "data": out}, nil
	}
	group := l.shell.config.Line.Group
	var ratios map[string]float64
	var endpoints map[string]fields
	if string(obj["success"]) != "true" || json.Unmarshal(obj["group_ratio"], &ratios) != nil || ratios[group] <= 0 {
		return nil, bad
	}
	if snapshot.models != nil && ratios[group] != 1 {
		return nil, bad
	}
	if obj["supported_endpoint"] != nil && json.Unmarshal(obj["supported_endpoint"], &endpoints) != nil {
		return nil, bad
	}
	visible := map[string]fields{}
	states := map[string]quoteState{}
	for alias := range snapshot.models {
		if _, ok := snapshot.catalog[alias]; ok {
			states[alias] = quoteMissing
		}
	}
	for _, item := range rows {
		alias := str(item["model_name"])
		if state, tracked := states[alias]; tracked {
			if state == quoteMissing {
				states[alias] = quoteInvisible
			} else {
				states[alias] = quoteDuplicate
			}
		}
	}
	for _, item := range rows {
		alias := str(item["model_name"])
		route, ok := snapshot.catalog[alias]
		if !ok || states[alias] == quoteDuplicate {
			continue
		}
		var groups, types []string
		if json.Unmarshal(item["enable_groups"], &groups) != nil || json.Unmarshal(item["supported_endpoint_types"], &types) != nil {
			return nil, bad
		}
		if !slices.Contains(groups, group) && !slices.Contains(groups, "all") {
			continue
		}
		row := only(item, "model_name description tags quota_type model_price model_ratio completion_ratio billing_mode")
		var allowed []string
		for _, kind := range types {
			op := endpointOps[kind]
			endpoint := endpoints[kind]
			plugin := snapshot.shell.config.Vendors[route.vendor].PluginPaths["/audio/speech"]
			// Router dispatches speech to the advertised path. A named
			// endpoint alone cannot authorize a different plugin prefix.
			path, method := str(endpoint["path"]), str(endpoint["method"])
			// Ignore stale New API metadata that maps a synchronous name
			// to an asynchronous endpoint, including custom speech aliases.
			if l.jobs == nil && (jobPath(op) || jobPath(path)) {
				continue
			}
			if op == "/audio/speech" || strings.HasSuffix(path, "/v1/audio/speech") {
				if method != "" && !strings.EqualFold(method, http.MethodPost) {
					continue
				}
				if path != "" && path != "/v1/audio/speech" {
					if path != plugin || !strings.EqualFold(method, http.MethodPost) {
						continue
					}
					op = "/audio/speech"
				} else if op != "/audio/speech" {
					continue
				}
			}
			if op == "" || !slices.Contains(route.ops, op) {
				continue
			}
			allowed = append(allowed, kind)
		}
		if len(allowed) == 0 {
			continue
		}
		_, tracked := states[alias]
		if snapshot.models != nil && (tracked || snapshot.shell.config.ChatModels != nil) {
			if !slices.Contains(allowed, "openai") {
				continue
			}
			state := snapshot.chatQuote(alias, row)
			states[alias] = state
			switch state {
			case quoteMatched, quotePending, quotePrevious, quoteFallback:
			default:
				continue
			}
		}
		for _, kind := range allowed {
			if endpoint := endpoints[kind]; endpoint != nil {
				visible[kind] = only(endpoint, "path method")
			}
		}
		row["enable_groups"], _ = json.Marshal([]string{group})
		row["supported_endpoint_types"], _ = json.Marshal(allowed)
		if l.jobs != nil && slices.Contains(allowed, "image-generation") {
			row["async_images"] = json.RawMessage("true")
		}
		out = append(out, row)
	}
	if snapshot.models != nil {
		l.observeQuotes(start, states)
	}
	return map[string]any{"success": true, "group_ratio": map[string]float64{group: ratios[group]}, "data": out, "supported_endpoint": visible}, nil
}

// ModelEndpoints translates a validated route into New API model metadata.
func ModelEndpoints(v Vendor, model string) (map[string]string, error) {
	ops := v.Capabilities[model]
	if len(ops) == 0 && len(v.Operations) == 1 {
		for op := range v.Operations {
			ops = []string{op}
		}
	}
	out := map[string]string{}
	for key, op := range endpointOps {
		if slices.Contains(ops, op) {
			out[key] = "/v1" + op
		}
	}
	if len(out) == 0 || len(out) != len(ops) {
		return nil, errors.New("invalid model endpoints")
	}
	return out, nil
}
