package ctrl

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/config"
)

// scanSource is the tappscan-backed attestation source
// (spml repo docs/spml-design.md §7.3, chosen 2026-09-09). Instead of exec'ing
// tapp-cli against the shared attestation service's policy library — a piece
// of runtime state that was overwritten under us — the broker reads tappscan's
// record for the spml app, checks it against two things tappscan cannot fake
// (the signer the TappRegistry lists, and the TLS key the spml actually serves
// on its public port), and signs the whole statement with the TEE key so a
// client can carry it away and verify it against getService(provider).teeSigner.
//
// It produces the same attestedSpml snapshot the gates already consume, so
// settlement and invoicing do not know which source is behind them.
type scanSource struct {
	cfg          config.SpmlAttestation
	provider     string // our provider address, echoed into the statement
	verifierHost string // host:port of the spml's https endpoint (live SPKI probe)
	verdictAddr  string // spml.verifierAddress: what the spml must report as its own on that key
	scanPin      []byte
	client       *http.Client
	sign         func(hash []byte) ([]byte, error) // personal_sign by the TEE key; nil = unsigned
	logger       log.Logger

	mu   sync.Mutex
	last *scanEval
	// lastGood is the last evaluation that passed. While tappscan cannot be
	// fetched, what the broker reads for itself is held against its record.
	// Only the poll loop touches it.
	lastGood *scanEval
}

// scanChecks is the check table of the design's §2, in that order. Every field
// is reported, so a reader sees which one is speaking rather than a bare "ok".
type scanChecks struct {
	Pin         bool `json:"pin"`          // tappscan's TLS key matched tappscan.pubkeyPin
	Record      bool `json:"record"`       // one current signer, attested present, no error
	ChainSigner bool `json:"chain_signer"` // record signer == TappRegistry.getNodeList(app)
	SignerBound bool `json:"signer_bound"` // quote attests that same signer
	Image       bool `json:"image"`        // matched reference file == expected.image
	Uki         bool `json:"uki"`          // expected.uki is among the measured uki entries (true when not configured)
	Replay      bool `json:"replay"`       // eventlog replay reproduces the RTMRs
	Tcb         bool `json:"tcb"`          // tcb_status in requireTcb
	Clean       bool `json:"clean"`        // no note, every advisory in allowAdvisories
	TlsKey      bool `json:"tls_key"`      // attested tls key == what the spml serves right now
	VerdictKey  bool `json:"verdict_key"`  // the spml, on that tls key, reports spml.verifierAddress as its signer (true when not configured)
	Fresh       bool `json:"fresh"`        // record's checked_at within tappscan.maxAgeSeconds
}

// scanFacts are the values the broker fetched on its own, so a reader can
// re-check them without taking tappscan's word.
type scanFacts struct {
	ChainSigner   string `json:"chain_signer"`
	LiveTLS       string `json:"live_tls_pubkey_sha256"`
	LiveVerdict   string `json:"live_verdict_address,omitempty"`
	ExpectedImage string `json:"expected_image"`
	ExpectedUki   string `json:"expected_uki,omitempty"`
}

type scanEval struct {
	observedAt time.Time
	raw        []byte
	recordSha  string
	checkedAt  int64
	signer     string
	tlsKey     string // attested tls pubkey, 0x-hex; the pin when ok
	image      string
	uki        string
	checks     scanChecks
	facts      scanFacts
	ok         bool
	detail     string
}

// scanInputs is everything evaluateScanRecord needs besides the record, so the
// evaluation is a pure function and the fixtures can drive it.
type scanInputs struct {
	now             time.Time
	pinOK           bool // the fetch completed through the pinned transport
	chainSigner     string
	chainErr        error
	liveTLS         string
	liveErr         error
	liveVerdict     string // the spml's own signer address, read on the connection liveTLS was seen on
	verdictErr      error
	expectedVerdict string
	expectedImage   string
	expectedUki     string
	requireTcb      []string
	allowAdvisories []string
	maxRecordAge    time.Duration
}

