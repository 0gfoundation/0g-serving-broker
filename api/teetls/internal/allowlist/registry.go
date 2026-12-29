// Package allowlist reads the measured TeeTLS vendor registry at a finalized block.
package allowlist

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

type Config struct {
	ChainID        uint64
	Address        string
	RPCs           []string
	RefreshSeconds int
	MaxAgeSeconds  int
}

type Vendor struct{ Identity, Origin string }

// Stamp travels with exactly the grants checked in one finalized read.
type Stamp struct {
	Height    uint64    `json:"height"`
	BlockTime time.Time `json:"block_time"`
	ReadAt    time.Time `json:"read_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s Stamp) Fresh(now time.Time) bool {
	return s.Height != 0 && !s.BlockTime.IsZero() && !s.ReadAt.IsZero() &&
		!now.Before(s.ReadAt) && now.Before(s.ExpiresAt)
}

type Snapshot struct {
	Stamp
	Allowed map[string]bool
}

type Reader struct {
	cfg      Config
	channels []string
	data     string
	method   abi.Method
	client   *http.Client
}

// ErrBehind means a correct-chain RPC has not caught up to the last observed height.
var ErrBehind = errors.New("finalized height behind current registry")

func (c Config) Interval() time.Duration {
	if c.RefreshSeconds == 0 {
		return time.Minute
	}
	return time.Duration(c.RefreshSeconds) * time.Second
}

const rpcTimeout = 5 * time.Second

func (c Config) maxAge() time.Duration {
	if c.MaxAgeSeconds == 0 {
		return 5 * time.Minute
	}
	return time.Duration(c.MaxAgeSeconds) * time.Second
}

// Leave room for the next refresh, including a complete RPC failover.
// Otherwise a frozen primary could keep winning until the cache expires.
func (c Config) blockAgeLimit() time.Duration {
	return min(2*time.Minute, c.maxAge()-c.Interval()-time.Duration(len(c.RPCs))*rpcTimeout)
}

func (c Config) stamp(height, timestamp uint64, now time.Time) (Stamp, error) {
	if timestamp == 0 || timestamp > uint64(now.Unix()+30) {
		return Stamp{}, errors.New("invalid finalized block time")
	}
	block := time.Unix(int64(timestamp), 0).UTC()
	age := now.Sub(block)
	if age > c.blockAgeLimit() {
		return Stamp{}, errors.New("stale finalized block")
	}
	// A repeated read of a frozen block cannot push its deadline forward.
	// A slightly fast block clock cannot extend the local read lifetime.
	return Stamp{Height: height, BlockTime: block, ReadAt: now,
		ExpiresAt: now.Add(c.maxAge() - max(0, age))}, nil
}

func New(c Config, vendors map[string]Vendor) (*Reader, error) {
	if c.ChainID == 0 || !common.IsHexAddress(c.Address) || !strings.HasPrefix(c.Address, "0x") || common.HexToAddress(c.Address) == (common.Address{}) ||
		len(c.RPCs) == 0 || len(c.RPCs) > 4 || c.RefreshSeconds < 0 || c.RefreshSeconds > 240 {
		return nil, errors.New("invalid TeeTLS vendor registry configuration")
	}
	if c.MaxAgeSeconds < 0 || c.MaxAgeSeconds > 300 || c.blockAgeLimit() < 30*time.Second {
		return nil, errors.New("invalid registry MaxAgeSeconds: maximum 300s, allow refresh interval plus RPC timeouts and 30s block lag")
	}
	for _, endpoint := range c.RPCs {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
			return nil, errors.New("vendor registry requires fixed HTTPS RPC endpoints")
		}
	}
	spec, err := abi.JSON(strings.NewReader(`[
 {"type":"function","name":"vendorId","inputs":[{"type":"string"},{"type":"string"}],"outputs":[{"type":"bytes32"}]},
 {"type":"function","name":"isAllowedBatch","inputs":[{"type":"bytes32[]"}],"outputs":[{"type":"bool[]"}]}
 ]`))
	if err != nil {
		return nil, err
	}
	r := &Reader{cfg: c, method: spec.Methods["isAllowedBatch"], client: &http.Client{
		Transport:     &http.Transport{IdleConnTimeout: 90 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	ids := make([][32]byte, 0, len(vendors))
	for channel, v := range vendors {
		encoded, err := spec.Methods["vendorId"].Inputs.Pack(v.Identity, v.Origin)
		if err != nil {
			return nil, err
		}
		ids = append(ids, crypto.Keccak256Hash(encoded))
		r.channels = append(r.channels, channel)
	}
	data, err := spec.Pack("isAllowedBatch", ids)
	if err != nil {
		return nil, err
	}
	r.data = hexutil.Encode(data)
	return r, nil
}

// Read falls back only on failed reads. An explicit denial, including an
// entirely empty allowlist, is a complete answer.
func (r *Reader) Read(ctx context.Context, floor uint64) (Snapshot, error) {
	var last error
	var behind bool
	for i, endpoint := range r.cfg.RPCs {
		deadline, cancel := context.WithTimeout(ctx, rpcTimeout)
		s, err := r.read(deadline, endpoint, floor)
		cancel()
		if err == nil {
			return s, nil
		}
		// read returns only fixed errors. Never log URLs, credentials or RPC bodies.
		log.Printf("TeeTLS registry RPC rejected endpoint_index=%d error=%v", i, err)
		behind = behind || errors.Is(err, ErrBehind)
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	if behind {
		return Snapshot{}, ErrBehind
	}
	return Snapshot{}, fmt.Errorf("vendor registry unavailable: %w", last)
}

func (r *Reader) read(ctx context.Context, endpoint string, floor uint64) (Snapshot, error) {
	c, err := rpc.DialOptions(ctx, endpoint, rpc.WithHTTPClient(r.client))
	if err != nil {
		return Snapshot{}, errors.New("RPC connection failed")
	}
	defer c.Close()
	var chain hexutil.Uint64
	if c.CallContext(ctx, &chain, "eth_chainId") != nil || uint64(chain) != r.cfg.ChainID {
		return Snapshot{}, errors.New("chain ID unavailable or incorrect")
	}
	var block struct {
		Number    hexutil.Uint64
		Timestamp hexutil.Uint64
	}
	if c.CallContext(ctx, &block, "eth_getBlockByNumber", "finalized", false) != nil || block.Number == 0 {
		return Snapshot{}, errors.New("missing finalized block")
	}
	if _, err := r.cfg.stamp(uint64(block.Number), uint64(block.Timestamp), time.Now()); err != nil {
		return Snapshot{}, err
	}
	if uint64(block.Number) < floor {
		return Snapshot{}, ErrBehind
	}
	var result hexutil.Bytes
	call := map[string]string{"to": r.cfg.Address, "data": r.data}
	if c.CallContext(ctx, &result, "eth_call", call, block.Number.String()) != nil || len(result) != 64+32*len(r.channels) {
		return Snapshot{}, errors.New("invalid registry response")
	}
	// Validate the ABI array header before decoding RPC-controlled offsets.
	if common.BytesToHash(result[:32]) != common.BytesToHash([]byte{32}) || new(big.Int).SetBytes(result[32:64]).Cmp(big.NewInt(int64(len(r.channels)))) != 0 {
		return Snapshot{}, errors.New("invalid registry array")
	}
	out, err := r.method.Outputs.Unpack(result)
	if err != nil {
		return Snapshot{}, errors.New("invalid registry flags")
	}
	flags := out[0].([]bool)
	stamp, err := r.cfg.stamp(uint64(block.Number), uint64(block.Timestamp), time.Now())
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{Stamp: stamp, Allowed: make(map[string]bool)}
	for i, channel := range r.channels {
		s.Allowed[channel] = flags[i]
	}
	return s, nil
}
