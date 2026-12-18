// Package credentials handles private, per-consumer files on CVM volumes.
package credentials

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func Write(path, value string) error {
	if !valid(value) {
		return errors.New("empty or invalid credential")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(value); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func valid(s string) bool {
	return len(s) > 0 && len(s) <= 4096 && strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

func Read(path string) (string, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 4096 {
		return "", fmt.Errorf("unsafe credential file %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !valid(string(b)) {
		return "", fmt.Errorf("invalid credential file %s", path)
	}
	return string(b), nil
}

// Load only explicitly named internal keys. External secrets come from Phala.
func Load(dir string, names ...string) error {
	for _, k := range names {
		v, err := Read(filepath.Join(dir, k))
		if err != nil {
			return err
		}
		if _, ok := os.LookupEnv(k); ok {
			return fmt.Errorf("conflicting credential sources for %s", k)
		}
		if err = os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}

// Seed creates one root of trust on the first boot only. Lost or inconsistent
// volumes must be restored together, never repaired by rolling database keys.
func Seed(root string) error {
	master := filepath.Join(root, "master", "seed")
	secret, err := Read(master)
	if errors.Is(err, os.ErrNotExist) {
		for _, dir := range []string{"master", "admin", "db", "api", "shell", "egress", "pgdata", "jobs", "tasks"} {
			entries, err := os.ReadDir(filepath.Join(root, dir))
			if err != nil {
				return err
			}
			if len(entries) > 0 {
				return errors.New("missing seed for existing state")
			}
		}
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		secret = hex.EncodeToString(b[:])
		if err := Write(master, secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	seed, err := hex.DecodeString(secret)
	if err != nil || len(seed) != 32 {
		return errors.New("invalid seed")
	}
	return distribute(root, seed)
}
