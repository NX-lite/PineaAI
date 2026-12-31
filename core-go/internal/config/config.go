package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type LLMConfig struct {
	Provider           string            `yaml:"provider" json:"provider"`
	Protocol           string            `yaml:"protocol" json:"protocol,omitempty"`
	AuthMode           string            `yaml:"auth_mode" json:"auth_mode,omitempty"`
	Region             string            `yaml:"region" json:"region,omitempty"`
	BaseURL            string            `yaml:"base_url" json:"base_url"`
	APIKey             string            `yaml:"api_key" json:"api_key"`
	Model              string            `yaml:"model" json:"model"`
	CLIPath            string            `yaml:"cli_path" json:"cli_path,omitempty"`
	OpenCodeProvider   string            `yaml:"opencode_provider" json:"opencode_provider,omitempty"`
	ProxyURL           string            `yaml:"proxy_url" json:"proxy_url,omitempty"`
	ExtraHeaders       map[string]string `yaml:"extra_headers" json:"extra_headers,omitempty"`
	ModelAliases       map[string]string `yaml:"model_aliases" json:"model_aliases,omitempty"`
	AccountID          string            `yaml:"account_id" json:"account_id,omitempty"`
	SubProvider        string            `yaml:"sub_provider" json:"sub_provider,omitempty"`
	CodexHome          string            `yaml:"codex_home" json:"codex_home,omitempty"`
	HermesHome         string            `yaml:"hermes_home" json:"hermes_home,omitempty"`
	MapStateDir        string            `yaml:"map_state_dir" json:"map_state_dir,omitempty"`
	MaxContextMessages int               `yaml:"max_context_messages" json:"max_context_messages,omitempty"`
	Temperature        float64           `yaml:"temperature" json:"temperature,omitempty"`
	TimeoutSeconds     int               `yaml:"timeout_seconds" json:"timeout_seconds,omitempty"`
}

const DefaultMapStateDir = "/root/.config/modelbest"

// EffectiveMapStateDir returns the MAP binding state directory, honoring override, MAP_STATE_DIR, then DefaultMapStateDir.
func EffectiveMapStateDir(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("MAP_STATE_DIR")); s != "" {
		return s
	}
	return DefaultMapStateDir
}

// EffectiveMapStateDir resolves the MAP binding state directory for this LLMConfig.
func (c LLMConfig) EffectiveMapStateDir() string {
	return EffectiveMapStateDir(c.MapStateDir)
}

// NormalizeMAPBaseURL ensures an OpenBMB MAP API base URL ends with /v1.
func NormalizeMAPBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" {
		return "https://api.modelbest.cn/v1"
	}
	if !strings.HasSuffix(u, "/v1") {
		u += "/v1"
	}
	return u
}

type ProviderSpec struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	Badge              string   `json:"badge"`
	SupportsRouter     bool     `json:"supports_router"`
	DefaultProtocol    string   `json:"default_protocol"`
	Protocols          []string `json:"protocols"`
	DefaultBaseURL     string   `json:"default_base_url"`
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

