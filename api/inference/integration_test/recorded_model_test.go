//go:build integration

package integration_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// A request that names the model by its canonicalId is recorded under the model, so
// the reconciliation report has one row where the vendor's bill has one. Both the
// billed and the whitelisted path write such a row.
func TestRecordedModel_CanonicalIDCountsUnderTheModel(t *testing.T) {
	const onChain, canonical = "Org/GPT-4o", "gpt-4o"
	for _, whitelisted := range []bool{false, true} {
		name, upstream := "billed", "recorded-billed"
		if whitelisted {
			name, upstream = "whitelisted", "recorded-whitelisted"
		}
		t.Run(name, func(t *testing.T) {
			mockProvider := newMockChatbotProvider(t)
			t.Cleanup(mockProvider.Close)
			privateKey, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			user := crypto.PubkeyToAddress(privateKey.PublicKey).Hex()
			env := setupTestEnv(t, func(cfg *config.Config) {
				cfg.Service.TargetURL = mockProvider.URL
				cfg.Service.Type = "chatbot"
				cfg.Service.ModelType = onChain
				cfg.Service.CanonicalID = canonical
				cfg.Service.ProviderIdentity = upstream
				cfg.Service.TargetSeparated = true
				cfg.Whitelist = config.WhitelistConfig{Enabled: whitelisted, UserAddresses: []string{user}}
			})
			if whitelisted {
				seedTestUser(t, env, privateKey)
			} else {
				privateKey, user = env.privateKey, env.userAddr
			}

			names := []string{canonical}
			if whitelisted {
				names = append(names, onChain) // the billed user's seeded balance covers one request
			}
			for _, named := range names {
				req := httptest.NewRequest("POST", "/v1/proxy/chat/completions", strings.NewReader(`{"model":"`+named+`","messages":[{"role":"user","content":"hi"}]}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", createAuthHeader(t, privateKey, env.providerAddr))
				w := newCloseNotifierRecorder()
				env.engine.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: got %d: %s", named, w.Code, w.Body.String())
				}
			}

			if whitelisted {
				now := time.Now().UTC()
				rows, err := env.db.SumHourlyUsageByModel(upstream, now.Add(-2*time.Hour), now.Add(2*time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].Model != onChain || rows[0].RequestCount != 2 {
					t.Fatalf("usage rows = %+v; want one for %s with 2 requests", rows, onChain)
				}
				return
			}
			requests, _, err := env.ctrl.ListRequest(model.RequestListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			rows := filterRequestsByUser(requests, user)
			if len(rows) != 1 || rows[0].ModelName != onChain {
				t.Fatalf("request rows = %+v; want one for %s", rows, onChain)
			}
		})
	}
}
