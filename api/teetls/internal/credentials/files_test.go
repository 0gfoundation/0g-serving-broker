package credentials

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSeedRestore(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"master", "admin", "db", "api", "shell", "egress", "pgdata", "jobs", "tasks"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0700))
	}
	require.NoError(t, Seed(root))
	read := func(p string) string { v, err := Read(filepath.Join(root, p)); require.NoError(t, err); return v }
	password := read("db/password")
	require.Equal(t, password, read("api/password"))
	jobs := read("shell/TEETLS_JOBS_KEY")
	require.NotEqual(t, jobs, read("egress/TEETLS_TASK_KEY"))
	require.Len(t, jobs, 64)
	require.NoError(t, os.Remove(filepath.Join(root, "shell/TEETLS_JOBS_KEY")))
	require.NoError(t, Seed(root))
	require.Equal(t, jobs, read("shell/TEETLS_JOBS_KEY"))
	require.Equal(t, password, read("db/password"))
	require.NoError(t, Write(filepath.Join(root, "api/crypto"), "bad"))
	require.Error(t, Seed(root))
	require.NoError(t, os.Remove(filepath.Join(root, "master/seed")))
	require.Error(t, Seed(root))
}

func TestPrivateFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	require.Error(t, Write(path, "bad\nvalue"))
	require.NoError(t, Write(path, "sensitive"))
	require.NoError(t, os.Chmod(path, 0644))
	_, err := Read(path)
	require.Error(t, err)
	require.NoError(t, os.Chmod(path, 0600))
	t.Setenv("key", "existing")
	require.Error(t, Load(filepath.Dir(path), "key"))
}
