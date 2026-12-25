package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

func validModelInfo() *ModelInfo {
	return &ModelInfo{
		Name:          "Test Model",
		Description:   "A test model",
		ContextLength: 4096,
		Architecture: &ModelArchitecture{
			Modality:         "text->text",
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
		},
		SupportedParameters: []string{"temperature"},
	}
}

func TestModelInfo_Validate_Valid(t *testing.T) {
	m := validModelInfo()
	if err := m.Validate("chatbot"); err != nil {
		t.Errorf("expected no error, got %v", err)
	}
}

func TestModelInfo_Validate_OptionalFields(t *testing.T) {
	m := validModelInfo()
	m.MaxCompletionTokens = 0 // optional
	if err := m.Validate("chatbot"); err != nil {
		t.Errorf("expected no error for optional fields, got %v", err)
	}
}

func TestModelInfo_Validate_SupportedFormats(t *testing.T) {
	cases := []struct {
		name    string
		formats []string
		wantErr bool
	}{
		{"unset ok", nil, false},
		{"openai ok", []string{"openai"}, false},
		{"anthropic ok", []string{"anthropic"}, false},
		{"both ok", []string{"openai", "anthropic"}, false},
		{"case-insensitive ok", []string{"OpenAI", "Anthropic"}, false},
		{"whitespace tolerated", []string{" anthropic "}, false},
		{"unknown rejected", []string{"anthropc"}, true}, // typo must fail fast
		{"one bad among good rejected", []string{"openai", "grpc"}, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m := validModelInfo()
			m.SupportedFormats = tt.formats
			err := m.Validate("chatbot")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate supportedFormats=%v: err=%v, wantErr=%v", tt.formats, err, tt.wantErr)
			}
		})
	}
}

func TestModelInfo_Validate_ReasoningEffortLevels(t *testing.T) {
	cases := []struct {
		name    string
		levels  []string
		params  []string
		wantErr string
	}{
		{"unset ok", nil, []string{"temperature"}, ""},
		{"glm-5.3 set ok", []string{"low", "high", "max"}, []string{"temperature", ParamChatTemplateKwargs}, ""},
		{"glm-5.2 set ok", []string{"high", "max"}, []string{ParamChatTemplateKwargs}, ""},
		{"case-insensitive ok", []string{"Low", " HIGH "}, []string{ParamChatTemplateKwargs}, ""},
		// A typo would make the broker write a value the template rejects, so it
		// must fail at load time rather than at request time.
		{"unknown level rejected", []string{"low", "extreme"}, []string{ParamChatTemplateKwargs}, "unknown level"},
		// "none" is off, not a depth — the dialect's own toggle expresses it.
		{"none is not a level", []string{"none", "high"}, []string{ParamChatTemplateKwargs}, "unknown level"},
		// Declared levels without the container they belong to are inert.
		{"requires chat_template_kwargs", []string{"low"}, []string{"temperature", "enable_thinking"}, "requires"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m := validModelInfo()
			m.ReasoningEffortLevels = tt.levels
			m.SupportedParameters = tt.params
			err := m.Validate("chatbot")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestReasoningEffortRank(t *testing.T) {
	// Rank must be strictly increasing in declared ladder order, and the lookup
	// must tolerate the same spellings ModelInfo.Validate accepts.
	prev := -1
	for _, level := range ReasoningEffortLadder {
		rank, ok := ReasoningEffortRank(level)
		if !ok {
			t.Fatalf("ReasoningEffortRank(%q) reported unknown", level)
		}
		if rank <= prev {
			t.Errorf("ReasoningEffortRank(%q) = %d, want > %d (ladder must be ordered)", level, rank, prev)
		}
		prev = rank
	}
	if rank, ok := ReasoningEffortRank(" HIGH "); !ok || ReasoningEffortLadder[rank] != "high" {
		t.Errorf("ReasoningEffortRank(\" HIGH \") = (%d,%v), want the rank of \"high\"", rank, ok)
	}
	for _, unknown := range []string{"", "none", "extreme"} {
		if _, ok := ReasoningEffortRank(unknown); ok {
			t.Errorf("ReasoningEffortRank(%q) reported known, want unknown", unknown)
		}
	}
}

func TestSupportedFormatsFor(t *testing.T) {
	// Multi-model: per-model ModelInfo wins; a model without one falls back to the
	// service-level ModelInfo; an unknown id (no wildcard) resolves to nil.
	svc := Service{
		ProviderType: "centralized",
		ModelType:    "base",
		ModelInfo:    &ModelInfo{SupportedFormats: []string{"openai"}}, // service default
		ModelPricing: []ModelPricingEntry{
			{Model: "base", InputPrice: "1", OutputPrice: "2"},
			{Model: "claude", InputPrice: "1", OutputPrice: "2", ModelInfo: &ModelInfo{SupportedFormats: []string{"anthropic"}}},
		},
	}
	if err := svc.BuildModelPricingMap(); err != nil {
		t.Fatalf("BuildModelPricingMap: %v", err)
	}

	if got := svc.SupportedFormatsFor("claude", ""); len(got) != 1 || got[0] != "anthropic" {
		t.Errorf("per-model override: got %v, want [anthropic]", got)
	}
	if got := svc.SupportedFormatsFor("base", ""); len(got) != 1 || got[0] != "openai" {
		t.Errorf("service-level fallback: got %v, want [openai]", got)
	}
	if got := svc.SupportedFormatsFor("unknown-no-wildcard", ""); got != nil {
		t.Errorf("unknown model: got %v, want nil", got)
	}
}

func TestModelInfo_Validate_VideoGeneration_NullContextLength(t *testing.T) {
	m := validModelInfo()
	m.ContextLength = 0
	m.MaxCompletionTokens = 0
	if err := m.Validate("video-generation"); err != nil {
		t.Errorf("expected no error for video-generation with zero contextLength, got %v", err)
	}
}

func TestModelInfo_Validate_MissingRequired(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*ModelInfo)
		wantErr string
	}{
		{
			name:    "missing name",
			modify:  func(m *ModelInfo) { m.Name = "" },
			wantErr: "service.modelInfo.name is required",
		},
		{
			name:    "missing description",
			modify:  func(m *ModelInfo) { m.Description = "" },
			wantErr: "service.modelInfo.description is required",
		},
		{
			name:    "zero context length",
			modify:  func(m *ModelInfo) { m.ContextLength = 0 },
			wantErr: "service.modelInfo.contextLength is required",
		},
		{
			name:    "negative context length",
			modify:  func(m *ModelInfo) { m.ContextLength = -1 },
			wantErr: "service.modelInfo.contextLength is required",
		},
		{
			name:    "nil architecture",
			modify:  func(m *ModelInfo) { m.Architecture = nil },
			wantErr: "service.modelInfo.architecture is required",
		},
		{
			name:    "empty supported parameters",
			modify:  func(m *ModelInfo) { m.SupportedParameters = nil },
			wantErr: "service.modelInfo.supportedParameters is required",
		},
		{
			name:    "missing architecture modality",
			modify:  func(m *ModelInfo) { m.Architecture.Modality = "" },
			wantErr: "service.modelInfo.architecture.modality is required",
		},
		{
			name:    "missing architecture input modalities",
			modify:  func(m *ModelInfo) { m.Architecture.InputModalities = nil },
			wantErr: "service.modelInfo.architecture.inputModalities is required",
		},
		{
			name:    "missing architecture output modalities",
			modify:  func(m *ModelInfo) { m.Architecture.OutputModalities = nil },
			wantErr: "service.modelInfo.architecture.outputModalities is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := validModelInfo()
			tt.modify(m)
			err := m.Validate("chatbot")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("expected error containing %q, got %q", tt.wantErr, err.Error())
			}
		})
	}
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestLoadConfig_ProviderTypeDefaults(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	if cfg.Service.ProviderType != "decentralized" {
		t.Errorf("expected providerType 'decentralized', got %q", cfg.Service.ProviderType)
	}
}

func TestLoadConfig_ProviderTypeStandard(t *testing.T) {
	// A standard provider is a pure forwarder: it must load without a
	// providerIdentity, force TargetSeparated, and force the "standard"
	// verifiability marker so it can never claim a TEE mode.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  providerType: "standard"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if !cfg.Service.IsStandard() || !cfg.Service.IsForwarder() {
		t.Errorf("expected IsStandard && IsForwarder, got providerType %q", cfg.Service.ProviderType)
	}
	if cfg.Service.IsCentralized() {
		t.Error("standard provider must not report IsCentralized")
	}
	if !cfg.Service.TargetSeparated {
		t.Error("standard provider must force TargetSeparated")
	}
	if cfg.Service.Verifiability != "standard" {
		t.Errorf("expected verifiability 'standard', got %q", cfg.Service.Verifiability)
	}
}

func TestLoadConfig_ProviderTypeStandard_ForcesEmptyTargetTeeAddress(t *testing.T) {
	// standard forces TargetSeparated=true, which would otherwise publish a
	// TargetTeeAddress on-chain. A stale/copied targetTeeAddress must be zeroed so a
	// non-verifiable, upstream-hidden service never advertises a TEE address.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  providerType: "standard"
  targetTeeAddress: "0x1234567890123456789012345678901234567890"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.Service.TargetTeeAddress != "" {
		t.Errorf("expected TargetTeeAddress forced empty for standard, got %q", cfg.Service.TargetTeeAddress)
	}
}

func TestLoadConfig_ProviderTypeStandard_AllowsProviderIdentity(t *testing.T) {
	// A standard provider hides its upstream from every EXTERNAL surface
	// (GET /v1/models, on-chain additionalInfo, the TEE-signed routing proof —
	// see TestGetModels_StandardHidesUpstreamAndTeeMarker and
	// TestBuildAdditionalInfo_ProviderTypeGating), but providerIdentity is no
	// longer rejected at config load: an operator may set it for internal-only
	// reconciliation tagging (Ctrl.recordWhitelistedUsage / proxy.go's Upstream
	// field), which otherwise falls back to "self" and can't tell one standard
	// deployment's real upstream apart from another's.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  providerType: "standard"
  providerIdentity: "DashScope"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	// Normalized the same way as centralized's providerIdentity (lowercased).
	if cfg.Service.ProviderIdentity != "dashscope" {
		t.Errorf("expected providerIdentity normalized to 'dashscope', got %q", cfg.Service.ProviderIdentity)
	}
	if cfg.Service.IsCentralized() {
		t.Error("standard provider must not report IsCentralized just because providerIdentity is set")
	}
}

func TestLoadConfig_ProviderTypeStandard_RejectsInvalidProviderIdentityFormat(t *testing.T) {
	// Same format rule as centralized (lowercase alphanumeric + hyphens) applies
	// when a standard provider chooses to set providerIdentity.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  providerType: "standard"
  providerIdentity: "dash scope!"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "must be lowercase alphanumeric") {
		t.Fatalf("expected providerIdentity format rejection, got: %v", err)
	}
}

func TestLoadConfig_ProviderTypeStandard_RejectsTeeMLVerifiability(t *testing.T) {
	// A standard provider is non-verifiable; it must not advertise a TEE mode that
	// would make clients attempt a verification the broker never backs.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  providerType: "standard"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "verifiability must be empty or 'standard'") {
		t.Fatalf("expected verifiability rejection, got: %v", err)
	}
}

func TestLoadConfig_ProviderTypeStandard_RequiresTargetURL(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  providerType: "standard"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "targetUrl is required") {
		t.Fatalf("expected targetUrl-required rejection, got: %v", err)
	}
}

// TestLoadConfig_VideoPoll_AllowsLargeMaxPollDuration is a regression test: MaxPollDuration no
// longer needs to stay under ZeroOutputRequestPruneThreshold — a still in-flight (pending/
// polling) VideoPollJob's Request row is excluded from PruneRequest's zero-output sweep
// unconditionally, regardless of age (see db.PruneRequest's doc comment) — so a value that
// would have tripped the old cross-field check must load cleanly.
func TestLoadConfig_VideoPoll_AllowsLargeMaxPollDuration(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
videoPoll:
  enabled: true
  maxPollDuration: "2h"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err != nil {
		t.Fatalf("expected a large videoPoll.maxPollDuration to load cleanly, got: %v", err)
	}
}

// TestLoadConfig_VideoPoll_RejectsLeaseWindowNotExceedingPollTimeout guards against the
// stale-lease-reclaim race a LeaseWindow <= PollRequestTimeout reopens (see
// VideoPollConfig.LeaseWindow's doc comment).
func TestLoadConfig_VideoPoll_RejectsLeaseWindowNotExceedingPollTimeout(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
videoPoll:
  enabled: true
  maxPollDuration: "20m"
  leaseWindow: "30s"
  pollRequestTimeout: "30s"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "leaseWindow") {
		t.Fatalf("expected videoPoll.leaseWindow rejection, got: %v", err)
	}
}

// TestLoadConfig_VideoPoll_ValidConfigPasses is the sibling happy-path check: sane values
// (matching config.GetConfig()'s own VideoPollConfig) must not trip either new gate.
func TestLoadConfig_VideoPoll_ValidConfigPasses(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
videoPoll:
  enabled: true
  maxPollDuration: "20m"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err != nil {
		t.Fatalf("expected valid videoPoll config to load cleanly, got: %v", err)
	}
}

// TestLoadConfig_VideoPoll_RejectsNonPositiveMaxPollDurationEvenWhenDisabled is a regression
// test for the remaining MaxPollDuration sanity check (must be positive): enforced regardless
// of videoPoll.enabled. deferVideoBillingToPoll (video.go) computes a VideoPollJob's ExpiresAt
// from MaxPollDuration no matter whether the scheduler is currently running, so a bad value
// accepted while disabled would only bite later, once an operator re-enables the scheduler.
func TestLoadConfig_VideoPoll_RejectsNonPositiveMaxPollDurationEvenWhenDisabled(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
videoPoll:
  enabled: false
  maxPollDuration: "-5m"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "maxPollDuration") {
		t.Fatalf("expected videoPoll.maxPollDuration rejection even with enabled=false, got: %v", err)
	}
}

// TestLoadConfig_VideoPoll_UnsetFieldsGetSaneDefaults is a regression test for loadConfig's
// VideoPoll defaulting: a config that mentions videoPoll only to flip enabled (or a bare
// zero-value Config passed to loadConfig directly, as many unrelated tests in this package do)
// must not trip the cross-field invariants on zero-valued fields — loadConfig fills sane
// defaults first, the same unset-field-gets-a-default pattern used for
// UserUsageStats/Reconciliation above.
func TestLoadConfig_VideoPoll_UnsetFieldsGetSaneDefaults(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("expected a config with no videoPoll block to load cleanly, got: %v", err)
	}
	if cfg.VideoPoll.MaxPollDuration != 20*time.Minute {
		t.Errorf("MaxPollDuration = %v, want 20m default", cfg.VideoPoll.MaxPollDuration)
	}
	if cfg.VideoPoll.LeaseWindow != 90*time.Second {
		t.Errorf("LeaseWindow = %v, want 90s default", cfg.VideoPoll.LeaseWindow)
	}
	if cfg.VideoPoll.PollRequestTimeout != 30*time.Second {
		t.Errorf("PollRequestTimeout = %v, want 30s default", cfg.VideoPoll.PollRequestTimeout)
	}
	if cfg.VideoPoll.MaxConcurrentPolls != 10 {
		t.Errorf("MaxConcurrentPolls = %d, want 10 default", cfg.VideoPoll.MaxConcurrentPolls)
	}
	if cfg.VideoPoll.PollInterval != 10*time.Second {
		t.Errorf("PollInterval = %v, want 10s default", cfg.VideoPoll.PollInterval)
	}
	if cfg.VideoPoll.ScanInterval != 5*time.Second {
		t.Errorf("ScanInterval = %v, want 5s default", cfg.VideoPoll.ScanInterval)
	}
	if cfg.VideoPoll.CleanupInterval != 5*time.Minute {
		t.Errorf("CleanupInterval = %v, want 5m default", cfg.VideoPoll.CleanupInterval)
	}
}

