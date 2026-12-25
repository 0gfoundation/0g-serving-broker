package teetls

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSyncOnlyConfig(t *testing.T) {
	for name, mutate := range map[string]func(*Config, *Vendor){
		"jobs":         func(c *Config, _ *Vendor) { c.Line.JobsDirectory = t.TempDir() },
		"tasks":        func(c *Config, _ *Vendor) { c.TaskDirectory = t.TempDir() },
		"limits":       func(c *Config, _ *Vendor) { c.Line.MaxJobs = 1 },
		"videos":       func(_ *Config, v *Vendor) { v.Operations["/videos"] = "/generate" },
		"alias":        func(_ *Config, v *Vendor) { v.Operations["/chat/completions"] = "/v1/videos" },
		"capability":   func(_ *Config, v *Vendor) { v.Capabilities["glm-5.2@aliyun"] = []string{"/videos"} },
		"video format": func(_ *Config, v *Vendor) { v.VideoFormat = "openai" },
		"video poll":   func(_ *Config, v *Vendor) { v.VideoPollPrefix = "/v1/status/" },
		"video submit": func(_ *Config, v *Vendor) { v.VideoSubmitPaths = []string{"/create"} },
		"async":        func(_ *Config, v *Vendor) { v.Operations["/async/images/generations"] = "/image" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load("deploy/line.example.json")
			require.NoError(t, err)
			v := cfg.Vendors["aliyun"]
			mutate(cfg, &v)
			cfg.Vendors["aliyun"] = v
			expected := validateSyncLine(cfg)
			require.Error(t, expected)
			_, err = NewLine(t.Context(), cfg, nil)
			require.EqualError(t, err, expected.Error())
			raw, err := json.Marshal(cfg)
			require.NoError(t, err)
			file := filepath.Join(t.TempDir(), "line.json")
			require.NoError(t, os.WriteFile(file, raw, 0600))
			_, err = Load(file)
			require.EqualError(t, err, expected.Error())
		})
	}
}

func TestSyncOnlyRejectsBeforeDispatch(t *testing.T) {
	h, lab := setupLine(t, false)
	require.Nil(t, h.jobs)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected New API request to %s", r.URL.Path)
	}))
	defer relay.Close()
	lab.cfg.NewAPI = relay.URL
	for _, path := range []string{"/v1/videos", "/v1/async/images/generations", "/v1/async/images/edits"} {
		require.Equal(t, 404, invoke(h, path, `{"model":"gpt-image-1","prompt":"test"}`, lineSecret, "").Code, path)
	}
	for _, path := range []string{"/v1/videos/job", "/v1/videos/job/content", "/v1/async/jobs/job"} {
		require.Equal(t, 404, invoke(h, path, "", lineSecret, "").Code, path)
	}
	h.readKey = "reader"
	require.Equal(t, 404, invoke(h, "/api/task?task_id=job&p=1&page_size=20", "", "reader", "").Code)
	for _, body := range []string{`{"model":"gpt-4o","background":true}`, `{"model":"gpt-4o","background":true,"background":false}`, `{"model":"gpt-4o","async":true}`} {
		w := invoke(h, "/v1/responses", body, lineSecret, "")
		require.Equal(t, 400, w.Code)
		require.Contains(t, w.Body.String(), "async_not_supported")
	}
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	require.NoError(t, form.WriteField("model", "gpt-image-1"))
	require.NoError(t, form.WriteField("async", "true"))
	require.NoError(t, form.Close())
	req := httptest.NewRequest("POST", "/v1/images/edits", &buf)
	req.Header.Set("Authorization", "Bearer "+lineSecret)
	req.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, 400, w.Code)
	require.Contains(t, w.Body.String(), "async_not_supported")
	require.Empty(t, h.proofs)
	require.Zero(t, lab.hits["alpha"].Load())
}

func TestSyncOnlyDiscovery(t *testing.T) {
	h, _ := setupLine(t, false)
	models, err := h.filter("/v1/models", []byte(`{"data":[{"id":"studio-video"},{"id":"gpt-image-1"}]}`), "", nil)
	require.NoError(t, err)
	raw, err := json.Marshal(models)
	require.NoError(t, err)
	require.JSONEq(t, `{"object":"list","data":[{"id":"gpt-image-1"}]}`, string(raw))
	pricing, err := h.filter("/api/pricing", []byte(`{"success":true,"group_ratio":{"line":1},
    "supported_endpoint":{"image-edit":{"path":"/v1/async/images/edits","method":"POST"}},"data":[
 {"model_name":"studio-video","enable_groups":["line"],"supported_endpoint_types":["openai-video"]},
 {"model_name":"gpt-image-1","enable_groups":["line"],"supported_endpoint_types":["image-generation","image-edit","openai-video"],"async_images":true}]}`), "", nil)
	require.NoError(t, err)
	raw, err = json.Marshal(pricing)
	require.NoError(t, err)
	require.Contains(t, string(raw), "image-generation")
	for _, key := range []string{"studio-video", "openai-video", "async_images", "image-edit", "/v1/async"} {
		require.NotContains(t, string(raw), key)
	}
}

func TestSyncOnlyBodyCompatibility(t *testing.T) {
	for op, body := range map[string]string{
		"/responses":          `{"model":"sync","background":false,"stream":true}`,
		"/images/generations": `{"model":"sync","background":"transparent","async":false}`,
		"/chat/completions":   `{"model":"sync","messages":[{"content":"test","async":true}]}`,
	} {
		model, err := requestModel("application/json", []byte(body), op)
		require.NoError(t, err)
		require.Equal(t, "sync", model)
	}
}
