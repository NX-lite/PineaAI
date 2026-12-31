package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAllTenProvidersAndZCodeRegions(t *testing.T) {
	all := []string{
		"openbmb", "codex", "opencode", "antigravity", "claude_code", "github_copilot",
		"workbuddy", "codebuddy", "zcode", "qoder", "hermes",
		"chatgpt_plan", "gemini_plan", "claude_plan", "gemini_api", "openai", "openrouter",
	}
	for _, p := range all {
		if !IsValidProvider(p) {
			t.Fatalf("expected IsValidProvider(%q) == true", p)
		}
	}
	if IsValidProvider("nonexistent") {
		t.Fatal("expected IsValidProvider(nonexistent) == false")
	}
	specs := ProviderSpecs()
	if len(specs) == 0 || specs[0].ID != "openbmb" {
		t.Fatalf("expected openbmb first in ProviderSpecs, got %+v", specs)
	}

	mapDir := t.TempDir()
	t.Setenv("MAP_STATE_DIR", mapDir)
	mapKeyOnly := NormalizeLLMConfig(LLMConfig{Provider: "openbmb", APIKey: "sk-map-manual"})
	if mapKeyOnly.AuthMode != "api_key" || mapKeyOnly.BaseURL != "https://api.modelbest.cn/v1" || mapKeyOnly.Model != "MiniCPM-V-4.7-1B" {
		t.Fatalf("unexpected openbmb api_key normalization: %+v", mapKeyOnly)
	}
	mapDeviceExplicit := NormalizeLLMConfig(LLMConfig{Provider: "openbmb", AuthMode: "map_device", APIKey: "sk-map-bound"})
	if mapDeviceExplicit.AuthMode != "map_device" {
		t.Fatalf("expected explicit map_device preserved, got %+v", mapDeviceExplicit)
	}
	if err := os.WriteFile(filepath.Join(mapDir, "binding.json"), []byte(`{"v":1,"binding":{"state":"bound","api_key":"sk-bound-1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mapBoundAuto := NormalizeLLMConfig(LLMConfig{Provider: "openbmb"})
	if mapBoundAuto.AuthMode != "map_device" {
		t.Fatalf("expected bound binding.json to select map_device, got %+v", mapBoundAuto)
	}

	codexResp := NormalizeLLMConfig(LLMConfig{Provider: "codex"})
	if codexResp.Protocol != "openai_responses" || codexResp.Model != "gpt-5.2-codex" {
		t.Fatalf("unexpected codex default: %+v", codexResp)
	}
	codexCLI := NormalizeLLMConfig(LLMConfig{Provider: "codex", Protocol: "cli"})
	if codexCLI.Model != "codex-plan" || codexCLI.AuthMode != "codex_device" {
		t.Fatalf("unexpected codex cli default: %+v", codexCLI)
	}

	oc := NormalizeLLMConfig(LLMConfig{Provider: "opencode"})
	if oc.BaseURL != "https://opencode.ai/zen/go/v1" || oc.Model != "glm-5" || oc.Protocol != "openai_chat" {
		t.Fatalf("unexpected opencode default: %+v", oc)
	}

	zcn := NormalizeLLMConfig(LLMConfig{Provider: "zcode", Region: "cn", Protocol: "openai_chat"})
	if zcn.BaseURL != "https://open.bigmodel.cn/api/coding/paas/v4" {
		t.Fatalf("unexpected zcode cn openai URL: %q", zcn.BaseURL)
	}
	zcnAnth := NormalizeLLMConfig(LLMConfig{Provider: "zcode", Region: "cn", Protocol: "anthropic"})
	if zcnAnth.BaseURL != "https://open.bigmodel.cn/api/anthropic" {
		t.Fatalf("unexpected zcode cn anthropic URL: %q", zcnAnth.BaseURL)
	}
	zintl := NormalizeLLMConfig(LLMConfig{Provider: "zcode", Region: "intl", Protocol: "openai_chat"})
	if zintl.BaseURL != "https://api.z.ai/api/coding/paas/v4" {
		t.Fatalf("unexpected zcode intl openai URL: %q", zintl.BaseURL)
	}
	zintlAnth := NormalizeLLMConfig(LLMConfig{Provider: "zcode", Region: "intl", Protocol: "anthropic"})
	if zintlAnth.BaseURL != "https://api.z.ai/api/anthropic" {
		t.Fatalf("unexpected zcode intl anthropic URL: %q", zintlAnth.BaseURL)
	}

	hermes := NormalizeLLMConfig(LLMConfig{Provider: "hermes"})
	if hermes.Protocol != "cli" || hermes.SubProvider != "google-ai-ultra" || hermes.Model != "gemini-4-hydrogen" {
		t.Fatalf("unexpected hermes default: %+v", hermes)
	}
}

func TestAccountStoreProxyAndLoadIntegration(t *testing.T) {
	dataDir := t.TempDir()

	codexHome, err := EnsureAccountCodexHome(dataDir, "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 perms on codex home, got %o", info.Mode().Perm())
	}

	store := AccountStore{
		ActiveID: "acc-1",
		Accounts: []AccountProfile{
			{
				ID:        "acc-1",
				Name:      "Claude Router",
				Provider:  "claude_code",
				Protocol:  "anthropic",
				AuthMode:  "api_key",
				APIKey:    "sk-ant-secret-9999",
				Model:     "claude-sonnet-4-5",
				CodexHome: codexHome,
				LoggedIn:  true,
			},
			{
				ID:       "acc-2",
				Name:     "ZCode CN",
				Provider: "zcode",
				Region:   "cn",
				APIKey:   "glm-secret-1111",
				LoggedIn: true,
			},
		},
	}
	if err := SaveAccountStore(dataDir, store); err != nil {
		t.Fatal(err)
	}
	if err := SaveProxyConfig(dataDir, ProxyConfig{ProxyURL: "socks5h://127.0.0.1:1080"}); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{AccountsStorePath(dataDir), ProxyConfigPath(dataDir)} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 on %s, got %o", p, st.Mode().Perm())
		}
	}

	yamlPath := filepath.Join(dataDir, "pinea.yaml")
	if err := os.WriteFile(yamlPath, []byte("core:\n  data_dir: "+dataDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(yamlPath, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.LLM.Provider != "claude_code" || cfg.LLM.AccountID != "acc-1" || cfg.LLM.ProxyURL != "socks5h://127.0.0.1:1080" {
		t.Fatalf("expected Load to apply accounts.json & proxy.json, got %+v", cfg.LLM)
	}
}

func TestImportLocalAccountsAndHermesDPoPSafety(t *testing.T) {
	home := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(".codex/config.toml", `
model = "gpt-5.2-codex"
model_provider = "custom"
[model_providers.custom]
base_url = "https://codex-router.example/v1"
wire_api = "responses"
`)
	writeFile(".codex/auth.json", `{"OPENAI_API_KEY": "sk-codex-import-1234"}`)

	writeFile(".config/opencode/opencode.json", `{
  "model": "zen/glm-5",
  "provider": {
    "zen": {"options": {"baseURL": "https://opencode.ai/zen/v1"}}
  }
}`)
	writeFile(".local/share/opencode/auth.json", `{"zen": {"type": "api", "key": "oc-key-5678"}}`)

	writeFile(".claude/settings.json", `{
  "env": {
    "ANTHROPIC_BASE_URL": "https://claude-router.example",
    "ANTHROPIC_AUTH_TOKEN": "tok-claude-bearer-4321",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "claude-sonnet-4-5-router",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-1-router",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-3-5-router"
  }
}`)

	writeFile(".gemini/antigravity-cli/settings.json", `{"apiKey": "AIzaAgyImportKey001", "model": "gemini-2.5-pro"}`)
	writeFile(".workbuddy/models.json", `{"models": [{"baseUrl": "https://wb.example/v1", "apiKey": "wb-key-111", "model": "hunyuan-turbos-latest"}]}`)
	writeFile(".codebuddy/settings.json", `{"env": {"CODEBUDDY_API_KEY": "cb-key-222"}}`)
	writeFile(".zcode/v2/provider_config.json", `{"region": "intl", "protocol": "anthropic", "apiKey": "zcode-intl-key-333", "model": "glm-4.7"}`)

	writeFile(".hermes/config.yaml", "model:\n  default: gemini-4-hydrogen\n  provider: google-ai-ultra\n")
	writeFile(".hermes/auth.json", `{
  "active_provider": "google-ai-ultra",
  "providers": {
    "google-ai-ultra": {
      "access_token": "DO_NOT_COPY_ACCESS_TOKEN",
      "refresh_token": "DO_NOT_COPY_REFRESH",
      "client_id": "DO_NOT_COPY_CLIENT_ID",
      "dpop_private_key": "DO_NOT_COPY_DPOP_PRIVATE_KEY"
    },
    "nous": {
      "client_id": "DO_NOT_COPY_NOUS_CLIENT_ID",
      "dpop_key": "DO_NOT_COPY_DPOP"
    }
  }
}`)

	accounts, warnings, err := ImportLocalAccounts(home)
	if err != nil {
		t.Fatalf("ImportLocalAccounts: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	byID := make(map[string]AccountProfile)
	for _, a := range accounts {
		byID[a.ID] = a
		if strings.Contains(a.APIKey, "DO_NOT_COPY") {
			t.Fatalf("imported account %s copied forbidden Hermes secret/DPoP/client_id: %+v", a.ID, a)
		}
		for _, hv := range a.ExtraHeaders {
			if strings.Contains(hv, "DO_NOT_COPY") {
				t.Fatalf("imported account %s copied forbidden header: %+v", a.ID, a)
			}
		}
	}

	if got := byID["import_codex"]; got.BaseURL != "https://codex-router.example/v1" || got.APIKey != "sk-codex-import-1234" {
		t.Fatalf("unexpected imported codex: %+v", got)
	}
	if got := byID["import_opencode_zen"]; got.APIKey != "oc-key-5678" || got.BaseURL != "https://opencode.ai/zen/v1" {
		t.Fatalf("unexpected imported opencode: %+v", got)
	}
	if got := byID["import_claude_code"]; got.AuthMode != "bearer" || got.ModelAliases["sonnet"] != "claude-sonnet-4-5-router" || got.ModelAliases["opus"] != "claude-opus-4-1-router" {
		t.Fatalf("unexpected imported claude: %+v", got)
	}
	if got := byID["import_antigravity"]; got.APIKey != "AIzaAgyImportKey001" {
		t.Fatalf("unexpected imported antigravity: %+v", got)
	}
	if got := byID["import_workbuddy"]; got.APIKey != "wb-key-111" {
		t.Fatalf("unexpected imported workbuddy: %+v", got)
	}
	if got := byID["import_codebuddy"]; got.APIKey != "cb-key-222" {
		t.Fatalf("unexpected imported codebuddy: %+v", got)
	}
	if got := byID["import_zcode"]; got.Region != "intl" || got.Protocol != "anthropic" || got.BaseURL != "https://api.z.ai/api/anthropic" {
		t.Fatalf("unexpected imported zcode: %+v", got)
	}
	if got := byID["import_hermes_google-ai-ultra"]; !got.LoggedIn || got.APIKey != "" || got.SubProvider != "google-ai-ultra" {
		t.Fatalf("unexpected imported hermes google-ai-ultra: %+v", got)
	}
	if got := byID["import_hermes_nous"]; !got.LoggedIn || got.APIKey != "" || got.SubProvider != "nous" {
		t.Fatalf("unexpected imported hermes nous: %+v", got)
	}

	// Verify > 256 KiB file bound returns a warning and does not fail import.
	oversized := strings.Repeat("a", maxImportFileBytes+100)
	writeFile(".workbuddy/models.json", oversized)
	_, warns2, err := ImportLocalAccounts(home)
	if err != nil {
		t.Fatalf("ImportLocalAccounts oversized: %v", err)
	}
	if len(warns2) == 0 {
		t.Fatal("expected warning when file exceeds 256 KiB limit")
	}
}

func TestImportModelBestDeviceAndEnv(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, ".config", "modelbest")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "device_p256.pem"), []byte("-----BEGIN EC PRIVATE KEY-----\nDUMMY\n-----END EC PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "binding.json"), []byte(`{
  "v": 1,
  "binding": {
    "state": "bound",
    "binding_id": "11111111-1111-4111-8111-111111111111",
    "api_key": "sk-map-device-import-1234",
    "base_url": "https://api.modelbest.cn",
    "account": "alice@openbmb"
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAP_STATE_DIR", stateDir)
	t.Setenv("MODELBEST_API_KEY", "sk-map-env-5678")

	accounts, warnings, err := ImportLocalAccounts(home)
	if err != nil {
		t.Fatalf("ImportLocalAccounts: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	byID := make(map[string]AccountProfile)
	for _, a := range accounts {
		byID[a.ID] = a
	}

	devAcc, ok := byID["import_openbmb_device"]
	if !ok {
		t.Fatalf("missing import_openbmb_device in %+v", accounts)
	}
	if devAcc.Provider != "openbmb" || devAcc.AuthMode != "map_device" || !devAcc.LoggedIn ||
		devAcc.BaseURL != "https://api.modelbest.cn/v1" || devAcc.Model != "MiniCPM-V-4.7-1B" ||
		devAcc.APIKey != "sk-map-device-import-1234" {
		t.Fatalf("unexpected import_openbmb_device: %+v", devAcc)
	}

	envAcc, ok := byID["import_openbmb_key"]
	if !ok {
		t.Fatalf("missing import_openbmb_key in %+v", accounts)
	}
	if envAcc.Provider != "openbmb" || envAcc.AuthMode != "api_key" || !envAcc.LoggedIn ||
		envAcc.APIKey != "sk-map-env-5678" {
		t.Fatalf("unexpected import_openbmb_key: %+v", envAcc)
	}
}
