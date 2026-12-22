package teetls

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"

	"time"

	brokererrors "github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

type Shell struct {
	config       *Config
	control      evidence.Client
	client       *http.Client
	tokens       map[string]string
	pluginTokens map[string]string
}

func NewShell(cfg *Config) (*Shell, error) {
	tokens := make(map[string]string)
	plugins := make(map[string]string)
	used := make(map[string]bool)
	register := func(key string) bool {
		id := strings.TrimPrefix(strings.TrimSpace(key), "sk-")
		if id == "" || used[id] {
			return false
		}
		used[id] = true
		return true
	}
	if cfg.ChatModels != nil && len(cfg.Vendors) == 0 {
		// The empty staging catalog still supports authenticated usage queries.
		tokens[""] = os.Getenv(cfg.Line.TokenEnv)
		plugins[""] = tokens[""]
	}
	for name, v := range cfg.Vendors {
		if cfg.Line != nil {
			key := os.Getenv(cfg.Line.TokenEnv)
			if strings.TrimSpace(key) == "" {
				return nil, errors.New("missing New API line token")
			}
			tokens[name] = key
			plugins[name] = key
			continue
		}
		key := os.Getenv(v.TokenEnv)
		if !register(key) {
			return nil, fmt.Errorf("missing or reused New API credential for %s", name)
		}
		tokens[name] = key
		if cfg.PluginAccessEnv != "" && len(v.PluginModels) > 0 {
			plugin := os.Getenv(v.PluginTokenEnv)
			if !register(plugin) {
				return nil, fmt.Errorf("missing or reused plugin credential for %s", name)
			}
			plugins[name] = plugin
		}
	}
	return &Shell{config: cfg, control: evidence.Connect(cfg.Socket), tokens: tokens, pluginTokens: plugins,
		client: &http.Client{Timeout: cfg.timeout(), CheckRedirect: noRedirect,
			Transport: &http.Transport{MaxIdleConnsPerHost: 128, IdleConnTimeout: time.Minute, DisableCompression: true}}}, nil
}

// Forward is installed only in the dedicated shell. Publish runs after the
// response is complete and its one-shot evidence has been verified.
func (s *Shell) Forward(req *http.Request, identity, billedModel string, publish func(string)) (*http.Response, error) {
	return s.forward(req, identity, billedModel, publish, s.tokens[identity])
}

// A response was received, but the shell could not deliver it.
// Keep the original error for classification and the response boundary
// for reconciliation. No unverified bytes or proof escape the shell.
type upstreamResponseError struct {
	error
	requestID string
}

func (e upstreamResponseError) Unwrap() error                { return e.error }
func (upstreamResponseError) UpstreamResponseReceived() bool { return true }

