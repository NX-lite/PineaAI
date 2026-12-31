package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/session"
)

const defaultAnthropicVersion = "2023-06-01"

type AnthropicClient struct {
	baseURL      string
	apiKey       string
	authMode     string
	model        string
	temp         float64
	extraHeaders map[string]string
	modelAliases map[string]string
	httpClient   *http.Client
}

func NewAnthropicClient(cfg config.LLMConfig) *AnthropicClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	return &AnthropicClient{
		baseURL:      baseURL,
		apiKey:       cfg.APIKey,
		authMode:     strings.ToLower(strings.TrimSpace(cfg.AuthMode)),
		model:        cfg.Model,
		temp:         cfg.Temperature,
		extraHeaders: cfg.ExtraHeaders,
		modelAliases: cfg.ModelAliases,
		httpClient:   newHTTPClientBestEffort(cfg.ProxyURL, timeout),
	}
}

func (c *AnthropicClient) resolveModel(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.model)
	}
	if len(c.modelAliases) == 0 {
		return m
	}
	if mapped, ok := c.modelAliases[m]; ok && strings.TrimSpace(mapped) != "" {
		return strings.TrimSpace(mapped)
	}
	lower := strings.ToLower(m)
	for k, v := range c.modelAliases {
		if strings.ToLower(strings.TrimSpace(k)) == lower && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return m
}

func (c *AnthropicClient) messagesEndpoint() string {
	if strings.HasSuffix(c.baseURL, "/v1") {
		return c.baseURL + "/messages"
	}
	return c.baseURL + "/v1/messages"
}

