package teetls

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

func TestCheckpoint(t *testing.T) {
	cfg := &Config{TaskDirectory: t.TempDir(), MaxAttempts: 2, Vendors: map[string]Vendor{"alpha": {Origin: "https://alpha.test"}}}
	fresh := func() *videoTasks { return &videoTasks{entries: make(map[string]*videoBinding)} }
	tasks := fresh()
	t.Setenv("TEETLS_TASK_KEY", "")
	if tasks.restore(cfg) == nil {
		t.Fatal("key missing")
	}
	t.Setenv("TEETLS_TASK_KEY", strings.Repeat("ab", 32))
	must(t, tasks.restore(cfg))
	id := taskPrefix + strings.Repeat("x", 32)
	key := taskKey("alpha", id)
	rec := evidence.Record{Expectation: evidence.Expectation{Vendor: "alpha", Model: "m", Operation: "/videos"}, PublicTaskID: id, Fingerprint: strings.Repeat("e", 64)}
	job := videoBinding{Expected: rec.Expectation, Upstream: "private-id", Expires: time.Now().Add(time.Hour), RouteHash: videoRouteHash(cfg.Vendors["alpha"]), Asset: "https://cdn.test/secret", Terminal: true, Receipt: &videoReceipt{Record: rec, Deadline: time.Now().Add(time.Minute)}}
	must(t, tasks.save(key, &job))
	file := filepath.Join(cfg.TaskDirectory, key)
	data, err := os.ReadFile(file)
	must(t, err)
	for _, secret := range []string{rec.Fingerprint, job.Asset, job.Upstream} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("plaintext")
		}
	}
	restart := func() { tasks = fresh(); must(t, tasks.restore(cfg)) }
	restart()
	bind := strings.Repeat("a", 64)
	for range 2 {
		got, err := tasks.receipt(key, bind, "job", false)
		must(t, err)
		if got != rec {
			t.Fatal("receipt changed")
		}
		restart()
	}
	for _, ack := range []bool{false, true} {
		if _, err := tasks.receipt(key, "wrong", "job", ack); err == nil {
			t.Fatal("cross-binding accepted")
		}
	}
	for range 2 {
		_, err := tasks.receipt(key, bind, "", true)
		must(t, err)
		restart()
	}
	if _, err := tasks.receipt(key, bind, "job", false); err == nil {
		t.Fatal("replayed")
	}
	if tasks.entries[key].Asset != job.Asset || tasks.entries[key].Receipt != nil {
		t.Fatal("bad ack")
	}
	must(t, tasks.save(key, &job))
	restart()
	tasks.sweep(time.Now().Add(2 * time.Minute))
	restart()
	if tasks.entries[key].Receipt != nil {
		t.Fatal("expired evidence")
	}
	tasks.sweep(time.Now().Add(25 * time.Hour))
	restart()
	if len(tasks.entries) != 0 {
		t.Fatal("expired job")
	}
	must(t, os.WriteFile(file, data, 0600))
	t.Setenv("TEETLS_TASK_KEY", strings.Repeat("12", 32))
	if fresh().restore(cfg) == nil {
		t.Fatal("wrong key")
	}
	t.Setenv("TEETLS_TASK_KEY", strings.Repeat("ab", 32))
	second := filepath.Join(cfg.TaskDirectory, taskKey("beta", id))
	must(t, os.Rename(file, second))
	if fresh().restore(cfg) == nil {
		t.Fatal("file exchange")
	}
	data[17] ^= 1
	must(t, os.WriteFile(second, data, 0600))
	if fresh().restore(cfg) == nil {
		t.Fatal("corrupt")
	}
	tasks.disk.dir = second
	tasks.entries[key] = &job
	if tasks.sweep(time.Now().Add(2*time.Minute)) != 1 || tasks.sweep(time.Now().Add(2*time.Hour)) != 1 {
		t.Fatal("cleanup failure not reported")
	}
	if tasks.save(key, &job) == nil {
		t.Fatal("write failure")
	}
}

