package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"pinea-core/internal/gud"
	"pinea-core/internal/hid"
	"pinea-core/internal/v2"
)

type testHIDBackend struct {
	mu      sync.Mutex
	actions []map[string]any
	lastX   float64
	lastY   float64
	buttons byte
}

func (m *testHIDBackend) Name() string      { return "test_hid" }
func (m *testHIDBackend) IsAvailable() bool { return true }
func (m *testHIDBackend) Open() error       { return nil }
func (m *testHIDBackend) Close() error      { return nil }
func (m *testHIDBackend) record(act map[string]any) {
	m.mu.Lock()
	m.actions = append(m.actions, act)
	m.mu.Unlock()
}
func (m *testHIDBackend) MoveAbs(_ context.Context, _ <-chan struct{}, x, y float64) error {
	m.mu.Lock()
	m.lastX, m.lastY = x, y
	m.mu.Unlock()
	m.record(map[string]any{"action": "move_abs", "x": x, "y": y})
	return nil
}
func (m *testHIDBackend) MoveRel(dx, dy int) error {
	m.record(map[string]any{"action": "move_rel", "dx": dx, "dy": dy})
	return nil
}
func (m *testHIDBackend) MouseButton(_ context.Context, _ <-chan struct{}, button string, down bool, x, y *float64) error {
	mask, err := hid.ButtonToMask(button)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if x != nil && y != nil {
		m.lastX, m.lastY = *x, *y
	}
	if down {
		m.buttons |= mask
	} else {
		m.buttons &^= mask
	}
	m.mu.Unlock()
	m.record(map[string]any{"action": "mouse_button", "button": button, "down": down})
	return nil
}
func (m *testHIDBackend) Click(_ context.Context, _ <-chan struct{}, x, y *float64, button string) error {
	if _, err := hid.ButtonToMask(button); err != nil {
		return err
	}
	m.mu.Lock()
	if x != nil && y != nil {
		m.lastX, m.lastY = *x, *y
	}
	m.mu.Unlock()
	m.record(map[string]any{"action": "click", "button": button, "x": x, "y": y})
	return nil
}
func (m *testHIDBackend) Drag(_ context.Context, _ <-chan struct{}, x1, y1, x2, y2 float64, button string, _ int) error {
	if _, err := hid.ButtonToMask(button); err != nil {
		return err
	}
	m.mu.Lock()
	m.lastX, m.lastY = x2, y2
	m.mu.Unlock()
	m.record(map[string]any{"action": "drag", "x1": x1, "y1": y1, "x2": x2, "y2": y2})
	return nil
}
func (m *testHIDBackend) Scroll(_ context.Context, _ <-chan struct{}, dx, dy int, _ *float64, _ *float64) error {
	m.record(map[string]any{"action": "scroll", "dx": dx, "dy": dy})
	return nil
}
func (m *testHIDBackend) TypeText(_ context.Context, _ <-chan struct{}, text string) error {
	m.record(map[string]any{"action": "type", "text": text})
	return nil
}
func (m *testHIDBackend) Hotkey(_ context.Context, _ <-chan struct{}, keys []string) error {
	if _, _, err := hid.KeysToHID(keys); err != nil {
		return err
	}
	m.record(map[string]any{"action": "hotkey", "keys": keys})
	return nil
}
func (m *testHIDBackend) ReleaseAll() error {
	m.mu.Lock()
	m.buttons = 0
	m.mu.Unlock()
	m.record(map[string]any{"action": "release_all"})
	return nil
}

func newTestGatewayServer(t *testing.T) *GatewayServer {
	t.Helper()
	dir := t.TempDir()
	avail := 512
	b := &testHIDBackend{lastX: 500, lastY: 500}
	hidMgr := hid.NewManager(hid.Options{
		PreferredBackend: "test_hid",
		CustomBackends:   map[string]hid.Backend{"test_hid": b},
	})
	vidSvc := NewVideoService(VideoOptions{Mode: "ffs", OnDisconn: func() { _ = hidMgr.ResetViewport() }})
	vidSvc.Framebuffer().SetConnected(true)
	raw := bytes.Repeat([]byte{0x1F, 0x00}, 64*48)
	_ = vidSvc.Framebuffer().SetMode(64, 48, gud.GUD_PIXEL_FORMAT_RGB565)
	_ = vidSvc.Framebuffer().ApplyBuffer(gud.SetBufferReq{
		X: 0, Y: 0, Width: 64, Height: 48, Length: uint32(len(raw)),
	}, raw)
	gw := NewGatewayServer(GatewayOptions{
		DataDir:       dir,
		WorkspaceDir:  t.TempDir(),
		Video:         vidSvc,
		HID:           hidMgr,
		LanMCPEnabled: false,
		MemSampler:    func() *int { return &avail },
	})
	t.Cleanup(gw.Close)
	return gw
}

