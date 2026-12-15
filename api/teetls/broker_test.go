package teetls

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	pccrypto "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// Public Hardhat development account #2. Only used on the isolated local ledger.
func localBearer(t *testing.T) string {
	return localSession(t, "5de4111afa1a4b94908f83103eb1f1706367c2e68ca870fc3fb9a804cdab365a")
}
func localSession(t *testing.T, hexKey string) string {
	key, err := crypto.HexToECDSA(hexKey)
	must(t, err)
	now := time.Now()
	token := fmt.Sprintf(`{"address":"%s","provider":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8","timestamp":%d,"expiresAt":%d,"nonce":"test-%d","generation":0,"tokenId":255}`, crypto.PubkeyToAddress(key.PublicKey), now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.UnixNano())
	sig, err := crypto.Sign(accounts.TextHash(crypto.Keccak256([]byte(token))), key)
	must(t, err)
	sig[64] += 27
	return "Bearer app-sk-" + base64.StdEncoding.EncodeToString([]byte(token+"|"+hexutil.Encode(sig)))
}

func TestLocalBroker(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("isolated Compose only")
	}
	l := newLab(t, true)
	must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
	t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
	const base = "http://localhost:3080/v1/proxy"
	client := http.Client{Timeout: 20 * time.Second}
	for _, name := range []string{"alpha", "beta", ""} {
		expected := name
		if expected == "" {
			expected = "alpha"
		}
		before := l.hits[expected].Load()
		raw := `{"model":"gpt-4o","messages":[{"role":"user","content":"test"}]}`
		req, err := http.NewRequest("POST", base+"/chat/completions", strings.NewReader(raw))
		must(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", localBearer(t))
		if name != "" {
			req.Header.Set("X-0G-Upstream", name)
		}
		res, err := client.Do(req)
		must(t, err)
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		must(t, err)
		id := res.Header.Get("ZG-Res-Key")
		if res.StatusCode != 200 || id == "" || l.hits[expected].Load() != before+1 {
			t.Fatalf("%s: %d %s, key=%s hits=%d", expected, res.StatusCode, data, id, l.hits[expected].Load())
		}
		proof, err := client.Get(base + "/signature/" + id)
		must(t, err)
		var sig struct{ Text, Signature string }
		err = json.NewDecoder(proof.Body).Decode(&sig)
		proof.Body.Close()
		must(t, err)
		want := strings.Join([]string{digest([]byte(raw)), digest(data), "centralized", expected, l.fp[expected]}, ":")
		if sig.Text != want {
			t.Fatalf("proof %d got %s want %s", proof.StatusCode, sig.Text, want)
		}
		b, err := hexutil.Decode(sig.Signature)
		must(t, err)
		if len(b) != 65 {
			t.Fatal("signature size")
		}
		b[64] -= 27
		pub, err := crypto.SigToPub(accounts.TextHash([]byte(sig.Text)), b)
		must(t, err)
		if crypto.PubkeyToAddress(*pub).Hex() != "0x325744be57db298C2652c672B32Eb12875d92D83" {
			t.Fatal("unexpected Hardhat TEE signer")
		}
	}
}

