package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type HardwareClient struct {
	baseURL    string
	httpClient *http.Client
}

func NewHardwareClient(hwURL string) *HardwareClient {
	u := strings.TrimRight(strings.TrimSpace(hwURL), "/")
	if u == "" {
		u = "http://127.0.0.1:8080"
	}
	return &HardwareClient{
		baseURL: u,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

func (h *HardwareClient) doJSON(ctx context.Context, method, path string, body any) (string, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL+path, reader)
	if err != nil {
		return "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("hardware gateway request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusLocked {
		return string(respBytes), fmt.Errorf("estop active on hardware gateway")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return string(respBytes), fmt.Errorf("hardware gateway status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return string(respBytes), nil
}

func RegisterHardwareTools(r *Registry, hw *HardwareClient) {
	r.Register(&captureScreenTool{hw: hw})
	r.Register(&hidClickTool{hw: hw})
	r.Register(&hidMoveTool{hw: hw})
	r.Register(&hidTypeTool{hw: hw})
	r.Register(&hidHotkeyTool{hw: hw})
	r.Register(&hidScrollTool{hw: hw})
	r.Register(&speakTextTool{hw: hw})
}

type captureScreenTool struct{ hw *HardwareClient }

func (t *captureScreenTool) Name() string        { return "capture_screen" }
func (t *captureScreenTool) Description() string { return "Capture the current screen frame as base64 JPEG with dimensions." }
func (t *captureScreenTool) HighRisk() bool      { return false }
func (t *captureScreenTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *captureScreenTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	return t.hw.doJSON(ctx, http.MethodGet, "/api/v1/video/snapshot?format=json", nil)
}

type hidClickTool struct{ hw *HardwareClient }

func (t *hidClickTool) Name() string        { return "hid_click" }
func (t *hidClickTool) Description() string { return "Click at normalized [0, 1000] screen coordinates." }
func (t *hidClickTool) HighRisk() bool      { return true }
func (t *hidClickTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x":      map[string]any{"type": "integer", "description": "Normalized X [0..1000]"},
			"y":      map[string]any{"type": "integer", "description": "Normalized Y [0..1000]"},
			"button": map[string]any{"type": "string", "description": "left | right | middle"},
			"double": map[string]any{"type": "boolean", "description": "Perform double click"},
		},
		"required": []string{"x", "y"},
	}
}
func (t *hidClickTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		X      int    `json:"x"`
		Y      int    `json:"y"`
		Button string `json:"button"`
		Double bool   `json:"double"`
	}](raw)
	if err != nil {
		return "", err
	}
	if args.Button == "" {
		args.Button = "left"
	}
	action := "click"
	if args.Double {
		action = "double_click"
	}
	return t.hw.doJSON(ctx, http.MethodPost, "/api/v1/hid/action", map[string]any{
		"action": action,
		"x":      args.X,
		"y":      args.Y,
		"button": args.Button,
	})
}

type hidMoveTool struct{ hw *HardwareClient }

func (t *hidMoveTool) Name() string        { return "hid_move" }
func (t *hidMoveTool) Description() string { return "Move cursor to normalized [0, 1000] coordinates." }
func (t *hidMoveTool) HighRisk() bool      { return true }
func (t *hidMoveTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x": map[string]any{"type": "integer", "description": "Normalized X [0..1000]"},
			"y": map[string]any{"type": "integer", "description": "Normalized Y [0..1000]"},
		},
		"required": []string{"x", "y"},
	}
}
func (t *hidMoveTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		X int `json:"x"`
		Y int `json:"y"`
	}](raw)
	if err != nil {
		return "", err
	}
	return t.hw.doJSON(ctx, http.MethodPost, "/api/v1/hid/action", map[string]any{
		"action": "move_abs",
		"x":      args.X,
		"y":      args.Y,
	})
}

type hidTypeTool struct{ hw *HardwareClient }

func (t *hidTypeTool) Name() string        { return "hid_type" }
func (t *hidTypeTool) Description() string { return "Type text via HID keyboard." }
func (t *hidTypeTool) HighRisk() bool      { return true }
func (t *hidTypeTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{"type": "string", "description": "Text string to type"},
		},
		"required": []string{"text"},
	}
}
func (t *hidTypeTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Text string `json:"text"`
	}](raw)
	if err != nil {
		return "", err
	}
	return t.hw.doJSON(ctx, http.MethodPost, "/api/v1/hid/action", map[string]any{
		"action": "type",
		"text":   args.Text,
	})
}

type hidHotkeyTool struct{ hw *HardwareClient }

func (t *hidHotkeyTool) Name() string        { return "hid_hotkey" }
func (t *hidHotkeyTool) Description() string { return "Send a keyboard hotkey combination (e.g. [\"ctrl\", \"c\"])." }
func (t *hidHotkeyTool) HighRisk() bool      { return true }
func (t *hidHotkeyTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"keys": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
		"required": []string{"keys"},
	}
}
func (t *hidHotkeyTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Keys []string `json:"keys"`
	}](raw)
	if err != nil {
		return "", err
	}
	return t.hw.doJSON(ctx, http.MethodPost, "/api/v1/hid/action", map[string]any{
		"action": "hotkey",
		"keys":   args.Keys,
	})
}

type hidScrollTool struct{ hw *HardwareClient }

func (t *hidScrollTool) Name() string        { return "hid_scroll" }
func (t *hidScrollTool) Description() string { return "Scroll mouse wheel at normalized [0, 1000] coordinates." }
func (t *hidScrollTool) HighRisk() bool      { return true }
func (t *hidScrollTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"dx": map[string]any{"type": "integer"},
			"dy": map[string]any{"type": "integer"},
			"x":  map[string]any{"type": "integer"},
			"y":  map[string]any{"type": "integer"},
		},
	}
}
func (t *hidScrollTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		DX int `json:"dx"`
		DY int `json:"dy"`
		X  int `json:"x"`
		Y  int `json:"y"`
	}](raw)
	if err != nil {
		return "", err
	}
	return t.hw.doJSON(ctx, http.MethodPost, "/api/v1/hid/action", map[string]any{
		"action": "scroll",
		"dx":     args.DX,
		"dy":     args.DY,
		"x":      args.X,
		"y":      args.Y,
	})
}

type speakTextTool struct{ hw *HardwareClient }

func (t *speakTextTool) Name() string        { return "speak_text" }
func (t *speakTextTool) Description() string { return "Speak text aloud via the device voice synthesizer." }
func (t *speakTextTool) HighRisk() bool      { return false }
func (t *speakTextTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text":      map[string]any{"type": "string"},
			"interrupt": map[string]any{"type": "boolean"},
		},
		"required": []string{"text"},
	}
}
func (t *speakTextTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Text      string `json:"text"`
		Interrupt bool   `json:"interrupt"`
	}](raw)
	if err != nil {
		return "", err
	}
	return t.hw.doJSON(ctx, http.MethodPost, "/api/v1/voice/speak", map[string]any{
		"text":      args.Text,
		"interrupt": args.Interrupt,
	})
}
