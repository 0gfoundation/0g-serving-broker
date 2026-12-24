package ctrl

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// spmlHooks is providerType spml's addition to the shared path: the spml verifier
// signs and audits each request, and settlement and payout follow its verdicts. See
// docs/design/spml-verification-settlement.md.
//
// A pointer because New builds it before the Ctrl it serves exists (the upstream client
// needs its TLS config first) and fills c in afterwards.
type spmlHooks struct {
	c   *Ctrl
	tls *tls.Config
}

func (h *spmlHooks) upstreamTLS() *tls.Config { return h.tls }

// beforeUpstream hands the verifier this request's settlement hash, so it can fold it
// into the signed verdict (single-use signature; see recordSpmlVerdict), and signs the
// body. Without the signature the verifier's /v1/chat/completions answers anyone who can
// reach the port. Fail closed: a request that cannot be signed is not sent, and the
// caller's SDK can try another provider.
func (h *spmlHooks) beforeUpstream(req *http.Request, body []byte, reqModel model.Request) error {
	if reqModel.RequestHash != "" {
		req.Header.Set(constant.HeaderZGRequestHash, reqModel.RequestHash)
	}
	if len(body) == 0 {
		return nil
	}
	if err := h.c.signSpmlBody(req, body); err != nil {
		return fmt.Errorf("refusing to send an unsigned inference request to the spml: %w", err)
	}
	return nil
}

func (h *spmlHooks) onChargedResponse(resp *http.Response, reqModel model.Request) {
	h.c.recordSpmlVerdict(resp, reqModel)
}

// settlementBlocked is Phase-2 gate 1: with the spml's attestation not current, its
// verdicts have no authority and money must not move on them. Every request row is
// kept; the round is retried once attestation recovers.
func (h *spmlHooks) settlementBlocked() (bool, string) {
	if h.c.spmlAttestor == nil {
		return false, ""
	}
	return h.c.spmlAttestor.blockSettlement()
}

// filterSettlement fetches the batch's final audit verdicts (resolving PENDING async
// audits): VOID and INVALID_SIG requests are deleted unsettled, a REJECT only when
// spml.rejectGatesSettlement is on, and pending audits are parked for a later round.
func (h *spmlHooks) filterSettlement(ctx context.Context, reqs []model.Request) []model.Request {
	return h.c.gateSettlementWithSpml(ctx, reqs)
}

// afterSettlement invoices the spml for signed PayoutVouchers over every cumulative it
// has not acknowledged yet — the ones this round's deletes just accrued
// (db.AccumulateAndDeleteRequests) and any left pending by an earlier failed invoice.
// Running on every round, not only on rounds that settled something, is what makes a
// failed invoice retry without waiting for new traffic. Never fails settlement.
func (h *spmlHooks) afterSettlement(ctx context.Context) {
	h.c.settleSpmlPayout(ctx)
}

// spmlPayoutOptions is what a settled-row delete needs to accrue payout, or nil when
// SPML payout is off.
func (c *Ctrl) spmlPayoutOptions() *db.SpmlPayoutOptions {
	if !c.spmlPayoutEnabled {
		return nil
	}
	return &db.SpmlPayoutOptions{CutBps: c.spmlVerifierCutBps, Logf: c.logger.Warnf}
}

// spmlSetup is what New parses out of cfg.Spml for a spml provider, before the Ctrl
// exists. Misconfiguration panics at boot: a gate that silently never engages is worse
// than none.
type spmlSetup struct {
	hooks        *spmlHooks
	verifierAddr *common.Address
	attestor     *spmlAttestor
}