// TestLoadConfig_VideoPoll_RejectsNonPositiveScanCleanupPollIntervalsAndConcurrency is a
// regression test for a real crash risk: ScanInterval/CleanupInterval feed time.NewTicker
// directly (video_poll.go's runVideoPollScanner/runVideoPollCleanup), which panics on a
// non-positive duration in an unrecovered background goroutine — taking down the whole broker
// process, not just video polling. A negative MaxConcurrentPolls silently removes the GORM
// Limit clause entirely, defeating the documented bounded-concurrency guarantee. Table-driven:
// each bad field must be rejected independently.
//
// Deliberately does NOT test a zero value for any of these fields: 0 is this codebase's
// established "unset, use the default" sentinel for every VideoPollConfig duration/int field
// (same as MaxPollDuration/LeaseWindow/PollRequestTimeout) — see
// TestLoadConfig_VideoPoll_UnsetFieldsGetSaneDefaults, which already covers that a bare
// zero-value Config defaults all of them rather than erroring. Only a NEGATIVE value is a true
// misconfiguration here.
func TestLoadConfig_VideoPoll_RejectsNonPositiveScanCleanupPollIntervalsAndConcurrency(t *testing.T) {
	tests := []struct {
		name       string
		videoPoll  string
		wantErrSub string
	}{
		{
			name: "maxConcurrentPolls negative",
			videoPoll: `
videoPoll:
  enabled: true
  maxConcurrentPolls: -1
  pollInterval: "10s"
  maxPollDuration: "20m"
  scanInterval: "5s"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
  cleanupInterval: "5m"
`,
			wantErrSub: "maxConcurrentPolls",
		},
		{
			name: "pollInterval negative",
			videoPoll: `
videoPoll:
  enabled: true
  maxConcurrentPolls: 10
  pollInterval: "-10s"
  maxPollDuration: "20m"
  scanInterval: "5s"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
  cleanupInterval: "5m"
`,
			wantErrSub: "pollInterval",
		},
		{
			name: "scanInterval negative",
			videoPoll: `
videoPoll:
  enabled: true
  maxConcurrentPolls: 10
  pollInterval: "10s"
  maxPollDuration: "20m"
  scanInterval: "-5s"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
  cleanupInterval: "5m"
`,
			wantErrSub: "scanInterval",
		},
		{
			name: "cleanupInterval negative",
			videoPoll: `
videoPoll:
  enabled: true
  maxConcurrentPolls: 10
  pollInterval: "10s"
  maxPollDuration: "20m"
  scanInterval: "5s"
  leaseWindow: "90s"
  pollRequestTimeout: "30s"
  cleanupInterval: "-5m"
`,
			wantErrSub: "cleanupInterval",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
`+tt.videoPoll)
			t.Setenv("CONFIG_FILE", configPath)
			err := loadConfig(&Config{})
			if err == nil || !strings.Contains(err.Error(), tt.wantErrSub) {
				t.Fatalf("expected an error containing %q, got: %v", tt.wantErrSub, err)
			}
		})
	}
}

func TestLoadConfig_ProviderTypeStandard_AllowsModelPricing(t *testing.T) {
	// Multi-model pricing is supported for standard forwarders, same as centralized.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  providerType: "standard"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("standard multi-model should be allowed, got: %v", err)
	}
	if !cfg.Service.HasMultiModelPricing() {
		t.Fatal("expected multi-model pricing to be configured")
	}
}

func TestLoadConfig_CanonicalID_Valid(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "zai-org/GLM-5.1-FP8"
  canonicalId: "glm-5.1"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.Service.CanonicalID != "glm-5.1" {
		t.Errorf("expected canonicalId 'glm-5.1', got %q", cfg.Service.CanonicalID)
	}
}

func TestLoadConfig_ModelPricing_PerModelCanonicalID(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4o"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "zai-org/GLM-5.1-FP8"
      inputPrice: "100"
      outputPrice: "300"
      canonicalId: "glm-5.1"
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if got := cfg.Service.GetModelPricing("zai-org/GLM-5.1-FP8"); got == nil || got.CanonicalID != "glm-5.1" {
		t.Errorf("expected per-model canonicalId 'glm-5.1', got %+v", got)
	}
	// Per-model canonicalId is optional — the second entry omits it.
	if got := cfg.Service.GetModelPricing("gpt-4o"); got == nil || got.CanonicalID != "" {
		t.Errorf("expected empty canonicalId for gpt-4o, got %+v", got)
	}
}

func TestLoadConfig_ModelPricing_RejectsNamespacedCanonicalID(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "openai-proxy"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
      canonicalId: "openai/gpt-4o"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for namespaced per-model canonicalId, got nil")
	}
	if !strings.Contains(err.Error(), "canonicalId") {
		t.Errorf("error should mention canonicalId, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_AllowsSpeechToText(t *testing.T) {
	// Multi-model pricing is no longer chatbot-only; token-based modalities like
	// speech-to-text are supported (the request path resolves the model for all
	// of them).
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "speech-to-text"
  model: "whisper-1"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "whisper-1"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("speech-to-text multi-model should be allowed, got: %v", err)
	}
	if !cfg.Service.HasMultiModelPricing() {
		t.Fatal("expected multi-model pricing to be configured")
	}
	if cfg.Service.InputPrice != "10" || cfg.Service.OutputPrice != "30" {
		t.Errorf("expected on-chain native max (10/30), got (%s/%s)", cfg.Service.InputPrice, cfg.Service.OutputPrice)
	}
}

func TestLoadConfig_ModelPricing_RejectsUnwiredModality(t *testing.T) {
	// modelPricing is only honoured for chatbot / speech-to-text (the modalities
	// whose request path resolves the per-model id). text-to-image must be rejected
	// so the allowlist/per-model pricing aren't silently ignored.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "text-to-image"
  model: "dall-e-3"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "dall-e-3"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "service type") {
		t.Fatalf("expected unwired-modality rejection, got: %v", err)
	}
}

func TestLoadConfig_InjectBodyFields_RejectsNonChatbot(t *testing.T) {
	// injectBodyFields is only applied on the chatbot forward path, so a
	// non-chatbot service type must be rejected at load instead of silently
	// no-op'ing.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "text-to-image"
  model: "dall-e-3"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  injectBodyFields:
    provider:
      order: ["z-ai"]
      allow_fallbacks: true
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "injectBodyFields is only supported") {
		t.Fatalf("expected non-chatbot rejection, got: %v", err)
	}
}

func TestLoadConfig_InjectBodyFields_RejectsProtectedKey(t *testing.T) {
	// Overriding a broker-critical field (here, model) would break model
	// enforcement / billing, so it must be rejected at load.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  injectBodyFields:
    model: "some-cheaper-model"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "broker-critical field") {
		t.Fatalf("expected protected-key rejection, got: %v", err)
	}
}

func TestLoadConfig_InjectBodyFields_NormalizesNestedObject(t *testing.T) {
	// A nested-object value (OpenRouter's provider.max_price) decodes under
	// yaml.v2 as map[interface{}]interface{}, which json.Marshal rejects.
	// loadConfig must normalize it to map[string]interface{} so it loads clean
	// AND the stored map is JSON-serializable — otherwise it would fail every
	// chatbot request at marshal time.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  injectBodyFields:
    provider:
      order: ["z-ai"]
      allow_fallbacks: true
      max_price:
        prompt: "0.6"
        completion: "1.92"
    reasoning:
      enabled: false
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("nested-object injection should load after normalization, got: %v", err)
	}
	// The whole map must be JSON-serializable (the runtime injection path marshals it).
	if _, err := json.Marshal(cfg.Service.InjectBodyFields); err != nil {
		t.Fatalf("normalized inject map is not JSON-serializable: %v", err)
	}
	prov, ok := cfg.Service.InjectBodyFields["provider"].(map[string]interface{})
	if !ok {
		t.Fatalf("provider not normalized to map[string]interface{}, got %T", cfg.Service.InjectBodyFields["provider"])
	}
	mp, ok := prov["max_price"].(map[string]interface{})
	if !ok {
		t.Fatalf("max_price not normalized to map[string]interface{}, got %T", prov["max_price"])
	}
	if mp["prompt"] != "0.6" || mp["completion"] != "1.92" {
		t.Errorf("max_price values not preserved: %#v", mp)
	}
	reasoning, ok := cfg.Service.InjectBodyFields["reasoning"].(map[string]interface{})
	if !ok || reasoning["enabled"] != false {
		t.Errorf("reasoning not preserved: %#v", cfg.Service.InjectBodyFields["reasoning"])
	}
}

func TestLoadConfig_StripBodyFields_LoadsAndNormalizes(t *testing.T) {
	// A valid stripBodyFields list (with a blank entry and a duplicate) loads and
	// is normalized to a trimmed, de-duplicated list.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  stripBodyFields:
    - logprobs
    - top_logprobs
    - logprobs
    - "  "
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("valid stripBodyFields should load, got: %v", err)
	}
	want := []string{"logprobs", "top_logprobs"}
	if got := cfg.Service.StripBodyFields; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("stripBodyFields = %#v, want %#v (trimmed + de-duplicated)", got, want)
	}
}

func TestLoadConfig_StripBodyFields_RejectsNonChatbot(t *testing.T) {
	// stripBodyFields is only applied on the chatbot forward path, so a non-chatbot
	// service type must be rejected at load instead of silently no-op'ing.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "text-to-image"
  model: "dall-e-3"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  stripBodyFields:
    - logprobs
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "stripBodyFields is only supported") {
		t.Fatalf("expected non-chatbot rejection, got: %v", err)
	}
}

func TestLoadConfig_StripBodyFields_RejectsProtectedKey(t *testing.T) {
	// Stripping a broker-critical field (here, messages) would break the request /
	// billing, so it must be rejected at load.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  stripBodyFields:
    - messages
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "broker-critical field") {
		t.Fatalf("expected protected-key rejection, got: %v", err)
	}
}

// A dotted entry reaches inside its first segment, so a protected first segment
// is rejected the same as the bare key.
func TestLoadConfig_StripBodyFields_RejectsProtectedNestedKey(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  stripBodyFields:
    - stream_options.include_usage
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "broker-critical field") {
		t.Fatalf("expected protected-key rejection, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_USD(t *testing.T) {
	// USD-denominated multi-model pricing: each entry carries USD-per-1M prices,
	// and the service-level USD price is set to the max over models so the price
	// feed advertises an on-chain ceiling covering every served model.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "qwen-plus"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
  modelPricing:
    - model: "qwen-max"
      inputPriceUSDPerMillionTokens: "1.6"
      outputPriceUSDPerMillionTokens: "6.4"
    - model: "qwen-plus"
      inputPriceUSDPerMillionTokens: "0.4"
      outputPriceUSDPerMillionTokens: "1.2"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("USD multi-model should be allowed, got: %v", err)
	}
	if cfg.Service.InputPriceUSDPerMillionTokens != "1.6" || cfg.Service.OutputPriceUSDPerMillionTokens != "6.4" {
		t.Errorf("expected service-level USD max (1.6/6.4), got (%s/%s)",
			cfg.Service.InputPriceUSDPerMillionTokens, cfg.Service.OutputPriceUSDPerMillionTokens)
	}
	if got := cfg.Service.GetModelPricing("qwen-max"); got == nil || got.InputPriceUSDPerMillionTokens != "1.6" {
		t.Errorf("expected qwen-max USD entry, got %+v", got)
	}
}

func TestLoadConfig_ModelPricing_USDRejectsNativeFields(t *testing.T) {
	// Under USD denomination, per-model entries must use the USD price fields.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  priceDenomination: "USD"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "USD price fields") {
		t.Fatalf("expected 'USD price fields' error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_Wildcard(t *testing.T) {
	// A wildcard ("*") entry serves any requested model; the default service.model
	// need not be explicitly listed, and the on-chain native max covers "*".
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "qwen-plus"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  modelPricing:
    - model: "qwen-max"
      inputPrice: "160"
      outputPrice: "640"
    - model: "*"
      inputPrice: "200"
      outputPrice: "800"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("wildcard multi-model should be allowed, got: %v", err)
	}
	if !cfg.Service.HasWildcardModel() {
		t.Fatal("expected wildcard model to be detected")
	}
	// Unlisted models are allowed and resolve to the wildcard entry.
	if !cfg.Service.IsModelAllowed("some-unlisted-model") {
		t.Error("wildcard should allow unlisted models")
	}
	if got := cfg.Service.GetModelPricing("some-unlisted-model"); got == nil || got.InputPrice != "200" {
		t.Errorf("unlisted model should resolve to wildcard pricing (200), got %+v", got)
	}
	// On-chain native max covers the wildcard ceiling.
	if cfg.Service.InputPrice != "200" || cfg.Service.OutputPrice != "800" {
		t.Errorf("expected on-chain max (200/800), got (%s/%s)", cfg.Service.InputPrice, cfg.Service.OutputPrice)
	}
}

func TestLoadConfig_ModelPricing_RejectsWildcardDefaultModel(t *testing.T) {
	// service.model is forwarded upstream verbatim for model-less requests, so it
	// must be a concrete id, never the "*" pricing sentinel (which the allowlist
	// rejects). A wildcard *entry* is still fine; a wildcard *default model* is not.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "*"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  modelPricing:
    - model: "*"
      inputPrice: "200"
      outputPrice: "800"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "service.model") {
		t.Fatalf("expected rejection of wildcard service.model, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_PerModelTiersMax(t *testing.T) {
	// Per-model tiers feed the on-chain max: the ceiling must reflect the highest
	// tier multiplier so SDK pre-funding covers the worst-case tiered price.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "qwen-max"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  modelPricing:
    - model: "qwen-max"
      inputPrice: "100"
      outputPrice: "200"
      tiers:
        - { maxInputTokens: 32000, inputMultiplier: 1, outputMultiplier: 1 }
        - { maxInputTokens: 0, inputMultiplier: 3, outputMultiplier: 2 }
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("per-model tiers should be allowed, got: %v", err)
	}
	// max input = 100 * 3, max output = 200 * 2
	if cfg.Service.InputPrice != "300" || cfg.Service.OutputPrice != "400" {
		t.Errorf("expected tier-adjusted on-chain max (300/400), got (%s/%s)", cfg.Service.InputPrice, cfg.Service.OutputPrice)
	}
}

func TestLoadConfig_ModelPricing_RequiresModelInList(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "openai-proxy"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "service.model") {
		t.Fatalf("expected service.model-membership error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_RejectsModelAliases(t *testing.T) {
	// SERVICE-LEVEL modelAliases is never consulted by the multi-model path
	// (which resolves per entry); per-model aliases go on the modelPricing entry
	// instead. Configuring it at the service level alongside modelPricing must
	// fail at load time rather than silently ignore the aliases.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  modelAliases: ["gpt4o-legacy"]
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "modelAliases") {
		t.Fatalf("expected modelAliases-not-supported error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_RejectsUpstreamModel(t *testing.T) {
	// SERVICE-LEVEL upstreamModel rewrites incoming→upstream for the single-model
	// path only; the multi-model path rewrites per entry, so per-model upstream
	// goes on the modelPricing entry instead. Configuring it at the service level
	// alongside modelPricing must fail at load time rather than be silently ignored.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  upstreamModel: "openai/gpt-4o"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "upstreamModel") {
		t.Fatalf("expected upstreamModel-not-supported error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_PerModelModelInfo(t *testing.T) {
	// Per-model modelInfo is surfaced per entry; an entry without its own block
	// falls back to the service-level modelInfo at render time (validated here:
	// the per-entry block is stored on the entry, the bare entry keeps nil).
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelInfo:
    name: "Service Default"
    description: "service-level fallback"
    contextLength: 8192
    architecture:
      modality: "text->text"
      inputModalities: ["text"]
      outputModalities: ["text"]
    supportedParameters: ["temperature"]
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
      modelInfo:
        name: "GPT-4o"
        description: "OpenAI flagship"
        contextLength: 128000
        architecture:
          modality: "text->text"
          inputModalities: ["text", "image"]
          outputModalities: ["text"]
        supportedParameters: ["temperature", "top_p"]
    - model: "gpt-4o-mini"
      inputPrice: "1"
      outputPrice: "3"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("per-model modelInfo should be allowed, got: %v", err)
	}
	if got := cfg.Service.GetModelPricing("gpt-4o"); got == nil || got.ModelInfo == nil || got.ModelInfo.ContextLength != 128000 {
		t.Errorf("expected gpt-4o to carry its own modelInfo (contextLength 128000), got %+v", got)
	}
	// The bare entry keeps nil; render falls back to service-level modelInfo.
	if got := cfg.Service.GetModelPricing("gpt-4o-mini"); got == nil || got.ModelInfo != nil {
		t.Errorf("expected gpt-4o-mini to have no per-model modelInfo (falls back at render), got %+v", got)
	}
}

func TestLoadConfig_ModelPricing_RejectsIncompleteModelInfo(t *testing.T) {
	// A per-model modelInfo that is present but missing a required field (here
	// architecture) must fail at load time — a half-described model would
	// advertise a misleading capability set in /v1/models.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "gpt-4o"
      inputPrice: "10"
      outputPrice: "30"
      modelInfo:
        name: "GPT-4o"
        description: "missing architecture"
        contextLength: 128000
        supportedParameters: ["temperature"]
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "modelInfo") {
		t.Fatalf("expected incomplete per-model modelInfo to be rejected, got: %v", err)
	}
}

func TestLoadConfig_CanonicalID_RejectsNamespaced(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "zai-org/GLM-5.1-FP8"
  canonicalId: "zai-org/glm-5.1"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for namespaced canonicalId, got nil")
	}
	if !strings.Contains(err.Error(), "canonicalId") {
		t.Errorf("error should mention canonicalId, got: %v", err)
	}
}

func TestLoadConfig_CanonicalID_RejectsUppercase(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "zai-org/GLM-5.1-FP8"
  canonicalId: "GLM-5.1"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err == nil {
		t.Fatal("expected error for uppercase canonicalId, got nil")
	}
}

func TestLoadConfig_CanonicalID_EmptyOK(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "zai-org/GLM-5.1-FP8"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.Service.CanonicalID != "" {
		t.Errorf("expected empty canonicalId, got %q", cfg.Service.CanonicalID)
	}
}

func TestLoadConfig_ProviderTypeCentralized(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://api.openai.com"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  providerType: "centralized"
  providerIdentity: "openai"
  additionalSecret:
    Authorization: "Bearer sk-test"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	if cfg.Service.ProviderType != "centralized" {
		t.Errorf("expected providerType 'centralized', got %q", cfg.Service.ProviderType)
	}
	if cfg.Service.ProviderIdentity != "openai" {
		t.Errorf("expected providerIdentity 'openai', got %q", cfg.Service.ProviderIdentity)
	}
	if !cfg.Service.TargetSeparated {
		t.Error("expected TargetSeparated=true for centralized provider")
	}
	if !cfg.Service.IsCentralized() {
		t.Error("IsCentralized() should return true")
	}
}

func TestLoadConfig_ProviderNameAndCountry(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://api.openai.com"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  providerType: "centralized"
  providerIdentity: "alibaba"
  providerName: "Aliyun (CN)"
  providerCountry: "cn"
  additionalSecret:
    Authorization: "Bearer sk-test"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	// providerName is freeform and preserved as-is (brand casing kept).
	if cfg.Service.ProviderName != "Aliyun (CN)" {
		t.Errorf("expected providerName 'Aliyun (CN)', got %q", cfg.Service.ProviderName)
	}
	// providerCountry is normalized to uppercase.
	if cfg.Service.ProviderCountry != "CN" {
		t.Errorf("expected providerCountry 'CN' (uppercased), got %q", cfg.Service.ProviderCountry)
	}
	// providerIdentity stays lowercase regardless of the display name.
	if cfg.Service.ProviderIdentity != "alibaba" {
		t.Errorf("expected providerIdentity 'alibaba', got %q", cfg.Service.ProviderIdentity)
	}
}

func TestLoadConfig_InvalidProviderCountry(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://api.openai.com"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  providerType: "centralized"
  providerIdentity: "openai"
  providerCountry: "USA"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for invalid providerCountry")
	}
	if !strings.Contains(err.Error(), "providerCountry must be a two-letter") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestLoadConfig_CentralizedMissingIdentity(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://api.openai.com"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  providerType: "centralized"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for centralized without providerIdentity")
	}
	if !strings.Contains(err.Error(), "providerIdentity is required") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestLoadConfig_CentralizedRejectsHTTP(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://api.openai.com"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  providerType: "centralized"
  providerIdentity: "openai"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for centralized provider with HTTP targetUrl")
	}
	if !strings.Contains(err.Error(), "must use HTTPS") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestLoadConfig_TargetTLSProxyAllowsHTTPTarget: a protocol-translation sidecar
// inside the broker's own CVM is reached over plaintext HTTP by construction, and
// it — not the broker — makes the vendor TLS connection. Requiring HTTPS on that
// hop is what previously forced every translated provider down to providerType
// 'standard' (no verification at all).
func TestLoadConfig_TargetTLSProxyAllowsHTTPTarget(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "https://example.com"
  targetUrl: "http://0g-minimax-video-translator:8090"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "video-generation"
  model: "MiniMax-H3"
  verifiability: "TeeML"
  providerType: "centralized"
  providerIdentity: "minimax"
  targetTLSProxy: true
  upstreamDomain: "api.minimax.io"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("targetTLSProxy should waive the HTTPS requirement: %v", err)
	}
	if !cfg.Service.TargetTLSProxy {
		t.Error("targetTLSProxy was not loaded")
	}
}

// TestLoadConfig_TargetTLSProxyRejectedForNonCentralized: nothing outside the
// centralized routing proof reads the sidecar's report, so an operator who set
// this elsewhere is expecting verification they would not be getting.
func TestLoadConfig_TargetTLSProxyRejectedForNonCentralized(t *testing.T) {
	for _, providerType := range []string{"standard", "decentralized"} {
		t.Run(providerType, func(t *testing.T) {
			configPath := writeTestConfig(t, `
service:
  servingUrl: "https://example.com"
  targetUrl: "http://0g-minimax-video-translator:8090"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "test"
  providerType: "`+providerType+`"
  targetTLSProxy: true
  upstreamDomain: "api.minimax.io"
`)
			t.Setenv("CONFIG_FILE", configPath)

			cfg := &Config{}
			err := loadConfig(cfg)
			if err == nil {
				t.Fatalf("expected targetTLSProxy to be rejected for providerType %q", providerType)
			}
			if !strings.Contains(err.Error(), "targetTLSProxy") {
				t.Errorf("unexpected error message: %v", err)
			}
		})
	}
}

// TestLoadConfig_TargetTLSProxyRequiresInEnclaveTarget: the flag makes the broker
// sign a fingerprint some OTHER process reported, so "which process" is the whole
// security question. An external target is not merely unsupported — it is strictly
// worse than not setting the flag, since the broker then ignores its own resp.TLS
// in favour of a header that host writes.
func TestLoadConfig_TargetTLSProxyRequiresInEnclaveTarget(t *testing.T) {
	tests := []struct {
		name      string
		targetURL string
		wantErr   string
	}{
		{name: "compose service name", targetURL: "http://0g-minimax-video-translator:8090"},
		{name: "loopback", targetURL: "http://127.0.0.1:8090"},
		{name: "localhost", targetURL: "http://localhost:8090"},
		{name: "private range", targetURL: "http://10.1.2.3:8090"},
		{name: "https vendor endpoint", targetURL: "https://api.minimax.io", wantErr: "plaintext 'http://' targetUrl"},
		{name: "public dns host", targetURL: "http://api.minimax.io", wantErr: "public DNS host"},
		{name: "routable ip", targetURL: "http://93.184.216.34:8090", wantErr: "routable address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := writeTestConfig(t, `
service:
  servingUrl: "https://example.com"
  targetUrl: "`+tt.targetURL+`"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "video-generation"
  model: "test"
  providerType: "centralized"
  providerIdentity: "minimax"
  targetTLSProxy: true
  upstreamDomain: "api.minimax.io"
`)
			t.Setenv("CONFIG_FILE", configPath)

			cfg := &Config{}
			err := loadConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected %s to be accepted as an in-CVM target: %v", tt.targetURL, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected %s to be rejected", tt.targetURL)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not mention %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestLoadConfig_TargetTLSProxyRestrictedToVideo: only video-generation gates its
// ZG-Res-Key advertisement on the proof being producible, and under this flag a
// 200 with no fingerprint is routine — so any other modality would hand clients a
// signature handle that can only 404. Fail closed until that path is wired.
func TestLoadConfig_TargetTLSProxyRestrictedToVideo(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "https://example.com"
  targetUrl: "http://0g-shim:8090"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "test"
  providerType: "centralized"
  providerIdentity: "minimax"
  targetTLSProxy: true
  upstreamDomain: "api.minimax.io"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected targetTLSProxy to be rejected for a non-video service type")
	}
	if !strings.Contains(err.Error(), "video-generation") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestValidateInEnclaveTarget_BypassShapes exercises the URL forms that would let a
// routable host masquerade as an in-CVM sidecar. This check is what keeps
// targetTLSProxy's trust story honest — if any of these start passing, the broker
// would sign a fingerprint reported by a host outside its own enclave.
// TestLoadConfig_UpstreamDomainRequiredWithTargetTLSProxy: without it the routing
// proof carries a certificate fingerprint and /v1/models offers no host to check it
// against — provider_identity alone is not enough, since one vendor can front
// several endpoints with different certificates (MiniMax serves both api.minimax.io
// and api.minimaxi.com). A proof nobody can falsify is not verification.
func TestLoadConfig_UpstreamDomainRequiredWithTargetTLSProxy(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "https://example.com"
  targetUrl: "http://0g-minimax-video-translator:8090"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "video-generation"
  model: "MiniMax-H3"
  providerType: "centralized"
  providerIdentity: "minimax"
  targetTLSProxy: true
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected targetTLSProxy without upstreamDomain to be rejected")
	}
	if !strings.Contains(err.Error(), "upstreamDomain is required") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestLoadConfig_UpstreamDomainRejectedWithoutTargetTLSProxy: on a direct
// connection targetUrl already names the vendor, so this field could only publish a
// domain the broker does not actually dial.
func TestLoadConfig_UpstreamDomainRejectedWithoutTargetTLSProxy(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "https://example.com"
  targetUrl: "https://api.minimax.io"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "MiniMax-Text"
  providerType: "centralized"
  providerIdentity: "minimax"
  upstreamDomain: "api.minimax.io"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected upstreamDomain without targetTLSProxy to be rejected")
	}
	if !strings.Contains(err.Error(), "only supported alongside") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestValidateUpstreamDomain pins the shape: this value is published verbatim as
// serving_domain and a verifier fetches exactly that host's certificate, so it has
// to be a hostname and nothing else. An IP is rejected because a certificate's
// meaning here comes from the hostname check, which an IP cannot carry.
func TestValidateUpstreamDomain(t *testing.T) {
	rejected := []string{
		"",                       // empty
		"https://api.minimax.io", // scheme
		"api.minimax.io:443",     // port
		"api.minimax.io/v2",      // path
		"user@api.minimax.io",    // userinfo
		"93.184.216.34",          // IPv4
		"::1",                    // IPv6
		"minimax",                // single label, not an FQDN
		"api..minimax.io",        // empty label
		"-api.minimax.io",        // leading hyphen
	}
	for _, d := range rejected {
		if err := validateUpstreamDomain(d); err == nil {
			t.Errorf("accepted %q as an upstream domain", d)
		}
	}

	accepted := []string{
		"api.minimax.io",
		"api.minimaxi.com",
		"dashscope-intl.aliyuncs.com",
		"API.MINIMAX.IO", // case is not the operator's problem
	}
	for _, d := range accepted {
		if err := validateUpstreamDomain(d); err != nil {
			t.Errorf("rejected legitimate upstream domain %q: %v", d, err)
		}
	}
}

func TestValidateInEnclaveTarget_BypassShapes(t *testing.T) {
	rejected := []string{
		"http://user@api.minimax.io/",              // userinfo hiding a public host
		"http://api.minimax.io./",                  // trailing-dot FQDN
		"http://API.MINIMAX.IO",                    // uppercase public host
		"http://[2001:4860:4860::8888]:80",         // routable IPv6
		"http://8.8.8.8",                           // routable IPv4
		"http://api.minimax.io:8090",               // public host on a sidecar-shaped port
		"https://0g-minimax-video-translator:8090", // right host, TLS hop the broker can't witness
		"//0g-shim:8090",                           // scheme-relative
		"0g-shim:8090",                             // no scheme (parses as scheme "0g-shim")
		"",                                         // empty
	}
	for _, target := range rejected {
		if err := validateInEnclaveTarget(target); err == nil {
			t.Errorf("accepted %q as an in-CVM target", target)
		}
	}

	accepted := []string{
		"http://0g-minimax-video-translator:8090", // the documented shape
		"http://localhost:8090",
		"http://127.0.0.1:8090",
		"http://[::1]:8090",
		"http://10.0.0.5:8090",
		"http://172.16.3.4:8090",
		"http://192.168.1.9:8090",
		"HTTP://0g-shim:8090", // scheme case is not the operator's problem
	}
	for _, target := range accepted {
		if err := validateInEnclaveTarget(target); err != nil {
			t.Errorf("rejected legitimate in-CVM target %q: %v", target, err)
		}
	}
}

func TestLoadConfig_InvalidProviderType(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "test"
  verifiability: "TeeML"
  providerType: "invalid"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for invalid providerType")
	}
	if !strings.Contains(err.Error(), "must be 'decentralized', 'centralized', 'standard', or 'spml'") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestLoadConfig_USDPriceDenomination(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
priceFeed:
  sources: ["coingecko", "binance"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if !cfg.Service.IsUSDDenominated() {
		t.Error("expected IsUSDDenominated()=true")
	}
	if cfg.PriceFeed.MinQuorum != 2 {
		t.Errorf("MinQuorum default = %d, want 2 (two sources)", cfg.PriceFeed.MinQuorum)
	}
	if cfg.PriceFeed.MinOnChainUpdateBps != 100 {
		t.Errorf("MinOnChainUpdateBps default = %d, want 100", cfg.PriceFeed.MinOnChainUpdateBps)
	}
}

func TestLoadConfig_USDStalenessThresholdDefault(t *testing.T) {
	// With stalenessThreshold unset, the config loader applies 3×
	// UpdateInterval — so the staleness window scales naturally with
	// whatever refresh cadence the operator chose.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "30m"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	want := 90 * time.Minute // 3 × 30m
	if cfg.PriceFeed.StalenessThreshold != want {
		t.Errorf("StalenessThreshold default = %s, want %s (3× updateInterval)", cfg.PriceFeed.StalenessThreshold, want)
	}
}

func TestLoadConfig_USDMissingPrices(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "inputPriceUSDPerMillionTokens") {
		t.Errorf("expected error about missing inputPriceUSDPerMillionTokens, got %v", err)
	}
}

func TestLoadConfig_USDRejectsNativePrice(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPrice: "1000"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	// Must specifically call out the NATIVE fields (inputPrice /
	// outputPrice) as the offender — the sibling check has the same
	// "must be empty" wording, so a loose substring match wouldn't
	// catch a regression that swaps the two checks.
	if err == nil {
		t.Fatal("expected error for native inputPrice with USD denomination")
	}
	msg := err.Error()
	if !strings.Contains(msg, "service.inputPrice") && !strings.Contains(msg, "service.outputPrice") {
		t.Errorf("expected error naming service.inputPrice / service.outputPrice, got %q", msg)
	}
	if !strings.Contains(msg, "USD") {
		t.Errorf("expected error to reference USD denomination, got %q", msg)
	}
}

func TestLoadConfig_NativeRejectsUSDPrice(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  inputPriceUSDPerMillionTokens: "0.50"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil {
		t.Fatal("expected error for USD inputPriceUSDPerMillionTokens under NATIVE denomination")
	}
	msg := err.Error()
	if !strings.Contains(msg, "service.inputPriceUSDPerMillionTokens") && !strings.Contains(msg, "service.outputPriceUSDPerMillionTokens") {
		t.Errorf("expected error naming service.inputPriceUSDPerMillionTokens / service.outputPriceUSDPerMillionTokens, got %q", msg)
	}
	if !strings.Contains(msg, "NATIVE") {
		t.Errorf("expected error to reference NATIVE denomination, got %q", msg)
	}
}

func TestLoadConfig_USDInvalidDenomination(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "eur"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "priceDenomination") {
		t.Errorf("expected error about invalid priceDenomination, got %v", err)
	}
}

func TestLoadConfig_USDMalformedPrice(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0,50"
  outputPriceUSDPerMillionTokens: "1.50"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "inputPriceUSDPerMillionTokens") {
		t.Errorf("expected error about malformed inputPriceUSDPerMillionTokens, got %v", err)
	}
}

func TestLoadConfig_USDNegativePrice(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "-1.50"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "non-negative") {
		t.Errorf("expected error about negative outputPriceUSDPerMillionTokens, got %v", err)
	}
}

func TestLoadConfig_USDEmptySources(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "sources") {
		t.Errorf("expected error about empty priceFeed.sources, got %v", err)
	}
}

func TestLoadConfig_USDImagePerImage(t *testing.T) {
	// USD image service: operator gives outputPriceUSDPerImage; loadConfig
	// normalizes it into the per-1M-unit USD representation (×1e6) with the input
	// side fixed at 0, so the shared USD pipeline prices it unchanged.
	for _, svcType := range []string{"text-to-image", "image-editing"} {
		t.Run(svcType, func(t *testing.T) {
			configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "`+svcType+`"
  model: "stable-diffusion-xl"
  verifiability: "TeeML"
  priceDenomination: "USD"
  outputPriceUSDPerImage: "0.04"
priceFeed:
  sources: ["coingecko"]
`)
			t.Setenv("CONFIG_FILE", configPath)

			cfg := &Config{}
			if err := loadConfig(cfg); err != nil {
				t.Fatalf("loadConfig failed: %v", err)
			}
			if cfg.Service.OutputPriceUSDPerImage != "0.04" {
				t.Errorf("raw per-image preserved: got %q want 0.04", cfg.Service.OutputPriceUSDPerImage)
			}
			if cfg.Service.OutputPriceUSDPerMillionTokens != "40000" {
				t.Errorf("normalized output: got %q want 40000", cfg.Service.OutputPriceUSDPerMillionTokens)
			}
			if cfg.Service.InputPriceUSDPerMillionTokens != "0" {
				t.Errorf("input side: got %q want 0", cfg.Service.InputPriceUSDPerMillionTokens)
			}
		})
	}
}

