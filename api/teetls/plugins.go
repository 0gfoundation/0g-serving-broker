package teetls

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0glabs/0g-serving-broker/common/tee"
)

// Proof and token-name caches are local to this supply line.
type pluginHandler struct {
	allowed          map[string]bool
	shell            *Shell
	signer           *tee.TeeService
	secret           string
	mu               sync.Mutex
	proofs           map[string]cachedProof
	reserved         int
	nextSweep        time.Time
	expiredUnfetched uint64
	namesMu          sync.Mutex
	names            map[string]tokenName
}

type cachedProof struct {
	pending bool
	body    []byte
	expires time.Time
}

// Reserve before a billable call. In-flight reservations have no expiry;
// the handler releases one on every exit, including errors and disconnects.
func (p *pluginHandler) reserveProof(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	limit := p.shell.config.MaxCachedProofs
	if limit == 0 {
		limit = 65536
	}
	if !now.Before(p.nextSweep) {
		for id, proof := range p.proofs {
			if !now.Before(proof.expires) {
				if proof.pending {
					p.expiredUnfetched++
				}
				delete(p.proofs, id)
			}
		}
		p.nextSweep = now.Add(time.Second)
	}
	if len(p.proofs)+p.reserved >= limit {
		return false
	}
	p.reserved++
	return true
}
func (p *pluginHandler) releaseProof() { p.mu.Lock(); p.reserved--; p.mu.Unlock() }

func (p *pluginHandler) publish(id string, data []byte) { p.storeProof(id, data, false) }
func (p *pluginHandler) storeProof(id string, data []byte, pending bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.reserved--
	p.proofs[id] = cachedProof{pending: pending, body: data, expires: now.Add(20 * time.Minute)}
}

type tokenName struct {
	name    string
	expires time.Time
}

// Cache only the name. Never expose the internal line credential or quota.
func (p *pluginHandler) tokenName(r *http.Request, vendor string) (string, error) {
	p.namesMu.Lock()
	defer p.namesMu.Unlock()
	if hit := p.names[vendor]; time.Now().Before(hit.expires) {
		return hit.name, nil
	}
	req, err := http.NewRequestWithContext(r.Context(), "GET", p.shell.config.NewAPI+"/api/usage/token/", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+p.shell.pluginTokens[vendor])
	resp, err := p.shell.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		Code bool
		Data struct{ Name string }
	}
	data, err := readBounded(resp.Body, 64<<10)
	if resp.StatusCode != 200 || err != nil || json.Unmarshal(data, &result) != nil || !result.Code || strings.TrimSpace(result.Data.Name) == "" {
		return "", errors.New("cannot identify New API token")
	}
	if p.names == nil {
		p.names = make(map[string]tokenName)
	}
	p.names[vendor] = tokenName{result.Data.Name, time.Now().Add(time.Minute)}
	return result.Data.Name, nil
}

// Only expose the two consumption queries used by Router.
func validLogQuery(q url.Values, name string) bool {
	for _, v := range q {
		if len(v) != 1 {
			return false
		}
	}
	if q.Get("type") != "2" {
		return false
	}
	if id := q.Get("request_id"); id != "" {
		return len(q) == 4 && len(id) <= 256 && q.Get("p") == "1" && q.Get("page_size") == "10"
	}
	if len(q) != 6 || q.Get("token_name") != name || q.Get("page_size") != "100" {
		return false
	}
	page, e1 := strconv.Atoi(q.Get("p"))
	start, e2 := strconv.ParseInt(q.Get("start_timestamp"), 10, 64)
	end, e3 := strconv.ParseInt(q.Get("end_timestamp"), 10, 64)
	return e1 == nil && e2 == nil && e3 == nil && page >= 1 && page <= 200 && start > 0 && end >= start && end-start <= 31*86400
}
