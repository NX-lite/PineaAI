package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/session"
)

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type ToolDefinition struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ChatMessage struct {
	Role       string
	Content    string
	ImageB64   string
	ToolCalls  []session.ToolCall
	ToolCallID string
}

type ChatRequest struct {
	Model       string
	Messages    []ChatMessage
	Tools       []ToolDefinition
	Temperature float64
	MaxTokens   int
}

type ChatResponse struct {
	Content      string
	ToolCalls    []session.ToolCall
	FinishReason string
}

type ChatClient interface {
	StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error)
}

type OpenAIClient struct {
	provider         string
	authMode         string
	baseURL          string
	apiKey           string
	model            string
	temp             float64
	extraHeaders     map[string]string
	mapStateDir      string
	mapDeviceKeyPath string
	httpClient       *http.Client
}

func NewOpenAIClient(cfg config.LLMConfig) *OpenAIClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	authMode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	apiKey := strings.TrimSpace(cfg.APIKey)

	var mapStateDir, mapDeviceKeyPath string
	isMAPDevice := provider == "openbmb" && authMode == "map_device"
	if isMAPDevice {
		mapStateDir = cfg.EffectiveMapStateDir()
		mapDeviceKeyPath = filepath.Join(mapStateDir, "device_p256.pem")
		if apiKey == "" || baseURL == "" {
			if binding, err := LoadMAPBinding(mapStateDir); err == nil && binding != nil && strings.TrimSpace(binding.State) == "bound" {
				if apiKey == "" {
					apiKey = strings.TrimSpace(binding.APIKey)
				}
				if baseURL == "" && strings.TrimSpace(binding.BaseURL) != "" {
					baseURL = config.NormalizeMAPBaseURL(binding.BaseURL)
				}
			}
		}
		if baseURL == "" {
			baseURL = "https://api.modelbest.cn/v1"
		}
	} else if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}

	httpClient := newHTTPClientBestEffort(cfg.ProxyURL, timeout)
	if provider == "openbmb" {
		httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	return &OpenAIClient{
		provider:         provider,
		authMode:         authMode,
		baseURL:          baseURL,
		apiKey:           apiKey,
		model:            cfg.Model,
		temp:             cfg.Temperature,
		extraHeaders:     cfg.ExtraHeaders,
		mapStateDir:      mapStateDir,
		mapDeviceKeyPath: mapDeviceKeyPath,
		httpClient:       httpClient,
	}
}

type wireImageURL struct {
	URL string `json:"url"`
}

type wireContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *wireImageURL `json:"image_url,omitempty"`
}

type wireMessage struct {
	Role       string             `json:"role"`
	Content    any                `json:"content,omitempty"`
	ToolCalls  []session.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string             `json:"tool_call_id,omitempty"`
}

type wireRequest struct {
	Model       string           `json:"model"`
	Messages    []wireMessage    `json:"messages"`
	Tools       []ToolDefinition `json:"tools,omitempty"`
	Temperature float64          `json:"temperature,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
	Stream      bool             `json:"stream"`
}

type streamChunk struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

func (c *OpenAIClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	model := req.Model
	if model == "" {
		model = c.model
	}
	temp := req.Temperature
	if temp == 0 {
		temp = c.temp
	}

	msgs := make([]wireMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		wm := wireMessage{
			Role:       m.Role,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
		}
		if m.ImageB64 != "" && m.Role == "user" {
			dataURI := m.ImageB64
			if !strings.HasPrefix(dataURI, "data:") {
				dataURI = "data:image/jpeg;base64," + dataURI
			}
			wm.Content = []wireContentPart{
				{Type: "text", Text: m.Content},
				{Type: "image_url", ImageURL: &wireImageURL{URL: dataURI}},
			}
		} else if m.Content != "" || len(m.ToolCalls) == 0 {
			wm.Content = m.Content
		}
		msgs = append(msgs, wm)
	}

	payload := wireRequest{
		Model:       model,
		Messages:    msgs,
		Tools:       req.Tools,
		Temperature: temp,
		MaxTokens:   req.MaxTokens,
		Stream:      true,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}

	apiKey := c.apiKey
	if apiKey == "" && c.mapDeviceKeyPath != "" {
		if binding, err := LoadMAPBinding(c.mapStateDir); err == nil && binding != nil && strings.TrimSpace(binding.State) == "bound" {
			apiKey = strings.TrimSpace(binding.APIKey)
		}
	}

	endpoint := c.baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	applyExtraHeaders(httpReq, c.extraHeaders)

	if c.mapDeviceKeyPath != "" {
		if apiKey == "" {
			return nil, fmt.Errorf("openbmb map_device requires a bound api_key")
		}
		privKey, err := LoadMAPP256PrivateKey(c.mapDeviceKeyPath)
		if err != nil {
			return nil, fmt.Errorf("load MAP device key: %w", err)
		}
		if err := SignMAPRequest(httpReq, bodyBytes, apiKey, privKey, time.Now()); err != nil {
			return nil, fmt.Errorf("sign MAP request: %w", err)
		}
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("chat request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if c.provider == "openbmb" {
			return nil, fmt.Errorf("chat API status %d: %s", resp.StatusCode, ClassifyMAPError(resp.StatusCode, errBody))
		}
		return nil, fmt.Errorf("chat API status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var rawFullText strings.Builder
	var filteredBuf strings.Builder
	filter := NewStreamContentFilter()
	toolMap := make(map[int]*session.ToolCall)
	var finishReason string

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
		if choice.Delta.Content != "" {
			rawFullText.WriteString(choice.Delta.Content)
			if visible := filter.Feed(choice.Delta.Content); visible != "" {
				filteredBuf.WriteString(visible)
				if onDelta != nil {
					onDelta(visible)
				}
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			entry, ok := toolMap[tc.Index]
			if !ok {
				entry = &session.ToolCall{Type: "function"}
				toolMap[tc.Index] = entry
			}
			if tc.ID != "" {
				entry.ID = tc.ID
			}
			if tc.Type != "" {
				entry.Type = tc.Type
			}
			if tc.Function.Name != "" {
				entry.Function.Name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				entry.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read chat stream: %w", err)
	}
	if tail := filter.Flush(); tail != "" {
		filteredBuf.WriteString(tail)
		if onDelta != nil {
			onDelta(tail)
		}
	}

	indices := make([]int, 0, len(toolMap))
	for idx := range toolMap {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	calls := make([]session.ToolCall, 0, len(indices))
	for _, idx := range indices {
		calls = append(calls, *toolMap[idx])
	}

	content := filteredBuf.String()
	if len(calls) == 0 {
		cleanText, extracted := ExtractTextToolCalls(rawFullText.String())
		content = cleanText
		if len(extracted) > 0 {
			calls = extracted
			finishReason = "tool_calls"
		}
	}

	return &ChatResponse{
		Content:      content,
		ToolCalls:    calls,
		FinishReason: finishReason,
	}, nil
}
