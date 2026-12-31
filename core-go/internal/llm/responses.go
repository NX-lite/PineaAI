package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/session"
)

type ResponsesClient struct {
	baseURL      string
	apiKey       string
	model        string
	temp         float64
	extraHeaders map[string]string
	httpClient   *http.Client
}

func NewResponsesClient(cfg config.LLMConfig) *ResponsesClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &ResponsesClient{
		baseURL:      baseURL,
		apiKey:       cfg.APIKey,
		model:        cfg.Model,
		temp:         cfg.Temperature,
		extraHeaders: cfg.ExtraHeaders,
		httpClient:   newHTTPClientBestEffort(cfg.ProxyURL, timeout),
	}
}

func (c *ResponsesClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	model := req.Model
	if model == "" {
		model = c.model
	}
	temp := req.Temperature
	if temp == 0 {
		temp = c.temp
	}

	var instructionsParts []string
	inputItems := make([]map[string]any, 0, len(req.Messages))

	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				instructionsParts = append(instructionsParts, m.Content)
			}
		case "user":
			parts := make([]map[string]any, 0, 2)
			if m.Content != "" || m.ImageB64 == "" {
				parts = append(parts, map[string]any{
					"type": "input_text",
					"text": m.Content,
				})
			}
			if m.ImageB64 != "" {
				dataURI := m.ImageB64
				if !strings.HasPrefix(dataURI, "data:") {
					dataURI = "data:image/jpeg;base64," + dataURI
				}
				parts = append(parts, map[string]any{
					"type":      "input_image",
					"image_url": dataURI,
				})
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "message",
				"role":    "user",
				"content": parts,
			})
		case "assistant":
			if m.Content != "" {
				inputItems = append(inputItems, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{
							"type": "output_text",
							"text": m.Content,
						},
					},
				})
			}
			for _, tc := range m.ToolCalls {
				args := strings.TrimSpace(tc.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}
		case "tool":
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		}
	}

	payload := map[string]any{
		"model":  model,
		"input":  inputItems,
		"stream": true,
	}
	if len(instructionsParts) > 0 {
		payload["instructions"] = strings.Join(instructionsParts, "\n\n")
	}
	if temp > 0 {
		payload["temperature"] = temp
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Function.Parameters
			if len(params) == 0 {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        t.Function.Name,
				"description": t.Function.Description,
				"parameters":  params,
			})
		}
		payload["tools"] = tools
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal responses request: %w", err)
	}

	endpoint := c.baseURL + "/responses"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build responses request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	applyExtraHeaders(httpReq, c.extraHeaders)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("responses request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("responses API status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var textBuf strings.Builder
	var sawTextDelta bool
	var callOrder []string
	callsByItemID := make(map[string]*session.ToolCall)
	itemIDByOutputIdx := make(map[int]string)

	ensureCall := func(itemID string, outputIdx int) *session.ToolCall {
		if itemID == "" {
			itemID = itemIDByOutputIdx[outputIdx]
		}
		if itemID == "" {
			itemID = fmt.Sprintf("item_%d", outputIdx)
		}
		if itemIDByOutputIdx[outputIdx] == "" {
			itemIDByOutputIdx[outputIdx] = itemID
		}
		entry, ok := callsByItemID[itemID]
		if !ok {
			entry = &session.ToolCall{
				ID:   itemID,
				Type: "function",
			}
			callsByItemID[itemID] = entry
			callOrder = append(callOrder, itemID)
		}
		return entry
	}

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
			Type        string `json:"type"`
			Delta       string `json:"delta"`
			ItemID      string `json:"item_id"`
			OutputIndex int    `json:"output_index"`
			Name        string `json:"name"`
			Arguments   string `json:"arguments"`
			Item        *struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Content   []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
			Response *struct {
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"response"`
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
		case "response.output_text.delta":
			if ev.Delta != "" {
				sawTextDelta = true
				textBuf.WriteString(ev.Delta)
				if onDelta != nil {
					onDelta(ev.Delta)
				}
			}
		case "response.output_item.added":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				entry := ensureCall(ev.Item.ID, ev.OutputIndex)
				if ev.Item.CallID != "" {
					entry.ID = ev.Item.CallID
				}
				if ev.Item.Name != "" {
					entry.Function.Name = ev.Item.Name
				}
				if ev.Item.Arguments != "" {
					entry.Function.Arguments = ev.Item.Arguments
				}
			}
		case "response.function_call_arguments.delta":
			entry := ensureCall(ev.ItemID, ev.OutputIndex)
			if ev.Delta != "" {
				entry.Function.Arguments += ev.Delta
			}
		case "response.function_call_arguments.done":
			entry := ensureCall(ev.ItemID, ev.OutputIndex)
			if ev.Name != "" && entry.Function.Name == "" {
				entry.Function.Name = ev.Name
			}
			if ev.Arguments != "" {
				entry.Function.Arguments = ev.Arguments
			}
		case "response.output_item.done":
			if ev.Item != nil {
				switch ev.Item.Type {
				case "function_call":
					entry := ensureCall(ev.Item.ID, ev.OutputIndex)
					if ev.Item.CallID != "" {
						entry.ID = ev.Item.CallID
					}
					if ev.Item.Name != "" && entry.Function.Name == "" {
						entry.Function.Name = ev.Item.Name
					}
					if ev.Item.Arguments != "" && entry.Function.Arguments == "" {
						entry.Function.Arguments = ev.Item.Arguments
					}
				case "message":
					if !sawTextDelta {
						for _, part := range ev.Item.Content {
							if part.Text != "" {
								textBuf.WriteString(part.Text)
								if onDelta != nil {
									onDelta(part.Text)
								}
							}
						}
					}
				}
			}
		case "response.completed":
			return true, nil
		case "response.failed", "error":
			msg := "responses stream failed"
			if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
				msg = ev.Response.Error.Message
			} else if ev.Error != nil && ev.Error.Message != "" {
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
		return nil, fmt.Errorf("read responses stream: %w", err)
	}

	calls := make([]session.ToolCall, 0, len(callOrder))
	for _, id := range callOrder {
		tc := *callsByItemID[id]
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		calls = append(calls, tc)
	}

	finishReason := "stop"
	if len(calls) > 0 {
		finishReason = "tool_calls"
	}

	return &ChatResponse{
		Content:      textBuf.String(),
		ToolCalls:    calls,
		FinishReason: finishReason,
	}, nil
}
