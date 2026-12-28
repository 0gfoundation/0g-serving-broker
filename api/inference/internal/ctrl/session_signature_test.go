package ctrl

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
)

// ValidateSession, independent of service type, accepts a token signed by the
// address it names and refuses one signed by another key, also when the same
// token was already accepted with its real signature (the session cache is keyed
// by the signature too).
func TestValidateSessionChecksTheSignature(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const provider = "0x00000000000000000000000000000000000000aa"
	owner, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(owner.PublicKey).Hex()
	c := NewSessionCtrlForTest(provider, true, addr)

	tokenJSON, err := json.Marshal(SessionToken{
		Address: addr, Provider: provider,
		Timestamp: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Nonce: "n", TokenId: EphemeralTokenId,
	})
	if err != nil {
		t.Fatal(err)
	}
	header := func(signer string) string {
		hash := crypto.Keccak256Hash([]byte("\x19Ethereum Signed Message:\n32"), crypto.Keccak256(tokenJSON))
		key := owner
		if signer == "other" {
			key = other
		}
		sig, err := crypto.Sign(hash.Bytes(), key)
		if err != nil {
			t.Fatal(err)
		}
		sig[64] += 27
		return "Bearer app-sk-" + base64.StdEncoding.EncodeToString([]byte(string(tokenJSON)+"|"+hexutil.Encode(sig)))
	}
	validate := func(auth string) (string, error) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/", nil)
		ctx.Request.Header.Set("Authorization", auth)
		return c.ValidateSession(ctx)
	}

	for i, name := range []string{"before", "after"} {
		if i == 1 {
			if got, err := validate(header("owner")); err != nil || got != addr {
				t.Fatalf("the owner's signature: %q, %v; want %s", got, err, addr)
			}
		}
		if _, err := validate(header("other")); err == nil || !strings.Contains(err.Error(), "signature verification failed") {
			t.Errorf("another key's signature, %s the token was accepted: %v, want signature verification failed", name, err)
		}
	}
}
