package ctrl

import (
	"context"
	"crypto/tls"
	"net/http"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

// providerHooks is what a provider type adds to the request and settlement path every
// type shares. The shared path calls these unconditionally, so a type's extra behaviour
// lives behind one value chosen at startup instead of a type test at each call site.
// A type that adds nothing uses noHooks.
type providerHooks interface {
	// upstreamTLS is the TLS config for the shared upstream client, or nil for Go's
	// default certificate validation. Read once, when the client is built.
	upstreamTLS() *tls.Config
	// beforeUpstream runs on every proxied request, after its body has been read and
	// before it is sent. An error refuses the request: nothing is forwarded.
	beforeUpstream(req *http.Request, body []byte, reqModel model.Request) error
	// onChargedResponse runs once per billed upstream response, streamed or not,
	// before its body is read.
	onChargedResponse(resp *http.Response, reqModel model.Request)
	// settlementBlocked, when true, skips a whole settlement round before anything is
	// listed, pruned, signed or deleted; the next round tries again.
	settlementBlocked() (blocked bool, why string)
	// filterSettlement may drop requests from a round, or hold them back for a later
	// one, before they are batched for signing.
	filterSettlement(ctx context.Context, reqs []model.Request) []model.Request
	// afterSettlement sees a round's outcomes before the settled rows are deleted.
	afterSettlement(ctx context.Context, outcomes []*SettlementOutcome)
}

type noHooks struct{}

func (noHooks) upstreamTLS() *tls.Config                                              { return nil }
func (noHooks) beforeUpstream(*http.Request, []byte, model.Request) error             { return nil }
func (noHooks) onChargedResponse(*http.Response, model.Request)                       {}
func (noHooks) settlementBlocked() (bool, string)                                     { return false, "" }
func (noHooks) afterSettlement(context.Context, []*SettlementOutcome)                 {}
func (noHooks) filterSettlement(_ context.Context, r []model.Request) []model.Request { return r }

// providerHooks returns the hooks NewCtrl chose, or noHooks for a Ctrl built without
// them (tests construct Ctrl literals).
func (c *Ctrl) providerHooks() providerHooks {
	if c.hooks == nil {
		return noHooks{}
	}
	return c.hooks
}

// Upstream supplies the optional routed transport for centralized providers.
// Video evidence is acknowledged only after the winning worker signs the result.
type Upstream interface {
	Forward(*http.Request, string, string, func(string)) (*http.Response, error)
	AllowsOperation(serviceType, path string) bool
	RouteVideoRead(req *http.Request, identity, id string) error
	VideoEvidence(identity, id, model, requestHash string, request, reply []byte) (fingerprint string, ack func() error, err error)
	RecoverVideo(ctx context.Context, retry func(string) error, warn func(string, ...interface{}))
}

// Promote the existing hooks so request and settlement behavior is preserved.
// No other provider type needs to implement the optional transport.
type routedHooks struct {
	providerHooks
	Upstream
	proofs     *proofSlots
	admissions *mediaAdmissions
}

// SetUpstream is called once during startup, before starting any workers.
func (c *Ctrl) SetUpstream(u Upstream) {
	if !c.Service.IsCentralized() || u == nil || c.upstream() != nil {
		panic("invalid upstream adapter installation")
	}
	limit := 65536
	if cfg, ok := u.(interface{ NativeProofLimit() int }); ok && cfg.NativeProofLimit() > 0 {
		limit = cfg.NativeProofLimit()
	}
	c.hooks = routedHooks{c.providerHooks(), u, &proofSlots{limit: limit, pending: make(map[string]bool)}, new(mediaAdmissions)}
}

func (c *Ctrl) upstream() Upstream {
	// Return the concrete transport so optional capabilities (such as
	// durable registration recovery) survive the providerHooks wrapper.
	routed, _ := c.hooks.(routedHooks)
	return routed.Upstream
}

func (c *Ctrl) AllowsOperation(serviceType, path string) bool {
	u := c.upstream()
	return u == nil || u.AllowsOperation(serviceType, path)
}

func (c *Ctrl) sendUpstream(req *http.Request, identity, model string, publish func(string)) (*http.Response, error) {
	if u := c.upstream(); u != nil {
		return u.Forward(req, identity, model, publish)
	}
	return c.httpClient.Do(req)
}

// Existing providers sign the upstream envelope. A routed image proof binds
// the client-visible result, including any successful b64 to URL rewrite.
func (c *Ctrl) imageProofBody(original, visible []byte) []byte {
	if c.upstream() != nil {
		return visible
	}
	return original
}
