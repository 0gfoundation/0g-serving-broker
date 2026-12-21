package teetls

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/stretchr/testify/require"
)

func TestLineVideoPoll(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/v1/videos/task_") {
			t.Errorf("unexpected video request %s", r.URL.Path)
			w.WriteHeader(400)
			return
		}
		fmt.Fprintf(w, `{"status":"completed","id":"%s","asset":"unverified-content"}`, strings.TrimPrefix(r.URL.Path, "/v1/videos/"))
	}))
	t.Cleanup(relay.Close)
	lab.cfg.NewAPI = relay.URL
	// Image saturation must not prevent background proof collection.
	for range cap(h.jobs.workers) {
		h.jobs.workers <- struct{}{}
	}
	defer func() {
		for range cap(h.jobs.workers) {
			<-h.jobs.workers
		}
	}()
	ids := []string{taskPrefix + strings.Repeat("a", 32), taskPrefix + strings.Repeat("b", 32)}
	for i, id := range ids {
		exp := evidence.Expectation{Vendor: "alpha", Model: "studio-video", Operation: "/videos", BrokerRequestHash: digest([]byte(id))}
		deadline := time.Now().Add(time.Minute)
		if i == 0 {
			deadline = time.Now().Add(-time.Minute)
		}
		key := taskKey("alpha", id)
		lab.e.tasks.mu.Lock()
		lab.e.tasks.entries[key] = &videoBinding{Expected: exp, Expires: time.Now().Add(time.Hour), Terminal: true, Receipt: &videoReceipt{Deadline: deadline, Record: evidence.Record{Expectation: exp, PublicTaskID: id, ResponseHash: digest([]byte("vendor")), Fingerprint: lab.fp["alpha"], Status: 200, Host: "alpha.test"}}}
		lab.e.tasks.mu.Unlock()
		_, err := h.registerVideo([]byte(fmt.Sprintf(`{"id":"%s"}`, strings.TrimPrefix(id, taskPrefix))), "alpha", "studio-video", id, exp.BrokerRequestHash, "reconcile")
		must(t, err)
		require.True(t, h.reserveProof(time.Now()))
		h.publish(id, []byte(`{"creation":true}`))
	}
	require.Eventually(t, func() bool {
		for _, id := range ids {
			x, ok := h.jobs.get(id)
			if !ok || !x.Done || x.AckKey != "" {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond)
	for i, id := range ids {
		x, err := h.jobs.load(digest([]byte(id)))
		must(t, err)
		require.Empty(t, x.AckKey)
		require.Empty(t, x.AckBinding)
		w := invoke(h, "/v1/videos/"+id, "", lineSecret, "")
		require.Equal(t, "reconcile", w.Header().Get("X-Oneapi-Request-Id"))
		require.JSONEq(t, string(x.Result), w.Body.String())
		sig := invoke(h, "/v1/signature/"+id, "", lineSecret, "")
		if i == 0 {
			require.Equal(t, "failed", strFrom(t, w, "status"))
			require.Contains(t, w.Body.String(), "video_proof_unavailable")
			require.NotContains(t, w.Body.String(), "unverified-content")
			require.Empty(t, x.Proof)
			require.Equal(t, 404, sig.Code)
			require.Equal(t, 409, invoke(h, "/v1/videos/"+id+"/content", "", lineSecret, "").Code)
		} else {
			require.Equal(t, "completed", strFrom(t, w, "status"))
			require.NotEmpty(t, x.Proof)
			require.JSONEq(t, string(x.Proof), sig.Body.String())
			lab.e.tasks.mu.Lock()
			ack := lab.e.tasks.entries[taskKey("alpha", id)].Ack
			lab.e.tasks.mu.Unlock()
			require.NotEmpty(t, ack)
		}
	}

	restored, err := newJobFixture(t.Context(), lab.cfg, h.signer)
	must(t, err)
	require.Equal(t, 404, invoke(restored, "/v1/signature/"+ids[0], "", lineSecret, "").Code)
	require.Equal(t, 409, invoke(restored, "/v1/videos/"+ids[0]+"/content", "", lineSecret, "").Code)
	require.Equal(t, 200, invoke(restored, "/v1/signature/"+ids[1], "", lineSecret, "").Code)
}

func TestVideoFailureRedaction(t *testing.T) {
	h, lab := setupLineFixture(t, false, true)
	id := taskPrefix + strings.Repeat("c", 32)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":"%s","status":"failed","error":"vendor detail","asset":"vendor detail"}`, id)
	}))
	t.Cleanup(relay.Close)
	lab.cfg.NewAPI = relay.URL
	x := h.newJob(id, "alpha", "studio-video", "proof", "hash")
	x.Video = true
	must(t, h.jobs.save(x))
	_, err := h.pollVideo(t.Context(), x)
	must(t, err)
	stored, err := h.jobs.load(digest([]byte(id)))
	must(t, err)
	require.NotContains(t, string(stored.Result), "vendor detail")
	w := invoke(h, "/v1/videos/"+id, "", lineSecret, "")
	require.Equal(t, "failed", strFrom(t, w, "status"))
	require.NotContains(t, w.Body.String(), "vendor detail")
	page := fmt.Sprintf(`{"success":true,"data":{"items":[{"task_id":"%s","status":"FAILURE","fail_reason":"vendor detail","quota":15}]}}`, id)
	result, err := h.filter("/api/task", []byte(page), "", url.Values{"task_id": {id}})
	must(t, err)
	data, err := json.Marshal(result)
	must(t, err)
	require.NotContains(t, string(data), "vendor detail")
	require.Contains(t, string(data), "video_task_failed")
	require.Contains(t, string(data), `"quota":15`)
}
