package teetls

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	pc "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/common/config"
	applog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

const lineSecret = "dedicated-router-fixture-0123456789abcdef"

func setupLine(t *testing.T, real bool) (*Line, *lab) {
	return setupLineFixture(t, real, false)
}

// The persistent job engine is retained solely for isolated regression tests.
func newJobFixture(ctx context.Context, cfg *Config, signer *tee.TeeService) (*Line, error) {
	line, err := buildLine(ctx, cfg, signer)
	if err != nil {
		return nil, err
	}
	if err := line.openJobs(); err != nil {
		return nil, err
	}
	return line, nil
}

func setupLineFixture(t *testing.T, real, jobs bool) (*Line, *lab) {
	t.Helper()
	lab := newLab(t, real)
	cfg := lab.cfg
	cfg.Line = &LineConfig{TokenEnv: "TEST_LINE", AccessEnv: "TEST_ACCESS", Group: "line"}
	if !jobs {
		cfg.TaskDirectory = ""
	} else {
		cfg.Line.JobsDirectory = t.TempDir()
		t.Setenv("TEETLS_JOBS_KEY", strings.Repeat("ab", 32))
	}
	t.Setenv("TEST_ACCESS", lineSecret)
	t.Setenv("TEST_LINE", "line-alpha")
	if real {
		b, err := os.ReadFile("/tmp/line-token")
		must(t, err)
		t.Setenv("TEST_LINE", string(b))
		cfg.Line.ReadEnv = "TEST_READ_ACCESS"
		cfg.Line.AdminEnv = "TEST_READ_UPSTREAM"
		t.Setenv(cfg.Line.ReadEnv, strings.Repeat("r", 32))
		t.Setenv(cfg.Line.AdminEnv, os.Getenv("TEETLS_TEST_ADMIN"))
		for name := range cfg.Vendors {
			if name != "alpha" && name != "beta" {
				delete(cfg.Vendors, name)
			}
		}
	}
	for _, name := range []string{"alpha", "beta"} {
		v := cfg.Vendors[name]
		alias := "gpt-4o"
		if real {
			alias += "@" + name
		} else if name == "beta" {
			delete(cfg.Vendors, name)
			continue
		}
		v.Models = map[string]string{alias: "gpt-4o"}
		v.Operations = map[string]string{"/chat/completions": "/chat/completions"}
		v.Capabilities = map[string][]string{alias: {"/chat/completions"}}
		if name == "alpha" {
			for model, op := range map[string]string{"text-embedding-3-small": "/embeddings", "tts-1": "/audio/speech", "whisper-1": "/audio/transcriptions"} {
				v.Models[model] = model
				v.Operations[op] = op
				v.Capabilities[model] = []string{op}
			}
			if !real {
				v.Models["vela"] = "vela"
				v.Operations["/decisions"] = "/decisions"
				v.Capabilities["vela"] = []string{"/decisions"}
			}
			v.Operations["/images/edits"] = "/images/edits"
			v.Models["gpt-image-1"] = "gpt-image-1"
			v.Operations["/images/generations"] = "/images/generations"
			v.Capabilities["gpt-image-1"] = []string{"/images/generations", "/images/edits"}
			if jobs {
				v.Models["studio-video"] = "studio-video"
				v.VideoFormat = "openai"
				v.VideoPollPrefix = "/videos/"
				v.Operations["/videos"] = "/videos"
				v.Capabilities["studio-video"] = []string{"/videos"}
			}
		}
		cfg.Vendors[name] = v
	}
	if real && os.Getenv("TEETLS_MANAGED_TEST") == "1" {
		managed, err := Load("/etc/teetls/line.json")
		must(t, err)
		cfg.Vendors = managed.Vendors
		cfg.Line.Group = managed.Line.Group
		must(t, lab.e.loadAuth())
		must(t, lab.e.loadDownloadKeys(t.TempDir()))
	} else {
		lab.e.downloadKeys = map[string]string{"alpha": "vendor-alpha"}
	}
	logger, err := applog.GetLogger(&config.LoggerConfig{Level: "error", Format: applog.TextLogFormat})
	must(t, err)
	identity, err := tee.NewTeeService(tee.Mock, logger)
	must(t, err)
	identity.E2EEFeatures = []string{wire.FeatureResponseBind}
	must(t, identity.SyncQuote(t.Context(), false))
	construct := NewLine
	if jobs {
		construct = newJobFixture
	}
	h, err := construct(t.Context(), cfg, identity)
	must(t, err)
	return h, lab
}
func invoke(h http.Handler, path, body, token, upstream string) *httptest.ResponseRecorder {
	method := "POST"
	if body == "" {
		method = "GET"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Range", "bytes=0-3")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if upstream != "" {
		r.Header.Set("X-0G-Upstream", upstream)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func signedText(t *testing.T, h *Line, id string) (string, string) {
	t.Helper()
	w := invoke(h, "/v1/signature/"+id, "", lineSecret, "")
	require.Equal(t, 200, w.Code)
	require.NotContains(t, w.Body.String(), "tls_cert_fingerprint")
	type sig struct {
		Text, Signature string
		ProviderType    string `json:"provider_type"`
		Vendor          string `json:"provider_identity"`
	}
	var data struct {
		sig
		Route sig `json:"routing_proof"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &data))
	route := data.Route
	if route.Text == "" {
		route = data.sig
	}
	require.Equal(t, "centralized", route.ProviderType)
	require.NotEmpty(t, route.Vendor)
	require.True(t, strings.HasPrefix(route.Text, "zg-sig-v1/teetls-route:"))
	require.True(t, strings.HasSuffix(route.Text, ":"+route.Vendor))
	for _, v := range []sig{data.sig, data.Route} {
		if v.Text == "" {
			continue
		}
		b, err := hexutil.Decode(v.Signature)
		must(t, err)
		b[64] -= 27
		pk, err := crypto.SigToPub(accounts.TextHash([]byte(v.Text)), b)
		must(t, err)
		require.Equal(t, h.signer.Address, crypto.PubkeyToAddress(*pk))
	}
	return data.Text, data.Route.Text
}
func TestStandaloneLine(t *testing.T) {
	h, lab := setupLine(t, false)
	for _, path := range []string{"/v1/quote?legacy=false", "/v1/e2ee/pubkey"} {
		w := invoke(h, path, "", "", "")
		require.Equal(t, 200, w.Code)
		if strings.Contains(path, "quote") {
			require.NotEmpty(t, w.Header().Get("ZG-Quote-Signature"))
		}
	}
	const path = "/v1/chat/completions"
	const req = `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
	require.Equal(t, 401, invoke(h, path, req, "", "").Code)
	require.Equal(t, 403, invoke(h, path, req, lineSecret, "beta").Code)
	require.Equal(t, 403, invoke(h, "/v1/embeddings", req, lineSecret, "").Code)
	require.Equal(t, 404, invoke(h, "/v1/proxy/chat/completions", req, lineSecret, "").Code)
	require.Zero(t, lab.hits["alpha"].Load())
	w := invoke(h, path, req, lineSecret, "alpha")
	require.Equal(t, 200, w.Code)
	text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(req))+":"+digest(w.Body.Bytes())+":alpha", text)
}
func TestSealedLine(t *testing.T) {
	h, lab := setupLine(t, false)
	testSealRoundtrip(t, h, lab, "gpt-4o", "alpha")
}
func testSealRoundtrip(t *testing.T, h *Line, lab *lab, model, vendor string) {
	modelJSON, err := json.Marshal(model)
	must(t, err)
	for _, stream := range []bool{false, true} {
		priv, pub, err := pc.GenerateRecipientKey()
		must(t, err)
		msg := wire.Request{"model": modelJSON, "messages": json.RawMessage(`[{"role":"user","content":"private-message"}]`), "stream": json.RawMessage(fmt.Sprint(stream))}
		msg, err = wire.AttachResponseBind(wire.ProfileChat, msg, priv)
		must(t, err)
		sealed, err := sealSyncTestRequest(h, wire.ProfileChat, msg, vendor, pub)
		must(t, err)
		b, err := json.Marshal(sealed)
		must(t, err)
		w := invoke(h, "/v1/chat/completions", string(b), lineSecret, vendor)
		require.Equal(t, 200, w.Code)
		require.NotContains(t, w.Body.String(), "private-message")
		var opener *wire.ResponseOpener
		var frames []map[string]json.RawMessage
		for _, raw := range bytes.Split(w.Body.Bytes(), []byte("\n")) {
			raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("data: ")))
			if len(raw) == 0 || string(raw) == "[DONE]" {
				continue
			}
			var frame wire.Response
			must(t, json.Unmarshal(raw, &frame))
			if opener == nil {
				opener, err = wire.NewBoundResponseOpenerFor(wire.ProfileChat, priv, frame)
				must(t, err)
			}
			out, err := opener.OpenFrame(frame)
			must(t, err)
			if len(frames) == 0 {
				require.Contains(t, string(out["choices"]), "private-message")
			}
			frames = append(frames, frame)
		}
		require.NotEmpty(t, frames)
		text, route := signedText(t, h, w.Header().Get("ZG-Res-Key"))
		var want string
		if stream {
			want, err = proof.SignedTextE2EEStream(sealed, frames)
		} else {
			want, err = proof.SignedTextE2EE(sealed, frames[0])
		}
		must(t, err)
		require.Equal(t, want, text)
		a := strings.Split(text, ":")
		require.Equal(t, "zg-sig-v1/teetls-route:"+a[1]+":"+a[2]+":"+vendor, route)
	}
}
func TestStandaloneAsyncImage(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	raw := `{"model":"gpt-image-1","prompt":"square"}`
	w := invoke(h, "/v1/async/images/generations", raw, lineSecret, "")
	require.Equal(t, 202, w.Code)
	id := strFrom(t, w, "jobId")
	path := "/v1/async/jobs/" + id
	require.Equal(t, 401, invoke(h, path, "", "other", "").Code)
	require.Eventually(t, func() bool { w = invoke(h, path, "", lineSecret, ""); return w.Header().Get("ZG-Res-Key") != "" }, time.Second*3, 10*time.Millisecond)
	var obj fields
	must(t, json.Unmarshal(w.Body.Bytes(), &obj))
	text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	require.Contains(t, text, digest(obj["data"]))
	restored, err := newJobFixture(t.Context(), lab.cfg, h.signer)
	must(t, err)
	require.Equal(t, w.Body.String(), invoke(restored, path, "", lineSecret, "").Body.String())
	require.Equal(t, int32(1), lab.hits["alpha"].Load())
}
func strFrom(t *testing.T, w *httptest.ResponseRecorder, key string) string {
	var obj fields
	must(t, json.Unmarshal(w.Body.Bytes(), &obj))
	s := str(obj[key])
	require.NotEmpty(t, s)
	return s
}