func (c *AnthropicClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	model := c.resolveModel(req.Model)
	temp := req.Temperature
	if temp == 0 {
		temp = c.temp
	}

	var systemParts []string
	type anthropicMessage struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	var messages []anthropicMessage
	var pendingToolResults []map[string]any

	flushToolResults := func() {
		if len(pendingToolResults) == 0 {
			return
		}
		messages = append(messages, anthropicMessage{
			Role:    "user",
			Content: pendingToolResults,
		})
		pendingToolResults = nil
	}

	for _, m := range req.Messages {
		if m.Role == "system" {
			if strings.TrimSpace(m.Content) != "" {
				systemParts = append(systemParts, m.Content)
			}
			continue
		}
		if m.Role == "tool" {
			pendingToolResults = append(pendingToolResults, map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     m.Content,
			})
			continue
		}
		flushToolResults()

		switch m.Role {
		case "user":
			if m.ImageB64 != "" {
				mediaType, rawB64 := splitDataURI(m.ImageB64)
				parts := []map[string]any{
					{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mediaType,
							"data":       rawB64,
						},
					},
				}
				if m.Content != "" {
					parts = append(parts, map[string]any{
						"type": "text",
						"text": m.Content,
					})
				}
				messages = append(messages, anthropicMessage{
					Role:    "user",
					Content: parts,
				})
			} else {
				messages = append(messages, anthropicMessage{
					Role:    "user",
					Content: m.Content,
				})
			}
		case "assistant":
			if len(m.ToolCalls) == 0 {
				messages = append(messages, anthropicMessage{
					Role:    "assistant",
					Content: m.Content,
				})
				continue
			}
			parts := make([]map[string]any, 0, len(m.ToolCalls)+1)
			if m.Content != "" {
				parts = append(parts, map[string]any{
					"type": "text",
					"text": m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				inputObj := map[string]any{}
				if strings.TrimSpace(tc.Function.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &inputObj)
				}
				parts = append(parts, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Function.Name,
					"input": inputObj,
				})
			}
			messages = append(messages, anthropicMessage{
				Role:    "assistant",
				Content: parts,
			})
		}
	}
	flushToolResults()

	payload := map[string]any{
		"model":      model,
		"max_tokens": 4096,
		"messages":   messages,
		"stream":     true,
	}
	if len(systemParts) > 0 {
		payload["system"] = strings.Join(systemParts, "\n\n")
	}
	if temp > 0 {
		payload["temperature"] = temp
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Function.Parameters
			if len(schema) == 0 {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{
				"name":         t.Function.Name,
				"description":  t.Function.Description,
				"input_schema": schema,
			})
		}
		payload["tools"] = tools
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messagesEndpoint(), bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build anthropic request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", defaultAnthropicVersion)
	if c.apiKey != "" {
		if c.authMode == "bearer" {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		} else {
			httpReq.Header.Set("x-api-key", c.apiKey)
		}
	}
	applyExtraHeaders(httpReq, c.extraHeaders)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("anthropic API status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var textBuf strings.Builder
	toolMap := make(map[int]*session.ToolCall)
	var stopReason string

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var eventName string
	var dataLines []string

	processEvent := func() (bool, error) {
		if len(dataLines) == 0 {
			eventName = ""
			return false, nil
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		evName := eventName
		eventName = ""

		if raw == "" || raw == "[DONE]" {
			return raw == "[DONE]", nil
		}

		var ev struct {
			Type         string `json:"type"`
			Index        int    `json:"index"`
			ContentBlock *struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Text  string          `json:"text"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return false, nil
		}
		if ev.Type == "" {
			ev.Type = evName
		}

		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
				entry := &session.ToolCall{
					ID:   ev.ContentBlock.ID,
					Type: "function",
					Function: session.ToolFunctionCall{
						Name: ev.ContentBlock.Name,
					},
				}
				trimmedIn := bytes.TrimSpace(ev.ContentBlock.Input)
				if len(trimmedIn) > 0 && !bytes.Equal(trimmedIn, []byte("{}")) && !bytes.Equal(trimmedIn, []byte("null")) {
					entry.Function.Arguments = string(trimmedIn)
				}
				toolMap[ev.Index] = entry
			}
		case "content_block_delta":
			if ev.Delta == nil {
				break
			}
			switch ev.Delta.Type {
			case "text_delta":
				if ev.Delta.Text != "" {
					textBuf.WriteString(ev.Delta.Text)
					if onDelta != nil {
						onDelta(ev.Delta.Text)
					}
				}
			case "input_json_delta":
				entry, ok := toolMap[ev.Index]
				if !ok {
					entry = &session.ToolCall{Type: "function"}
					toolMap[ev.Index] = entry
				}
				entry.Function.Arguments += ev.Delta.PartialJSON
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				stopReason = ev.Delta.StopReason
			}
		case "message_stop":
			return true, nil
		case "error":
			msg := "anthropic stream error"
			if ev.Error != nil && ev.Error.Message != "" {
				msg = ev.Error.Message
			}
			return true, fmt.Errorf("%s", msg)
		}
		return false, nil
	}

	var streamErr error
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			done, evErr := processEvent()
			if evErr != nil {
				streamErr = evErr
				break
			}
			if done {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if streamErr == nil && len(dataLines) > 0 {
		if _, evErr := processEvent(); evErr != nil {
			streamErr = evErr
		}
	}
	if streamErr != nil {
		return nil, streamErr
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read anthropic stream: %w", err)
	}

	indices := make([]int, 0, len(toolMap))
	for idx := range toolMap {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	calls := make([]session.ToolCall, 0, len(indices))
	for _, idx := range indices {
		tc := *toolMap[idx]
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		calls = append(calls, tc)
	}

	finishReason := "stop"
	if len(calls) > 0 || stopReason == "tool_use" {
		finishReason = "tool_calls"
	}

	return &ChatResponse{
		Content:      textBuf.String(),
		ToolCalls:    calls,
		FinishReason: finishReason,
	}, nil
}

func splitDataURI(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "data:") {
		if header, payload, ok := strings.Cut(trimmed[5:], ","); ok {
			mimeType := strings.TrimSuffix(header, ";base64")
			if mimeType == "" {
				mimeType = "image/jpeg"
			}
			return mimeType, payload
		}
	}
	return "image/jpeg", trimmed
}