func TestProofRecoverySocket(t *testing.T) {
	l := newLab(t, false)
	t.Setenv("TEETLS_TASK_KEY", strings.Repeat("ae", 32))
	must(t, l.e.tasks.restore(l.cfg))

	id := strings.Repeat("z", 32)
	key := taskKey("alpha", taskPrefix+id)
	req := []byte("original")
	exp := evidence.Expectation{Vendor: "alpha", Model: "m", Operation: "/videos", BrokerRequestHash: digest(req)}
	job := &videoBinding{Expected: exp, Expires: time.Now().Add(time.Hour), Terminal: true, Receipt: &videoReceipt{Deadline: time.Now().Add(time.Minute), Record: evidence.Record{Expectation: exp, PublicTaskID: taskPrefix + id, ResponseHash: digest([]byte("vendor")), Fingerprint: l.fp["alpha"], Status: 200, Host: "alpha.test"}}}
	l.e.tasks.entries[key] = job
	p, err := l.shell.ClaimVideoProof("alpha", id, "m", "job", req, []byte("complete"))
	must(t, err)
	if p.Fingerprint != l.fp["alpha"] {
		t.Fatal("fingerprint")
	}
	if _, err := l.shell.ClaimVideoProof("alpha", id, "m", "job", req, []byte("changed")); err == nil {
		t.Fatal("changed result")
	}
	l.e.tasks.mu.Lock()
	job.Receipt.BoundAt = time.Now().Add(-time.Minute)
	l.e.tasks.mu.Unlock()
	ids, err := l.shell.PendingVideo(context.Background())
	must(t, err)
	if len(ids) != 1 || ids[0] != "job" {
		t.Fatal(ids)
	}
	must(t, p.Ack())
	must(t, p.Ack())
	if _, err := l.shell.ClaimVideoProof("alpha", id, "m", "job", req, []byte("complete")); err == nil {
		t.Fatal("double claim")
	}
}

func TestVideoRouting(t *testing.T) {

	l := newLab(t, false)

	v := l.cfg.Vendors["beta"]
	v.Operations["/videos"] = "/jobs"
	l.cfg.Vendors["beta"] = v
	id := strings.Repeat("c", 32)
	req := httptest.NewRequest(http.MethodGet, "https://alpha.test/videos/"+id+"/content", nil)
	must(t, l.shell.RouteVideoRead(req, "beta", id))
	if req.URL.Host != "beta.test" {
		t.Fatal(req.URL)
	}
	envelope := []byte(`{"id":"task_` + id + `","status":"queued"}`)
	body, wire, err := taskEnvelope(envelope, "")
	must(t, err)
	var parsed struct{ ID string }
	must(t, json.Unmarshal(body, &parsed))
	if parsed.ID != id || wire != taskPrefix+id {
		t.Fatal(parsed, wire)
	}
	if _, _, err := taskEnvelope(envelope, "different"); err == nil {
		t.Fatal("task swapped")
	}
}

func TestRejectShortEgressRetention(t *testing.T) {
	l := newLab(t, false)
	id := strings.Repeat("b", 32)
	expected := evidence.Expectation{Vendor: "alpha", Operation: "/videos", Model: "m", VideoReadySeconds: l.cfg.VideoReadySeconds + 1}
	must(t, l.e.store.Reserve(id, expected))
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/alpha/videos", nil)
	req.Header.Set(evidence.Header, id)
	l.e.ServeHTTP(w, req)
	if w.Code != 503 || l.hits["alpha"].Load() != 0 || l.e.store.Stats().Active != 0 {
		t.Fatal("short receipt lifetime allowed or leaked a reservation", w.Code)
	}
}

func TestVideoLimits(t *testing.T) {
	cfg := Config{MaxAttempts: 1}
	if cfg.videoTaskLimit() != 1 {
		t.Fatal("default")
	}
	cfg.MaxVideoTasks = 2
	var tasks videoTasks
	if !tasks.begin("a", cfg.videoTaskLimit()) || !tasks.begin("b", cfg.videoTaskLimit()) || tasks.begin("c", cfg.videoTaskLimit()) {
		t.Fatal("capacity")
	}
}