// The managed fixture uses vendor-alpha, so the v in list_csv is a key prefix.
func writeToolStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(fn map[string]string, first bool) {
		tool := map[string]any{"index": 0, "function": fn}
		if first {
			tool["id"] = "call_1"
			tool["type"] = "function"
		}
		frame := map[string]any{"id": "chatcmpl-tool", "object": "chat.completion.chunk", "model": "gpt-4o", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{tool}}}}}
		b, _ := json.Marshal(frame)
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
	}
	emit(map[string]string{"name": "list_csv", "arguments": ""}, true)
	emit(map[string]string{"arguments": `{"data":"`}, false)
	for range 260 {
		emit(map[string]string{"arguments": strings.Repeat("a", 4096)}, false)
	}
	emit(map[string]string{"arguments": `"}`}, false)
	fmt.Fprint(w, `data: {"id":"chatcmpl-tool","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\ndata: [DONE]\n\n")
}

func TestLineNewAPI(t *testing.T) {
	if os.Getenv("TEETLS_LINE_TEST") != "1" {
		t.Skip("isolated line Compose only")
	}
	managed := os.Getenv("TEETLS_MANAGED_TEST") == "1"
	if managed {
		t.Setenv("TEETLS_DRAIN_DIR", t.TempDir())
		t.Setenv("TEETLS_DRAIN_TOKEN", drainToken)
	}
	h, lab := setupLineFixture(t, true, !managed)
	for _, path := range []string{"/v1/models", "/api/pricing", "/api/usage/token/"} {
		w := invoke(h, path, "", lineSecret, "")
		require.Equal(t, 200, w.Code, path)
		if path == "/api/pricing" {
			for _, kind := range []string{"audio-speech", "audio-transcription", "embedding", "image-generation", "image-edit"} {
				require.Contains(t, w.Body.String(), kind)
			}
		}
		if managed {
			require.NotContains(t, w.Body.String(), "openai-video")
			require.NotContains(t, w.Body.String(), "async_images")
		} else if path == "/api/pricing" {
			require.Contains(t, w.Body.String(), "openai-video")
		}
		if path != "/api/usage/token/" {
			require.Contains(t, w.Body.String(), "gpt-4o@alpha")
			require.Contains(t, w.Body.String(), "gpt-4o@beta")
		}
	}
	for _, name := range []string{"alpha", "beta"} {
		for _, stream := range []bool{false, true} {
			req := fmt.Sprintf(`{"model":"gpt-4o@%s","messages":[{"role":"user","content":"hello"}],"stream":%t}`, name, stream)
			w := invoke(h, "/v1/chat/completions", req, lineSecret, "")
			require.Equal(t, 200, w.Code)
			if !stream {
				if managed {
					require.Equal(t, 200, control(h, "PUT", drainToken).Code)
					require.Equal(t, 503, invoke(h, "/v1/chat/completions", req, lineSecret, "").Code)
				}
				rid := w.Header().Get("X-Oneapi-Request-Id")
				require.NotEmpty(t, rid)
				path := "/api/log/?type=2&p=1&page_size=10&request_id=" + rid
				require.Equal(t, 401, invoke(h, path, "", lineSecret, "").Code)
				logs := invoke(h, path, "", strings.Repeat("r", 32), "")
				require.Equal(t, 200, logs.Code)
				require.Contains(t, logs.Body.String(), rid)
			}
			text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
			require.True(t, strings.HasSuffix(text, ":"+name))
			if managed && !stream {
				require.Equal(t, 200, control(h, "DELETE", drainToken).Code)
			}
		}
	}
	// rc.45 may drop optional nulls and render integral JSON numbers
	// without a decimal. The proof still binds the caller-facing bytes.
	for _, req := range []string{
		`{"model":"gpt-4o@alpha","messages":[{"role":"assistant","content":"ok","refusal":null},{"role":"user","content":"hello"}]}`,
		`{"model":"gpt-4o@alpha","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"list_files","strict":null,"parameters":{"type":"object","properties":{"limit":{"type":"number","minimum":1.0}}}}}]}`,
	} {
		w := invoke(h, "/v1/chat/completions", req, lineSecret, "")
		require.Equal(t, 200, w.Code)
		text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
		require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(req))+":"+digest(w.Body.Bytes())+":alpha", text)
	}
	if managed {
		t.Run("reject unsupported tool cache control", func(t *testing.T) { testRejectToolCacheControl(t, h, lab, "gpt-4o@alpha") })
		t.Run("converted tool history and JSON mode", func(t *testing.T) { testConvertedHistory(t, h, lab) })
		lab.mode.Store(25)
		req := `{"model":"gpt-4o@alpha","stream":true,"messages":[{"role":"user","content":"call list_csv"}],"tools":[{"type":"function","function":{"name":"list_csv","parameters":{"type":"object"}}}]}`
		w := invoke(h, "/v1/chat/completions", req, lineSecret, "")
		lab.mode.Store(0)
		require.Equal(t, 200, w.Code)
		require.Equal(t, 260, bytes.Count(w.Body.Bytes(), bytes.Repeat([]byte("a"), 4096)))
		require.True(t, strings.Contains(w.Body.String(), "[DONE]"))
		text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
		require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(req))+":"+digest(w.Body.Bytes())+":alpha", text)
	}
	testLineMedia(t, h)
	testSealRoundtrip(t, h, lab, "gpt-4o@beta", "beta")
	testWrongVendor(t, h, lab, "gpt-4o@beta", "beta", "alpha")
	if managed {
		require.Equal(t, 404, invoke(h, "/v1/videos", "{}", lineSecret, "").Code)
		require.Equal(t, 404, invoke(h, "/v1/async/images/generations", "{}", lineSecret, "").Code)
		return
	}
	req := `{"model":"studio-video","prompt":"square","seconds":"4"}`
	w := invoke(h, "/v1/videos", req, lineSecret, "")
	require.Equal(t, 200, w.Code)
	id := strFrom(t, w, "id")
	require.True(t, strings.HasPrefix(id, "task_"))
	key := w.Header().Get("ZG-Res-Key")
	require.Eventually(t, func() bool { x, _ := h.jobs.get(id); return x.Done }, 80*time.Second, time.Second)
	status := invoke(h, "/v1/videos/"+id, "", lineSecret, "")
	require.Equal(t, "completed", strFrom(t, status, "status"))
	text, _ := signedText(t, h, key)
	require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(req))+":"+digest(status.Body.Bytes())+":alpha", text)
	task := invoke(h, "/api/task?p=1&page_size=20&task_id="+id, "", strings.Repeat("r", 32), "")
	require.Equal(t, 200, task.Code)
	require.Contains(t, task.Body.String(), id)
	require.NotContains(t, task.Body.String(), "job_42")
	restored, err := newJobFixture(t.Context(), lab.cfg, h.signer)
	must(t, err)
	w = invoke(restored, "/v1/videos/"+id+"/content", "", lineSecret, "")
	require.Equal(t, 206, w.Code)
	require.Equal(t, "clip", w.Body.String())
}

