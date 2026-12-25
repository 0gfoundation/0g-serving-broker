package credentials

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Each destination is a separate volume. Only bootstrap has all mounts.
func distribute(root string, seed []byte) error {
	for path, label := range map[string]string{
		"admin/root":             "newapi-root",
		"db/password":            "postgres",
		"api/password":           "postgres",
		"api/session":            "session",
		"api/crypto":             "crypto",
		"shell/TEETLS_JOBS_KEY":  "jobs",
		"egress/TEETLS_TASK_KEY": "tasks",
	} {
		h := hmac.New(sha256.New, seed)
		h.Write([]byte("teetls/v1/" + label))
		expected := hex.EncodeToString(h.Sum(nil))
		p := filepath.Join(root, path)
		existing, err := Read(p)
		if errors.Is(err, os.ErrNotExist) {
			if err := Write(p, expected); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if existing != expected {
			return fmt.Errorf("credential mismatch for %s", path)
		}
	}
	return nil
}