func TestLoadConfig_USDImageRequiresPerImage(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "text-to-image"
  model: "stable-diffusion-xl"
  verifiability: "TeeML"
  priceDenomination: "USD"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "outputPriceUSDPerImage is required") {
		t.Errorf("expected error about required outputPriceUSDPerImage, got %v", err)
	}
}

func TestLoadConfig_USDImageRejectsPerMillion(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "text-to-image"
  model: "stable-diffusion-xl"
  verifiability: "TeeML"
  priceDenomination: "USD"
  outputPriceUSDPerImage: "0.04"
  outputPriceUSDPerMillionTokens: "40000"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "use service.outputPriceUSDPerImage") {
		t.Errorf("expected error rejecting per-1M-token fields for image service, got %v", err)
	}
}

func TestLoadConfig_USDPerImageRejectedForNonImage(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
  outputPriceUSDPerImage: "0.04"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "only valid for image service types") {
		t.Errorf("expected error rejecting outputPriceUSDPerImage for chatbot, got %v", err)
	}
}

// TestLoadConfig_USDEmbeddingInputOnly is the embedding analog of
// TestLoadConfig_USDImagePerImage: a USD embedding service needs only
// inputPriceUSDPerMillionTokens (embedding has no completion/output side to
// price) — outputPriceUSDPerMillionTokens must NOT be required, unlike the
// generic token-priced branch (chatbot etc.), which requires both.
func TestLoadConfig_USDEmbeddingInputOnly(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "embedding"
  model: "qwen3.7-text-embedding"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.Service.InputPriceUSDPerMillionTokens != "0.50" {
		t.Errorf("input side: got %q want 0.50", cfg.Service.InputPriceUSDPerMillionTokens)
	}
	if cfg.Service.OutputPriceUSDPerMillionTokens != "0" {
		t.Errorf("output side normalized: got %q want 0", cfg.Service.OutputPriceUSDPerMillionTokens)
	}
}

// TestLoadConfig_USDEmbeddingRequiresInput mirrors
// TestLoadConfig_USDImageRequiresPerImage: without inputPriceUSDPerMillionTokens
// there is nothing to bill, so load must fail loud rather than silently price
// the model at some default.
func TestLoadConfig_USDEmbeddingRequiresInput(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "embedding"
  model: "qwen3.7-text-embedding"
  verifiability: "TeeML"
  priceDenomination: "USD"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "inputPriceUSDPerMillionTokens is required") {
		t.Errorf("expected error about required inputPriceUSDPerMillionTokens, got %v", err)
	}
}