func TestSealedAsyncLine(t *testing.T) {
	h, _ := setupLineFixture(t, false, true)
	priv, pub, err := pc.GenerateRecipientKey()
	must(t, err)
	msg := wire.Request{"model": json.RawMessage(`"gpt-image-1"`), "prompt": json.RawMessage(`"blue square"`), "n": json.RawMessage("1"), "response_format": json.RawMessage(`"b64_json"`)}
	msg, err = wire.AttachAsyncBind(msg, priv)
	must(t, err)
	sealed, err := wire.SealRequestFor(wire.ProfileAsyncImage, h.signer.EncPublicKey, msg, nil, h.signer.Address.Hex(), pub)
	must(t, err)
	data, err := json.Marshal(sealed)
	must(t, err)
	w := invoke(h, "/v1/async/images/generations", string(data), lineSecret, "")
	require.Equal(t, 202, w.Code)
	id := strFrom(t, w, "jobId")
	require.Eventually(t, func() bool {
		w = invoke(h, "/v1/async/jobs/"+id, "", lineSecret, "")
		return w.Header().Get("ZG-Res-Key") != ""
	}, time.Second*3, 10*time.Millisecond)
	require.NotContains(t, w.Body.String(), "b64_json")
	var frame wire.Response
	must(t, json.Unmarshal(w.Body.Bytes(), &frame))
	_, err = wire.OpenAsyncImageResult(priv, frame, "another-job")
	require.Error(t, err)
	opened, err := wire.OpenAsyncImageResult(priv, frame, id)
	must(t, err)
	require.Contains(t, string(opened["data"]), "b64_json")
	text, route := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	want, err := proof.SignedTextE2EE(sealed, frame)
	must(t, err)
	require.Equal(t, want, text)
	require.True(t, strings.HasSuffix(route, ":alpha"))
}

func TestLineConfig(t *testing.T) {
	cfg, err := Load("deploy/line.example.json")
	must(t, err)
	catalog, err := lineCatalog(cfg)
	must(t, err)
	require.Len(t, catalog, 3)
	require.Equal(t, "zhipu", catalog["glm-5.2@zhipu"].vendor)
	z := cfg.Vendors["zhipu"]
	z.Models["other@aliyun"] = "other"
	_, err = lineCatalog(cfg)
	require.Error(t, err)
	delete(z.Models, "other@aliyun")
	z.Models["other"] = "other"
	a := cfg.Vendors["aliyun"]
	a.Models["other"] = "other"
	a.Capabilities["other"] = []string{"/chat/completions"}
	_, err = lineCatalog(cfg)
	require.Error(t, err)
}