func (s *Shell) forward(req *http.Request, identity, billedModel string, publish func(string), token string) (_ *http.Response, resultErr error) {
	if token == "" {
		return nil, errors.New("missing route credential")
	}
	vendor, ok := s.config.Vendors[identity]
	if !ok {
		return nil, errors.New("unconfigured TeeTLS route")
	}
	var operation, expectedHost string
	if s.config.ChatModels != nil {
		// Consumers construct only a relative operation. Egress alone resolves it.
		if req.Method != http.MethodPost || req.URL.String() != chatOperation || vendor.hostDigest == "" {
			return nil, errors.New("invalid managed chat operation")
		}
		operation = chatOperation
		expectedHost = vendor.hostDigest
	} else {
		if req.URL.Scheme != "https" || req.URL.RawPath != "" || req.URL.User != nil {
			return nil, errors.New("unconfigured TeeTLS route")
		}
		origin, _ := url.Parse(vendor.Origin)
		operation, ok = strings.CutPrefix(req.URL.Path, origin.Path)
		if ok && origin.Host == req.URL.Host && req.Method == http.MethodGet && vendor.Operations["/videos"] != "" {
			return s.videoRead(req, identity, operation)
		}
		if operation == "/v1/messages" {
			operation = "/messages"
		}
		if !ok || origin.Host != req.URL.Host || vendor.Operations[operation] == "" || req.Method != http.MethodPost {
			return nil, errors.New("TeeTLS operation outside configured vendor")
		}
		expectedHost = origin.Hostname()
	}
	if req.Body == nil {
		return nil, errors.New("empty TeeTLS request")
	}
	defer req.Body.Close()
	body, err := readBounded(req.Body, s.config.MaxBodyBytes)
	if err != nil {
		return nil, err
	}
	var originalHash string
	if operation == "/videos" {
		originalHash = digest(body)
	}
	model, err := modelFromBody(req.Header.Get("Content-Type"), body)
	if errors.Is(err, errMissingModel) && vendor.AllowConversion && (operation == "/videos" || operation == "/audio/transcriptions" || strings.HasPrefix(operation, "/images/")) {
		body, err = defaultMediaModel(req.Header.Get("Content-Type"), body, billedModel)
		if err != nil || int64(len(body)) > s.config.MaxBodyBytes {
			return nil, errors.New("cannot set default media model")
		}
		model, err = modelFromBody(req.Header.Get("Content-Type"), body)
	}
	if err != nil || model != billedModel {
		return nil, brokererrors.NewBadRequest("invalid or mismatched request model")
	}
	if vendor.Models[model] == "" {
		return nil, errors.New("unconfigured TeeTLS model")
	}
	var unique [16]byte
	if _, err := rand.Read(unique[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(unique[:])
	audioHash, err := speechDigest(operation, req.Header.Get("Content-Type"), body)
	if err != nil {
		return nil, brokererrors.NewBadRequest("invalid audio payload")
	}
	payload := body
	wireModel := vendor.Models[model]
	if operation == "/videos" {
		payload, err = videoInput(req.Header.Get("Content-Type"), body, s.config.MaxBodyBytes, vendor.VideoFormat, wireModel)
		if err != nil {
			return nil, brokererrors.NewBadRequest("%s", err.Error())
		}
		wireModel = vendor.videoWireModel(wireModel, payload)
	}
	var chat string
	if operation == "/chat/completions" && vendor.AllowConversion {
		chat, err = chatHash(body, "messages")
		if err != nil {
			return nil, brokererrors.NewBadRequest("invalid chat payload")
		}
	}
	expected := evidence.Expectation{ChatHash: chat, BrokerRequestHash: originalHash, WireModel: wireModel, SpeechHash: audioHash, Vendor: identity, Model: model, Operation: operation}
	if operation == "/videos" {
		expected.VideoReadySeconds = s.config.VideoReadySeconds
	}
	if err := s.control.Reserve(req.Context(), id, expected); err != nil {
		if errors.Is(err, evidence.ErrFull) {
			return nil, brokererrors.NewServiceUnavailable("local evidence capacity exhausted")
		}
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			s.control.Cancel(id)
		}
	}()
	target := s.config.NewAPI + "/v1" + operation
	if path := vendor.PluginPaths[operation]; path != "" {
		target = s.config.NewAPI + path
	}
	outbound, err := http.NewRequestWithContext(req.Context(), req.Method, target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}

	preview := s.config.Line != nil && s.config.Line.PrivatePreview
	if preview {
		previewHeaders(outbound.Header)
	} else {
		copySelected(outbound.Header, req.Header, "Content-Type", "Accept", "Anthropic-Version", "Anthropic-Beta")
	}
	if operation == "/videos" {
		outbound.Header.Set("Content-Type", "application/json")
	}
	outbound.Header.Set("Accept-Encoding", "identity")
	outbound.Header.Set("Authorization", "Bearer "+token)
	outbound.Header.Set(evidence.Header, id)
	// rc.45 submitContext exposes only Accept and Content-Type to task JS.
	// Replace caller input, and consume this parameter inside the plugin.
	inlineImage := operation == "/images/generations" && vendor.InlineImage
	if operation == "/videos" || inlineImage || vendor.PluginPaths[operation] != "" {
		outbound.Header.Set("Accept", "application/json; zg-attempt="+id)
	}
	resp, err := s.client.Do(outbound)
	// Correlate diagnostic handles without logging raw client headers or
	// forwarding the broker's local identifiers to New API.
	defer func() {
		var newAPI string
		if resp != nil {
			newAPI = resp.Header.Get("X-Oneapi-Request-Id")
		}
		log.Printf("teetls vendor=%s attempt=%s router=%s newapi=%s proof=%s job=%s", identity, traceID(id), traceID(req.Header.Get("X-Request-ID")), traceID(newAPI), traceID(req.Header.Get("X-0G-Local-Proof-Key")), traceID(req.Header.Get("X-0G-Local-Job")))
	}()
	if err != nil {
		return nil, err
	}
	resp.Header.Del(tee.HeaderUpstreamCertFingerprint)
	resp.Header.Del(tee.HeaderUpstreamCertHost)
	resp.Header.Del(evidence.Header)
	resp.Header.Del("ZG-Res-Key")
	if resp.StatusCode/100 != 2 {
		return resp, nil
	}
	defer func() {
		if resultErr != nil {
			resultErr = upstreamResponseError{resultErr, lineRequestID(resp.Header)}
		}
	}()
	// The adapter can change status and headers without changing the
	// choices hash. Reject before consuming evidence or handing off a stream.
	if preview && !validPreviewMetadata(resp) {
		resp.Body.Close()
		return nil, errors.New("unexpected preview response metadata")
	}
	var publicTaskID, speechURLHash string
	var imageRecord *evidence.Record
	finish := func(responseHash, chatResponse string) error {
		var record evidence.Record
		var err error
		if imageRecord != nil {
			record = *imageRecord
		} else {
			record, err = s.control.Take(req.Context(), id)
		}
		if err != nil {
			return err
		}
		fp, valid := tee.NormalizeCertFingerprint(record.Fingerprint)
		if !valid || record.Expectation != expected || !strings.EqualFold(record.Host, expectedHost) || record.Status/100 != 2 || record.PublicTaskID != publicTaskID || (operation == "/audio/speech" && record.AssetHash != speechURLHash) {
			return errors.New("TeeTLS evidence mismatch")
		}
		if chat != "" && (chatResponse == "" || record.ChatHashResponse != chatResponse) {
			return errors.New("chat payload changed in conversion")
		}
		if !vendor.AllowConversion && (record.ResponseHash != responseHash || record.RequestHash != digest(body)) {
			return errors.New("TeeTLS transformed payload outside approved policy")
		}
		publish(fp)
		return nil
	}
	if isStream(resp.Header.Get("Content-Type")) {
		if operation == "/videos" || inlineImage {
			resp.Body.Close()
			return nil, errors.New("unexpected event stream")
		}
		resp.Body = &verifiedBody{stream: streamDigest{operation: operation, chat: chat != ""}, ReadCloser: resp.Body, finish: finish, cancel: func() { s.control.Cancel(id) }}
		handedOff = true
		return resp, nil
	}
	data, err := readBounded(resp.Body, s.config.MaxBodyBytes)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if operation == "/videos" {
		data, publicTaskID, err = taskEnvelope(data, "")
		if err != nil {
			return nil, err
		}
		resp.Header.Del("Content-Length")
		resp.ContentLength = int64(len(data))
		resp.StatusCode = http.StatusOK
		resp.Status = "200 OK"
	}
	if operation == "/audio/speech" && vendor.PluginPaths[operation] != "" {
		speechURLHash, err = speechAsset(data, true)
		if err != nil {
			return nil, err
		}
	}
	if inlineImage {
		imageRecord = new(evidence.Record)
		data, *imageRecord, err = s.inlineImage(req.Context(), id, data)
		if err != nil {
			return nil, err
		}
		resp.ContentLength = int64(len(data))
		resp.Header.Del("Content-Length")
	}
	var chatResponse string
	if chat != "" {
		chatResponse, err = chatHash(data, "choices")
		if err != nil {
			return nil, err
		}
	}
	if err = finish(digest(data), chatResponse); err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	handedOff = true
	return resp, nil
}

func traceID(id string) string {
	if id == "" {
		return "-"
	}
	return digest([]byte(id))[:32]
}

func (v Vendor) videoWireModel(wire string, payload []byte) string {
	if v.VideoFormat == "bailian" && wire == "happyhorse-1.1" {
		return wire + horseVariant(payload)
	}
	return wire
}

// StatementModel returns the same configured model Egress requires on the
// outbound request. For HappyHorse the input selects the billed variant.
func (s *Shell) StatementModel(identity, model, ct string, body []byte) string {
	v := s.config.Vendors[identity]
	wire := v.Models[model]
	if wire == "happyhorse-1.1" && v.VideoFormat == "bailian" {
		payload, err := videoInput(ct, body, s.config.MaxBodyBytes, v.VideoFormat, wire)
		if err != nil {
			return ""
		}
		return v.videoWireModel(wire, payload)
	}
	return wire
}