// TestLoadConfig_USDEmbeddingRejectsOutput is the regression guard for the
// review finding this fixes: before this carve-out, a USD embedding service
// fell into the generic branch requiring BOTH input and output per-1M-token
// prices, forcing an operator to invent a meaningless output price for a
// dimension updateEmbeddingWithUsage never bills — one that would then be
// published on-chain by the price processor. Now it must be rejected outright
// rather than silently accepted and ignored.
func TestLoadConfig_USDEmbeddingRejectsOutput(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "embedding"
  model: "qwen3.7-text-embedding"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "outputPriceUSDPerMillionTokens must be empty") {
		t.Errorf("expected error rejecting outputPriceUSDPerMillionTokens for embedding, got %v", err)
	}
}

func TestLoadConfig_NativeRejectsPerImage(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "text-to-image"
  model: "stable-diffusion-xl"
  verifiability: "TeeML"
  outputPrice: "5000000000000"
  outputPriceUSDPerImage: "0.04"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "outputPriceUSDPerImage is only valid when priceDenomination is") {
		t.Errorf("expected error rejecting outputPriceUSDPerImage under NATIVE, got %v", err)
	}
}

func TestLoadConfig_USDPerSecond_SingleModelVideo(t *testing.T) {
	// USD single-model video (no modelPricing): operator gives
	// outputPriceUSDPerSecond; loadConfig normalizes it into the per-1M-unit
	// representation the shared USD pipeline consumes (×1e6), input side 0.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
  outputPriceUSDPerSecond: "0.02"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("USD single-model video should be allowed, got: %v", err)
	}
	if cfg.Service.OutputPriceUSDPerSecond != "0.02" {
		t.Errorf("raw per-second preserved: got %q want 0.02", cfg.Service.OutputPriceUSDPerSecond)
	}
	if cfg.Service.OutputPriceUSDPerMillionTokens != "20000" {
		t.Errorf("normalized output: got %q want 20000", cfg.Service.OutputPriceUSDPerMillionTokens)
	}
	if cfg.Service.InputPriceUSDPerMillionTokens != "0" {
		t.Errorf("normalized input: got %q want 0", cfg.Service.InputPriceUSDPerMillionTokens)
	}
}

func TestLoadConfig_USDPerSecond_RequiredForSingleModelVideo(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "outputPriceUSDPerSecond is required") {
		t.Errorf("expected error requiring outputPriceUSDPerSecond for single-model USD video, got %v", err)
	}
}

func TestLoadConfig_USDPerSecond_RejectsPerMillionTokensForVideo(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0"
  outputPriceUSDPerMillionTokens: "20000"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "use service.outputPriceUSDPerSecond") {
		t.Errorf("expected error rejecting per-1M-token USD fields for single-model video, got %v", err)
	}
}

func TestLoadConfig_USDPerSecond_RejectedForNonVideo(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  type: "chatbot"
  model: "gpt-4"
  verifiability: "TeeML"
  priceDenomination: "USD"
  inputPriceUSDPerMillionTokens: "0.50"
  outputPriceUSDPerMillionTokens: "1.50"
  outputPriceUSDPerSecond: "0.02"
priceFeed:
  sources: ["coingecko"]
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "outputPriceUSDPerSecond is only valid for service type") {
		t.Errorf("expected error rejecting outputPriceUSDPerSecond for chatbot, got %v", err)
	}
}

func TestLoadConfig_USDPerSecond_RejectedWhenModelPricingConfigured(t *testing.T) {
	// A video service with modelPricing carries USD prices per-entry
	// (ModelPricingEntry.OutputPriceUSDPerSecond); the service-level field is
	// meaningless there and must be rejected rather than silently ignored.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
  outputPriceUSDPerSecond: "0.02"
  modelPricing:
    - model: "wan2.7"
      outputPriceUSDPerSecond: "0.02"
      billing:
        mode: "per_video_second"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "not valid alongside service.modelPricing") {
		t.Errorf("expected error rejecting service-level outputPriceUSDPerSecond alongside modelPricing, got %v", err)
	}
}

func TestLoadConfig_USDPerSecond_RejectedForChatbotWithModelPricing(t *testing.T) {
	// Regression: a stray service.outputPriceUSDPerSecond on a chatbot service
	// must be rejected with the generic "only valid for service type
	// video-generation" message, not the video-specific "not valid alongside
	// service.modelPricing" wording — chatbot modelPricing entries never carry
	// outputPriceUSDPerSecond in the first place, so that message would be
	// factually wrong here (the field is invalid regardless of modelPricing).
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "gpt-4o"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  priceDenomination: "USD"
  outputPriceUSDPerSecond: "0.02"
  modelPricing:
    - model: "gpt-4o"
      inputPriceUSDPerMillionTokens: "0.50"
      outputPriceUSDPerMillionTokens: "1.50"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "only valid for service type 'video-generation'") {
		t.Errorf("expected the generic video-only rejection, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "not valid alongside service.modelPricing") {
		t.Errorf("chatbot must not get the video-specific 'alongside modelPricing' message, got %v", err)
	}
}

func TestLoadConfig_NativeRejectsPerSecond(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  verifiability: "TeeML"
  outputPrice: "5000000000000"
  outputPriceUSDPerSecond: "0.02"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	err := loadConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "outputPriceUSDPerSecond is only valid when priceDenomination is") {
		t.Errorf("expected error rejecting outputPriceUSDPerSecond under NATIVE, got %v", err)
	}
}

func TestService_IsCentralized(t *testing.T) {
	tests := []struct {
		name         string
		providerType string
		want         bool
	}{
		{"empty defaults to decentralized", "", false},
		{"decentralized", "decentralized", false},
		{"centralized", "centralized", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{ProviderType: tt.providerType}
			if got := s.IsCentralized(); got != tt.want {
				t.Errorf("IsCentralized() = %v, want %v", got, tt.want)
			}
		})
	}
}

// ==========================================================================
// AllowTokenBilledSpeechToText startup gate
//
// Boot-time guard for the #530 schema-discriminator window: deploying a
// known token-billed STT model without explicit operator opt-in is fail-stop
// at loadConfig, not a per-request log line.
// ==========================================================================

