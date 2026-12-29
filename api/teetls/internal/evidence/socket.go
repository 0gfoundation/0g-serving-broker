package evidence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"time"
)

var ErrRouteUnavailable = errors.New("route unavailable")
var ErrReceiptGone = errors.New("video proof permanently unavailable")

var validID = regexp.MustCompile("^[0-9a-f]{32}$")

// Handler is served only over a Unix socket shared with the shell, never
// on the New API network. There is deliberately no RPC for writing a proof.
func (s *Store) Handler() http.Handler {
	return s.HandlerWithAdmission(nil)
}

// HandlerWithAdmission can reject a reservation before the relay is called.
// This is only a preflight. Egress still checks at dispatch.
func (s *Store) HandlerWithAdmission(admit func(Expectation) bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.Stats())
	})
	mux.HandleFunc("POST /reserve/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var exp Expectation
		if !validID.MatchString(id) || json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&exp) != nil ||
			exp.Model == "" || exp.Vendor == "" || exp.Operation == "" {
			w.WriteHeader(400)
			return
		}
		if admit != nil && !admit(exp) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		err := s.Reserve(id, exp)
		switch err {
		case nil:
			w.WriteHeader(204)
		case ErrFull:
			w.WriteHeader(503)
		default:
			w.WriteHeader(409)
		}
	})
	mux.HandleFunc("POST /take/{id}", func(w http.ResponseWriter, r *http.Request) {
		record, err := s.Take(r.PathValue("id"))
		if err == ErrPending {
			w.WriteHeader(425)
			return
		}
		if err != nil {
			w.WriteHeader(409)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(record)
	})
	mux.HandleFunc("POST /cancel/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.Cancel(r.PathValue("id"))
		w.WriteHeader(204)
	})
	return mux
}

type Client struct{ http *http.Client }

func Connect(socket string) Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		},
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     time.Minute,
	}
	return Client{http: &http.Client{Transport: transport, Timeout: 2 * time.Second}}
}

func (c Client) call(ctx context.Context, op, id string, payload []byte, result *Record) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://evidence/"+op+"/"+id, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed && op == "reserve" {
		return ErrRouteUnavailable
	}
	if resp.StatusCode == 503 {
		return ErrFull
	}
	if resp.StatusCode == http.StatusGone {
		return ErrReceiptGone
	}
	if resp.StatusCode == 409 {
		return ErrConflict
	}
	if resp.StatusCode == 425 {
		return ErrPending
	}
	if resp.StatusCode == 200 && result != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(result)
	}
	if resp.StatusCode != 204 || result != nil {
		return errors.New("unexpected evidence service status")
	}
	return nil
}

func (c Client) Reserve(ctx context.Context, id string, exp Expectation) error {
	body, err := json.Marshal(exp)
	if err != nil {
		return err
	}
	return c.call(ctx, "reserve", id, body, nil)
}
func (c Client) Take(ctx context.Context, id string) (Record, error) {
	var result Record
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for {
		err := c.call(ctx, "take", id, nil, &result)
		if err != ErrPending {
			return result, err
		}
		select {
		case <-ctx.Done():
			return Record{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
func (c Client) Cancel(id string) {
	_ = c.call(context.Background(), "cancel", id, nil, nil)
}

// Apply a separate whole-transfer deadline, including reads of the body.
// Never follow redirects over the private control socket.
func (c Client) FetchAsset(req *http.Request, timeout time.Duration) (*http.Response, error) {
	client := http.Client{Transport: c.http.Transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return client.Do(req)
}

func (c Client) Video(ctx context.Context, id, binding, jobHash string, ack bool) (Record, error) {
	var result Record
	if ack {
		return result, c.call(ctx, "video/ack", id+"/"+binding, nil, nil)
	}
	err := c.call(ctx, "video/claim", id+"/"+binding, []byte(jobHash), &result)
	return result, err
}

// Only bound, unacknowledged jobs are returned. No proof material crosses
// this endpoint. Each service checks completion in its own billing database.
func (c Client) PendingVideo(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://evidence/video/pending", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("pending video lookup failed")
	}
	var jobs []string
	err = json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&jobs)
	return jobs, err
}

// Catalog contains only active local channel IDs and the expected TLS host
// digests. Profile binds it to the same model file and deployment environment.
type Catalog struct {
	Profile string
	Hosts   map[string]string
}

func (c Client) Catalog() (Catalog, error) {
	defer c.http.CloseIdleConnections()
	var out Catalog
	resp, err := c.http.Get("http://evidence/catalog")
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, errors.New("catalog unavailable")
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&out)
	return out, err
}