// scanRecord is the subset of tappscan's /api/apps/<id> we read. Unknown
// fields are ignored; the raw bytes travel separately.
type scanRecord struct {
	Now     int64 `json:"now"`
	Signers []struct {
		Current bool   `json:"current"`
		Signer  string `json:"signer"`
		Status  *struct {
			Signer        string          `json:"signer"`
			CheckedAt     int64           `json:"checked_at"`
			Error         json.RawMessage `json:"error"`
			VerifierFault bool            `json:"verifier_fault"`
			Attested      *struct {
				AttestedSigner  string              `json:"attested_signer"`
				SignerOK        bool                `json:"signer_ok"`
				Image           string              `json:"image"`
				RuntimeReplayOK bool                `json:"runtime_replay_ok"`
				TcbStatus       string              `json:"tcb_status"`
				Note            string              `json:"note"`
				Advisories      []json.RawMessage   `json:"advisories"`
				TlsPublicKey    string              `json:"tls_public_key"`
				Measured        map[string][]string `json:"measured"`
			} `json:"attested"`
		} `json:"status"`
	} `json:"signers"`
}

func newScanSource(cfg config.SpmlAttestation, verifierURL string, sign func([]byte) ([]byte, error), logger log.Logger) (*scanSource, error) {
	pin, err := hex.DecodeString(strings.TrimPrefix(cfg.Tappscan.PubkeyPin, "0x"))
	if err != nil || len(pin) != sha256.Size {
		return nil, fmt.Errorf("spml.attestation.tappscan.pubkeyPin must be 32 bytes of hex (sha256 of tappscan's SPKI), got %q", cfg.Tappscan.PubkeyPin)
	}
	u, err := url.Parse(verifierURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("spml.verifierUrl %q: cannot take a host for the live TLS probe", verifierURL)
	}
	// The pin only guards a TLS handshake: a plain http:// URL would fetch the record
	// unpinned and every check below would run on whatever answered.
	if su, err := url.Parse(cfg.Tappscan.URL); err != nil || su.Scheme != "https" || su.Host == "" {
		return nil, fmt.Errorf("spml.attestation.tappscan.url %q must be an https URL", cfg.Tappscan.URL)
	}
	host := u.Host
	if u.Port() == "" {
		host += ":443"
	}
	s := &scanSource{cfg: cfg, verifierHost: host, scanPin: pin, sign: sign, logger: logger}
	s.client = &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: pinnedTLSConfig(func() []byte { return s.scanPin })},
		// A redirect could leave the pinned host (or the https scheme); the record
		// lives at one URL, so there is nothing legitimate to follow.
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("tappscan redirected to %s; refusing to follow", req.URL)
		},
	}
	return s, nil
}

func (s *scanSource) recordURL() string {
	return strings.TrimSuffix(s.cfg.Tappscan.URL, "/") + "/api/apps/" + url.PathEscape(s.cfg.AppID)
}

func (s *scanSource) fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.recordURL(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tappscan answered %d", resp.StatusCode)
	}
	return body, nil
}

var tappRegistryABI = mustABI(`[{"name":"getNodeList","type":"function","stateMutability":"view",
	"inputs":[{"name":"appId","type":"string"}],"outputs":[{"name":"","type":"address[]"}]}]`)

func mustABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic(err)
	}
	return a
}

// chainSigner reads the app's current node list off the TappRegistry. Exactly
// one node is accepted: with several, one bad quote could hide behind a good one.
// Any other count is an answer, not a failed read, so it is returned as a value
// that matches no signer rather than as an error (see couldNotObserve).
func (s *scanSource) chainSigner(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cl, err := ethclient.DialContext(cctx, s.cfg.RpcURL)
	if err != nil {
		return "", fmt.Errorf("rpc: %w", err)
	}
	defer cl.Close()
	data, err := tappRegistryABI.Pack("getNodeList", s.cfg.AppID)
	if err != nil {
		return "", err
	}
	to := common.HexToAddress(s.cfg.Registry)
	out, err := cl.CallContract(cctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return "", fmt.Errorf("getNodeList: %w", err)
	}
	vals, err := tappRegistryABI.Unpack("getNodeList", out)
	if err != nil {
		return "", fmt.Errorf("getNodeList decode: %w", err)
	}
	nodes, _ := vals[0].([]common.Address)
	if len(nodes) != 1 {
		return fmt.Sprintf("%d nodes listed, exactly 1 accepted", len(nodes)), nil
	}
	return strings.ToLower(nodes[0].Hex()), nil
}