func TestStandaloneLineRejectsWrongEvidence(t *testing.T) {
	h, lab := setupLine(t, false)
	const path = "/v1/chat/completions"
	const raw = `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
	lab.mode.Store(14)
	w := invoke(h, path, raw, lineSecret, "")
	require.Equal(t, 502, w.Code)
	require.Empty(t, w.Header().Get("ZG-Res-Key"))
	require.Empty(t, h.proofs)
	require.Zero(t, h.reserved)
	require.Zero(t, lab.e.store.Stats().Active)
}

func TestLineRecoveredImageNeverResubmits(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	job := h.newJob("image", "alpha", "gpt-image-1", "key", "hash")
	must(t, h.jobs.save(job))
	restored, err := newJobFixture(t.Context(), lab.cfg, h.signer)
	must(t, err)
	w := invoke(restored, "/v1/async/jobs/image", "", lineSecret, "")
	require.Equal(t, "failed", strFrom(t, w, "status"))
	require.Zero(t, lab.hits["alpha"].Load())
	t.Setenv("TEETLS_JOBS_KEY", strings.Repeat("af", 32))
	_, err = newJobFixture(t.Context(), lab.cfg, h.signer)
	require.Error(t, err)
}

func TestLineMedia(t *testing.T) {
	h, _ := setupLine(t, false)
	testLineMedia(t, h)
}

func testLineMedia(t *testing.T, h *Line) {
	for _, tc := range []struct{ op, body string }{
		{"/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`},
		{"/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy"}`},
		{"/images/generations", `{"model":"gpt-image-1","prompt":"square","n":1}`},
		{"/audio/transcriptions", ""}, {"/images/edits", ""},
	} {
		t.Run(tc.op, func(t *testing.T) {
			var w *httptest.ResponseRecorder
			raw := []byte(tc.body)
			if tc.body == "" {
				var b bytes.Buffer
				m := multipart.NewWriter(&b)
				if tc.op == "/audio/transcriptions" {
					must(t, m.WriteField("model", "whisper-1"))
					file, err := m.CreateFormFile("file", "test.wav")
					must(t, err)
					_, err = file.Write(wav())
					must(t, err)
				} else {
					must(t, m.WriteField("model", "gpt-image-1"))
					must(t, m.WriteField("prompt", "square"))
					f, err := m.CreateFormFile("image", "test.png")
					must(t, err)
					_, err = f.Write([]byte("\x89PNG\r\n\x1a\nmock"))
					must(t, err)
				}
				must(t, m.Close())
				raw = b.Bytes()
				req := httptest.NewRequest("POST", "/v1"+tc.op, bytes.NewReader(raw))
				req.Header.Set("Content-Type", m.FormDataContentType())
				req.Header.Set("Authorization", "Bearer "+lineSecret)
				w = httptest.NewRecorder()
				h.ServeHTTP(w, req)
			} else {
				w = invoke(h, "/v1"+tc.op, tc.body, lineSecret, "")
			}
			require.Equal(t, 200, w.Code)
			text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
			require.Equal(t, "zg-sig-v1/teetls-route:"+digest(raw)+":"+digest(w.Body.Bytes())+":alpha", text)
		})
	}
}

func TestMixedInlineChat(t *testing.T) {
	h, lab := setupLine(t, false)
	v := lab.cfg.Vendors["alpha"]
	v.AllowConversion = true
	v.AssetHosts = []string{"cdn.alpha.test"}
	v.InlineImage = true
	lab.cfg.Vendors["alpha"] = v
	w := invoke(h, "/v1/chat/completions", `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hello"}]}`, lineSecret, "")
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "[DONE]")
	signedText(t, h, w.Header().Get("ZG-Res-Key"))
	require.Equal(t, int32(1), lab.hits["alpha"].Load())
}

func TestLineControlGuards(t *testing.T) {
	h, lab := setupLine(t, false)
	h.readKey = strings.Repeat("r", 32)
	for _, path := range []string{"/api/log/", "/api/task"} {
		for _, token := range []string{"", lineSecret} {
			require.Equal(t, 401, invoke(h, path, "", token, "").Code)
		}
		require.NotEqual(t, 401, invoke(h, path, "", h.readKey, "").Code)
	}
	_, err := h.filter("/api/pricing", []byte(`{"success":true,"group_ratio":{"line":0},"data":[]}`), "", nil)
	require.Error(t, err)
	_, pub, err := pc.GenerateRecipientKey()
	must(t, err)
	sealed, err := wire.SealRequestFor(wire.ProfileChat, h.signer.EncPublicKey, wire.Request{"model": json.RawMessage(`"gpt-4o"`), "messages": json.RawMessage(`[{"role":"user","content":"hello"}]`)}, nil, h.signer.Address.Hex(), pub)
	must(t, err)
	var env fields
	must(t, json.Unmarshal(sealed["_e2ee"], &env))
	env["key_id"] = json.RawMessage(`"AAAAAAAAAAA"`)
	sealed["_e2ee"], err = json.Marshal(env)
	must(t, err)
	raw, err := json.Marshal(sealed)
	must(t, err)
	w := invoke(h, "/v1/chat/completions", string(raw), lineSecret, "")
	require.Equal(t, http.StatusConflict, w.Code)
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	require.Empty(t, w.Header().Get("ZG-Res-Key"))
	require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"e2ee_key_mismatch","message":"e2ee_key_mismatch: refresh the quote and re-seal the request","upstream_response_received":false}}`, w.Body.String())
	require.Zero(t, lab.hits["alpha"].Load())
}

func TestLinePaidFailure(t *testing.T) {
	h, lab := setupLine(t, false)
	lab.mode.Store(14)
	w := invoke(h, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"private"}]}`, lineSecret, "")
	require.Equal(t, 502, w.Code)
	require.Equal(t, "local-123", w.Header().Get("X-Oneapi-Request-Id"))
	require.Contains(t, w.Body.String(), `"upstream_response_received":true`)
	require.NotContains(t, w.Body.String(), "private")
	require.Empty(t, w.Header().Get("ZG-Res-Key"))
	require.Empty(t, lineRequestID(http.Header{"X-Oneapi-Request-Id": []string{"a", "b"}}))
	require.Empty(t, lineRequestID(http.Header{"X-Oneapi-Request-Id": []string{"bad id"}}))
}

func TestLineImageCheckpointRetry(t *testing.T) {
	for _, mode := range []int32{0, 23} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			testCheckpointRetry(t, mode)
		})
	}
}
func testCheckpointRetry(t *testing.T, mode int32) {
	h, lab := setupLineFixture(t, false, true)
	lab.mode.Store(mode)
	j := h.jobs
	x := h.newJob("image", "alpha", "gpt-image-1", "proof", "hash")
	must(t, j.save(x))
	r := httptest.NewRequest("POST", lab.cfg.Vendors["alpha"].Origin+"/images/generations", strings.NewReader(`{"model":"gpt-image-1","prompt":"square"}`))
	r.Header.Set("Content-Type", "application/json")
	must(t, h.processImage(&x, r, nil))
	dir := j.disk.dir
	must(t, os.Rename(dir, dir+"-paused"))
	defer os.Rename(dir+"-paused", dir)
	done := make(chan struct{})
	go func() { defer close(done); j.checkpointImage(t.Context(), x) }()
	path := "/v1/async/jobs/image"
	require.Eventually(t, func() bool { return invoke(h, path, "", lineSecret, "").Code == 503 }, time.Second, time.Millisecond)
	w := invoke(h, path, "", lineSecret, "")
	require.Contains(t, w.Body.String(), `"upstream_response_received":true`)
	if mode == 23 {
		require.Empty(t, w.Header().Get("X-Oneapi-Request-Id"))
	} else {
		require.Equal(t, "local-123", w.Header().Get("X-Oneapi-Request-Id"))
	}
	require.Empty(t, w.Header().Get("ZG-Res-Key"))
	must(t, os.Rename(dir+"-paused", dir))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("no recovery")
	}
	w = invoke(h, path, "", lineSecret, "")
	require.Equal(t, "completed", strFrom(t, w, "status"))
	require.Equal(t, "proof", w.Header().Get("ZG-Res-Key"))
	require.Equal(t, int32(1), lab.hits["alpha"].Load())
}