func ProviderSpecs() []ProviderSpec {
	return []ProviderSpec{
		{
			ID:              "openbmb",
			Label:           "OpenBMB MAP",
			Badge:           "松果CAM",
			SupportsRouter:  true,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat"},
			DefaultBaseURL:  "https://api.modelbest.cn/v1",
			DefaultModel:    "MiniCPM-V-4.7-1B",
			Models:          []string{"MiniCPM-V-4.7-35B-A3B", "MiniCPM-V-4.7-1B", "MiniCPM-o-5.5", "MiniCPM5-15B-A2.5B", "MiniCPM5-2B", "MiniCPM-OCR-1.0"},
			AuthModes:       []string{"map_device", "api_key"},
			NeedsAPIKey:     false,
			NeedsBaseURL:    false,
		},
		{
			ID:              "codex",
			Label:           "Codex",
			Badge:           "路由",
			SupportsRouter:  true,
			DefaultProtocol: "openai_responses",
			Protocols:       []string{"openai_responses", "cli", "openai_chat"},
			DefaultBaseURL:  "https://api.openai.com/v1",
			DefaultModel:    "gpt-5.2-codex",
			Models:          []string{"gpt-5.2-codex", "gpt-5.3-codex", "gpt-5.1-codex", "gpt-5.1-codex-mini", "codex-plan", "gpt-4.1"},
			AuthModes:       []string{"codex_device", "api_key"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:              "opencode",
			Label:           "OpenCode",
			Badge:           "Go/Zen",
			SupportsRouter:  true,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat", "anthropic", "openai_responses"},
			DefaultBaseURL:  "https://opencode.ai/zen/go/v1",
			ZenBaseURL:      "https://opencode.ai/zen/v1",
			DefaultModel:    "glm-5",
			Models:          []string{"glm-5", "kimi-k2.5", "minimax-m2.5", "claude-sonnet-4-5", "gpt-5.2"},
			AuthModes:       []string{"api_key"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:              "antigravity",
			Label:           "Antigravity",
			Badge:           "",
			SupportsRouter:  true,
			DefaultProtocol: "gemini_native",
			Protocols:       []string{"gemini_native", "cli", "openai_chat"},
			DefaultBaseURL:  "https://generativelanguage.googleapis.com",
			DefaultModel:    "gemini-2.5-flash",
			Models:          []string{"gemini-2.5-flash", "gemini-2.5-pro", "gemini-2.0-flash", "claude-sonnet-4-5"},
			AuthModes:       []string{"api_key", "agy_code"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    false,
		},
		{
			ID:              "claude_code",
			Label:           "Claude Code",
			Badge:           "路由",
			SupportsRouter:  true,
			DefaultProtocol: "anthropic",
			Protocols:       []string{"anthropic", "openai_chat"},
			DefaultBaseURL:  "https://api.anthropic.com",
			DefaultModel:    "claude-sonnet-4-5",
			Models:          []string{"claude-sonnet-4-5", "claude-opus-4-5", "claude-haiku-4-5", "claude-sonnet-4-20250514"},
			AuthModes:       []string{"api_key", "bearer"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:              "github_copilot",
			Label:           "GitHub Copilot",
			Badge:           "设备码",
			SupportsRouter:  false,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat"},
			DefaultBaseURL:  "https://models.github.ai/inference",
			DefaultModel:    "openai/gpt-4.1-mini",
			Models:          []string{"openai/gpt-4.1-mini", "openai/gpt-4.1", "anthropic/claude-sonnet-4", "google/gemini-2.5-flash"},
			AuthModes:       []string{"github_device", "bearer"},
			NeedsAPIKey:     false,
			NeedsBaseURL:    false,
		},
		{
			ID:              "workbuddy",
			Label:           "WorkBuddy",
			Badge:           "腾讯云",
			SupportsRouter:  true,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat", "anthropic"},
			DefaultBaseURL:  "https://api.lkeap.cloud.tencent.com/coding/v3",
			DefaultModel:    "hunyuan-turbos-latest",
			Models:          []string{"hunyuan-turbos-latest", "hunyuan-t1-latest", "deepseek-v3", "glm-4.7"},
			AuthModes:       []string{"api_key", "bearer"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:              "codebuddy",
			Label:           "CodeBuddy",
			Badge:           "腾讯云",
			SupportsRouter:  true,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat", "anthropic", "cli"},
			DefaultBaseURL:  "https://api.lkeap.cloud.tencent.com/coding/v3",
			DefaultModel:    "hunyuan-turbos-latest",
			Models:          []string{"hunyuan-turbos-latest", "hunyuan-t1-latest", "deepseek-v3", "glm-4.7"},
			AuthModes:       []string{"api_key", "bearer"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:              "zcode",
			Label:           "ZCode",
			Badge:           "GLM",
			SupportsRouter:  true,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat", "anthropic"},
			DefaultBaseURL:  "https://open.bigmodel.cn/api/coding/paas/v4",
			DefaultModel:    "glm-4.7",
			Models:          []string{"glm-4.7", "glm-4.5", "glm-4.5-air", "glm-5"},
			DefaultRegion:   "cn",
			AuthModes:       []string{"api_key"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:              "qoder",
			Label:           "Qoder",
			Badge:           "PAT/BYOK",
			SupportsRouter:  true,
			DefaultProtocol: "openai_responses",
			Protocols:       []string{"openai_responses", "openai_chat", "anthropic", "cli"},
			DefaultBaseURL:  "",
			DefaultModel:    "",
			Models:          []string{"qwen3-coder-plus", "claude-sonnet-4-5", "gpt-4.1", "deepseek-v3"},
			AuthModes:       []string{"pat", "api_key"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    true,
		},
		{
			ID:                 "hermes",
			Label:              "Hermes Agent",
			Badge:              "Ultra白名单",
			SupportsRouter:     false,
			DefaultProtocol:    "cli",
			Protocols:          []string{"cli", "openai_chat"},
			DefaultBaseURL:     "",
			DefaultModel:       "gemini-4-hydrogen",
			Models:             []string{"gemini-4-hydrogen", "gemini-2.5-pro", "gemini-2.5-flash", "gpt-5.2-codex", "claude-sonnet-4-5"},
			AuthModes:          []string{"hermes_oauth", "api_key"},
			SubProviders:       []string{"google-ai-ultra", "openai-codex", "nous", "xai-oauth", "minimax-oauth", "openrouter", "gemini", "zai", "anthropic"},
			DefaultSubProvider: "google-ai-ultra",
			NeedsAPIKey:        false,
			NeedsBaseURL:       false,
		},
	}
}

func LookupProviderSpec(provider string) (ProviderSpec, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	for _, spec := range ProviderSpecs() {
		if spec.ID == p {
			return spec, true
		}
	}
	return ProviderSpec{}, false
}

func ZCodeBaseURL(region, protocol string) string {
	r := strings.ToLower(strings.TrimSpace(region))
	p := strings.ToLower(strings.TrimSpace(protocol))
	if r == "intl" {
		if p == "anthropic" {
			return "https://api.z.ai/api/anthropic"
		}
		return "https://api.z.ai/api/coding/paas/v4"
	}
	if p == "anthropic" {
		return "https://open.bigmodel.cn/api/anthropic"
	}
	return "https://open.bigmodel.cn/api/coding/paas/v4"
}

type VoiceConfig struct {
	ASRProvider string `yaml:"asr_provider"`
	TTSProvider string `yaml:"tts_provider"`
	Trigger     string `yaml:"trigger"`
	EchoTailMS  int    `yaml:"echo_tail_ms"`
	ASRBaseURL  string `yaml:"asr_base_url"`
	ASRAPIKey   string `yaml:"asr_api_key"`
	ASRModel    string `yaml:"asr_model"`
	TTSBaseURL  string `yaml:"tts_base_url"`
	TTSAPIKey   string `yaml:"tts_api_key"`
	TTSModel    string `yaml:"tts_model"`
	TTSVoice    string `yaml:"tts_voice"`
}

type VideoConfig struct {
	PreferredSource string `yaml:"preferred_source"`
	Width           int    `yaml:"width"`
	Height          int    `yaml:"height"`
	JPEGQuality     int    `yaml:"jpeg_quality"`
}

type HIDConfig struct {
	PreferredBackend string   `yaml:"preferred_backend"`
	SerialPorts      []string `yaml:"serial_ports"`
	WatchdogMS       int      `yaml:"watchdog_ms"`
}

type SafetyConfig struct {
	EStopDefault             bool     `yaml:"estop_default"`
	BlockedBashPatterns      []string `yaml:"blocked_bash_patterns"`
	ConfirmHighRisk          bool     `yaml:"confirm_high_risk"`
	PermissionTimeoutSeconds int      `yaml:"permission_timeout_seconds"`
}

type MCPServerConfig struct {
	Name           string            `yaml:"name"`
	URL            string            `yaml:"url"`
	Headers        map[string]string `yaml:"headers"`
	Enabled        *bool             `yaml:"enabled"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
}

func (m MCPServerConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

type CoreConfig struct {
	Listen        string            `yaml:"listen"`
	DataDir       string            `yaml:"data_dir"`
	WorkspaceDir  string            `yaml:"workspace_dir"`
	HWURL         string            `yaml:"hw_url"`
	MaxIterations int               `yaml:"max_iterations"`
	MCPServers    []MCPServerConfig `yaml:"mcp_servers"`
}

type Config struct {
	LLM    LLMConfig    `yaml:"llm"`
	Voice  VoiceConfig  `yaml:"voice"`
	Video  VideoConfig  `yaml:"video"`
	HID    HIDConfig    `yaml:"hid"`
	Safety SafetyConfig `yaml:"safety"`
	Core   CoreConfig   `yaml:"core"`
}

func Default() *Config {
	return &Config{
		LLM: LLMConfig{
			Provider:           "openai",
			Protocol:           "openai_chat",
			BaseURL:            "https://api.openai.com/v1",
			Model:              "gpt-4o-mini",
			MaxContextMessages: 24,
			Temperature:        0.2,
			TimeoutSeconds:     60,
		},
		Voice: VoiceConfig{
			ASRProvider: "openai",
			TTSProvider: "openai",
			Trigger:     "ptt",
			EchoTailMS:  250,
		},
		Video: VideoConfig{
			PreferredSource: "auto",
			Width:           1280,
			Height:          720,
			JPEGQuality:     80,
		},
		HID: HIDConfig{
			PreferredBackend: "auto",
			SerialPorts:      []string{"/dev/ttyUSB0", "/dev/ttyACM0"},
			WatchdogMS:       1500,
		},
		Safety: SafetyConfig{
			EStopDefault:             false,
			ConfirmHighRisk:          true,
			PermissionTimeoutSeconds: 60,
			BlockedBashPatterns: []string{
				`(?:^|[;&|(\s])(?:/bin/|/usr/bin/)?rm\s+(?:-[a-zA-Z]*[rR][a-zA-Z]*f[a-zA-Z]*|-[a-zA-Z]*f[a-zA-Z]*[rR][a-zA-Z]*)\s+(?:-[a-zA-Z-]+\s+)*/\*?(?:\s|$|[;|&)])`,
				`(?:^|[;&|(\s])(?:/bin/|/usr/bin/)?rm\s+(?:-[rRfF]+\s+|--recursive\s+|--force\s+|--no-preserve-root\s+){2,}/\*?(?:\s|$|[;|&)])`,
				`\bmkfs(?:\.[a-z0-9]+)?\b`,
				`\bdd\s+if=`,
				`:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`,
				`\bshutdown\b`,
				`\breboot\b`,
				`\bpoweroff\b`,
				`\bchmod\s+(?:-[a-zA-Z]*R[a-zA-Z]*|--recursive)\s+0?777\s+/(?:\*|\s|$|[;|&)])`,
			},
		},
		Core: CoreConfig{
			Listen:        "127.0.0.1:4096",
			DataDir:       "./data",
			WorkspaceDir:  ".",
			HWURL:         "http://127.0.0.1:8080",
			MaxIterations: 12,
		},
	}
}

var bracedEnvPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-(.*?))?\}`)

// ExpandEnvBraced expands ${VAR} and ${VAR:-default} placeholders without disturbing bare $ signs.
func ExpandEnvBraced(input string) string {
	return bracedEnvPattern.ReplaceAllStringFunc(input, func(match string) string {
		groups := bracedEnvPattern.FindStringSubmatch(match)
		if len(groups) < 2 {
			return match
		}
		if val, ok := os.LookupEnv(groups[1]); ok && val != "" {
			return val
		}
		if len(groups) >= 3 {
			return groups[2]
		}
		return ""
	})
}

func (c *Config) ExpandEnv() {
	c.LLM.Provider = ExpandEnvBraced(c.LLM.Provider)
	c.LLM.Protocol = ExpandEnvBraced(c.LLM.Protocol)
	c.LLM.AuthMode = ExpandEnvBraced(c.LLM.AuthMode)
	c.LLM.Region = ExpandEnvBraced(c.LLM.Region)
	c.LLM.BaseURL = ExpandEnvBraced(c.LLM.BaseURL)
	c.LLM.APIKey = ExpandEnvBraced(c.LLM.APIKey)
	c.LLM.Model = ExpandEnvBraced(c.LLM.Model)
	c.LLM.CLIPath = ExpandEnvBraced(c.LLM.CLIPath)
	c.LLM.OpenCodeProvider = ExpandEnvBraced(c.LLM.OpenCodeProvider)
	c.LLM.ProxyURL = ExpandEnvBraced(c.LLM.ProxyURL)
	c.LLM.AccountID = ExpandEnvBraced(c.LLM.AccountID)
	c.LLM.SubProvider = ExpandEnvBraced(c.LLM.SubProvider)
	c.LLM.CodexHome = ExpandEnvBraced(c.LLM.CodexHome)
	c.LLM.HermesHome = ExpandEnvBraced(c.LLM.HermesHome)
	c.LLM.MapStateDir = ExpandEnvBraced(c.LLM.MapStateDir)
	for k, v := range c.LLM.ExtraHeaders {
		c.LLM.ExtraHeaders[k] = ExpandEnvBraced(v)
	}
	for k, v := range c.LLM.ModelAliases {
		c.LLM.ModelAliases[k] = ExpandEnvBraced(v)
	}

	c.Voice.ASRBaseURL = ExpandEnvBraced(c.Voice.ASRBaseURL)
	c.Voice.ASRAPIKey = ExpandEnvBraced(c.Voice.ASRAPIKey)
	c.Voice.ASRModel = ExpandEnvBraced(c.Voice.ASRModel)
	c.Voice.TTSBaseURL = ExpandEnvBraced(c.Voice.TTSBaseURL)
	c.Voice.TTSAPIKey = ExpandEnvBraced(c.Voice.TTSAPIKey)
	c.Voice.TTSModel = ExpandEnvBraced(c.Voice.TTSModel)
	c.Voice.TTSVoice = ExpandEnvBraced(c.Voice.TTSVoice)

	c.Core.Listen = ExpandEnvBraced(c.Core.Listen)
	c.Core.DataDir = ExpandEnvBraced(c.Core.DataDir)
	c.Core.WorkspaceDir = ExpandEnvBraced(c.Core.WorkspaceDir)
	c.Core.HWURL = ExpandEnvBraced(c.Core.HWURL)

	for i := range c.Core.MCPServers {
		c.Core.MCPServers[i].Name = ExpandEnvBraced(c.Core.MCPServers[i].Name)
		c.Core.MCPServers[i].URL = ExpandEnvBraced(c.Core.MCPServers[i].URL)
		for k, v := range c.Core.MCPServers[i].Headers {
			c.Core.MCPServers[i].Headers[k] = ExpandEnvBraced(v)
		}
	}
}

func IsValidProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openbmb", "codex", "opencode", "antigravity", "claude_code", "github_copilot",
		"workbuddy", "codebuddy", "zcode", "qoder", "hermes",
		"chatgpt_plan", "gemini_plan", "claude_plan", "gemini_api", "openai", "openrouter":
		return true
	default:
		return false
	}
}

func IsValidProtocol(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "openai_chat", "openai_responses", "anthropic", "gemini_native", "cli", "opencode_server":
		return true
	default:
		return false
	}
}

// NormalizeLLMConfig applies canonical defaults and whitespace trimming per provider.
func NormalizeLLMConfig(cfg LLMConfig) LLMConfig {
	cfg.Provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
	if cfg.Provider == "" {
		cfg.Provider = "openai"
	}
	cfg.Protocol = strings.ToLower(strings.TrimSpace(cfg.Protocol))
	cfg.AuthMode = strings.ToLower(strings.TrimSpace(cfg.AuthMode))
	cfg.Region = strings.ToLower(strings.TrimSpace(cfg.Region))
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.CLIPath = strings.TrimSpace(cfg.CLIPath)
	cfg.OpenCodeProvider = strings.TrimSpace(cfg.OpenCodeProvider)
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)
	cfg.AccountID = strings.TrimSpace(cfg.AccountID)
	cfg.SubProvider = strings.TrimSpace(cfg.SubProvider)
	cfg.CodexHome = strings.TrimSpace(cfg.CodexHome)
	cfg.HermesHome = strings.TrimSpace(cfg.HermesHome)
	cfg.MapStateDir = strings.TrimSpace(cfg.MapStateDir)

	switch cfg.Provider {
	case "openbmb":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			if hasBoundMAPBinding(cfg.EffectiveMapStateDir()) {
				cfg.AuthMode = "map_device"
			} else if cfg.APIKey != "" {
				cfg.AuthMode = "api_key"
			} else {
				cfg.AuthMode = "map_device"
			}
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.modelbest.cn/v1"
		}
		if cfg.Model == "" {
			cfg.Model = "MiniCPM-V-4.7-1B"
		}

	case "codex":
		if cfg.Protocol == "" {
			if cfg.AuthMode == "codex_device" && cfg.BaseURL == "" {
				cfg.Protocol = "cli"
			} else {
				cfg.Protocol = "openai_responses"
			}
		}
		if cfg.AuthMode == "" {
			if cfg.Protocol == "cli" {
				cfg.AuthMode = "codex_device"
			} else {
				cfg.AuthMode = "api_key"
			}
		}
		if cfg.Protocol == "cli" {
			if cfg.Model == "" {
				cfg.Model = "codex-plan"
			}
		} else {
			if cfg.BaseURL == "" {
				cfg.BaseURL = "https://api.openai.com/v1"
			}
			if cfg.Model == "" {
				cfg.Model = "gpt-5.2-codex"
			}
		}

	case "opencode":
		// Preserve legacy local OpenCode server routing when a non-Zen URL is given with no API key or explicit wire protocol.
		isLocalOpenCodeServer := cfg.Protocol == "opencode_server" ||
			(cfg.Protocol == "" && cfg.BaseURL != "" && !strings.Contains(cfg.BaseURL, "opencode.ai") && cfg.APIKey == "")
		if isLocalOpenCodeServer {
			if cfg.Protocol == "" {
				cfg.Protocol = "opencode_server"
			}
			break
		}
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://opencode.ai/zen/go/v1"
		}
		if cfg.Model == "" {
			cfg.Model = "glm-5"
		}

	case "antigravity":
		if cfg.Protocol == "" {
			if cfg.AuthMode == "agy_code" {
				cfg.Protocol = "cli"
			} else {
				cfg.Protocol = "gemini_native"
			}
		}
		if cfg.AuthMode == "" {
			if cfg.Protocol == "cli" {
				cfg.AuthMode = "agy_code"
			} else {
				cfg.AuthMode = "api_key"
			}
		}
		if cfg.BaseURL == "" {
			switch cfg.Protocol {
			case "gemini_native":
				cfg.BaseURL = "https://generativelanguage.googleapis.com"
			case "openai_chat":
				cfg.BaseURL = "https://generativelanguage.googleapis.com/v1beta/openai/"
			}
		}
		if cfg.Model == "" {
			cfg.Model = "gemini-2.5-flash"
		}

	case "claude_code":
		if cfg.Protocol == "" {
			cfg.Protocol = "anthropic"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.BaseURL == "" && cfg.Protocol != "cli" {
			cfg.BaseURL = "https://api.anthropic.com"
		}
		if cfg.Model == "" {
			cfg.Model = "claude-sonnet-4-5"
		}

	case "github_copilot":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "github_device"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://models.github.ai/inference"
		}
		if cfg.Model == "" {
			cfg.Model = "openai/gpt-4.1-mini"
		}

	case "workbuddy":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.lkeap.cloud.tencent.com/coding/v3"
		}
		if cfg.Model == "" {
			cfg.Model = "hunyuan-turbos-latest"
		}

	case "codebuddy":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.BaseURL == "" && cfg.Protocol != "cli" {
			cfg.BaseURL = "https://api.lkeap.cloud.tencent.com/coding/v3"
		}
		if cfg.Model == "" {
			cfg.Model = "hunyuan-turbos-latest"
		}

	case "zcode":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.Region == "" {
			if strings.Contains(cfg.BaseURL, "api.z.ai") {
				cfg.Region = "intl"
			} else {
				cfg.Region = "cn"
			}
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = ZCodeBaseURL(cfg.Region, cfg.Protocol)
		}
		if cfg.Model == "" {
			cfg.Model = "glm-4.7"
		}

	case "qoder":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_responses"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "pat"
		}

	case "hermes":
		if cfg.Protocol == "" {
			cfg.Protocol = "cli"
		}
		if cfg.AuthMode == "" {
			if cfg.Protocol == "cli" {
				cfg.AuthMode = "hermes_oauth"
			} else {
				cfg.AuthMode = "api_key"
			}
		}
		if cfg.SubProvider == "" {
			cfg.SubProvider = "google-ai-ultra"
		}
		if cfg.Model == "" {
			cfg.Model = "gemini-4-hydrogen"
		}

	case "gemini_api":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://generativelanguage.googleapis.com/v1beta/openai/"
		}
		if cfg.Model == "" {
			cfg.Model = "gemini-2.5-flash"
		}

	case "chatgpt_plan":
		if cfg.Protocol == "" {
			if cfg.BaseURL != "" {
				cfg.Protocol = "openai_chat"
			} else {
				cfg.Protocol = "cli"
			}
		}
		if cfg.Model == "" {
			cfg.Model = "chatgpt-plan"
		}

	case "gemini_plan":
		if cfg.Protocol == "" {
			if cfg.BaseURL != "" {
				cfg.Protocol = "openai_chat"
			} else {
				cfg.Protocol = "cli"
			}
		}
		if cfg.Model == "" {
			cfg.Model = "gemini-plan"
		}

	case "claude_plan":
		if cfg.Protocol == "" {
			if cfg.BaseURL != "" {
				cfg.Protocol = "openai_chat"
			} else {
				cfg.Protocol = "cli"
			}
		}
		if cfg.Model == "" {
			cfg.Model = "claude-plan"
		}

	case "openrouter":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://openrouter.ai/api/v1"
		}
		if cfg.Model == "" {
			cfg.Model = "openai/gpt-4o-mini"
		}

	case "openai":
		if cfg.Protocol == "" {
			cfg.Protocol = "openai_chat"
		}
		if cfg.AuthMode == "" {
			cfg.AuthMode = "api_key"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.openai.com/v1"
		}
		if cfg.Model == "" {
			cfg.Model = "gpt-4o-mini"
		}
	}
	return cfg
}

