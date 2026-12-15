package teetls

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Plugin routes are reserved for a trusted Router charging its own ledger.
// They don't register as a native Compute service or consume a user's escrow.
type pluginHandler struct {
	allowed   map[string]bool
	shell     *Shell
	signer    *tee.TeeService
	secret    string
	mu        sync.Mutex
	proofs    map[string]cachedProof
	reserved  int
	nextSweep time.Time
	namesMu   sync.Mutex
	names     map[string]tokenName
}

type cachedProof struct {
	body    []byte
	expires time.Time
}

func (s *Shell) WithPluginRoutes(broker http.Handler, signer *tee.TeeService, hosts map[string]map[string]bool) http.Handler {
	if s.config.PluginAccessEnv == "" {
		return broker
	}
	secret := os.Getenv(s.config.PluginAccessEnv)
	if len(secret) < 32 {
		panic("TeeTLS plugin access token missing or too short")
	}
	handlers := make(map[string]*pluginHandler, len(hosts))
	for host, allowed := range hosts {
		if len(allowed) > 0 {
			handlers[host] = &pluginHandler{shell: s, signer: signer, secret: secret, allowed: allowed, proofs: make(map[string]cachedProof)}
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", broker)
	mux.HandleFunc("/teetls/", func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		handler := handlers[strings.ToLower(strings.TrimSuffix(host, "."))]
		if handler == nil {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
	return mux
}

func (p *pluginHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/teetls/")
	vendor, suffix, _ := strings.Cut(path, "/")
	channel, exists := p.shell.config.Vendors[vendor]
	exists = exists && p.allowed[vendor]
	if r.Method == http.MethodGet && exists && len(channel.PluginModels) > 0 && (suffix == "api/usage/token/" || suffix == "api/pricing" || suffix == "api/log/" || suffix == "v1/models") {
		p.metadata(w, r, vendor, suffix)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+p.secret)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if id, ok := strings.CutPrefix(path, "signature/"); ok && r.Method == http.MethodGet {
		p.mu.Lock()
		proof, found := p.proofs[id]
		p.mu.Unlock()
		if !found || !time.Now().Before(proof.expires) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(proof.body)
		return
	}
	op, ok := strings.CutPrefix(suffix, "v1")
	if channel.PluginPaths["/audio/speech"] == "/"+suffix {
		op, ok = "/audio/speech", true
	}
	if !ok || !exists || r.Method != http.MethodPost || (op != "/audio/speech" && op != "/responses" && op != "/chat/completions") || channel.Operations[op] == "" {
		http.NotFound(w, r)
		return
	}
	data, err := readBounded(r.Body, p.shell.config.MaxBodyBytes)
	if err != nil {
		w.WriteHeader(413)
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields["_e2ee"] != nil {
		http.Error(w, "expected unsealed JSON", 400)
		return
	}
	var model string
	if json.Unmarshal(fields["model"], &model) != nil || !slices.Contains(channel.PluginModels, model) {
		w.WriteHeader(403)
		return
	}
	if !p.reserveProof(time.Now()) {
		http.Error(w, "proof cache full", http.StatusServiceUnavailable)
		return
	}
	published := false
	defer func() {
		if !published {
			p.releaseProof()
		}
	}()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		w.WriteHeader(500)
		return
	}
	id := hex.EncodeToString(nonce[:])
	request := r.Clone(r.Context())
	request.Header.Set("X-0G-Local-Proof-Key", id)
	request.Header.Del("X-0G-Local-Job")
	request.URL, _ = url.Parse(channel.Origin + op)
	request.Body = io.NopCloser(bytes.NewReader(data))
	var fp string
	resp, err := p.shell.forward(request, vendor, model, func(value string) { fp = value }, p.shell.pluginTokens[vendor])
	if err != nil {
		if e, ok := err.(interface{ Status() int }); ok && (e.Status() == 400 || e.Status() == 503) {
			http.Error(w, err.Error(), e.Status())
			return
		}
		http.Error(w, "upstream evidence unavailable", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		w.WriteHeader(resp.StatusCode)
		return
	}
	if op == "/chat/completions" || op == "/responses" {
		var requested bool
		if fields["stream"] != nil {
			_ = json.Unmarshal(fields["stream"], &requested)
		}
		if requested != isStream(resp.Header.Get("Content-Type")) {
			http.Error(w, "upstream stream mode mismatch", 502)
			return
		}
	}
	copySelected(w.Header(), resp.Header, "Content-Type", "X-Oneapi-Request-Id")
	w.Header().Set("ZG-Res-Key", id)
	stream := isStream(resp.Header.Get("Content-Type"))
	if stream {
		// The shell holds the terminal event until evidence and cache publication succeed.
		verified, ok := resp.Body.(*verifiedBody)
		if !ok {
			w.Header().Del("ZG-Res-Key")
			w.WriteHeader(502)
			return
		}
		verified.beforeRelease = func(sum string) error {
			if !p.sign(id, digest(data), sum, vendor, fp) {
				return errors.New("stream signature failed")
			}
			published = true
			return nil
		}
		buf := make([]byte, 32<<10)
		for {
			n, err := verified.Read(buf)
			if n > 0 {
				if _, writeErr := w.Write(buf[:n]); writeErr != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			if err == io.EOF {
				return
			}
			if err != nil {
				_, _ = io.WriteString(w, "\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"stream_unverified\",\"message\":\"Stream verification failed\"}}\n\n")
				return
			}
		}
	}
	var body []byte
	body, err = readBounded(resp.Body, p.shell.config.MaxBodyBytes)
	if err != nil {
		w.Header().Del("ZG-Res-Key")
		w.WriteHeader(502)
		return
	}
	if !p.sign(id, digest(data), digest(body), vendor, fp) {
		w.Header().Del("ZG-Res-Key")
		w.WriteHeader(502)
		return
	}
	published = true
	_, _ = w.Write(body)
}

// The router authenticates discovery and token lookup with its line secret.
// New API authenticates the separate read-only log credential.
func (p *pluginHandler) metadata(w http.ResponseWriter, r *http.Request, vendor, path string) {
	target := p.shell.config.NewAPI + "/" + path
	auth := r.Header.Get("Authorization")
	var name string
	switch path {
	case "v1/models", "api/usage/token/":
		if subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+p.secret)) != 1 {
			w.WriteHeader(401)
			return
		}
		auth = "Bearer " + p.shell.pluginTokens[vendor]
		if path == "api/usage/token/" {
			name, err := p.tokenName(r, vendor)
			if err != nil {
				w.WriteHeader(502)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": true, "data": map[string]string{"name": name}})
			return
		}
	case "api/log/":
		if auth == "" {
			w.WriteHeader(401)
			return
		}
		var err error
		name, err = p.tokenName(r, vendor)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || !validLogQuery(query, name) {
			w.WriteHeader(400)
			return
		}
		query.Set("token_name", name)
		target += "?" + query.Encode()
	default:
		auth = ""
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := p.shell.client.Do(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		w.WriteHeader(resp.StatusCode)
		return
	}
	data, err := readBounded(resp.Body, 8<<20)
	if err != nil || !json.Valid(data) {
		w.WriteHeader(502)
		return
	}
	if path == "api/log/" {
		var page struct {
			Success bool
			Data    struct {
				Items []struct {
					Token string `json:"token_name"`
				}
			}
		}
		if json.Unmarshal(data, &page) != nil || !page.Success {
			w.WriteHeader(502)
			return
		}
		for _, item := range page.Data.Items {
			if item.Token != name {
				w.WriteHeader(502)
				return
			}
		}
	}
	if path == "api/pricing" {
		data, err = linePricing(data, vendor, p.shell.config.Vendors[vendor])
		if err != nil {
			w.WriteHeader(502)
			return
		}
	}
	if path == "v1/models" {
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(data, &list) != nil {
			w.WriteHeader(502)
			return
		}
		allowed := list.Data[:0]
		for _, item := range list.Data {
			if slices.Contains(p.shell.config.Vendors[vendor].PluginModels, item.ID) {
				allowed = append(allowed, item)
			}
		}
		list.Data = allowed
		data, _ = json.Marshal(list)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// Reserve before a billable call. In-flight reservations have no expiry;
// the handler releases one on every exit, including errors and disconnects.
func (p *pluginHandler) reserveProof(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	limit := p.shell.config.MaxCachedProofs
	if limit == 0 {
		limit = 65536
	}
	if !now.Before(p.nextSweep) {
		for id, proof := range p.proofs {
			if !now.Before(proof.expires) {
				delete(p.proofs, id)
			}
		}
		p.nextSweep = now.Add(time.Second)
	}
	if len(p.proofs)+p.reserved >= limit {
		return false
	}
	p.reserved++
	return true
}
func (p *pluginHandler) releaseProof() { p.mu.Lock(); p.reserved--; p.mu.Unlock() }

func (p *pluginHandler) sign(id, requestHash, responseHash, vendor, fp string) bool {
	if _, ok := tee.NormalizeCertFingerprint(fp); !ok {
		return false
	}
	text := tee.FormatRoutingProofText(requestHash, responseHash, "centralized", vendor, fp)
	sig, err := p.signer.SignHash(accounts.TextHash([]byte(text)))
	if err != nil || len(sig) != 65 {
		return false
	}
	if sig[64] < 2 {
		sig[64] += 27
	}
	data, err := json.Marshal(map[string]string{"text": text, "signature": hexutil.Encode(sig),
		"signing_address": p.signer.Address.Hex(), "signing_algo": "ecdsa", "provider_identity": vendor,
		"provider_type": "centralized", "tls_cert_fingerprint": fp})
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.reserved--
	p.proofs[id] = cachedProof{body: data, expires: now.Add(20 * time.Minute)}
	return true
}

type tokenName struct {
	name    string
	expires time.Time
}

// Cache only the name. Never expose the internal line credential or quota.
func (p *pluginHandler) tokenName(r *http.Request, vendor string) (string, error) {
	p.namesMu.Lock()
	defer p.namesMu.Unlock()
	if hit := p.names[vendor]; time.Now().Before(hit.expires) {
		return hit.name, nil
	}
	req, err := http.NewRequestWithContext(r.Context(), "GET", p.shell.config.NewAPI+"/api/usage/token/", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+p.shell.pluginTokens[vendor])
	resp, err := p.shell.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		Code bool
		Data struct{ Name string }
	}
	data, err := readBounded(resp.Body, 64<<10)
	if resp.StatusCode != 200 || err != nil || json.Unmarshal(data, &result) != nil || !result.Code || strings.TrimSpace(result.Data.Name) == "" {
		return "", errors.New("cannot identify New API token")
	}
	if p.names == nil {
		p.names = make(map[string]tokenName)
	}
	p.names[vendor] = tokenName{result.Data.Name, time.Now().Add(time.Minute)}
	return result.Data.Name, nil
}

// Only expose the two consumption queries used by Router.
func validLogQuery(q url.Values, name string) bool {
	for _, v := range q {
		if len(v) != 1 {
			return false
		}
	}
	if q.Get("type") != "2" {
		return false
	}
	if id := q.Get("request_id"); id != "" {
		return len(q) == 4 && len(id) <= 256 && q.Get("p") == "1" && q.Get("page_size") == "10"
	}
	if len(q) != 6 || q.Get("token_name") != name || q.Get("page_size") != "100" {
		return false
	}
	page, e1 := strconv.Atoi(q.Get("p"))
	start, e2 := strconv.ParseInt(q.Get("start_timestamp"), 10, 64)
	end, e3 := strconv.ParseInt(q.Get("end_timestamp"), 10, 64)
	return e1 == nil && e2 == nil && e3 == nil && page >= 1 && page <= 200 && start > 0 && end >= start && end-start <= 31*86400
}

// Return only the pricing fields consumed by Router for this line. The
// anonymous New API catalogue can include models and groups of other hosts.
func linePricing(data []byte, vendor string, route Vendor) ([]byte, error) {
	group := route.PluginGroup
	if group == "" {
		group = "teetls-" + vendor
	}
	type row struct {
		Model       string   `json:"model_name"`
		Description string   `json:"description"`
		Tags        string   `json:"tags"`
		Quota       int      `json:"quota_type"`
		Price       float64  `json:"model_price"`
		Ratio       float64  `json:"model_ratio"`
		Completion  float64  `json:"completion_ratio"`
		Groups      []string `json:"enable_groups"`
		Endpoints   []string `json:"supported_endpoint_types"`
		Billing     string   `json:"billing_mode"`
	}
	var catalog struct {
		Success   bool                       `json:"success"`
		Data      []row                      `json:"data"`
		Ratios    map[string]float64         `json:"group_ratio"`
		Endpoints map[string]json.RawMessage `json:"supported_endpoint"`
	}
	if json.Unmarshal(data, &catalog) != nil || !catalog.Success || catalog.Data == nil {
		return nil, errors.New("invalid pricing catalogue")
	}
	ratio, ok := catalog.Ratios[group]
	if !ok {
		return nil, errors.New("missing line group")
	}
	catalog.Ratios = map[string]float64{group: ratio}
	allowed := catalog.Data[:0]
	endpoints := make(map[string]json.RawMessage)
	for _, item := range catalog.Data {
		if !slices.Contains(route.PluginModels, item.Model) || (!slices.Contains(item.Groups, group) && !slices.Contains(item.Groups, "all")) {
			continue
		}
		item.Groups = []string{group}
		// Router imports openai as chat and only enables Responses alongside chat.
		chat := route.Operations["/chat/completions"] != "" && slices.Contains(item.Endpoints, "openai")
		var visible []string
		for _, name := range item.Endpoints {
			var endpoint struct{ Path, Method string }
			_ = json.Unmarshal(catalog.Endpoints[name], &endpoint)
			speech := name == "audio-speech" || (endpoint.Path != "" && endpoint.Path == route.PluginPaths["/audio/speech"] && (endpoint.Method == "" || strings.EqualFold(endpoint.Method, "POST")))
			if speech && route.Operations["/audio/speech"] != "" {
				visible = []string{name}
				break
			}
			if chat && (name == "openai" || (name == "openai-response" && route.Operations["/responses"] != "")) {
				visible = append(visible, name)
			}
		}
		if len(visible) == 0 {
			continue
		}
		item.Endpoints = visible
		for _, name := range visible {
			if endpoint, ok := catalog.Endpoints[name]; ok {
				endpoints[name] = endpoint
			}
		}
		allowed = append(allowed, item)
	}
	catalog.Data, catalog.Endpoints = allowed, endpoints
	return json.Marshal(catalog)
}
