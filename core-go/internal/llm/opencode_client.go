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
)

type OpenCodeClient struct {
	baseURL          string
	apiKey           string
	model            string
	openCodeProvider string
	extraHeaders     map[string]string
	timeout          time.Duration
	httpClient       *http.Client
}

func NewOpenCodeClient(cfg config.LLMConfig) *OpenCodeClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	httpClient, err := NewHTTPClient(cfg.ProxyURL, 0)
	if err != nil || httpClient == nil {
		httpClient = &http.Client{}
	} else {
		httpClient.Timeout = 0
	}
	return &OpenCodeClient{
		baseURL:          strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:           cfg.APIKey,
		model:            cfg.Model,
		openCodeProvider: cfg.OpenCodeProvider,
		extraHeaders:     cfg.ExtraHeaders,
		timeout:          timeout,
		httpClient:       httpClient,
	}
}

func (c *OpenCodeClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	if c.baseURL == "" {
		return nil, fmt.Errorf("opencode base_url is required")
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if c.timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	sessionID, err := c.createSession(runCtx)
	if err != nil {
		return nil, err
	}

	sseCtx, cancelSSE := context.WithCancel(runCtx)
	defer cancelSSE()

	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, c.baseURL+"/event", nil)
	if err != nil {
		return nil, fmt.Errorf("build opencode event request: %w", err)
	}
	sseReq.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		sseReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	applyExtraHeaders(sseReq, c.extraHeaders)

	sseResp, err := c.httpClient.Do(sseReq)
	if err != nil {
		return nil, fmt.Errorf("connect opencode event stream: %w", err)
	}
	defer sseResp.Body.Close()

	if sseResp.StatusCode < 200 || sseResp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(sseResp.Body, 4096))
		return nil, fmt.Errorf("opencode event stream status %d: %s", sseResp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	promptErrCh := make(chan error, 1)
	go func() {
		err := c.sendPromptAsync(sseCtx, sessionID, req)
		promptErrCh <- err
		if err != nil {
			cancelSSE()
		}
	}()

	var fullText strings.Builder
	partText := make(map[string]string)
	emitDelta := func(delta string) {
		if delta == "" {
			return
		}
		fullText.WriteString(delta)
		if onDelta != nil {
			onDelta(delta)
		}
	}

	scanner := bufio.NewScanner(sseResp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var eventType string
	var dataLines []string

	processEvent := func() (done bool, evErr error) {
		if len(dataLines) == 0 {
			eventType = ""
			return false, nil
		}
		rawData := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		evName := eventType
		eventType = ""

		if strings.TrimSpace(rawData) == "[DONE]" {
			return true, nil
		}

		var env struct {
			Type       string          `json:"type"`
			Properties json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal([]byte(rawData), &env); err != nil {
			return false, nil
		}
		if env.Type == "" {
			env.Type = evName
		}

		switch env.Type {
		case "message.part.delta":
			var props struct {
				SessionID string `json:"sessionID"`
				PartID    string `json:"partID"`
				Field     string `json:"field"`
				Delta     string `json:"delta"`
				Part      *struct {
					ID        string `json:"id"`
					SessionID string `json:"sessionID"`
					Type      string `json:"type"`
					Text      string `json:"text"`
				} `json:"part"`
			}
			if err := json.Unmarshal(env.Properties, &props); err != nil {
				return false, nil
			}
			sid := props.SessionID
			if sid == "" && props.Part != nil {
				sid = props.Part.SessionID
			}
			if sid != "" && sid != sessionID {
				return false, nil
			}
			if props.Field != "" && props.Field != "text" {
				return false, nil
			}
			partID := props.PartID
			if partID == "" && props.Part != nil {
				partID = props.Part.ID
			}
			if props.Delta != "" {
				partText[partID] += props.Delta
				emitDelta(props.Delta)
			} else if props.Part != nil && (props.Part.Type == "" || props.Part.Type == "text") && props.Part.Text != "" {
				prev := partText[partID]
				if strings.HasPrefix(props.Part.Text, prev) {
					delta := props.Part.Text[len(prev):]
					partText[partID] = props.Part.Text
					emitDelta(delta)
				}
			}

		case "message.part.updated":
			var props struct {
				Delta string `json:"delta"`
				Part  struct {
					ID        string `json:"id"`
					SessionID string `json:"sessionID"`
					Type      string `json:"type"`
					Text      string `json:"text"`
				} `json:"part"`
			}
			if err := json.Unmarshal(env.Properties, &props); err != nil {
				return false, nil
			}
			if props.Part.SessionID != "" && props.Part.SessionID != sessionID {
				return false, nil
			}
			if props.Part.Type != "" && props.Part.Type != "text" {
				return false, nil
			}
			if props.Delta != "" {
				partText[props.Part.ID] += props.Delta
				emitDelta(props.Delta)
			} else if props.Part.Text != "" {
				prev := partText[props.Part.ID]
				if strings.HasPrefix(props.Part.Text, prev) {
					delta := props.Part.Text[len(prev):]
					partText[props.Part.ID] = props.Part.Text
					emitDelta(delta)
				}
			}

		case "session.status":
			var props struct {
				SessionID string          `json:"sessionID"`
				Status    json.RawMessage `json:"status"`
			}
			if err := json.Unmarshal(env.Properties, &props); err != nil {
				return false, nil
			}
			if props.SessionID != "" && props.SessionID != sessionID {
				return false, nil
			}
			statusType := parseOpenCodeStatusType(props.Status)
			if statusType == "idle" {
				return true, nil
			}

		case "session.idle":
			var props struct {
				SessionID string `json:"sessionID"`
			}
			_ = json.Unmarshal(env.Properties, &props)
			if props.SessionID == "" || props.SessionID == sessionID {
				return true, nil
			}

		case "session.error":
			var props struct {
				SessionID string `json:"sessionID"`
				Error     struct {
					Name    string `json:"name"`
					Message string `json:"message"`
					Data    struct {
						Message string `json:"message"`
					} `json:"data"`
				} `json:"error"`
			}
			if err := json.Unmarshal(env.Properties, &props); err == nil {
				if props.SessionID == "" || props.SessionID == sessionID {
					msg := props.Error.Message
					if msg == "" {
						msg = props.Error.Data.Message
					}
					if msg == "" {
						msg = props.Error.Name
					}
					if msg == "" {
						msg = "opencode session error"
					}
					return true, fmt.Errorf("%s", msg)
				}
			}
		}
		return false, nil
	}

	var streamDone bool
	var streamErr error
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			done, evErr := processEvent()
			if evErr != nil {
				streamErr = evErr
				streamDone = true
				break
			}
			if done {
				streamDone = true
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}

	if !streamDone && len(dataLines) > 0 {
		_, evErr := processEvent()
		if evErr != nil {
			streamErr = evErr
		}
	}

	promptErr := <-promptErrCh
	if promptErr != nil {
		return nil, promptErr
	}
	if streamErr != nil {
		return nil, streamErr
	}
	if runCtx.Err() != nil {
		return nil, runCtx.Err()
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read opencode event stream: %w", err)
	}

	content := fullText.String()
	if len(req.Tools) > 0 {
		clean, calls := ExtractTextToolCalls(content)
		if len(calls) > 0 {
			return &ChatResponse{
				Content:      clean,
				ToolCalls:    calls,
				FinishReason: "tool_calls",
			}, nil
		}
	}
	return &ChatResponse{
		Content:      content,
		FinishReason: "stop",
	}, nil
}

func parseOpenCodeStatusType(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	var obj struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return obj.Type
	}
	return ""
}

func (c *OpenCodeClient) createSession(ctx context.Context) (string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/session", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return "", fmt.Errorf("build opencode session request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	applyExtraHeaders(httpReq, c.extraHeaders)
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("create opencode session: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("opencode create session status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode opencode session: %w", err)
	}
	if strings.TrimSpace(out.ID) == "" {
		return "", fmt.Errorf("opencode create session returned empty id")
	}
	return out.ID, nil
}

func (c *OpenCodeClient) sendPromptAsync(ctx context.Context, sessionID string, req ChatRequest) error {
	prompt := buildFlatPrompt(req, false)
	parts := []map[string]any{
		{
			"type": "text",
			"text": prompt,
		},
	}
	if imgB64 := lastUserImageB64(req.Messages); imgB64 != "" {
		parts = append(parts, map[string]any{
			"type": "file",
			"mime": "image/jpeg",
			"url":  "data:image/jpeg;base64," + stripDataURIPrefix(imgB64),
		})
	}

	payload := map[string]any{
		"parts": parts,
	}

	model := req.Model
	if model == "" {
		model = c.model
	}
	providerID, modelID := c.resolveModelPair(model)
	if providerID != "" && modelID != "" {
		payload["model"] = map[string]string{
			"providerID": providerID,
			"modelID":    modelID,
		}
	} else if model != "" {
		payload["model"] = model
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal opencode prompt: %w", err)
	}

	endpoint := fmt.Sprintf("%s/session/%s/prompt_async", c.baseURL, sessionID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build opencode prompt request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	applyExtraHeaders(httpReq, c.extraHeaders)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("send opencode prompt: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("opencode prompt_async status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return nil
}

func (c *OpenCodeClient) resolveModelPair(model string) (string, string) {
	model = strings.TrimSpace(model)
	if c.openCodeProvider != "" {
		if p, m, ok := strings.Cut(model, "/"); ok && p != "" && m != "" {
			return p, m
		}
		return c.openCodeProvider, model
	}
	if p, m, ok := strings.Cut(model, "/"); ok && p != "" && m != "" {
		return p, m
	}
	return "", ""
}
