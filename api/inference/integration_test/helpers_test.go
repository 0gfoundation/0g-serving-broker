//go:build integration || openaicontract

package integration_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	pccrypto "github.com/0gfoundation/0g-pc-e2ee/protocol/crypto"
	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	brokerlog "github.com/0glabs/0g-serving-broker/common/log"
	teeutil "github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/contract"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/internal/proxy"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// Shared MySQL container DSN, initialized in TestMain.
var sharedDSN string

func TestMain(m *testing.M) {
	ctx := context.Background()

	mysqlContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mysql:8.0",
			ExposedPorts: []string{"3306/tcp"},
			Env: map[string]string{
				"MYSQL_ROOT_PASSWORD": "testpass",
				"MYSQL_DATABASE":      "test_db",
			},
			WaitingFor: wait.ForLog("port: 3306  MySQL Community Server").
				WithStartupTimeout(5 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "start mysql container: %v\n", err)
		os.Exit(1)
	}

	host, _ := mysqlContainer.Host(ctx)
	port, _ := mysqlContainer.MappedPort(ctx, "3306")
	sharedDSN = fmt.Sprintf("root:testpass@tcp(%s:%s)/test_db?parseTime=true", host, port.Port())

	code := m.Run()

	mysqlContainer.Terminate(ctx)
	os.Exit(code)
}

func newTestLogger() brokerlog.Logger {
	logger, err := brokerlog.GetLogger(&commonconfig.LoggerConfig{
		Format: "text",
		Level:  "debug",
	})
	if err != nil {
		panic("create logger: " + err.Error())
	}
	return logger
}

// ==========================================================================
// Session token helper
// ==========================================================================

func createAuthHeader(t *testing.T, privateKey *ecdsa.PrivateKey, providerAddr string) string {
	t.Helper()
	address := crypto.PubkeyToAddress(privateKey.PublicKey)

	token := ctrl.SessionToken{
		Address:    address.Hex(),
		Provider:   providerAddr,
		Timestamp:  time.Now().UnixMilli(),
		ExpiresAt:  time.Now().Add(time.Hour).UnixMilli(),
		Nonce:      fmt.Sprintf("test-nonce-%d", time.Now().UnixNano()),
		Generation: 0,
		TokenId:    255, // ephemeral
	}
	tokenJSON, err := json.Marshal(token)
	if err != nil {
		t.Fatalf("marshal session token: %v", err)
	}

	messageHash := crypto.Keccak256Hash(tokenJSON)
	prefixedMsg := crypto.Keccak256Hash(
		[]byte("\x19Ethereum Signed Message:\n32"),
		messageHash.Bytes(),
	)

	sig, err := crypto.Sign(prefixedMsg.Bytes(), privateKey)
	if err != nil {
		t.Fatalf("sign session token: %v", err)
	}
	sig[64] += 27 // Adjust V for Ethereum recovery

	payload := string(tokenJSON) + "|" + hexutil.Encode(sig)
	encoded := base64.StdEncoding.EncodeToString([]byte(payload))
	return "Bearer app-sk-" + encoded
}

// ==========================================================================
// Test environment setup
// ==========================================================================

type testEnv struct {
	engine       *gin.Engine
	db           *db.DB
	ctrl         *ctrl.Ctrl
	proxy        *proxy.Proxy
	privateKey   *ecdsa.PrivateKey
	userAddr     string
	providerAddr string
	metrics      *prometheus.Registry // empty unless cfg.Monitor.Enable

	// The enclave's E2EE identity (0g-pc SPEC §4), populated only for a test that
	// asked for it via setupSealedTestEnv. A sealed-request test needs all three: encPub to
	// seal to, keyID so verifyEncKeyID accepts the envelope, and teeSigner as the
	// signer_addr the enclave pins itself against.
	//
	// Held on the env rather than derived by each test because the broker checks
	// all three and a test that guessed any of them would fail on a message that
	// says nothing about which one it got wrong.
	encPub    pccrypto.PublicKey
	keyID     []byte
	teeSigner string

	// logger is the one the broker logs to, for a test that asserts on its output.
	logger brokerlog.Logger
}

// setupTestEnv stands up the broker with no E2EE enclave key: the shape every
// pre-existing test uses, where a sealed request would be refused for want of a
// key rather than opened.
func setupTestEnv(t *testing.T, opts ...func(*config.Config)) *testEnv {
	t.Helper()
	return setupTestEnvOpts(t, false, opts...)
}

