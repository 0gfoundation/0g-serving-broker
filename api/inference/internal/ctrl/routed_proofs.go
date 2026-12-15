package ctrl

import (
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/0glabs/0g-serving-broker/common/errors"
)

// Each routed instance owns its own signature cache. Keep reservations out of
// the readable cache until a complete proof is ready. Video terminal proofs
// replace the create-time entry, or reacquire capacity after expiry/restart.
type proofSlots struct {
	mu        sync.Mutex
	limit     int
	pending   map[string]bool
	nextSweep time.Time
}

const reservedProofKey = "broker.reservedProofKey"

func responseKey(ctx *gin.Context) string {
	if key := ctx.GetString(reservedProofKey); key != "" {
		return key
	}
	return uuid.NewString()
}

// Caller holds slots.mu. Limit expired-entry sweeps even under overload.
func (c *Ctrl) proofSpace(slots *proofSlots) bool {
	if c.svcCache.ItemCount()+len(slots.pending) < slots.limit {
		return true
	}
	if now := time.Now(); !now.Before(slots.nextSweep) {
		c.svcCache.DeleteExpired()
		slots.nextSweep = now.Add(time.Second)
	}
	return c.svcCache.ItemCount()+len(slots.pending) < slots.limit
}

func (c *Ctrl) reserveProof() (string, error) {
	slots := c.hooks.(routedHooks).proofs
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if !c.proofSpace(slots) {
		return "", errors.NewServiceUnavailable("signature cache full")
	}
	id := uuid.NewString()
	slots.pending[c.chatCacheKey(id)] = true
	return id, nil
}

func (c *Ctrl) releaseProof(id string) {
	slots := c.hooks.(routedHooks).proofs
	slots.mu.Lock()
	defer slots.mu.Unlock()
	delete(slots.pending, c.chatCacheKey(id))
}

func (c *Ctrl) cacheProof(key string, sig ChatSignature) error {
	ttl := c.chatCacheExpiration
	if routed, ok := c.hooks.(routedHooks); ok {
		if ttl <= 0 {
			ttl = 20 * time.Minute
		}
		slots := routed.proofs
		slots.mu.Lock()
		defer slots.mu.Unlock()
		if !slots.pending[key] {
			if _, found := c.svcCache.Get(key); !found && !c.proofSpace(slots) {
				return errors.NewServiceUnavailable("signature cache full")
			}
		}
		delete(slots.pending, key)
	}
	c.svcCache.Set(key, sig, ttl)
	return nil
}

func (c *Ctrl) proofFailure(ctx *gin.Context, err error) error {
	ctx.Writer.Header().Del("ZG-Res-Key")
	c.handleBrokerError(ctx, errors.Internal(err), "publish routing proof")
	return err
}

// Multi-model admission already validates the exact model and vendor pair.
// A single-model route must also honor an explicit vendor selection.
func (c *Ctrl) validateRoutedIdentity(ctx *gin.Context) error {
	if c.upstream() == nil || ctx == nil || ctx.Request == nil {
		return nil
	}
	if len(ctx.Request.Header.Values("X-0G-Upstream")) > 1 {
		return errors.NewBadRequest("ambiguous upstream identity")
	}
	if id := UpstreamIdentity(ctx); id != "" && !c.Service.HasMultiModelPricing() && id != c.Service.ProviderIdentity {
		return errors.NewBadRequest("unsupported upstream identity")
	}
	return nil
}

func receivedUpstreamResponse(err error) bool {
	var received interface{ UpstreamResponseReceived() bool }
	return errors.As(err, &received) && received.UpstreamResponseReceived()
}
