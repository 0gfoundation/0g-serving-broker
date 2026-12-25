package ctrl

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
)

// outageRig is an attestor whose three sources are local servers: tappscan
// (the fixture record, rewritten to the live key and the current time), the
// registry RPC, and the spml's own TLS port.
type outageRig struct {
	a            *spmlAttestor
	cfg          config.SpmlAttestation
	spmlURL      string
	record       map[string]any
	tappscanDown bool
	registryDown bool
	nodes        []string
	signer       string // what the spml reports at /v1/attestation
	identityDown bool
}

func certSPKI(c *x509.Certificate) [32]byte { return sha256.Sum256(c.RawSubjectPublicKeyInfo) }

func newOutageRig(t *testing.T) *outageRig {
	t.Helper()
	r := &outageRig{nodes: []string{fxSigner}, signer: fxVerdict}

	spml := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if r.identityDown {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"signer":%q}`, r.signer)
	}))
	t.Cleanup(spml.Close)

	_, r.record = loadScanFixture(t)
	st := currentStatus(r.record)
	st["checked_at"] = time.Now().Unix()
	spki := certSPKI(spml.Certificate())
	st["attested"].(map[string]any)["tls_public_key"] = "0x" + hex.EncodeToString(spki[:])

	tappscan := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if r.tappscanDown {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(r.record)
	}))
	t.Cleanup(tappscan.Close)

	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.registryDown {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		var call struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(req.Body).Decode(&call)
		out := fmt.Sprintf("0x%064x%064x", 32, len(r.nodes))
		for _, n := range r.nodes {
			out += strings.Repeat("0", 24) + strings.TrimPrefix(n, "0x")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%q}`, call.ID, out)
	}))
	t.Cleanup(rpc.Close)

	var cfg config.SpmlAttestation
	cfg.AppID = "spml-verifier"
	cfg.RpcURL = rpc.URL
	cfg.Registry = "0x" + strings.Repeat("44", 20)
	cfg.OnFail = "block-settlement"
	cfg.MaxAgeSeconds = 3600
	cfg.RequireTcb = []string{"UpToDate"}
	cfg.Expected.Image, cfg.Expected.Uki = fxImage, fxUki
	cfg.Tappscan.URL = tappscan.URL
	cfg.Tappscan.MaxAgeSeconds = 21600
	pin := certSPKI(tappscan.Certificate())
	cfg.Tappscan.PubkeyPin = "0x" + hex.EncodeToString(pin[:])
	scan, err := newScanSource(cfg, spml.URL, nil, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	scan.verdictAddr = fxVerdict
	r.cfg, r.spmlURL = cfg, spml.URL
	r.a = newSpmlAttestor(cfg, testLogger())
	r.a.scan = scan
	return r
}

