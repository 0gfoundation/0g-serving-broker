package teetls

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const priceAlias = "model@beta"
const pricePath = "/internal/models/" + priceAlias
const confirmRemoval = "?confirm_price_removal=true"

func quoteBody(extra string) string {
	if extra == "" {
		return runtimeModelBody
	}
	return strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":2,`+extra, 1)
}

func pricedLine(t *testing.T, initial string, call controlCall) *Line {
	t.Helper()
	h := managementFixture(t, call)
	require.Equal(t, 200, runtimeRequest(h, "PUT", "/internal/vendors/beta", h.operator.current.Version, runtimeSecret, runtimeVendorBody).Code)
	require.Equal(t, 200, runtimeRequest(h, "PUT", pricePath, h.operator.current.Version, runtimeSecret, initial).Code)
	return h
}

func TestRemovalPreviewAndConfirmation(t *testing.T) {
	var writes int
	h := pricedLine(t, quoteBody(`"cache_divisor":50,"cache_write":"5/4","cache_write_1h":"2/1",`+tierExample), func(_ string, op string, in, out any) error {
		if op == "price" {
			writes++
		}
		return nil
	})
	a := h.operator
	version := a.current.Version
	send := func(query, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := runtimeRequest(h, "PUT", pricePath+query, version, runtimeSecret, body)
		require.Equal(t, status, w.Code, w.Body.String())
		return w
	}
	next := strings.Replace(runtimeModelBody, `"ratio":2`, `"ratio":1.2`, 1)
	for _, tc := range []struct {
		query  string
		status int
	}{{"?dry_run=true", 200}, {"", 409}} {
		w := send(tc.query, next, tc.status)
		var result struct {
			Old     string   `json:"old_tags"`
			New     *string  `json:"new_tags"`
			Removed []string `json:"removed_fields"`
			Error   string
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, "cache:50,cachew:5/4,cachew1h:2/1,tiers:32000=1:1;128000=3/2:2;0=2:5/2", result.Old)
		require.NotNil(t, result.New)
		require.Empty(t, *result.New)
		require.Equal(t, []string{"cache_divisor", "cache_write", "cache_write_1h", "tiers"}, result.Removed)
		if tc.status == 409 {
			require.Equal(t, "price_removal_confirmation_required", result.Error)
		}
		require.Equal(t, version, a.current.Version)
		require.Equal(t, `"`+version+`"`, w.Header().Get("ETag"))
	}
	for _, bad := range []string{"?confirm_price_removal=false", confirmRemoval + "&dry_run=true", confirmRemoval + "&confirm_price_removal=true"} {
		send(bad, next, 400)
	}
	require.Zero(t, writes)
	require.Equal(t, 412, runtimeRequest(h, "PUT", pricePath+confirmRemoval, "stale", runtimeSecret, next).Code)
	require.Equal(t, 400, runtimeRequest(h, "PUT", "/internal/vendors/beta"+confirmRemoval, version, runtimeSecret, runtimeVendorBody).Code)
	send(confirmRemoval, next, 200)
	require.Equal(t, 1, writes)
	require.NotEqual(t, version, a.current.Version)
	require.Equal(t, ChatPricing{}, a.current.Models[priceAlias].Pricing.ChatPricing)
}

func TestRemovalRules(t *testing.T) {
	for _, tc := range []struct{ old, next, removed string }{
		{`"cache_divisor":50`, `"cache_divisor":0`, "cache_divisor"},
		{`"cache_divisor":0`, "", ""},
		{`"cache_divisor":50`, `"cache_read":"1/50"`, ""},
		{`"cache_read":"1/50"`, `"cache_divisor":10`, ""},
		{`"cache_read":"1/50"`, "", "cache_read"},
		{`"cache_write":"5/4","cache_write_1h":"2/1"`, `"cache_write":"5/4"`, "cache_write_1h"},
		{tierExample, "", "tiers"},
		{tierExample, strings.Replace(tierExample, "32000", "42000", 1), ""},
	} {
		var old, next RuntimeModel
		require.NoError(t, json.Unmarshal([]byte(quoteBody(tc.old)), &old))
		require.NoError(t, json.Unmarshal([]byte(quoteBody(tc.next)), &next))
		require.Equal(t, tc.removed, strings.Join(priceRemovals(old.Pricing, next.Pricing, nil), ","))
	}
}

