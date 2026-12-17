package teetls

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

func assetAllowed(raw string, hosts []string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 8192 && u.User == nil && u.Scheme == "https" && u.Host != "" && u.Fragment == "" && slices.Contains(hosts, u.Host)
}

// The plugin returns one URL. Bind it to the actual vendor response before
// downloading it, even when conversion permits different JSON encodings.
func (e *Egress) imageCreated(w http.ResponseWriter, resp *http.Response, id string, rec evidence.Record) bool {
	var vendor struct {
		Data    []struct{ URL string }
		Choices []struct {
			Delta struct{ Image struct{ URL string } }
		}
	}
	body, err := readBounded(resp.Body, e.config.MaxBodyBytes)
	if err != nil || json.Unmarshal(body, &vendor) != nil {
		http.Error(w, "invalid image response", 502)
		return false
	}
	var asset string
	if len(vendor.Data) == 1 {
		asset = vendor.Data[0].URL
	}
	if asset == "" && len(vendor.Choices) > 0 {
		asset = vendor.Choices[0].Delta.Image.URL
	}
	asset = strings.TrimSpace(asset)
	if !assetAllowed(asset, e.config.Vendors[rec.Vendor].AssetHosts) {
		http.Error(w, "invalid image asset", 502)
		return false
	}
	rec.AssetHash = digest([]byte(asset))
	rec.ResponseHash = digest(body)
	if e.store.Complete(id, rec) != nil {
		http.Error(w, "image evidence unavailable", 502)
		return false
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return true
}

// Private socket only. Consume the receipt once, before fetching. No API
// credential, cookie or request headers go to the CDN.
func (e *Egress) takeImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	raw, err := readBounded(r.Body, 8192)
	if err != nil || !attemptPattern.MatchString(id) {
		w.WriteHeader(400)
		return
	}
	record, err := e.store.Take(id)
	if err != nil || record.Operation != "/images/generations" || record.AssetHash != digest(raw) || !assetAllowed(string(raw), e.config.Vendors[record.Vendor].AssetHosts) {
		w.WriteHeader(403)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, string(raw), nil)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	resp, err := e.client.Do(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
		w.WriteHeader(502)
		return
	}
	img, err := readBounded(resp.Body, e.config.MaxBodyBytes*3/4)
	if err != nil || !slices.Contains([]string{"image/jpeg", "image/png", "image/webp"}, http.DetectContentType(img)) {
		w.WriteHeader(502)
		return
	}
	data, err := json.Marshal(record)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	w.Header().Set("X-0G-Receipt", base64.StdEncoding.EncodeToString(data))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(img)
}

func (s *Shell) inlineImage(ctx context.Context, id string, body []byte) ([]byte, evidence.Record, error) {
	var record evidence.Record
	var envelope map[string]json.RawMessage
	var items []map[string]json.RawMessage
	var asset string
	invalid := errors.New("image receipt unavailable")
	if json.Unmarshal(body, &envelope) != nil || json.Unmarshal(envelope["data"], &items) != nil || len(items) != 1 || json.Unmarshal(items[0]["url"], &asset) != nil || len(asset) > 8192 {
		return nil, record, invalid
	}
	ctx, cancel := context.WithTimeout(ctx, s.config.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://evidence/image/"+id, bytes.NewBufferString(asset))
	if err != nil {
		return nil, record, err
	}
	resp, err := s.control.FetchAsset(req, s.config.timeout())
	if err != nil {
		return nil, record, invalid
	}
	defer resp.Body.Close()
	data, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-0G-Receipt"))
	if resp.StatusCode != 200 || err != nil || json.Unmarshal(data, &record) != nil || record.AssetHash != digest([]byte(asset)) {
		return nil, record, invalid
	}
	img, err := readBounded(resp.Body, s.config.MaxBodyBytes*3/4)
	if err != nil || len(img) == 0 {
		return nil, record, invalid
	}
	delete(items[0], "url")
	items[0]["b64_json"], err = json.Marshal(img)
	if err != nil {
		return nil, record, err
	}
	envelope["data"], err = json.Marshal(items)
	if err != nil {
		return nil, record, err
	}
	result, err := json.Marshal(envelope)
	if int64(len(result)) > s.config.MaxBodyBytes {
		return nil, record, invalid
	}
	return result, record, err
}

// Count only delivered inline images. The requested n and any provider
// estimate can differ from the actual output, which is hidden after sealing.
func deliveredImages(raw []byte) (int, error) {
	var images struct {
		Data []struct {
			B64 string `json:"b64_json"`
		}
	}
	if json.Unmarshal(raw, &images) != nil || len(images.Data) == 0 {
		return 0, errInvalidFrame
	}
	for _, image := range images.Data {
		decoded, err := base64.StdEncoding.DecodeString(image.B64)
		if err != nil {
			return 0, errInvalidFrame
		}
		switch http.DetectContentType(decoded) {
		case "image/png", "image/webp", "image/jpeg":
		default:
			return 0, errInvalidFrame
		}
	}
	return len(images.Data), nil
}
