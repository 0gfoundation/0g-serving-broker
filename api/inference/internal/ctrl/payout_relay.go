package ctrl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

// Voucher relay: the GPU's side of SPML payout, seen from the broker.
//
// A GPU node is an ordinary machine somewhere on the internet. It cannot reach
// the spml — the spml is a tapp CVM whose only published port serves the
// broker, and that is deliberate: every endpoint the spml exposes is one more
// thing that can be probed, and its voucher list names what every node has
// earned. So the node's single counterparty is the broker, which already dials
// the spml over pinned TLS for settlement and invoicing.
//
// The broker RELAYS, it does not issue. The voucher handed back is the spml's
// own EIP-712 signature, opaque to the broker and verified twice after it
// leaves here: by the node against its pinned --spml-signer, and by the
// contract against the on-chain spmlSigner at claim() time. A broker that
// tampered with a voucher would produce one that neither accepts. Nor does the
// broker submit the claim — the node still sends that transaction itself — so
// the money path stays between the node, the spml's signature, and the chain.
//
// What the relay must get right is therefore not integrity but ADDRESSING:
// hand each node its own voucher and nobody else's.

// voucherFetchMaxSkew bounds how long a signed fetch stays valid. Vouchers are
// cumulative and idempotent, so a replayed fetch tells the node that signed it
// nothing new; the window exists so a signature scraped off a node's disk or
// logs does not become a permanent read capability on its earnings.
const voucherFetchMaxSkew = 5 * time.Minute

// SpmlVoucherEntry is one node's row in the spml's voucher ledger, as
// relayed to that node. Voucher is passed through verbatim — re-encoding it
// here would risk changing bytes that the node and the contract check
// signatures over.
type SpmlVoucherEntry struct {
	NodeID     string          `json:"node_id"`
	Cumulative json.RawMessage `json:"cumulative,omitempty"`
	Epoch      json.RawMessage `json:"epoch,omitempty"`
	UpdatedAt  json.RawMessage `json:"updated_at,omitempty"`
	Voucher    json.RawMessage `json:"voucher"`
	Signer     string          `json:"signer,omitempty"`
	Contract   string          `json:"contract,omitempty"`
}

// spmlVouchersResponse mirrors the verifier's GET /v1/payout/vouchers
// (pipeline/verifier_node/serve_verifier.py, payout_vouchers()).
type spmlVouchersResponse struct {
	Signer   string                      `json:"signer"`
	Contract string                      `json:"contract"`
	Nodes    map[string]spmlVoucherState `json:"nodes"`
	// Next is set on a page that was cut short: the node id to pass back as
	// "after" for the following page.
	Next *string `json:"next"`
}

type spmlVoucherState struct {
	Cumulative json.RawMessage `json:"cumulative"`
	Epoch      json.RawMessage `json:"epoch"`
	UpdatedAt  json.RawMessage `json:"updated_at"`
	Voucher    json.RawMessage `json:"voucher"`
}

// ErrNoVoucher is returned when the spml holds no voucher for the caller.
// Kept distinct from a relay failure because it is the ordinary state of a
// node that has not been invoiced yet: the node should back off, not alarm.
var ErrNoVoucher = fmt.Errorf("no voucher for this node")

// SpmlPayoutEnabled reports whether the SPML payout integration is on, so the
// handler can 404 the relay route rather than proxy into a disabled feature.
func (c *Ctrl) SpmlPayoutEnabled() bool {
	return c.spmlPayoutEnabled && c.spmlVerifierURL != ""
}

// AuthenticateVoucherFetch recovers the GPU node's payout address from the
// headers of a voucher fetch. The recovered address IS the identity: whoever
// holds the payout key for address X may read X's voucher, and the broker
// needs no roster of node addresses to check that against.
//
// Fail closed on every branch — an unauthenticated fetch would publish every
// node's cumulative earnings to anyone who can reach the broker.
func (c *Ctrl) AuthenticateVoucherFetch(tsHeader, sigHex string) (common.Address, error) {
	var zero common.Address
	if tsHeader == "" || sigHex == "" {
		return zero, fmt.Errorf("missing %s/%s", constant.HeaderZGNodeTs, constant.HeaderZGNodeSig)
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(tsHeader), 10, 64)
	if err != nil {
		return zero, fmt.Errorf("bad %s: %w", constant.HeaderZGNodeTs, err)
	}
	// Skew is bounded in both directions: a far-future timestamp would
	// otherwise mint a signature that stays valid for as long as it claims.
	if skew := time.Since(time.Unix(ts, 0)); skew > voucherFetchMaxSkew || skew < -voucherFetchMaxSkew {
		return zero, fmt.Errorf("%s is %s off (max %s)",
			constant.HeaderZGNodeTs, skew.Round(time.Second), voucherFetchMaxSkew)
	}
	sig, err := hexutil.Decode(sigHex)
	if err != nil || len(sig) != 65 {
		return zero, fmt.Errorf("bad %s: want 65 bytes of hex", constant.HeaderZGNodeSig)
	}
	// go-ethereum's SigToPub wants the recovery id in {0,1}; EIP-191 signers
	// emit {27,28}. Same adjustment as verifySpmlVerdictSig.
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	pub, err := crypto.SigToPub(accounts.TextHash([]byte(voucherFetchPayload(c.ProviderAddress(), ts))), sig)
	if err != nil {
		return zero, fmt.Errorf("cannot recover signer: %w", err)
	}
	return crypto.PubkeyToAddress(*pub), nil
}

