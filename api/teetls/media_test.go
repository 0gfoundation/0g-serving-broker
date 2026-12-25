package teetls

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfig(t *testing.T) {
	for _, file := range []string{"deploy/routes.example.json", "deploy/plugins.example.json"} {
		cfg, err := Load(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"http://example.org", "https://127.0.0.1", "https://user:pass@example.org", "https://example.org?q=1"} {
			v := cfg.Vendors["aliyun"]
			v.Origin = bad
			cfg.Vendors["aliyun"] = v
			b, _ := json.Marshal(cfg)
			p := filepath.Join(t.TempDir(), "cfg")
			if err := os.WriteFile(p, b, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(p); err == nil {
				t.Fatal(bad)
			}
		}
	}
	for _, a := range []string{"video-generation", "text-to-image", "image-editing", "speech-to-text", "embedding"} {
		for _, b := range []string{"video-generation", "text-to-image", "image-editing", "speech-to-text", "embedding"} {
			if AllowsOperation(a, ServiceOperation(b)) != (a == b) {
				t.Fatal(a, b)
			}
		}
	}
}
func TestMultipartAndSpeech(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		f, _ := w.CreateFormFile("file", "clip.wav")
		f.Write([]byte("test-audio"))
		if duplicate {
			w.WriteField("model", "a")
			w.WriteField("model", "b")
		}
		w.Close()
		ct := w.FormDataContentType()
		if duplicate {
			if _, err := modelFromBody(ct, buf.Bytes()); err == nil {
				t.Fatal("duplicate")
			}
			continue
		}
		b, err := defaultMediaModel(ct, buf.Bytes(), "m")
		if err != nil {
			t.Fatal(err)
		}
		if m, err := modelFromBody(ct, b); err != nil || m != "m" {
			t.Fatal(m, err)
		}
		if h, err := speechDigest("/audio/transcriptions", ct, b); err != nil || h != digest([]byte("test-audio")) {
			t.Fatal(h, err)
		}
	}
	for _, body := range []string{`{"input":"你好"}`, `{"text":"你好"}`, `{"input":{"text":"你好"}}`} {
		h, err := speechDigest("/audio/speech", "application/json", []byte(body))
		if err != nil || h != digest([]byte("你好")) {
			t.Fatal(h, err)
		}
	}
	if _, err := readBounded(strings.NewReader("123"), 2); err == nil {
		t.Fatal("oversized body")
	}
}
func TestVideoDialects(t *testing.T) {
	for name, body := range map[string]string{
		"vidu":     `{"task_id":"1","state":"success","creations":[{"url":"url"}]}`,
		"seedance": `{"id":"1","status":"succeeded","content":{"video_url":"url"}}`,
		"pixverse": `{"Resp":{"video_id":1,"status":1,"url":"url"}}`,
		"bailian":  `{"output":{"task_status":"SUCCEEDED","task_id":"1","video_url":"url"}}`,
		"minimax":  `{"task":{"id":"1","status":"succeeded","content":{"url":"url"}}}`} {
		t.Run(name, func(t *testing.T) {
			v, err := videoResponse(name, []byte(body))
			if err != nil || !v.completed || v.video != "url" || v.id != "1" {
				t.Fatal(v, err)
			}
		})
	}
	b, err := videoInput("application/json", []byte(`{"model":"MiniMax-H3","prompt":"x","input_reference":{"file_id":"ref"}}`), 4096, "minimax", "MiniMax-H3")
	if err != nil || !bytes.Contains(b, []byte(`"first_frame_file_id":"ref"`)) || !bytes.Contains(b, []byte(`"seconds":4`)) {
		t.Fatal(string(b), err)
	}
	for _, url := range []string{"http://cdn.example/a", "https://cdn.example.evil.test/x", "https://user@cdn.example/a"} {
		if assetAllowed(url, []string{"cdn.example"}) {
			t.Fatal(url)
		}
	}
}
func TestSSE(t *testing.T) {
	for op, end := range map[string]string{"/chat/completions": "[DONE]", "/messages": `{"type":"message_stop"}`, "/responses": `{"type":"response.completed"}`, "/audio/transcriptions": `{"type":"transcript.text.done"}`, "unknown": "partial"} {
		data := []byte("data: {}\n\ndata: " + end + "\r\n\r\n")
		for i := range len(data) {
			s := streamDigest{operation: op}
			s.add(data[:i])
			s.add(data[i:])
			h, ok := s.finish()
			if ok != (end != "partial") || (ok && h != digest(data)) {
				t.Fatal(i, end)
			}
		}
	}
}

func TestVideoDurationFields(t *testing.T) {
	for _, raw := range []string{`{"duration":12}`, `{"metadata":{"duration":12}}`, `{"metadata":{"frames":123}}`, `{"seconds":true}`, `{"seconds":"12"}{}`} {
		if _, err := videoInput("application/json", []byte(raw), 4096, "seedance", "seedance-2-5"); err == nil {
			t.Fatal(raw)
		}
	}
	got, err := videoInput("application/json", []byte(`{"seconds":"12"}`), 4096, "seedance", "seedance-2-5")
	must(t, err)
	if !bytes.Contains(got, []byte(`"seconds":12`)) {
		t.Fatal(string(got))
	}
}