func (r *outageRig) poll(t *testing.T) (blocked bool, why string) {
	t.Helper()
	r.a.verifyOnce(context.Background())
	return r.a.blockSettlement()
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// A tappscan outage alone keeps the last verification for its MaxAge. What the
// broker reads for itself is still held against the last verified record, so a
// mismatch seen during the outage ends it at once.
func TestTappscanOutageDoesNotHideALiveMismatch(t *testing.T) {
	for name, tc := range map[string]struct {
		during  func(*testing.T, *outageRig)
		blocked bool
		why     string
	}{
		"outage alone":                   {func(*testing.T, *outageRig) {}, false, ""},
		"registry down too":              {func(_ *testing.T, r *outageRig) { r.registryDown = true }, false, ""},
		"identity read down too":         {func(_ *testing.T, r *outageRig) { r.identityDown = true }, false, ""},
		"changed signer, same TLS key":   {func(_ *testing.T, r *outageRig) { r.signer = "0x" + strings.Repeat("11", 20) }, true, "verdict_key"},
		"no signer reported":             {func(_ *testing.T, r *outageRig) { r.signer = "" }, true, "verdict_key"},
		"changed signer, registry down":  {func(_ *testing.T, r *outageRig) { r.signer, r.registryDown = "0x"+strings.Repeat("11", 20), true }, true, "verdict_key"},
		"another node on chain":          {func(_ *testing.T, r *outageRig) { r.nodes = []string{"0x" + strings.Repeat("33", 20)} }, true, "chain_signer"},
		"node removed from the registry": {func(_ *testing.T, r *outageRig) { r.nodes = nil }, true, "chain_signer"},
		"another TLS key": {func(t *testing.T, r *outageRig) {
			other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"signer":%q}`, fxVerdict)
			}))
			other.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
			other.StartTLS()
			t.Cleanup(other.Close)
			r.a.scan.verifierHost = strings.TrimPrefix(other.URL, "https://")
		}, true, "tls_key"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newOutageRig(t)
			if blocked, why := r.poll(t); blocked {
				t.Fatalf("healthy poll: blocked: %s", why)
			}
			pin := string(r.a.pinOrNil())

			r.tappscanDown = true
			if blocked, why := r.poll(t); blocked {
				t.Fatalf("outage alone: blocked: %s", why)
			}
			tc.during(t, r)
			blocked, why := r.poll(t)
			if blocked != tc.blocked || !strings.Contains(why, tc.why) {
				t.Fatalf("blocked = %v (%s), want %v naming %q", blocked, why, tc.blocked, tc.why)
			}
			if r.a.current().ok {
				t.Fatal("a poll without the record must not be reported as a pass")
			}
			if got := r.a.pinOrNil(); tc.blocked && got != nil || !tc.blocked && string(got) != pin {
				t.Fatalf("pin = %x with blocked = %v", got, blocked)
			}
		})
	}
}

// The mismatch is remembered: reads that recover while tappscan is still down
// do not bring the dropped verification back, the next full pass does.
func TestLiveMismatchDuringOutageHoldsUntilTheNextFullPass(t *testing.T) {
	r := newOutageRig(t)
	r.poll(t)
	r.tappscanDown, r.signer = true, "0x"+strings.Repeat("11", 20)
	if blocked, _ := r.poll(t); !blocked {
		t.Fatal("changed signer during the outage: must block")
	}
	r.signer = fxVerdict
	if blocked, _ := r.poll(t); !blocked {
		t.Fatal("still no record: must stay blocked")
	}
	r.tappscanDown = false
	if blocked, why := r.poll(t); blocked {
		t.Fatalf("full pass: blocked: %s", why)
	}
}

// The last record was fresh when it passed. Crossing tappscan.maxAgeSeconds
// during an outage is the clock moving, not a mismatch: MaxAge bounds it.
func TestTappscanOutageOutlivesTheRecordsOwnAge(t *testing.T) {
	r := newOutageRig(t)
	currentStatus(r.record)["checked_at"] = time.Now().Add(-6*time.Hour + 2*time.Second).Unix()
	if blocked, why := r.poll(t); blocked {
		t.Fatalf("record just inside its age: blocked: %s", why)
	}
	time.Sleep(3 * time.Second)
	r.tappscanDown = true
	if blocked, why := r.poll(t); blocked {
		t.Fatalf("outage past the record's age but within MaxAge: blocked: %s", why)
	}
}

// Two nodes, or none, is an answer from the registry, not a failed read.
func TestRegistryNodeCountIsObserved(t *testing.T) {
	for _, nodes := range [][]string{nil, {fxSigner, "0x" + strings.Repeat("33", 20)}} {
		r := newOutageRig(t)
		r.poll(t)
		r.nodes = nodes
		if blocked, _ := r.poll(t); !blocked {
			t.Errorf("%d nodes listed: must block at once", len(nodes))
		}
	}
}

// The text chainSigner returns for a wrong node count must match no signer,
// not even a record that spells it out: tappscan cannot fake this check.
func TestRegistryNodeCountCannotBeEchoedByTheRecord(t *testing.T) {
	for _, nodes := range [][]string{nil, {fxSigner, "0x" + strings.Repeat("33", 20)}} {
		r := newOutageRig(t)
		r.nodes = nodes
		echo, err := r.a.scan.chainSigner(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		st := currentStatus(r.record)
		st["signer"], st["attested"].(map[string]any)["attested_signer"] = echo, echo
		if blocked, why := r.poll(t); !blocked || !strings.Contains(why, "chain_signer") {
			t.Errorf("%d nodes, record signer %q: blocked = %v (%s)", len(nodes), echo, blocked, why)
		}
	}
}
