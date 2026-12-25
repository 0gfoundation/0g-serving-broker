package teetls

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/require"
)

func TestAuthenticatedVideoContent(t *testing.T) {
	l := newLab(t, false)
	v := l.cfg.Vendors["alpha"]
	v.VideoFormat = "openai"
	v.Operations["/videos"] = "/videos"
	v.VideoPollPrefix = "/videos/"
	l.cfg.Vendors["alpha"] = v
	dir := t.TempDir()
	require.Error(t, l.e.loadDownloadKeys(dir))
	path := filepath.Join(dir, "teetls-video-alpha")
	must(t, os.WriteFile(path, []byte("bad\nvalue"), 0600))
	require.Error(t, l.e.loadDownloadKeys(dir))
	must(t, os.WriteFile(path, []byte("vendor-alpha\n"), 0600))
	must(t, l.e.loadDownloadKeys(dir))
	id := strings.Repeat("b", 32)
	public := taskPrefix + id
	job := &videoBinding{Expected: evidence.Expectation{Vendor: "alpha", Operation: "/videos"}, RouteHash: videoRouteHash(v), Upstream: "job_42", Expires: time.Now().Add(time.Hour)}
	l.e.tasks.entries[taskKey("alpha", public)] = job
	download := func(status int) {
		req, err := http.NewRequest("GET", "https://alpha.test/videos/"+id+"/content", nil)
		must(t, err)
		req.Header.Set("Authorization", "Bearer client")
		req.Header.Set("Range", "bytes=0-3")
		resp, err := l.shell.Forward(req, "alpha", "", nil)
		must(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		must(t, err)
		require.Equal(t, status, resp.StatusCode)
		if status == 206 {
			require.Equal(t, "bytes 0-3/8", resp.Header.Get("Content-Range"))
			require.Equal(t, "clip", string(data))
		}
	}
	download(404)
	poll := httptest.NewRequest("GET", "/alpha/videos/job_42", nil)
	poll.Header.Set(taskHeader, public)
	poll.Header.Set("Authorization", "Bearer vendor-alpha")
	w := httptest.NewRecorder()
	l.e.ServeHTTP(w, poll)
	require.Equal(t, 200, w.Code)
	require.True(t, job.Terminal)
	require.Empty(t, job.Asset)
	require.Equal(t, l.fp["alpha"], job.Receipt.Record.Fingerprint)
	poll.URL.Path = "/alpha/asset"
	w = httptest.NewRecorder()
	l.e.ServeHTTP(w, poll)
	require.Equal(t, 404, w.Code)
	download(206)
	l.mode.Store(1)
	download(502)
	require.Zero(t, l.hits["beta"].Load())
	l.e.tasks.mu.Lock()
	job.Expires = time.Now().Add(-time.Second)
	l.e.tasks.mu.Unlock()
	download(404)
}

func TestOpenAIVideoFields(t *testing.T) {
	for _, raw := range []string{`{"status":"completed"}`, `{"id":"../x","status":"completed"}`, `{"id":"x","status":"unknown"}`} {
		_, err := videoResponse("openai", []byte(raw))
		require.Error(t, err)
	}
	for _, raw := range []string{`{}`, `{"seconds":-1}`, `{"seconds":1.5}`, `{"seconds":4,"n":2}`} {
		_, err := videoInput("application/json", []byte(raw), 4096, "openai", "video")
		require.Error(t, err)
	}
	raw, err := videoInput("application/json", []byte(`{"seconds":"4","size":"1280x720"}`), 4096, "openai", "video")
	require.NoError(t, err)
	require.JSONEq(t, `{"seconds":4,"size":"1280x720"}`, string(raw))
}

func TestAuthenticatedVideoConfig(t *testing.T) {
	cfg, err := Load("deploy/video-auth.example.json")
	require.NoError(t, err)
	origin := cfg.Vendors["studio"]
	for _, change := range []func(*Vendor){
		func(v *Vendor) { v.VideoPollPrefix = "/other/" },
		func(v *Vendor) { v.VideoSubmitPaths = []string{"/jobs"} },
		func(v *Vendor) { v.AllowConversion = false },
		func(v *Vendor) { v.Origin += "?" },
		func(v *Vendor) { v.VideoFormat = "vidu" }, // CDN mode still requires AssetHosts.
	} {
		v := origin
		change(&v)
		cfg.Vendors["studio"] = v
		b, err := json.Marshal(cfg)
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "routes.json")
		require.NoError(t, os.WriteFile(path, b, 0600))
		_, err = Load(path)
		require.Error(t, err)
	}
}

func TestOpenAIReferencePreserved(t *testing.T) {
	for _, ref := range []string{`"https://example.test/frame.png"`, `{"image_url":"https://example.test/frame.png"}`, `{"image_url":{"url":"https://example.test/frame.png"}}`} {
		raw := `{"seconds":4,"input_reference":` + ref + `}`
		got, err := videoInput("application/json", []byte(raw), 4096, "openai", "video")
		require.NoError(t, err)
		require.JSONEq(t, raw, string(got))
	}
	_, err := videoInput("application/json", []byte(`{"seconds":4,"input_reference":{"file_id":"file"}}`), 4096, "openai", "video")
	require.Error(t, err)
}

func TestCDNErrorSanitized(t *testing.T) {
	l := newLab(t, false)
	l.cfg.Vendors["alpha"].Operations["/videos"] = "/jobs"
	id := strings.Repeat("a", 32)
	l.e.tasks.entries[taskKey("alpha", taskPrefix+id)] = &videoBinding{Asset: "https://alpha.test/cdn-error", Expires: time.Now().Add(time.Hour)}
	for _, status := range []int{502, 416} {
		r := httptest.NewRequest("GET", "https://alpha.test/videos/"+id+"/content", nil)
		if status == 416 {
			r.Header.Set("Range", "bytes=8-")
		}
		resp, err := l.shell.Forward(r, "alpha", "", nil)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, status, resp.StatusCode)
		require.NotContains(t, string(body), "private")
		require.NotEqual(t, "text/html", resp.Header.Get("Content-Type"))
		if status == 416 {
			require.Equal(t, "bytes */7", resp.Header.Get("Content-Range"))
		}
	}
}
