package teetls

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// All mutable fields and the proof cache share pluginHandler.mu. In particular
// admission and the transition to draining have a single linearization point.
type drainState struct {
	key, marker              string
	draining                 bool
	requests, streams, reads int
	last, rejectedAt         *time.Time
	rejected                 uint64
	started                  time.Time
}

type drainStatus struct {
	Enabled        bool       `json:"enabled"`
	Draining       bool       `json:"draining"`
	Drained        bool       `json:"drained"` // local quiescence only, not settlement or a Gateway ACK
	ActiveRequests int        `json:"active_requests"`
	ActiveStreams  int        `json:"active_streams"`
	ActiveReads    int        `json:"active_reads"`
	PendingProofs  int        `json:"pending_proofs"`
	ExpiredProofs  uint64     `json:"expired_unfetched_proofs"`
	LastInference  *time.Time `json:"last_inference_at"`
	Rejected       uint64     `json:"rejected_requests"`
	LastRejected   *time.Time `json:"last_rejected_at"`
	Started        time.Time  `json:"started_at"`
}

func (l *Line) initDrain() error {
	d := &l.drain
	d.started = time.Now().UTC()
	d.key = os.Getenv("TEETLS_DRAIN_TOKEN")
	dir := os.Getenv("TEETLS_DRAIN_DIR")
	switch os.Getenv("TEETLS_PREVIEW_DRAIN") {
	case "", "false":
	case "true":
		if !l.shell.config.Line.AllowPreviewDrain || d.key != "" || len(l.readKey) < 32 || len(l.proofKey) < 32 {
			return errors.New("preview drain requires an opted-in profile, read and proof credentials, and no dedicated drain token")
		}
		// Neither the Router nor the Gateway holds both credentials. Do not
		// transmit either of them to the control endpoint.
		mac := hmac.New(sha256.New, []byte(l.proofKey))
		mac.Write([]byte("teetls-preview-drain-v1\x00"))
		mac.Write([]byte(l.readKey))
		d.key = hex.EncodeToString(mac.Sum(nil))
	default:
		return errors.New("expected true or false for TEETLS_PREVIEW_DRAIN")
	}
	if dir == "" && d.key == "" {
		return nil
	}
	if !filepath.IsAbs(dir) || len(d.key) < 32 || !distinctTokens(l.secret, os.Getenv(l.shell.config.Line.TokenEnv), l.readKey, l.admin, l.proofKey, d.key) {
		return errors.New("drain requires an absolute state directory and an independent credential")
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return errors.New("invalid drain directory")
	}
	d.marker = filepath.Join(dir, "draining")
	_, err = os.Lstat(d.marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.draining = err == nil
	return nil
}

func (l *Line) drainControl(w http.ResponseWriter, r *http.Request) {
	control := authorized(r, l.drain.key)
	status := r.URL.Path == "/internal/drain-status"
	if !control && !(status && authorized(r, l.readKey)) {
		w.WriteHeader(401)
		return
	}
	if r.URL.RawQuery != "" || r.ContentLength != 0 {
		w.WriteHeader(400)
		return
	}
	if (status && r.Method != http.MethodGet) || (!status && r.Method != http.MethodPut && r.Method != http.MethodDelete) {
		w.WriteHeader(405)
		return
	}
	snapshot, err := l.drainSnapshot(r.Method)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	lineJSON(w, snapshot)
}

func (l *Line) drainSnapshot(method string) (drainStatus, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := &l.drain
	if method != http.MethodGet {
		want := method == http.MethodPut
		if want != d.draining {
			var err error
			if want {
				err = os.Mkdir(d.marker, 0700)
			} else {
				err = os.Remove(d.marker)
			}
			if err != nil {
				return drainStatus{}, err
			}
			d.draining = want
		}
	}
	now := time.Now()
	s := drainStatus{
		Enabled: d.key != "", Draining: d.draining, Started: d.started,
		ActiveRequests: d.requests, ActiveStreams: d.streams, ActiveReads: d.reads,
		Rejected: d.rejected, LastRejected: d.rejectedAt,
		LastInference: d.last, ExpiredProofs: l.expiredUnfetched,
	}
	for _, proof := range l.proofs {
		if proof.pending {
			if now.Before(proof.expires) {
				s.PendingProofs++
			} else {
				s.ExpiredProofs++
			}
		}
	}
	s.Drained = s.Draining && s.ActiveRequests == 0 && s.ActiveReads == 0 && s.PendingProofs == 0
	return s, nil
}

func (l *Line) admissionStatus() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UTC()
	if l.drain.draining {
		l.drain.rejected++
		l.drain.rejectedAt = &now
		return http.StatusServiceUnavailable
	}
	if l.previewRate != nil && (l.drain.requests >= 2 || !l.previewRate.Allow()) {
		return http.StatusTooManyRequests
	}
	l.drain.last = &now
	l.drain.requests++
	return http.StatusOK
}

func (l *Line) track(n *int, delta int) {
	l.mu.Lock()
	*n += delta
	l.mu.Unlock()
}

// Only a successful write to the configured proof reader discharges the
// obligation. Leave the proof cached for retries until its original expiry.
func (l *Line) serveProof(w http.ResponseWriter, id string, gateway bool) {
	l.mu.Lock()
	proof, found := l.proofs[id]
	l.mu.Unlock()
	if !found || !time.Now().Before(proof.expires) {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(json.RawMessage(proof.body)); err != nil || !proof.pending || (!gateway && l.proofKey != "") {
		return
	}
	if err := http.NewResponseController(w).Flush(); err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if current, ok := l.proofs[id]; ok && current.expires == proof.expires {
		current.pending = false
		l.proofs[id] = current
	}
}