func TestLineLogScope(t *testing.T) {
	h, lab := setupLine(t, false)
	h.admin = "admin-only"
	h.readKey = strings.Repeat("r", 32)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/usage/token/":
			if r.Header.Get("Authorization") != "Bearer line-alpha" {
				t.Error("missing line credential")
			}
			fmt.Fprint(w, `{"code":true,"data":{"name":"line-name"}}`)
		case "/api/log/":
			q := r.URL.Query()
			if r.Header.Get("Authorization") != "Bearer admin-only" || len(q["token_name"]) != 1 || q.Get("token_name") != "line-name" {
				t.Error("unscoped query")
			}
			token, id := "line-name", "abc"
			if q.Get("request_id") == "wrong-token" {
				token, id = "another-line", "wrong-token"
			}
			fmt.Fprintf(w, `{"success":true,"data":{"total":1,"items":[{"token_name":%q,"request_id":%q,"quota":1}]}}`, token, id)
		default:
			t.Error("unexpected endpoint")
		}
	}))
	t.Cleanup(relay.Close)
	lab.cfg.NewAPI = relay.URL
	for _, query := range []string{"type=2&p=1&page_size=10&request_id=abc", "type=2&p=1&page_size=100&token_name=line-name&start_timestamp=1&end_timestamp=2"} {
		w := invoke(h, "/api/log/?"+query, "", h.readKey, "")
		require.Equal(t, 200, w.Code)
		require.Contains(t, w.Body.String(), `"request_id":"abc"`)
	}
	for _, id := range []string{"different", "wrong-token"} {
		require.Equal(t, 502, invoke(h, "/api/log/?type=2&p=1&page_size=10&request_id="+id, "", h.readKey, "").Code)
	}
	require.Equal(t, 400, invoke(h, "/api/log/?type=2&p=1&page_size=100&token_name=other&start_timestamp=1&end_timestamp=2", "", h.readKey, "").Code)
}

func TestLineOrphanCleanup(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	file := h.jobs.disk.dir + "/.pending-12345"
	must(t, os.WriteFile(file, []byte("interrupted"), 0600))
	_, err := newJobFixture(t.Context(), lab.cfg, h.signer)
	must(t, err)
	_, err = os.Stat(file)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAsyncFormatBeforeDispatch(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	raw := `{"model":"gpt-image-1","response_format":"url","prompt":"drawing"}`
	require.True(t, validAsyncImageFormat("application/json", []byte(raw), true))
	require.Equal(t, 400, invoke(h, "/v1/async/images/generations", raw, lineSecret, "").Code)
	for _, formats := range [][]string{{"url"}, {"url", "b64_json"}, {"b64_json", "url"}} {
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		must(t, m.WriteField("model", "gpt-image-1"))
		for _, s := range formats {
			must(t, m.WriteField("response_format", s))
		}
		must(t, m.Close())
		r := httptest.NewRequest("POST", "/v1/async/images/edits", &b)
		r.Header.Set("Authorization", "Bearer "+lineSecret)
		r.Header.Set("Content-Type", m.FormDataContentType())
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, 400, w.Code)
	}
	require.Empty(t, h.jobs.items)
	require.Zero(t, lab.hits["alpha"].Load())
}

func TestLinePricingAndProofIsolation(t *testing.T) {
	h, _ := setupLine(t, false)
	feed := `{"success":true,"group_ratio":{"line":1},"data":[{"model_name":"gpt-4o","enable_groups":["other"],"supported_endpoint_types":["openai"],"description":"unavailable"},{"model_name":"gpt-4o","enable_groups":["line"],"supported_endpoint_types":["openai"],"description":"visible"},{"model_name":"tts-1","enable_groups":["all"],"supported_endpoint_types":["audio-speech"],"description":"everyone"}]}`
	result, err := h.filter("/api/pricing", []byte(feed), "", nil)
	must(t, err)
	raw, err := json.Marshal(result)
	must(t, err)
	require.Contains(t, string(raw), "visible")
	require.Contains(t, string(raw), "everyone")
	require.NotContains(t, string(raw), "unavailable")
	h.proofs["expired"] = cachedProof{body: []byte(`{"text":"expired"}`), expires: time.Now().Add(-time.Second)}
	require.Equal(t, 404, invoke(h, "/v1/signature/expired", "", lineSecret, "").Code)
}

func TestLineSpeechPluginPrefix(t *testing.T) {
	h, lab := setupLine(t, false)
	for _, path := range []string{"/v1/plugin/v1/audio/speech", "/tts/v1/audio/speech"} {
		v := lab.cfg.Vendors["alpha"]
		v.PluginPaths = map[string]string{"/audio/speech": path}
		lab.cfg.Vendors["alpha"] = v
		_, err := lineCatalog(lab.cfg)
		must(t, err)
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/pricing" {
				fmt.Fprintf(w, `{"success":true,"group_ratio":{"line":1},"supported_endpoint":{"audio-speech":{"path":%q,"method":"POST"}},"data":[{"model_name":"tts-1","enable_groups":["line"],"supported_endpoint_types":["audio-speech"]}]}`, path)
				return
			}
			if r.URL.Path != path || r.Method != "POST" {
				t.Error("wrong New API plugin path")
			}
			w.Header().Set("X-Oneapi-Request-Id", "tts-request")
			w.WriteHeader(429)
		}))
		lab.cfg.NewAPI = relay.URL
		const raw = `{"model":"tts-1","input":"hello","voice":"alloy"}`
		pricing := invoke(h, "/api/pricing", "", "", "")
		require.Equal(t, 200, pricing.Code)
		var feed struct {
			Endpoints map[string]fields `json:"supported_endpoint"`
		}
		must(t, json.Unmarshal(pricing.Body.Bytes(), &feed))
		discovered := str(feed.Endpoints["audio-speech"]["path"])
		require.Equal(t, path, discovered)
		w := invoke(h, discovered, raw, lineSecret, "")
		require.Equal(t, 429, w.Code)
		require.Equal(t, "tts-request", w.Header().Get("X-Oneapi-Request-Id"))
		require.Equal(t, 404, invoke(h, "/other/v1/audio/speech", raw, lineSecret, "").Code)
		relay.Close()
	}
}

