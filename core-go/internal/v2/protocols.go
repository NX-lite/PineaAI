package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/llm"
)

func BindingToLLMConfig(acc Account, b BindingEntry, proxy ProxyConfig) config.LLMConfig {
	headers := cloneMapStr(b.ExtraHeaders)
	if strings.Contains(strings.ToLower(b.BaseURL), "opencode.ai") {
		if _, exists := headers["x-opencode-session"]; !exists {
			headers["x-opencode-session"] = ComputeOpenCodeSessionID(acc.AccountID + ":" + b.BindingID)
		}
	}
	return config.NormalizeLLMConfig(config.LLMConfig{
		Provider:         b.Provider,
		Protocol:         b.Protocol,
		AuthMode:         b.AuthMode,
		Region:           b.Region,
		BaseURL:          b.BaseURL,
		APIKey:           b.APIKey,
		Model:            b.Model,
		CLIPath:          b.CLIPath,
		OpenCodeProvider: b.OpenCodeProvider,
		ProxyURL:         proxy.EffectiveProxyURL(),
		ExtraHeaders:     headers,
		ModelAliases:     cloneMapStr(b.ModelAliases),
		AccountID:        acc.AccountID,
		SubProvider:      b.SubProvider,
		CodexHome:        b.CodexHome,
		HermesHome:       b.HermesHome,
		MapStateDir:      b.MapStateDir,
		TimeoutSeconds:   120,
	})
}

func DiscoverModels(ctx context.Context, acc Account, proxy ProxyConfig, bindingID string) map[string]any {
	var b *BindingEntry
	if bindingID != "" {
		b = acc.GetBinding(bindingID)
	} else {
		b = acc.ExecutionBinding()
		if b == nil {
			b = acc.CoordinatorBinding()
		}
	}
	if b == nil {
		return map[string]any{"models": []string{}, "source": "none"}
	}
	var staticModels []string
	if pr, ok := GetProviderPreset(b.Provider); ok {
		staticModels = append(staticModels, pr.Models...)
	}
	if b.Model != "" && !containsStr(staticModels, b.Model) {
		staticModels = append([]string{b.Model}, staticModels...)
	}

	if b.Protocol == "cli" || b.BaseURL == "" || (b.APIKey == "" && len(b.ExtraHeaders) == 0) {
		return map[string]any{"models": staticModels, "source": "preset"}
	}

	httpClient, err := llm.NewHTTPClient(proxy.EffectiveProxyURL(), 8*time.Second)
	if err != nil {
		return map[string]any{"models": staticModels, "source": "preset"}
	}

	base := strings.TrimRight(b.BaseURL, "/")
	var modelsURL string
	switch b.Protocol {
	case "gemini_native":
		modelsURL = base + "/v1beta/models"
	case "anthropic":
		if strings.HasSuffix(base, "/v1") {
			modelsURL = base + "/models"
		} else {
			modelsURL = base + "/v1/models"
		}
	default:
		if strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/v3") || strings.HasSuffix(base, "/v4") {
			modelsURL = base + "/models"
		} else {
			modelsURL = base + "/v1/models"
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return map[string]any{"models": staticModels, "source": "preset"}
	}
	if b.Protocol == "anthropic" {
		req.Header.Set("x-api-key", b.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else if b.Protocol == "gemini_native" {
		req.Header.Set("x-goog-api-key", b.APIKey)
	} else if b.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
	for k, v := range b.ExtraHeaders {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := httpClient.Do(req)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return map[string]any{"models": staticModels, "source": "preset"}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))

	var parsed struct {
		Data   []struct{ ID string `json:"id"` } `json:"data"`
		Models []struct{ Name string `json:"name"` } `json:"models"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return map[string]any{"models": staticModels, "source": "preset"}
	}
	var discovered []string
	for _, d := range parsed.Data {
		if d.ID != "" {
			discovered = append(discovered, d.ID)
		}
	}
	for _, m := range parsed.Models {
		name := strings.TrimPrefix(m.Name, "models/")
		if name != "" {
			discovered = append(discovered, name)
		}
	}
	if len(discovered) == 0 {
		return map[string]any{"models": staticModels, "source": "preset"}
	}
	for _, s := range staticModels {
		if !containsStr(discovered, s) {
			discovered = append(discovered, s)
		}
	}
	return map[string]any{"models": discovered, "source": "remote"}
}

func TestCredentials(ctx context.Context, acc Account, proxy ProxyConfig, bindingID string) map[string]any {
	var b *BindingEntry
	if bindingID != "" {
		b = acc.GetBinding(bindingID)
	} else {
		b = acc.CoordinatorBinding()
		if b == nil {
			b = acc.ExecutionBinding()
		}
	}
	if b == nil {
		return map[string]any{"ok": false, "error": "no binding found"}
	}
	if b.Protocol == "cli" {
		return map[string]any{"ok": b.LoggedIn, "protocol": "cli", "provider": b.Provider}
	}
	llmCfg := BindingToLLMConfig(acc, *b, proxy)
	llmCfg.TimeoutSeconds = 15
	client, status := llm.InspectProvider(llmCfg)
	if !status.Ready {
		return map[string]any{"ok": false, "error": status.Reason, "provider": b.Provider, "protocol": b.Protocol}
	}
	t0 := time.Now()
	resp, err := client.StreamChat(ctx, llm.ChatRequest{
		Model:     b.Model,
		Messages:  []llm.ChatMessage{{Role: "user", Content: "Reply with OK"}},
		MaxTokens: 16,
	}, nil)
	latMS := time.Since(t0).Milliseconds()
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error(), "latency_ms": latMS, "provider": b.Provider, "protocol": b.Protocol}
	}
	return map[string]any{
		"ok":         true,
		"provider":   b.Provider,
		"protocol":   b.Protocol,
		"model":      b.Model,
		"latency_ms": latMS,
		"preview":    strings.TrimSpace(resp.Content),
	}
}

func ExecuteDelegatedLLM(ctx context.Context, acc Account, b BindingEntry, proxy ProxyConfig, sessionID, task string, imagesB64 []string) (string, error) {
	llmCfg := BindingToLLMConfig(acc, b, proxy)
	if strings.Contains(strings.ToLower(b.BaseURL), "opencode.ai") && sessionID != "" {
		if llmCfg.ExtraHeaders == nil {
			llmCfg.ExtraHeaders = map[string]string{}
		}
		llmCfg.ExtraHeaders["x-opencode-session"] = ComputeOpenCodeSessionID(sessionID)
	}
	client, status := llm.InspectProvider(llmCfg)
	if !status.Ready {
		return "", fmt.Errorf("delegated LLM not ready: %s", status.Reason)
	}
	msgs := []llm.ChatMessage{{Role: "user", Content: task}}
	if len(imagesB64) > 0 {
		msgs[0].ImageB64 = imagesB64[0]
	}
	resp, err := client.StreamChat(ctx, llm.ChatRequest{
		Model:    b.Model,
		Messages: msgs,
	}, nil)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