func doJSONReq(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = "127.0.0.1:41234"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestGatewayIndexHealthStateAndConfig(t *testing.T) {
	gw := newTestGatewayServer(t)
	h := gw.Handler()

	// Embedded index.html served cleanly.
	idx := doJSONReq(t, h, http.MethodGet, "/", nil, nil)
	if idx.Code != http.StatusOK || !strings.Contains(strings.ToLower(idx.Body.String()), "<html") {
		t.Fatalf("expected embedded index.html, got code=%d len=%d", idx.Code, idx.Body.Len())
	}

	hl := doJSONReq(t, h, http.MethodGet, "/api/v1/health", nil, nil)
	if hl.Code != http.StatusOK || !strings.Contains(hl.Body.String(), `"mode":"v2"`) {
		t.Fatalf("unexpected health response: %d %s", hl.Code, hl.Body.String())
	}

	st := doJSONReq(t, h, http.MethodGet, "/api/v1/state", nil, nil)
	if st.Code != http.StatusOK || !strings.Contains(st.Body.String(), `"watermark"`) {
		t.Fatalf("unexpected state response: %d %s", st.Code, st.Body.String())
	}

	// Reject legacy agent_backend != auto.
	badAgent := doJSONReq(t, h, http.MethodPost, "/api/v1/config/agent", map[string]any{"agent_backend": "python_legacy"}, nil)
	if badAgent.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on non-auto agent_backend, got %d: %s", badAgent.Code, badAgent.Body.String())
	}

	// SSE once=1 returns cleanly with event-stream content type.
	sse := doJSONReq(t, h, http.MethodGet, "/api/v1/chat/events?once=1", nil, nil)
	if sse.Code != http.StatusOK || !strings.Contains(sse.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response: %d %v", sse.Code, sse.Header())
	}
}

func TestGatewaySessionsAccountsRoleBindingsSkills(t *testing.T) {
	gw := newTestGatewayServer(t)
	h := gw.Handler()

	// Create 2 accounts and configure coordinator_ref / execution_ref role bindings.
	r1 := doJSONReq(t, h, http.MethodPost, "/api/v1/accounts", map[string]any{
		"account_id": "acc_1",
		"provider":   "openai",
		"protocol":   "openai_chat",
		"model":      "gpt-4o-mini",
		"api_key":    "sk-test-1",
	}, nil)
	if r1.Code != http.StatusOK {
		t.Fatalf("create acc_1 failed: %d %s", r1.Code, r1.Body.String())
	}
	var res1 map[string]any
	_ = json.Unmarshal(r1.Body.Bytes(), &res1)
	b1 := res1["account"].(map[string]any)["execution_binding_id"].(string)

	r2 := doJSONReq(t, h, http.MethodPost, "/api/v1/accounts", map[string]any{
		"account_id": "acc_2",
		"provider":   "openrouter",
		"protocol":   "openai_chat",
		"model":      "anthropic/claude-sonnet-4-5",
		"api_key":    "sk-test-2",
		"activate":   false,
	}, nil)
	if r2.Code != http.StatusOK {
		t.Fatalf("create acc_2 failed: %d %s", r2.Code, r2.Body.String())
	}
	var res2 map[string]any
	_ = json.Unmarshal(r2.Body.Bytes(), &res2)
	b2 := res2["account"].(map[string]any)["execution_binding_id"].(string)

	rb := doJSONReq(t, h, http.MethodPost, "/api/v1/roles/bindings", map[string]any{
		"coordinator_ref": map[string]string{"account_id": "acc_1", "binding_id": b1},
		"execution_ref":   map[string]string{"account_id": "acc_2", "binding_id": b2},
	}, nil)
	if rb.Code != http.StatusOK || !strings.Contains(rb.Body.String(), `"acc_2"`) {
		t.Fatalf("roles/bindings failed: %d %s", rb.Code, rb.Body.String())
	}

	// Session CRUD & compact.
	cs := doJSONReq(t, h, http.MethodPost, "/api/v1/sessions", map[string]any{"session_id": "s_test", "title": "Init"}, nil)
	if cs.Code != http.StatusOK {
		t.Fatalf("create session failed: %d", cs.Code)
	}
	ps := doJSONReq(t, h, http.MethodPatch, "/api/v1/sessions/s_test", map[string]any{"title": "Renamed"}, nil)
	if ps.Code != http.StatusOK || !strings.Contains(ps.Body.String(), `"Renamed"`) {
		t.Fatalf("patch session failed: %d %s", ps.Code, ps.Body.String())
	}

	// Skills CRUD.
	sk := doJSONReq(t, h, http.MethodPost, "/api/v1/skills", map[string]any{
		"name":    "browser-smoke",
		"content": "# Browser\nClick address bar",
	}, nil)
	if sk.Code != http.StatusOK {
		t.Fatalf("upsert skill failed: %d %s", sk.Code, sk.Body.String())
	}
	skList := doJSONReq(t, h, http.MethodGet, "/api/v1/skills", nil, nil)
	if !strings.Contains(skList.Body.String(), "browser-smoke") {
		t.Fatalf("expected custom skill in list: %s", skList.Body.String())
	}
}

