package teetls

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/google/uuid"
)

// One configured line represents one trusted Router tenant. Router owns end
// user authorization. The upstream New API token never crosses this boundary.
type LineConfig struct {
	AccessEnv     string
	TokenEnv      string
	ReadEnv       string
	AdminEnv      string
	Group         string
	JobsDirectory string
	MaxJobs       int
}

type lineRoute struct {
	vendor string
	ops    []string
}

// A request keeps its Shell and catalog together, including during an edit.
// The signer, proof cache, drain counters and New API line token live on Line.
type lineSnapshot struct {
	shell      *Shell
	catalog    map[string]lineRoute
	models     map[string]RuntimeModel
	pending    map[string]*pendingPrice
	unverified map[string]bool
}

func (l *Line) snapshot() lineSnapshot {
	if l.operator != nil {
		if live := l.operator.live.Load(); live != nil {
			return *live
		}
	}
	return lineSnapshot{shell: l.shell, catalog: l.catalog, models: l.staticModels}
}

type Line struct {
	quotes   quoteLog
	operator *runtimeAdmin
	drain    drainState
	*pluginHandler
	ctx            context.Context
	catalog        map[string]lineRoute
	staticModels   map[string]RuntimeModel
	readKey, admin string
	tokenVendor    string
	jobs           *lineJobs
}

func lineCatalog(c *Config) (map[string]lineRoute, error) {
	cfg := c.Line
	if (len(c.Vendors) == 0 && c.ChatModels == nil) || cfg == nil || cfg.TokenEnv == "" || cfg.AccessEnv == "" || cfg.Group == "" || c.PluginAccessEnv != "" || (cfg.AdminEnv == "") != (cfg.ReadEnv == "") || cfg.MaxJobs < 0 || cfg.MaxJobs > 100000 {
		return nil, errors.New("invalid Line credentials, limits or group")
	}
	routes := map[string]lineRoute{}
	for name, v := range c.Vendors {
		if !identifier.MatchString(name) || len(v.Models) == 0 {
			return nil, errors.New("invalid line vendor")
		}
		if v.Operations["/videos"] != "" && c.VideoReadySeconds < 30 {
			return nil, errors.New("video proof lifetime must cover poll/recovery")
		}
		if path := v.PluginPaths["/audio/speech"]; path != "" && (!validPath(path) || strings.HasPrefix(path, "/v1/proxy/") || !speechPluginPath.MatchString(path) || strings.Contains(path, "/./")) {
			return nil, errors.New("invalid speech plugin path")
		}
		if v.TokenEnv != "" || len(v.PluginModels) > 0 || v.PluginTokenEnv != "" {
			return nil, fmt.Errorf("use a single line credential for %s", name)
		}
		for model, wireName := range v.Models {
			base, alias, has := strings.Cut(model, "@")
			if _, dup := routes[model]; dup || base == "" || strings.TrimSpace(model) != model || (has && alias != v.publicIdentity(name)) || (wireName != model && !v.AllowConversion) {
				return nil, fmt.Errorf("ambiguous or invalid alias %q", model)
			}
			ops := v.Capabilities[model]
			if len(ops) == 0 && len(v.Operations) == 1 {
				for op := range v.Operations {
					ops = []string{op}
				}
			}
			if len(ops) == 0 {
				return nil, fmt.Errorf("missing capabilities for %s", model)
			}
			for _, op := range ops {
				switch op {
				case "/chat/completions", "/responses", "/messages", "/decisions", "/embeddings", "/images/generations", "/images/edits", "/audio/speech", "/audio/transcriptions", "/videos":
				default:
					return nil, fmt.Errorf("unsupported operation %q", op)
				}
				if v.Operations[op] == "" || op == "/videos" && cfg.JobsDirectory == "" {
					return nil, fmt.Errorf("incomplete line route %s %s", model, op)
				}
			}
			routes[model] = lineRoute{name, ops}
		}
		for model := range v.Capabilities {
			if v.Models[model] == "" {
				return nil, fmt.Errorf("undeclared model %q", model)
			}
		}
	}
	return routes, nil
}

func NewLine(ctx context.Context, c *Config, t *tee.TeeService) (*Line, error) {
	if err := validateSyncLine(c); err != nil {
		return nil, err
	}
	return buildLine(ctx, c, t, managedPricingPath)
}

