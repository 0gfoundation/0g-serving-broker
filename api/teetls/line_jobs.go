package teetls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
	"github.com/google/uuid"
)

// The Router authorizes end users. Each journal belongs to one line token,
// not to a user-supplied vendor or identity header.
type lineJob struct {
	CheckpointPending, ResponseReceived                   bool `json:"-"`
	ID, Vendor, Model, Route, RequestHash, ProofID, Owner string
	Created, Expires                                      time.Time
	Video, Done                                           bool
	Proof, Result                                         json.RawMessage
	RequestID                                             string
	AckKey, AckBinding                                    string
}
type lineJobs struct {
	sync.Mutex
	disk            *taskDisk
	items           map[string]lineJob
	index           map[string]string
	limit, reserved int
	workers         chan struct{}
	videoWorkers    chan struct{}
}

func (l *Line) openJobs() error {
	cfg := l.shell.config.Line
	key, err := hex.DecodeString(os.Getenv("TEETLS_JOBS_KEY"))
	if err != nil || len(key) != 32 || !filepath.IsAbs(cfg.JobsDirectory) {
		return errors.New("line jobs require a private absolute directory and 32-byte TEETLS_JOBS_KEY")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	j := &lineJobs{disk: &taskDisk{cfg.JobsDirectory, box}, limit: cfg.MaxJobs, items: map[string]lineJob{}, index: map[string]string{}, workers: make(chan struct{}, 8), videoWorkers: make(chan struct{}, 8)}
	if j.limit == 0 {
		j.limit = l.shell.config.videoTaskLimit()
	}
	l.jobs = j
	if err = os.MkdirAll(j.disk.dir, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(j.disk.dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".pending-") && f.Type().IsRegular() {
			if err := os.Remove(filepath.Join(j.disk.dir, f.Name())); err != nil {
				return err
			}
			continue
		}
		if !f.Type().IsRegular() || len(f.Name()) != 64 {
			return errors.New("unexpected line journal entry")
		}
		x, err := j.load(f.Name())
		if err != nil || digest([]byte(x.ID)) != f.Name() {
			return errors.New("invalid line journal")
		}
		if !x.Expires.After(time.Now()) {
			if err = os.Remove(filepath.Join(j.disk.dir, f.Name())); err != nil {
				return err
			}
			continue
		}
		if x.Owner != l.owner() || x.Route != videoRouteHash(l.shell.config.Vendors[x.Vendor]) || len(j.items) >= j.limit {
			return errors.New("drain line jobs before changing routes, credentials or capacity")
		}
		// A crash can leave image delivery ambiguous. Do not retry a paid POST.
		if !x.Video && !x.Done {
			x.fail()
			if err = j.save(x); err != nil {
				return err
			}
		} else {
			j.remember(x)
		}
	}
	go l.maintainJobs()
	return nil
}
func (l *Line) owner() string {
	return digest([]byte(l.secret + "\x00" + l.signer.Address.Hex() + "\x00" + l.shell.config.NewAPI))
}
func (j *lineJobs) reserve() bool {
	j.Lock()
	defer j.Unlock()
	if len(j.items)+j.reserved >= j.limit {
		return false
	}
	j.reserved++
	return true
}
func (j *lineJobs) release() { j.Lock(); j.reserved--; j.Unlock() }
func (j *lineJobs) load(key string) (x lineJob, err error) {
	raw, err := os.ReadFile(filepath.Join(j.disk.dir, key))
	if err != nil {
		return x, err
	}
	b, err := j.disk.box.Open(nil, nil, raw, []byte(key))
	if err != nil {
		return x, err
	}
	err = json.Unmarshal(b, &x)
	// JSON null decodes to a non-empty RawMessage. Never treat that as a
	// signed result or authorize a download on restart.
	if bytes.Equal(x.Proof, []byte("null")) {
		x.Proof = nil
	}
	return x, err
}
func (j *lineJobs) remember(x lineJob) {
	x.Result = nil
	j.items[x.ID] = x
	if x.Done && (x.Video || len(x.Proof) > 0) {
		j.index[x.ProofID] = x.ID
	}
}
func (j *lineJobs) save(x lineJob) error {
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	j.Lock()
	defer j.Unlock()
	if old, ok := j.items[x.ID]; ok && (old.ProofID != x.ProofID || old.Done) {
		return errors.New("duplicate job")
	}
	if err = j.disk.write(digest([]byte(x.ID)), b); err != nil {
		return err
	}
	j.remember(x)
	return nil
}
func (j *lineJobs) get(id string) (lineJob, bool) {
	if j == nil {
		return lineJob{}, false
	}
	j.Lock()
	defer j.Unlock()
	x, ok := j.items[id]
	return x, ok && time.Now().Before(x.Expires)
}
func (l *Line) jobProof(w http.ResponseWriter, id string) bool {
	j := l.jobs
	if j == nil {
		return false
	}
	j.Lock()
	x, ok := j.items[j.index[id]]
	j.Unlock()
	if !ok {
		return false
	}
	// A failed terminal job must not fall through to the cached creation proof.
	if len(x.Proof) == 0 || !x.Expires.After(time.Now()) {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	lineJSON(w, x.Proof)
	return true
}
func (l *Line) newJob(id, vendor, model, key, hash string) lineJob {
	now := time.Now()
	return lineJob{ID: id, Vendor: vendor, Model: model, Route: videoRouteHash(l.shell.config.Vendors[vendor]), ProofID: key, RequestHash: hash, Owner: l.owner(), Created: now, Expires: now.Add(24 * time.Hour)}
}

func (l *Line) registerVideo(data []byte, vendor, model, key, hash, requestID string) ([]byte, error) {
	var obj map[string]json.RawMessage
	var id string
	if json.Unmarshal(data, &obj) != nil || json.Unmarshal(obj["id"], &id) != nil || !brokerTaskPattern.MatchString(id) {
		return nil, errInvalidFrame
	}
	x := l.newJob(taskPrefix+id, vendor, model, key, hash)
	x.Video = true
	x.RequestID = requestID
	obj["id"], _ = json.Marshal(x.ID)
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return b, l.jobs.save(x)
}

func (l *Line) pollVideo(ctx context.Context, x lineJob) ([]byte, error) {
	id := strings.TrimPrefix(x.ID, taskPrefix)
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local/", nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.shell.videoRead(req, x.Vendor, "/videos/"+id)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var obj map[string]json.RawMessage
	b, err := readBounded(resp.Body, l.shell.config.MaxBodyBytes)
	if err != nil || resp.StatusCode != 200 || json.Unmarshal(b, &obj) != nil {
		return nil, errors.New("video poll failed")
	}
	obj["id"], _ = json.Marshal(x.ID)
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var status string
	if json.Unmarshal(obj["status"], &status) != nil {
		return nil, errInvalidFrame
	}
	switch status {
	case "queued", "in_progress":
		return data, nil
	case "completed":
		receipt, err := l.shell.claimDigest(x.Vendor, id, x.Model, digest([]byte(x.ID)), x.RequestHash, data)
		if errors.Is(err, evidence.ErrReceiptGone) {
			// Keep identifiers for reconciliation, but never publish the unproven result.
			data, err = json.Marshal(map[string]any{"id": x.ID, "object": "video", "model": x.Model, "status": "failed", "error": map[string]string{"code": "video_proof_unavailable", "message": "Video completed without recoverable proof"}})
			if err != nil {
				return nil, err
			}
			break
		}
		if err != nil {
			return nil, err
		}
		x.Proof, err = makeProof(l.signer, x.RequestHash, digest(data), x.Vendor, receipt.Fingerprint, "")
		if err != nil {
			return nil, err
		}
		x.AckKey, x.AckBinding = receipt.key, receipt.binding
	case "failed":
		// The vendor envelope can echo input, signed asset URLs and diagnostics.
		data, err = json.Marshal(map[string]string{"status": "failed", "object": "video", "id": x.ID, "model": x.Model})
		if err != nil {
			return nil, err
		}
	default:
		return nil, errInvalidFrame
	}
	x.Done = true
	x.Result = data
	// Durable terminal proof first, then consume the short-lived receipt.
	if err = l.jobs.save(x); err != nil {
		return nil, err
	}
	l.ack(x)
	return data, nil
}

func (l *Line) ack(x lineJob) {
	if x.AckKey == "" {
		return
	}
	if _, err := l.shell.control.Video(l.ctx, x.AckKey, x.AckBinding, "", true); err != nil && !errors.Is(err, evidence.ErrReceiptGone) {
		return
	}
	// A retry may hold only the memory index. Reload the terminal body before
	// rewriting the checkpoint. A failed write keeps the idempotent ACK queued.
	j := l.jobs
	j.Lock()
	defer j.Unlock()
	current, ok := j.items[x.ID]
	if !ok || current.AckKey != x.AckKey || current.AckBinding != x.AckBinding {
		return
	}
	key := digest([]byte(x.ID))
	stored, err := j.load(key)
	if err != nil || !stored.Done || stored.ProofID != x.ProofID {
		log.Print("TeeTLS video ACK checkpoint unavailable")
		return
	}
	stored.AckKey, stored.AckBinding = "", ""
	b, err := json.Marshal(stored)
	if err != nil || j.disk.write(key, b) != nil {
		log.Print("TeeTLS video ACK checkpoint write failed")
		return
	}
	j.remember(stored)
}
func (l *Line) maintainJobs() {
	j := l.jobs
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-tick.C:
		}
		var pending []lineJob
		j.Lock()
		for id, x := range j.items {
			if !x.Expires.After(time.Now()) {
				if err := os.Remove(filepath.Join(j.disk.dir, digest([]byte(id)))); err == nil || os.IsNotExist(err) {
					delete(j.items, id)
					delete(j.index, x.ProofID)
				}
			} else if x.Video && (!x.Done || x.AckKey != "") {
				pending = append(pending, x)
			}
		}
		j.Unlock()
		var wg sync.WaitGroup
		for _, x := range pending {
			select {
			case <-l.ctx.Done():
				return
			case j.videoWorkers <- struct{}{}:
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-j.videoWorkers }()
				if x.Done {
					l.ack(x)
					return
				}
				ctx, cancel := context.WithTimeout(l.ctx, 15*time.Second)
				defer cancel()
				if _, err := l.pollVideo(ctx, x); err != nil && l.ctx.Err() == nil {
					log.Printf("TeeTLS video poll failed, retrying task=%s", x.ID)
				}
			}()
		}
		wg.Wait()
	}
}

