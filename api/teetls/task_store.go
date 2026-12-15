package teetls

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Checkpoints hold task routes and unacknowledged video terminal receipts.
// No vendor credentials, full certificates or raw vendor replies are retained.
type taskDisk struct {
	dir string
	box cipher.AEAD
}

func (t *videoTasks) restore(cfg *Config) error {
	if cfg.TaskDirectory == "" {
		return nil
	}
	key, err := hex.DecodeString(os.Getenv("TEETLS_TASK_KEY"))
	if err != nil || len(key) != 32 {
		return errors.New("TEETLS_TASK_KEY requires a stable 32-byte hex key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	t.disk = &taskDisk{cfg.TaskDirectory, box}
	if err := os.MkdirAll(t.disk.dir, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(t.disk.dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		name := f.Name()
		if strings.HasPrefix(name, ".pending-") && f.Type().IsRegular() {
			if err := os.Remove(filepath.Join(t.disk.dir, name)); err != nil {
				return err
			}
			continue
		}
		if !attemptPattern.MatchString(name) {
			continue
		}
		path := filepath.Join(t.disk.dir, name)
		info, err := f.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
			return errors.New("invalid video checkpoint")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		plain, err := box.Open(nil, nil, raw, []byte(name))
		if err != nil {
			return errors.New("cannot authenticate video checkpoint")
		}
		var entry videoBinding
		if err = json.Unmarshal(plain, &entry); err != nil {
			return err
		}
		if !time.Now().Before(entry.Expires) {
			if err = os.Remove(path); err != nil {
				return err
			}
			continue
		}
		vendor, ok := cfg.Vendors[entry.Expected.Vendor]
		if !ok || entry.RouteHash != videoRouteHash(vendor) {
			return errors.New("drain video tasks before changing their upstream configuration")
		}
		if len(t.entries) >= cfg.videoTaskLimit() {
			return errors.New("too many active video checkpoints")
		}
		if entry.Receipt != nil {
			rec := entry.Receipt.Record
			if !entry.Terminal || entry.Ack != "" || rec.Expectation != entry.Expected || taskKey(rec.Vendor, rec.PublicTaskID) != name {
				return errors.New("invalid video receipt checkpoint")
			}
			if !time.Now().Before(entry.Receipt.Deadline) {
				entry.Receipt = nil
				if err := t.save(name, &entry); err != nil {
					return err
				}
			}
		}
		t.entries[name] = &entry
	}
	return nil
}

func videoRouteHash(v Vendor) string {
	data, _ := json.Marshal(v)
	return digest(data)
}

func (t *videoTasks) save(key string, entry *videoBinding) error {
	if t.disk == nil {
		return nil
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return t.disk.write(key, data)
}

func (d *taskDisk) write(key string, data []byte) error {
	sealed := d.box.Seal(nil, nil, data, []byte(key))
	tmp, err := os.CreateTemp(d.dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(sealed); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmp.Name(), filepath.Join(d.dir, key)); err != nil {
		return err
	}
	dir, err := os.Open(d.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