func TestGatewayVideoDisplayConfigHIDAndMCP(t *testing.T) {
	gw := newTestGatewayServer(t)
	h := gw.Handler()

	// Snapshot (/api/v1/video/snapshot & /api/v1/video/frame) + display-config.
	snap := doJSONReq(t, h, http.MethodGet, "/api/v1/video/frame", nil, nil)
	if snap.Code != http.StatusOK || snap.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("expected JPEG frame, got %d %s", snap.Code, snap.Header().Get("Content-Type"))
	}
	topo := doJSONReq(t, h, http.MethodPost, "/api/v1/video/topology", map[string]any{
		"topology": "extend",
		"width":    1920,
		"height":   1080,
	}, nil)
	if topo.Code != http.StatusOK || !strings.Contains(topo.Body.String(), `"extend"`) {
		t.Fatalf("topology update failed: %d %s", topo.Code, topo.Body.String())
	}

	// Camera calibrate permanently disabled in USB KVM mode.
	cal := doJSONReq(t, h, http.MethodPost, "/api/v1/video/calibrate", map[string]any{}, nil)
	if cal.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on calibrate, got %d", cal.Code)
	}

	// Direct HID action & sequence validation error on /mcp returns isError: true.
	act := doJSONReq(t, h, http.MethodPost, "/api/v1/hid/action", map[string]any{"action": "click", "x": 500, "y": 500}, nil)
	if act.Code != http.StatusOK {
		t.Fatalf("hid action failed: %d %s", act.Code, act.Body.String())
	}

	// FreeHand token + MCP tool call + RBAC test.
	fhTok := gw.V2.FreeHand.IssueMCPToken("run_mcp", "sess_mcp", []string{"capture_screen", "hid_action"}, 60)
	mcpCap := doJSONReq(t, h, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "capture_screen", "arguments": map[string]any{}},
	}, map[string]string{"Authorization": "Bearer " + fhTok})
	if mcpCap.Code != http.StatusOK || !strings.Contains(mcpCap.Body.String(), `"isError":false`) {
		t.Fatalf("MCP capture_screen failed: %d %s", mcpCap.Code, mcpCap.Body.String())
	}

	// Sequence > 10 steps returns isError: true instead of crashing session.
	tooMany := make([]map[string]any, 11)
	for i := range tooMany {
		tooMany[i] = map[string]any{"action": "wait", "ms": 10}
	}
	mcpSeq := doJSONReq(t, h, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "hid_action", "arguments": map[string]any{"action": "sequence", "actions": tooMany}},
	}, map[string]string{"Authorization": "Bearer " + fhTok})
	if mcpSeq.Code != http.StatusOK || !strings.Contains(mcpSeq.Body.String(), `"isError":true`) {
		t.Fatalf("expected isError:true on invalid sequence, got %d %s", mcpSeq.Code, mcpSeq.Body.String())
	}

	// Paired status-only LAN client is blocked from hid_action.
	gw.V2.Control.PairClient("peer_ro", v2.RolePairedStatusOnly, "Monitor")
	rbacDeny := doJSONReq(t, h, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "hid_action", "arguments": map[string]any{"action": "click", "x": 10, "y": 10}},
	}, map[string]string{"X-Pinea-Client-Id": "peer_ro"})
	if rbacDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for paired_status_only hid_action, got %d %s", rbacDeny.Code, rbacDeny.Body.String())
	}
}