func TestLocalSealed(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("isolated Compose only")
	}
	l := newLab(t, true)
	must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
	t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
	const base = "http://localhost:3080/v1"
	client := http.Client{Timeout: 20 * time.Second}
	res, err := client.Get(base + "/e2ee/pubkey")
	must(t, err)
	var key struct {
		Pub    string `json:"enc_pub"`
		Signer string `json:"signer_address"`
	}
	err = json.NewDecoder(res.Body).Decode(&key)
	res.Body.Close()
	must(t, err)
	if key.Signer != "0x325744be57db298C2652c672B32Eb12875d92D83" {
		t.Fatal("unrecognized signer")
	}
	pub, err := base64.RawURLEncoding.DecodeString(key.Pub)
	must(t, err)
	priv, eph, err := pccrypto.GenerateRecipientKey()
	must(t, err)
	for _, invalid := range []bool{true, false} {
		recipient := pub
		if invalid {
			recipient = eph
		}
		req, err := wire.SealRequestFor(wire.ProfileChat, recipient, wire.Request{
			"model": json.RawMessage(`"gpt-4o"`), "stream": json.RawMessage("false"),
			"messages": json.RawMessage(`[{"role":"user","content":"sealed-test"}]`)}, []string{"messages"}, key.Signer, eph)
		must(t, err)
		raw, err := json.Marshal(req)
		must(t, err)
		h, err := http.NewRequest("POST", base+"/proxy/chat/completions", strings.NewReader(string(raw)))
		must(t, err)
		h.Header.Set("Content-Type", "application/json")
		h.Header.Set("Authorization", localBearer(t))
		h.Header.Set("X-0G-Upstream", "beta")
		resp, err := client.Do(h)
		must(t, err)
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		must(t, err)
		if invalid {
			if resp.StatusCode != 409 || l.hits["beta"].Load() != 0 {
				t.Fatalf("foreign key %d", resp.StatusCode)
			}
			continue
		}
		if resp.StatusCode != 200 || l.hits["beta"].Load() != 1 {
			t.Fatalf("sealed %d %.180s", resp.StatusCode, data)
		}
		var sealed wire.Response
		must(t, json.Unmarshal(data, &sealed))
		text, err := proof.SignedTextE2EE(req, sealed)
		must(t, err)
		opened, err := wire.OpenResponseFor(wire.ProfileChat, priv, sealed)
		must(t, err)
		if len(opened["choices"]) == 0 {
			t.Fatal("missing choices")
		}
		signature, err := client.Get(base + "/proxy/signature/" + resp.Header.Get("ZG-Res-Key"))
		must(t, err)
		type statement struct{ Text, Signature string }
		var sig struct {
			Text, Signature string
			Route           statement `json:"routing_proof"`
		}
		err = json.NewDecoder(signature.Body).Decode(&sig)
		signature.Body.Close()
		must(t, err)
		_, hashes, _ := strings.Cut(text, ":")
		if sig.Text != text || sig.Route.Text != hashes+":centralized:beta:"+l.fp["beta"] {
			t.Fatalf("binding mismatch %s %s", sig.Text, sig.Route.Text)
		}
		for _, s := range []statement{{sig.Text, sig.Signature}, sig.Route} {
			b, err := hexutil.Decode(s.Signature)
			must(t, err)
			if len(b) != 65 {
				t.Fatal("signature size")
			}
			b[64] -= 27
			signer, err := crypto.SigToPub(accounts.TextHash([]byte(s.Text)), b)
			must(t, err)
			if crypto.PubkeyToAddress(*signer).Hex() != key.Signer {
				t.Fatal("signer mismatch")
			}
		}
	}
}

