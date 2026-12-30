package ctrl

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/proof"
	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
	"github.com/gin-gonic/gin"
)

// CtxKeyE2EEContentProof holds the *contentProof of a sealed request that asked
// for a content signature (0g-pc SPEC §8.3). Absent on every other request.
const CtxKeyE2EEContentProof = "e2eeContentProof"

// contentSignatureExpiration is how long a signature is kept that carries a content
// proof or the reason for having none. The gateway reads a signature seconds after the response; a person who
// asked for a content proof fetches it when they get round to checking it.
const contentSignatureExpiration = 24 * time.Hour

// errNoContentHash stands in for the canonicalizer's error, which quotes the content
// it stopped at. The reply it ends up in is read by the router, and that content was
// sealed to hide it from the router; the log must not hold it either.
var errNoContentHash = errors.New("the JSON has no canonical form (RFC 8785): " +
	"a repeated member name, a number out of range, or nesting too deep")

// contentProof is the content signature of one request, from the request that
// asked for it to the text to sign.
type contentProof struct {
	salt    string
	reqHash [32]byte
	// text is what to sign, once the response is complete and could be hashed.
	// While it is empty, reason is why there is nothing to sign (proof.ContentProof…).
	text, reason string
}

// takeContentProof takes `_proof` out of an opened request and hashes the rest,
// which at this point is still what the person sent. It returns nil when the
// request did not ask for a content signature. Call it after `_bind` is taken out
// and before anything else changes the request.
//
// A request that asks an enclave that does not offer content signatures is
// refused: answering without one would break the promise made to the sender. What
// is offered is what the quote lists, so the two cannot differ.
func (c *Ctrl) takeContentProof(profile wire.Profile, opened wire.Request) (*contentProof, wire.Request, error) {
	salt, forward, err := wire.TakeContentProof(profile, opened)
	if err != nil || salt == "" {
		return nil, forward, err
	}
	if !slices.Contains(c.teeService.E2EEFeatures, wire.FeatureContentProof) {
		return nil, nil, fmt.Errorf("this provider does not sign content: its quote does not list %q in e2ee_features", wire.FeatureContentProof)
	}
	reqHash, err := proof.ContentRequestHash(salt, forward)
	if err != nil {
		return nil, nil, errNoContentHash
	}
	return &contentProof{salt: salt, reqHash: reqHash, reason: proof.ContentProofIncomplete}, forward, nil
}

// e2eeContentProof returns the content signature the current request asked for,
// or nil.
func e2eeContentProof(ctx *gin.Context) *contentProof {
	v, _ := ctx.Get(CtxKeyE2EEContentProof)
	p, _ := v.(*contentProof)
	return p
}

// complete sets the text to sign, given the hash of the complete response or the error
// that there is none. The error is not passed on, since it quotes the content.
func (p *contentProof) complete(respHash [32]byte, err error) {
	if err != nil {
		p.reason = proof.ContentProofNotCanonical
		return
	}
	p.text = proof.SignedTextContent(p.reqHash, respHash)
}