// liveIdentity asks the spml's public port for /v1/attestation (a fixed
// answer: /health relays what every GPU node reports, which a node could use
// to make it fail) and returns sha256 of
// the leaf SubjectPublicKeyInfo it was served on and the verdict_address the
// answer names. No verification here on purpose: this observes what is
// served; the comparisons happen in the evaluation. Both values come from one
// connection, which is what lets the evaluation say "the holder of the
// attested TLS key reports this signer". tlsErr: no handshake; verdictErr: a
// handshake, but no readable answer.
func liveIdentity(ctx context.Context, host string) (spki, verdict string, tlsErr, verdictErr error) {
	// The handshake callback can still be running when a timed-out Do returns.
	var seen atomic.Pointer[string]
	defer func() {
		if p := seen.Load(); p != nil {
			spki = *p
		}
		if spki == "" && tlsErr == nil {
			tlsErr = verdictErr
		}
	}()
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec // observation only, compared against the attested key by the caller
				VerifyConnection: func(cs tls.ConnectionState) error {
					if len(cs.PeerCertificates) == 0 {
						return errors.New("peer presented no certificate")
					}
					sum := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
					v := "0x" + hex.EncodeToString(sum[:])
					seen.Store(&v)
					return nil
				},
			},
		},
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("spml redirected to %s; refusing to follow", req.URL)
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/v1/attestation", nil)
	if err != nil {
		return "", "", err, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", nil, err
	}
	defer resp.Body.Close()
	var body struct {
		VerdictAddress string `json:"signer"`
	}
	if resp.StatusCode != http.StatusOK {
		return spki, "", nil, fmt.Errorf("/v1/attestation answered %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return spki, "", nil, err
	}
	return spki, body.VerdictAddress, nil, nil
}

func eqHex(a, b string) bool {
	a = strings.TrimPrefix(strings.ToLower(a), "0x")
	b = strings.TrimPrefix(strings.ToLower(b), "0x")
	return a != "" && a == b
}

