package teetls

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

// Ready -> bound -> acknowledged. Terminal remains set even after cleanup,
// so another vendor poll cannot recreate a consumed proof.
type videoReceipt struct {
	Record   evidence.Record
	Deadline time.Time
	Binding  string
	JobHash  string
	BoundAt  time.Time
}

func (t *videoTasks) update(key string, job *videoBinding, next videoBinding) error {
	if err := t.save(key, &next); err != nil {
		return err
	}
	*job = next
	return nil
}

// Each lease is deterministic for one broker job and one rendered result.
// An interrupted handoff can be replayed only with the identical binding.
func (t *videoTasks) receipt(key, binding, jobHash string, ack bool) (evidence.Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	job := t.entries[key]
	var empty evidence.Record
	now := time.Now()
	if job == nil || !now.Before(job.Expires) {
		return empty, evidence.ErrReceiptGone
	}
	if ack && job.Ack == binding {
		return empty, nil
	}
	if job.Receipt == nil || !now.Before(job.Receipt.Deadline) {
		return empty, evidence.ErrReceiptGone
	}
	next := *job
	proof := *job.Receipt
	if ack {
		if proof.Binding != binding {
			return empty, errors.New("video acknowledgement mismatch")
		}
		next.Receipt = nil
		next.Ack = binding
		return empty, t.update(key, job, next)
	}
	if proof.Binding == "" {
		proof.Binding = binding
		proof.JobHash = jobHash
		proof.BoundAt = now
		next.Receipt = &proof
		if err := t.update(key, job, next); err != nil {
			return empty, err
		}
	} else if proof.Binding != binding || proof.JobHash != jobHash {
		return empty, evidence.ErrReceiptGone
	}
	return proof.Record, nil
}

func (e *Egress) videoControl(w http.ResponseWriter, r *http.Request) {
	key, binding := r.PathValue("id"), r.PathValue("binding")
	if !attemptPattern.MatchString(key) || len(binding) != 64 || !attemptPattern.MatchString(binding[:32]) || !attemptPattern.MatchString(binding[32:]) {
		w.WriteHeader(400)
		return
	}
	ack := r.PathValue("action") == "ack"
	if !ack && r.PathValue("action") != "claim" {
		w.WriteHeader(404)
		return
	}
	var jobHash string
	if !ack {
		raw, err := readBounded(r.Body, 128)
		if err != nil || len(raw) == 0 {
			w.WriteHeader(400)
			return
		}
		jobHash = string(raw)
	}
	result, err := e.tasks.receipt(key, binding, jobHash, ack)
	if errors.Is(err, evidence.ErrReceiptGone) {
		w.WriteHeader(http.StatusGone)
		return
	}
	if err != nil {
		w.WriteHeader(409)
		return
	}
	if ack {
		w.WriteHeader(204)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

type VideoProof struct {
	Fingerprint  string
	key, binding string
	shell        *Shell
}

func (s *Shell) ClaimVideoProof(identity, id, model, jobHash string, request, reply []byte) (VideoProof, error) {
	return s.claimDigest(identity, id, model, jobHash, digest(request), reply)
}

func (s *Shell) claimDigest(identity, id, model, jobHash, reqHash string, reply []byte) (VideoProof, error) {
	var proof VideoProof
	v, ok := s.config.Vendors[identity]
	if !ok || !brokerTaskPattern.MatchString(id) || jobHash == "" {
		return proof, errors.New("invalid video receipt request")
	}
	public := taskPrefix + id
	key := taskKey(identity, public)

	binding := digest([]byte(strings.Join([]string{key, jobHash, reqHash, digest(reply)}, "\x00")))
	result, err := s.control.Video(context.Background(), key, binding, jobHash, false)
	if err != nil {
		return proof, err
	}
	origin, _ := url.Parse(v.Origin)
	fp, valid := tee.NormalizeCertFingerprint(result.Fingerprint)
	if !valid || result.Status != 200 || result.Operation != "/videos" || result.Model != model || result.PublicTaskID != public || result.Vendor != identity || result.BrokerRequestHash != reqHash || result.ResponseHash == "" || !strings.EqualFold(result.Host, origin.Hostname()) {
		return proof, evidence.ErrReceiptGone
	}
	return VideoProof{fp, key, binding, s}, nil
}

// ACK only after the terminal proof has been durably published.
func (p VideoProof) Ack() error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
		if _, err = p.shell.control.Video(context.Background(), p.key, p.binding, "", true); err == nil {
			return nil
		}
	}
	return err
}

func (e *Egress) pendingVideo(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	var ids []string
	e.tasks.mu.Lock()
	for _, job := range e.tasks.entries {
		proof := job.Receipt
		if proof != nil && proof.JobHash != "" && now.Before(proof.Deadline) && now.Before(job.Expires) && now.Sub(proof.BoundAt) >= 30*time.Second {
			ids = append(ids, proof.JobHash)
			if len(ids) >= 64 {
				break
			}
		}
	}
	e.tasks.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ids)
}

func (s *Shell) PendingVideo(ctx context.Context) ([]string, error) {
	return s.control.PendingVideo(ctx)
}
