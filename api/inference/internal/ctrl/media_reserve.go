package ctrl

import (
	"hash/fnv"
	"strings"
	"sync"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/gin-gonic/gin"
)

// The Shell owns one queue and one business database per instance. Serialize
// sync and async admission for the same wallet only through the ledger insert.
// A fixed number of stripes bounds memory regardless of the number of users.
type mediaAdmissions [256]sync.Mutex

func (a *mediaAdmissions) lock(wallet string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(wallet)))
	mu := &a[h.Sum32()%uint32(len(a))]
	mu.Lock()
	return mu.Unlock
}

// MediaReserve freezes the vendor price used for both admission and delivery.
// An empty price leaves the standard admission path untouched.
func (c *Ctrl) MediaReserve(ctx *gin.Context, req model.Request) (price, hold string, err error) {
	if c.upstream() == nil {
		return "", "", nil
	}
	if req.ServiceName == "video-generation" {
		return ctx.GetString(videoAdmissionPrice), ctx.GetString(CtxKeyVideoReserveFee), nil
	}
	if req.ServiceName != "text-to-image" && req.ServiceName != "image-editing" {
		return "", "", nil
	}
	prices, err := c.GetBillingPrices(ctx)
	if err != nil {
		return "", "", err
	}
	_, hold, err = asyncFeesAtPrice(req, req.ServiceName, prices.OutputPrice)
	return prices.OutputPrice, hold, err
}

func (c *Ctrl) LockMediaAdmission(wallet string) func() {
	return c.hooks.(routedHooks).admissions.lock(wallet)
}

func (c *Ctrl) ReleaseImageReserve(hash string) {
	if err := c.db.ReleaseImageReserve(hash); err != nil {
		c.logger.Errorf("release pending image reserve %s: %v", hash, err)
	}
}

// Commit the delivered count after signing and before exposing the response.
// On failure the caller's deferred release only touches a zero-count row.
func (c *Ctrl) commitRoutedImage(ctx *gin.Context, req model.Request, price, key string, count int64) error {
	if c.upstream() == nil || req.IsWhitelisted {
		return nil
	}
	req.OutputCount = count
	output, total, err := asyncFeesAtPrice(req, req.ServiceName, price)
	if err == nil {
		err = c.db.UpdateRequestFeesAndCount(req.RequestHash, output, total, count)
	}
	if err != nil {
		c.svcCache.Delete(c.chatCacheKey(key))
		ctx.Writer.Header().Del("ZG-Res-Key")
		c.handleBrokerError(ctx, errors.Internal(err), "commit image charge")
	}
	return err
}

const videoAdmissionPrice = "routed.video.price"
const videoAdmissionTier = "routed.video.tier"
const videoRegistered = "routed.video.registered"

// Release an unused hold only. Registered video tasks and durable pending
// registrations retain it until the poll worker settles or fails the job.
func (c *Ctrl) FinishMediaAdmission(ctx *gin.Context, req model.Request) {
	if req.ServiceName != "video-generation" {
		c.ReleaseImageReserve(req.RequestHash)
		return
	}
	if ctx.GetBool(videoRegistered) || ctx.GetBool("videoRegistrationPending") {
		return
	}
	if err := c.db.ReleaseUnregisteredVideo(req.RequestHash); err != nil {
		c.logger.Errorf("release video reserve %s: %v", req.RequestHash, err)
	}
}