func TestLocalVideo(t *testing.T) {
	if os.Getenv("TEETLS_P1_VIDEO") != "1" {
		t.Skip("isolated Compose video profile only")
	}
	dir := t.TempDir()
	start := func(t *testing.T) *lab {
		l := newLabWithTasks(t, true, dir)
		must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
		t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
		return l
	}
	const base = "http://localhost:3080/v1/proxy"
	client := http.Client{Timeout: 20 * time.Second}
	call := func(t *testing.T, method, path, raw, v string) (int, string, string) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(raw))
		must(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", localBearer(t))
		if v != "" {
			req.Header.Set("X-0G-Upstream", v)
		}
		res, err := client.Do(req)
		must(t, err)
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		must(t, err)
		return res.StatusCode, string(data), res.Header.Get("ZG-Res-Key")
	}
	for _, v := range []string{"minimax", "bailian"} {
		t.Run(v, func(t *testing.T) {
			model, other := "MiniMax-H3", "bailian"
			if v == "bailian" {
				model, other = "wan3.0-video", "minimax"
			}
			raw := fmt.Sprintf(`{"model":%q,"prompt":"tree","seconds":5}`, model)
			var code int
			var data, key string
			if !t.Run("submit", func(t *testing.T) {
				start(t)
				code, data, key = call(t, "POST", "/videos", raw, v)
			}) {
				return
			}
			// Start a fresh Egress with different leaf certificates and the same task volume.
			l := start(t)
			if code != 200 || key == "" {
				t.Fatalf("create %d %.300s", code, data)
			}
			var task struct{ ID, Status string }
			must(t, json.Unmarshal([]byte(data), &task))
			if len(task.ID) != 32 {
				t.Fatal(task)
			}
			path := "/videos/" + task.ID
			for _, suffix := range []string{"", "/content"} {
				req, err := http.NewRequest("GET", base+path+suffix, nil)
				must(t, err)
				req.Header.Set("Authorization", localSession(t, "7c852118294e51e653712a81e05800f419141751be58f605c371e15141b007a6"))
				r, err := client.Do(req)
				must(t, err)
				r.Body.Close()
				if r.StatusCode != 403 && r.StatusCode != 404 {
					t.Fatalf("other account: %d", r.StatusCode)
				}
			}
			for end := time.Now().Add(78 * time.Second); time.Now().Before(end); {
				time.Sleep(3 * time.Second)
				code, status, _ := call(t, "GET", path, "", other)
				if code != 200 {
					t.Fatalf("read %d %.240s", code, status)
				}
				must(t, json.Unmarshal([]byte(status), &task))
				if task.Status == "failed" {
					t.Fatalf("failed %.240s", status)
				}
				if task.Status != "completed" {
					continue
				}
				code, body, _ := call(t, "GET", "/signature/"+key, "", "")
				if code != 200 {
					continue
				}
				var sig struct{ Text, Signature string }
				must(t, json.Unmarshal([]byte(body), &sig))
				want := strings.Join([]string{digest([]byte(raw)), digest([]byte(status)), "centralized", v, l.fp[v]}, ":")
				if sig.Text != want {
					if strings.Contains(sig.Text, digest([]byte(data))) {
						continue
					}
					t.Fatalf("proof %s want %s", sig.Text, want)
				}
				b, err := hexutil.Decode(sig.Signature)
				must(t, err)
				if len(b) != 65 {
					t.Fatal("signature size")
				}
				b[64] -= 27
				pub, err := crypto.SigToPub(accounts.TextHash([]byte(sig.Text)), b)
				must(t, err)
				if crypto.PubkeyToAddress(*pub).Hex() != "0x325744be57db298C2652c672B32Eb12875d92D83" {
					t.Fatal("signer mismatch")
				}
				l.e.tasks.mu.Lock()
				job := l.e.tasks.entries[taskKey(v, taskPrefix+task.ID)]
				acked := job != nil && job.Ack != "" && job.Receipt == nil
				l.e.tasks.mu.Unlock()
				if !acked {
					continue
				}
				code, clip, _ := call(t, "GET", path+"/content", "", other)
				if code != 200 || clip != "mock-clip" {
					t.Fatalf("download %d %.120s", code, clip)
				}
				return
			}
			t.Fatal("no signed terminal response", task.Status)
		})
	}
}

func TestLocalRejected(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("isolated Compose only")
	}
	l := newLab(t, true)
	must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
	t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
	client := http.Client{Timeout: 20 * time.Second}
	for _, tc := range []struct {
		name, upstream, model string
		mode, attempts        int32
	}{
		{"unauthorized", "alpha", "gpt-4o", 0, 0}, {"unfunded", "alpha", "gpt-4o", 0, 0},
		{"unknown", "missing", "gpt-4o", 0, 0}, {"unknown-model", "alpha", "absent", 0, 0},
		{"429", "alpha", "gpt-4o", 2, 1}, {"503", "alpha", "gpt-4o", 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.mode.Store(tc.mode)
			before := l.hits["alpha"].Load()
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"test"}]}`, tc.model)
			h, err := http.NewRequest("POST", "http://localhost:3080/v1/proxy/chat/completions", strings.NewReader(body))
			must(t, err)
			h.Header.Set("Content-Type", "application/json")
			h.Header.Set("X-0G-Upstream", tc.upstream)
			if tc.name == "unfunded" {
				h.Header.Set("Authorization", localSession(t, "7c852118294e51e653712a81e05800f419141751be58f605c371e15141b007a6"))
			} else if tc.name != "unauthorized" {
				h.Header.Set("Authorization", localBearer(t))
			}
			r, err := client.Do(h)
			must(t, err)
			io.Copy(io.Discard, r.Body)
			r.Body.Close()
			if r.StatusCode < 400 || l.hits["alpha"].Load()-before != tc.attempts || l.hits["beta"].Load() != 0 || l.e.store.Stats().Active != 0 {
				t.Fatalf("unexpected status %d / alpha attempts %d", r.StatusCode, l.hits["alpha"].Load()-before)
			}
		})
	}
}

func TestLocalStreamEvidenceFailure(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("isolated Compose only")
	}
	l := newLab(t, true)
	must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
	t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
	l.mode.Store(14) // well-formed vendor reply, mismatched one-shot receipt
	const base = "http://localhost:3080/v1/proxy"
	req, err := http.NewRequest("POST", base+"/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"test"}]}`))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", localBearer(t))
	req.Header.Set("X-0G-Upstream", "alpha")
	client := http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	must(t, err)
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if l.hits["alpha"].Load() != 1 || !strings.Contains(string(data), "delta") || strings.Contains(string(data), "[DONE]") || strings.Contains(string(data), `"finish_reason":"stop"`) {
		t.Fatalf("expected incomplete stream, got %d (%d bytes)", resp.StatusCode, len(data))
	}
	if id := resp.Header.Get("ZG-Res-Key"); id != "" {
		proof, err := client.Get(base + "/signature/" + id)
		must(t, err)
		defer proof.Body.Close()
		if proof.StatusCode == 200 {
			t.Fatal("published rejected stream proof")
		}
	}
}

