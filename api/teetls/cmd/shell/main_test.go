package main

import (
	"path/filepath"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/stretchr/testify/require"
)

func TestProductionShellRequiresDstack(t *testing.T) {
	t.Setenv(teetls.ConfigEnv, "../../deploy/line.example.json")
	t.Setenv("TEE_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	t.Setenv("NETWORK", "hardhat")
	t.Setenv("TEETLS_LINE_TOKEN", "")
	err := run()
	require.Error(t, err)
	require.ErrorContains(t, err, "absent.sock")
}
