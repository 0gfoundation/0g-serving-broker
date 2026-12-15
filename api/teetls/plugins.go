package teetls

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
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
	shell  *Shell
	signer *tee.TeeService
	secret string
	mu     sync.Mutex
	proofs map[string]cachedProof
}

type cachedProof struct {
	body    []byte
	expires time.Time
}

func (s *Shell) WithPluginRoutes(broker http.Handler, signer *tee.TeeService) http.Handler {
	if s.config.PluginAccessEnv == "" {
		return broker
	}
	secret := os.Getenv(s.config.PluginAccessEnv)
	if len(secret) < 32 {
		panic("TeeTLS plugin access token missing or too short")
	}
	plugins := &pluginHandler{shell: s, signer: signer, secret: secret, proofs: make(map[string]cachedProof)}
	mux := http.NewServeMux()
	mux.Handle("/", broker)
	mux.Handle("/teetls/", plugins)
	return mux
}

func (p *pluginHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/teetls/")
	vendor, suffix, _ := strings.Cut(path, "/")
	channel, exists := p.shell.config.Vendors[vendor]
	if r.Method == http.MethodGet && exists && (suffix == "api/pricing" || suffix == "api/log/" || suffix == "v1/models") {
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
	if !ok || !exists || r.Method != http.MethodPost || (op != "/audio/speech" && op != "/responses") || channel.Operations[op] == "" {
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
	request := r.Clone(r.Context())
	request.URL, _ = url.Parse(channel.Origin + op)
	request.Body = io.NopCloser(bytes.NewReader(data))
	var fp string
	resp, err := p.shell.Forward(request, vendor, model, func(value string) { fp = value })
	if err != nil {
		http.Error(w, "upstream evidence unavailable", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		w.WriteHeader(resp.StatusCode)
		return
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		w.WriteHeader(500)
		return
	}
	id := hex.EncodeToString(nonce[:])
	copySelected(w.Header(), resp.Header, "Content-Type", "X-Oneapi-Request-Id")
	w.Header().Set("ZG-Res-Key", id)
	stream := isStream(resp.Header.Get("Content-Type"))
	var responseHash string
	var body []byte
	if stream {
		hash := sha256.New()
		buf := make([]byte, 32<<10)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				hash.Write(buf[:n])
				if _, err := w.Write(buf[:n]); err != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				panic(http.ErrAbortHandler)
			}
		}
		responseHash = hex.EncodeToString(hash.Sum(nil))
	} else {
		body, err = readBounded(resp.Body, p.shell.config.MaxBodyBytes)
		if err != nil {
			w.Header().Del("ZG-Res-Key")
			w.WriteHeader(502)
			return
		}
		responseHash = digest(body)
	}
	if !p.sign(id, digest(data), responseHash, vendor, fp) {
		if stream {
			panic(http.ErrAbortHandler)
		}
		w.Header().Del("ZG-Res-Key")
		w.WriteHeader(502)
		return
	}
	if !stream {
		_, _ = w.Write(body)
	}
}

// Mirror only the three read endpoints used by Router discovery and TTS
// settlement. The admin token for the latter is authenticated by New API.
func (p *pluginHandler) metadata(w http.ResponseWriter, r *http.Request, vendor, path string) {
	target := p.shell.config.NewAPI + "/" + path
	auth := r.Header.Get("Authorization")
	switch path {
	case "v1/models":
		if subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+p.secret)) != 1 {
			w.WriteHeader(401)
			return
		}
		auth = "Bearer " + p.shell.tokens[vendor]
	case "api/log/":
		id := r.URL.Query().Get("request_id")
		if id == "" || len(id) > 256 || auth == "" {
			w.WriteHeader(400)
			return
		}
		target += "?type=2&p=1&page_size=10&request_id=" + url.QueryEscape(id)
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
	if len(p.proofs) >= p.shell.config.MaxAttempts {
		for k, v := range p.proofs {
			if !now.Before(v.expires) {
				delete(p.proofs, k)
			}
		}
		if len(p.proofs) >= p.shell.config.MaxAttempts {
			return false
		}
	}
	p.proofs[id] = cachedProof{body: data, expires: now.Add(20 * time.Minute)}
	return true
}
