package llm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"pinea-core/internal/config"
)

type ProviderPreset struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	Badge              string   `json:"badge,omitempty"`
	SupportsRouter     bool     `json:"supports_router"`
	DefaultProtocol    string   `json:"default_protocol"`
	Protocols          []string `json:"protocols"`
	DefaultBaseURL     string   `json:"default_base_url,omitempty"`
	ZenBaseURL         string   `json:"zen_base_url,omitempty"`
	DefaultModel       string   `json:"default_model"`
	Models             []string `json:"models,omitempty"`
	DefaultRegion      string   `json:"default_region,omitempty"`
	AuthModes          []string `json:"auth_modes"`
	SubProviders       []string `json:"sub_providers,omitempty"`
	DefaultSubProvider string   `json:"default_sub_provider,omitempty"`
	NeedsAPIKey        bool     `json:"needs_api_key"`
	NeedsBaseURL       bool     `json:"needs_base_url"`
}

type ProviderStatus struct {
	Provider     string           `json:"provider"`
	Protocol     string           `json:"protocol,omitempty"`
	AuthMode     string           `json:"auth_mode,omitempty"`
	Region       string           `json:"region,omitempty"`
	SubProvider  string           `json:"sub_provider,omitempty"`
	AccountID    string           `json:"account_id,omitempty"`
	ProxyURL     string           `json:"proxy_url,omitempty"`
	Model        string           `json:"model"`
	BaseURL      string           `json:"base_url"`
	HasAPIKey    bool             `json:"has_api_key"`
	APIKeyHint   string           `json:"api_key_hint"`
	Ready        bool             `json:"ready"`
	Reason       string           `json:"reason"`
	Presets      []ProviderPreset `json:"presets"`
	DetectedCLIs map[string]bool  `json:"detected_clis"`
}

func ProviderPresets() []ProviderPreset {
	specs := config.ProviderSpecs()
	out := make([]ProviderPreset, 0, len(specs))
	for _, s := range specs {
		out = append(out, ProviderPreset{
			ID:                 s.ID,
			Label:              s.Label,
			Badge:              s.Badge,
			SupportsRouter:     s.SupportsRouter,
			DefaultProtocol:    s.DefaultProtocol,
			Protocols:          append([]string(nil), s.Protocols...),
			DefaultBaseURL:     s.DefaultBaseURL,
			ZenBaseURL:         s.ZenBaseURL,
			DefaultModel:       s.DefaultModel,
			Models:             append([]string(nil), s.Models...),
			DefaultRegion:      s.DefaultRegion,
			AuthModes:          append([]string(nil), s.AuthModes...),
			SubProviders:       append([]string(nil), s.SubProviders...),
			DefaultSubProvider: s.DefaultSubProvider,
			NeedsAPIKey:        s.NeedsAPIKey,
			NeedsBaseURL:       s.NeedsBaseURL,
		})
	}
	return out
}

func DetectCLIs() map[string]bool {
	names := []string{"codex", "hermes", "agy", "qodercli", "codebuddy", "gemini", "claude", "opencode"}
	out := make(map[string]bool, len(names))
	for _, name := range names {
		_, ok := resolveCLIPath(name, "")
		out[name] = ok
	}
	return out
}

func RedactAPIKey(key string) (bool, string) {
	return config.RedactSecret(key)
}

// ResolveCLIPath locates a CLI binary checking explicit override, standard device paths, and PATH.
func ResolveCLIPath(defaultName, override string) (string, bool) {
	return resolveCLIPath(defaultName, override)
}

func resolveCLIPath(defaultName, override string) (string, bool) {
	if target := strings.TrimSpace(override); target != "" {
		if resolved, err := exec.LookPath(target); err == nil {
			return resolved, true
		}
		return "", false
	}

	candidates := []string{
		filepath.Join("/root/.pinea/bin", defaultName),
		filepath.Join("/root/.pinea/hermes/bin", defaultName),
		filepath.Join("/usr/local/bin", defaultName),
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, true
		}
	}

	resolved, err := exec.LookPath(defaultName)
	if err != nil {
		return "", false
	}
	return resolved, true
}

type errorChatClient struct {
	err error
}

func (e errorChatClient) StreamChat(_ context.Context, _ ChatRequest, _ func(string)) (*ChatResponse, error) {
	return nil, e.err
}

