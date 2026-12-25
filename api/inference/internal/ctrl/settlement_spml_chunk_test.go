package ctrl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/tee"
)

// Deep review 2026-12-10: every unsettled hash went in one settlement check,
// whose answer is read through a 4 MiB cap; past ~18k rows it never decoded.
func TestFetchSpmlVerdictsIsChunked(t *testing.T) {
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Hashes []string `json:"request_hashes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		sizes = append(sizes, len(in.Hashes))
		res := map[string]map[string]string{}
		for _, h := range in.Hashes {
			res[h] = map[string]string{"verdict": "PASS"}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": res})
	}))
	defer srv.Close()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c := &Ctrl{logger: testLogger(), httpClient: srv.Client(), spmlVerifierURL: srv.URL,
		teeService: &tee.TeeService{ProviderSigner: priv}}
	hashes := make([]string, 2*spmlCheckChunk+1)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("0x%064x", i)
	}
	got, err := c.fetchSpmlVerdicts(context.Background(), hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(hashes) || len(sizes) != 3 || sizes[0] != spmlCheckChunk || sizes[2] != 1 {
		t.Fatalf("got %d verdicts in requests of %v", len(got), sizes)
	}
}