func Load(yamlPath, opencodePath string) (*Config, error) {
	cfg := Default()
	if yamlPath != "" || opencodePath != "" {
		// Clear openai defaults before unmarshaling so non-openai providers receive their own defaults.
		cfg.LLM.BaseURL = ""
		cfg.LLM.Model = ""
		cfg.LLM.Protocol = ""
	}

	if yamlPath != "" {
		raw, err := os.ReadFile(yamlPath)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", yamlPath, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", yamlPath, err)
		}
	}

	if opencodePath != "" {
		if err := ApplyOpenCodeJSON(opencodePath, cfg); err != nil {
			return nil, err
		}
	}

	cfg.ExpandEnv()
	cfg.LLM = NormalizeLLMConfig(cfg.LLM)

	if cfg.Core.DataDir != "" {
		if proxyCfg, ok, err := LoadProxyConfig(cfg.Core.DataDir); err == nil && ok && proxyCfg.ProxyURL != "" && cfg.LLM.ProxyURL == "" {
			cfg.LLM.ProxyURL = proxyCfg.ProxyURL
		}
		if store, err := LoadAccountStore(cfg.Core.DataDir); err == nil {
			if acc, ok := store.ActiveAccount(); ok {
				activeLLM := acc.ToLLMConfig(cfg.LLM.ProxyURL)
				activeLLM.MaxContextMessages = cfg.LLM.MaxContextMessages
				activeLLM.Temperature = cfg.LLM.Temperature
				activeLLM.TimeoutSeconds = cfg.LLM.TimeoutSeconds
				cfg.LLM = activeLLM
			}
		}
	}
	return cfg, nil
}

