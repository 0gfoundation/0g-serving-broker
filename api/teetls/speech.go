package teetls

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"

	"github.com/0glabs/0g-serving-broker/teetls/internal/evidence"
)

// Audio uploads are re-encoded by channel adaptors. Compare file bytes
// independently of the multipart boundary, filename and header ordering.
func speechDigest(operation, contentType string, body []byte) (string, error) {
	switch operation {
	case "/audio/transcriptions":
		kind, params, err := mime.ParseMediaType(contentType)
		if err != nil || kind != "multipart/form-data" {
			return "", errors.New("expected multipart audio")
		}
		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		var sum string
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			if part.FormName() != "file" {
				continue
			}
			if sum != "" {
				return "", errors.New("multiple audio files")
			}
			hash := sha256.New()
			n, err := io.Copy(hash, part)
			if err != nil || n == 0 {
				return "", errors.New("invalid audio file")
			}
			sum = hex.EncodeToString(hash.Sum(nil))
		}
		if sum == "" {
			return "", errors.New("missing audio file")
		}
		return sum, nil
	case "/audio/speech":
		// OpenAI input, Bailian input.text and TokenHub/MiniMax text.
		var fields struct {
			Input json.RawMessage
			Text  string
		}
		if err := json.Unmarshal(body, &fields); err != nil {
			return "", err
		}
		text := fields.Text
		if len(fields.Input) > 0 {
			if text != "" {
				return "", errors.New("ambiguous speech input")
			}
			if err := json.Unmarshal(fields.Input, &text); err != nil {
				var input struct{ Text string }
				if err = json.Unmarshal(fields.Input, &input); err != nil {
					return "", err
				}
				text = input.Text
			}
		}
		if text == "" {
			return "", errors.New("empty speech input")
		}
		return digest([]byte(text)), nil
	default:
		return "", nil
	}
}

// URL-returning TTS drivers expose a transformed JSON document. Match its
// URL to the vendor's actual answer (Bailian upgrades OSS links to HTTPS).
func speechAsset(body []byte, rendered bool) (string, error) {
	var msg struct {
		URL    string
		Output struct {
			Audio struct{ URL string }
			Data  string
		}
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return "", err
	}
	asset := msg.URL
	if !rendered {
		asset = strings.TrimSpace(msg.Output.Audio.URL)
		if asset == "" {
			asset = strings.TrimSpace(msg.Output.Data)
		} else if strings.HasPrefix(strings.ToLower(asset), "http://") {
			asset = "https://" + asset[len("http://"):]
		}
	}
	parsed, err := url.Parse(asset)
	if err != nil || len(asset) > 8192 || parsed.Scheme != "https" || parsed.User != nil || parsed.Hostname() == "" {
		return "", errors.New("invalid speech asset")
	}
	return digest([]byte(asset)), nil
}

func (e *Egress) speechCreated(w http.ResponseWriter, resp *http.Response, id string, rec evidence.Record) bool {
	body, err := readBounded(resp.Body, e.config.MaxBodyBytes)
	if err != nil {
		http.Error(w, "speech reply too large", 502)
		return false
	}
	rec.AssetHash, err = speechAsset(body, false)
	rec.ResponseHash = digest(body)
	if err != nil || e.store.Complete(id, rec) != nil {
		http.Error(w, "speech evidence unavailable", 502)
		return false
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return true
}
