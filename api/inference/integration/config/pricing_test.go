package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const readQuote = "cacheTokenBilling: {enabled: true, divisor: 0, readMultiplierNumerator: 13, readMultiplierDenominator: 70}"

func pricingFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pricing.yml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCacheTokenBillingRawIntegers(t *testing.T) {
	for _, bad := range []string{
		strings.Replace(readQuote, "13,", "13.5,", 1),
		strings.Replace(readQuote, "13,", "13.0,", 1),
		strings.Replace(readQuote, "13,", "0,", 1),
		strings.Replace(readQuote, "13,", "null,", 1),
		strings.Replace(readQuote, "true", "false", 1),
		strings.Replace(readQuote, "70}", "70.5}", 1),
		strings.Replace(readQuote, "0,", "0.1,", 1),
		strings.Replace(readQuote, "divisor: 0, ", "", 1),
		strings.Replace(readQuote, "13,", "70,", 1),
	} {
		for _, prefix := range []string{"", "service:\n  modelPricing:\n    - model: glm-5.4\n      "} {
			if _, err := loadConfigFromFile(pricingFile(t, prefix+bad)); err == nil {
				t.Errorf("accepted %s%s", prefix, bad)
			}
		}
	}
}

func TestCacheTokenBillingReplacement(t *testing.T) {
	for _, user := range []string{"cacheTokenBilling: {enabled: true, divisor: 5}", "cacheTokenBilling: {enabled: false}", "{}"} {
		cfg, err := loadAndMergeConfigs(pricingFile(t, readQuote), pricingFile(t, user))
		if err != nil {
			t.Fatal(err)
		}
		want := user
		if user == "{}" {
			want = readQuote
		}
		checkPricingOutput(t, cfg, want)
	}
	const legacy = "cacheTokenBilling: {enabled: true, divisor: 5, writeMultiplierNumerator: 5, writeMultiplierDenominator: 4}"
	cfg, err := loadAndMergeConfigs(pricingFile(t, legacy), pricingFile(t, readQuote))
	if err != nil {
		t.Fatal(err)
	}
	checkPricingOutput(t, cfg, readQuote)
}

func TestCacheTokenBillingWizardPrices(t *testing.T) {
	const base = `service:
  servingUrl: example
  targetUrl: example
  model: glm-5.4
  inputPrice: <inputPrice>
  outputPrice: <outputPrice>
network:
  privateKeys: [unused]
`
	for _, prices := range []string{
		`priceDenomination: USD
  inputPriceUSDPerMillionTokens: "1.33"
  outputPriceUSDPerMillionTokens: "4.18"`,
		`modelPricing:
    - model: glm-5.4
      inputPrice: "110000000000000000001"
      outputPrice: "37"
      tiers: [{maxInputTokens: 0, inputMultiplier: 1, outputMultiplier: 1}]
      ` + readQuote,
	} {
		cfg, err := loadAndMergeConfigs(pricingFile(t, base), pricingFile(t, "service:\n  "+prices))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkAndPromptRequiredFields(cfg, false); err != nil {
			t.Fatal(err)
		}
		checkPricingOutput(t, cfg, "service:\n  servingUrl: example\n  targetUrl: example\n  model: glm-5.4\n  targetSeparated: false\n  "+prices)
	}
}

func checkPricingOutput(t *testing.T, cfg *Config, want string) {
	t.Helper()
	path := pricingFile(t, "")
	if err := saveConfig(cfg, path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got, expected map[string]interface{}
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	for key, value := range expected {
		if !reflect.DeepEqual(got[key], value) {
			t.Errorf("%s: got %+v, want %+v", key, got[key], value)
		}
	}
}

func TestCacheTokenBillingModelPricing(t *testing.T) {
	const quote = `service:
  targetSeparated: false
  priceDenomination: USD
  modelPricing:
    - model: glm-5.4
      inputPriceUSDPerMillionTokens: "1.33"
      outputPriceUSDPerMillionTokens: "4.18"
      ` + readQuote + `
    - model: other
      inputPriceUSDPerMillionTokens: "0.80"
      outputPriceUSDPerMillionTokens: "2"
      cacheTokenBilling: {enabled: false}
priceFeed: {sources: [coingecko], updateInterval: 1h}
`
	for _, pair := range [][2]string{{quote, "{}"}, {"service: {inputPrice: <inputPrice>, outputPrice: <outputPrice>}", quote}} {
		cfg, err := loadAndMergeConfigs(pricingFile(t, pair[0]), pricingFile(t, pair[1]))
		if err != nil {
			t.Fatal(err)
		}
		checkPricingOutput(t, cfg, quote)
	}
	const replacement = `service:
  targetSeparated: false
  priceDenomination: USD
  modelPricing:
    - model: glm-5.4
      inputPriceUSDPerMillionTokens: "1.33"
      outputPriceUSDPerMillionTokens: "4.18"
      cacheTokenBilling: {enabled: true, divisor: 5}
`
	cfg, err := loadAndMergeConfigs(pricingFile(t, quote), pricingFile(t, replacement))
	if err != nil {
		t.Fatal(err)
	}
	checkPricingOutput(t, cfg, replacement)
}