// AccountProfile persists a single provider credential/routing configuration.
type AccountProfile struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Provider         string            `json:"provider"`
	Protocol         string            `json:"protocol,omitempty"`
	AuthMode         string            `json:"auth_mode,omitempty"`
	Region           string            `json:"region,omitempty"`
	BaseURL          string            `json:"base_url,omitempty"`
	APIKey           string            `json:"api_key,omitempty"`
	Model            string            `json:"model,omitempty"`
	CLIPath          string            `json:"cli_path,omitempty"`
	OpenCodeProvider string            `json:"opencode_provider,omitempty"`
	ExtraHeaders     map[string]string `json:"extra_headers,omitempty"`
	ModelAliases     map[string]string `json:"model_aliases,omitempty"`
	SubProvider      string            `json:"sub_provider,omitempty"`
	CodexHome        string            `json:"codex_home,omitempty"`
	HermesHome       string            `json:"hermes_home,omitempty"`
	MapStateDir      string            `json:"map_state_dir,omitempty"`
	LoggedIn         bool              `json:"logged_in"`
	Source           string            `json:"source,omitempty"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

func (p AccountProfile) ToLLMConfig(proxyURL string) LLMConfig {
	return NormalizeLLMConfig(LLMConfig{
		Provider:         p.Provider,
		Protocol:         p.Protocol,
		AuthMode:         p.AuthMode,
		Region:           p.Region,
		BaseURL:          p.BaseURL,
		APIKey:           p.APIKey,
		Model:            p.Model,
		CLIPath:          p.CLIPath,
		OpenCodeProvider: p.OpenCodeProvider,
		ProxyURL:         strings.TrimSpace(proxyURL),
		ExtraHeaders:     cloneStringMap(p.ExtraHeaders),
		ModelAliases:     cloneStringMap(p.ModelAliases),
		AccountID:        p.ID,
		SubProvider:      p.SubProvider,
		CodexHome:        p.CodexHome,
		HermesHome:       p.HermesHome,
		MapStateDir:      p.MapStateDir,
	})
}

type RedactedAccount struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Provider         string            `json:"provider"`
	Badge            string            `json:"badge,omitempty"`
	Protocol         string            `json:"protocol,omitempty"`
	AuthMode         string            `json:"auth_mode,omitempty"`
	Region           string            `json:"region,omitempty"`
	BaseURL          string            `json:"base_url,omitempty"`
	Model            string            `json:"model,omitempty"`
	CLIPath          string            `json:"cli_path,omitempty"`
	OpenCodeProvider string            `json:"opencode_provider,omitempty"`
	ExtraHeaders     map[string]string `json:"extra_headers,omitempty"`
	ModelAliases     map[string]string `json:"model_aliases,omitempty"`
	SubProvider      string            `json:"sub_provider,omitempty"`
	CodexHome        string            `json:"codex_home,omitempty"`
	HermesHome       string            `json:"hermes_home,omitempty"`
	MapStateDir      string            `json:"map_state_dir,omitempty"`
	LoggedIn         bool              `json:"logged_in"`
	Active           bool              `json:"active"`
	HasSecret        bool              `json:"has_secret"`
	SecretHint       string            `json:"secret_hint"`
	Source           string            `json:"source,omitempty"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