func TestLineStreamMismatch(t *testing.T) {
	h, lab := setupLine(t, false)
	lab.mode.Store(22)
	for _, stream := range []bool{true, false} {
		raw := fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"messages":[{"role":"user","content":"hello"}]}`, stream)
		w := invoke(h, "/v1/chat/completions", raw, lineSecret, "")
		require.Equal(t, 502, w.Code)
		require.Contains(t, w.Body.String(), "unexpected_response_format")
		require.Equal(t, "local-123", w.Header().Get("X-Oneapi-Request-Id"))
		require.Empty(t, w.Header().Get("ZG-Res-Key"))
		require.Empty(t, h.proofs)
		require.Zero(t, h.reserved)
	}
}

func TestLineDuplicateUpstream(t *testing.T) {
	h, _ := setupLineFixture(t, false, true)
	x := h.newJob("id", "alpha", "studio-video", "key", "hash")
	x.Video = true
	must(t, h.jobs.save(x))
	for _, suffix := range []string{"", "/content"} {
		req := httptest.NewRequest("GET", "/v1/videos/id"+suffix, nil)
		req.Header.Set("Authorization", "Bearer "+lineSecret)
		req.Header.Add("X-0G-Upstream", "alpha")
		req.Header.Add("X-0G-Upstream", "beta")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, 404, w.Code)
	}
}

func TestAsyncImageUnverifiedReconciliation(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	lab.mode.Store(14)
	w := invoke(h, "/v1/async/images/generations", `{"model":"gpt-image-1","prompt":"square"}`, lineSecret, "")
	require.Equal(t, 202, w.Code)
	id := strFrom(t, w, "jobId")
	path := "/v1/async/jobs/" + id
	require.Eventually(t, func() bool { x, _ := h.jobs.get(id); return x.Done }, 3*time.Second, 10*time.Millisecond)
	x, _ := h.jobs.get(id)
	require.True(t, x.ResponseReceived)
	restored, err := newJobFixture(t.Context(), lab.cfg, h.signer)
	must(t, err)
	for _, line := range []*Line{h, restored} {
		w = invoke(line, path, "", lineSecret, "")
		require.Equal(t, "failed", strFrom(t, w, "status"))
		require.Equal(t, "local-123", w.Header().Get("X-Oneapi-Request-Id"))
		require.Empty(t, w.Header().Get("ZG-Res-Key"))
		require.Equal(t, 404, invoke(line, "/v1/signature/"+x.ProofID, "", lineSecret, "").Code)
	}
	require.Equal(t, int32(1), lab.hits["alpha"].Load())
}

func TestExplicitEmptyUpstream(t *testing.T) {
	h, lab := setupLine(t, false)
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+lineSecret)
	req.Header.Set("X-0G-Upstream", "")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, 403, w.Code)
	require.Zero(t, lab.hits["alpha"].Load())
}

func TestSpeechPricingRouteMatch(t *testing.T) {
	h, lab := setupLine(t, false)
	const plugin = "/tts/v1/audio/speech"
	for _, tc := range []struct {
		local, kind, path, method string
		admit                     bool
	}{
		{"", "audio-speech", "/v1/audio/speech", "", true},
		{"", "audio-speech", "/v1/audio/speech", "GET", false},
		{"", "audio-speech", plugin, "POST", false},
		{plugin, "audio-speech", "/wrong/v1/audio/speech", "POST", false},
		{plugin, "audio-speech", plugin, "GET", false},
		{plugin, "audio-speech", plugin, "", false},
		{plugin, "audio-speech", plugin, "POST", true},
		{plugin, "custom", plugin, "post", true},
		{plugin, "custom", plugin, "GET", false},
	} {
		v := lab.cfg.Vendors["alpha"]
		v.PluginPaths = map[string]string{"/audio/speech": tc.local}
		lab.cfg.Vendors["alpha"] = v
		raw := fmt.Sprintf(`{"success":true,"group_ratio":{"line":1},"supported_endpoint":{%q:{"path":%q,"method":%q}},"data":[{"model_name":"tts-1","enable_groups":["line"],"supported_endpoint_types":[%q]}]}`, tc.kind, tc.path, tc.method, tc.kind)
		result, err := h.filter("/api/pricing", []byte(raw), "", nil)
		must(t, err)
		b, err := json.Marshal(result)
		must(t, err)
		require.Equal(t, tc.admit, strings.Contains(string(b), "tts-1"), tc)
		require.Equal(t, tc.admit, strings.Contains(string(b), tc.path), tc)
	}
}

func TestEquivalentLineKeysRejected(t *testing.T) {
	h, lab := setupLine(t, false)
	for _, pair := range [][2]string{{lineSecret, "sk-" + lineSecret}, {"sk-" + lineSecret, lineSecret}} {
		t.Setenv(lab.cfg.Line.AccessEnv, pair[0])
		t.Setenv(lab.cfg.Line.TokenEnv, pair[1])
		_, err := NewLine(t.Context(), lab.cfg, h.signer)
		require.ErrorContains(t, err, "reused supply line credentials")
	}
}

func TestPublicProofOnly(t *testing.T) {
	line, _ := setupLine(t, false)
	const path = "/v1/chat/completions"
	const raw = `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
	for _, key := range []string{"", "bad"} {
		require.Equal(t, 401, invoke(line, path, raw, key, "").Code)
		for _, p := range []string{"/api/log/", "/api/task", "/v1/models", "/v1/videos/id", "/v1/async/jobs/id", "/internal/drain-status"} {
			require.Equal(t, 401, invoke(line, p, "", key, "").Code, p)
		}
	}
	w := invoke(line, path, raw, lineSecret, "")
	require.Equal(t, 200, w.Code)
	proof := "/v1/signature/" + w.Header().Get("ZG-Res-Key")
	for _, key := range []string{"", "bad", lineSecret} {
		got := invoke(line, proof, "", key, "")
		require.Equal(t, 200, got.Code)
		require.Equal(t, "no-store", got.Header().Get("Cache-Control"))
		require.Contains(t, got.Body.String(), "signature")
		require.NotContains(t, got.Body.String(), "hello")
	}
	require.Equal(t, 401, invoke(line, proof, raw, "", "").Code)
	require.Equal(t, 404, invoke(line, proof+"/extra", "", "", "").Code)
	require.Equal(t, 404, invoke(line, "/v1/signature/missing", "", "", "").Code)
}

func TestLineSealedSyncImage(t *testing.T) {
	h, _ := setupLine(t, false)
	priv, pub, err := pc.GenerateRecipientKey()
	must(t, err)
	var msg wire.Request
	must(t, json.Unmarshal([]byte(`{"model":"gpt-image-1","prompt":"square","response_format":"b64_json","n":2}`), &msg))
	msg, err = wire.AttachResponseBind(wire.ProfileImage, msg, priv)
	must(t, err)
	sealed, err := sealSyncTestRequest(h, wire.ProfileImage, msg, "alpha", pub)
	must(t, err)
	b, err := json.Marshal(sealed)
	must(t, err)
	w := invoke(h, "/v1/images/generations", string(b), lineSecret, "")
	require.Equal(t, 200, w.Code, w.Body.String())
	var frame wire.Response
	must(t, json.Unmarshal(w.Body.Bytes(), &frame))
	require.NotContains(t, frame, "data")
	require.JSONEq(t, `{"output_images":1,"total_tokens":2,"input_tokens":1,"output_tokens":1}`, string(frame["usage"]))
	op, err := wire.NewBoundResponseOpenerFor(wire.ProfileImage, priv, frame)
	must(t, err)
	opened, err := op.OpenFrame(frame)
	must(t, err)
	require.Contains(t, string(opened["data"]), "b64_json")
	text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	want, err := proof.SignedTextE2EE(sealed, frame)
	must(t, err)
	require.Equal(t, want, text)
}

func TestDeliveredImagesRejectsIncompleteOutput(t *testing.T) {
	for _, raw := range []string{`{}`, `{"data":[]}`, `{"data":[{"url":"https://example.org/image"}]}`, `{"data":[{"b64_json":"!"}]}`, `{"data":[{"b64_json":"dGV4dA=="}]}`} {
		_, err := deliveredImages([]byte(raw))
		require.ErrorIs(t, err, errInvalidFrame)
	}
}

