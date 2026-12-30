package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
)

// Verify the public view consumed by Router as well as the management options.
// Some relay versions override configured ratios for specific model names.
func (a *adminClient) verifyPrices(p *plan) error {
	resp, err := a.http.Get(a.base + "/api/pricing")
	if err != nil {
		return errors.New("pricing unavailable")
	}
	defer resp.Body.Close()
	var prices struct {
		Success bool
		Groups  map[string]float64 `json:"group_ratio"`
		Data    []struct {
			Tags        string
			BillingMode string   `json:"billing_mode"`
			Groups      []string `json:"enable_groups"`
			Endpoints   []string `json:"supported_endpoint_types"`
			Model       string   `json:"model_name"`
			Type        *int     `json:"quota_type"`
			Ratio       float64  `json:"model_ratio"`
			Completion  *float64 `json:"completion_ratio"`
		}
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&prices) != nil || !prices.Success || prices.Groups["teetls"] != 1 {
		return errors.New("invalid relay pricing")
	}
	seen := map[string]bool{}
	for _, m := range prices.Data {
		if _, ok := p.Metadata[m.Model]; !ok {
			continue
		}
		if (!slices.Contains(m.Groups, "teetls") && !slices.Contains(m.Groups, "all")) || !slices.Contains(m.Endpoints, "openai") {
			return errors.New("relay price invisible to TeeTLS")
		}
		if m.Tags != p.Metadata[m.Model].Tags || m.BillingMode != "" {
			return errors.New("relay pricing metadata mismatch")
		}
		if seen[m.Model] || m.Type == nil || *m.Type != 0 || m.Completion == nil || p.Options["ModelRatio"][m.Model] != m.Ratio || p.Options["CompletionRatio"][m.Model] != *m.Completion {
			return errors.New("relay price mismatch")
		}
		seen[m.Model] = true
	}
	if len(seen) != len(p.Metadata) {
		return errors.New("missing relay price")
	}
	return nil
}
