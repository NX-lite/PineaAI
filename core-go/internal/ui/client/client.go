package client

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
	"sync"
	"time"
)

// SSEEvent represents one decoded event from /api/v1/chat/events.
type SSEEvent struct {
	ID    string
	Event string
	Data  map[string]any
	Raw   string
}

// VideoFrame carries a JPEG snapshot + metadata headers from /api/v1/video/snapshot.
type VideoFrame struct {
	JPEG      []byte
	Width     int
	Height    int
	Source    string
	Timestamp string
}

// GatewayClient talks to pinea-gateway HTTP & SSE endpoints cleanly with short timeouts.
type GatewayClient struct {
	baseURL string
	httpCli *http.Client
	sseCli  *http.Client

	mu       sync.Mutex
	lastEvID string
}

func New(baseURL string) *GatewayClient {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		u = "http://127.0.0.1:8080"
	}
	return &GatewayClient{
		baseURL: u,
		httpCli: &http.Client{Timeout: 6 * time.Second},
		sseCli:  &http.Client{},
	}
}

func (c *GatewayClient) BaseURL() string { return c.baseURL }

func (c *GatewayClient) doJSON(ctx context.Context, method, path string, body any) (map[string]any, int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		if jErr := json.Unmarshal(raw, &out); jErr != nil {
			out = map[string]any{"raw": string(raw)}
		}
	}
	if resp.StatusCode >= 400 {
		msg := ""
		if out != nil {
			if s, ok := out["detail"].(string); ok && s != "" {
				msg = s
			} else if s, ok := out["error"].(string); ok && s != "" {
				msg = s
			} else if s, ok := out["message"].(string); ok && s != "" {
				msg = s
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("http %d", resp.StatusCode)
		}
		return out, resp.StatusCode, fmt.Errorf("%s", msg)
	}
	return out, resp.StatusCode, nil
}

func (c *GatewayClient) GetState(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/state", nil)
	return m, err
}

func (c *GatewayClient) GetStatus(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/status", nil)
	return m, err
}

func (c *GatewayClient) ListSessions(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/sessions", nil)
	return m, err
}

func (c *GatewayClient) CreateSession(ctx context.Context, title string) (map[string]any, error) {
	body := map[string]any{}
	if strings.TrimSpace(title) != "" {
		body["title"] = strings.TrimSpace(title)
	}
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/sessions", body)
	return m, err
}

func (c *GatewayClient) DeleteSession(ctx context.Context, id string) error {
	_, _, err := c.doJSON(ctx, http.MethodDelete, "/api/v1/sessions/"+url.PathEscape(id), nil)
	return err
}

func (c *GatewayClient) GetSessionMessages(ctx context.Context, id string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(id)+"/messages", nil)
	return m, err
}

func (c *GatewayClient) SendChat(ctx context.Context, sessionID, text string) (map[string]any, error) {
	body := map[string]any{"text": text}
	if strings.TrimSpace(sessionID) != "" {
		body["session_id"] = sessionID
	}
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/chat/send", body)
	return m, err
}

func (c *GatewayClient) CancelRun(ctx context.Context, runID string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/runs/"+url.PathEscape(runID)+"/cancel", map[string]any{})
	return err
}

func (c *GatewayClient) ListPermissions(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/permissions", nil)
	return m, err
}

func (c *GatewayClient) ResolvePermission(ctx context.Context, permID string, approved bool, scope string) (map[string]any, error) {
	body := map[string]any{
		"approved": approved,
		"channel":  "device_ui",
	}
	if scope != "" {
		body["scope"] = scope
	}
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/permissions/"+url.PathEscape(permID), body)
	return m, err
}