// evaluateScanRecord runs the check table over one record. Pure: every
// external observation arrives in scanInputs.
func evaluateScanRecord(raw []byte, in scanInputs) scanEval {
	ev := scanEval{observedAt: in.now, raw: raw,
		facts: scanFacts{ChainSigner: in.chainSigner, LiveTLS: in.liveTLS, LiveVerdict: in.liveVerdict,
			ExpectedImage: in.expectedImage, ExpectedUki: in.expectedUki}}
	// The statement is public and signed: an upstream error can name the RPC
	// URL or the verifier's address, so it says only that the read failed.
	// verifyOnce logs the error itself.
	if in.chainErr != nil {
		ev.facts.ChainSigner = "error: registry read failed"
	}
	if in.liveErr != nil {
		ev.facts.LiveTLS = "error: live TLS probe failed"
	}
	var failed []string
	fail := func(label, why string) { failed = append(failed, label+": "+why) }

	ev.checks.Pin = in.pinOK
	if !in.pinOK {
		fail("pin", "record not fetched through the pinned transport")
	}
	if len(raw) > 0 {
		sum := sha256.Sum256(raw)
		ev.recordSha = "0x" + hex.EncodeToString(sum[:])
	}

	var rec scanRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		fail("record", "not a tappscan record: "+err.Error())
		ev.detail = strings.Join(failed, "; ")
		return ev
	}
	var cur []int
	for i, sg := range rec.Signers {
		if sg.Current {
			cur = append(cur, i)
		}
	}
	if len(cur) != 1 {
		fail("record", fmt.Sprintf("%d current signers, need exactly 1", len(cur)))
		ev.detail = strings.Join(failed, "; ")
		return ev
	}
	S := rec.Signers[cur[0]]
	st := S.Status
	if st == nil || st.Attested == nil {
		fail("record", "no attested status for the current signer (never attested, unreachable, or verifier fault)")
		ev.detail = strings.Join(failed, "; ")
		return ev
	}
	a := st.Attested
	ev.signer = strings.ToLower(st.Signer)
	ev.checkedAt = st.CheckedAt
	ev.tlsKey = strings.ToLower(a.TlsPublicKey)
	ev.image = a.Image
	// The event log measures more than one "uki"-typed component (the boot
	// stub is one of them and is identical across image versions), and where
	// the image's own UKI lands in that list moved between v0.7.0 (last) and
	// v0.8.0 (first). tappscan matches the reference against any entry; so do
	// we. ev.uki is the entry that matched, or the whole list when none did.
	measuredUki := a.Measured["uki"]
	ukiMatched := false
	for _, u := range measuredUki {
		if in.expectedUki != "" && eqHex(u, in.expectedUki) {
			ev.uki, ukiMatched = strings.ToLower(u), true
			break
		}
	}
	if !ukiMatched {
		ev.uki = strings.ToLower(strings.Join(measuredUki, ","))
	}

	errNull := len(st.Error) == 0 || string(st.Error) == "null"
	ev.checks.Record = errNull && !st.VerifierFault
	if !ev.checks.Record {
		fail("record", fmt.Sprintf("error=%s verifier_fault=%v", string(st.Error), st.VerifierFault))
	}
	// chainSigner names a wrong node count in words; only an address can match,
	// or a record could echo those words as its signer.
	ev.checks.ChainSigner = in.chainErr == nil && common.IsHexAddress(in.chainSigner) && eqHex(st.Signer, in.chainSigner)
	if !ev.checks.ChainSigner {
		fail("chain_signer", fmt.Sprintf("record %s vs chain %s", st.Signer, ev.facts.ChainSigner))
	}
	ev.checks.SignerBound = a.SignerOK && eqHex(a.AttestedSigner, st.Signer)
	if !ev.checks.SignerBound {
		fail("signer_bound", fmt.Sprintf("signer_ok=%v attested_signer=%s", a.SignerOK, a.AttestedSigner))
	}
	ev.checks.Image = in.expectedImage != "" && a.Image == in.expectedImage
	if !ev.checks.Image {
		fail("image", fmt.Sprintf("record %q vs expected %q", a.Image, in.expectedImage))
	}
	ev.checks.Uki = in.expectedUki == "" || ukiMatched
	if !ev.checks.Uki {
		fail("uki", fmt.Sprintf("measured %s vs expected %s", ev.uki, in.expectedUki))
	}
	ev.checks.Replay = a.RuntimeReplayOK
	if !ev.checks.Replay {
		fail("replay", "runtime_replay_ok=false")
	}
	for _, want := range in.requireTcb {
		if a.TcbStatus == want {
			ev.checks.Tcb = true
		}
	}
	if !ev.checks.Tcb {
		fail("tcb", fmt.Sprintf("tcb_status=%s not in %v", a.TcbStatus, in.requireTcb))
	}
	var unlisted []string
	for _, raw := range a.Advisories {
		id := string(raw) // a non-string entry stays raw JSON and never matches
		_ = json.Unmarshal(raw, &id)
		if !slices.Contains(in.allowAdvisories, id) {
			unlisted = append(unlisted, id)
		}
	}
	ev.checks.Clean = a.Note == "" && len(unlisted) == 0
	if !ev.checks.Clean {
		fail("clean", fmt.Sprintf("note=%q unlisted advisories=%v", a.Note, unlisted))
	}
	ev.checks.TlsKey = in.liveErr == nil && eqHex(a.TlsPublicKey, in.liveTLS)
	if !ev.checks.TlsKey {
		fail("tls_key", fmt.Sprintf("attested %s vs live %s", a.TlsPublicKey, ev.facts.LiveTLS))
	}
	// The address is only worth something read from the attested key.
	ev.checks.VerdictKey = in.expectedVerdict == "" ||
		(ev.checks.TlsKey && in.verdictErr == nil && eqHex(in.liveVerdict, in.expectedVerdict))
	if !ev.checks.VerdictKey {
		got := in.liveVerdict
		if in.verdictErr != nil {
			got = "error: read failed"
		}
		fail("verdict_key", fmt.Sprintf("spml.verifierAddress %s vs reported %q", in.expectedVerdict, got))
	}
	age := in.now.Sub(time.Unix(st.CheckedAt, 0))
	ev.checks.Fresh = st.CheckedAt > 0 && age >= -5*time.Minute && age <= in.maxRecordAge
	if !ev.checks.Fresh {
		fail("fresh", fmt.Sprintf("checked_at %d is %s old, limit %s", st.CheckedAt, age.Round(time.Minute), in.maxRecordAge))
	}
	ev.ok = len(failed) == 0
	if ev.ok {
		ev.detail = fmt.Sprintf("tappscan record of %s verified at %s", time.Unix(st.CheckedAt, 0).UTC().Format(time.RFC3339), in.now.UTC().Format(time.RFC3339))
	} else {
		ev.detail = strings.Join(failed, "; ")
	}
	return ev
}