func RedactSecret(key string) (bool, string) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return false, ""
	}
	if len(trimmed) <= 4 {
		return true, "****"
	}
	if len(trimmed) <= 8 {
		return true, trimmed[:2] + "..." + trimmed[len(trimmed)-2:]
	}
	return true, trimmed[:4] + "..." + trimmed[len(trimmed)-4:]
}

func RedactHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "auth") || strings.Contains(lower, "key") ||
			strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "cookie") {
			_, hint := RedactSecret(v)
			out[k] = hint
		} else {
			out[k] = v
		}
	}
	return out
}

func (p AccountProfile) Redact(activeID string) RedactedAccount {
	hasSecret, hint := RedactSecret(p.APIKey)
	badge := ""
	if spec, ok := LookupProviderSpec(p.Provider); ok {
		badge = spec.Badge
	}
	return RedactedAccount{
		ID:               p.ID,
		Name:             p.Name,
		Provider:         p.Provider,
		Badge:            badge,
		Protocol:         p.Protocol,
		AuthMode:         p.AuthMode,
		Region:           p.Region,
		BaseURL:          p.BaseURL,
		Model:            p.Model,
		CLIPath:          p.CLIPath,
		OpenCodeProvider: p.OpenCodeProvider,
		ExtraHeaders:     RedactHeaders(p.ExtraHeaders),
		ModelAliases:     cloneStringMap(p.ModelAliases),
		SubProvider:      p.SubProvider,
		CodexHome:        p.CodexHome,
		HermesHome:       p.HermesHome,
		MapStateDir:      p.MapStateDir,
		LoggedIn:         p.LoggedIn,
		Active:           p.ID != "" && p.ID == activeID,
		HasSecret:        hasSecret,
		SecretHint:       hint,
		Source:           p.Source,
		UpdatedAt:        p.UpdatedAt,
	}
}