// InspectProvider constructs the runtime ChatClient and redacted ProviderStatus for cfg.
func InspectProvider(cfg config.LLMConfig) (ChatClient, ProviderStatus) {
	cfg = config.NormalizeLLMConfig(cfg)
	detected := DetectCLIs()
	hasKey, keyHint := RedactAPIKey(cfg.APIKey)

	status := ProviderStatus{
		Provider:     cfg.Provider,
		Protocol:     cfg.Protocol,
		AuthMode:     cfg.AuthMode,
		Region:       cfg.Region,
		SubProvider:  cfg.SubProvider,
		AccountID:    cfg.AccountID,
		ProxyURL:     cfg.ProxyURL,
		Model:        cfg.Model,
		BaseURL:      cfg.BaseURL,
		HasAPIKey:    hasKey,
		APIKeyHint:   keyHint,
		Presets:      ProviderPresets(),
		DetectedCLIs: detected,
	}

	if !config.IsValidProvider(cfg.Provider) {
		err := fmt.Errorf("unsupported provider: %s", cfg.Provider)
		status.Ready = false
		status.Reason = err.Error()
		return errorChatClient{err: err}, status
	}

	// Preserve legacy OpenCode server transport when configured for a local opencode serve instance.
	if cfg.Provider == "opencode" && cfg.Protocol == "opencode_server" {
		client := NewOpenCodeClient(cfg)
		if cfg.BaseURL == "" {
			status.Ready = false
			status.Reason = "base_url is required"
		} else {
			status.Ready = true
		}
		return client, status
	}

	isLegacyPlan := cfg.Provider == "chatgpt_plan" || cfg.Provider == "gemini_plan" || cfg.Provider == "claude_plan"
	if isLegacyPlan && cfg.BaseURL == "" && cfg.Protocol == "" {
		cfg.Protocol = "cli"
		status.Protocol = "cli"
	}

	switch cfg.Protocol {
	case "cli":
		cliName := cliBinaryName(cfg.Provider)
		resolved, ok := resolveCLIPath(cliName, cfg.CLIPath)
		if !ok {
			status.Ready = false
			status.Reason = fmt.Sprintf("%s CLI not found; install %s or set base_url", cliName, cliName)
			return NewCLIPlanClient(cfg, ""), status
		}
		status.Ready = true
		return NewCLIPlanClient(cfg, resolved), status

	case "openai_responses":
		client := NewResponsesClient(cfg)
		status.Ready, status.Reason = validateWireStatus(cfg, isLegacyPlan)
		return client, status

	case "anthropic":
		client := NewAnthropicClient(cfg)
		status.Ready, status.Reason = validateWireStatus(cfg, isLegacyPlan)
		return client, status

	case "gemini_native":
		client := NewGeminiNativeClient(cfg)
		status.Ready, status.Reason = validateWireStatus(cfg, isLegacyPlan)
		return client, status

	case "openai_chat", "":
		client := NewOpenAIClient(cfg)
		if cfg.Provider == "openbmb" && cfg.AuthMode == "map_device" {
			stateDir := cfg.EffectiveMapStateDir()
			binding, err := LoadMAPBinding(stateDir)
			if err != nil || binding == nil || strings.TrimSpace(binding.State) != "bound" || strings.TrimSpace(binding.APIKey) == "" {
				status.Ready = false
				status.Reason = "openbmb map_device is not bound; scan QR code to bind"
				return client, status
			}
			keyPath := filepath.Join(stateDir, "device_p256.pem")
			if _, err := LoadMAPP256PrivateKey(keyPath); err != nil {
				status.Ready = false
				status.Reason = fmt.Sprintf("openbmb device key invalid or missing: %v", err)
				return client, status
			}
			status.HasAPIKey, status.APIKeyHint = RedactAPIKey(binding.APIKey)
			status.Ready = true
			status.Reason = ""
			return client, status
		}
		status.Ready, status.Reason = validateWireStatus(cfg, isLegacyPlan)
		return client, status

	default:
		err := fmt.Errorf("unsupported protocol: %s", cfg.Protocol)
		status.Ready = false
		status.Reason = err.Error()
		return errorChatClient{err: err}, status
	}
}

func validateWireStatus(cfg config.LLMConfig, allowEmptyKey bool) (bool, string) {
	if cfg.BaseURL == "" {
		return false, "base_url is required"
	}
	if cfg.APIKey == "" && len(cfg.ExtraHeaders) == 0 && !allowEmptyKey {
		return false, "api_key is required"
	}
	return true, ""
}

func NewClient(cfg config.LLMConfig) ChatClient {
	client, _ := InspectProvider(cfg)
	return client
}

func NewChatClient(cfg config.LLMConfig) ChatClient {
	return NewClient(cfg)
}