func buildLine(ctx context.Context, c *Config, t *tee.TeeService, pricingPath string) (*Line, error) {
	routes, err := lineCatalog(c)
	if err != nil {
		return nil, err
	}
	s, err := NewShell(c)
	if err != nil {
		return nil, err
	}
	a := c.Line
	secret, read, admin := os.Getenv(a.AccessEnv), os.Getenv(a.ReadEnv), os.Getenv(a.AdminEnv)
	if a.ReadEnv != "" && read == "" || !distinctTokens(secret, os.Getenv(a.TokenEnv), read, admin) {
		return nil, errors.New("missing or reused supply line credentials")
	}
	p := &pluginHandler{shell: s, signer: t, secret: secret, proofs: make(map[string]cachedProof)}
	l := &Line{pluginHandler: p, ctx: ctx, catalog: routes, readKey: read, admin: admin}
	if err := l.initDrain(); err != nil {
		return nil, err
	}
	if c.operator != nil {
		if !distinctTokens(secret, os.Getenv(a.TokenEnv), read, admin, l.drain.key, c.operator.token) {
			return nil, errors.New("runtime requires independent admin token")
		}
		l.operator = c.operator
		l.publishCatalog(s, routes)
	} else if os.Getenv("TEETLS_INTERNAL_DIR") != "" {
		// Static managed Shell starts after provision verifies the image's
		// tariffs. New API can later return 200 with missing metadata tags.
		var baseline RuntimeConfig
		if err := baseline.loadBaseline(c, pricingPath); err != nil {
			return nil, err
		}
		if c.ChatModels != nil || len(baseline.Models) > 0 {
			l.staticModels = baseline.Models
		}
	}
	for vendor := range c.Vendors {
		l.tokenVendor = vendor
		break
	}
	return l, nil
}

func distinctTokens(access, token, read, admin string, extra ...string) bool {
	if len(access) < 32 || token == "" || (read != "" || admin != "") && (len(read) < 32 || admin == "") {
		return false
	}
	seen := make(map[string]bool)
	for _, key := range append([]string{access, token, read, admin}, extra...) {
		if key == "" {
			continue
		}
		id := strings.TrimPrefix(key, "sk-")
		if id == "" || strings.ContainsAny(key, " \t\r\n") || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func lineJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func authorized(r *http.Request, key string) bool {
	return key != "" && len(r.Header.Values("Authorization")) == 1 && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) == 1
}

func (l *Line) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	path := r.URL.Path
	management := l.operator != nil && (path == "/internal/config" || strings.HasPrefix(path, "/internal/vendors/") || strings.HasPrefix(path, "/internal/models/"))
	if r.URL.RawPath != "" || !validPath(path) || len(r.Header.Values("Content-Type")) > 1 {
		if management {
			rejectEdit(w, 400, "invalid_request")
		} else {
			w.WriteHeader(400)
		}
		return
	}
	if management {
		l.manage(w, r)
		return
	}
	if path == "/internal/drain-status" || path == "/internal/drain" {
		l.drainControl(w, r)
		return
	}
	if r.Method == http.MethodGet {
		switch path {
		case "/v1/quote":
			legacy := true
			if ver := r.URL.Query().Get("report_data_version"); ver != "" {
				if ver != "2" {
					w.WriteHeader(400)
					return
				}
				q, sig := l.signer.GetStateQuote()
				if q == "" || len(sig) != 65 {
					w.WriteHeader(404)
					return
				}
				writeQuote(w, q, sig)
				return
			}
			if param := r.URL.Query().Get("legacy"); param != "" {
				var err error
				legacy, err = strconv.ParseBool(param)
				if err != nil {
					w.WriteHeader(400)
					return
				}
			}
			writeQuote(w, l.signer.GetQuote(legacy), l.signer.GetQuoteSignature(legacy))
			return
		case "/v1/e2ee/pubkey":
			b64 := base64.RawURLEncoding
			lineJSON(w, map[string]any{"v": wire.Version, "kem_id": wire.KEMID, "enc_pub": b64.EncodeToString(l.signer.EncPublicKey), "key_id": b64.EncodeToString(l.signer.KeyID), "signer_address": l.signer.Address.Hex()})
			return
		}
		if id, ok := strings.CutPrefix(path, "/v1/signature/"); ok {
			if id == "" || strings.Contains(id, "/") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if l.jobProof(w, id) {
				return
			}
			l.track(&l.drain.reads, 1)
			defer l.track(&l.drain.reads, -1)
			l.serveProof(w, id)
			return
		}
	}
	if r.Method == http.MethodGet {
		switch path {
		case "/api/pricing":
			l.meta(w, r)
			return
		case "/api/log/", "/api/task":
			if !authorized(r, l.readKey) {
				w.WriteHeader(401)
				return
			}
			l.track(&l.drain.reads, 1)
			defer l.track(&l.drain.reads, -1)
			l.meta(w, r)
			return
		}
	}
	if !authorized(r, l.secret) {
		w.WriteHeader(401)
		return
	}
	if l.jobs == nil && jobPath(path) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		switch path {
		case "/api/usage/token/", "/v1/models":
			l.track(&l.drain.reads, 1)
			defer l.track(&l.drain.reads, -1)
			l.meta(w, r)
			return
		}
		if l.readJob(w, r) {
			return
		}
	}
	if strings.HasPrefix(path, "/v1/proxy/") || r.Method != http.MethodPost || !strings.HasPrefix(path, "/v1/") && !strings.HasSuffix(path, "/v1/audio/speech") {
		w.WriteHeader(404)
		return
	}
	if !l.admit() {
		lineFailure(w, http.StatusServiceUnavailable, "teetls_draining", "", false)
		return
	}
	defer l.track(&l.drain.requests, -1)
	l.submit(w, r)
}