type AccountStore struct {
	ActiveID string           `json:"active_id"`
	Accounts []AccountProfile `json:"accounts"`
}

func (s AccountStore) ActiveAccount() (AccountProfile, bool) {
	if s.ActiveID == "" {
		return AccountProfile{}, false
	}
	for _, a := range s.Accounts {
		if a.ID == s.ActiveID {
			return a, true
		}
	}
	return AccountProfile{}, false
}

func (s AccountStore) FindAccount(id string) (AccountProfile, int, bool) {
	for i, a := range s.Accounts {
		if a.ID == id {
			return a, i, true
		}
	}
	return AccountProfile{}, -1, false
}

func (s *AccountStore) Upsert(acc AccountProfile) {
	if acc.ID == "" {
		acc.ID = NewAccountID(acc.Provider)
	}
	if acc.UpdatedAt.IsZero() {
		acc.UpdatedAt = time.Now().UTC()
	}
	for i := range s.Accounts {
		if s.Accounts[i].ID == acc.ID {
			s.Accounts[i] = acc
			return
		}
	}
	s.Accounts = append(s.Accounts, acc)
}

func (s *AccountStore) Delete(id string) bool {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
			if s.ActiveID == id {
				s.ActiveID = ""
			}
			return true
		}
	}
	return false
}

