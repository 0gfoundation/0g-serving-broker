package teetls

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	pccrypto "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

var errStaleKey = errors.New("recipient key rotated")
var errInvalidFrame = errors.New("invalid encrypted exchange")

func makeProof(t *tee.TeeService, req, res, vendor, fp, sealed string) ([]byte, error) {
	_, ok := tee.NormalizeCertFingerprint(fp)
	if !ok {
		return nil, errors.New("invalid fingerprint")
	}
	sign := func(text string) (map[string]any, error) {
		sig, err := t.SignHash(accounts.TextHash([]byte(text)))
		if err != nil || len(sig) != 65 {
			return nil, errors.New("signing failed")
		}
		if sig[64] < 2 {
			sig[64] += 27
		}
		return map[string]any{"text": text, "signature": hexutil.Encode(sig), "signing_address": t.Address.Hex(), "signing_algo": "ecdsa"}, nil
	}
	if sealed != "" {
		fields := strings.Split(sealed, ":")
		if len(fields) != 3 {
			return nil, errInvalidFrame
		}
		req, res = fields[1], fields[2]
	}
	// TLS evidence stays inside the CVM. Bind the public vendor to both
	// hashes without coupling the external proof to certificate rotation.
	if vendor == "" || strings.ContainsAny(vendor, ": \t\r\n") {
		return nil, errors.New("invalid proof vendor")
	}
	route, err := sign("zg-sig-v1/teetls-route:" + req + ":" + res + ":" + vendor)
	if err != nil {
		return nil, err
	}
	route["provider_identity"] = vendor
	route["provider_type"] = "centralized"
	if sealed == "" {
		return json.Marshal(route)
	}
	main, err := sign(sealed)
	if err != nil {
		return nil, err
	}
	main["routing_proof"] = route
	return json.Marshal(main)
}

type sealedRoutePolicy struct {
	Vendor string   `json:"vendor"`
	Pins   []string `json:"pins,omitempty"`
}

type sealedTurn struct {
	route   *sealedRoutePolicy
	profile wire.Profile
	request [32]byte
	reply   *wire.ResponseSealer
	pub     pccrypto.PublicKey
	bind    []byte
}

func (l *Line) openTurn(op string, raw []byte, async bool) ([]byte, string, *sealedTurn, error) {
	const ct = "application/json"
	var env wire.Request
	if json.Unmarshal(raw, &env) != nil || env == nil {
		return nil, ct, nil, errInvalidFrame
	}
	if _, sealed := env["_e2ee"]; !sealed {
		return raw, ct, nil, nil
	}
	s := &sealedTurn{}
	switch op {
	case "/chat/completions":
		s.profile = wire.ProfileChat
	case "/messages":
		s.profile = wire.ProfileAnthropic
	case "/images/generations":
		s.profile = wire.ProfileImage
		if async {
			s.profile = wire.ProfileAsyncImage
		}
	case "/decisions":
		s.profile = wire.ProfileDecisions
	case "/embeddings":
		s.profile = wire.ProfileEmbedding
	case "/audio/transcriptions":
		s.profile = wire.ProfileSpeech
	default:
		return nil, ct, nil, errInvalidFrame
	}
	e, err := env.E2EE()
	if err != nil || !strings.EqualFold(e.SignerAddr, l.signer.Address.Hex()) {
		return nil, ct, nil, errInvalidFrame
	}
	if e.KeyID != base64.RawURLEncoding.EncodeToString(l.signer.KeyID) {
		return nil, ct, nil, errStaleKey
	}
	s.pub, err = base64.RawURLEncoding.DecodeString(e.ClientEphPub)
	if err != nil || len(s.pub) != 32 {
		return nil, ct, nil, errInvalidFrame
	}
	if _, err = wire.NewResponseSealer(s.pub); err != nil {
		return nil, ct, nil, err
	}
	s.request, err = proof.FrameBindingHash(env)
	if err != nil {
		return nil, ct, nil, err
	}
	opened, err := wire.OpenRequestFor(s.profile, l.signer.EncPrivateKey, env)
	if err != nil {
		return nil, ct, nil, err
	}
	// The router may rewrite the clear model alias. Only the encrypted
	// vendor identifies the Gateway's intended destination. Consume this
	// metadata before constructing any upstream payload, including multipart.
	const field = "_teetls_route"
	if raw, ok := opened[field]; ok {
		var policy sealedRoutePolicy
		if !slices.Contains(e.SealedFields, field) || json.Unmarshal(raw, &policy) != nil || policy.Vendor == "" || (async && len(policy.Pins) == 0) {
			return nil, ct, nil, errInvalidFrame
		}
		s.route = &policy
		delete(opened, field)
	} else if !async {
		return nil, ct, nil, errInvalidFrame
	}
	// A line makes no content signature (0g-pc SPEC §8.3) and its quote does not
	// offer one: a line serves several models and the signed text names none. A
	// request asking for one is refused. Left in, `_proof` would reach the vendor.
	if salt, _, err := wire.TakeContentProof(s.profile, opened); err != nil || salt != "" {
		return nil, ct, nil, errInvalidFrame
	}
	if async {
		s.bind, opened, err = wire.TakeAsyncBind(opened)
	} else {
		s.bind, opened, err = wire.TakeResponseBind(s.profile, opened)
		if err == nil {
			if len(s.bind) > 0 {
				s.reply, err = wire.NewBoundResponseSealerFor(s.profile, s.pub, s.bind, "model", "x_0g_trace")
			} else {
				s.reply, err = wire.NewResponseSealerFor(s.profile, s.pub, "model", "x_0g_trace")
			}
		}
	}
	if err != nil {
		return nil, ct, nil, err
	}
	if s.profile == wire.ProfileSpeech {
		b, typ, e := materializeSpeechRequest(opened)
		return b, typ, s, e
	}
	data, err := json.Marshal(opened)
	return data, ct, s, err
}

