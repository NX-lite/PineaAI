package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/session"
)

type GeminiNativeClient struct {
	baseURL      string
	apiKey       string
	authMode     string
	model        string
	temp         float64
	extraHeaders map[string]string
	httpClient   *http.Client
}

func NewGeminiNativeClient(cfg config.LLMConfig) *GeminiNativeClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	return &GeminiNativeClient{
		baseURL:      baseURL,
		apiKey:       cfg.APIKey,
		authMode:     strings.ToLower(strings.TrimSpace(cfg.AuthMode)),
		model:        cfg.Model,
		temp:         cfg.Temperature,
		extraHeaders: cfg.ExtraHeaders,
		httpClient:   newHTTPClientBestEffort(cfg.ProxyURL, timeout),
	}
}

func (c *GeminiNativeClient) streamEndpoint(model string) string {
	escapedModel := url.PathEscape(model)
	if strings.HasSuffix(c.baseURL, "/v1beta") {
		return fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", c.baseURL, escapedModel)
	}
	return fmt.Sprintf("%s/v1beta/models/%s:streamGenerateContent?alt=sse", c.baseURL, escapedModel)
}

func (c *GeminiNativeClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.model
	}
	if model == "" {
		model = "gemini-2.5-flash"
	}
	temp := req.Temperature
	if temp == 0 {
		temp = c.temp
	}

	var systemParts []map[string]any
	type geminiContent struct {
		Role  string           `json:"role"`
		Parts []map[string]any `json:"parts"`
	}
	var contents []geminiContent
	var pendingToolParts []map[string]any
	callIDToName := make(map[string]string)

	flushToolParts := func() {
		if len(pendingToolParts) == 0 {
			return
		}
		contents = append(contents, geminiContent{
			Role:  "user",
			Parts: pendingToolParts,
		})
		pendingToolParts = nil
	}

	for _, m := range req.Messages {
		if m.Role == "system" {
			if strings.TrimSpace(m.Content) != "" {
				systemParts = append(systemParts, map[string]any{"text": m.Content})
			}
			continue
		}
		if m.Role == "tool" {
			fnName := callIDToName[m.ToolCallID]
			if fnName == "" {
				fnName = "tool"
			}
			pendingToolParts = append(pendingToolParts, map[string]any{
				"functionResponse": map[string]any{
					"name": fnName,
					"response": map[string]any{
						"result": m.Content,
					},
				},
			})
			continue
		}
		flushToolParts()

		switch m.Role {
		case "user":
			parts := make([]map[string]any, 0, 2)
			if m.Content != "" || m.ImageB64 == "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			if m.ImageB64 != "" {
				mimeType, rawB64 := splitDataURI(m.ImageB64)
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": mimeType,
						"data":     rawB64,
					},
				})
			}
			contents = append(contents, geminiContent{
				Role:  "user",
				Parts: parts,
			})
		case "assistant":
			parts := make([]map[string]any, 0, len(m.ToolCalls)+1)
			if m.Content != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					callIDToName[tc.ID] = tc.Function.Name
				}
				argsObj := map[string]any{}
				if strings.TrimSpace(tc.Function.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &argsObj)
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"name": tc.Function.Name,
						"args": argsObj,
					},
				})
			}
			contents = append(contents, geminiContent{
				Role:  "model",
				Parts: parts,
			})
		}
	}
	flushToolParts()

	payload := map[string]any{
		"contents": contents,
	}
	if len(systemParts) > 0 {
		payload["systemInstruction"] = map[string]any{
			"parts": systemParts,
		}
	}
	if temp > 0 {
		payload["generationConfig"] = map[string]any{
			"temperature": temp,
		}
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decl := map[string]any{
				"name":        t.Function.Name,
				"description": t.Function.Description,
			}
			if len(t.Function.Parameters) > 0 {
				decl["parameters"] = t.Function.Parameters
			}
			decls = append(decls, decl)
		}
		payload["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal gemini request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.streamEndpoint(model), bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build gemini request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		if c.authMode == "bearer" {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		} else {
			httpReq.Header.Set("x-goog-api-key", c.apiKey)
		}
	}
	applyExtraHeaders(httpReq, c.extraHeaders)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("gemini API status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var textBuf strings.Builder
	var calls []session.ToolCall
	var finishReason string
	now := time.Now().UnixMilli()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var dataLines []string
	processChunk := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if raw == "" || raw == "[DONE]" {
			return nil
		}

		var chunk struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      *struct {
					Parts []struct {
						Text         string `json:"text"`
						FunctionCall *struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			return nil
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return fmt.Errorf("%s", chunk.Error.Message)
		}
		if len(chunk.Candidates) == 0 {
			return nil
		}
		cand := chunk.Candidates[0]
		if cand.FinishReason != "" {
			finishReason = strings.ToLower(cand.FinishReason)
		}
		if cand.Content == nil {
			return nil
		}
		for _, part := range cand.Content.Parts {
			if part.Text != "" {
				textBuf.WriteString(part.Text)
				if onDelta != nil {
					onDelta(part.Text)
				}
			}
			if part.FunctionCall != nil && part.FunctionCall.Name != "" {
				args := "{}"
				trimmedArgs := bytes.TrimSpace(part.FunctionCall.Args)
				if len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) {
					args = string(trimmedArgs)
				}
				calls = append(calls, session.ToolCall{
					ID:   fmt.Sprintf("call_gemini_%d_%d", now, len(calls)+1),
					Type: "function",
					Function: session.ToolFunctionCall{
						Name:      part.FunctionCall.Name,
						Arguments: args,
					},
				})
			}
		}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := processChunk(); err != nil {
				return nil, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(dataLines) > 0 {
		if err := processChunk(); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read gemini stream: %w", err)
	}

	if len(calls) > 0 {
		finishReason = "tool_calls"
	} else if finishReason == "" {
		finishReason = "stop"
	}

	return &ChatResponse{
		Content:      textBuf.String(),
		ToolCalls:    calls,
		FinishReason: finishReason,
	}, nil
}