func TestLineSealedDecisions(t *testing.T) {
	h, _ := setupLine(t, false)
	priv, pub, err := pc.GenerateRecipientKey()
	must(t, err)
	var msg wire.Request
	must(t, json.Unmarshal([]byte(`{"model":"vela","state":"private","questions":{"task":{"type":"choice","criteria":{"a":"yes","b":"no"}}}}`), &msg))
	msg, err = wire.AttachResponseBind(wire.ProfileDecisions, msg, priv)
	must(t, err)
	sealed, err := sealSyncTestRequest(h, wire.ProfileDecisions, msg, "alpha", pub)
	must(t, err)
	raw, err := json.Marshal(sealed)
	must(t, err)
	require.NotContains(t, string(raw), "private")
	w := invoke(h, "/v1/decisions", string(raw), lineSecret, "alpha")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	b := w.Body.Bytes()
	text, route := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	require.True(t, strings.HasSuffix(route, ":alpha"))
	var frame wire.Response
	must(t, json.Unmarshal(b, &frame))
	want, err := proof.SignedTextE2EE(sealed, frame)
	must(t, err)
	require.Equal(t, want, text)
	require.NotContains(t, frame, "answers")
	op, err := wire.NewBoundResponseOpenerFor(wire.ProfileDecisions, priv, frame)
	must(t, err)
	out, err := op.OpenFrame(frame)
	must(t, err)
	require.Contains(t, string(out["answers"]), "choice")
}

func TestAsyncTeeRoutePolicy(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	for _, tc := range []struct{ vendor, pin, status string }{
		{"beta", lab.fp["alpha"], "forbidden"},
		{"alpha", strings.Repeat("0", 64), "failed"},
		{"alpha", lab.fp["alpha"], "completed"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			priv, pub, err := pc.GenerateRecipientKey()
			must(t, err)
			policy, err := json.Marshal(sealedRoutePolicy{Vendor: tc.vendor, Pins: []string{tc.pin}})
			must(t, err)
			req := wire.Request{"model": json.RawMessage(`"gpt-image-1"`), "prompt": json.RawMessage(`"blue"`), "response_format": json.RawMessage(`"b64_json"`), "_teetls_route": policy}
			req, err = wire.AttachAsyncBind(req, priv)
			must(t, err)
			fields := []string{"prompt", "_bind", "_teetls_route"}
			sealed, err := wire.SealRequestFor(wire.ProfileAsyncImage, h.signer.EncPublicKey, req, fields, h.signer.Address.Hex(), pub)
			must(t, err)
			raw, err := json.Marshal(sealed)
			must(t, err)
			clear, _, _, err := h.openTurn("/images/generations", raw, true)
			must(t, err)
			require.NotContains(t, string(clear), "_teetls_route")
			w := invoke(h, "/v1/async/images/generations", string(raw), lineSecret, "")
			if tc.status == "forbidden" {
				require.Equal(t, 403, w.Code)
				return
			}
			require.Equal(t, 202, w.Code)
			id := strFrom(t, w, "jobId")
			require.Eventually(t, func() bool {
				w = invoke(h, "/v1/async/jobs/"+id, "", lineSecret, "")
				return strFrom(t, w, "status") == tc.status
			}, 3*time.Second, 10*time.Millisecond)
			if tc.status == "failed" {
				require.Empty(t, w.Header().Get("ZG-Res-Key"))
				require.NotContains(t, w.Body.String(), "data")
			}
		})
	}
}

// Check the actual vendor request as well as the proof over the external bytes.
func testConvertedHistory(t *testing.T, h *Line, lab *lab) {
	lab.mode.Store(mockJSONMode)
	defer lab.mode.Store(0)
	const messages = `[
 {"role":"user","content":"查天气"},
 {"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"上海\"}"}}]},
 {"role":"tool","tool_call_id":"call_1","content":"晴"},
 {"role":"user","content":"Return JSON"}]`
	const tools = `[{"type":"function","function":{"name":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"},"cities":{"type":"array","items":{"type":"string","enum":["北京","上海"]}},"limit":{"type":"integer","minimum":1.0}}}}}]`
	for _, stream := range []bool{false, true} {
		req := fmt.Sprintf(`{"model":"gpt-4o@alpha","messages":%s,"tools":%s,"tool_choice":"auto","response_format":{"type":"json_object"},"stream":%t}`, messages, tools, stream)
		before := lab.hits["alpha"].Load()
		w := invoke(h, "/v1/chat/completions", req, lineSecret, "")
		require.Equal(t, 200, w.Code)
		require.Equal(t, before+1, lab.hits["alpha"].Load())
		var wire struct {
			Model    string
			Messages []json.RawMessage
			Tools    json.RawMessage
			Choice   string          `json:"tool_choice"`
			Format   json.RawMessage `json:"response_format"`
			Stream   bool
		}
		require.NoError(t, json.Unmarshal(lab.wireChat.Load().([]byte), &wire))
		require.Equal(t, "gpt-4o", wire.Model)
		require.Equal(t, stream, wire.Stream)
		require.Equal(t, "auto", wire.Choice)
		require.JSONEq(t, `{"type":"json_object"}`, string(wire.Format))
		require.JSONEq(t, tools, string(wire.Tools))
		require.Len(t, wire.Messages, 4)
		require.JSONEq(t, `{"role":"user","content":"查天气"}`, string(wire.Messages[0]))
		require.JSONEq(t, `{"role":"user","content":"Return JSON"}`, string(wire.Messages[3]))
		require.JSONEq(t, `{"role":"tool","tool_call_id":"call_1","content":"晴"}`, string(wire.Messages[2]))
		var assistant struct {
			Calls []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		require.NoError(t, json.Unmarshal(wire.Messages[1], &assistant))
		require.Len(t, assistant.Calls, 1)
		require.Equal(t, "call_1", assistant.Calls[0].ID)
		require.Equal(t, "weather", assistant.Calls[0].Function.Name)
		require.JSONEq(t, `{"city":"上海"}`, assistant.Calls[0].Function.Arguments)
		require.Contains(t, w.Body.String(), `{\"ok\":true}`)
		require.Equal(t, stream, strings.Contains(w.Body.String(), "[DONE]"))
		text, _ := signedText(t, h, w.Header().Get("ZG-Res-Key"))
		require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(req))+":"+digest(w.Body.Bytes())+":alpha", text)
	}
}