// voucherFetchPayload is the exact text a node signs. The provider address is
// in it so a signature made for one provider's broker cannot be replayed at
// another's by a node that serves several; lowercased because the two sides
// disagree on EIP-55 checksumming often enough to be worth not depending on.
// Must match pipeline/gpu_node/claim.py (_fetch_signature).
func voucherFetchPayload(provider string, ts int64) string {
	return constant.SpmlVoucherFetchDomain + "|" +
		strings.ToLower(provider) + "|" + strconv.FormatInt(ts, 10)
}

// RelaySpmlVoucher fetches the spml's voucher ledger over the same pinned
// TLS client the settlement and invoice paths use, and returns the single row
// whose voucher pays `node`.
//
// Selection is by the voucher's own "node" ADDRESS, never by a node id the
// caller supplies: the address is what the spml's signature commits to and
// what the contract pays, so matching on it is what makes mis-delivery
// impossible. A node id is just a label the spml's operator chose.
//
// The answer is remembered per payee for spmlVoucherRelayTTL, and callers
// asking for the same payee at once share one fetch: the route is public, the
// signature that opens it costs the caller nothing, and every miss is a signed
// fetch at a host only this broker can reach.
func (c *Ctrl) RelaySpmlVoucher(ctx context.Context, node common.Address) (*SpmlVoucherEntry, error) {
	if !c.SpmlPayoutEnabled() {
		return nil, fmt.Errorf("spml payout is not enabled on this broker")
	}
	s := c.spmlVoucherCache.slot(node)
	s.mu.Lock() // held across the fetch: whoever waits here reuses its answer
	defer s.mu.Unlock()
	if time.Now().Before(s.until) {
		return s.entry, s.err
	}
	entry, err := c.relaySpmlVoucher(ctx, node)
	switch {
	case err == nil || errors.Is(err, ErrNoVoucher):
		s.until = time.Now().Add(spmlVoucherRelayTTL)
	case ctx.Err() != nil:
		return nil, err // this caller went away; says nothing about the spml
	default:
		s.until = time.Now().Add(spmlVoucherRelayFailTTL)
	}
	s.entry, s.err = entry, err
	return entry, err
}

// A voucher is cumulative and changes once a settlement round, so half a
// minute of staleness costs a node nothing. A failure is remembered just long
// enough that a retry loop during a spml outage is not a fetch per call.
const (
	spmlVoucherRelayTTL     = 30 * time.Second
	spmlVoucherRelayFailTTL = 3 * time.Second
	spmlVoucherRelayMaxKeys = 4096
)

// spmlVoucherCache holds one slot per payee address — the address recovered
// from the caller's signature, so one caller is never served another's slot.
// The zero value is ready to use.
type spmlVoucherCache struct {
	mu    sync.Mutex
	slots map[common.Address]*spmlVoucherSlot
}

type spmlVoucherSlot struct {
	mu    sync.Mutex
	entry *SpmlVoucherEntry
	err   error
	until time.Time
}

func (vc *spmlVoucherCache) slot(node common.Address) *spmlVoucherSlot {
	vc.mu.Lock()
	defer vc.mu.Unlock()
	s := vc.slots[node]
	if s == nil {
		// ponytail: a full map is dropped whole, so a caller minting addresses
		// cannot grow it without bound; evict by expiry if real node counts
		// ever get near spmlVoucherRelayMaxKeys.
		if vc.slots == nil || len(vc.slots) >= spmlVoucherRelayMaxKeys {
			vc.slots = map[common.Address]*spmlVoucherSlot{}
		}
		s = &spmlVoucherSlot{}
		vc.slots[node] = s
	}
	return s
}