// setupSealedTestEnv is setupTestEnv plus an E2EE enclave key, for a test that
// seals a request to this broker. It is a separate entry point rather than a
// config option because the key must exist BEFORE ctrl.New — the ctrl holds the
// teeService — so it cannot be installed by a caller afterwards.
func setupSealedTestEnv(t *testing.T, opts ...func(*config.Config)) *testEnv {
	t.Helper()
	return setupTestEnvOpts(t, true, opts...)
}

func setupTestEnvOpts(t *testing.T, e2eeEnabled bool, opts ...func(*config.Config)) *testEnv {
	t.Helper()

	// Ethereum key pair
	privateKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	userAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	providerAddr := "0x1234567890abcdef1234567890abcdef12345678"

	// Config (defaults for video-generation; callers override via opts)
	cfg := &config.Config{
		AllowOrigins: []string{"*"},
		Database: struct {
			DSN string `yaml:"dsn"`
			// Deprecated: kept while the #507 fallback window is open.
			Provider string `yaml:"provider,omitempty"`
		}{
			DSN: sharedDSN,
		},
		Service: config.Service{
			Type:            "video-generation",
			ModelType:       "sora-2",
			TargetSeparated: true,
		},
		Interval: struct {
			AutoSettleBufferTime     time.Duration `yaml:"autoSettleBufferTime"`
			ForceSettlementProcessor time.Duration `yaml:"forceSettlementProcessor"`
			SettlementProcessor      time.Duration `yaml:"settlementProcessor"`
			ReconciliationProcessor  time.Duration `yaml:"reconciliationProcessor"`
		}{
			AutoSettleBufferTime: 60 * time.Second,
		},
		ChatCacheExpiration: 20 * time.Minute,
	}

	// Apply optional config overrides
	for _, opt := range opts {
		opt(cfg)
	}

	// Database
	database, err := db.NewDB(cfg)
	if err != nil {
		t.Fatalf("create db: %v", err)
	}
	if err := database.Migrate(); err != nil {
		t.Fatalf("migrate db: %v", err)
	}

	// Pre-create user in DB with sufficient balance
	lockBalance := "1000000000000000000000" // 1000 0G
	if err := database.CreateUserAccounts([]model.User{{
		User:                 userAddr.Hex(),
		LockBalance:          &lockBalance,
		LastBalanceCheckTime: model.PtrOf(time.Now().UTC()),
	}}); err != nil {
		if !strings.Contains(err.Error(), "Duplicate") {
			t.Fatalf("create test user: %v", err)
		}
	}

	// Create Ctrl
	logger := newTestLogger()
	provContract := &providercontract.ProviderContract{
		ProviderAddress: providerAddr,
	}
	svcCache := cache.New(5*time.Minute, 10*time.Minute)

	// Create TeeService with a real signing key for centralized providers
	// (decentralized tests with TargetSeparated=true skip signing, so nil is fine)
	var teeService *teeutil.TeeService
	if cfg.Service.IsCentralized() {
		teeKey, err := crypto.GenerateKey()
		if err != nil {
			t.Fatalf("generate TEE key: %v", err)
		}
		teeService = &teeutil.TeeService{
			ProviderSigner: teeKey,
			Address:        crypto.PubkeyToAddress(teeKey.PublicKey),
		}
	}
	// The E2EE enclave key, for a test that seals a request. Generated here rather
	// than in each test so the env can hand back the three values the broker
	// checks (see testEnv).
	//
	// It is installed on the SAME teeService the signer lives on, and a sealed
	// request needs BOTH halves: MaybeUnsealRequest opens with EncPrivateKey and
	// pins e2ee.signer_addr against teeService.Address, and the response path signs
	// the §8 binding with ProviderSigner.
	//
	// So the signer is required here even for a decentralized (TargetSeparated)
	// service, which is the opposite of the plain case above. The §8 branch in
	// processResponse tests e2eeActive BEFORE Service.IsCentralized(), so a sealed
	// request always signs; leaving ProviderSigner nil would fail the request at
	// SignHash, after inference, as a broker fault.
	if e2eeEnabled {
		if teeService == nil {
			teeKey, err := crypto.GenerateKey()
			if err != nil {
				t.Fatalf("generate TEE key: %v", err)
			}
			teeService = &teeutil.TeeService{
				ProviderSigner: teeKey,
				Address:        crypto.PubkeyToAddress(teeKey.PublicKey),
			}
		}
		encPriv, encPub, err := pccrypto.GenerateRecipientKey()
		if err != nil {
			t.Fatalf("generate e2ee recipient key: %v", err)
		}
		sum := sha256.Sum256(encPub)
		teeService.EncPrivateKey = encPriv
		teeService.EncPublicKey = encPub
		teeService.KeyID = sum[:8] // key_id = SHA-256(enc_pub)[0:8] (§4.3)
	}

	c := ctrl.New(database, provContract, cfg, svcCache, teeService, nil, logger)
	metrics := prometheus.NewRegistry()
	if cfg.Monitor.Enable {
		c.SetMetrics(monitor.NewMetrics("test", providerAddr, metrics))
	}

	// Pre-seed caches to avoid contract calls
	c.SeedContractAccountCache(userAddr.Hex(), &contract.Account{
		User:          userAddr,
		Balance:       big.NewInt(1e18), // 1 0G
		PendingRefund: big.NewInt(0),
		Generation:    big.NewInt(0),
		RevokedBitmap: big.NewInt(0),
		Acknowledged:  true,
	})

	c.SeedServiceCache(model.Service{
		Type:                  cfg.Service.Type,
		OutputPrice:           "100",
		InputPrice:            "0",
		TeeSignerAcknowledged: true,
	})

	// Gin engine + Proxy
	gin.SetMode(gin.TestMode)
	engine := gin.New()

	p := proxy.New(c, engine, []string{"*"}, cfg.ConcurrencyLimit, logger)
	if err := p.Start(); err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	env := &testEnv{
		engine:       engine,
		db:           database,
		ctrl:         c,
		proxy:        p,
		privateKey:   privateKey,
		userAddr:     userAddr.Hex(),
		providerAddr: providerAddr,
		logger:       logger,
		metrics:      metrics,
	}
	if teeService != nil {
		env.encPub = teeService.EncPublicKey
		env.keyID = teeService.KeyID
		env.teeSigner = teeService.Address.Hex()
	}
	return env
}