func newSPMLSetup(cfg *config.Config, teeService *tee.TeeService, logger log.Logger) *spmlSetup {
	// Parse the Spml verifier's signing address up front: a malformed address
	// with verification "on" must fail loudly at boot, not silently downgrade
	// to trusting unauthenticated verdicts on the settlement path.
	var spmlVerifierAddr *common.Address
	if cfg.Spml.VerifierAddress != "" {
		if !common.IsHexAddress(cfg.Spml.VerifierAddress) {
			panic(fmt.Sprintf("spml.verifierAddress must be a 20-byte hex Ethereum address, got %q",
				cfg.Spml.VerifierAddress))
		}
		a := common.HexToAddress(cfg.Spml.VerifierAddress)
		spmlVerifierAddr = &a
	}
	if cfg.Spml.StrictVerdict && spmlVerifierAddr == nil {
		panic("spml.strictVerdict requires spml.verifierAddress to be set")
	}

	// Parse the verifier TLS key pin likewise up front: a malformed pin with
	// https configured must fail at boot, not on the first settlement.
	var spmlKeyPin []byte
	if cfg.Spml.VerifierKeyPin != "" {
		pin, err := hex.DecodeString(strings.TrimPrefix(cfg.Spml.VerifierKeyPin, "0x"))
		if err != nil || len(pin) != sha256.Size {
			panic(fmt.Sprintf("spml.verifierKeyPin must be 32 bytes of hex (sha256 of the verifier's SPKI), got %q",
				cfg.Spml.VerifierKeyPin))
		}
		spmlKeyPin = pin
	}

	// Phase-2 attestor (docs/spml-design.md §7). Misconfig
	// panics at boot: a gate that silently never engages is worse than none.
	var attestor *spmlAttestor
	if cfg.Spml.Attestation.Enabled {
		at := cfg.Spml.Attestation
		if at.OnFail == "" {
			at.OnFail = "block-settlement"
		}
		if at.OnFail != "block-settlement" && at.OnFail != "warn-only" {
			panic(fmt.Sprintf("spml.attestation.onFail must be block-settlement or warn-only, got %q", at.OnFail))
		}
		if len(at.RequireTcb) == 0 {
			at.RequireTcb = []string{"UpToDate"}
		}
		attestor = newSpmlAttestor(at, logger)
		{
			if at.AppID == "" || at.Registry == "" || at.RpcURL == "" ||
				at.Tappscan.URL == "" || at.Tappscan.PubkeyPin == "" || at.Expected.Image == "" {
				panic("spml.attestation needs appId, registry, rpcUrl, tappscan.url, tappscan.pubkeyPin and expected.image")
			}
			var sign func([]byte) ([]byte, error)
			if teeService != nil {
				sign = teeService.Sign
			}
			scan, err := newScanSource(at, cfg.Spml.VerifierURL, sign, logger)
			if err != nil {
				panic(err)
			}
			scan.verdictAddr = cfg.Spml.VerifierAddress
			attestor.scan = scan
		}
	}

	// The pin the TLS handshake checks: the freshest attested value when the
	// attestor has one, else the static config pin. Re-read per handshake.
	var getSpmlPin func() []byte
	if attestor != nil {
		static := spmlKeyPin
		getSpmlPin = func() []byte {
			if p := attestor.pinOrNil(); p != nil {
				return p
			}
			return static
		}
	} else if len(spmlKeyPin) > 0 {
		staticOnly := spmlKeyPin
		getSpmlPin = func() []byte { return staticOnly }
	}

	return &spmlSetup{
		hooks:        &spmlHooks{tls: pinnedTLSConfig(getSpmlPin)},
		verifierAddr: spmlVerifierAddr,
		attestor:     attestor,
	}
}

// apply fills the Ctrl's spml fields and starts the attestation loop. Called once,
// after the Ctrl is built.
func (s *spmlSetup) apply(p *Ctrl, cfg *config.Config, logger log.Logger) {
	s.hooks.c = p
	p.spmlVerdictFilter = true
	p.spmlAttestor = s.attestor
	p.spmlVerifierAddress = s.verifierAddr
	p.spmlStrictVerdict = cfg.Spml.StrictVerdict
	p.spmlRejectGates = cfg.Spml.RejectGatesSettlement
	p.spmlPendingMaxAge = time.Duration(cfg.Spml.PendingMaxAgeSeconds) * time.Second
	p.spmlVerifierURL = strings.TrimSuffix(cfg.Spml.VerifierURL, "/")
	p.spmlCheckWaitMs = cfg.Spml.SettlementCheckWaitMs
	p.spmlPayoutEnabled = cfg.Spml.Payout.Enabled
	p.spmlVerifierCutBps = cfg.Spml.Payout.VerifierCutBps

	if attestor := s.attestor; attestor != nil {
		if attestor.scan != nil {
			attestor.scan.provider = p.ProviderAddress()
		}
		go attestor.run(context.Background())
		logger.Infof("Spml attestation loop ON: app=%s interval=%s maxAge=%s onFail=%s",
			cfg.Spml.Attestation.AppID, cfg.Spml.Attestation.IntervalOrDefault(),
			cfg.Spml.Attestation.MaxAge(), cfg.Spml.Attestation.OnFail)
	}
}

