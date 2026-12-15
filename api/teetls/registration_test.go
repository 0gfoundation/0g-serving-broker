package teetls

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestRegistrationRecovery(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TEETLS_REGISTRATION_DIR", dir)
	t.Setenv("TEETLS_REGISTRATION_KEY", strings.Repeat("ab", 32))
	s := &Shell{config: &Config{MaxBodyBytes: 1024, MaxAttempts: 1}}
	must(t, s.EnableRegistrationRecovery())
	now := time.Now().UTC()
	job := model.VideoPollJob{Model: model.Model{CreatedAt: &now}, ProviderJobID: "video", RequestHash: "request", RequestBody: []byte("private request"), ChatKey: "proof", Upstream: "alpha", OutputPrice: "5"}
	must(t, s.SaveRegistration("provider", job, "owner", "8"))
	if s.SaveRegistration("other", job, "owner", "8") == nil {
		t.Fatal("accepted over capacity")
	}
	entries, err := os.ReadDir(dir)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	must(t, err)
	if bytes.Contains(data, job.RequestBody) {
		t.Fatal("plaintext recovery file")
	}
	next := &Shell{config: s.config}
	t.Setenv("TEETLS_REGISTRATION_KEY", strings.Repeat("cd", 32))
	if next.EnableRegistrationRecovery() == nil {
		t.Fatal("wrong recovery key")
	}
	t.Setenv("TEETLS_REGISTRATION_KEY", strings.Repeat("ab", 32))
	must(t, next.EnableRegistrationRecovery())
	n := 0
	replay := func(got model.VideoPollJob, owner, reserve string) error {
		if !reflect.DeepEqual(job, got) || owner != "owner" || reserve != "8" {
			t.Fatal("wrong recovery")
		}
		n++
		if n == 1 {
			return errors.New("unavailable")
		}
		return nil
	}
	ctx := context.Background()
	must(t, next.ReplayRegistrations(ctx, "other", replay))
	if n != 0 || next.ReplayRegistrations(ctx, "provider", replay) == nil {
		t.Fatal("missing failure")
	}
	must(t, next.ReplayRegistrations(ctx, "provider", replay))
	must(t, next.ReplayRegistrations(ctx, "provider", replay))
	if n != 2 {
		t.Fatal(n)
	}
}