func TestLoadConfig_TokenBilledSTT_BlockedByDefault(t *testing.T) {
	for _, model := range []string{"gpt-4o-transcribe", "gpt-4o-mini-transcribe", "openai/gpt-4o-transcribe"} {
		t.Run(model, func(t *testing.T) {
			configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "speech-to-text"
  model: "`+model+`"
  verifiability: "TeeML"
`)
			t.Setenv("CONFIG_FILE", configPath)

			cfg := &Config{}
			err := loadConfig(cfg)
			if err == nil {
				t.Fatal("expected token-billed STT to be blocked by default, got nil")
			}
			// Error must name the issue so the operator can find the schema
			// work without grepping the codebase.
			if !strings.Contains(err.Error(), "#530") {
				t.Errorf("error should reference #530, got: %v", err)
			}
			if !strings.Contains(err.Error(), "allowTokenBilledSpeechToText") {
				t.Errorf("error should name the config flag operators have to flip, got: %v", err)
			}
		})
	}
}

func TestLoadConfig_TokenBilledSTT_AllowedWhenFlagSet(t *testing.T) {
	configPath := writeTestConfig(t, `
allowTokenBilledSpeechToText: true
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "speech-to-text"
  model: "gpt-4o-transcribe"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig with allowTokenBilledSpeechToText=true should pass, got: %v", err)
	}
	if !cfg.AllowTokenBilledSpeechToText {
		t.Error("AllowTokenBilledSpeechToText should be true after parse")
	}
}

func TestLoadConfig_WhisperSTT_NeverGated(t *testing.T) {
	// Whisper services should never trip the gate regardless of flag value,
	// since they don't emit token-shape usage.
	for _, model := range []string{"whisper-1", "whisper-large-v3", "openai/whisper-large-v3"} {
		t.Run(model, func(t *testing.T) {
			configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "speech-to-text"
  model: "`+model+`"
  verifiability: "TeeML"
`)
			t.Setenv("CONFIG_FILE", configPath)

			cfg := &Config{}
			if err := loadConfig(cfg); err != nil {
				t.Fatalf("whisper STT should not be gated, got error: %v", err)
			}
		})
	}
}

func TestLoadConfig_TokenBilledModel_OutsideSTTService_NotGated(t *testing.T) {
	// The gate is scoped to service.type=="speech-to-text". A non-STT service
	// (e.g. chatbot) running a model with a name that happens to look like an
	// STT model should not trip the gate — the conflation we're protecting
	// against is specifically requests.input_count in the speech_to_text lane.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://backend:8000"
  inputPrice: "1000"
  outputPrice: "2000"
  type: "chatbot"
  model: "gpt-4o-transcribe"
  verifiability: "TeeML"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("non-STT service should not trip the STT gate, got: %v", err)
	}
}

func TestTokenBilledSTTCanonicalName(t *testing.T) {
	tests := []struct {
		name string
		svc  *Service
		want string
	}{
		{"empty", &Service{}, ""},
		{"whisper model", &Service{ModelType: "whisper-large-v3"}, ""},
		{"bare gpt-4o-transcribe", &Service{ModelType: "gpt-4o-transcribe"}, "gpt-4o-transcribe"},
		{"namespaced gpt-4o-transcribe", &Service{ModelType: "openai/gpt-4o-transcribe"}, "gpt-4o-transcribe"},
		{"gpt-4o-mini-transcribe", &Service{ModelType: "gpt-4o-mini-transcribe"}, "gpt-4o-mini-transcribe"},
		// Token model name appearing only in canonicalId is still caught.
		{"canonical-id only", &Service{ModelType: "openai/some-renamed-model", CanonicalID: "gpt-4o-transcribe"}, "gpt-4o-transcribe"},
		// Token model name appearing only in alias is still caught.
		{"alias only", &Service{ModelType: "rebranded-stt", ModelAliases: []string{"gpt-4o-mini-transcribe"}}, "gpt-4o-mini-transcribe"},
		// Substring of a known name shouldn't match — exact list, not pattern.
		{"unrelated gpt-4o", &Service{ModelType: "gpt-4o"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tokenBilledSTTCanonicalName(tt.svc); got != tt.want {
				t.Errorf("tokenBilledSTTCanonicalName() = %q, want %q", got, tt.want)
			}
		})
	}
}

// ===================== Billing engine (P1) =====================

func TestBillingConfig_OutputUnits_PerVideoSecond(t *testing.T) {
	b := &BillingConfig{
		Mode:                  BillingModePerVideoSecond,
		ResolutionMultipliers: map[string]float64{"720P": 1.0, "1080P": 2.25},
	}
	cases := []struct {
		seconds    int64
		resolution string
		want       int64
	}{
		{5, "720P", 5},
		{5, "1080P", 12},  // ceil(11.25)
		{8, "unknown", 8}, // unknown resolution → baseline 1.0
		{0, "720P", 1},    // floored at 1 (a clip is always >=1 unit)
	}
	for _, c := range cases {
		got, err := b.OutputUnits(BillingObservables{Seconds: c.seconds, Resolution: c.resolution})
		if err != nil {
			t.Fatalf("OutputUnits(%d,%q): %v", c.seconds, c.resolution, err)
		}
		if got != c.want {
			t.Errorf("per_video_second(%d,%q) = %d, want %d", c.seconds, c.resolution, got, c.want)
		}
	}
}

func TestBillingConfig_OutputUnits_PerImage(t *testing.T) {
	b := &BillingConfig{
		Mode:                  BillingModePerImage,
		ResolutionMultipliers: map[string]float64{"1024x1792": 1.5},
	}
	cases := []struct {
		count      int64
		resolution string
		want       int64
	}{
		{4, "1024x1024", 4}, // baseline
		{2, "1024x1792", 3}, // ceil(3.0)
		{3, "1024x1792", 5}, // ceil(4.5)
		{0, "1024x1024", 0}, // no images → no charge (not floored)
	}
	for _, c := range cases {
		got, err := b.OutputUnits(BillingObservables{ImageCount: c.count, Resolution: c.resolution})
		if err != nil {
			t.Fatalf("OutputUnits(%d,%q): %v", c.count, c.resolution, err)
		}
		if got != c.want {
			t.Errorf("per_image(%d,%q) = %d, want %d", c.count, c.resolution, got, c.want)
		}
	}
}

func TestBillingConfig_OutputUnits_PerUnitTable(t *testing.T) {
	b := &BillingConfig{
		Mode: BillingModePerUnitTable,
		Table: []BillingUnitTier{
			{Resolution: "768P", Duration: 6, Units: 6},
			{Resolution: "768P", Duration: 10, Units: 10},
			{Resolution: "1080P", Duration: 6, Units: 12},
		},
	}
	got, err := b.OutputUnits(BillingObservables{Seconds: 10, Resolution: "768P"})
	if err != nil || got != 10 {
		t.Errorf("table hit (768P,10) = %d, err %v; want 10", got, err)
	}
	got, err = b.OutputUnits(BillingObservables{Seconds: 6, Resolution: "1080P"})
	if err != nil || got != 12 {
		t.Errorf("table hit (1080P,6) = %d, err %v; want 12", got, err)
	}
	// Miss → error (fail rather than mis-bill at an unknown bucket).
	if _, err := b.OutputUnits(BillingObservables{Seconds: 99, Resolution: "768P"}); err == nil {
		t.Error("expected error for unknown (resolution,duration) bucket, got nil")
	}
}

func TestBillingConfig_OutputUnits_PerTokenIsError(t *testing.T) {
	// per_token is billed by token count elsewhere; OutputUnits must reject it
	// rather than silently return 0.
	for _, mode := range []BillingMode{"", BillingModePerToken} {
		b := &BillingConfig{Mode: mode}
		if _, err := b.OutputUnits(BillingObservables{Seconds: 5}); err == nil {
			t.Errorf("mode %q: expected OutputUnits error, got nil", mode)
		}
	}
}

func TestValidateBillingConfig(t *testing.T) {
	tests := []struct {
		name        string
		b           *BillingConfig
		serviceType string
		wantErr     string // substring; "" means must pass
	}{
		{"video per_second ok", &BillingConfig{Mode: BillingModePerVideoSecond, ResolutionMultipliers: map[string]float64{"1080P": 2.25}}, "video-generation", ""},
		{"image per_image ok", &BillingConfig{Mode: BillingModePerImage}, "text-to-image", ""},
		{"per_video_second on chatbot rejected", &BillingConfig{Mode: BillingModePerVideoSecond}, "chatbot", "not supported for service type"},
		{"per_image on video rejected", &BillingConfig{Mode: BillingModePerImage}, "video-generation", "not supported for service type"},
		{"unknown mode rejected", &BillingConfig{Mode: "per_potato"}, "video-generation", "not a known billing mode"},
		{"non-positive multiplier rejected", &BillingConfig{Mode: BillingModePerVideoSecond, ResolutionMultipliers: map[string]float64{"720P": 0}}, "video-generation", "must be > 0"},
		{"unit_table empty rejected", &BillingConfig{Mode: BillingModePerUnitTable}, "video-generation", "table must not be empty"},
		{"unit_table bad units rejected", &BillingConfig{Mode: BillingModePerUnitTable, Table: []BillingUnitTier{{Resolution: "768P", Duration: 6, Units: 0}}}, "video-generation", "units must be > 0"},
		{"unit_table dup row rejected", &BillingConfig{Mode: BillingModePerUnitTable, Table: []BillingUnitTier{{Resolution: "768P", Duration: 6, Units: 6}, {Resolution: "768P", Duration: 6, Units: 7}}}, "video-generation", "duplicate"},
		{"table on non-table mode rejected", &BillingConfig{Mode: BillingModePerVideoSecond, Table: []BillingUnitTier{{Resolution: "768P", Duration: 6, Units: 6}}}, "video-generation", "only valid for mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBillingConfig("svc.billing", tt.b, tt.serviceType)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected pass, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestBillingConfig_OutputUnits_ResolutionCaseInsensitive(t *testing.T) {
	// A casing/whitespace mismatch between the configured key and the
	// upstream/client-reported resolution must NOT silently fall through to the
	// 1.0 baseline (which would underbill). "1080P" config must match "1080p",
	// " 1080P ", etc.
	perSec := &BillingConfig{
		Mode:                  BillingModePerVideoSecond,
		ResolutionMultipliers: map[string]float64{"1080P": 2.25},
	}
	for _, res := range []string{"1080p", "1080P", " 1080p ", "1080P\t"} {
		got, err := perSec.OutputUnits(BillingObservables{Seconds: 5, Resolution: res})
		if err != nil {
			t.Fatalf("per_video_second %q: %v", res, err)
		}
		if got != 12 { // ceil(5 * 2.25)
			t.Errorf("per_video_second %q = %d, want 12 (must match 1080P key)", res, got)
		}
	}

	perTable := &BillingConfig{
		Mode:  BillingModePerUnitTable,
		Table: []BillingUnitTier{{Resolution: "768P", Duration: 6, Units: 6}},
	}
	got, err := perTable.OutputUnits(BillingObservables{Seconds: 6, Resolution: "768p"})
	if err != nil || got != 6 {
		t.Errorf("per_unit_table case-insensitive hit (768p,6) = %d, err %v; want 6", got, err)
	}
}

func TestValidateBillingConfig_RejectsResolutionCaseCollision(t *testing.T) {
	// Keys that collide case/whitespace-insensitively would make the matched
	// multiplier depend on map iteration order — reject at load.
	b := &BillingConfig{
		Mode:                  BillingModePerVideoSecond,
		ResolutionMultipliers: map[string]float64{"1080P": 2.0, "1080p": 4.0},
	}
	if err := validateBillingConfig("svc.billing", b, "video-generation"); err == nil ||
		!strings.Contains(err.Error(), "collide") {
		t.Fatalf("expected case-collision error, got: %v", err)
	}

	// per_unit_table rows that collide on normalized resolution + duration.
	tbl := &BillingConfig{
		Mode: BillingModePerUnitTable,
		Table: []BillingUnitTier{
			{Resolution: "768P", Duration: 6, Units: 6},
			{Resolution: "768p", Duration: 6, Units: 7},
		},
	}
	if err := validateBillingConfig("svc.billing", tbl, "video-generation"); err == nil ||
		!strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected table duplicate error on case collision, got: %v", err)
	}
}

func TestValidateCacheTokenBilling(t *testing.T) {
	tests := []struct {
		name    string
		c       CacheTokenBillingConfig
		wantErr bool
	}{
		{"enabled divisor 4 ok", CacheTokenBillingConfig{Enabled: true, Divisor: 4}, false},
		{"enabled divisor 1 ok", CacheTokenBillingConfig{Enabled: true, Divisor: 1}, false},
		{"enabled divisor 0 rejected (would divide-by-zero)", CacheTokenBillingConfig{Enabled: true, Divisor: 0}, true},
		{"enabled negative divisor rejected", CacheTokenBillingConfig{Enabled: true, Divisor: -2}, true},
		{"disabled divisor 0 ignored", CacheTokenBillingConfig{Enabled: false, Divisor: 0}, false},
		{"write multiplier 5/4 ok", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4}, false},
		{"write multiplier 2/1 ok", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 2, WriteMultiplierDenominator: 1}, false},
		{"write multiplier 1/1 (exactly 1x) ok", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 1, WriteMultiplierDenominator: 1}, false},
		{"write multiplier unset ignored", CacheTokenBillingConfig{Enabled: true, Divisor: 10}, false},
		{"write multiplier zero denominator rejected", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 0}, true},
		{"write multiplier zero numerator rejected", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 0, WriteMultiplierDenominator: 4}, true},
		{"write multiplier negative rejected", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: -5, WriteMultiplierDenominator: 4}, true},
		{"write multiplier below 1x rejected (transposed 1/2)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 1, WriteMultiplierDenominator: 2}, true},
		{"write multiplier below 1x rejected (4/5)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 4, WriteMultiplierDenominator: 5}, true},
		{"1h multiplier set alone rejected (default tier missing)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, Write1hMultiplierNumerator: 2, Write1hMultiplierDenominator: 1}, true},
		{"1h with explicit 1x default ok", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 1, WriteMultiplierDenominator: 1, Write1hMultiplierNumerator: 2, Write1hMultiplierDenominator: 1}, false},
		{"both write tiers set ok (5/4 and 2/1)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4, Write1hMultiplierNumerator: 2, Write1hMultiplierDenominator: 1}, false},
		{"both write tiers equal ok (5/4 and 5/4)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4, Write1hMultiplierNumerator: 5, Write1hMultiplierDenominator: 4}, false},
		{"1h multiplier unset ignored", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4}, false},
		{"1h multiplier zero denominator rejected", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4, Write1hMultiplierNumerator: 2, Write1hMultiplierDenominator: 0}, true},
		{"1h multiplier zero numerator rejected", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4, Write1hMultiplierNumerator: 0, Write1hMultiplierDenominator: 1}, true},
		{"1h multiplier below 1x rejected (transposed 1/2)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 5, WriteMultiplierDenominator: 4, Write1hMultiplierNumerator: 1, Write1hMultiplierDenominator: 2}, true},
		{"1h cheaper than default rejected (2/1 default, 5/4 1h)", CacheTokenBillingConfig{Enabled: true, Divisor: 10, WriteMultiplierNumerator: 2, WriteMultiplierDenominator: 1, Write1hMultiplierNumerator: 5, Write1hMultiplierDenominator: 4}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCacheTokenBilling("cacheTokenBilling", &tt.c)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateCacheTokenBilling=%v, wantErr=%v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateModelPricingEntry_RejectsBadPerModelCacheDivisor(t *testing.T) {
	entry := &ModelPricingEntry{
		Model: "claude", InputPrice: "300", OutputPrice: "1500",
		CacheTokenBilling: &CacheTokenBillingConfig{Enabled: true, Divisor: 0},
	}
	if err := validateModelPricingEntry(0, entry, "chatbot", false, true); err == nil ||
		!strings.Contains(err.Error(), "divisor must be >= 1") {
		t.Fatalf("expected per-model cache divisor error, got: %v", err)
	}
}

// ===================== Multi-model video (P1) =====================

func TestLoadConfig_ModelPricing_Video_USDPerSecond(t *testing.T) {
	// USD video: operator gives outputPriceUSDPerSecond; loadConfig normalizes it
	// into the per-1M-unit representation the shared USD pipeline consumes
	// (×1e6), with input side 0. On-chain USD max = max over models' normalized
	// output. The raw per-second value is preserved for display.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
  modelPricing:
    - model: "wan2.7"
      outputPriceUSDPerSecond: "0.02"
      billing:
        mode: "per_video_second"
        resolutionMultipliers:
          "1280x720": 1.0
          "1920x1080": 2.25
    - model: "wan2.7-turbo"
      outputPriceUSDPerSecond: "0.008"
      billing:
        mode: "per_video_second"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("USD video should be allowed, got: %v", err)
	}
	got := cfg.Service.GetModelPricing("wan2.7")
	if got == nil {
		t.Fatal("wan2.7 missing")
	}
	if got.OutputPriceUSDPerSecond != "0.02" {
		t.Errorf("raw per-second preserved: got %q want 0.02", got.OutputPriceUSDPerSecond)
	}
	// 0.02 USD/sec × 1e6 = 20000 (normalized per-1M-unit); input side 0.
	if got.OutputPriceUSDPerMillionTokens != "20000" {
		t.Errorf("normalized output: got %q want 20000", got.OutputPriceUSDPerMillionTokens)
	}
	if got.InputPriceUSDPerMillionTokens != "0" {
		t.Errorf("normalized input: got %q want 0", got.InputPriceUSDPerMillionTokens)
	}
	// On-chain USD max-over-models = max(20000, 8000) = 20000.
	if cfg.Service.OutputPriceUSDPerMillionTokens != "20000" {
		t.Errorf("on-chain USD output max: got %q want 20000", cfg.Service.OutputPriceUSDPerMillionTokens)
	}
}

func TestLoadConfig_ModelPricing_Video_USDWhitespaceNoPanic(t *testing.T) {
	// A whitespace-padded outputPriceUSDPerSecond (e.g. a YAML quoted/blocked
	// scalar) passes validateUSDPriceString (which trims) but big.Rat.SetString
	// rejects it verbatim. The normalization must parse the TRIMMED value, not
	// panic on a nil rat. Here it should load cleanly and normalize to 20000.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  priceDenomination: "USD"
  modelPricing:
    - model: "wan2.7"
      outputPriceUSDPerSecond: " 0.02 "
      billing:
        mode: "per_video_second"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("whitespace-padded USD/sec should load (trimmed), got: %v", err)
	}
	if got := cfg.Service.GetModelPricing("wan2.7"); got == nil || got.OutputPriceUSDPerMillionTokens != "20000" {
		t.Errorf("expected normalized 20000 from trimmed 0.02, got %+v", got)
	}
}

func TestLoadConfig_ModelPricing_Video_PerVideoSecond(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      billing:
        mode: "per_video_second"
        resolutionMultipliers:
          "1280x720": 1.0
          "1920x1080": 2.25
    - model: "wan2.7-turbo"
      outputPrice: "500"
      billing:
        mode: "per_video_second"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("video multi-model should be allowed, got: %v", err)
	}
	if !cfg.Service.HasMultiModelPricing() {
		t.Fatal("expected multi-model pricing")
	}
	// On-chain native max = max over models' per-second OutputPrice (no tiers).
	if cfg.Service.OutputPrice != "1000" {
		t.Errorf("expected on-chain output max 1000, got %s", cfg.Service.OutputPrice)
	}
	got := cfg.Service.GetModelPricing("wan2.7")
	if got == nil || got.Billing == nil || got.Billing.Mode != BillingModePerVideoSecond {
		t.Fatalf("expected wan2.7 per_video_second billing, got %+v", got)
	}
	units, err := got.Billing.OutputUnits(BillingObservables{Seconds: 5, Resolution: "1920x1080"})
	if err != nil || units != 12 { // ceil(5*2.25)
		t.Errorf("OutputUnits(5,1080p) = %d, err %v; want 12", units, err)
	}
}

func TestLoadConfig_ModelPricing_Video_PerUnitTable(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "minimax-hailuo"
  providerType: "centralized"
  providerIdentity: "minimax"
  verifiability: "TeeML"
  modelPricing:
    - model: "minimax-hailuo"
      outputPrice: "100"
      billing:
        mode: "per_unit_table"
        table:
          - {resolution: "768P", duration: 6, units: 6}
          - {resolution: "768P", duration: 10, units: 10}
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("per_unit_table video should be allowed, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_Video_Rejections(t *testing.T) {
	base := func(extra string) string {
		return `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "video-generation"
  model: "wan2.7"
  providerType: "centralized"
  providerIdentity: "alibaba"
  verifiability: "TeeML"
` + extra
	}
	tests := []struct {
		name    string
		extra   string
		wantErr string
	}{
		{
			name: "missing billing block",
			extra: `  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
`,
			wantErr: "billing.mode must be",
		},
		{
			name: "USD video rejects per-1M-tokens fields",
			extra: `  priceDenomination: "USD"
  modelPricing:
    - model: "wan2.7"
      outputPriceUSDPerMillionTokens: "5"
      billing:
        mode: "per_video_second"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`,
			wantErr: "not the per-1M-tokens USD fields",
		},
		{
			name: "USD video requires outputPriceUSDPerSecond",
			extra: `  priceDenomination: "USD"
  modelPricing:
    - model: "wan2.7"
      billing:
        mode: "per_video_second"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`,
			wantErr: "outputPriceUSDPerSecond is required",
		},
		{
			name: "USD video rejects native outputPrice",
			extra: `  priceDenomination: "USD"
  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      outputPriceUSDPerSecond: "0.02"
      billing:
        mode: "per_video_second"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
`,
			wantErr: "must use outputPriceUSDPerSecond",
		},
		{
			name: "native video rejects outputPriceUSDPerSecond",
			extra: `  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      outputPriceUSDPerSecond: "0.02"
      billing:
        mode: "per_video_second"
`,
			wantErr: "only valid under USD",
		},
		{
			name: "video rejects tiers",
			extra: `  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      billing:
        mode: "per_video_second"
      tiers:
        - { maxInputTokens: 0, inputMultiplier: 2, outputMultiplier: 2 }
`,
			wantErr: "tiers is not supported for video",
		},
		{
			name: "wrong billing mode for video",
			extra: `  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      billing:
        mode: "per_image"
`,
			wantErr: "billing.mode must be",
		},
		{
			// Per-model upstream (targetUrl) is a chatbot-only feature. The video
			// poll/content paths route by the SERVICE targetUrl, so a per-model one
			// leaks the per-model secret to the wrong host and never bills — reject.
			name: "video rejects per-model targetUrl",
			extra: `  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      targetUrl: "https://other-host:8000"
      billing:
        mode: "per_video_second"
`,
			wantErr: "targetUrl (per-model upstream) is not supported for service type 'video-generation'",
		},
		{
			// Per-model providerIdentity is silently dropped on the video proof/
			// reconciliation path (service-level identity only) — reject the mislabel.
			name: "video rejects per-model providerIdentity",
			extra: `  modelPricing:
    - model: "wan2.7"
      outputPrice: "1000"
      providerIdentity: "someone-else"
      billing:
        mode: "per_video_second"
`,
			wantErr: "providerIdentity (per-model upstream) is not supported for service type 'video-generation'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := writeTestConfig(t, base(tt.extra))
			t.Setenv("CONFIG_FILE", configPath)
			err := loadConfig(&Config{})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestScaledUnits_Overflow(t *testing.T) {
	// A garbage multiplier must fail closed, not wrap the int64 conversion.
	if _, err := scaledUnits(1<<40, 1e9); err == nil {
		t.Error("expected out-of-range error for huge product, got nil")
	}
	if u, err := scaledUnits(5, 2.25); err != nil || u != 12 {
		t.Errorf("scaledUnits(5,2.25) = %d, err %v; want 12", u, err)
	}
}

func TestModelInfo_Validate_ExpirationDate(t *testing.T) {
	t.Run("valid RFC3339 parses into expiresAt", func(t *testing.T) {
		m := validModelInfo()
		m.ExpirationDate = "2026-12-31T00:00:00Z"
		if err := m.Validate("chatbot"); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		want, _ := time.Parse(time.RFC3339, "2026-12-31T00:00:00Z")
		if !m.expiresAt.Equal(want) {
			t.Errorf("expiresAt = %v, want %v", m.expiresAt, want)
		}
	})

	t.Run("empty leaves expiresAt zero", func(t *testing.T) {
		m := validModelInfo()
		if err := m.Validate("chatbot"); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if !m.expiresAt.IsZero() {
			t.Errorf("expiresAt = %v, want zero", m.expiresAt)
		}
	})

	t.Run("malformed date is rejected", func(t *testing.T) {
		m := validModelInfo()
		m.ExpirationDate = "2026-12-31" // missing time + zone
		err := m.Validate("chatbot")
		if err == nil || !strings.Contains(err.Error(), "expirationDate") {
			t.Errorf("expected expirationDate error, got %v", err)
		}
	})
}

func TestService_ModelExpiration(t *testing.T) {
	exp := "2026-12-31T00:00:00Z"
	wantTime, _ := time.Parse(time.RFC3339, exp)

	t.Run("no expiration configured", func(t *testing.T) {
		s := &Service{ModelInfo: validModelInfo()}
		if err := s.ModelInfo.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.ModelExpiration("anything"); ok {
			t.Error("expected ok=false when no expiration configured")
		}
	})

	t.Run("single-model service-level expiration", func(t *testing.T) {
		mi := validModelInfo()
		mi.ExpirationDate = exp
		if err := mi.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		s := &Service{ModelType: "m1", ModelInfo: mi}
		got, ok := s.ModelExpiration("m1")
		if !ok || !got.Equal(wantTime) {
			t.Errorf("ModelExpiration = %v, ok=%v; want %v, true", got, ok, wantTime)
		}
	})

	t.Run("multi-model per-entry expiration wins over service-level", func(t *testing.T) {
		entryMI := validModelInfo()
		entryMI.ExpirationDate = exp
		if err := entryMI.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		svcMI := validModelInfo() // no expiration
		if err := svcMI.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		s := &Service{
			ModelInfo: svcMI,
			ModelPricing: []ModelPricingEntry{
				{Model: "expired", ModelInfo: entryMI},
				{Model: "fresh", ModelInfo: svcMI},
			},
		}
		if err := s.BuildModelPricingMap(); err != nil {
			t.Fatal(err)
		}
		// Entry with its own ModelInfo (no expiry) does NOT inherit service-level —
		// matches /v1/models resolution where per-entry ModelInfo wins wholesale.
		if _, ok := s.ModelExpiration("fresh"); ok {
			t.Error("expected ok=false for entry whose ModelInfo has no expiration")
		}
		got, ok := s.ModelExpiration("expired")
		if !ok || !got.Equal(wantTime) {
			t.Errorf("ModelExpiration(expired) = %v, ok=%v; want %v, true", got, ok, wantTime)
		}
	})

	t.Run("multi-model entry without ModelInfo falls back to service-level", func(t *testing.T) {
		svcMI := validModelInfo()
		svcMI.ExpirationDate = exp
		if err := svcMI.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		s := &Service{
			ModelInfo:    svcMI,
			ModelPricing: []ModelPricingEntry{{Model: "m1"}},
		}
		if err := s.BuildModelPricingMap(); err != nil {
			t.Fatal(err)
		}
		got, ok := s.ModelExpiration("m1")
		if !ok || !got.Equal(wantTime) {
			t.Errorf("ModelExpiration(m1) = %v, ok=%v; want %v, true", got, ok, wantTime)
		}
	})

	t.Run("multi-model unknown model does not inherit service-level expiration", func(t *testing.T) {
		svcMI := validModelInfo()
		svcMI.ExpirationDate = exp
		if err := svcMI.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		s := &Service{
			ModelInfo:    svcMI,
			ModelPricing: []ModelPricingEntry{{Model: "m1"}},
		}
		if err := s.BuildModelPricingMap(); err != nil {
			t.Fatal(err)
		}
		// "unknown" has no entry and there is no wildcard; it is not served by
		// this broker, so expiration must defer to the allowlist (ok=false)
		// rather than mislabel it as expired via the service-level fallback.
		if _, ok := s.ModelExpiration("unknown"); ok {
			t.Error("expected ok=false for an unknown model in multi-model mode")
		}
	})

	t.Run("multi-model alias is subject to its entry's expiration", func(t *testing.T) {
		entryMI := validModelInfo()
		entryMI.ExpirationDate = exp
		if err := entryMI.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		s := &Service{
			ModelPricing: []ModelPricingEntry{
				{Model: "expired", ModelInfo: entryMI, ModelAliases: []string{"expired-legacy"}},
			},
		}
		if err := s.BuildModelPricingMap(); err != nil {
			t.Fatal(err)
		}
		// A request using the alias must hit the same expiration as the canonical id,
		// not silently bypass the 410 gate.
		got, ok := s.ModelExpiration("expired-legacy")
		if !ok || !got.Equal(wantTime) {
			t.Errorf("ModelExpiration(alias) = %v, ok=%v; want %v, true", got, ok, wantTime)
		}
	})

	t.Run("multi-model wildcard expiration applies to any served model", func(t *testing.T) {
		wildMI := validModelInfo()
		wildMI.ExpirationDate = exp
		if err := wildMI.Validate("chatbot"); err != nil {
			t.Fatal(err)
		}
		s := &Service{
			ModelPricing: []ModelPricingEntry{{Model: ModelWildcard, ModelInfo: wildMI}},
		}
		if err := s.BuildModelPricingMap(); err != nil {
			t.Fatal(err)
		}
		got, ok := s.ModelExpiration("any-model-name")
		if !ok || !got.Equal(wantTime) {
			t.Errorf("ModelExpiration(any-model-name) = %v, ok=%v; want %v, true", got, ok, wantTime)
		}
	})
}

// TestLoadConfig_ModelPricing_PerEntryUpstreamModel exercises the issue-558
// scenario: one centralized provider serving two models, each advertising a
// stable public id on-chain while forwarding to a different upstream id, plus a
// legacy alias accepted on incoming requests.
func TestLoadConfig_ModelPricing_PerEntryUpstreamModel(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://openrouter.ai/api/v1"
  type: "chatbot"
  model: "zai-org/GLM-5-FP8"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  modelPricing:
    - model: "zai-org/GLM-5-FP8"
      inputPrice: "100"
      outputPrice: "300"
      upstreamModel: "z-ai/glm-5"
      modelAliases: ["glm-5-legacy"]
    - model: "deepseek-ai/DeepSeek-V4-Flash"
      inputPrice: "10"
      outputPrice: "30"
      upstreamModel: "deepseek/deepseek-v4-flash"
`)
	t.Setenv("CONFIG_FILE", configPath)

	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	svc := &cfg.Service

	if got := svc.GetModelPricing("zai-org/GLM-5-FP8"); got == nil || got.UpstreamModel != "z-ai/glm-5" {
		t.Errorf("expected GLM entry with upstream z-ai/glm-5, got %+v", got)
	}

	// Exact id, alias, and the unknown id all resolve as expected.
	cases := []struct {
		requested    string
		wantResolved string
		wantUpstream string
		wantOK       bool
	}{
		{"zai-org/GLM-5-FP8", "zai-org/GLM-5-FP8", "z-ai/glm-5", true},
		{"glm-5-legacy", "zai-org/GLM-5-FP8", "z-ai/glm-5", true}, // alias → canonical entry
		{"deepseek-ai/DeepSeek-V4-Flash", "deepseek-ai/DeepSeek-V4-Flash", "deepseek/deepseek-v4-flash", true},
		{"unknown-model", "unknown-model", "", false},
		{ModelWildcard, ModelWildcard, "", false},
	}
	for _, tc := range cases {
		entry, resolved, err := svc.ResolveRequestedModel(tc.requested, "")
		if (err == nil) != tc.wantOK {
			t.Errorf("ResolveRequestedModel(%q) err=%v, wantOK %v", tc.requested, err, tc.wantOK)
			continue
		}
		if err != nil {
			continue
		}
		if resolved != tc.wantResolved {
			t.Errorf("ResolveRequestedModel(%q) resolved=%q, want %q", tc.requested, resolved, tc.wantResolved)
		}
		if entry == nil || entry.UpstreamModelFor() != tc.wantUpstream {
			t.Errorf("ResolveRequestedModel(%q) upstream=%v, want %q", tc.requested, entry, tc.wantUpstream)
		}
	}
}

func TestLoadConfig_ModelPricing_PerEntryInjectBodyFields(t *testing.T) {
	// Service-level provider routing shared by all models, plus a per-model
	// provider.max_price cap on each entry (the two-floor scenario where one
	// shared cap can't serve both). EffectiveInjectBodyFields must deep-merge
	// the shared routing with each model's own cap.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://openrouter.ai/api/v1"
  type: "chatbot"
  model: "zai-org/GLM-5-FP8"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  injectBodyFields:
    provider:
      sort: "price"
      allow_fallbacks: true
  modelPricing:
    - model: "zai-org/GLM-5-FP8"
      inputPrice: "100"
      outputPrice: "300"
      injectBodyFields:
        provider:
          max_price:
            prompt: "0.60"
            completion: "1.92"
    - model: "deepseek-v4-flash"
      inputPrice: "10"
      outputPrice: "30"
      injectBodyFields:
        provider:
          max_price:
            prompt: "0.138"
            completion: "0.275"
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	svc := &cfg.Service

	glm := svc.EffectiveInjectBodyFields("zai-org/GLM-5-FP8")
	prov, ok := glm["provider"].(map[string]interface{})
	if !ok {
		t.Fatalf("GLM provider missing: %#v", glm)
	}
	if prov["sort"] != "price" || prov["allow_fallbacks"] != true {
		t.Errorf("GLM lost service-level routing: %#v", prov)
	}
	if mp, _ := prov["max_price"].(map[string]interface{}); mp == nil || mp["prompt"] != "0.60" || mp["completion"] != "1.92" {
		t.Errorf("GLM max_price wrong: %#v", prov["max_price"])
	}

	ds := svc.EffectiveInjectBodyFields("deepseek-v4-flash")
	dsProv := ds["provider"].(map[string]interface{})
	if mp, _ := dsProv["max_price"].(map[string]interface{}); mp == nil || mp["prompt"] != "0.138" || mp["completion"] != "0.275" {
		t.Errorf("deepseek max_price wrong: %#v", dsProv["max_price"])
	}

	// The service-level map must not be mutated by the merge.
	svcProv := svc.InjectBodyFields["provider"].(map[string]interface{})
	if svcProv["max_price"] != nil {
		t.Errorf("service-level provider mutated by merge: %#v", svcProv)
	}
}

func TestLoadConfig_ModelPricing_PerEntryInjectBodyFields_RejectsProtectedKey(t *testing.T) {
	// A per-entry injectBodyFields overriding a broker-critical key (model) must
	// be rejected at load, same as the service-level field.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://openrouter.ai/api/v1"
  type: "chatbot"
  model: "zai-org/GLM-5-FP8"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  modelPricing:
    - model: "zai-org/GLM-5-FP8"
      inputPrice: "100"
      outputPrice: "300"
      injectBodyFields:
        model: "some-cheaper-model"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "broker-critical field") {
		t.Fatalf("expected per-entry protected-key rejection, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_PerEntryStripBodyFields_RejectsProtectedKey(t *testing.T) {
	// A per-entry stripBodyFields naming a broker-critical key (messages) must be
	// rejected at load, same as the service-level field.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://openrouter.ai/api/v1"
  type: "chatbot"
  model: "zai-org/GLM-5-FP8"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  modelPricing:
    - model: "zai-org/GLM-5-FP8"
      inputPrice: "100"
      outputPrice: "300"
      stripBodyFields:
        - messages
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "broker-critical field") {
		t.Fatalf("expected per-entry protected-key rejection, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_PerEntryStripBodyFields_Loads(t *testing.T) {
	// A valid per-entry stripBodyFields loads and is normalized (trim/dedup).
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://openrouter.ai/api/v1"
  type: "chatbot"
  model: "zai-org/GLM-5-FP8"
  providerType: "centralized"
  providerIdentity: "openrouter"
  verifiability: "TeeML"
  stripBodyFields:
    - logprobs
  modelPricing:
    - model: "zai-org/GLM-5-FP8"
      inputPrice: "100"
      outputPrice: "300"
      stripBodyFields:
        - top_logprobs
`)
	t.Setenv("CONFIG_FILE", configPath)
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("valid per-entry stripBodyFields should load, got: %v", err)
	}
	// The effective set for the model is the union of service + per-entry lists.
	got := cfg.Service.EffectiveStripBodyFields("zai-org/GLM-5-FP8")
	want := map[string]bool{"logprobs": true, "top_logprobs": true}
	if len(got) != len(want) {
		t.Fatalf("EffectiveStripBodyFields = %#v, want union %v", got, want)
	}
	for _, k := range got {
		if !want[k] {
			t.Errorf("unexpected key %q in effective strip set %#v", k, got)
		}
	}
}

func TestLoadConfig_ModelPricing_AliasCollidesWithModelID(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
    - model: "model-b"
      inputPrice: "10"
      outputPrice: "30"
      modelAliases: ["model-a"]
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "collides with a model id") {
		t.Fatalf("expected alias/model-id collision error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_DuplicateAliasAcrossEntries(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
      modelAliases: ["legacy"]
    - model: "model-b"
      inputPrice: "10"
      outputPrice: "30"
      modelAliases: ["legacy"]
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "duplicate modelPricing alias") {
		t.Fatalf("expected duplicate-alias error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_WildcardAliasRejected(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
      modelAliases: ["*"]
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("expected wildcard-alias error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_UpstreamCollidesWithModelID(t *testing.T) {
	// upstreamModel pointing at another entry's PUBLIC id would forward a request
	// for model-b under model-a's public name — reject the ambiguity at load.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
    - model: "model-b"
      inputPrice: "500"
      outputPrice: "1500"
      upstreamModel: "model-a"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "wrong public id") {
		t.Fatalf("expected upstreamModel/public-id collision error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_UpstreamModelSelfReferenceOnSameModelSibling(t *testing.T) {
	// A same-model multi-upstream pair where one entry's upstreamModel is that
	// model's own public id. Forwarding under the id the client already asked for
	// is a no-op, so this must LOAD — and it must load whichever sibling the
	// model-keyed map happens to hold, so the collision check compares Model ids
	// rather than pointers. The dearer entry is listed FIRST and carries the
	// self-reference, so the cheapest-entry map holds the OTHER sibling: a pointer
	// comparison rejects this config, and the broker would refuse to boot on a yaml
	// that loaded before the cheapest-entry pick.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5.2"
  providerType: "centralized"
  providerIdentity: "aliyun"
  verifiability: "TeeML"
  modelPricing:
    - model: "glm-5.2"
      providerIdentity: "zhipu"
      inputPrice: "300"
      outputPrice: "400"
      targetUrl: "https://zhipu.example.com/v1"
      upstreamModel: "glm-5.2"
    - model: "glm-5.2"
      providerIdentity: "aliyun"
      inputPrice: "100"
      outputPrice: "200"
      targetUrl: "https://aliyun.example.com/v1"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err != nil {
		t.Fatalf("same-model sibling self-reference must load, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_UpstreamCollidesWithAlias(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
      modelAliases: ["legacy-a"]
    - model: "model-b"
      inputPrice: "10"
      outputPrice: "30"
      upstreamModel: "legacy-a"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "collides with a configured model alias") {
		t.Fatalf("expected upstreamModel/alias collision error, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_UpstreamWildcardValueRejected(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
      upstreamModel: "*"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "wildcard sentinel") {
		t.Fatalf("expected upstreamModel='*' rejection, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_UpstreamOnWildcardEntryRejected(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
    - model: "*"
      inputPrice: "20"
      outputPrice: "60"
      upstreamModel: "vendor/catchall"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "not supported on the wildcard") {
		t.Fatalf("expected upstreamModel-on-wildcard rejection, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_AliasWhitespaceRejected(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "model-a"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "model-a"
      inputPrice: "10"
      outputPrice: "30"
      modelAliases: [" legacy-a "]
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "leading/trailing whitespace") {
		t.Fatalf("expected alias-whitespace rejection, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_SharedUpstreamAllowed(t *testing.T) {
	// Two public ids deliberately mapping to one upstream model is allowed (warned,
	// not rejected) — e.g. a price-tier rename during a cutover.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "public-new"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "public-new"
      inputPrice: "10"
      outputPrice: "30"
      upstreamModel: "vendor/x"
    - model: "public-old"
      inputPrice: "10"
      outputPrice: "30"
      upstreamModel: "vendor/x"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err != nil {
		t.Fatalf("shared upstreamModel should be allowed, got: %v", err)
	}
}

func TestLoadConfig_ModelPricing_PerEntryUpstreamRejectedForSpeechToText(t *testing.T) {
	// The per-entry upstream rewrite runs only on the chatbot JSON path; allowing
	// it on speech-to-text (multipart, no body rewrite) would silently forward the
	// wrong id, so it must be rejected at load.
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "speech-to-text"
  model: "whisper-1"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  modelPricing:
    - model: "whisper-1"
      inputPrice: "10"
      outputPrice: "30"
      upstreamModel: "openai/whisper-1"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "upstreamModel is only supported") {
		t.Fatalf("expected per-entry upstreamModel rejection for speech-to-text, got: %v", err)
	}
}

// TestLoadConfig_EmbeddingRejectsServiceLevelUpstreamModel is the
// service-level analog of TestLoadConfig_ModelPricing_PerEntryUpstreamRejectedForSpeechToText:
// service.upstreamModel is consumed only by PrepareHTTPRequest's single-model
// rewrite path, which runs exclusively on the chatbot JSON request path.
// Setting it on an embedding service would silently no-op rather than rewrite
// anything, so it must be rejected at load.
func TestLoadConfig_EmbeddingRejectsServiceLevelUpstreamModel(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "embedding"
  model: "qwen3.7-text-embedding"
  verifiability: "TeeML"
  upstreamModel: "dashscope/qwen3.7-text-embedding"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "upstreamModel is only supported") {
		t.Fatalf("expected service-level upstreamModel rejection for embedding, got: %v", err)
	}
}

// TestLoadConfig_DecisionsRejectsServiceLevelUpstreamModel: decisions shares
// embedding's rewrite-path gap (the JSON body rewrite runs only on the chatbot
// path), so the same load-time rejection applies. Operators point a decisions
// service at OpenRouter's public model id directly.
func TestLoadConfig_DecisionsRejectsServiceLevelUpstreamModel(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://openrouter.ai/api/alpha"
  type: "decisions"
  model: "typesafe/jev-1.13"
  verifiability: "TeeML"
  upstreamModel: "~typesafe/jev-latest"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "upstreamModel is only supported") {
		t.Fatalf("expected service-level upstreamModel rejection for decisions, got: %v", err)
	}
}

// TestLoadConfig_DecisionsRejectsNonZeroOutputPrice: the router bills decisions
// on input only, so a broker-side output price would settle output_tokens ×
// price that the user was never charged. Refused in both denominations; zero
// and empty are accepted.
func TestLoadConfig_DecisionsRejectsNonZeroOutputPrice(t *testing.T) {
	base := `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://laya:8000"
  type: "decisions"
  model: "typesafe/jev-1.13"
  verifiability: "TeeML"
`
	for _, tt := range []struct {
		name    string
		extra   string
		wantErr bool
	}{
		{"native non-zero output", "  inputPrice: \"1\"\n  outputPrice: \"1\"\n", true},
		{"native zero output", "  inputPrice: \"1\"\n  outputPrice: \"0\"\n", false},
		{"native empty output", "  inputPrice: \"1\"\n", false},
		{"usd non-zero output", "  priceDenomination: USD\n  inputPriceUSDPerMillionTokens: \"0.05\"\n  outputPriceUSDPerMillionTokens: \"0.01\"\npriceFeed:\n  sources: [\"coingecko\"]\n", true},
		{"usd zero output", "  priceDenomination: USD\n  inputPriceUSDPerMillionTokens: \"0.05\"\n  outputPriceUSDPerMillionTokens: \"0\"\npriceFeed:\n  sources: [\"coingecko\"]\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configPath := writeTestConfig(t, base+tt.extra)
			t.Setenv("CONFIG_FILE", configPath)
			err := loadConfig(&Config{})
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "must be 0 for service type 'decisions'") {
					t.Fatalf("expected non-zero output price rejection for decisions, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected config to load, got: %v", err)
			}
		})
	}
}

// A config that leaves maxFileParseConcurrent out gets 8.
func TestDefaultConfig_FileParseCap(t *testing.T) {
	if got := defaultConfig().ConcurrencyLimit.MaxFileParseConcurrent; got != 8 {
		t.Errorf("default maxFileParseConcurrent = %d, want 8", got)
	}
}

// The shipped example loads once the router's address is filled in, and not
// before: a tool service refuses every caller outside the whitelist.
func TestLoadConfig_ToolExampleLoads(t *testing.T) {
	const example = "../integration/provider/config.tool.example.yaml"
	t.Setenv("CONFIG_FILE", example)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "requires whitelist.enabled") {
		t.Fatalf("the example with its placeholder: %v, want the whitelist error", err)
	}
	raw, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	filled := strings.Replace(string(raw), "<Router Wallet Address>", "0xb9148f92dd302167D6396784BCfFFa52385029D8", 1)
	if filled == string(raw) {
		t.Fatal("the example has no router address placeholder")
	}
	t.Setenv("CONFIG_FILE", writeTestConfig(t, filled))
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("load the example: %v", err)
	}
	svc := cfg.Service
	if svc.Type != constant.ServiceTypeTool || svc.ModelType != "web-search" || svc.TargetURL != "http://tool-server:8080" {
		t.Errorf("type/model/targetUrl = %q/%q/%q", svc.Type, svc.ModelType, svc.TargetURL)
	}
	if svc.PriceDenomination != constant.PriceDenominationNative || svc.InputPrice != "0" || svc.OutputPrice != "0" {
		t.Errorf("price = %s %q/%q, want NATIVE 0/0", svc.PriceDenomination, svc.InputPrice, svc.OutputPrice)
	}
	if !cfg.Whitelist.Enabled {
		t.Error("the example must enable the whitelist")
	}
	// Without it no error carries ZG-Failure-Source, which the router reads.
	if !cfg.Monitor.Enable {
		t.Error("the example must enable monitor")
	}
	if got := cfg.ConcurrencyLimit.MaxFileParseConcurrent; got != 8 {
		t.Errorf("maxFileParseConcurrent = %d, want 8", got)
	}
	for tool := range constant.ToolMaxUnits {
		if !svc.ServesTool(tool) {
			t.Errorf("the example does not offer %s", tool)
		}
	}
	// The broker has to wait longer than 40s, and nginx gives up after 60s.
	if d := cfg.ProviderHttp.TotalTimeout; d <= 40*time.Second || d >= 60*time.Second || cfg.ProviderHttp.ResponseHeaderTimeout != d {
		t.Errorf("providerHttp = %+v", cfg.ProviderHttp)
	}
}

func TestLoadConfig_ToolService(t *testing.T) {
	const feed = "priceFeed:\n  sources: [\"coingecko\"]\n"
	for _, tt := range []struct {
		name, model, target, extra string
		whitelist                  string // "" = the router's address
		wantErr                    string // "" = loads
	}{
		{name: "zero price", extra: "  inputPrice: \"0\"\n  outputPrice: \"0\"\n"},
		{name: "no price", extra: ""},
		{name: "input price", extra: "  inputPrice: \"1\"\n", wantErr: "must be 0 for service type 'tool'"},
		{name: "output price", extra: "  outputPrice: \"1\"\n", wantErr: "must be 0 for service type 'tool'"},
		{name: "USD", extra: "  priceDenomination: USD\n  inputPriceUSDPerMillionTokens: \"0\"\n  outputPriceUSDPerMillionTokens: \"0\"\n" + feed, wantErr: "requires priceDenomination 'NATIVE'"},
		{name: "unknown tool", model: "web-serch", wantErr: "is not a known tool"},
		{name: "separated", extra: "  targetSeparated: true\n", wantErr: "without targetSeparated"},
		{name: "centralized provider", target: "https://tools.example.com", extra: "  providerType: centralized\n  providerIdentity: exa\n", wantErr: "requires providerType 'decentralized'"},
		{name: "server outside the CVM", target: "https://tools.example.com", wantErr: "targetUrl"},
		{name: "upstreamModel", extra: "  upstreamModel: \"exa\"\n", wantErr: "upstreamModel"},
		{name: "modelAliases", extra: "  modelAliases: [\"search\"]\n", wantErr: "modelAliases"},
		{name: "several tools", extra: "  modelPricing:\n    - model: web-search\n    - {model: file-parse, inputPrice: \"0\", outputPrice: \"0\"}\n"},
		{name: "several tools, type and modelInfo", extra: "  modelPricing:\n    - model: web-search\n      type: tool\n      modelInfo: {name: Web Search, description: Searches the web, contextLength: 1, maxCompletionTokens: 1, architecture: {modality: text->text, inputModalities: [text], outputModalities: [text]}, supportedParameters: [query]}\n"},
		{name: "several tools, one unknown", extra: "  modelPricing:\n    - model: web-search\n    - model: web-ftch\n", wantErr: "is not a known tool"},
		{name: "several tools, wildcard", extra: "  modelPricing:\n    - model: web-search\n    - model: \"*\"\n", wantErr: "is not a known tool"},
		{name: "several tools, input price", extra: "  modelPricing:\n    - {model: web-search, inputPrice: \"1\"}\n", wantErr: "must be 0 for service type 'tool'"},
		{name: "several tools, output price", extra: "  modelPricing:\n    - {model: web-search, outputPrice: \"1\"}\n", wantErr: "must be 0 for service type 'tool'"},
		{name: "several tools, USD price", extra: "  modelPricing:\n    - {model: web-search, inputPriceUSDPerMillionTokens: \"1\"}\n", wantErr: "may set only"},
		{name: "several tools, own target", extra: "  modelPricing:\n    - {model: web-search, targetUrl: \"http://other:1\"}\n", wantErr: "may set only"},
		{name: "several tools, own identity", extra: "  modelPricing:\n    - {model: web-search, providerIdentity: exa}\n", wantErr: "may set only"},
		{name: "several tools, twice the same", extra: "  modelPricing:\n    - model: web-search\n    - model: web-search\n", wantErr: "duplicate model"},
		{name: "several tools, service.model missing", extra: "  modelPricing:\n    - model: web-fetch\n", wantErr: "must be one of the service.modelPricing entries"},
		{name: "no whitelist", whitelist: "-", wantErr: "requires whitelist.enabled"},
		{name: "whitelist disabled", whitelist: "whitelist:\n  enabled: false\n  userAddresses: [\"0xb9148f92dd302167D6396784BCfFFa52385029D8\"]\n", wantErr: "requires whitelist.enabled"},
		{name: "whitelist empty", whitelist: "whitelist:\n  enabled: true\n  userAddresses: []\n", wantErr: "requires whitelist.enabled"},
		{name: "whitelist without an address", whitelist: "whitelist:\n  enabled: true\n  userAddresses: [\"0xnotanaddress\", \"\", \"0xb9148f92dd302167D6396784BCfFFa52385029D\", \"00b9148f92dd302167D6396784BCfFFa52385029D8\", \"0xb9148f92dd302167D6396784BCfFFa52385029Dg\", \"0xb9148f92dd302167D6396784BCfFFa52385029D8aa\", \" 0xb9148f92dd302167D6396784BCfFFa52385029D8\"]\n", wantErr: "requires whitelist.enabled"},
		{name: "whitelist with one address among typos", whitelist: "whitelist:\n  enabled: true\n  userAddresses: [\"0xnotanaddress\", \"0XB9148F92DD302167D6396784BCFFFA52385029D8\"]\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model, target := "web-search", "http://tool-server:8080"
			if tt.model != "" {
				model = tt.model
			}
			if tt.target != "" {
				target = tt.target
			}
			whitelist := "whitelist:\n  enabled: true\n  userAddresses: [\"0xb9148f92dd302167D6396784BCfFFa52385029D8\"]\n"
			switch tt.whitelist {
			case "":
			case "-":
				whitelist = ""
			default:
				whitelist = tt.whitelist
			}
			t.Setenv("CONFIG_FILE", writeTestConfig(t, whitelist+`
service:
  servingUrl: "http://example.com"
  targetUrl: "`+target+`"
  type: "tool"
  model: "`+model+`"
  verifiability: "TeeML"
`+tt.extra))
			cfg := &Config{}
			err := loadConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want the config to load, got: %v", err)
				}
				if cfg.Service.InputPrice != "0" || cfg.Service.OutputPrice != "0" {
					t.Errorf("prices = %q/%q, want 0/0", cfg.Service.InputPrice, cfg.Service.OutputPrice)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("want an error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

// TestLoadConfig_EmbeddingRejectsServiceLevelModelAliases mirrors
// TestLoadConfig_EmbeddingRejectsServiceLevelUpstreamModel for
// service.modelAliases — same rewrite-path gap, same fix.
func TestLoadConfig_EmbeddingRejectsServiceLevelModelAliases(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "embedding"
  model: "qwen3.7-text-embedding"
  verifiability: "TeeML"
  modelAliases: ["qwen-text-embedding-legacy"]
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "modelAliases is only supported") {
		t.Fatalf("expected service-level modelAliases rejection for embedding, got: %v", err)
	}
}

// TestLoadConfig_EmbeddingRejectsServiceLevelCanonicalID mirrors the two
// tests above for service.canonicalId.
func TestLoadConfig_EmbeddingRejectsServiceLevelCanonicalID(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "embedding"
  model: "qwen3.7-text-embedding"
  verifiability: "TeeML"
  canonicalId: "qwen3.7-text-embedding"
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "canonicalId is only supported") {
		t.Fatalf("expected service-level canonicalId rejection for embedding, got: %v", err)
	}
}

func TestEffectiveAdditionalSecret(t *testing.T) {
	s := &Service{
		AdditionalSecret: map[string]string{
			"Authorization": "Bearer svc-key",
			"X-Common":      "shared",
		},
		ModelPricing: []ModelPricingEntry{
			{Model: "m-own", AdditionalSecret: map[string]string{"Authorization": "Bearer m-key"}},
			{Model: "m-plain"},
		},
	}
	if err := s.BuildModelPricingMap(); err != nil {
		t.Fatal(err)
	}

	// A per-model secret REPLACES the service-level map wholesale: only the
	// model's own headers apply, and the service-level X-Common does NOT ride
	// along (that stale-header leak is the whole point of wholesale replace).
	got := s.EffectiveAdditionalSecret("m-own")
	if got["Authorization"] != "Bearer m-key" {
		t.Errorf("m-own Authorization = %q; want per-model key", got["Authorization"])
	}
	if _, ok := got["X-Common"]; ok {
		t.Errorf("m-own leaked service-level X-Common: %v; want wholesale replace", got)
	}
	// A model without its own secret falls back to the service-level map.
	if got := s.EffectiveAdditionalSecret("m-plain"); got["Authorization"] != "Bearer svc-key" || got["X-Common"] != "shared" {
		t.Errorf("m-plain = %v; want full service-level map", got)
	}
	// Empty model (single-model / unresolved paths) yields the service-level map.
	if got := s.EffectiveAdditionalSecret(""); got["Authorization"] != "Bearer svc-key" {
		t.Errorf("empty model = %v; want service-level Authorization", got)
	}

	// Entry-only case: no service-level map, per-model provides the secret.
	sEntryOnly := &Service{
		ModelPricing: []ModelPricingEntry{
			{Model: "m1", AdditionalSecret: map[string]string{"Authorization": "Bearer m1-key"}},
		},
	}
	if err := sEntryOnly.BuildModelPricingMap(); err != nil {
		t.Fatal(err)
	}
	if got := sEntryOnly.EffectiveAdditionalSecret("m1"); got["Authorization"] != "Bearer m1-key" {
		t.Errorf("entry-only m1 = %v; want per-model key", got)
	}
	if got := sEntryOnly.EffectiveAdditionalSecret(""); got != nil {
		t.Errorf("entry-only empty model = %v; want nil (no service-level map)", got)
	}
}

func TestValidatePricingTiers_FractionalMultipliers(t *testing.T) {
	valid := [][]PricingTier{
		{{MaxInputTokens: 0, InputMultiplier: 1, OutputMultiplier: 1}}, // legacy 1x, no denominator
		{{MaxInputTokens: 32000, InputMultiplier: 1, OutputMultiplier: 1}, {MaxInputTokens: 0, InputMultiplier: 3, InputMultiplierDenominator: 2, OutputMultiplier: 5, OutputMultiplierDenominator: 2}}, // 1.5x / 2.5x
		{{MaxInputTokens: 0, InputMultiplier: 2, InputMultiplierDenominator: 2, OutputMultiplier: 2, OutputMultiplierDenominator: 2}},                                                                   // 2/2 = 1x exactly
	}
	for i, tiers := range valid {
		if err := validatePricingTiers("t", tiers); err != nil {
			t.Errorf("valid set %d rejected: %v", i, err)
		}
	}

	invalid := []struct {
		name  string
		tiers []PricingTier
	}{
		{"sub-1x fraction (2/3)", []PricingTier{{MaxInputTokens: 0, InputMultiplier: 2, InputMultiplierDenominator: 3, OutputMultiplier: 1}}},
		{"negative denominator", []PricingTier{{MaxInputTokens: 0, InputMultiplier: 3, InputMultiplierDenominator: -1, OutputMultiplier: 1}}},
		{"zero numerator", []PricingTier{{MaxInputTokens: 0, InputMultiplier: 0, OutputMultiplier: 1}}},
		{"output sub-1x", []PricingTier{{MaxInputTokens: 0, InputMultiplier: 1, OutputMultiplier: 3, OutputMultiplierDenominator: 4}}},
		{"effective ratio over cap", []PricingTier{{MaxInputTokens: 0, InputMultiplier: 1001, OutputMultiplier: 1}}},
		{"denominator over cap", []PricingTier{{MaxInputTokens: 0, InputMultiplier: 2000001, InputMultiplierDenominator: 2000000, OutputMultiplier: 1}}},
	}
	for _, c := range invalid {
		if err := validatePricingTiers("t", c.tiers); err == nil {
			t.Errorf("%s: expected rejection, got nil", c.name)
		}
	}
}

// The three enforceMaxCompletionTokens load checks are wired into loadConfig,
// not just implemented. Without a case at this level, deleting the call site
// leaves every unit test green.

func TestLoadConfig_EnforceMaxCompletionTokens_RejectsNonChatbot(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "text-to-image"
  model: "dall-e-3"
  providerType: "centralized"
  providerIdentity: "openai"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  enforceMaxCompletionTokens: true
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "enforceMaxCompletionTokens is only supported") {
		t.Fatalf("expected non-chatbot rejection, got: %v", err)
	}
}

// The clamp injects a cap under whichever spelling the model advertises, so
// without that declaration the spelling would be a guess — and a wrong guess
// fails every capless request on the service.
func TestLoadConfig_EnforceMaxCompletionTokens_RequiresSupportedParameters(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5.3"
  providerType: "centralized"
  providerIdentity: "zhipu"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  enforceMaxCompletionTokens: true
  modelInfo:
    name: "GLM-5.3"
    description: "test model"
    contextLength: 262144
    maxCompletionTokens: 32768
    architecture:
      modality: "text->text"
      inputModalities: ["text"]
      outputModalities: ["text"]
    supportedParameters:
      - temperature
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "supportedParameters") {
		t.Fatalf("expected a supportedParameters rejection, got: %v", err)
	}
}

// strip runs after the clamp and would delete the cap it just set.
func TestLoadConfig_EnforceMaxCompletionTokens_RejectsStrippingTheCap(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5.3"
  providerType: "centralized"
  providerIdentity: "zhipu"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  enforceMaxCompletionTokens: true
  stripBodyFields:
    - max_tokens
  modelInfo:
    name: "GLM-5.3"
    description: "test model"
    contextLength: 262144
    maxCompletionTokens: 32768
    architecture:
      modality: "text->text"
      inputModalities: ["text"]
      outputModalities: ["text"]
    supportedParameters:
      - max_tokens
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "strip runs after the clamp") {
		t.Fatalf("expected a strip-conflict rejection, got: %v", err)
	}
}

// inject is server-config-wins, so it overwrites the clamped value and can
// raise the cap above the advertised maximum.
func TestLoadConfig_EnforceMaxCompletionTokens_RejectsInjectingTheCap(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5.3"
  providerType: "centralized"
  providerIdentity: "zhipu"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  enforceMaxCompletionTokens: true
  injectBodyFields:
    max_tokens: 200000
  modelInfo:
    name: "GLM-5.3"
    description: "test model"
    contextLength: 262144
    maxCompletionTokens: 32768
    architecture:
      modality: "text->text"
      inputModalities: ["text"]
      outputModalities: ["text"]
    supportedParameters:
      - max_tokens
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "inject runs after the clamp") {
		t.Fatalf("expected an inject-conflict rejection, got: %v", err)
	}
}

// Without a positive advertised maximum the clamp has nothing to enforce and
// silently does nothing — the failure mode every other check on this flag
// exists to prevent.
func TestLoadConfig_EnforceMaxCompletionTokens_RequiresAPositiveCap(t *testing.T) {
	configPath := writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  type: "chatbot"
  model: "glm-5.3"
  providerType: "centralized"
  providerIdentity: "zhipu"
  verifiability: "TeeML"
  inputPrice: "10"
  outputPrice: "30"
  enforceMaxCompletionTokens: true
  modelInfo:
    name: "GLM-5.3"
    description: "test model"
    contextLength: 262144
    architecture:
      modality: "text->text"
      inputModalities: ["text"]
      outputModalities: ["text"]
    supportedParameters:
      - max_tokens
`)
	t.Setenv("CONFIG_FILE", configPath)
	if err := loadConfig(&Config{}); err == nil || !strings.Contains(err.Error(), "positive modelInfo.maxCompletionTokens") {
		t.Fatalf("expected a missing-cap rejection, got: %v", err)
	}
}

// --- providerType: spml -----------------------------------------------------
//
// The point of the type is the precondition block: each of these configs is one
// an operator could plausibly write and that cannot do what they think it does.
// A test per rule, because a validation nobody proves is a validation that rots.

func spmlConfig(t *testing.T, extra string) string {
	t.Helper()
	return `
service:
  servingUrl: "http://example.com"
  targetUrl: "http://verifier:8200/v1"
  model: "Qwen/Qwen3-0.6B"
  verifiability: "TeeML"
  providerType: "spml"
` + extra
}

func loadSPML(t *testing.T, extra string) error {
	t.Helper()
	t.Setenv("CONFIG_FILE", writeTestConfig(t, spmlConfig(t, extra)))
	return loadConfig(&Config{})
}

func TestSPML_Valid(t *testing.T) {
	err := loadSPML(t, `
spml:
  verifierUrl: "http://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
`)
	if err != nil {
		t.Fatalf("a complete spml config should load, got: %v", err)
	}
}

// There is no spml.enabled any more: the provider type is the switch. A config
// still carrying the old key must fail loudly rather than be ignored, which is
// what UnmarshalStrict gives us for free.
// spml.enabled was removed: providerType: spml is the switch. Unknown keys are
// ignored and reported rather than refused (see IgnoredConfigKeys), so the stale key
// must at least show up in that report. Ignoring it cannot silently turn spml off:
// spml still refuses to load without its verifier settings (RequiresVerifierURL).
func TestSPML_ReportsStaleEnabledKey(t *testing.T) {
	ignored, err := IgnoredConfigKeys([]byte(spmlConfig(t, "spml:\n  enabled: true\n")))
	if err != nil {
		t.Fatalf("IgnoredConfigKeys: %v", err)
	}
	for _, k := range ignored {
		if k.Key == "enabled" {
			return
		}
	}
	t.Errorf("the removed spml.enabled key must be reported as ignored, got: %v", ignored)
}

func TestSPML_VerifierCutBpsRange(t *testing.T) {
	for _, bps := range []string{"10001", "-1"} {
		err := loadSPML(t, `
spml:
  verifierUrl: "http://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
  payout:
    enabled: true
    verifierCutBps: `+bps+`
`)
		if err == nil || !strings.Contains(err.Error(), "verifierCutBps") {
			t.Errorf("verifierCutBps=%s must be refused, got: %v", bps, err)
		}
	}
}

// With payout on the spml recomputes each fee from the flat on-chain price, so
// any other pricing is refused — in the main file, in an overlay read at startup,
// and by the check the admin PUT runs on the merged config before it writes it.
// With payout off there is no invoice, and the pricing stays the operator's choice.
func TestSPML_PayoutRequiresFlatNativePricing(t *testing.T) {
	base := func(payout bool) string {
		return spmlConfig(t, fmt.Sprintf(`
  type: "chatbot"
  inputPrice: "1"
  outputPrice: "1"
priceFeed:
  sources: ["coingecko"]
  updateInterval: "1h"
  stalenessThreshold: "2h"
spml:
  verifierUrl: "http://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
  payout:
    enabled: %v
`, payout))
	}
	const tiers = "tieredPricing:\n  enabled: true\n  tiers:\n    - {maxInputTokens: 0, inputMultiplier: 2, outputMultiplier: 2}\n"
	usd := func(spelling string) string {
		return "service:\n  priceDenomination: " + spelling + "\n  inputPrice: \"\"\n  outputPrice: \"\"\n  inputPriceUSDPerMillionTokens: \"1\"\n  outputPriceUSDPerMillionTokens: \"1\"\n"
	}
	for _, tc := range []struct {
		name, pricing string
		payout        bool
		refused       string // named in the error; "" = loads
	}{
		{"flat", "", true, ""},
		{"tiers", tiers, true, "tieredPricing"},
		{"USD", usd("USD"), true, "priceDenomination"},
		{"usd", usd("usd"), true, "priceDenomination"},
		{"Usd", usd("Usd"), true, "priceDenomination"},
		{"tiers, payout off", tiers, false, ""},
		{"usd, payout off", usd("usd"), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged, _, err := ApplyOverlay([]byte(base(tc.payout)), []byte(tc.pricing))
			if err != nil {
				t.Fatal(err)
			}
			check := func(way string, err error) {
				t.Helper()
				if tc.refused == "" && err != nil {
					t.Errorf("%s: should load, got: %v", way, err)
				}
				if tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused) || !strings.Contains(err.Error(), "spml.payout.enabled")) {
					t.Errorf("%s: want a refusal naming %s and spml.payout.enabled, got: %v", way, tc.refused, err)
				}
			}
			check("admin PUT", ValidateConfigContent(merged))
			t.Setenv("CONFIG_FILE", writeTestConfig(t, string(merged)))
			check("main file", loadConfig(defaultConfig()))
			t.Setenv("CONFIG_FILE", writeTestConfig(t, base(tc.payout)))
			writeOverlay(t, tc.pricing)
			check("overlay at startup", loadConfig(defaultConfig()))
		})
	}
}

// spml.pendingMaxAgeSeconds: 24h unless the operator says otherwise, 0 is a real
// setting (never void a parked request) and must survive the default, and a
// negative age is refused rather than read as "off".
func TestSPML_PendingMaxAgeSeconds(t *testing.T) {
	const base = `
spml:
  verifierUrl: "http://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
`
	for _, tc := range []struct {
		extra string
		want  int
	}{
		{"", 86400},
		{"  pendingMaxAgeSeconds: 0\n", 0},
		{"  pendingMaxAgeSeconds: 3600\n", 3600},
	} {
		t.Setenv("CONFIG_FILE", writeTestConfig(t, spmlConfig(t, base+tc.extra)))
		cfg := defaultConfig()
		if err := loadConfig(cfg); err != nil {
			t.Fatalf("%q should load, got: %v", tc.extra, err)
		}
		if cfg.Spml.PendingMaxAgeSeconds != tc.want {
			t.Errorf("%q: pendingMaxAgeSeconds = %d, want %d", tc.extra, cfg.Spml.PendingMaxAgeSeconds, tc.want)
		}
	}

	err := loadSPML(t, base+"  pendingMaxAgeSeconds: -1\n")
	if err == nil || !strings.Contains(err.Error(), "pendingMaxAgeSeconds") {
		t.Errorf("a negative pendingMaxAgeSeconds must be refused, got: %v", err)
	}
}

func TestSPML_RequiresVerifierURL(t *testing.T) {
	err := loadSPML(t, `
spml:
  verifierAddress: "0x1111111111111111111111111111111111111111"
`)
	if err == nil || !strings.Contains(err.Error(), "requires spml.verifierUrl") {
		t.Errorf("spml without a verifier url must be refused, got: %v", err)
	}
}

func TestSPML_RequiresVerifierAddress(t *testing.T) {
	err := loadSPML(t, `
spml:
  verifierUrl: "http://verifier:8200"
`)
	if err == nil || !strings.Contains(err.Error(), "requires spml.verifierAddress") {
		t.Errorf("spml without a verifier address must be refused, got: %v", err)
	}
}

// https to a KMS-derived self-signed cert with no pin is an encrypted channel
// to an anonymous peer — worse than plaintext, because it looks authenticated.
func TestSPML_HTTPSRequiresPinOrAttestation(t *testing.T) {
	err := loadSPML(t, `
spml:
  verifierUrl: "https://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
`)
	if err == nil || !strings.Contains(err.Error(), "verifierKeyPin") {
		t.Errorf("https without a pin must be refused, got: %v", err)
	}

	if err := loadSPML(t, `
spml:
  verifierUrl: "https://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
  verifierKeyPin: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
`); err != nil {
		t.Errorf("https with a pin should load, got: %v", err)
	}
}

// A config still asking for the removed source must be refused, not quietly
// given the tappscan check instead: the operator asked for a specific evidence
// path and is entitled to hear that it is gone rather than to believe they are
// running something they are not.
func TestSPML_AttestationRejectsTappCliSource(t *testing.T) {
	err := loadSPML(t, `
spml:
  verifierUrl: "http://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
  attestation:
    enabled: true
    source: "tapp-cli"
`)
	if err == nil || !strings.Contains(err.Error(), "tappscan") {
		t.Errorf("the removed tapp-cli source must be refused, got: %v", err)
	}
}

// expected.image is what the measured boot chain is held against. Without it
// the check would pass on any image the spml happened to boot.
func TestSPML_AttestationRequiresExpectedImage(t *testing.T) {
	err := loadSPML(t, `
spml:
  verifierUrl: "http://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
  attestation:
    enabled: true
    source: "tappscan"
    appId: "spml-verifier"
    registry: "0x2222222222222222222222222222222222222222"
    rpcUrl: "https://rpc.example"
    tappscan:
      url: "https://scan.example"
      pubkeyPin: "0xbb"
`)
	if err == nil || !strings.Contains(err.Error(), "expected.image") {
		t.Errorf("attestation without expected.image must be refused, got: %v", err)
	}
}

// You cannot FP32-recompute someone else's API. With the flag gone that
// combination is not rejected — it is unrepresentable: a centralized provider
// simply is not spml, so the integration never runs, and leftover spml
// settings are inert configuration for a path that is off.
func TestSpmlInertOnForwarder(t *testing.T) {
	t.Setenv("CONFIG_FILE", writeTestConfig(t, `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://api.openai.com/v1"
  model: "gpt-4o"
  verifiability: "TeeML"
  providerType: "centralized"
  providerIdentity: "openai"
spml:
  verifierUrl: "http://verifier:8200"
`))
	cfg := &Config{}
	if err := loadConfig(cfg); err != nil {
		t.Fatalf("centralized config should still load: %v", err)
	}
	if cfg.Service.IsSPML() {
		t.Error("a centralized provider must never be spml")
	}
}

func TestSPMLPredicates(t *testing.T) {
	spml := &Service{ProviderType: constant.ProviderTypeSPML}
	if !spml.IsSPML() || spml.IsForwarder() || !spml.IsSelfHosted() {
		t.Error("spml must be self-hosted and not a forwarder")
	}
	dec := &Service{ProviderType: constant.ProviderTypeDecentralized}
	if dec.IsSPML() || !dec.IsSelfHosted() {
		t.Error("decentralized stays self-hosted and is not spml")
	}
	for _, pt := range []string{constant.ProviderTypeCentralized, constant.ProviderTypeStandard} {
		s := &Service{ProviderType: pt}
		if s.IsSelfHosted() || s.IsSPML() {
			t.Errorf("%s must not be self-hosted", pt)
		}
	}
}

func TestModelInfo_Validate_URLInputModalities(t *testing.T) {
	cases := []struct {
		name    string
		in, url []string
		wantErr bool
	}{
		{"unset ok", []string{"text", "image"}, nil, false},
		{"image and video ok", []string{"text", "image", "video"}, []string{"image", "video"}, false},
		{"not an input modality rejected", []string{"text", "image"}, []string{"video"}, true},
		{"text rejected", []string{"text", "image"}, []string{"text"}, true},
		{"typo rejected", []string{"text", "image"}, []string{"imgae"}, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m := validModelInfo()
			m.Architecture.InputModalities = tt.in
			m.Architecture.URLInputModalities = tt.url
			err := m.Validate("chatbot")
			if (err != nil) != tt.wantErr {
				t.Fatalf("wantErr=%v, got %v", tt.wantErr, err)
			}
		})
	}
	b, _ := json.Marshal(&ModelArchitecture{InputModalities: []string{"text", "image"}, URLInputModalities: []string{"image"}})
	if !strings.Contains(string(b), `"url_input_modalities":["image"]`) {
		t.Fatalf("published architecture lacks url_input_modalities: %s", b)
	}
	b, _ = json.Marshal(&ModelArchitecture{InputModalities: []string{"text"}})
	if strings.Contains(string(b), "url_input_modalities") {
		t.Fatalf("unset url_input_modalities must be omitted: %s", b)
	}
}

func TestModelInfo_Validate_MaxInputBytes(t *testing.T) {
	cases := []struct {
		name    string
		in      []string
		max     map[string]int64
		wantErr bool
	}{
		{"unset ok", []string{"text", "image"}, nil, false},
		{"image and video ok", []string{"text", "image", "video"}, map[string]int64{"image": 3932160, "video": 10485760}, false},
		{"not an input modality rejected", []string{"text", "image"}, map[string]int64{"video": 1}, true},
		{"audio rejected", []string{"text", "audio"}, map[string]int64{"audio": 1}, true},
		{"zero rejected", []string{"text", "image"}, map[string]int64{"image": 0}, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m := validModelInfo()
			m.Architecture.InputModalities = tt.in
			m.Architecture.MaxInputBytes = tt.max
			if err := m.Validate("chatbot"); (err != nil) != tt.wantErr {
				t.Fatalf("wantErr=%v, got %v", tt.wantErr, err)
			}
		})
	}
	b, _ := json.Marshal(&ModelArchitecture{InputModalities: []string{"text", "image"}, MaxInputBytes: map[string]int64{"image": 3932160}})
	if !strings.Contains(string(b), `"max_input_bytes":{"image":3932160}`) {
		t.Fatalf("published architecture lacks max_input_bytes: %s", b)
	}
	b, _ = json.Marshal(&ModelArchitecture{InputModalities: []string{"text"}})
	if strings.Contains(string(b), "max_input_bytes") {
		t.Fatalf("unset max_input_bytes must be omitted: %s", b)
	}
}

