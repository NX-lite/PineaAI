package v2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	HighRisk    bool           `json:"high_risk"`
	Source      string         `json:"source"`
	Enabled     bool           `json:"enabled"`
}

type MCPServerConfig struct {
	Name           string            `json:"name"`
	URL            string            `json:"url"`
	Enabled        bool              `json:"enabled"`
	Headers        map[string]string `json:"headers"`
	TimeoutSeconds float64           `json:"timeout_seconds"`
}

func (c MCPServerConfig) RedactedMap() map[string]any {
	keys := make([]string, 0, len(c.Headers))
	for k := range c.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return map[string]any{
		"name":            c.Name,
		"url":             c.URL,
		"enabled":         c.Enabled,
		"header_keys":     keys,
		"timeout_seconds": c.TimeoutSeconds,
	}
}

type ExternalMCPClient struct {
	cfg        MCPServerConfig
	httpClient *http.Client
	mu         sync.Mutex
	reqID      atomic.Int64
	sessionID  string
	inited     bool
}

func NewExternalMCPClient(cfg MCPServerConfig) *ExternalMCPClient {
	to := time.Duration(cfg.TimeoutSeconds * float64(time.Second))
	if to <= 0 {
		to = 20 * time.Second
	}
	return &ExternalMCPClient{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: to},
	}
}

func (c *ExternalMCPClient) postRPC(ctx context.Context, method string, params map[string]any, isNotification bool) (map[string]any, int, error) {
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	if !isNotification {
		reqObj["id"] = c.reqID.Add(1)
	}
	body, _ := json.Marshal(reqObj)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.cfg.Headers {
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
		return nil, 0, err
	}
	defer resp.Body.Close()

	if newSid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSid != "" {
		c.mu.Lock()
		c.sessionID = newSid
		c.mu.Unlock()
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if isNotification || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, NewHTTPError(resp.StatusCode, "tool_error", fmt.Sprintf("mcp server %s status %d: %s", c.cfg.Name, resp.StatusCode, string(raw)))
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var doc map[string]any
	if strings.Contains(ct, "text/event-stream") {
		doc, err = extractSSEJSON(string(raw))
		if err != nil {
			return nil, resp.StatusCode, err
		}
	} else if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, resp.StatusCode, err
		}
	}
	if errObj, ok := doc["error"].(map[string]any); ok {
		return nil, resp.StatusCode, fmt.Errorf("mcp error %v: %v", errObj["code"], errObj["message"])
	}
	return doc, resp.StatusCode, nil
}

func extractSSEJSON(text string) (map[string]any, error) {
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(s, "data:"))
			if payload != "" && payload != "[DONE]" {
				var doc map[string]any
				if err := json.Unmarshal([]byte(payload), &doc); err == nil {
					return doc, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("empty SSE response from MCP server")
}

func (c *ExternalMCPClient) Initialize(ctx context.Context, force bool) error {
	c.mu.Lock()
	if c.inited && !force {
		c.mu.Unlock()
		return nil
	}
	if force {
		c.sessionID = ""
	}
	c.mu.Unlock()

	_, _, err := c.postRPC(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "pinea-v2", "version": "2.0.0"},
	}, false)
	if err != nil {
		return err
	}
	_, _, _ = c.postRPC(ctx, "notifications/initialized", map[string]any{}, true)
	c.mu.Lock()
	c.inited = true
	c.mu.Unlock()
	return nil
}

