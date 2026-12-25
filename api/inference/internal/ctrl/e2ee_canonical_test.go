package ctrl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-pc-e2ee/protocol/wire"
)

// The broker canonicalizes a sealed request's cleartext before the AEAD has
// authenticated any of it, so the cost must follow the cleartext's size and not
// the number of members in one object.
//
// The bound is far from both sides: this takes well under a second. When jcs
// insertion-sorted an object's members (v1.0.1), canonicalizing this much once
// took some 20 seconds, and an unseal does it twice.
func TestMaybeUnsealRequest_WideCleartextIsNotQuadratic(t *testing.T) {
	const (
		members = 100_000
		bound   = 10 * time.Second
	)
	f := newE2EEFixture(t)

	var metadata bytes.Buffer
	for i := 0; i < members; i++ {
		fmt.Fprintf(&metadata, `,"%06x":1`, i)
	}
	metadata.Bytes()[0] = '{'
	metadata.WriteByte('}')
	// Added after sealing: whoever relays the envelope can, without any key.
	env := f.sealRequestEnv(t)
	env["metadata"] = metadata.Bytes()
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}

	// Buffered, so that a run over the bound can still finish.
	done := make(chan error, 1)
	go func() {
		_, err := unsealOn(f.c, newGinCtx(), body)
		done <- err
	}()
	select {
	case err := <-done:
		// "unseal request" is the open's own failure: the cleartext was
		// canonicalized, not refused by some earlier check.
		if err == nil || !strings.Contains(err.Error(), "unseal request") {
			t.Fatalf("want the open to refuse the added field, got %v", err)
		}
	case <-time.After(bound):
		t.Fatalf("unsealing a %d-byte request took over %v", len(body), bound)
	}
}

// A member added to bound cleartext must fail the open even when its name is
// ill-formed. jcs v1.0.1 left such a member out of the AAD, so the request
// opened and was forwarded with it.
func TestMaybeUnsealRequest_RefusesAMemberAddedUnderAnIllFormedName(t *testing.T) {
	f := newE2EEFixture(t)
	env, err := wire.SealRequest(f.encPub, wire.Request{
		"model":          mustRaw(t, "gpt-4o"),
		"messages":       mustRaw(t, []map[string]string{{"role": "user", "content": "top secret"}}),
		"stream_options": json.RawMessage(`{"include_usage":true}`),
	}, []string{"messages"}, f.signerAddr, f.clientEphPub)
	if err != nil {
		t.Fatal(err)
	}
	unseal := func() ([]byte, error) {
		body, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return unsealOn(f.c, newGinCtx(), body)
	}
	if _, err := unseal(); err != nil {
		t.Fatalf("the untouched envelope must open: %v", err)
	}

	env["stream_options"] = json.RawMessage(`{"include_usage":true,"\ud800\",":null}`)
	if got, err := unseal(); err == nil {
		t.Fatalf("opened with a member the client never bound: %s", got)
	}
}