func quoteRow(tags string) string {
	return fmt.Sprintf(`{"model_name":"model@beta","model_ratio":2,"completion_ratio":3,"quota_type":0,"tags":%q,"enable_groups":["teetls"],"supported_endpoint_types":["openai"]}`, tags)
}

func quotePage(rows ...string) []byte {
	return []byte(`{"success":true,"group_ratio":{"teetls":1},"data":[` + strings.Join(rows, ",") + `]}`)
}

func publicRows(t *testing.T, h *Line, rows ...string) []fields {
	t.Helper()
	v, err := h.filter("/api/pricing", quotePage(rows...), "", nil)
	require.NoError(t, err)
	return v.(map[string]any)["data"].([]fields)
}

func TestBaselineRecoversOnlyFromCurrentCompleteQuote(t *testing.T) {
	h := pricedLine(t, quoteBody(`"cache_divisor":5`), func(_ string, op string, in, out any) error {
		if op == "reset" {
			*out.(*map[string]bool) = map[string]bool{"other@beta": true}
		}
		return nil
	})
	a := h.operator
	require.Equal(t, 200, runtimeRequest(h, "PUT", "/internal/models/other@beta", a.current.Version, runtimeSecret, runtimeModelBody).Code)
	require.NoError(t, a.resetCatalog(a.current))
	previous := a.live.Load()
	h.publishCatalog(previous.shell, previous.catalog)
	require.Equal(t, map[string]bool{priceAlias: true}, h.snapshot().unverified)
	valid := quoteRow("cache:5")
	_, err := h.filterResponse("/api/pricing", quotePage(valid), "", nil, previous)
	require.NoError(t, err)
	require.True(t, h.snapshot().unverified[priceAlias])
	for _, rows := range [][]string{{valid, valid}, {quoteRow("")}, {strings.Replace(valid, "openai", "embedding", 1)}, {strings.Replace(valid, "teetls", "other", 1)}, {strings.Replace(valid, `"quota_type":0`, `"quota_type":1`, 1)}} {
		require.Empty(t, publicRows(t, h, rows...))
		require.True(t, h.snapshot().unverified[priceAlias])
	}
	_, err = h.filter("/api/pricing", quotePage(valid, `{"model_name":"other@beta","enable_groups":0}`), "", nil)
	require.Error(t, err)
	require.True(t, h.snapshot().unverified[priceAlias])
	a.edits.Lock()
	publicRows(t, h, valid)
	a.edits.Unlock()
	require.True(t, h.snapshot().unverified[priceAlias])
	version := a.current.Version
	require.Len(t, publicRows(t, h, valid), 1)
	require.Empty(t, h.snapshot().unverified)
	require.Empty(t, a.pendingPrices())
	require.Equal(t, version, a.current.Version)
	rows := publicRows(t, h, quoteRow(""))
	require.Len(t, rows, 1)
	require.Equal(t, "cache:5", str(rows[0]["tags"]))
}

