package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pinea-core/internal/config"
)

type MCPToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type MCPClient struct {
	name       string
	url        string
	headers    map[string]string
	httpClient *http.Client
	reqID      atomic.Int64
	mu         sync.Mutex
	sessionID  string
}

func NewMCPClient(cfg config.MCPServerConfig) *MCPClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &MCPClient{
		name:    cfg.Name,
		url:     cfg.URL,
		headers: cfg.Headers,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *MCPClient) call(ctx context.Context, method string, params any, isNotification bool) (json.RawMessage, error) {
	reqPayload := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if !isNotification {
		reqPayload.ID = c.reqID.Add(1)
	}
	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}

	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		c.mu.Lock()
		c.sessionID = newSID
		c.mu.Unlock()
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("mcp server %s returned %d: %s", c.name, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	if isNotification || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}

	var rawRPC []byte
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "text/event-stream") {
		rawRPC, err = extractSSEData(resp.Body)
		if err != nil {
			return nil, err
		}
	} else {
		rawRPC, err = io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		if err != nil {
			return nil, err
		}
	}

	var rpcResp rpcResponse
	if err := json.Unmarshal(rawRPC, &rpcResp); err != nil {
		return nil, fmt.Errorf("invalid mcp response from %s: %w", c.name, err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("mcp error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

func extractSSEData(r io.Reader) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 16*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data != "" && data != "[DONE]" {
				return []byte(data), nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("empty SSE response from MCP server")
}

func (c *MCPClient) Initialize(ctx context.Context) error {
	_, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "pinea-core",
			"version": "0.1.0",
		},
	}, false)
	if err != nil {
		return err
	}
	_, _ = c.call(ctx, "notifications/initialized", map[string]any{}, true)
	return nil
}

func (c *MCPClient) ListTools(ctx context.Context) ([]MCPToolInfo, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{}, false)
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []MCPToolInfo `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out.Tools, nil
}

func (c *MCPClient) CallTool(ctx context.Context, toolName string, args json.RawMessage) (string, error) {
	var parsedArgs any = map[string]any{}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &parsedArgs)
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": parsedArgs,
	}, false)
	if err != nil {
		return "", err
	}
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return string(raw), nil
	}
	var parts []string
	for _, item := range res.Content {
		if item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" {
		text = string(raw)
	}
	if res.IsError {
		return text, fmt.Errorf("mcp tool %s error: %s", toolName, text)
	}
	return text, nil
}

type remoteMCPTool struct {
	client     *MCPClient
	localName  string
	remoteName string
	info       MCPToolInfo
}

func (t *remoteMCPTool) Name() string        { return t.localName }
func (t *remoteMCPTool) Description() string { return t.info.Description }
func (t *remoteMCPTool) HighRisk() bool      { return true }
func (t *remoteMCPTool) Parameters() map[string]any {
	if len(t.info.InputSchema) > 0 {
		return t.info.InputSchema
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *remoteMCPTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return t.client.CallTool(ctx, t.remoteName, args)
}

func RegisterMCPServers(ctx context.Context, r *Registry, servers []config.MCPServerConfig) []error {
	var errs []error
	for _, srv := range servers {
		if !srv.IsEnabled() || strings.TrimSpace(srv.URL) == "" {
			continue
		}
		client := NewMCPClient(srv)
		if err := client.Initialize(ctx); err != nil {
			errs = append(errs, fmt.Errorf("mcp %s init: %w", srv.Name, err))
			continue
		}
		list, err := client.ListTools(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("mcp %s list: %w", srv.Name, err))
			continue
		}
		prefix := sanitizeIdent(srv.Name)
		for _, info := range list {
			localName := fmt.Sprintf("mcp_%s_%s", prefix, sanitizeIdent(info.Name))
			r.Register(&remoteMCPTool{
				client:     client,
				localName:  localName,
				remoteName: info.Name,
				info:       info,
			})
		}
	}
	return errs
}

func sanitizeIdent(s string) string {
	var b strings.Builder
	for _, ch := range s {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteRune(ch)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}