func writeQuote(w http.ResponseWriter, q string, sig []byte) {
	if len(sig) != 65 || q == "" {
		w.WriteHeader(503)
		return
	}
	w.Header().Set("ZG-Quote-Signature", hexutil.Encode(sig))
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, q)
}

var speechPluginPath = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)*/v1/audio/speech$`)

var safeLineID = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,256}$`)

func lineRequestID(header http.Header) string {
	if values := header.Values("X-Oneapi-Request-Id"); len(values) == 1 && safeLineID.MatchString(values[0]) {
		return values[0]
	}
	return ""
}

// Never forward vendor error bodies. They can contain credentials or plaintext.
func lineFailure(w http.ResponseWriter, status int, code string, id string, received bool) {
	if id != "" {
		w.Header().Set("X-Oneapi-Request-Id", id)
	}
	w.Header().Del("ZG-Res-Key")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	lineJSON(w, map[string]any{"error": map[string]any{"code": code, "message": http.StatusText(status), "upstream_response_received": received}})
}

func matchesUpstream(h http.Header, vendor string) bool {
	values := h.Values("X-0G-Upstream")
	return len(values) == 0 || len(values) == 1 && values[0] == vendor
}

func (l *Line) submit(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.URL.Path, "/v1")
	pluginPath := ""
	if r.URL.Path != "/v1/audio/speech" && strings.HasSuffix(r.URL.Path, "/v1/audio/speech") {
		pluginPath = r.URL.Path
		op = "/audio/speech"
	}
	async := op == "/async/images/generations" || op == "/async/images/edits"
	if async {
		op = strings.TrimPrefix(op, "/async")
		if l.jobs == nil {
			w.WriteHeader(404)
			return
		}
	}
	snapshot := l.snapshot()
	cfg := snapshot.shell.config
	raw, err := readBounded(r.Body, cfg.MaxBodyBytes)
	if err != nil {
		w.WriteHeader(413)
		return
	}
	ct := r.Header.Get("Content-Type")
	media, _, _ := mime.ParseMediaType(ct)
	data := raw
	var seal *sealedTurn
	if media == "application/json" {
		data, ct, seal, err = l.openTurn(op, raw, async)
		if err != nil {
			if errors.Is(err, errStaleKey) {
				// The Gateway only re-seals on this message prefix. This request
				// has not been dispatched, so retrying with a verified key is safe.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				lineJSON(w, map[string]any{"error": map[string]any{
					"type": "invalid_request_error", "code": "e2ee_key_mismatch",
					"message":                    "e2ee_key_mismatch: refresh the quote and re-seal the request",
					"upstream_response_received": false,
				}})
			} else {
				w.WriteHeader(400)
			}
			return
		}
	} else if media != "multipart/form-data" || !(op == "/videos" || op == "/audio/transcriptions" || op == "/images/edits") {
		w.WriteHeader(415)
		return
	}
	model, err := requestModel(ct, data, op)
	if errors.Is(err, errToolCacheControl) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		lineJSON(w, map[string]any{"error": map[string]any{
			"type": "invalid_request_error", "code": "unsupported_tool_cache_control",
			"param": "tools[].cache_control", "message": errToolCacheControl.Error(), "upstream_response_received": false,
		}})
		return
	}
	if errors.Is(err, errAsyncRequest) {
		lineFailure(w, http.StatusBadRequest, "async_not_supported", "", false)
		return
	}
	if err != nil {
		w.WriteHeader(400)
		return
	}
	route, ok := snapshot.catalog[model]
	v := cfg.Vendors[route.vendor]
	identity := v.publicIdentity(route.vendor)
	if !ok || !slices.Contains(route.ops, op) || !matchesUpstream(r.Header, identity) {
		w.WriteHeader(403)
		return
	}
	if cfg.operator != nil {
		if g := cfg.operator.grantSnapshot()[route.vendor]; !g.Allowed || !g.Fresh(time.Now()) {
			lineFailure(w, 503, "vendor_unavailable", "", false)
			return
		}
	}
	// The policy names a public vendor, not an internal channel.
	if seal != nil && seal.route != nil && seal.route.Vendor != identity {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if pluginPath != "" && v.PluginPaths[op] != pluginPath {
		w.WriteHeader(404)
		return
	}
	req := r.Clone(r.Context())
	req.URL, _ = url.Parse(v.Origin + op)
	req.Header.Set("Content-Type", ct)
	req.Body = io.NopCloser(bytes.NewReader(data))
	id := uuid.NewString()
	req.Header.Set("X-0G-Local-Proof-Key", id)
	req.Header.Del("X-0G-Local-Job")
	if async {
		if !validAsyncImageFormat(ct, data, v.InlineImage && op == "/images/generations") {
			lineFailure(w, 400, "unsupported_async_image_format", "", false)
			return
		}
		l.enqueueImage(w, req, route.vendor, model, id, digest(raw), seal)
		return
	}
	if op == "/videos" {
		if !l.jobs.reserve() {
			w.WriteHeader(503)
			return
		}
		defer l.jobs.release()
	}
	if !l.reserveProof(time.Now()) {
		w.WriteHeader(503)
		return
	}
	published := false
	defer func() {
		if !published {
			l.releaseProof()
		}
	}()
	var fp string
	resp, err := snapshot.shell.Forward(req, route.vendor, model, func(s string) { fp = s })
	if err != nil {
		status := 502
		if e, ok := err.(interface{ Status() int }); ok && (e.Status() == 400 || e.Status() == 503) {
			status = e.Status()
		}
		var received upstreamResponseError
		if errors.As(err, &received) {
			lineFailure(w, 502, "upstream_response_unverified", received.requestID, true)
		} else {
			lineFailure(w, status, "relay_failed", "", false)
		}
		return
	}
	defer resp.Body.Close()
	rid := lineRequestID(resp.Header)
	if rid != "" {
		w.Header().Set("X-Oneapi-Request-Id", rid)
	}
	copySelected(w.Header(), resp.Header, "Retry-After")
	if resp.StatusCode/100 != 2 {
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = 502
		}
		lineFailure(w, status, "upstream_rejected", rid, true)
		return
	}
	publish := func(sum, text string) error {
		proof, err := makeProof(l.signer, digest(raw), sum, identity, fp, text)
		if err != nil {
			return err
		}
		l.storeProof(id, proof, seal != nil)
		published = true
		return nil
	}
	stream := isStream(resp.Header.Get("Content-Type"))
	if op == "/chat/completions" || op == "/messages" || op == "/responses" {
		var input struct{ Stream bool }
		if json.Unmarshal(data, &input) != nil || input.Stream != stream {
			lineFailure(w, 502, "unexpected_response_format", rid, true)
			return
		}
	}
	w.Header().Set("ZG-Res-Key", id)
	copySelected(w.Header(), resp.Header, "Content-Type")
	if stream {
		l.track(&l.drain.streams, 1)
		defer l.track(&l.drain.streams, -1)
		l.sendStream(w, resp, seal, publish)
		return
	}
	b, err := readBounded(resp.Body, cfg.MaxBodyBytes)
	var text string
	if err == nil && seal != nil {
		b, text, err = seal.single(b)
	}
	if err == nil && op == "/videos" {
		b, err = l.registerVideo(b, route.vendor, model, id, digest(raw), rid)
	}
	if err != nil || publish(digest(b), text) != nil {
		lineFailure(w, 502, "response_delivery_failed", rid, true)
		return
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)
}