func TestRepeatedUnconfirmedQuotes(t *testing.T) {
	fail := true
	h := pricedLine(t, runtimeModelBody, func(_ string, op string, in, out any) error {
		if fail && op == "price" {
			return errInvalidRuntime
		}
		return nil
	})
	a := h.operator
	put := func(body string, status int) {
		t.Helper()
		w := runtimeRequest(h, "PUT", pricePath, a.current.Version, runtimeSecret, body)
		require.Equal(t, status, w.Code, w.Body.String())
	}
	check := func(raw, want string) {
		t.Helper()
		rows := publicRows(t, h, quoteRow(raw))
		require.Len(t, rows, 1)
		require.Equal(t, want, str(rows[0]["tags"]))
	}
	put(quoteBody(`"cache_divisor":5`), 503)
	check("cache:5", "cache:5")
	put(quoteBody(`"cache_divisor":10`), 503)
	check("cache:5", "cache:5")
	check("cache:99", "")
	require.Nil(t, a.current.Models[priceAlias].Pricing.CacheDivisor)
	require.Equal(t, int64(10), *a.unconfirmed[priceAlias].CacheDivisor)
	put(runtimeModelBody, 409)
	check("cache:10", "cache:10")
	put(quoteBody(`"cache_divisor":20`), 503)
	check("cache:10", "cache:10")
	check("cache:5", "") // bounded history
	fail = false
	put(quoteBody(`"cache_divisor":20`), 200)
	require.Empty(t, a.pendingPrices())
	check("cache:10", "cache:20")
}

func TestQuoteTransitionLogs(t *testing.T) {
	h := pricedLine(t, quoteBody(`"cache_divisor":5`), func(string, string, any, any) error { return nil })
	var buf bytes.Buffer
	before := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(before)
	for range 3 {
		publicRows(t, h, quoteRow("untrusted-value"))
	}
	for range 2 {
		publicRows(t, h)
	}
	for range 2 {
		publicRows(t, h, quoteRow("cache:5"))
	}
	for _, state := range []string{"configured_fallback", "skipped_missing", "matched"} {
		require.Equal(t, 1, strings.Count(buf.String(), `state="`+state+`"`), buf.String())
	}
	require.Equal(t, 3, strings.Count(buf.String(), `model="model@beta"`))
	require.NotContains(t, buf.String(), "untrusted-value")
}

func TestConcurrentQuoteObservations(t *testing.T) {
	h := pricedLine(t, runtimeModelBody, func(_ string, op string, in, out any) error {
		if op == "price" {
			return errInvalidRuntime
		}
		return nil
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 60 {
				if _, err := h.filter("/api/pricing", quotePage(quoteRow("cache:5")), "", nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	for i := range 20 {
		body := quoteBody(fmt.Sprintf(`"cache_divisor":%d`, 5+i%2))
		w := runtimeRequest(h, "PUT", pricePath, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, 503, w.Code)
	}
	wg.Wait()
}

func TestBaselineErrorsIncludeAlias(t *testing.T) {
	path := t.TempDir() + "/pricing.json"
	cfg := &Config{ChatModels: map[string]map[string]string{}, Vendors: map[string]Vendor{"beta": {Models: map[string]string{priceAlias: "model"}}}}
	var c RuntimeConfig
	for _, fields := range []string{`"cache_divisor":1`, `"cache_read":"bad"`, `"not_price":3`} {
		require.NoError(t, os.WriteFile(path, []byte(`{"model@beta":{"ratio":1,"completion":2,`+fields+`}}`), 0600))
		require.ErrorContains(t, c.loadBaseline(cfg, path), priceAlias)
	}
}

func TestRemovalRetryStillRequiresConfirmation(t *testing.T) {
	var writes int
	h := pricedLine(t, runtimeModelBody, func(_ string, op string, in, out any) error {
		if op == "price" {
			writes++
			return errInvalidRuntime
		}
		return nil
	})
	send := func(query, body string, want int) string {
		t.Helper()
		w := runtimeRequest(h, "PUT", pricePath+query, h.operator.current.Version, runtimeSecret, body)
		require.Equal(t, want, w.Code)
		return w.Body.String()
	}
	// The new discount may have landed even without a single public GET.
	send("", quoteBody(`"cache_divisor":5`), 503)
	send(confirmRemoval, runtimeModelBody, 503)
	require.Contains(t, send("", runtimeModelBody, 409), `"removed_fields":["cache_divisor"]`)
	require.Contains(t, send("?dry_run=true", quoteBody(`"cache_read":"1/5"`), 200), `"removed_fields":[]`)
	require.Equal(t, 2, writes)
}
