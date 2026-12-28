package teetls

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

type Egress struct {
	runtime        *destinations
	registryHeight atomic.Uint64
	routes         atomic.Pointer[activeRoutes]
	upstreamKeys   map[string]string
	downloadKeys   map[string]string
	tasks          videoTasks
	config         *Config
	store          *evidence.Store
	client         *http.Client
}

// In static managed mode only Egress has the registry snapshot. Fail
// before New API can transform a 503 or record a failed relay attempt.
func (e *Egress) admitReservation(exp evidence.Expectation) bool {
	if e.runtime != nil || e.config.ChatModels == nil {
		return true
	}
	_, ok := e.activeVendor(exp.Vendor)
	return ok
}

func NewEgress(cfg *Config) *Egress {
	// HTTP/2 can replay a POST internally, outside the one-shot evidence claim.
	// Keep HTTP/1.1 pooling, but do not negotiate h2 with vendors.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{Protocols: protocols, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConns: 200, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second, DisableCompression: true}
	return &Egress{config: cfg, tasks: videoTasks{entries: make(map[string]*videoBinding)}, store: evidence.New(cfg.MaxAttempts, cfg.timeout(), time.Duration(cfg.ReadySeconds)*time.Second),
		client: &http.Client{Transport: transport, Timeout: cfg.timeout(), CheckRedirect: noRedirect}}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (e *Egress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	vendor, path, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	id := r.Header.Get(evidence.Header)
	var route Vendor
	var exists bool
	if e.runtime == nil {
		route, exists = e.activeVendor(vendor)
	}
	if e.runtime == nil && !exists && e.config.ChatModels != nil {
		http.Error(w, "vendor route unavailable", http.StatusServiceUnavailable)
		return
	}
	if ok && exists && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.RawPath == "" {
		e.fetchVideo(w, r, vendor, route, "/"+path, false)
		return
	}
	if !ok || (!exists && e.runtime == nil) || !attemptPattern.MatchString(id) || len(r.Header.Values(evidence.Header)) != 1 ||
		r.URL.RawPath != "" || r.Method != http.MethodPost {
		http.Error(w, "unrecognized egress request", 400)
		return
	}
	exp, err := e.store.Claim(id, vendor)
	if err != nil {
		http.Error(w, "unregistered attempt", 409)
		return
	}
	completed := false
	defer func() {
		if !completed {
			e.store.Cancel(id)
		}
	}()
	credential := e.upstreamKeys[vendor]
	if e.runtime != nil {
		dest, admitted := e.runtime.lookup(vendor, exp.Revision)
		if !admitted {
			http.Error(w, "vendor route unavailable", 503)
			return
		}
		route = dest.vendor
		if exp.Operation != chatOperation || !validChatMapping(exp.Model, route.identity, exp.WireModel) {
			http.Error(w, "unexpected reservation", 403)
			return
		}
	} else if exp.Revision != e.config.revision {
		http.Error(w, "stale runtime", 503)
		return
	}
	// Refuse mismatched deployments before the vendor can charge for a task.
	if exp.Operation == "/videos" && exp.VideoReadySeconds > e.config.VideoReadySeconds {
		http.Error(w, "video receipt retention too short", 503)
		return
	}
	// OpenAI channels append /v1 to the internal base. The public Origin
	// already includes the vendor-specific version prefix (e.g. /paas/v4).
	if "/"+path == "/v1"+route.Operations[exp.Operation] {
		path = strings.TrimPrefix(path, "v1/")
	}
	pathOK := route.Operations[exp.Operation] == "/"+path
	if exp.Operation == "/videos" && slices.Contains(route.VideoSubmitPaths, "/"+path) {
		pathOK = true
	}
	if !pathOK || e.runtime == nil && (route.Models[exp.Model] == "" || (e.config.ChatModels != nil && route.Models[exp.Model] != exp.WireModel)) {
		http.Error(w, "unexpected route", 403)
		return
	}
	data, err := readBounded(r.Body, e.config.MaxBodyBytes)
	if err != nil {
		http.Error(w, "invalid request size", 413)
		return
	}
	model, err := modelFromBody(r.Header.Get("Content-Type"), data)
	if err != nil || model != exp.WireModel {
		http.Error(w, "unexpected upstream model", 403)
		return
	}
	audioHash, err := speechDigest(exp.Operation, r.Header.Get("Content-Type"), data)
	if err != nil || audioHash != exp.SpeechHash {
		http.Error(w, "speech payload mismatch", 403)
		return
	}
	chat := exp.Operation == chatOperation && route.AllowConversion
	if chat && !validChatMessages(data) {
		http.Error(w, "invalid chat payload", http.StatusBadRequest)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, route.Origin+"/"+path, bytes.NewReader(data))
	if err != nil {
		http.Error(w, "invalid destination", 500)
		return
	}
	// NewRequest populates GetBody for bytes.Reader. Never rewind a vendor POST.
	request.GetBody = nil
	if exp.Operation == "/videos" {
		public := r.Header.Get(taskHeader)
		key := taskKey(vendor, public)
		if len(r.Header.Values(taskHeader)) != 1 || !strings.HasPrefix(public, taskPrefix) || !brokerTaskPattern.MatchString(strings.TrimPrefix(public, taskPrefix)) || !e.tasks.begin(key, e.config.videoTaskLimit()) {
			http.Error(w, "invalid task or capacity exhausted", 503)
			return
		}
		defer e.tasks.end(key)
	}
	// Never forward client-selected routing parameters, including adaptor URL suffixes.
	copySelected(request.Header, r.Header, "Content-Type", "Accept", "Authorization", "X-Api-Key", "Anthropic-Version", "Anthropic-Beta", "X-DashScope-SSE", "X-DashScope-Async", "OpenAI-Organization", "OpenAI-Project")
	request.Header.Set("Accept-Encoding", "identity")
	// A request body can span a revocation or rotation. Take one final
	// credential snapshot for both the outgoing request and its reply guard.
	if e.runtime != nil {
		dest, admitted := e.runtime.lookup(vendor, exp.Revision)
		if !admitted {
			http.Error(w, "vendor route unavailable", 503)
			return
		}
		credential = dest.key
	} else if _, ok := e.activeVendor(vendor); !ok {
		http.Error(w, "vendor route unavailable", 503)
		return
	}
	if authorizeDestination(request, route, credential) != nil {
		http.Error(w, "vendor credential unavailable", 502)
		return
	}
	resp, err := e.client.Do(request)
	if err != nil {
		http.Error(w, "vendor transport failed", 502)
		return
	}
	defer resp.Body.Close()
	info := tee.ExtractTLSInfo(resp.TLS)
	if info == nil || len(resp.TLS.VerifiedChains) == 0 || !strings.EqualFold(info.ServerName, request.URL.Hostname()) {
		http.Error(w, "missing verified upstream", 502)
		return
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		http.Error(w, "vendor redirect rejected", 502)
		return
	}
	var guard *streamGuard
	guardChat := route.Auth != nil && route.Operations[exp.Operation] == "/chat/completions"
	key := replyGuard(credential)
	if guardChat {
		if key.guardChat(resp) != nil {
			http.Error(w, errUnsafeReply.Error(), http.StatusBadGateway)
			return
		}
		if isStream(resp.Header.Get("Content-Type")) {
			guard = &streamGuard{key: key, partial: make(map[deltaField]string)}
		}
	}
	var inspected []byte
	if guardChat && resp.StatusCode/100 == 2 && !isStream(resp.Header.Get("Content-Type")) {
		inspected, err = readBounded(resp.Body, e.config.MaxBodyBytes)
		if err != nil || !key.safeJSON(inspected) {
			http.Error(w, errUnsafeReply.Error(), 502)
			return
		}
		resp.Body = io.NopCloser(bytes.NewReader(inspected))
	}
	copySelected(w.Header(), resp.Header, "Content-Type", "Content-Encoding", "Retry-After", "Request-Id", "X-Request-Id")
	record := evidence.Record{Expectation: exp, Host: info.ServerName, Fingerprint: info.PeerCertFingerprint, RequestHash: digest(data), Status: resp.StatusCode}
	if e.config.ChatModels != nil {
		record.Host = hostDigest(record.Host)
	}
	if exp.Operation == "/audio/speech" && route.PluginPaths[exp.Operation] != "" && resp.StatusCode/100 == 2 {
		completed = e.speechCreated(w, resp, id, record)
		return
	}
	if exp.Operation == "/images/generations" && route.InlineImage && resp.StatusCode/100 == 2 {
		completed = e.imageCreated(w, resp, id, record)
		return
	}
	if exp.Operation == "/videos" && resp.StatusCode/100 == 2 {
		completed = e.videoCreated(w, r, resp, id, record)
		return
	}
	if chat && resp.StatusCode/100 == 2 && !isStream(resp.Header.Get("Content-Type")) {
		body := inspected
		if body == nil {
			body, err = readBounded(resp.Body, e.config.MaxBodyBytes)
		}
		if err != nil {
			http.Error(w, "invalid chat reply", 502)
			return
		}
		record.ResponseHash = digest(body)
		if !validChatChoices(body) || e.store.Complete(id, record) != nil {
			http.Error(w, "invalid chat evidence", 502)
			return
		}
		completed = true
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}
	// Send no success EOF until the completed evidence is visible on the socket.
	// A chunked response keeps the handoff independent of content length.
	w.WriteHeader(resp.StatusCode)
	hash := sha256.New()
	streaming := isStream(resp.Header.Get("Content-Type"))
	stream := streamDigest{operation: exp.Operation, chat: chat}
	if exp.Operation == "/messages" && route.Operations[exp.Operation] == "/chat/completions" {
		stream.operation = "/chat/completions"
	}
	// A protocol client can stop at the terminal marker without waiting
	// for HTTP EOF. Publish the receipt before that marker is visible.
	var source io.Reader = resp.Body
	if streaming && resp.StatusCode/100 == 2 {
		source = &verifiedBody{ReadCloser: resp.Body, guard: guard, stream: stream, normalizeChatEnd: route.AllowConversion,
			miniMaxEnd: route.publicIdentity(vendor) == "minimax" && exp.Operation == "/chat/completions",
			cancel:     func() { e.store.Cancel(id) }, finish: func(sum string) error {
				record.ResponseHash = sum
				if err := e.store.Complete(id, record); err != nil {
					return err
				}
				completed = true
				return nil
			}}
	}
	buf := make([]byte, 32<<10)
	for {
		n, readErr := source.Read(buf)
		if n > 0 {
			if !streaming {
				hash.Write(buf[:n])
			}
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
	if !streaming && resp.StatusCode/100 == 2 {
		record.ResponseHash = hex.EncodeToString(hash.Sum(nil))
		if err := e.store.Complete(id, record); err != nil {
			panic(http.ErrAbortHandler)
		}
		completed = true
	}
}

func (e *Egress) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Shell schedules registry checks when runtime management is enabled.
	runtimeEnabled := os.Getenv("TEETLS_RUNTIME") == "1"
	if !runtimeEnabled {
		if err := e.startRegistry(ctx); err != nil {
			return err
		}
		if err := e.loadAuth(); err != nil {
			return err
		}
	}
	if err := e.loadDownloadKeys("/run/secrets"); err != nil {
		return err
	}
	if err := e.tasks.restore(e.config); err != nil {
		return err
	}
	socket := e.config.Socket
	if st, err := os.Lstat(socket); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return errors.New("refusing to replace a non-socket")
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	}
	local, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer local.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	upstream, err := net.Listen("tcp", e.config.Listen)
	if err != nil {
		return err
	}
	defer upstream.Close()
	api := &http.Server{Handler: e, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: e.config.timeout(), WriteTimeout: e.config.timeout(), IdleTimeout: time.Minute}
	mux := http.NewServeMux()
	if runtimeEnabled {
		if e.config.ChatModels == nil {
			return errors.New("runtime requires managed chat")
		}
		e.runtimeMux(ctx, mux)
	}
	mux.HandleFunc("GET /content/{vendor}/{id}", e.videoContent)
	mux.HandleFunc("POST /image/{id}", e.takeImage)
	mux.HandleFunc("GET /video/pending", e.pendingVideo)
	mux.HandleFunc("POST /video/{action}/{id}/{binding}", e.videoControl)
	if e.config.ChatModels != nil {
		mux.HandleFunc("GET /catalog", func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(e.config.projection) })
	}
	mux.Handle("/", e.store.HandlerWithAdmission(e.admitReservation))
	control := &http.Server{Handler: mux, ReadTimeout: 3 * time.Second, WriteTimeout: e.config.timeout(), IdleTimeout: time.Minute}
	if runtimeEnabled {
		control.WriteTimeout = e.config.controlTimeout()
	}
	defer api.Close()
	defer control.Close()
	done := make(chan error, 2)
	go func() { done <- api.Serve(upstream) }()
	go func() { done <- control.Serve(local) }()
	sweep := time.NewTicker(5 * time.Second)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-done:
			return err
		case now := <-sweep.C:
			e.store.Sweep(now)
			if n := e.tasks.sweep(now); n > 0 {
				e.store.RecordCleanupFailures(n)
			}
		}
	}
}