// Fetch the proof at the first finish_reason without waiting for EOF.
func TestLocalStreamPublished(t *testing.T) {
	if os.Getenv("TEETLS_P1") != "1" {
		t.Skip("isolated Compose only")
	}
	l := newLab(t, true)
	must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
	t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
	const base = "http://localhost:3080/v1/proxy"
	const raw = `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"test"}]}`
	req, err := http.NewRequest("POST", base+"/chat/completions", strings.NewReader(raw))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", localBearer(t))
	req.Header.Set("X-0G-Upstream", "alpha")
	client := http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	must(t, err)
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	var body strings.Builder
	var sig struct{ Text string }
	for {
		line, err := reader.ReadString('\n')
		body.WriteString(line)
		if strings.Contains(line, `"finish_reason":"stop"`) {
			proof, err := client.Get(base + "/signature/" + resp.Header.Get("ZG-Res-Key"))
			must(t, err)
			defer proof.Body.Close()
			if proof.StatusCode != 200 {
				t.Fatalf("proof not ready at finish_reason: %d", proof.StatusCode)
			}
			must(t, json.NewDecoder(proof.Body).Decode(&sig))
		}
		if err == io.EOF {
			break
		}
		must(t, err)
	}
	want := strings.Join([]string{digest([]byte(raw)), digest([]byte(body.String())), "centralized", "alpha", l.fp["alpha"]}, ":")
	if !strings.Contains(body.String(), "[DONE]") || sig.Text != want {
		t.Fatalf("stream proof %q, want %q, status %d", sig.Text, want, resp.StatusCode)
	}
}

func TestLocalMediaBilling(t *testing.T) {
	kind := os.Getenv("MEDIA_BILLING")
	if os.Getenv("TEETLS_P1") != "1" || (kind != "speech" && kind != "edit") {
		t.Skip("isolated media billing only")
	}
	l := newLab(t, true)
	must(t, os.Symlink(l.cfg.Socket, "/tmp/p1.sock"))
	t.Cleanup(func() { os.Remove("/tmp/p1.sock") })
	client := http.Client{Timeout: 20 * time.Second}
	for _, mode := range []int32{17, 18} {
		l.mode.Store(mode)
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		op := "/audio/transcriptions"
		if kind == "speech" {
			must(t, w.WriteField("model", "whisper-1"))
			must(t, w.WriteField("stream", "true"))
			f, err := w.CreateFormFile("file", "sample.wav")
			must(t, err)
			_, err = f.Write(wav())
			must(t, err)
		} else {
			op = "/images/edits"
			must(t, w.WriteField("model", "gpt-image-1"))
			must(t, w.WriteField("prompt", "test"))
			must(t, w.WriteField("n", "4"))
			f, err := w.CreateFormFile("image", "sample.png")
			must(t, err)
			_, err = f.Write([]byte("\x89PNG\r\n\x1a\nmock"))
			must(t, err)
		}
		must(t, w.Close())
		req, err := http.NewRequest("POST", "http://localhost:3080/v1/proxy"+op, &b)
		must(t, err)
		req.Header.Set("Authorization", localBearer(t))
		req.Header.Set("Content-Type", w.FormDataContentType())
		resp, err := client.Do(req)
		must(t, err)
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		must(t, err)
		if resp.StatusCode != 200 || resp.Header.Get("ZG-Res-Key") == "" || len(data) == 0 {
			t.Fatalf("media status %d %.150s", resp.StatusCode, data)
		}
		if kind == "edit" {
			break
		}
	}
}