func (c *ExternalMCPClient) ListTools(ctx context.Context) ([]map[string]any, error) {
	if err := c.Initialize(ctx, false); err != nil {
		return nil, err
	}
	var out []map[string]any
	cursor := ""
	for i := 0; i < 32; i++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		doc, status, err := c.postRPC(ctx, "tools/list", params, false)
		if err != nil && (status == 400 || status == 404) {
			if c.Initialize(ctx, true) == nil {
				doc, _, err = c.postRPC(ctx, "tools/list", params, false)
			}
		}
		if err != nil {
			return nil, err
		}
		res, _ := doc["result"].(map[string]any)
		if batch, ok := res["tools"].([]any); ok {
			for _, item := range batch {
				if m, ok := item.(map[string]any); ok {
					out = append(out, m)
				}
			}
		}
		next, _ := res["nextCursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	return out, nil
}

type cachedMCPTool struct {
	Def        ToolDefinition
	ServerName string
	RemoteName string
}

// ToolsService tracks built-in + external MCP tools and persists mcp_servers.json.
type ToolsService struct {
	mu           sync.RWMutex
	dataDir      string
	workspaceDir string
	mcpPath      string
	gate         *ApprovalGate
	disabled     map[string]bool
	builtinDefs  []ToolDefinition
	mcpServers   map[string]MCPServerConfig
	mcpClients   map[string]*ExternalMCPClient
	mcpTools     map[string]cachedMCPTool
}

func NewToolsService(dataDir, workspaceDir string, gate *ApprovalGate, disabledTools []string) *ToolsService {
	_ = os.MkdirAll(workspaceDir, 0o755)
	dis := make(map[string]bool)
	for _, t := range disabledTools {
		if s := strings.TrimSpace(t); s != "" {
			dis[s] = true
		}
	}
	ts := &ToolsService{
		dataDir:      dataDir,
		workspaceDir: workspaceDir,
		mcpPath:      filepath.Join(dataDir, "mcp_servers.json"),
		gate:         gate,
		disabled:     dis,
		mcpServers:   make(map[string]MCPServerConfig),
		mcpClients:   make(map[string]*ExternalMCPClient),
		mcpTools:     make(map[string]cachedMCPTool),
	}
	ts.registerBuiltinDefs()
	ts.loadMCPServersLocked()
	return ts
}

func (t *ToolsService) registerBuiltinDefs() {
	t.builtinDefs = []ToolDefinition{
		{Name: "capture_screen", Description: "Capture current screen JPEG", HighRisk: false, Source: "hardware"},
		{Name: "hid_action", Description: "Send HID keyboard/mouse action", HighRisk: true, Source: "hardware"},
		{Name: "hid_release", Description: "Release all held keyboard/mouse inputs", HighRisk: false, Source: "hardware"},
		{Name: "wait", Description: "Wait up to 5000ms (abortable by E-Stop)", HighRisk: false, Source: "hardware"},
		{Name: "get_status", Description: "Query device status", HighRisk: false, Source: "hardware"},
		{Name: "speak", Description: "Speak text aloud via voice pipeline", HighRisk: false, Source: "hardware"},
		{Name: "voice_interrupt", Description: "Interrupt active TTS playback", HighRisk: false, Source: "hardware"},
		{Name: "switch_video_source", Description: "Switch active video source", HighRisk: true, Source: "hardware"},
		{Name: "switch_hid_backend", Description: "Switch active HID backend", HighRisk: true, Source: "hardware"},
		{Name: "set_hid_viewport", Description: "Set or reset normalized HID viewport", HighRisk: true, Source: "hardware"},
		{Name: "estop", Description: "Activate hardware emergency stop", HighRisk: false, Source: "hardware"},
	}
}

func (t *ToolsService) SetDisabledTools(disabled []string) {
	t.mu.Lock()
	clear(t.disabled)
	for _, x := range disabled {
		if s := strings.TrimSpace(x); s != "" {
			t.disabled[s] = true
		}
	}
	t.mu.Unlock()
	if t.gate != nil {
		t.gate.OnToolReconfig("")
	}
}

func (t *ToolsService) SetEnabled(name string, enabled bool) (ToolDefinition, error) {
	t.mu.Lock()
	found := false
	for _, td := range t.builtinDefs {
		if td.Name == name {
			found = true
			break
		}
	}
	if !found {
		_, found = t.mcpTools[name]
	}
	if !found {
		t.mu.Unlock()
		return ToolDefinition{}, NewHTTPError(http.StatusNotFound, "not_found", "unknown tool: "+name)
	}
	if enabled {
		delete(t.disabled, name)
	} else {
		t.disabled[name] = true
	}
	t.mu.Unlock()
	if t.gate != nil {
		t.gate.OnToolReconfig(name)
	}
	return t.GetTool(name)
}

func (t *ToolsService) GetTool(name string) (ToolDefinition, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, td := range t.builtinDefs {
		if td.Name == name {
			td.Enabled = !t.disabled[name]
			return td, nil
		}
	}
	if entry, ok := t.mcpTools[name]; ok {
		td := entry.Def
		td.Enabled = !t.disabled[name]
		return td, nil
	}
	return ToolDefinition{}, NewHTTPError(http.StatusNotFound, "not_found", "unknown tool: "+name)
}

func (t *ToolsService) ListTools(onlyEnabled bool) []ToolDefinition {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []ToolDefinition
	for _, td := range t.builtinDefs {
		en := !t.disabled[td.Name]
		if onlyEnabled && !en {
			continue
		}
		td.Enabled = en
		out = append(out, td)
	}
	var mcpNames []string
	for name := range t.mcpTools {
		mcpNames = append(mcpNames, name)
	}
	sort.Strings(mcpNames)
	for _, name := range mcpNames {
		td := t.mcpTools[name].Def
		en := !t.disabled[name]
		if onlyEnabled && !en {
			continue
		}
		td.Enabled = en
		out = append(out, td)
	}
	return out
}

func (t *ToolsService) ListServers() []map[string]any {
	t.mu.RLock()
	defer t.mu.RUnlock()
	names := make([]string, 0, len(t.mcpServers))
	for n := range t.mcpServers {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		out = append(out, t.mcpServers[n].RedactedMap())
	}
	return out
}

func (t *ToolsService) ListEnabledServersRaw() []MCPServerConfig {
	t.mu.RLock()
	defer t.mu.RUnlock()
	names := make([]string, 0, len(t.mcpServers))
	for n, cfg := range t.mcpServers {
		if cfg.Enabled {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]MCPServerConfig, 0, len(names))
	for _, n := range names {
		cfg := t.mcpServers[n]
		cfg.Headers = cloneMapStr(cfg.Headers)
		out = append(out, cfg)
	}
	return out
}

func (t *ToolsService) ListServerTools(serverName string) []ToolDefinition {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []ToolDefinition
	for name, entry := range t.mcpTools {
		if entry.ServerName == serverName && !t.disabled[name] {
			td := entry.Def
			td.Enabled = true
			out = append(out, td)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (t *ToolsService) RefreshAllEnabledAsync(timeout time.Duration) {
	enabled := t.ListEnabledServersRaw()
	if len(enabled) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		for _, cfg := range enabled {
			if ctx.Err() != nil {
				return
			}
			_, _ = t.RefreshServer(ctx, cfg.Name)
		}
	}()
}

func (t *ToolsService) UpsertServer(raw map[string]any, refresh bool) (map[string]any, error) {
	name := strings.TrimSpace(strFromMap(raw, "name"))
	rawURL := strings.TrimSpace(strFromMap(raw, "url"))
	if name == "" || rawURL == "" {
		return nil, NewHTTPError(http.StatusBadRequest, "tool_error", "MCP server name and url are required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") {
		return nil, NewHTTPError(http.StatusBadRequest, "tool_error", "MCP server url must use http or https")
	}
	enabled := true
	if v, ok := raw["enabled"].(bool); ok {
		enabled = v
	}
	toSec := 20.0
	if v, ok := raw["timeout_seconds"].(float64); ok && v > 0 {
		toSec = v
	}
	cfg := MCPServerConfig{
		Name:           name,
		URL:            rawURL,
		Enabled:        enabled,
		Headers:        strMapFromAny(raw["headers"]),
		TimeoutSeconds: toSec,
	}

	t.mu.Lock()
	t.mcpServers[name] = cfg
	t.mcpClients[name] = NewExternalMCPClient(cfg)
	_ = t.persistMCPServersLocked()
	if !cfg.Enabled {
		t.removeServerToolsLocked(name)
	}
	t.mu.Unlock()

	if refresh && cfg.Enabled {
		if _, err := t.RefreshServer(context.Background(), name); err != nil {
			return nil, err
		}
	}
	return cfg.RedactedMap(), nil
}

func (t *ToolsService) DeleteServer(name string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, existed := t.mcpServers[name]
	delete(t.mcpServers, name)
	delete(t.mcpClients, name)
	t.removeServerToolsLocked(name)
	if existed {
		_ = t.persistMCPServersLocked()
	}
	return existed
}

func (t *ToolsService) RefreshServer(ctx context.Context, name string) ([]ToolDefinition, error) {
	t.mu.Lock()
	cfg, ok := t.mcpServers[name]
	if !ok {
		t.mu.Unlock()
		return nil, NewHTTPError(http.StatusNotFound, "not_found", "unknown MCP server: "+name)
	}
	if !cfg.Enabled {
		t.removeServerToolsLocked(name)
		t.mu.Unlock()
		return []ToolDefinition{}, nil
	}
	client := t.mcpClients[name]
	if client == nil {
		client = NewExternalMCPClient(cfg)
		t.mcpClients[name] = client
	}
	t.mu.Unlock()

	remoteTools, err := client.ListTools(ctx)
	if err != nil {
		return nil, err
	}

	t.mu.Lock()
	t.removeServerToolsLocked(name)
	discovered := make([]ToolDefinition, 0, len(remoteTools))
	for _, rt := range remoteTools {
		rName := strings.TrimSpace(strFromMap(rt, "name"))
		if rName == "" {
			continue
		}
		fullName := fmt.Sprintf("mcp_%s_%s", name, rName)
		params, _ := rt["inputSchema"].(map[string]any)
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		td := ToolDefinition{
			Name:        fullName,
			Description: strFromMap(rt, "description"),
			Parameters:  params,
			HighRisk:    true,
			Source:      "mcp:" + name,
			Enabled:     !t.disabled[fullName],
		}
		t.mcpTools[fullName] = cachedMCPTool{Def: td, ServerName: name, RemoteName: rName}
		discovered = append(discovered, td)
	}
	t.mu.Unlock()
	return discovered, nil
}

func (t *ToolsService) removeServerToolsLocked(name string) {
	for k, entry := range t.mcpTools {
		if entry.ServerName == name {
			delete(t.mcpTools, k)
		}
	}
}

func (t *ToolsService) loadMCPServersLocked() {
	if raw, err := os.ReadFile(t.mcpPath); err == nil {
		var doc struct {
			Servers []MCPServerConfig `json:"servers"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			for _, cfg := range doc.Servers {
				if cfg.Name == "" || cfg.URL == "" {
					continue
				}
				if cfg.TimeoutSeconds <= 0 {
					cfg.TimeoutSeconds = 20
				}
				if cfg.Headers == nil {
					cfg.Headers = map[string]string{}
				}
				t.mcpServers[cfg.Name] = cfg
				t.mcpClients[cfg.Name] = NewExternalMCPClient(cfg)
			}
		}
	}
}

func (t *ToolsService) persistMCPServersLocked() error {
	names := make([]string, 0, len(t.mcpServers))
	for n := range t.mcpServers {
		names = append(names, n)
	}
	sort.Strings(names)
	list := make([]MCPServerConfig, 0, len(names))
	for _, n := range names {
		list = append(list, t.mcpServers[n])
	}
	return atomicWriteJSON(t.mcpPath, map[string]any{"servers": list}, 0o600)
}