func (c *GatewayClient) GetVideoSnapshot(ctx context.Context) (*VideoFrame, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/video/snapshot", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("snapshot http %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	f := &VideoFrame{
		JPEG:      raw,
		Source:    resp.Header.Get("X-Video-Source"),
		Timestamp: resp.Header.Get("X-Frame-Timestamp"),
	}
	fmt.Sscanf(resp.Header.Get("X-Frame-Width"), "%d", &f.Width)
	fmt.Sscanf(resp.Header.Get("X-Frame-Height"), "%d", &f.Height)
	return f, nil
}

func (c *GatewayClient) SetVideoSource(ctx context.Context, src string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/config/video", map[string]any{"source": src})
	return m, err
}

func (c *GatewayClient) SetDisplayConfig(ctx context.Context, width, height, hz int, topology string) (map[string]any, error) {
	body := map[string]any{}
	if width > 0 {
		body["width"] = width
	}
	if height > 0 {
		body["height"] = height
	}
	if hz > 0 {
		body["refresh_hz"] = hz
	}
	if topology != "" {
		body["topology"] = topology
	}
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/video/display-config", body)
	return m, err
}

func (c *GatewayClient) SetTopology(ctx context.Context, topology string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/video/topology", map[string]any{"topology": topology})
	return m, err
}

func (c *GatewayClient) SendHIDAction(ctx context.Context, payload map[string]any) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/hid/action", payload)
	return m, err
}

func (c *GatewayClient) ResetHIDViewport(ctx context.Context) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/hid/viewport", map[string]any{"reset": true})
	return err
}

func (c *GatewayClient) SetHIDBackend(ctx context.Context, backend string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/config/hid", map[string]any{"backend": backend})
	return m, err
}

func (c *GatewayClient) SetEStop(ctx context.Context, active bool, reason string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/estop", map[string]any{
		"active": active,
		"reason": reason,
	})
	return m, err
}

func (c *GatewayClient) ListAccounts(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/accounts", nil)
	return m, err
}

func (c *GatewayClient) UpdateAccount(ctx context.Context, id string, patch map[string]any) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPatch, "/api/v1/accounts/"+url.PathEscape(id), patch)
	return m, err
}

func (c *GatewayClient) DeleteAccount(ctx context.Context, id string) error {
	_, _, err := c.doJSON(ctx, http.MethodDelete, "/api/v1/accounts/"+url.PathEscape(id), nil)
	return err
}

func (c *GatewayClient) ActivateAccount(ctx context.Context, accountID string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/accounts/"+url.PathEscape(accountID)+"/activate", map[string]any{})
	return m, err
}

func (c *GatewayClient) UpdateAccountModel(ctx context.Context, accountID, model, bindingID string) (map[string]any, error) {
	body := map[string]any{"model": model}
	if bindingID != "" {
		body["binding_id"] = bindingID
	}
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/accounts/"+url.PathEscape(accountID)+"/model", body)
	return m, err
}

func (c *GatewayClient) StartAuth(ctx context.Context, provider string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/start", map[string]any{"provider": provider})
	return m, err
}

func (c *GatewayClient) AuthStatus(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/auth/status", nil)
	return m, err
}

func (c *GatewayClient) SubmitAuthCode(ctx context.Context, code string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/code", map[string]any{"code": code})
	return m, err
}

func (c *GatewayClient) CancelAuth(ctx context.Context) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/cancel", map[string]any{})
	return err
}

func (c *GatewayClient) GetMAPBinding(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/auth/map-binding", nil)
	return m, err
}

func (c *GatewayClient) ClaimMAPBinding(ctx context.Context, claimCode string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/map-binding/claim", map[string]any{"claim_code": claimCode})
	return m, err
}

func (c *GatewayClient) GetAgentConfig(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/config/agent", nil)
	return m, err
}

func (c *GatewayClient) SetAgentConfig(ctx context.Context, patch map[string]any) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/config/agent", patch)
	return m, err
}

func (c *GatewayClient) GetSkills(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/skills", nil)
	return m, err
}

func (c *GatewayClient) GetTools(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/tools", nil)
	return m, err
}