func TestGatewayRemoteGUDStatusTopLevelFields(t *testing.T) {
	remoteGUD := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"connected":         true,
				"baseline_complete": true,
				"protocol":          "idd-bulk",
				"connection_epoch":  3,
				"width":             1280,
				"height":            720,
				"frame_seq":         42,
			})
		case "/display-config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"width":      1280,
				"height":     720,
				"refresh_hz": 60,
				"topology":   "clone",
				"config_seq": 1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteGUD.Close()

	dir := t.TempDir()
	avail := 512
	b := &testHIDBackend{lastX: 500, lastY: 500}
	hidMgr := hid.NewManager(hid.Options{
		PreferredBackend: "test_hid",
		CustomBackends:   map[string]hid.Backend{"test_hid": b},
	})
	vidSvc := NewVideoService(VideoOptions{Mode: "remote", RemoteURL: remoteGUD.URL})
	gw := NewGatewayServer(GatewayOptions{
		DataDir:      dir,
		WorkspaceDir: t.TempDir(),
		Video:        vidSvc,
		HID:          hidMgr,
		MemSampler:   func() *int { return &avail },
	})
	defer gw.Close()

	st := doJSONReq(t, gw.Handler(), http.MethodGet, "/api/v1/status", nil, nil)
	if st.Code != http.StatusOK {
		t.Fatalf("status failed: %d %s", st.Code, st.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(st.Body.Bytes(), &payload)
	if payload["gud_connected"] != true {
		t.Fatalf("expected gud_connected=true, got %v", payload["gud_connected"])
	}
	if payload["hid_ready"] != true {
		t.Fatalf("expected hid_ready=true, got %v", payload["hid_ready"])
	}
	if payload["video_protocol"] != "idd-bulk" {
		t.Fatalf("expected video_protocol=idd-bulk, got %v", payload["video_protocol"])
	}
	sources, _ := payload["video_sources"].([]any)
	if len(sources) == 0 {
		t.Fatalf("expected non-empty video_sources, got %v", payload["video_sources"])
	}
}

func TestModeAndDiagnosticsMemoryAndLogs(t *testing.T) {
	dir := t.TempDir()
	gw := NewGatewayServer(GatewayOptions{
		DataDir:      dir,
		WorkspaceDir: t.TempDir(),
	})
	defer gw.Close()

	// Default UI mode is "chat" and memory_mb is structured map with rss/available/total
	st := doJSONReq(t, gw.Handler(), http.MethodGet, "/api/v1/status", nil, nil)
	if st.Code != http.StatusOK {
		t.Fatalf("status failed: %d %s", st.Code, st.Body.String())
	}
	var stPayload map[string]any
	_ = json.Unmarshal(st.Body.Bytes(), &stPayload)
	if stPayload["mode"] != "chat" {
		t.Fatalf("expected default mode=chat, got %v", stPayload["mode"])
	}
	memMap, ok := stPayload["memory_mb"].(map[string]any)
	if !ok {
		t.Fatalf("expected memory_mb object, got %T (%v)", stPayload["memory_mb"], stPayload["memory_mb"])
	}
	for _, k := range []string{"rss", "available", "total"} {
		if _, exists := memMap[k]; !exists {
			t.Fatalf("expected memory_mb.%s to exist", k)
		}
	}

	// Switch to remote mode
	setRes := doJSONReq(t, gw.Handler(), http.MethodPost, "/api/v1/mode", map[string]any{
		"mode": "remote",
	}, nil)
	if setRes.Code != http.StatusOK {
		t.Fatalf("set mode remote failed: %d %s", setRes.Code, setRes.Body.String())
	}
	st2 := doJSONReq(t, gw.Handler(), http.MethodGet, "/api/v1/status", nil, nil)
	var st2Payload map[string]any
	_ = json.Unmarshal(st2.Body.Bytes(), &st2Payload)
	if st2Payload["mode"] != "remote" {
		t.Fatalf("expected mode=remote after update, got %v", st2Payload["mode"])
	}

	// Diagnostics + logs endpoints return well-formed payloads
	diag := doJSONReq(t, gw.Handler(), http.MethodGet, "/api/v1/system/diagnostics", nil, nil)
	if diag.Code != http.StatusOK {
		t.Fatalf("diagnostics failed: %d %s", diag.Code, diag.Body.String())
	}
	var diagPayload map[string]any
	_ = json.Unmarshal(diag.Body.Bytes(), &diagPayload)
	if _, ok := diagPayload["memory_mb"].(map[string]any); !ok {
		t.Fatalf("expected diagnostics memory_mb map, got %T", diagPayload["memory_mb"])
	}

	logsRes := doJSONReq(t, gw.Handler(), http.MethodGet, "/api/v1/system/logs?lines=20", nil, nil)
	if logsRes.Code != http.StatusOK {
		t.Fatalf("logs failed: %d %s", logsRes.Code, logsRes.Body.String())
	}
	var logsPayload map[string]any
	_ = json.Unmarshal(logsRes.Body.Bytes(), &logsPayload)
	if _, ok := logsPayload["lines"].([]any); !ok {
		t.Fatalf("expected logs lines array, got %T", logsPayload["lines"])
	}
}

func TestMCPToolsListCompleteSchemasAndAnnotations(t *testing.T) {
	gw := newTestGatewayServer(t)
	h := gw.Handler()

	fhTok := gw.V2.FreeHand.IssueMCPToken("run_schema", "sess_schema", v2.DeviceMCPTools, 60)
	resp := doJSONReq(t, h, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/list",
		"params":  map[string]any{},
	}, map[string]string{"Authorization": "Bearer " + fhTok})
	if resp.Code != http.StatusOK {
		t.Fatalf("tools/list failed: %d %s", resp.Code, resp.Body.String())
	}

	var doc struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}

	byName := make(map[string]map[string]any, len(doc.Result.Tools))
	for _, tool := range doc.Result.Tools {
		name, _ := tool["name"].(string)
		byName[name] = tool
	}

	expectedTools := append([]string(nil), v2.DeviceMCPTools...)
	expectedTools = append(expectedTools, v2.InternalDelegationTool)
	for _, name := range expectedTools {
		td, ok := byName[name]
		if !ok {
			t.Fatalf("missing tool %q in tools/list", name)
		}
		desc, _ := td["description"].(string)
		if strings.TrimSpace(desc) == "" {
			t.Fatalf("tool %q missing description", name)
		}
		schema, ok := td["inputSchema"].(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Fatalf("tool %q missing object inputSchema: %+v", name, td["inputSchema"])
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Fatalf("tool %q missing properties in inputSchema", name)
		}
	}

	// Read-only annotations on capture_screen, get_status, wait; absent on mutating tools.
	for _, roName := range []string{"capture_screen", "get_status", "wait"} {
		ann, _ := byName[roName]["annotations"].(map[string]any)
		if ro, _ := ann["readOnlyHint"].(bool); !ro {
			t.Fatalf("expected annotations.readOnlyHint=true on %q, got %+v", roName, byName[roName]["annotations"])
		}
	}
	if _, hasAnn := byName["hid_action"]["annotations"]; hasAnn {
		t.Fatalf("did not expect readOnlyHint annotations on hid_action")
	}

	// Verify hid_action schema completeness.
	hidSchema := byName["hid_action"]["inputSchema"].(map[string]any)
	hidProps := hidSchema["properties"].(map[string]any)
	for _, prop := range []string{"action", "x", "y", "x1", "y1", "x2", "y2", "dx", "dy", "button", "text", "keys", "down", "ms", "actions"} {
		if _, exists := hidProps[prop]; !exists {
			t.Fatalf("hid_action missing property %q", prop)
		}
	}
	actEnum := hidProps["action"].(map[string]any)["enum"].([]any)
	if len(actEnum) != 11 {
		t.Fatalf("expected 11 hid_action enum values, got %d (%v)", len(actEnum), actEnum)
	}
	actionsProp := hidProps["actions"].(map[string]any)
	stepProps := actionsProp["items"].(map[string]any)["properties"].(map[string]any)
	if _, hasStepAct := stepProps["action"]; !hasStepAct {
		t.Fatalf("hid_action.actions.items missing step action property")
	}
	if _, hasStepMS := stepProps["ms"]; !hasStepMS {
		t.Fatalf("hid_action.actions.items missing step ms property")
	}

	// Verify delegate_task schema completeness.
	delProps := byName[v2.InternalDelegationTool]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for _, prop := range []string{"target_backend", "binding_id", "task", "attachments"} {
		if _, exists := delProps[prop]; !exists {
			t.Fatalf("delegate_task missing property %q", prop)
		}
	}
}
