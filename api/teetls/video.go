package teetls

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

const taskHeader = "X-0G-Public-Task-Id"

// Router stores provider IDs up to 36 bytes. New API generates a 37-byte
// task_<32 alphanumeric> handle. Only expose the reversible 32-byte suffix.
const taskPrefix = "task_"

var brokerTaskPattern = regexp.MustCompile("^[a-zA-Z0-9]{32}$")

func taskEnvelope(data []byte, expected string) ([]byte, string, error) {
	var obj map[string]json.RawMessage
	var id, status string
	if json.Unmarshal(data, &obj) != nil || json.Unmarshal(obj["id"], &id) != nil || json.Unmarshal(obj["status"], &status) != nil {
		return nil, "", errors.New("invalid New API video envelope")
	}
	short, found := strings.CutPrefix(id, taskPrefix)
	if !found || !brokerTaskPattern.MatchString(short) || (expected != "" && expected != short) {
		return nil, "", errors.New("unexpected New API task ID")
	}
	switch status {
	case "queued", "in_progress":
	case "completed", "failed":
		if expected == "" {
			return nil, "", errors.New("expected asynchronous video creation")
		}
	default:
		return nil, "", errors.New("unexpected video status")
	}
	obj["id"], _ = json.Marshal(short)
	result, err := json.Marshal(obj)
	return result, id, err
}

var taskIDPattern = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,255}$")

type videoBinding struct {
	Upstream  string
	Expires   time.Time
	Asset     string
	Expected  evidence.Expectation
	LastFrame string
	RouteHash string
	Terminal  bool
	Receipt   *videoReceipt `json:",omitempty"`
	Ack       string        `json:",omitempty"`
}

type videoTasks struct {
	disk    *taskDisk
	pending map[string]bool
	mu      sync.Mutex
	entries map[string]*videoBinding
}

func taskKey(vendor, id string) string { return digest([]byte(vendor + "\x00" + id))[:32] }

func (t *videoTasks) sweep(now time.Time) (failures uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, job := range t.entries {
		if !now.Before(job.Expires) {
			if t.disk != nil {
				if err := os.Remove(filepath.Join(t.disk.dir, id)); err != nil && !os.IsNotExist(err) {
					failures++
					continue
				}
			}
			delete(t.entries, id)
		} else if job.Receipt != nil && !now.Before(job.Receipt.Deadline) {
			next := *job
			next.Receipt = nil
			// On a failed disk write the expired receipt remains inaccessible. Retry next sweep.
			if err := t.update(id, job, next); err != nil {
				failures++
			}
		}
	}
	return failures
}

// Reserve capacity before a potentially billable vendor submission.
func (t *videoTasks) begin(key string, limit int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries[key] != nil || t.pending[key] || len(t.entries)+len(t.pending) >= limit {
		return false
	}
	if t.pending == nil {
		t.pending = make(map[string]bool)
	}
	t.pending[key] = true
	return true
}

func (t *videoTasks) end(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pending, key)
}

