package teetls

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func mockMedia(w http.ResponseWriter, r *http.Request, v Vendor) {
	url := v.Origin + "/clip"
	if r.URL.Path == v.Operations["/audio/speech"] {
		fmt.Fprintf(w, `{"status":"completed","request_id":"tts","output":{"data":%q,"audio":{"url":%q},"response_format":"mp3"},"usage":{"characters":5,"chars":5}}`, url, url)
		return
	}
	if r.URL.Path == v.Operations["/images/generations"] {
		fmt.Fprintf(w, `{"request_id":"img","data":[{"url":%q}],"tokenhub_usage":{"total_tokens":3}}`, v.Origin+"/picture")
		return
	}
	id := "12345"
	if r.Method == "POST" {
		fmt.Fprintf(w, `{"id":%q,"task_id":%q,"output":{"task_id":%q},"Resp":{"video_id":%q}}`, id, id, id, id)
		return
	}
	if r.URL.Path != v.VideoPollPrefix+id {
		http.Error(w, "wrong vendor id", 404)
		return
	}
	fmt.Fprintf(w, `{"id":"12345","task_id":"12345","state":"success","status":"succeeded","duration":5,"usage":{"completion_tokens":20,"output_video_duration":5,"input_video_duration":0},"content":{"video_url":%[1]q},"output":{"task_id":"12345","task_status":"SUCCEEDED","video_url":%[1]q},"task":{"id":"12345","duration":5,"status":"succeeded","content":{"url":%[1]q}},"Resp":{"video_id":"12345","status":1,"url":%[1]q},"creations":[{"url":%[1]q}]}`, url)
}

func TestNewAPIMedia(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("requires isolated Docker network")
	}
	l := newLab(t, true)
	for _, row := range [][3]string{
		{"alpha", "/messages", `{"model":"gpt-4o","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`},
		{"alpha", "/responses", `{"model":"gpt-4o","input":"hello"}`},
		{"alpha", "/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`},
		{"alpha", "/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy"}`},
		{"alpha", "/images/generations", `{"model":"gpt-image-1","prompt":"tree","n":1}`},
		{"tokenhub", "/audio/speech", `{"model":"eleven_v4","input":"hello","voice":"21m00Tcm4TlvDq8ikWAM"}`},
		{"bailian", "/audio/speech", `{"model":"qwen-audio-3.1-tts-plus","input":"hello","voice":"longanlingxin_v3.1"}`},
		{"tokenhub-hy-image-v3", "/images/generations", `{"model":"hy-image-v3","prompt":"tree"}`},
	} {
		t.Run(row[0]+row[1], func(t *testing.T) {
			code, b, fp, err := l.send(row[0], row[1], "application/json", []byte(row[2]))
			if code != 200 || err != nil || fp != l.fp[row[0]] || b == "" {
				t.Fatalf("%d %.250s err=%v hits=%v", code, b, err, l.hits[row[0]].Load())
			}
			if strings.HasPrefix(row[0], "tokenhub-hy") && !strings.Contains(b, "b64_json") {
				t.Fatal("not inlined")
			}
		})
	}
	for _, op := range []string{"/audio/transcriptions", "/images/edits"} {
		t.Run(op, func(t *testing.T) {
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			if op == "/audio/transcriptions" {
				w.WriteField("model", "whisper-1")
				f, _ := w.CreateFormFile("file", "sample.wav")
				f.Write(wav())
			} else {
				w.WriteField("model", "gpt-image-1")
				w.WriteField("prompt", "sky")
				f, _ := w.CreateFormFile("image", "test.png")
				f.Write([]byte("\x89PNG\r\n\x1a\nmock"))
			}
			w.Close()
			code, data, fp, err := l.send("alpha", op, w.FormDataContentType(), b.Bytes())
			if code != 200 || err != nil || fp != l.fp["alpha"] {
				t.Fatalf("%d %.250s %v", code, data, err)
			}
		})
	}
}
func wav() []byte {
	return append([]byte("RIFF\xa4\x3e\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x80\x3e\x00\x00"), make([]byte, 16000)...)
}

func TestNewAPIVideos(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("requires isolated Docker network")
	}
	l := newLab(t, true)

	for v, m := range map[string]string{"tokenhub": "vidu-video-q3-turbo", "tokenhub-minimax": "minimax-video-h3-lite", "minimax": "MiniMax-H3", "seedance": "doubao-seedance-2-5-260628", "bailian": "wan3.0-video", "tokenhub-pixverse": "pixverse-video-v6.0-max"} {
		t.Run(v, func(t *testing.T) {
			t.Parallel()
			req := []byte(fmt.Sprintf(`{"model":%q,"prompt":"tree","seconds":5}`, m))
			code, b, fp, err := l.send(v, "/videos", "application/json", req)
			if err != nil || code != 200 || fp != l.fp[v] {
				t.Fatalf("create %d %.280s %v hits=%d", code, b, err, l.hits[v].Load())
			}
			var task struct{ ID, Status string }
			must(t, json.Unmarshal([]byte(b), &task))
			if len(task.ID) != 32 {
				t.Fatal(task)
			}
			read := func(suffix string) []byte {
				r, _ := http.NewRequest("GET", l.cfg.Vendors[v].Origin+"/videos/"+task.ID+suffix, nil)
				resp, err := l.shell.Forward(r, v, "", nil)
				must(t, err)
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				must(t, err)
				if resp.StatusCode != 200 {
					t.Fatalf("read %d %.300s", resp.StatusCode, data)
				}
				return data
			}
			deadline := time.Now().Add(75 * time.Second)
			for time.Now().Before(deadline) {
				time.Sleep(3 * time.Second)
				data := read("")
				must(t, json.Unmarshal(data, &task))
				if task.Status == "failed" {
					t.Fatal(string(data))
				}
				if task.Status != "completed" {
					continue
				}
				proof, err := l.shell.ClaimVideoProof(v, task.ID, m, "job-"+v, req, data)
				must(t, err)
				if proof.Fingerprint != fp {
					t.Fatal("wrong vendor")
				}
				must(t, proof.Ack())
				if string(read("/content")) != "mock-clip" {
					t.Fatal("download")
				}
				return
			}
			t.Fatalf("timeout %v vendor hits=%d", task, l.hits[v].Load())
		})
	}
}