// filterRequestsByUser returns only the requests belonging to the given user address.
// This is necessary because all tests share the same MySQL database.
func filterRequestsByUser(requests []model.Request, userAddr string) []model.Request {
	var filtered []model.Request
	for _, r := range requests {
		if r.UserAddress == userAddr {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// closeNotifierRecorder wraps httptest.ResponseRecorder to implement http.CloseNotifier.
// gin.Context.Stream() calls CloseNotify(), which panics on a bare ResponseRecorder.
type closeNotifierRecorder struct {
	*httptest.ResponseRecorder
	closeCh chan bool
}

func newCloseNotifierRecorder() *closeNotifierRecorder {
	return &closeNotifierRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		closeCh:          make(chan bool, 1),
	}
}

func (c *closeNotifierRecorder) CloseNotify() <-chan bool {
	return c.closeCh
}

// Ensure it satisfies the interface.
var _ http.CloseNotifier = (*closeNotifierRecorder)(nil)

// seedTestUser creates a DB user and seeds caches for an additional test user.
func seedTestUser(t *testing.T, env *testEnv, privateKey *ecdsa.PrivateKey) {
	t.Helper()
	userAddr := crypto.PubkeyToAddress(privateKey.PublicKey)

	lockBalance := "1000000000000000000000"
	if err := env.db.CreateUserAccounts([]model.User{{
		User:                 userAddr.Hex(),
		LockBalance:          &lockBalance,
		LastBalanceCheckTime: model.PtrOf(time.Now().UTC()),
	}}); err != nil {
		if !strings.Contains(err.Error(), "Duplicate") {
			t.Fatalf("create test user: %v", err)
		}
	}

	env.ctrl.SeedContractAccountCache(userAddr.Hex(), &contract.Account{
		User:          userAddr,
		Balance:       big.NewInt(1e18),
		PendingRefund: big.NewInt(0),
		Generation:    big.NewInt(0),
		RevokedBitmap: big.NewInt(0),
		Acknowledged:  true,
	})
}