// verifyOnce is the loop body: fetch, observe, evaluate, remember.
func (s *scanSource) verifyOnce(ctx context.Context) attestedSpml {
	now := time.Now()
	raw, ferr := s.fetch(ctx)
	in := scanInputs{now: now, pinOK: ferr == nil,
		expectedImage: s.cfg.Expected.Image, expectedUki: s.cfg.Expected.Uki,
		requireTcb: s.cfg.RequireTcb, allowAdvisories: s.cfg.AllowAdvisories, maxRecordAge: s.cfg.TappscanMaxAge()}
	in.chainSigner, in.chainErr = s.chainSigner(ctx)
	in.expectedVerdict = s.verdictAddr
	in.liveTLS, in.liveVerdict, in.liveErr, in.verdictErr = liveIdentity(ctx, s.verifierHost)
	if s.verdictAddr == "" {
		in.verdictErr = nil
	}
	ev := evaluateScanRecord(raw, in)
	// What could not be observed is kept out of the public statement
	// (evaluateScanRecord) and logged here in full.
	unobserved, mismatch := couldNotObserve(raw, in, ferr, s.lastGood)
	if ferr != nil {
		ev.detail = "tappscan fetch failed; " + ev.detail
		if mismatch != "" {
			ev.detail += "; against the last verified record: " + mismatch
		}
	}
	if (unobserved || ferr != nil) && s.logger != nil {
		s.logger.Warnf("Spml attestation: poll could not observe everything: tappscan fetch: %v; registry read: %v; live TLS probe: %v; verdict address read: %v",
			ferr, in.chainErr, in.liveErr, in.verdictErr)
	}
	s.mu.Lock()
	s.last = &ev
	s.mu.Unlock()
	var pin []byte
	if ev.ok {
		s.lastGood = &ev
		pin, _ = hex.DecodeString(strings.TrimPrefix(ev.tlsKey, "0x"))
	}
	return attestedSpml{pin: pin, checkedAt: now, ok: ev.ok, detail: ev.detail, unobserved: unobserved}
}

// couldNotObserve reports whether failed reads are all that is wrong with
// this poll. Only then may the last good verification be carried forward: a
// read that failed next to a check that did observe a mismatch (another TLS
// key, another image, another signer) must drop it at once, or a host could
// buy itself the max age by failing one probe. Each failed read is replaced by
// the value that would pass and the record is evaluated again. A record that
// could not be fetched is replaced by the last one that passed, as of the
// moment it passed: that it aged since is not a mismatch, the max age bounds
// it. mismatch names what was observed when the answer is no.
func couldNotObserve(raw []byte, in scanInputs, ferr error, lastGood *scanEval) (unobserved bool, mismatch string) {
	if ferr != nil {
		if lastGood == nil {
			return true, "" // nothing to hold the reads against, nor to carry forward
		}
		raw, in.pinOK, in.now = lastGood.raw, true, lastGood.observedAt
	} else if in.chainErr == nil && in.liveErr == nil && in.verdictErr == nil {
		return false, "" // everything was read: the poll's own result stands
	}
	rec := evaluateScanRecord(raw, in)
	if in.chainErr != nil {
		in.chainErr, in.chainSigner = nil, rec.signer
	}
	if in.liveErr != nil {
		in.liveErr, in.liveTLS = nil, rec.tlsKey
	}
	if in.verdictErr != nil {
		in.verdictErr, in.liveVerdict = nil, in.expectedVerdict
	}
	ev := evaluateScanRecord(raw, in)
	if ev.ok {
		return true, ""
	}
	return false, ev.detail
}