func (c *GatewayClient) GetVoiceConfig(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/config/voice", nil)
	return m, err
}

func (c *GatewayClient) SetVoiceConfig(ctx context.Context, patch map[string]any) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/config/voice", patch)
	return m, err
}

func (c *GatewayClient) TestVoice(ctx context.Context, target, text string) (map[string]any, error) {
	body := map[string]any{}
	if target != "" {
		body["target"] = target
	}
	if text != "" {
		body["text"] = text
	}
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/voice/test", body)
	return m, err
}

func (c *GatewayClient) GetProxyConfig(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/config/proxy", nil)
	return m, err
}

func (c *GatewayClient) SetProxyConfig(ctx context.Context, patch map[string]any) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/config/proxy", patch)
	return m, err
}

func (c *GatewayClient) SetLANMCP(ctx context.Context, enabled bool) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/control/mcp", map[string]any{"enabled": enabled})
	return m, err
}

func (c *GatewayClient) SetControlMode(ctx context.Context, mode string) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/control/mode", map[string]any{"mode": mode})
	return m, err
}

func (c *GatewayClient) ListControlRequests(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/control/requests", nil)
	return m, err
}

func (c *GatewayClient) ApproveControlRequest(ctx context.Context, id string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/control/requests/"+url.PathEscape(id)+"/approve", map[string]any{})
	return err
}

func (c *GatewayClient) RejectControlRequest(ctx context.Context, id string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/control/requests/"+url.PathEscape(id)+"/reject", map[string]any{})
	return err
}

func (c *GatewayClient) RevokeControl(ctx context.Context) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/control/revoke", map[string]any{})
	return err
}

func (c *GatewayClient) GetSystemDiagnostics(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/system/diagnostics", nil)
	return m, err
}

func (c *GatewayClient) GetSystemLogs(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/system/logs", nil)
	return m, err
}

func (c *GatewayClient) GetSystemNetwork(ctx context.Context) (map[string]any, error) {
	m, _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/system/network", nil)
	return m, err
}

// SubscribeSSE maintains a reconnecting SSE stream until ctx is canceled.
func (c *GatewayClient) SubscribeSSE(ctx context.Context, out chan<- SSEEvent, onConn func(connected bool)) {
	backoff := 300 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.readSSEOnce(ctx, out, onConn)
		if onConn != nil {
			onConn(false)
		}
		if ctx.Err() != nil {
			return
		}
		_ = err
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 4*time.Second {
			backoff *= 2
		}
	}
}

func (c *GatewayClient) readSSEOnce(ctx context.Context, out chan<- SSEEvent, onConn func(bool)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/chat/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	c.mu.Lock()
	if c.lastEvID != "" {
		req.Header.Set("Last-Event-ID", c.lastEvID)
	}
	c.mu.Unlock()

	resp, err := c.sseCli.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sse status %d", resp.StatusCode)
	}
	if onConn != nil {
		onConn(true)
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 8192), 2*1024*1024)
	var evID, evName string
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 && evName == "" {
			return
		}
		raw := strings.Join(dataLines, "\n")
		var parsed map[string]any
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &parsed)
		}
		if evID != "" {
			c.mu.Lock()
			c.lastEvID = evID
			c.mu.Unlock()
		}
		ev := SSEEvent{ID: evID, Event: evName, Data: parsed, Raw: raw}
		if ev.Event == "" && parsed != nil {
			if t, ok := parsed["event"].(string); ok {
				ev.Event = t
			} else if t, ok := parsed["type"].(string); ok {
				ev.Event = t
			}
		}
		select {
		case out <- ev:
		case <-ctx.Done():
		}
		evID = ""
		evName = ""
		dataLines = dataLines[:0]
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "id:") {
			evID = strings.TrimSpace(line[3:])
		} else if strings.HasPrefix(line, "event:") {
			evName = strings.TrimSpace(line[6:])
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[5:]))
		}
	}
	flush()
	return sc.Err()
}