// The measured task plugin propagates the public ID on submit and query.
// Only the egress can install the vendor's private ID from the HTTPS result.
func (e *Egress) videoCreated(w http.ResponseWriter, r *http.Request, resp *http.Response, id string, record evidence.Record) bool {
	public := r.Header.Get(taskHeader)
	body, err := readBounded(resp.Body, e.config.MaxBodyBytes)
	vendor := e.config.Vendors[record.Vendor]
	result, parseErr := videoResponse(vendor.VideoFormat, body)
	if err != nil || parseErr != nil || !validTaskID(public) || !validTaskID(result.id) {
		http.Error(w, "invalid task submission", 502)
		return false
	}
	key := taskKey(record.Vendor, public)
	e.tasks.mu.Lock()
	if e.tasks.entries[key] != nil || len(e.tasks.entries) >= e.config.videoTaskLimit() {
		e.tasks.mu.Unlock()
		http.Error(w, "task binding unavailable", 503)
		return false
	}
	log.Printf("teetls video hop=submit vendor=%s task=%s attempt=%s", record.Vendor, key, digest([]byte(id))[:32])
	entry := &videoBinding{Upstream: result.id, Expires: time.Now().Add(24 * time.Hour), Expected: record.Expectation, RouteHash: videoRouteHash(vendor)}
	if err := e.tasks.save(key, entry); err != nil {
		e.tasks.mu.Unlock()
		http.Error(w, "task checkpoint failed", 503)
		return false
	}
	delete(e.tasks.pending, key)
	e.tasks.entries[key] = entry
	e.tasks.mu.Unlock()
	record.PublicTaskID = public
	record.ResponseHash = digest(body)
	if e.store.Complete(id, record) != nil {
		http.Error(w, "task evidence unavailable", 502)
		return false
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return true
}

func validTaskID(id string) bool { return taskIDPattern.MatchString(id) && id != "." && id != ".." }

func (e *Egress) fetchVideo(w http.ResponseWriter, r *http.Request, name string, v Vendor, path string, fromSocket bool) {
	public := r.Header.Get(taskHeader)
	key := taskKey(name, public)
	e.tasks.mu.Lock()
	job := e.tasks.entries[key]
	if job == nil || !time.Now().Before(job.Expires) {
		e.tasks.mu.Unlock()
		http.Error(w, "unknown video task", 404)
		return
	}
	entry := *job
	e.tasks.mu.Unlock()
	content := path == "/asset" || path == "/last_frame"
	target := v.Origin + path
	authenticated := content && v.VideoFormat == "openai"
	if authenticated {
		// The HTTP listener must never act as a credentialed download proxy.
		if !fromSocket || path != "/asset" || !entry.Terminal || entry.Expected.Vendor != name || entry.RouteHash != videoRouteHash(v) || !validTaskID(entry.Upstream) || e.downloadKeys[name] == "" {
			http.NotFound(w, r)
			return
		}
		target = v.Origin + v.VideoPollPrefix + entry.Upstream + "/content"
	} else if content {
		if path == "/last_frame" {
			entry.Asset = entry.LastFrame
		}
		if entry.Asset == "" {
			http.Error(w, "asset unavailable", 404)
			return
		}
		target = entry.Asset
	} else if v.VideoPollPrefix == "" || path != v.VideoPollPrefix+entry.Upstream {
		http.Error(w, "task mismatch", 403)
		return
	}
	if r.Method == http.MethodHead && !content {
		w.WriteHeader(405)
		return
	}
	// Public task IDs join the lifecycle. Each vendor poll or asset fetch
	// gets its own local attempt ID. Do not send it or the task key to a CDN.
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		w.WriteHeader(500)
		return
	}
	hop := "poll"
	if content {
		hop = "download"
	}
	log.Printf("teetls video hop=%s vendor=%s task=%s attempt=%s", hop, name, key, hex.EncodeToString(nonce[:]))
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
	if err != nil {
		http.Error(w, "bad task target", 502)
		return
	}
	if content {
		copySelected(req.Header, r.Header, "Range", "If-Range")
		if authenticated {
			req.Header.Set("Authorization", "Bearer "+e.downloadKeys[name])
		}
	} else {
		copySelected(req.Header, r.Header, "Authorization", "X-Api-Key")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		http.Error(w, "task transport error", 502)
		return
	}
	defer resp.Body.Close()
	info := tee.ExtractTLSInfo(resp.TLS)
	if info == nil || len(resp.TLS.VerifiedChains) == 0 || !strings.EqualFold(info.ServerName, req.URL.Hostname()) || resp.StatusCode/100 == 3 {
		http.Error(w, "unverified task transport", 502)
		return
	}
	if authenticated && resp.StatusCode != 200 && resp.StatusCode != 206 {
		if resp.StatusCode == 416 {
			copySelected(w.Header(), resp.Header, "Content-Range")
			w.WriteHeader(416)
			return
		}
		http.Error(w, "video download unavailable", 502)
		return
	}
	copySelected(w.Header(), resp.Header, "Content-Type", "Content-Range", "Accept-Ranges")
	if content {
		w.WriteHeader(resp.StatusCode)
		if _, err := io.Copy(w, resp.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	body, err := readBounded(resp.Body, e.config.MaxBodyBytes)
	if err != nil {
		http.Error(w, "invalid task response", 502)
		return
	}
	result, parseErr := videoResponse(v.VideoFormat, body)
	if resp.StatusCode == 200 && (parseErr != nil || (result.id != "" && result.id != entry.Upstream)) {
		http.Error(w, "invalid vendor task response", 502)
		return
	}
	if resp.StatusCode == 200 && result.completed {

		if result.video == "" && v.VideoFormat != "openai" {
			http.Error(w, "missing task asset", 502)
			return
		}
		for _, asset := range []string{result.video, result.lastFrame} {
			if asset == "" {
				continue
			}
			if !assetAllowed(asset, v.AssetHosts) {
				http.Error(w, "invalid asset origin", 502)
				return
			}
		}
		e.tasks.mu.Lock()
		if job != e.tasks.entries[key] || !time.Now().Before(job.Expires) {
			err = errors.New("expired task")
		} else if !job.Terminal || (job.Receipt != nil && job.Receipt.Binding == "" && job.Receipt.Record.ResponseHash != digest(body)) {
			// A crash after saving the reply but before New API received it may
			// trigger a fresh poll with a rotated CDN URL. Never replace a bound receipt.
			next := *job
			next.Asset = result.video
			next.LastFrame = result.lastFrame
			next.Terminal = true
			next.Receipt = &videoReceipt{
				Deadline: time.Now().Add(time.Duration(e.config.VideoReadySeconds) * time.Second),
				Record:   evidence.Record{Expectation: entry.Expected, PublicTaskID: public, Host: info.ServerName, Fingerprint: info.PeerCertFingerprint, ResponseHash: digest(body), Status: 200},
			}
			err = e.tasks.update(key, job, next)
		} else if job.Receipt != nil && job.Receipt.Record.ResponseHash != digest(body) {
			err = errors.New("different terminal result for same task")
		}
		e.tasks.mu.Unlock()
		if err != nil {
			http.Error(w, "task proof unavailable", 503)
			return
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (s *Shell) videoRead(req *http.Request, identity, operation string) (*http.Response, error) {
	id, rest, _ := strings.Cut(strings.TrimPrefix(operation, "/videos/"), "/")
	if !strings.HasPrefix(operation, "/videos/") || !brokerTaskPattern.MatchString(id) || (rest != "" && rest != "content") {
		return nil, errors.New("invalid video read")
	}
	target := s.config.NewAPI + "/v1/videos/" + taskPrefix + id
	if rest == "content" {
		// Keep New API's private-address protections enabled. Only the
		// owner-authorized shell can ask for the saved, allowlisted CDN asset.
		out, err := http.NewRequestWithContext(req.Context(), http.MethodGet, "http://evidence/content/"+identity+"/"+id, nil)
		if err != nil {
			return nil, err
		}
		copySelected(out.Header, req.Header, "Range", "If-Range")
		return s.control.FetchAsset(out, s.config.timeout())
	}
	out, err := http.NewRequestWithContext(req.Context(), http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	out.Header.Set("Accept-Encoding", "identity")
	out.Header.Set("Authorization", "Bearer "+s.tokens[identity])
	resp, err := s.client.Do(out)
	if err != nil {
		return nil, err
	}
	resp.Header.Del(tee.HeaderUpstreamCertFingerprint)
	resp.Header.Del(tee.HeaderUpstreamCertHost)
	resp.Header.Del("ZG-Res-Key")
	if rest == "" && resp.StatusCode == 200 {
		body, err := readBounded(resp.Body, s.config.MaxBodyBytes)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		body, _, err = taskEnvelope(body, id)
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.Header.Del("Content-Length")
		resp.ContentLength = int64(len(body))
	}
	return resp, nil
}

// RouteVideoRead is called only after the Broker has authorized this exact
// job ID. Rebuild the URL from the recorded vendor, never the service default.
func (s *Shell) RouteVideoRead(req *http.Request, identity, id string) error {
	vendor, ok := s.config.Vendors[identity]
	if !ok || vendor.Operations["/videos"] == "" || !brokerTaskPattern.MatchString(id) || req.URL.RawPath != "" || req.Method != http.MethodGet {
		return errors.New("invalid video route")
	}
	path := "/videos/" + id
	if strings.HasSuffix(req.URL.Path, "/content") {
		path += "/content"
	}
	if !strings.HasSuffix(req.URL.Path, path) {
		return errors.New("invalid video path")
	}
	target, err := url.Parse(vendor.Origin + path)
	if err != nil {
		return err
	}
	req.URL = target
	return nil
}

// This socket method takes a task handle, never a caller-provided URL.
func (e *Egress) videoContent(w http.ResponseWriter, r *http.Request) {
	name, id := r.PathValue("vendor"), r.PathValue("id")
	v, ok := e.config.Vendors[name]
	if !ok || !brokerTaskPattern.MatchString(id) || v.Operations["/videos"] == "" {
		http.NotFound(w, r)
		return
	}
	r.Header.Set(taskHeader, taskPrefix+id)
	e.fetchVideo(w, r, name, v, "/asset", true)
}
