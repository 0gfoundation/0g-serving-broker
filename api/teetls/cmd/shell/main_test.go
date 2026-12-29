package main

import (
	"os"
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

func TestShellRequiresRuntimeInitializationBeforeTokenLoad(t *testing.T) {
	t.Setenv(teetls.ConfigEnv, "../../deploy/line.example.json")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "TEETLS_JOBS_KEY"), []byte("test-only"), 0600))
	t.Setenv("TEETLS_INTERNAL_DIR", dir)
	t.Setenv("TEETLS_JOBS_KEY", "")
	require.NoError(t, os.Unsetenv("TEETLS_JOBS_KEY"))
	t.Setenv("TEETLS_RUNTIME", "1")
	t.Setenv(teetls.AdminEnv, "")
	t.Setenv("TEE_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	require.ErrorContains(t, run(), "runtime requires managed chat")
}
