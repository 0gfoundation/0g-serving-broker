package local_test

import (
	"os"
	"strings"
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/teetls/profile"
)

func TestServiceCatalog(t *testing.T) {
	profile.Enable()
	t.Setenv("NETWORK", "hardhat")
	t.Setenv("DATABASE_DSN", "")
	t.Setenv("TARGET_URL", "")
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	chat := read("config.yaml")
	base, _, _ := strings.Cut(chat, "service:")
	base += "priceFeed: {sources: [coingecko, binance], minQuorum: 1}\n"
	video := base + read("video.yaml")
	for _, name := range []string{"image", "edit", "video", "speech"} {
		t.Run(name, func(t *testing.T) {
			if err := config.ValidateConfigContent([]byte(base + read("../../deploy/service."+name+".example.yaml"))); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, valid := range []string{chat, video} {
		if err := config.ValidateConfigContent([]byte(valid)); err != nil {
			t.Fatal(err)
		}
	}
	for name, invalid := range map[string]string{
		"duplicate":    strings.ReplaceAll(chat, "beta", "alpha"),
		"unit":         strings.ReplaceAll(video, "per_video_second", "per_image"),
		"origin":       strings.ReplaceAll(video, "https://bailian.test", "http://bailian.test"),
		"invalidImage": base + strings.ReplaceAll(read("../../deploy/service.image.example.yaml"), "per_image", "per_video_second"),
	} {
		t.Run(name, func(t *testing.T) {
			if config.ValidateConfigContent([]byte(invalid)) == nil {
				t.Fatalf("accepted %s", name)
			}
		})
	}
}

func TestNonCentralizedSchema(t *testing.T) {
	t.Setenv("TARGET_URL", "")
	t.Setenv("DATABASE_DSN", "")
	profile.Enable()
	for _, kind := range []string{"standard", "decentralized", "spml"} {
		t.Run(kind, func(t *testing.T) {
			data := []byte(`service:
  servingUrl: http://local:3080
  targetUrl: http://engine:8200/v1
  providerType: ` + kind + `
  type: chatbot
  model: one
  modelPricing:
    - model: one
      inputPrice: "10"
      outputPrice: "20"
      outputPriceUSDPerImage: "0.01"
assay:
  verifierUrl: http://engine:8200
  verifierAddress: "0x1111111111111111111111111111111111111111"
`)
			ignored, err := config.IgnoredConfigKeys(data)
			if err != nil || len(ignored) != 1 || ignored[0].Key != "outputPriceUSDPerImage" {
				t.Fatalf("legacy diagnostics changed: %v %v", ignored, err)
			}
			err = config.ValidateConfigContent(data)
			if kind == "spml" {
				if err == nil || !strings.Contains(err.Error(), "service.modelPricing is not supported") {
					t.Fatalf("expected single-model constraint: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
