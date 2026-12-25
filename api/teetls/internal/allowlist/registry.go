// Package allowlist reads the measured TeeTLS vendor registry at a finalized block.
package allowlist

import (
	"context"
	"errors"
	"fmt"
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
}

type Vendor struct{ Identity, Origin string }

type Snapshot struct {
	Height  uint64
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

func New(c Config, vendors map[string]Vendor) (*Reader, error) {
	if c.ChainID == 0 || !common.IsHexAddress(c.Address) || !strings.HasPrefix(c.Address, "0x") || common.HexToAddress(c.Address) == (common.Address{}) ||
		len(c.RPCs) == 0 || len(c.RPCs) > 4 || c.RefreshSeconds < 0 || c.RefreshSeconds > 240 {
		return nil, errors.New("invalid TeeTLS vendor registry configuration")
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
	for _, endpoint := range r.cfg.RPCs {
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		s, err := r.read(deadline, endpoint, floor)
		cancel()
		if err == nil {
			return s, nil
		}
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
	if block.Timestamp == 0 || uint64(block.Timestamp) > uint64(time.Now().Unix()+30) {
		return Snapshot{}, errors.New("invalid finalized block time")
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
	s := Snapshot{Height: uint64(block.Number), Allowed: make(map[string]bool)}
	for i, channel := range r.channels {
		s.Allowed[channel] = flags[i]
	}
	return s, nil
}