func (c *Ctrl) relaySpmlVoucher(ctx context.Context, node common.Address) (*SpmlVoucherEntry, error) {
	parsed, err := c.fetchSpmlVouchers(ctx, &node)
	if err != nil {
		return nil, err
	}

	for nodeID, state := range parsed.Nodes {
		payee, ok := voucherPayee(state.Voucher)
		if !ok {
			if len(state.Voucher) != 0 && string(state.Voucher) != "null" {
				c.logger.Warnf("Payout relay: spml voucher for node %q names no payee; skipped", nodeID)
			}
			continue
		}
		if payee != node {
			continue
		}
		return &SpmlVoucherEntry{
			NodeID:     nodeID,
			Cumulative: state.Cumulative,
			Epoch:      state.Epoch,
			UpdatedAt:  state.UpdatedAt,
			Voucher:    state.Voucher,
			Signer:     parsed.Signer,
			Contract:   parsed.Contract,
		}, nil
	}
	return nil, ErrNoVoucher
}

// voucherPayee is the address a relayed voucher pays, if it names a usable one.
func voucherPayee(voucher json.RawMessage) (common.Address, bool) {
	var v struct {
		Node string `json:"node"`
	}
	if len(voucher) == 0 || json.Unmarshal(voucher, &v) != nil || !common.IsHexAddress(v.Node) {
		return common.Address{}, false
	}
	return common.HexToAddress(v.Node), true
}

// spmlVouchersPageSize is how many rows of the spml's voucher list one
// request asks for. A row is well under 1 KiB, so a page stays far below the
// read limit however many nodes the ledger holds. A var so tests can shrink it.
var spmlVouchersPageSize = 500

// spmlVouchersMaxPages and spmlVouchersMaxBytes bound one read of the list,
// so a spml that keeps answering "there is more" cannot keep this process
// asking, or growing, without limit.
// ponytail: 64 MiB holds a ledger of roughly 100,000 nodes; past that the
// sweep needs to work a page at a time instead of merging the list.
const (
	spmlVouchersMaxPages = 2000
	spmlVouchersMaxBytes = 64 << 20
)

// fetchSpmlVouchers reads the spml's voucher ledger (GET /v1/payout/vouchers),
// signed as this broker: every row, or with payee set only the row(s) whose
// voucher pays that address. It reads in pages, so the size of one response
// does not grow with the ledger. A spml that predates paging ignores the
// query and answers with everything and no "next", which reads as one page.
func (c *Ctrl) fetchSpmlVouchers(ctx context.Context, payee *common.Address) (*spmlVouchersResponse, error) {
	all := &spmlVouchersResponse{}
	query := url.Values{"limit": {strconv.Itoa(spmlVouchersPageSize)}}
	if payee != nil {
		query.Set("payee", payee.Hex())
	}
	total := 0
	for page := 0; page < spmlVouchersMaxPages; page++ {
		parsed, size, err := c.fetchSpmlVoucherPage(ctx, query)
		if err != nil {
			return nil, err
		}
		if total += size; total > spmlVouchersMaxBytes {
			return nil, fmt.Errorf("spml voucher list is larger than %d bytes", spmlVouchersMaxBytes)
		}
		if page == 0 {
			all.Signer, all.Contract, all.Nodes = parsed.Signer, parsed.Contract, parsed.Nodes
		} else {
			for id, state := range parsed.Nodes {
				all.Nodes[id] = state
			}
		}
		if parsed.Next == nil {
			return all, nil
		}
		if page > 0 && *parsed.Next <= query.Get("after") {
			return nil, fmt.Errorf("spml voucher list did not advance past %q", query.Get("after"))
		}
		if all.Nodes == nil {
			all.Nodes = map[string]spmlVoucherState{}
		}
		query.Set("after", *parsed.Next)
	}
	return nil, fmt.Errorf("spml voucher list has more than %d pages", spmlVouchersMaxPages)
}

// fetchSpmlVoucherPage is one signed GET of the voucher list, and its size.
func (c *Ctrl) fetchSpmlVoucherPage(ctx context.Context, query url.Values) (*spmlVouchersResponse, int, error) {
	endpoint := c.spmlVerifierURL + constant.SpmlVouchersPath + "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	// Authenticated like the money POSTs: the spml's voucher ledger is a
	// per-node earnings report, and it answers only this broker. Fail closed —
	// an unsigned fetch is refused there anyway, and sending one would only
	// hide the real problem behind a 401.
	if err := c.signSpmlFetch(req); err != nil {
		return nil, 0, fmt.Errorf("refusing to send an unsigned voucher fetch: %w", err)
	}
	// spmlDo: the pinned client (a KMS-derived self-signed cert, no CA will
	// ever validate it) with redirects refused — a 30x would otherwise
	// forward the signed fetch headers to an unpinned host.
	resp, err := c.spmlDo(req)
	if err != nil {
		return nil, 0, fmt.Errorf("spml unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("%s -> %d: %s", endpoint, resp.StatusCode, raw)
	}
	var parsed spmlVouchersResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, 0, fmt.Errorf("cannot parse spml voucher list: %w", err)
	}
	return &parsed, len(raw), nil
}