type ProxyConfig struct {
	ProxyURL string `json:"proxy_url"`
}

func AccountsStorePath(dataDir string) string {
	return filepath.Join(dataDir, "accounts.json")
}

func ProxyConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "proxy.json")
}

var safeIDRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func SanitizeAccountID(id string) string {
	cleaned := safeIDRe.ReplaceAllString(strings.TrimSpace(id), "_")
	cleaned = strings.Trim(cleaned, "._-")
	if cleaned == "" {
		return "default"
	}
	if len(cleaned) > 64 {
		cleaned = cleaned[:64]
	}
	return cleaned
}

func NewAccountID(provider string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	prefix := SanitizeAccountID(provider)
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b[:]))
}

func AccountDir(dataDir, accountID string) string {
	return filepath.Join(dataDir, "accounts", SanitizeAccountID(accountID))
}

func AccountCodexHome(dataDir, accountID string) string {
	return filepath.Join(AccountDir(dataDir, accountID), "codex")
}

func EnsureAccountCodexHome(dataDir, accountID string) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", fmt.Errorf("data_dir is required for isolated codex home")
	}
	accDir := AccountDir(dataDir, accountID)
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		return "", fmt.Errorf("create account dir: %w", err)
	}
	_ = os.Chmod(accDir, 0o700)
	codexHome := AccountCodexHome(dataDir, accountID)
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		return "", fmt.Errorf("create codex home: %w", err)
	}
	if err := os.Chmod(codexHome, 0o700); err != nil {
		return "", fmt.Errorf("chmod codex home: %w", err)
	}
	return codexHome, nil
}

func AccountHermesHome(dataDir, accountID string) string {
	return filepath.Join(AccountDir(dataDir, accountID), "hermes")
}

func EnsureAccountHermesHome(dataDir, accountID string) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", fmt.Errorf("data_dir is required for isolated hermes home")
	}
	accDir := AccountDir(dataDir, accountID)
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		return "", fmt.Errorf("create account dir: %w", err)
	}
	_ = os.Chmod(accDir, 0o700)
	hermesHome := AccountHermesHome(dataDir, accountID)
	if err := os.MkdirAll(hermesHome, 0o700); err != nil {
		return "", fmt.Errorf("create hermes home: %w", err)
	}
	if err := os.Chmod(hermesHome, 0o700); err != nil {
		return "", fmt.Errorf("chmod hermes home: %w", err)
	}
	return hermesHome, nil
}