func (l *Line) readJob(w http.ResponseWriter, r *http.Request) bool {
	id, video := strings.CutPrefix(r.URL.Path, "/v1/videos/")
	if !video {
		var ok bool
		id, ok = strings.CutPrefix(r.URL.Path, "/v1/async/jobs/")
		if !ok {
			return false
		}
	}
	id, suffix, _ := strings.Cut(id, "/")
	x, ok := l.jobs.get(id)
	if !ok || x.Video != video || x.Owner != l.owner() || !matchesUpstream(r.Header, x.Vendor) {
		w.WriteHeader(404)
		return true
	}
	if video && suffix == "content" {
		if !x.Done || len(x.Proof) == 0 {
			w.WriteHeader(409)
			return true
		}
		resp, err := l.shell.videoRead(r, x.Vendor, "/videos/"+strings.TrimPrefix(id, taskPrefix)+"/content")
		if err != nil {
			w.WriteHeader(502)
			return true
		}
		defer resp.Body.Close()
		copySelected(w.Header(), resp.Header, "Content-Type", "Content-Range", "Accept-Ranges")
		w.WriteHeader(resp.StatusCode)
		if _, err = io.Copy(w, resp.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
		return true
	}
	if suffix != "" {
		w.WriteHeader(404)
		return true
	}
	if x.CheckpointPending {
		lineFailure(w, 503, "checkpoint_pending", x.RequestID, x.ResponseReceived)
		return true
	}
	if !x.Done {
		if !video {
			lineJSON(w, map[string]string{"status": "processing", "jobId": id})
			return true
		}
		// Only the background poller may bind a terminal receipt.
		lineJSON(w, map[string]string{"id": id, "object": "video", "model": x.Model, "status": "in_progress"})
		return true
	}
	stored, err := l.jobs.load(digest([]byte(x.ID)))
	if err != nil {
		w.WriteHeader(503)
		return true
	}
	if len(stored.Proof) > 0 {
		w.Header().Set("ZG-Res-Key", x.ProofID)
	}
	if stored.RequestID != "" {
		w.Header().Set("X-Oneapi-Request-Id", stored.RequestID)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(stored.Result)
	return true
}

func (x *lineJob) fail() {
	x.Done = true
	x.Proof = nil
	x.Result, _ = json.Marshal(map[string]string{"jobId": x.ID, "status": "failed"})
}

func (l *Line) enqueueImage(w http.ResponseWriter, r *http.Request, vendor, model, key, hash string, s *sealedTurn) {
	j := l.jobs
	select {
	case j.workers <- struct{}{}:
	default:
		w.WriteHeader(503)
		return
	}
	if !j.reserve() {
		<-j.workers
		w.WriteHeader(503)
		return
	}
	x := l.newJob(uuid.NewString(), vendor, model, key, hash)
	err := j.save(x)
	j.release()
	if err != nil {
		<-j.workers
		w.WriteHeader(503)
		return
	}
	go func(x lineJob) {
		defer func() { <-j.workers }()
		if err := l.processImage(&x, r.WithContext(l.ctx), s); err != nil {
			x.fail()
		}
		j.checkpointImage(l.ctx, x)
	}(x)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	lineJSON(w, map[string]string{"jobId": x.ID, "status": "pending"})
}

// Keep a bounded number of results in their worker slots during storage
// outages. Never resubmit the paid request. Readers see 503 until durable.
func (j *lineJobs) checkpointImage(ctx context.Context, x lineJob) {
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 30*time.Second) {
		if err := j.save(x); err == nil {
			return
		}
		j.Lock()
		current, ok := j.items[x.ID]
		if !ok || current.Done || current.ProofID != x.ProofID || !time.Now().Before(x.Expires) {
			j.Unlock()
			return
		}
		if !current.CheckpointPending {
			log.Printf("TeeTLS image checkpoint unavailable job=%s", traceID(x.ID))
		}
		current.CheckpointPending = true
		current.RequestID = x.RequestID
		current.ResponseReceived = x.ResponseReceived
		j.items[x.ID] = current
		j.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if !time.Now().Before(x.Expires) {
			return
		}
	}
}

func (l *Line) processImage(x *lineJob, r *http.Request, s *sealedTurn) error {
	var fp string
	resp, err := l.shell.Forward(r, x.Vendor, x.Model, func(f string) { fp = f })
	if err != nil {
		var received upstreamResponseError
		if errors.As(err, &received) {
			x.ResponseReceived = true
			x.RequestID = received.requestID
		}
		return err
	}
	defer resp.Body.Close()
	x.ResponseReceived = true
	x.RequestID = lineRequestID(resp.Header)
	raw, err := readBounded(resp.Body, l.shell.config.MaxBodyBytes)
	var images struct {
		Data []struct {
			B64 string `json:"b64_json"`
		}
	}
	if err != nil || resp.StatusCode != 200 || json.Unmarshal(raw, &images) != nil || len(images.Data) == 0 {
		return errInvalidFrame
	}
	for _, image := range images.Data {
		decoded, err := base64.StdEncoding.DecodeString(image.B64)
		if err != nil {
			return errInvalidFrame
		}
		switch http.DetectContentType(decoded) {
		case "image/png", "image/webp", "image/jpeg":
		default:
			return errInvalidFrame
		}
	}
	data, err := json.Marshal(json.RawMessage(raw))
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"status": "completed", "jobId": x.ID, "createdAt": x.Created, "updatedAt": time.Now(), "usage": map[string]int{"output_images": len(images.Data)}, "data": json.RawMessage(data)})
	if err != nil {
		return err
	}
	text := ""
	if s != nil {
		var result wire.Response
		if err = json.Unmarshal(body, &result); err != nil {
			return err
		}
		frame, err := wire.SealAsyncImageResult(s.pub, result, s.bind)
		if err != nil {
			return err
		}
		body, text, err = s.encodeFinal(frame)
		if err != nil {
			return err
		}
	}
	x.Result = bytes.Clone(body)
	x.Done = true
	x.Proof, err = makeProof(l.signer, x.RequestHash, digest(data), x.Vendor, fp, text)
	return err
}
