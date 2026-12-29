package ctrl

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/patrickmn/go-cache"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/contract"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// SetTeeServiceForTest injects a TeeService so tests in other packages (e.g. the
// proxy) can exercise the E2EE unseal path, which reads the unexported field.
func (c *Ctrl) SetTeeServiceForTest(ts *tee.TeeService) {
	c.teeService = ts
}

// SeedContractAccountCache pre-seeds the contract account cache for integration testing.
// This avoids contract calls during session and balance validation.
// The address should be the checksummed hex form (common.HexToAddress(addr).Hex()).
func (c *Ctrl) SeedContractAccountCache(address string, account *contract.Account) {
	c.contractAccountCache.Set(address, account, cache.DefaultExpiration)
}

// SeedServiceCache pre-seeds the service cache for integration testing.
// This avoids contract calls when fetching service pricing.
func (c *Ctrl) SeedServiceCache(service model.Service) {
	c.serviceCache.Set("current_service", service, cache.DefaultExpiration)
}

// FlushToolUsageForTest writes a tool service's reconciliation usage summed in
// memory now, as the background write would. No-op on other service types.
func (c *Ctrl) FlushToolUsageForTest() {
	if c.toolUsage != nil {
		c.toolUsage.flushOnce()
	}
}

// AddToolUsageForTest sums row into a tool service's reconciliation usage, as a
// call's response does. No-op on other service types.
func (c *Ctrl) AddToolUsageForTest(row model.HourlyUsageStat) {
	if c.toolUsage != nil {
		c.toolUsage.add(row)
	}
}

// SetHTTPClient replaces the internal HTTP client for integration testing.
// Use this to inject a client that trusts httptest.NewTLSServer certificates.
func (c *Ctrl) SetHTTPClient(client *http.Client) {
	c.httpClient = client
}

// SetupImageStoreForTest initialises a local image store at dir for proxy-level
// tests that exercise handleImageServeRoute without a full request flow.
func (c *Ctrl) SetupImageStoreForTest(dir string) error {
	store, err := newImageStore(dir, time.Minute)
	if err != nil {
		return fmt.Errorf("setup image store: %w", err)
	}
	c.imageStore = store
	return nil
}

// StoreTestImage saves image bytes into the image store. Call SetupImageStoreForTest first.
func (c *Ctrl) StoreTestImage(chatKey string, images [][]byte) error {
	if c.imageStore == nil {
		return fmt.Errorf("image store not initialised, call SetupImageStoreForTest first")
	}
	return c.imageStore.store(chatKey, images)
}

// SeedChatSignatureForTest caches sig under chatKey the way the signing paths
// do, so proxy tests can drive the /signature/ lookup without a full request.
func (c *Ctrl) SeedChatSignatureForTest(chatKey string, sig ChatSignature) {
	if c.svcCache == nil {
		c.svcCache = cache.New(time.Minute, time.Minute)
	}
	c.svcCache.Set(c.chatCacheKey(chatKey), sig, time.Minute)
}

// SetLoggerForTest injects a logger so tests in other packages can drive request
// paths that log. The chat-profile proxy tests never needed it because they fail
// before the first log line; the speech route-scoping test reaches the successful
// unseal, which logs.
func (c *Ctrl) SetLoggerForTest(logger log.Logger) {
	c.logger = logger
}

// NewSessionCtrlForTest returns a Ctrl that validates sessions for provider and
// whitelists the given addresses, so that tests in other packages can drive the
// session and whitelist checks. With cacheAccounts each of them has an empty
// on-chain account cached; without, a session check of theirs reads the chain.
// It has no chain client: a session check that read the chain would panic.
func NewSessionCtrlForTest(provider string, cacheAccounts bool, whitelist ...string) *Ctrl {
	c := &Ctrl{
		contract:             &providercontract.ProviderContract{ProviderAddress: provider},
		sessionCache:         cache.New(time.Minute, time.Minute),
		contractAccountCache: cache.New(time.Minute, time.Minute),
		whitelistUsers:       make(map[string]struct{}),
	}
	for _, addr := range whitelist {
		c.whitelistUsers[strings.ToLower(addr)] = struct{}{}
		if cacheAccounts {
			c.SeedContractAccountCache(accountCacheKey(addr), &contract.Account{})
		}
	}
	return c
}

// SetMetricsForTest gives the Ctrl the metrics proxy.New wires into its
// middleware chain, so a test can build the chain as production does.
func (c *Ctrl) SetMetricsForTest(m *monitor.Metrics) {
	c.metrics = m
}