func TestBailianProjection(t *testing.T) {
	s := &Shell{config: &Config{MaxBodyBytes: 4096, Vendors: map[string]Vendor{"alpha": {VideoFormat: "bailian", Models: map[string]string{"horse": "happyhorse-1.1", "wan": "wan3.0-video", "happy": "happywan"}}}}}
	for _, tc := range []struct {
		model, body string
		reserve     bool
		want        string
	}{
		{"horse", "{}", true, `{"seconds":5,"size":"1080P"}`},
		{"horse", `{"seconds":"5.2"}`, false, `{"seconds":6,"size":"1080P"}`},
		{"horse", `{"metadata":{"resolution":480}}`, true, `{"seconds":5,"size":"480P"}`},
		{"horse", `{"size":"720x1280"}`, true, `{"seconds":5,"size":"720P"}`},
		{"wan", `{"seconds":-1}`, true, `{"seconds":30,"size":"1080P"}`},
		{"happy", `{"metadata":{"content":[{"role":"reference_video"}]}}`, true, `{"seconds":45,"size":"1080P"}`},
	} {
		got, err := s.VideoBillingRequest("alpha", tc.model, "application/json", []byte(tc.body), tc.reserve)
		must(t, err)
		if string(got) != tc.want {
			t.Fatal(tc, string(got))
		}
	}
}

func TestSeedanceDurationFallback(t *testing.T) {
	wire := "doubao-seedance-2-5-260628"
	s := &Shell{config: &Config{MaxBodyBytes: 4096, Vendors: map[string]Vendor{"alpha": {VideoFormat: "seedance", Models: map[string]string{"seed": wire}}}}}
	raw := []byte(`{"model":"seed","prompt":"cat"}`)
	payload, err := videoInput("application/json", raw, 4096, "seedance", wire)
	must(t, err)
	if !bytes.Contains(payload, []byte(`"seconds":5`)) {
		t.Fatal(string(payload))
	}
	for _, reserve := range []bool{true, false} {
		projected, err := s.VideoBillingRequest("alpha", "seed", "application/json", raw, reserve)
		must(t, err)
		if !bytes.Contains(projected, []byte(`"seconds":5`)) {
			t.Fatal(string(projected))
		}
	}
}

func TestTokenHubBillingFields(t *testing.T) {
	for _, tc := range []struct{ format, body, want string }{
		{"vidu", `{"seconds":"05","metadata":{"resolution":"1080P"}}`, `{"seconds":5,"size":"1080p"}`},
		{"vidu", `{"seconds":6,"resolution":"2K"}`, `{"seconds":6,"size":"2K"}`},
		{"pixverse", `{"seconds":4}`, `{"seconds":4,"size":"720p"}`},
		{"minimax", `{"seconds":5}`, `{"seconds":5,"size":"768P"}`},
		{"vidu", `{"seconds":5,"size":"720p","metadata":{"resolution":"1080p"}}`, ""},
	} {
		s := &Shell{config: &Config{MaxBodyBytes: 4096, Vendors: map[string]Vendor{"alpha": {VideoFormat: tc.format, Models: map[string]string{"m": "wire"}}}}}
		got, err := s.VideoBillingRequest("alpha", "m", "application/json", []byte(tc.body), false)
		if (err != nil) != (tc.want == "") || string(got) != tc.want {
			t.Fatal(tc, string(got), err)
		}
	}
}

func TestStatementModel(t *testing.T) {
	s := Shell{config: &Config{MaxBodyBytes: 4096, Vendors: map[string]Vendor{
		"alpha": {VideoFormat: "bailian", Models: map[string]string{"horse": "happyhorse-1.1"}},
		"beta":  {VideoFormat: "seedance", Models: map[string]string{"doubao": "dreamina"}},
	}}}
	for _, tc := range []struct{ vendor, model, body, want string }{
		{"alpha", "horse", "{}", "happyhorse-1.1-t2v"},
		{"alpha", "horse", `{"input_reference":"https://cdn.test/frame.png"}`, "happyhorse-1.1-i2v"},
		{"beta", "doubao", "{}", "dreamina"},
	} {
		if got := s.StatementModel(tc.vendor, tc.model, "application/json", []byte(tc.body)); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}
