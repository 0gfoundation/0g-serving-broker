package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"time"
)

// Live edits use one read. A retry of a partial write belongs to the operator.
func (a *adminClient) verifyPrices(p *plan) error {
	_, err := a.readPrices(context.Background(), p)
	return err
}

// Only repeat the public GET. The startup catalog and options have already
// been reconciled and cannot change between attempts. Keep each exact match
// so a transient omission does not invalidate a previously verified sibling.
func (a *adminClient) startupPrices(ctx context.Context, p *plan) (map[string]bool, error) {
	confirmed := make(map[string]bool)
	remaining := &plan{Metadata: maps.Clone(p.Metadata), Options: p.Options}
	if len(remaining.Metadata) == 0 {
		return confirmed, nil
	}
	var last error
	for i, delay := range []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return confirmed, ctx.Err()
			case <-time.After(delay):
			}
		}
		attempt, cancel := context.WithTimeout(ctx, 4*time.Second)
		matches, err := a.readPrices(attempt, remaining)
		cancel()
		for alias := range matches {
			confirmed[alias] = true
			delete(remaining.Metadata, alias)
		}
		if err == nil {
			return confirmed, nil
		}
		last = err
		log.Printf("TeeTLS startup pricing attempt=%d remaining=%d error=%v", i+1, len(remaining.Metadata), err)
	}
	return confirmed, last
}

// Report every usable alias even when a sibling is missing or stale. Never
// log the raw response, which may contain unrelated relay metadata.
func (a *adminClient) readPrices(ctx context.Context, p *plan) (map[string]bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/api/pricing", nil)
	if err != nil {
		return nil, errors.New("invalid pricing URL")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("pricing unavailable: %w", ctx.Err())
		}
		return nil, errors.New("pricing unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pricing returned HTTP %d", resp.StatusCode)
	}
	var prices struct {
		Success bool
		Groups  map[string]float64 `json:"group_ratio"`
		Data    []json.RawMessage
	}
	type priceRow struct {
		Tags        string
		BillingMode string   `json:"billing_mode"`
		Groups      []string `json:"enable_groups"`
		Endpoints   []string `json:"supported_endpoint_types"`
		Model       string   `json:"model_name"`
		Type        *int     `json:"quota_type"`
		Ratio       float64  `json:"model_ratio"`
		Completion  *float64 `json:"completion_ratio"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&prices) != nil || !prices.Success {
		return nil, errors.New("invalid relay pricing")
	}
	if prices.Groups["teetls"] != 1 {
		return nil, errors.New("relay pricing group ratio mismatch")
	}
	status := map[string]string{}
	for _, raw := range prices.Data {
		var m priceRow
		err := json.Unmarshal(raw, &m)
		want, ok := p.Metadata[m.Model]
		if !ok {
			continue
		}
		_, duplicate := status[m.Model]
		switch {
		case duplicate:
			status[m.Model] = "duplicate model"
		case err != nil:
			status[m.Model] = "malformed model price"
		case (!slices.Contains(m.Groups, "teetls") && !slices.Contains(m.Groups, "all")) || !slices.Contains(m.Endpoints, "openai"):
			status[m.Model] = "not visible to TeeTLS"
		case m.Tags != want.Tags || m.BillingMode != "":
			status[m.Model] = "metadata mismatch"
		case m.Type == nil || *m.Type != 0 || m.Completion == nil || p.Options["ModelRatio"][m.Model] != m.Ratio || p.Options["CompletionRatio"][m.Model] != *m.Completion:
			status[m.Model] = "token price mismatch"
		default:
			status[m.Model] = ""
		}
	}
	matches := map[string]bool{}
	var failures []error
	for alias := range p.Metadata {
		reason, ok := status[alias]
		if !ok {
			reason = "missing model"
		}
		if reason != "" {
			failures = append(failures, fmt.Errorf("relay pricing %s for %q", reason, alias))
			continue
		}
		matches[alias] = true
	}
	return matches, errors.Join(failures...)
}