func (s *sealedTurn) frame(data []byte, final bool) (wire.Response, error) {
	var obj wire.Response
	if json.Unmarshal(data, &obj) != nil || obj == nil || obj["_e2ee"] != nil || obj["error"] != nil && string(obj["error"]) != "null" {
		return nil, errInvalidFrame
	}
	if s.profile == wire.ProfileImage {
		count, err := deliveredImages(data)
		if err != nil {
			return nil, err
		}
		usage := map[string]json.RawMessage{}
		if raw := obj["usage"]; raw != nil && string(raw) != "null" {
			if json.Unmarshal(raw, &usage) != nil || usage == nil {
				return nil, errInvalidFrame
			}
		}
		usage["output_images"], _ = json.Marshal(count)
		obj["usage"], err = json.Marshal(usage)
		if err != nil {
			return nil, err
		}
	}
	fields, err := wire.ResponseSealedFieldsForFrame(s.profile, obj)
	if err != nil {
		return nil, err
	}
	for _, field := range []string{"choices", "data"} {
		if slices.Contains(fields, field) && obj[field] == nil {
			obj[field] = json.RawMessage("[]")
		}
	}
	return s.reply.SealFrame(obj, fields, final)
}

func (s *sealedTurn) single(data []byte) ([]byte, string, error) {
	frame, err := s.frame(data, true)
	if err != nil {
		return nil, "", err
	}
	return s.encodeFinal(frame)
}

func (s *sealedTurn) encodeFinal(frame wire.Response) ([]byte, string, error) {
	h, err := proof.FrameBindingHash(frame)
	if err != nil {
		return nil, "", err
	}
	b, err := json.Marshal(frame)
	return b, proof.SignedTextE2EEFromHashes(s.request, h), err
}

type publisher func(sum, text string) error

func (l *Line) sendStream(w http.ResponseWriter, resp *http.Response, s *sealedTurn, publish publisher) {
	body, ok := resp.Body.(*verifiedBody)
	if !ok {
		w.WriteHeader(502)
		return
	}
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if s != nil {
		if err := s.stream(body, w, flush, publish); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	body.beforeRelease = func(sum string) error { return publish(sum, "") }
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, e := w.Write(buf[:n]); e != nil {
				return
			}
			flush()
		}
		if err != nil {
			if err != io.EOF {
				_, _ = io.WriteString(w, "\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"stream_unverified\"}}\n\n")
			}
			return
		}
	}
}

// Hold one frame until verifiedBody has consumed the egress receipt. A
// truncated upstream must never result in an authenticated final frame.
func (s *sealedTurn) stream(body io.Reader, w io.Writer, flush func(), publish publisher) error {
	binder := proof.NewStreamBinderFromReqHash(s.request)
	var pending []byte
	emit := func(final bool) error {
		frame, err := s.frame(pending, final)
		if err != nil {
			return err
		}
		if err = binder.AddFrame(frame); err != nil {
			return err
		}
		b, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		if final {
			text, err := binder.Text()
			if err != nil {
				return err
			}
			if err = publish("", text); err != nil {
				return err
			}
		}
		if _, err = w.Write(append(append([]byte("data: "), b...), '\n', '\n')); err != nil {
			return err
		}
		flush()
		return nil
	}
	scan := bufio.NewScanner(body)
	scan.Buffer(nil, maxSSELine+1)
	done := false
	for scan.Scan() {
		value, ok := bytes.CutPrefix(scan.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		value = bytes.TrimSpace(value)
		if bytes.Equal(value, []byte("[DONE]")) {
			done = true
			continue
		}
		if done || !json.Valid(value) {
			return errInvalidFrame
		}
		if pending != nil {
			if err := emit(false); err != nil {
				return err
			}
		}
		pending = bytes.Clone(value)
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if pending == nil {
		return errInvalidFrame
	}
	if err := emit(true); err != nil {
		return err
	}
	if done {
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		return err
	}
	return nil
}