// scanStatement is the signed document served by /v1/attestation/spml/scan.
// Field order is the wire order; the signature covers the marshalled bytes.
type scanStatement struct {
	V          int    `json:"v"`
	AppID      string `json:"app_id"`
	Provider   string `json:"provider"`
	ObservedAt int64  `json:"observed_at"`
	Nonce      string `json:"nonce,omitempty"`
	Scan       struct {
		URL          string `json:"url"`
		TlsPubkey    string `json:"tls_pubkey_sha256"`
		RecordSha256 string `json:"record_sha256"`
		Record       string `json:"record"`
		CheckedAt    int64  `json:"checked_at"`
	} `json:"scan"`
	Checks scanChecks `json:"checks"`
	OK     bool       `json:"ok"`
	Detail string     `json:"detail"`
	Facts  scanFacts  `json:"facts"`
	Gate   struct {
		OnFail          string `json:"on_fail"`
		GatesSettlement bool   `json:"gates_settlement"`
		MaxAgeSeconds   int    `json:"max_age_seconds"`
	} `json:"gate"`
}

var (
	ErrScanNotReady = errors.New("tappscan attestation has not run yet")
	ErrScanBadNonce = errors.New("nonce must be hex, at most 32 bytes")
)

// statement builds and signs the current statement. With a nonce it is built
// and signed per call, which proves the signature is of this moment; the
// evaluation inside is still the loop's latest, dated by observed_at.
func (s *scanSource) statement(nonce string, gatesSettlement bool) ([]byte, []byte, error) {
	if nonce != "" {
		n, err := hex.DecodeString(strings.TrimPrefix(nonce, "0x"))
		if err != nil || len(n) == 0 || len(n) > 32 {
			return nil, nil, ErrScanBadNonce
		}
		nonce = "0x" + hex.EncodeToString(n)
	}
	s.mu.Lock()
	ev := s.last
	s.mu.Unlock()
	if ev == nil {
		return nil, nil, ErrScanNotReady
	}
	st := scanStatement{V: 1, AppID: s.cfg.AppID, Provider: s.provider,
		ObservedAt: ev.observedAt.Unix(), Nonce: nonce,
		Checks: ev.checks, OK: ev.ok, Detail: ev.detail, Facts: ev.facts}
	st.Scan.URL = s.recordURL()
	st.Scan.TlsPubkey = "0x" + hex.EncodeToString(s.scanPin)
	st.Scan.RecordSha256 = ev.recordSha
	st.Scan.Record = string(ev.raw)
	st.Scan.CheckedAt = ev.checkedAt
	st.Gate.OnFail = s.cfg.OnFail
	st.Gate.GatesSettlement = gatesSettlement
	st.Gate.MaxAgeSeconds = int(s.cfg.MaxAge() / time.Second)
	body, err := json.Marshal(st)
	if err != nil {
		return nil, nil, err
	}
	if s.sign == nil {
		return body, nil, nil
	}
	sig, err := s.sign(crypto.Keccak256(body))
	if err != nil {
		return nil, nil, fmt.Errorf("sign statement: %w", err)
	}
	return body, sig, nil
}

// SpmlScanStatement serves /v1/attestation/spml/scan: the broker's own
// tappscan-backed check, signed by the TEE key. ErrScanNotReady before the
// first loop run; an error wrapping errNoScanSource when the source is not
// configured.
func (c *Ctrl) SpmlScanStatement(nonce string) ([]byte, []byte, error) {
	if c.spmlAttestor == nil || c.spmlAttestor.scan == nil {
		return nil, nil, errNoScanSource
	}
	blocked, _ := c.spmlAttestor.blockSettlement()
	return c.spmlAttestor.scan.statement(nonce, blocked)
}

// SpmlScanEnabled reports whether the tappscan source is the active one, so
// the relay endpoint can point at /scan.
func (c *Ctrl) SpmlScanEnabled() bool {
	return c.spmlAttestor != nil && c.spmlAttestor.scan != nil
}

var errNoScanSource = errors.New("attestation source is not tappscan")