func LoadAccountStore(dataDir string) (AccountStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return AccountStore{}, nil
	}
	path := AccountsStorePath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return AccountStore{}, nil
		}
		return AccountStore{}, fmt.Errorf("read accounts store %s: %w", path, err)
	}
	var store AccountStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return AccountStore{}, fmt.Errorf("parse accounts store %s: %w", path, err)
	}
	return store, nil
}

func SaveAccountStore(dataDir string, store AccountStore) error {
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("data_dir is required to persist accounts")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", dataDir, err)
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal accounts store: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(AccountsStorePath(dataDir), data, 0o600)
}

func LoadProxyConfig(dataDir string) (ProxyConfig, bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		return ProxyConfig{}, false, nil
	}
	path := ProxyConfigPath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ProxyConfig{}, false, nil
		}
		return ProxyConfig{}, false, fmt.Errorf("read proxy config %s: %w", path, err)
	}
	var cfg ProxyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return ProxyConfig{}, false, fmt.Errorf("parse proxy config %s: %w", path, err)
	}
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)
	return cfg, true, nil
}

func SaveProxyConfig(dataDir string, cfg ProxyConfig) error {
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("data_dir is required to persist proxy config")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", dataDir, err)
	}
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal proxy config: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(ProxyConfigPath(dataDir), data, 0o600)
}

func writeFileAtomic(target string, data []byte, perm os.FileMode) error {
	tmp := target + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create temp file %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("write temp file %s: %w", tmp, err)
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("chmod temp file %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close temp file %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", target, err)
	}
	return nil
}

func hasBoundMAPBinding(stateDir string) bool {
	if strings.TrimSpace(stateDir) == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "binding.json"))
	if err != nil {
		return false
	}
	var doc struct {
		Binding *struct {
			State  string `json:"state"`
			APIKey string `json:"api_key"`
		} `json:"binding"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Binding == nil {
		return false
	}
	return strings.TrimSpace(doc.Binding.State) == "bound" && strings.TrimSpace(doc.Binding.APIKey) != ""
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func ProviderOverridePath(dataDir string) string {
	return filepath.Join(dataDir, "provider.json")
}

// LoadProviderOverride loads a persisted provider override from <dataDir>/provider.json.
func LoadProviderOverride(dataDir string) (LLMConfig, bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		return LLMConfig{}, false, nil
	}
	path := ProviderOverridePath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return LLMConfig{}, false, nil
		}
		return LLMConfig{}, false, fmt.Errorf("read provider override %s: %w", path, err)
	}
	var cfg LLMConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return LLMConfig{}, false, fmt.Errorf("parse provider override %s: %w", path, err)
	}
	return NormalizeLLMConfig(cfg), true, nil
}

// SaveProviderOverride atomically persists provider settings to <dataDir>/provider.json with 0600 permissions.
func SaveProviderOverride(dataDir string, cfg LLMConfig) error {
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("data_dir is required to persist provider override")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", dataDir, err)
	}
	cfg = NormalizeLLMConfig(cfg)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal provider override: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(ProviderOverridePath(dataDir), data, 0o600)
}

type openCodeDoc struct {
	Model    string                      `json:"model"`
	Provider map[string]openCodeProvider `json:"provider"`
	MCP      map[string]openCodeMCP      `json:"mcp"`
}

type openCodeProvider struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	NPM     string `json:"npm"`
	Options struct {
		BaseURL string `json:"baseURL"`
		APIKey  string `json:"apiKey"`
	} `json:"options"`
}

type openCodeMCP struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Enabled *bool             `json:"enabled"`
}

// ApplyOpenCodeJSON merges simplified opencode.json provider/model/mcp settings into cfg.
func ApplyOpenCodeJSON(path string, cfg *Config) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read opencode config %s: %w", path, err)
	}
	var doc openCodeDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse opencode config %s: %w", path, err)
	}

	providerName := ""
	if doc.Model != "" {
		if p, m, ok := strings.Cut(doc.Model, "/"); ok {
			providerName = p
			cfg.LLM.Model = m
		} else {
			cfg.LLM.Model = doc.Model
		}
	}

	applyProv := func(p openCodeProvider) {
		base := p.Options.BaseURL
		if base == "" {
			base = p.BaseURL
		}
		key := p.Options.APIKey
		if key == "" {
			key = p.APIKey
		}
		if base != "" {
			cfg.LLM.BaseURL = base
		}
		if key != "" {
			cfg.LLM.APIKey = key
		}
	}

	if providerName != "" {
		if p, ok := doc.Provider[providerName]; ok {
			applyProv(p)
		}
	} else if len(doc.Provider) == 1 {
		for _, p := range doc.Provider {
			applyProv(p)
		}
	}

	for name, entry := range doc.MCP {
		if entry.URL == "" {
			continue
		}
		if entry.Type != "" && entry.Type != "remote" && entry.Type != "http" {
			continue
		}
		merged := false
		for i := range cfg.Core.MCPServers {
			if cfg.Core.MCPServers[i].Name == name {
				cfg.Core.MCPServers[i].URL = entry.URL
				cfg.Core.MCPServers[i].Headers = entry.Headers
				cfg.Core.MCPServers[i].Enabled = entry.Enabled
				merged = true
				break
			}
		}
		if !merged {
			cfg.Core.MCPServers = append(cfg.Core.MCPServers, MCPServerConfig{
				Name:    name,
				URL:     entry.URL,
				Headers: entry.Headers,
				Enabled: entry.Enabled,
			})
		}
	}

	return nil
}
