//go:build integration

package server

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	brokerlog "github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/common/tee"
	cfg "github.com/0glabs/0g-serving-broker/inference/config"
	database "github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/internal/instancetest"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// A tool instance's shutdown, as the server runs it, writes the reconciliation
// usage still in memory and stops the background writer: usage added after it is
// never written. (Without the stop, the writer's 5 s tick would write both rows.)
func TestToolInstanceShutdownWritesItsUsage(t *testing.T) {
	chain := instancetest.NewChain(t)
	wallet, _ := newKey(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	writeFile(t, path, fmt.Sprintf(`contractAddress: %q
service:
  servingUrl: "https://tool.provider.test"
  targetUrl: "http://tool-server:8080"
  type: "tool"
  model: "web-search"
  inputPrice: "0"
  outputPrice: "0"
whitelist:
  enabled: true
  userAddresses: ["0x0000000000000000000000000000000000000001"]
network:
  url: %q
  chainID: %d
  privateKeys: [%q]
`, instancetest.ContractAddress, chain.URL, instancetest.ChainID, hexutil.Encode(crypto.FromECDSA(wallet))[2:]))
	// Loaded fresh (cfg.GetConfig keeps the first config a test in this package
	// loaded), as an extra instance: its own database, on the shared server.
	t.Setenv("DATABASE_DSN", sharedDSN)
	config, err := cfg.LoadInstanceConfig(path, "tool")
	if err != nil {
		t.Fatal(err)
	}

	teeKey, teeAddr := newKey(t)
	logger, err := brokerlog.GetLogger(&commonconfig.LoggerConfig{Format: "text", Level: "info"})
	if err != nil {
		t.Fatal(err)
	}
	inst := startInstance(context.Background(), "tool", config, &tee.TeeService{ProviderSigner: teeKey, Address: teeAddr}, logger)

	hour := time.Now().UTC().Truncate(time.Hour)
	inst.ctrl.AddToolUsageForTest(model.HourlyUsageStat{Hour: hour, Upstream: "self", Model: "web-search", Unit: "units", IsWhitelisted: true, ServiceType: "tool", RequestCount: 1, OutputCount: 1})
	inst.shutdown()
	inst.ctrl.AddToolUsageForTest(model.HourlyUsageStat{Hour: hour, Upstream: "self", Model: "web-search", Unit: "units", IsWhitelisted: true, ServiceType: "tool", RequestCount: 1, OutputCount: 1})
	time.Sleep(6 * time.Second) // past a tick of a writer left running

	d, err := database.NewDB(config)
	if err != nil {
		t.Fatal(err)
	}
	sums, err := d.SumHourlyUsageByModel("self", hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 || sums[0].Model != "web-search" || sums[0].RequestCount != 1 {
		t.Errorf("reconciliation after shutdown = %+v, want one web-search request", sums)
	}
}
