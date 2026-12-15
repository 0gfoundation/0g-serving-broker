package teetls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

// Registration recovery is local to the Shell. The Egress checkpoint key
// never enters this process. Gob retains binary request bytes and fields
// deliberately omitted from the external JSON representation.
type registration struct {
	Job            model.VideoPollJob
	Owner, Reserve string
}

func (s *Shell) EnableRegistrationRecovery() error {
	key, err := hex.DecodeString(os.Getenv("TEETLS_REGISTRATION_KEY"))
	if err != nil || len(key) != 32 {
		return errors.New("video Shell requires a stable 32-byte hex TEETLS_REGISTRATION_KEY")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	dir := os.Getenv("TEETLS_REGISTRATION_DIR")
	if dir == "" {
		dir = "/var/lib/teetls/registrations"
	}
	if !filepath.IsAbs(dir) {
		return errors.New("registration directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".probe-")
	if err != nil {
		return err
	}
	if err := probe.Close(); err != nil {
		return err
	}
	if err := os.Remove(probe.Name()); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	s.registrations = &taskDisk{dir, box}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".pending-") && entry.Type().IsRegular() {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
		if strings.HasPrefix(entry.Name(), "register-") {
			if _, err := s.readRegistration(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

func registrationPrefix(provider string) string {
	return "register-" + digest([]byte(strings.ToLower(provider))) + "-"
}

func (s *Shell) SaveRegistration(provider string, job model.VideoPollJob, owner, reserve string) error {
	if s.registrations == nil || provider == "" {
		return errors.New("video registration recovery not configured")
	}
	// Only the failure path needs this lock. A sustained outage must not
	// grow the journal beyond the deployment's configured task capacity.
	s.registrationMu.Lock()
	defer s.registrationMu.Unlock()
	entries, err := os.ReadDir(s.registrations.dir)
	if err != nil {
		return err
	}
	if len(entries) >= s.config.MaxAttempts {
		return errors.New("video registration journal full")
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(registration{job, owner, reserve}); err != nil {
		return err
	}
	name := registrationPrefix(provider) + digest([]byte(job.RequestHash))
	return s.registrations.write(name, buf.Bytes())
}

func (s *Shell) readRegistration(name string) (registration, error) {
	var r registration
	path := filepath.Join(s.registrations.dir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > s.config.MaxBodyBytes+(1<<20) {
		return r, errors.New("invalid video registration file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	data, err := s.registrations.box.Open(nil, nil, raw, []byte(name))
	if err != nil {
		return r, err
	}
	err = gob.NewDecoder(bytes.NewReader(data)).Decode(&r)
	return r, err
}

// A failed replay keeps its file. Successful replays only register a job,
// never resubmit to the vendor or calculate the terminal charge.
func (s *Shell) ReplayRegistrations(ctx context.Context, provider string, register func(model.VideoPollJob, string, string) error) error {
	if s.registrations == nil || provider == "" {
		return errors.New("missing video registration scope")
	}
	entries, err := os.ReadDir(s.registrations.dir)
	if err != nil {
		return err
	}
	prefix := registrationPrefix(provider)
	var first error
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		r, err := s.readRegistration(name)
		if err == nil {
			err = register(r.Job, r.Owner, r.Reserve)
		}
		if err == nil {
			err = os.Remove(filepath.Join(s.registrations.dir, name))
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}