func TestConvertedChatProofBoundary(t *testing.T) {
	h, lab := setupLine(t, false)
	v := lab.cfg.Vendors["alpha"]
	v.AllowConversion = true
	lab.cfg.Vendors["alpha"] = v
	for _, tc := range []struct {
		name   string
		mode   int32
		stream bool
	}{
		{"wrong host", 5, false}, {"expired", 6, false}, {"untrusted", 7, false}, {"vendor mismatch", 14, false}, {"truncated", 4, true}, {"rotated certificate", 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab.e.client.CloseIdleConnections()
			lab.mode.Store(tc.mode)
			req := fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],"stream":%t}`, tc.stream)
			w := invoke(h, "/v1/chat/completions", req, lineSecret, "")
			id := w.Header().Get("ZG-Res-Key")
			if tc.mode == 8 {
				require.Equal(t, 200, w.Code)
				require.Contains(t, w.Body.String(), "[DONE]")
				text, _ := signedText(t, h, id)
				require.Equal(t, "zg-sig-v1/teetls-route:"+digest([]byte(req))+":"+digest(w.Body.Bytes())+":alpha", text)
				return
			}
			if !tc.stream {
				require.GreaterOrEqual(t, w.Code, 400)
			}
			require.NotContains(t, w.Body.String(), "[DONE]")
			if id != "" {
				require.Equal(t, 404, invoke(h, "/v1/signature/"+id, "", lineSecret, "").Code)
			}
		})
	}
}

func sealSyncTestRequest(h *Line, profile wire.Profile, msg wire.Request, vendor string, pub []byte) (wire.Request, error) {
	policy, err := json.Marshal(sealedRoutePolicy{Vendor: vendor})
	if err != nil {
		return nil, err
	}
	msg["_teetls_route"] = policy
	fields := []string{"_teetls_route", "_bind"}
	for _, f := range wire.DefaultSealedFieldsFor(profile) {
		if _, ok := msg[f]; ok && f != "_bind" {
			fields = append(fields, f)
		}
	}
	return wire.SealRequestFor(profile, h.signer.EncPublicKey, msg, fields, h.signer.Address.Hex(), pub, wire.DefaultUnboundFields()...)
}

// A line makes no content signature, so it refuses a request that asks for one,
// before the vendor is called: `_proof` must not reach the vendor, and an answer
// without the signature would break the promise made to the sender.
func TestLineRefusesAContentProofRequest(t *testing.T) {
	h, lab := setupLine(t, false)
	for _, profile := range []wire.Profile{wire.ProfileChat, wire.ProfileAnthropic} {
		priv, pub, err := pc.GenerateRecipientKey()
		must(t, err)
		salt, err := wire.NewContentSalt()
		must(t, err)
		send := func(salt string) *httptest.ResponseRecorder {
			msg := wire.Request{"model": json.RawMessage(`"gpt-4o"`), "max_tokens": json.RawMessage(`16`), "messages": json.RawMessage(`[{"role":"user","content":"private-message"}]`)}
			msg, err := wire.AttachResponseBind(profile, msg, priv)
			must(t, err)
			if salt != "" {
				msg, err = wire.AttachContentProof(profile, msg, salt)
				must(t, err)
			}
			policy, err := json.Marshal(sealedRoutePolicy{Vendor: "alpha"})
			must(t, err)
			msg["_teetls_route"] = policy
			fields := []string{"_teetls_route", "_bind", "messages"}
			if salt != "" {
				fields = append(fields, "_proof")
			}
			sealed, err := wire.SealRequestFor(profile, h.signer.EncPublicKey, msg, fields, h.signer.Address.Hex(), pub, wire.DefaultUnboundFields()...)
			must(t, err)
			b, err := json.Marshal(sealed)
			must(t, err)
			path := "/v1/chat/completions"
			if profile == wire.ProfileAnthropic {
				path = "/v1/messages"
			}
			return invoke(h, path, string(b), lineSecret, "alpha")
		}
		before := lab.hits["alpha"].Load()
		require.Equal(t, 400, send(salt).Code, profile)
		require.Equal(t, before, lab.hits["alpha"].Load(), "the vendor was called")
		if profile == wire.ProfileChat {
			require.Equal(t, 200, send("").Code, "the same request without it")
		}
	}
}

// Exercise an otherwise valid Router rewrite, including the matching clear header.
func testWrongVendor(t *testing.T, h *Line, lab *lab, alias, actual, expected string) {
	t.Helper()
	for _, stream := range []bool{false, true} {
		priv, pub, err := pc.GenerateRecipientKey()
		must(t, err)
		msg := wire.Request{"model": json.RawMessage(`"gpt-4o"`), "messages": json.RawMessage(`[{"role":"user","content":"private"}]`), "stream": json.RawMessage(fmt.Sprint(stream))}
		msg, err = wire.AttachResponseBind(wire.ProfileChat, msg, priv)
		must(t, err)
		sealed, err := sealSyncTestRequest(h, wire.ProfileChat, msg, expected, pub)
		must(t, err)
		sealed["model"], err = json.Marshal(alias)
		must(t, err)
		raw, err := json.Marshal(sealed)
		must(t, err)
		clear, _, turn, err := h.openTurn("/chat/completions", raw, false)
		must(t, err)
		require.NotContains(t, string(clear), "_teetls_route")
		require.Equal(t, expected, turn.route.Vendor)
		for _, header := range []string{"", actual} {
			before := lab.hits["alpha"].Load() + lab.hits["beta"].Load()
			w := invoke(h, "/v1/chat/completions", string(raw), lineSecret, header)
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Empty(t, w.Header().Get("ZG-Res-Key"))
			require.Equal(t, before, lab.hits["alpha"].Load()+lab.hits["beta"].Load())
		}
	}
}

func TestSyncVendorRequired(t *testing.T) {
	h, lab := setupLine(t, false)
	testWrongVendor(t, h, lab, "gpt-4o", "alpha", "beta")
	_, pub, err := pc.GenerateRecipientKey()
	must(t, err)
	for _, test := range []struct {
		name, policy string
		encrypt      bool
	}{
		{"missing", "", false}, {"plaintext", `{"vendor":"alpha"}`, false}, {"empty", `{"vendor":""}`, true}, {"malformed", `"alpha"`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := wire.Request{"model": json.RawMessage(`"gpt-4o"`), "messages": json.RawMessage(`[{"role":"user","content":"private"}]`)}
			fields := []string{"messages"}
			if test.policy != "" {
				msg["_teetls_route"] = json.RawMessage(test.policy)
			}
			if test.encrypt {
				fields = append(fields, "_teetls_route")
			}
			sealed, err := wire.SealRequestFor(wire.ProfileChat, h.signer.EncPublicKey, msg, fields, h.signer.Address.Hex(), pub)
			must(t, err)
			raw, err := json.Marshal(sealed)
			must(t, err)
			w := invoke(h, "/v1/chat/completions", string(raw), lineSecret, "alpha")
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Empty(t, w.Header().Get("ZG-Res-Key"))
			require.Zero(t, lab.hits["alpha"].Load())
		})
	}
}

func TestSyncVendorUsesPublicIdentity(t *testing.T) {
	h, lab := setupLine(t, false)
	v := lab.cfg.Vendors["alpha"]
	v.identity = "shared"
	lab.cfg.Vendors["alpha"] = v
	testWrongVendor(t, h, lab, "gpt-4o", "shared", "alpha")
	priv, pub, err := pc.GenerateRecipientKey()
	must(t, err)
	msg, err := wire.AttachResponseBind(wire.ProfileChat, wire.Request{"model": json.RawMessage(`"gpt-4o"`), "messages": json.RawMessage(`[{"role":"user","content":"private"}]`)}, priv)
	must(t, err)
	sealed, err := sealSyncTestRequest(h, wire.ProfileChat, msg, "shared", pub)
	must(t, err)
	raw, err := json.Marshal(sealed)
	must(t, err)
	w := invoke(h, "/v1/chat/completions", string(raw), lineSecret, "shared")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int32(1), lab.hits["alpha"].Load())
	_, route := signedText(t, h, w.Header().Get("ZG-Res-Key"))
	require.True(t, strings.HasSuffix(route, ":shared"))
}