// recordSpmlVerdict persists the Spml/LDD audit verdict from the verifier's
// ZG-Verdict response header onto the request row. With a non-blocking
// verifier this is PENDING (audit queued) or UNVERIFIED (sampled out), both
// signed; the final PASS/REJECT/VOID is fetched by the settlement gate from
// the verifier's /v1/settlement/check (see gateSettlementWithSpml), which is
// what decides whether each request settles. Whatever verdict the header
// carries is recorded as it is, so a signed final one — VOID included, though
// the verifier only reaches it after the headers have gone — is acted on at
// the gate just the same. No-op when the integration is disabled, for
// whitelisted (unbilled) traffic, or when the upstream set no verdict header
// (fail-open).
//
// The verdict is a settlement input, so when spml.verifierAddress is
// configured it is only acted on if the verifier's secp256k1 signature
// (ZG-Verdict-Sig) verifies over the verdict + this request's hash — an
// unauthenticated plaintext header must not decide who gets paid. The hash
// (sent upstream as ZG-Request-Hash) makes each signature single-use, so a
// PASS captured from one response can't be replayed onto another. In strict
// mode a missing/unverifiable verdict is recorded as INVALID_SIG (always
// excluded from settlement: the row is deleted unsettled); otherwise it is
// ignored (fail-open).
func (c *Ctrl) recordSpmlVerdict(resp *http.Response, reqModel model.Request) {
	if !c.spmlVerdictFilter || reqModel.IsWhitelisted {
		return
	}
	verdict := resp.Header.Get(constant.HeaderZGVerdict)

	// Node attribution (ZG-Node): which GPU served this request. Recorded
	// unauthenticated — the spml independently re-checks attribution against
	// its own ledger before signing any voucher (design §4 step 11), so a
	// wrong node here can shift nothing.
	if node := resp.Header.Get(constant.HeaderZGNode); node != "" {
		if err := c.db.UpdateRequestNode(reqModel.RequestHash, node); err != nil {
			c.logger.Warnf("Spml: failed to record node %q for request %s: %v", node, reqModel.RequestHash, err)
		}
	}

	if c.spmlVerifierAddress != nil {
		sig := resp.Header.Get(constant.HeaderZGVerdictSig)
		if verdict == "" || !verifySpmlVerdictSig(*c.spmlVerifierAddress, verdict, reqModel.RequestHash, sig) {
			if !c.spmlStrictVerdict {
				if verdict != "" {
					c.logger.Warnf("Spml: dropping unauthenticated verdict %q for request %s (bad/missing %s)",
						verdict, reqModel.RequestHash, constant.HeaderZGVerdictSig)
				}
				return
			}
			c.logger.Warnf("Spml: verdict %q for request %s failed signature verification; recording %s",
				verdict, reqModel.RequestHash, constant.SpmlVerdictInvalidSig)
			verdict = constant.SpmlVerdictInvalidSig
		}
	}

	if verdict == "" {
		return
	}
	if err := c.db.UpdateRequestVerdict(reqModel.RequestHash, verdict); err != nil {
		c.logger.Warnf("Spml: failed to record verdict %q for request %s: %v", verdict, reqModel.RequestHash, err)
	}
}

// verifySpmlVerdictSig recovers the signer of the verifier's secp256k1
// EIP-191 signature over the domain-separated verdict payload and checks it
// against the pinned verifier address (the same recovery on-chain ecrecover
// performs). Pure so it can be unit-tested without a Ctrl. Payload layout must
// match the verifier's signer (pipeline/verifier_node/serve_verifier.py in
// 0g-spml):
//
//	"spml-verdict-v1|" + verdict + "|" + requestHash
func verifySpmlVerdictSig(signer common.Address, verdict, requestHash, sigHex string) bool {
	if sigHex == "" {
		return false
	}
	sig, err := hexutil.Decode(sigHex)
	if err != nil || len(sig) != 65 {
		return false
	}
	// go-ethereum's SigToPub wants the recovery id in {0,1}; EIP-191 signers
	// emit {27,28}.
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	payload := constant.SpmlVerdictDomain + "|" + verdict + "|" + requestHash
	pub, err := crypto.SigToPub(accounts.TextHash([]byte(payload)), sig)
	if err != nil {
		return false
	}
	return crypto.PubkeyToAddress(*pub) == signer
}