func TestLoadConfig_RequestProfile(t *testing.T) {
	const head = `
service:
  servingUrl: "http://example.com"
  targetUrl: "https://backend:8000"
  model: "glm-5.3"
  providerType: "centralized"
  providerIdentity: "self"
  verifiability: "TeeML"
`
	load := func(body string) (*Config, error) {
		t.Helper()
		t.Setenv("CONFIG_FILE", writeTestConfig(t, head+body))
		cfg := &Config{}
		return cfg, loadConfig(cfg)
	}

	cfg, err := load(`  type: "chatbot"
  requestProfile: "sglang"
  requestProfileEnforce: true
  modelPricing:
    - model: "glm-5.3"
      inputPrice: "10"
      outputPrice: "30"
    - model: "other"
      inputPrice: "10"
      outputPrice: "30"
      requestProfile: "sglang"
`)
	if err != nil {
		t.Fatalf("valid requestProfile should load, got: %v", err)
	}
	if !cfg.Service.RequestProfileEnforce || cfg.Service.RequestProfileFor("glm-5.3", "") != RequestProfileSGLang || cfg.Service.RequestProfileFor("other", "") != RequestProfileSGLang {
		t.Errorf("requestProfile not resolved: %+v", cfg.Service)
	}

	// Only one entry sets a profile: that model gets it, the other gets none.
	cfg, err = load(`  type: "chatbot"
  modelPricing:
    - model: "glm-5.3"
      inputPrice: "10"
      outputPrice: "30"
      requestProfile: "sglang"
    - model: "other"
      inputPrice: "10"
      outputPrice: "30"
`)
	if err != nil {
		t.Fatalf("per-model requestProfile should load, got: %v", err)
	}
	if got := cfg.Service.RequestProfileFor("glm-5.3", ""); got != RequestProfileSGLang {
		t.Errorf("per-model profile for glm-5.3 = %q, want %q", got, RequestProfileSGLang)
	}
	if got := cfg.Service.RequestProfileFor("other", ""); got != "" {
		t.Errorf("profile for other = %q, want none", got)
	}

	for name, body := range map[string]string{
		"unknown profile": `  type: "chatbot"
  inputPrice: "10"
  outputPrice: "30"
  requestProfile: "vllm"
`,
		"unknown per-model profile": `  type: "chatbot"
  modelPricing:
    - model: "glm-5.3"
      inputPrice: "10"
      outputPrice: "30"
      requestProfile: "SGLang"
`,
		"non-chatbot": `  type: "text-to-image"
  inputPrice: "10"
  outputPrice: "30"
  requestProfile: "sglang"
`,
	} {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), "requestProfile") {
			t.Errorf("%s: want a requestProfile load error, got %v", name, err)
		}
	}
}

