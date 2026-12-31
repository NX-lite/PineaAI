package config

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestLoadYAMLAndExpandEnv(t *testing.T) {
	t.Setenv("PINEA_TEST_KEY", "sk-test-123")
	t.Setenv("PINEA_TEST_URL", "https://example.invalid/v1")

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "pinea.yaml")
	yamlContent := `
llm:
  base_url: "${PINEA_TEST_URL}"
  api_key: "${PINEA_TEST_KEY}"
  model: "gpt-4o-mini"
  max_context_messages: 10
safety:
  estop_default: false
  confirm_high_risk: true
  blocked_bash_patterns:
    - "rm -rf /"
core:
  listen: "127.0.0.1:4999"
  hw_url: "${MISSING_URL:-http://127.0.0.1:8080}"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(yamlPath, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.LLM.BaseURL != "https://example.invalid/v1" {
		t.Fatalf("unexpected BaseURL: %q", cfg.LLM.BaseURL)
	}
	if cfg.LLM.APIKey != "sk-test-123" {
		t.Fatalf("unexpected APIKey: %q", cfg.LLM.APIKey)
	}
	if cfg.LLM.MaxContextMessages != 10 {
		t.Fatalf("unexpected MaxContextMessages: %d", cfg.LLM.MaxContextMessages)
	}
	if cfg.Core.HWURL != "http://127.0.0.1:8080" {
		t.Fatalf("unexpected fallback HWURL: %q", cfg.Core.HWURL)
	}
}

func TestApplyOpenCodeJSON(t *testing.T) {
	t.Setenv("OPENCODE_TOKEN", "tok-999")

	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.json")
	ocContent := `{
  "model": "custom/qwen2.5-vl",
  "provider": {
    "custom": {
      "options": {
        "baseURL": "http://127.0.0.1:11434/v1",
        "apiKey": "${OPENCODE_TOKEN}"
      }
    }
  },
  "mcp": {
    "docs": {
      "type": "remote",
      "url": "http://127.0.0.1:9100/mcp",
      "headers": {
        "Authorization": "Bearer ${OPENCODE_TOKEN}"
      }
    }
  }
}`
	if err := os.WriteFile(ocPath, []byte(ocContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load("", ocPath)
	if err != nil {
		t.Fatalf("Load opencode failed: %v", err)
	}
	if cfg.LLM.Model != "qwen2.5-vl" {
		t.Fatalf("unexpected model: %q", cfg.LLM.Model)
	}
	if cfg.LLM.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("unexpected baseURL: %q", cfg.LLM.BaseURL)
	}
	if cfg.LLM.APIKey != "tok-999" {
		t.Fatalf("unexpected apiKey: %q", cfg.LLM.APIKey)
	}
	if len(cfg.Core.MCPServers) != 1 || cfg.Core.MCPServers[0].Headers["Authorization"] != "Bearer tok-999" {
		t.Fatalf("unexpected mcp servers: %+v", cfg.Core.MCPServers)
	}
}

func TestBlockedBashPatternsCompileInDefaultAndExampleConfig(t *testing.T) {
	def := Default()
	if len(def.Safety.BlockedBashPatterns) == 0 {
		t.Fatal("expected non-empty default blocked bash patterns")
	}
	for _, pat := range def.Safety.BlockedBashPatterns {
		if _, err := regexp.Compile("(?i)" + pat); err != nil {
			t.Fatalf("invalid default blocked_bash_patterns regex %q: %v", pat, err)
		}
	}

	examplePath := filepath.Join("..", "..", "..", "configs", "pinea-agent.example.yaml")
	cfg, err := Load(examplePath, "")
	if err != nil {
		t.Fatalf("Load(%s): %v", examplePath, err)
	}
	if len(cfg.Safety.BlockedBashPatterns) == 0 {
		t.Fatal("expected non-empty example blocked bash patterns")
	}
	for _, pat := range cfg.Safety.BlockedBashPatterns {
		if _, err := regexp.Compile("(?i)" + pat); err != nil {
			t.Fatalf("invalid example blocked_bash_patterns regex %q: %v", pat, err)
		}
	}
}

func TestProviderDefaultsAndNormalization(t *testing.T) {
	def := Default()
	if def.LLM.Provider != "openai" {
		t.Fatalf("expected default provider openai, got %q", def.LLM.Provider)
	}

	dir := t.TempDir()
	geminiYAML := filepath.Join(dir, "gemini.yaml")
	if err := os.WriteFile(geminiYAML, []byte("llm:\n  provider: gemini_api\n  api_key: AIzaTestKey123456\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(geminiYAML, "")
	if err != nil {
		t.Fatalf("Load gemini_api: %v", err)
	}
	if cfg.LLM.BaseURL != "https://generativelanguage.googleapis.com/v1beta/openai/" {
		t.Fatalf("unexpected gemini_api BaseURL: %q", cfg.LLM.BaseURL)
	}
	if cfg.LLM.Model != "gemini-2.5-flash" {
		t.Fatalf("unexpected gemini_api Model: %q", cfg.LLM.Model)
	}

	for _, tc := range []struct {
		provider string
		want     string
	}{
		{provider: "chatgpt_plan", want: "chatgpt-plan"},
		{provider: "gemini_plan", want: "gemini-plan"},
		{provider: "claude_plan", want: "claude-plan"},
	} {
		planYAML := filepath.Join(dir, tc.provider+".yaml")
		if err := os.WriteFile(planYAML, []byte("llm:\n  provider: "+tc.provider+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		planCfg, err := Load(planYAML, "")
		if err != nil {
			t.Fatalf("Load %s: %v", tc.provider, err)
		}
		if planCfg.LLM.BaseURL != "" {
			t.Fatalf("expected empty BaseURL for local %s, got %q", tc.provider, planCfg.LLM.BaseURL)
		}
		if planCfg.LLM.Model != tc.want {
			t.Fatalf("unexpected %s Model: got %q want %q", tc.provider, planCfg.LLM.Model, tc.want)
		}
	}
}

func TestProviderOverridePersistenceAndPerms(t *testing.T) {
	dataDir := t.TempDir()

	if _, ok, err := LoadProviderOverride(dataDir); err != nil || ok {
		t.Fatalf("expected no override initially, got ok=%v err=%v", ok, err)
	}

	in := LLMConfig{
		Provider:         "gemini_api",
		APIKey:           "AIzaSuperSecretKey9999",
		CLIPath:          "/usr/local/bin/custom",
		OpenCodeProvider: "google",
	}
	if err := SaveProviderOverride(dataDir, in); err != nil {
		t.Fatalf("SaveProviderOverride: %v", err)
	}

	path := ProviderOverridePath(dataDir)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on provider.json, got %o", info.Mode().Perm())
	}

	out, ok, err := LoadProviderOverride(dataDir)
	if err != nil || !ok {
		t.Fatalf("LoadProviderOverride failed: ok=%v err=%v", ok, err)
	}
	if out.Provider != "gemini_api" || out.Model != "gemini-2.5-flash" || out.APIKey != in.APIKey {
		t.Fatalf("unexpected loaded override: %+v", out)
	}
	if out.BaseURL != "https://generativelanguage.googleapis.com/v1beta/openai/" {
		t.Fatalf("expected normalized gemini_api BaseURL, got %q", out.BaseURL)
	}
}

func TestProviderSpecsModelsPopulated(t *testing.T) {
	specs := ProviderSpecs()
	if len(specs) == 0 {
		t.Fatal("expected non-empty ProviderSpecs")
	}
	wantOpenBMB := []string{
		"MiniCPM-V-4.7-35B-A3B",
		"MiniCPM-V-4.7-1B",
		"MiniCPM-o-5.5",
		"MiniCPM5-15B-A2.5B",
		"MiniCPM5-2B",
		"MiniCPM-OCR-1.0",
	}
	for _, spec := range specs {
		if len(spec.Models) == 0 {
			t.Fatalf("provider %q has empty Models slice", spec.ID)
		}
		if spec.DefaultModel != "" {
			found := false
			for _, m := range spec.Models {
				if m == spec.DefaultModel {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("provider %q Models %v missing DefaultModel %q", spec.ID, spec.Models, spec.DefaultModel)
			}
		}
		if spec.ID == "openbmb" {
			if len(spec.Models) != len(wantOpenBMB) {
				t.Fatalf("openbmb Models mismatch: got %v want %v", spec.Models, wantOpenBMB)
			}
			for i := range wantOpenBMB {
				if spec.Models[i] != wantOpenBMB[i] {
					t.Fatalf("openbmb Models[%d] mismatch: got %q want %q", i, spec.Models[i], wantOpenBMB[i])
				}
			}
		}
	}
}