func TestModelInfo_Validate_ThinkingTypes(t *testing.T) {
	cases := []struct {
		name    string
		types   []string
		params  []string
		formats []string
		wantErr string
	}{
		{"unset ok", nil, []string{"temperature"}, nil, ""},
		{"minimax-m3 ok", []string{"adaptive", "disabled"}, []string{"temperature", ParamThinking}, nil, ""},
		{"cannot disable ok", []string{"adaptive", "enabled"}, []string{ParamThinking}, nil, ""},
		{"openai surface ok", []string{"adaptive"}, []string{ParamThinking}, []string{"openai"}, ""},
		{"case-insensitive ok", []string{" Adaptive", "DISABLED "}, []string{ParamThinking}, nil, ""},
		// A typo would put a value the upstream rejects on every thinking request.
		{"unknown type rejected", []string{"adaptive", "auto"}, []string{ParamThinking}, nil, "unknown type"},
		// Off alone gives the broker nothing to write for reasoning on.
		{"disabled only rejected", []string{"disabled"}, []string{ParamThinking}, nil, "must include"},
		// Declared types without the object they belong to are inert.
		{"requires thinking", []string{"adaptive"}, []string{"temperature", "reasoning_split"}, nil, "requires"},
		// On the anthropic surface `thinking` is never translated, so inert too.
		{"anthropic surface rejected", []string{"adaptive"}, []string{ParamThinking}, []string{"openai", " Anthropic"}, "no effect"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m := validModelInfo()
			m.ThinkingTypes = tt.types
			m.SupportedParameters = tt.params
			m.SupportedFormats = tt.formats
			err := m.Validate("chatbot")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// A bare integer for a time.Duration decodes as nanoseconds: `interval: 600`
// made the attestation loop poll tappscan without pause. It is read as seconds.
func TestSPML_AttestationIntervalBareIntegerIsSeconds(t *testing.T) {
	for in, want := range map[string]time.Duration{"600": 10 * time.Minute, `"45s"`: 45 * time.Second, "0": 10 * time.Minute} {
		cfg := &Config{}
		t.Setenv("CONFIG_FILE", writeTestConfig(t, spmlConfig(t, "spml:\n  verifierUrl: \"http://verifier:8200\"\n"+
			"  verifierAddress: \"0x1111111111111111111111111111111111111111\"\n  attestation:\n    interval: "+in+"\n")))
		if err := loadConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Spml.Attestation.IntervalOrDefault(); got != want {
			t.Errorf("interval: %s -> %s, want %s", in, got, want)
		}
	}
}

// Each of these passed validation and panicked in the boot path instead
// (ctrl.newSPMLSetup), which the controller's config validation never runs.
func TestSPML_RefusesMalformedValues(t *testing.T) {
	const pin = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	attestation := func(onFail, scanURL, scanPin string) string {
		return `
spml:
  verifierUrl: "https://verifier:8200"
  verifierAddress: "0x1111111111111111111111111111111111111111"
  attestation:
    enabled: true
    onFail: "` + onFail + `"
    appId: "spml-verifier"
    registry: "0x2222222222222222222222222222222222222222"
    rpcUrl: "https://rpc.example"
    tappscan:
      url: "` + scanURL + `"
      pubkeyPin: "` + scanPin + `"
    expected:
      image: "gcp/uki/v0.7.0/dev.json"
`
	}
	if err := loadSPML(t, attestation("warn-only", "https://scan.example", pin)); err != nil {
		t.Fatalf("a well-formed attestation config should load, got: %v", err)
	}
	for name, tc := range map[string]struct{ cfg, want string }{
		"verifierAddress": {"spml:\n  verifierUrl: \"http://verifier:8200\"\n  verifierAddress: \"0x1234\"\n", "spml.verifierAddress"},
		"verifierKeyPin":  {"spml:\n  verifierUrl: \"https://verifier:8200\"\n  verifierAddress: \"0x1111111111111111111111111111111111111111\"\n  verifierKeyPin: \"0xzz\"\n", "spml.verifierKeyPin"},
		"onFail":          {attestation("block", "https://scan.example", pin), "onFail"},
		"tappscan pin":    {attestation("", "https://scan.example", "0xbb"), "tappscan.pubkeyPin"},
		"tappscan url":    {attestation("", "http://scan.example", pin), "tappscan.url"},
	} {
		if err := loadSPML(t, tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want a validation error naming %s, got: %v", name, tc.want, err)
		}
	}
}
