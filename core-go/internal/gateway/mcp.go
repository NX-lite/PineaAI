package gateway

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/hid"
	"pinea-core/internal/v2"
)

type mcpSessionEntry struct {
	CreatedAt time.Time
	ClientID  string
}

type mcpCaller struct {
	Kind         string // "freehand", "lan_peer", "local_loopback"
	ClientID     string
	Role         v2.PairingRole
	RunID        string
	SessionID    string
	AllowedTools []string
}

func isLoopbackIP(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isOriginTrustedForMCP(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func (s *GatewayServer) authenticateMCPCaller(r *http.Request) (*mcpCaller, int, map[string]any) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !isOriginTrustedForMCP(origin) {
		return nil, http.StatusForbidden, map[string]any{"ok": false, "error": "untrusted_origin"}
	}

	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		tok := strings.TrimSpace(authHdr[7:])
		if tok != "" {
			runID, sessID, ok := s.V2.FreeHand.ValidateMCPToken(tok, "")
			if ok {
				return &mcpCaller{
					Kind:      "freehand",
					RunID:     runID,
					SessionID: sessID,
				}, 0, nil
			}
		}
		return nil, http.StatusUnauthorized, map[string]any{"ok": false, "error": "invalid_mcp_token"}
	}

	clientID := strings.TrimSpace(r.Header.Get("X-Pinea-Client-Id"))
	if clientID != "" {
		role, exists := s.V2.Control.PeerRole(clientID)
		if !exists || role == v2.RoleUnpaired {
			return nil, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrCoordinatorAuthRequired)}
		}
		return &mcpCaller{
			Kind:     "lan_peer",
			ClientID: clientID,
			Role:     role,
		}, 0, nil
	}

	if !isLoopbackIP(r.RemoteAddr) {
		if !s.lanMCPEnabled {
			return nil, http.StatusForbidden, map[string]any{"ok": false, "error": "lan_mcp_disabled"}
		}
		return nil, http.StatusUnauthorized, map[string]any{"ok": false, "error": string(v2.ErrCoordinatorAuthRequired)}
	}
	return &mcpCaller{Kind: "local_loopback"}, 0, nil
}

func (s *GatewayServer) authenticateRESTLANPeer(r *http.Request) (string, v2.PairingRole, int, map[string]any) {
	clientID := strings.TrimSpace(r.Header.Get("X-Pinea-Client-Id"))
	if clientID == "" {
		return "", "", 0, nil
	}
	role, exists := s.V2.Control.PeerRole(clientID)
	if !exists || role == v2.RoleUnpaired {
		return "", "", http.StatusUnauthorized, map[string]any{"ok": false, "error": string(v2.ErrCoordinatorAuthRequired)}
	}
	return clientID, role, 0, nil
}

func (s *GatewayServer) handleGetMCP(w http.ResponseWriter, r *http.Request) {
	caller, status, errBody := s.authenticateMCPCaller(r)
	if errBody != nil {
		writeJSON(w, status, errBody)
		return
	}
	if caller.Kind == "local_loopback" && !s.lanMCPEnabled {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "lan_mcp_disabled"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, _ = w.Write([]byte(": connected\n\n"))
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			_, _ = w.Write([]byte(": keepalive\n\n"))
			flusher.Flush()
		}
	}
}

func (s *GatewayServer) handleDeleteMCP(w http.ResponseWriter, r *http.Request) {
	_, status, errBody := s.authenticateMCPCaller(r)
	if errBody != nil {
		writeJSON(w, status, errBody)
		return
	}
	if sid := strings.TrimSpace(r.Header.Get("Mcp-Session-Id")); sid != "" {
		s.mcpMu.Lock()
		delete(s.mcpSessions, sid)
		s.mcpMu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeMCPOK(w http.ResponseWriter, reqID any, result any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result":  result,
	})
}

func writeMCPError(w http.ResponseWriter, reqID any, code int, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error":   map[string]any{"code": code, "message": msg},
	})
}

func writeMCPToolErrorText(w http.ResponseWriter, reqID any, msg string) {
	writeMCPOK(w, reqID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	})
}

func (s *GatewayServer) handlePostMCP(w http.ResponseWriter, r *http.Request) {
	caller, status, errBody := s.authenticateMCPCaller(r)
	if errBody != nil {
		writeJSON(w, status, errBody)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "read_error"})
		return
	}
	if len(raw) > maxRequestBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "request_body_too_large"})
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "Parse error"}})
		return
	}
	reqID := payload["id"]
	method, _ := payload["method"].(string)
	if method == "notifications/initialized" || (payload["id"] == nil && strings.HasPrefix(method, "notifications/")) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if method == "" {
		writeMCPError(w, reqID, -32600, "Invalid Request: missing method")
		return
	}
	params, _ := payload["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}

	switch method {
	case "ping":
		writeMCPOK(w, reqID, map[string]any{})
	case "initialize":
		proto, _ := params["protocolVersion"].(string)
		if strings.TrimSpace(proto) == "" {
			proto = "2024-11-05"
		}
		var b [8]byte
		_, _ = rand.Read(b[:])
		mcpSID := "mcp_" + hex.EncodeToString(b[:])
		s.mcpMu.Lock()
		s.mcpSessions[mcpSID] = mcpSessionEntry{CreatedAt: time.Now(), ClientID: caller.ClientID}
		s.mcpMu.Unlock()
		w.Header().Set("Mcp-Session-Id", mcpSID)
		writeMCPOK(w, reqID, map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "pinea-hw", "version": "2.0.0"},
		})
	case "tools/list":
		writeMCPOK(w, reqID, map[string]any{"tools": s.listMCPToolsForCaller(caller)})
	case "tools/call":
		toolName, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		s.handleMCPToolCall(w, r, caller, reqID, toolName, args)
	default:
		writeMCPError(w, reqID, -32601, "Method not found: "+method)
	}
}

func (s *GatewayServer) listMCPToolsForCaller(caller *mcpCaller) []map[string]any {
	enabled := s.V2.Tools.ListTools(true)
	enabledSet := make(map[string]bool, len(enabled))
	for _, t := range enabled {
		enabledSet[t.Name] = true
	}
	var out []map[string]any
	for _, td := range s.mcpToolCatalog() {
		name := fmt.Sprint(td["name"])
		if !enabledSet[name] {
			continue
		}
		if caller.Kind == "freehand" {
			// Checked dynamically during tool call; list enabled device tools + delegate_task if active.
			tok := ""
			_ = tok
		}
		if caller.Kind == "lan_peer" && caller.Role == v2.RolePairedStatusOnly {
			if !v2.DeviceMCPStatusOnlyTools[name] {
				continue
			}
		}
		if caller.Kind == "lan_peer" && caller.Role == v2.RolePreferredPC {
			if name != "get_status" && name != "capture_screen" && name != "estop" && name != "hid_release" && !s.V2.Control.HasActiveGrant(caller.ClientID) {
				continue
			}
		}
		out = append(out, td)
	}
	if caller.Kind == "freehand" {
		out = append(out, map[string]any{
			"name":        v2.InternalDelegationTool,
			"description": "Offload heavy coding, analysis, or text reasoning subtasks to a configured execution model.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target_backend": map[string]any{
						"type":        "string",
						"description": "Target execution backend or provider (e.g., 'api:openrouter', 'api:openai', or 'auto').",
					},
					"binding_id": map[string]any{
						"type":        "string",
						"description": "Optional binding_id of a pre-verified eligible executor.",
					},
					"task": map[string]any{
						"type":        "string",
						"description": "Clear, self-contained task specification for the execution model.",
					},
					"attachments": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of file paths or attachment identifiers.",
					},
				},
				"required": []string{"target_backend", "task"},
			},
		})
	}
	return out
}

func hidStepPropertiesSchema() map[string]any {
	return map[string]any{
		"action": map[string]any{
			"type": "string",
			"enum": []string{
				"click", "double_click", "move_abs", "move_rel",
				"drag", "scroll", "type", "hotkey",
				"mouse_button", "release_all", "wait",
			},
			"description": "Step HID action name.",
		},
		"x": map[string]any{
			"type":        "number",
			"minimum":     0,
			"maximum":     1000,
			"description": "Normalized horizontal coordinate [0..1000] (0=left, 1000=right).",
		},
		"y": map[string]any{
			"type":        "number",
			"minimum":     0,
			"maximum":     1000,
			"description": "Normalized vertical coordinate [0..1000] (0=top, 1000=bottom).",
		},
		"x1": map[string]any{
			"type":        "number",
			"minimum":     0,
			"maximum":     1000,
			"description": "Drag start X coordinate, normalized [0..1000].",
		},
		"y1": map[string]any{
			"type":        "number",
			"minimum":     0,
			"maximum":     1000,
			"description": "Drag start Y coordinate, normalized [0..1000].",
		},
		"x2": map[string]any{
			"type":        "number",
			"minimum":     0,
			"maximum":     1000,
			"description": "Drag end X coordinate, normalized [0..1000].",
		},
		"y2": map[string]any{
			"type":        "number",
			"minimum":     0,
			"maximum":     1000,
			"description": "Drag end Y coordinate, normalized [0..1000].",
		},
		"dx": map[string]any{
			"type":        "number",
			"description": "Relative horizontal delta (move_rel [-32767..32767] or scroll [-127..127]).",
		},
		"dy": map[string]any{
			"type":        "number",
			"description": "Relative vertical delta (move_rel [-32767..32767] or scroll [-127..127]; negative scrolls down on some OSes).",
		},
		"button": map[string]any{
			"type":        "string",
			"enum":        []string{"left", "right", "middle"},
			"description": "Mouse button (defaults to 'left').",
		},
		"text": map[string]any{
			"type":        "string",
			"description": "ASCII-only printable text for 'type'. Non-ASCII/Chinese text is rejected.",
		},
		"keys": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Key sequence for 'hotkey', e.g. [\"ctrl\", \"l\"] or [\"win\"].",
		},
		"down": map[string]any{
			"type":        "boolean",
			"description": "Required boolean for 'mouse_button': true to press, false to release.",
		},
		"ms": map[string]any{
			"type":        "integer",
			"minimum":     0,
			"maximum":     10000,
			"description": "Wait duration in milliseconds [0..10000] for a 'wait' step inside 'sequence'.",
		},
		"wait_ms": map[string]any{
			"type":        "integer",
			"minimum":     0,
			"maximum":     3000,
			"description": "Optional post-action sleep in milliseconds [0..3000].",
		},
		"steps": map[string]any{
			"type":        "integer",
			"minimum":     1,
			"maximum":     200,
			"description": "Optional interpolation step count [1..200] for 'drag' (default 12).",
		},
	}
}

func (s *GatewayServer) mcpToolCatalog() []map[string]any {
	hidProps := hidStepPropertiesSchema()
	hidProps["action"] = map[string]any{
		"type": "string",
		"enum": []string{
			"click", "double_click", "move_abs", "move_rel",
			"drag", "scroll", "type", "hotkey",
			"mouse_button", "release_all", "sequence",
		},
		"description": "HID operation to execute. Prefer 'sequence' for multi-step workflows.",
	}
	hidProps["actions"] = map[string]any{
		"type":        "array",
		"maxItems":    10,
		"description": "Ordered list of up to 10 steps for action='sequence' (nested 'sequence' is disallowed; total wait <= 25000ms).",
		"items": map[string]any{
			"type":       "object",
			"properties": hidStepPropertiesSchema(),
			"required":   []string{"action"},
		},
	}

	return []map[string]any{
		{
			"name":        "capture_screen",
			"description": "Capture current KVM screen JPEG; the image is automatically attached to visual context on the next turn.",
			"annotations": map[string]any{"readOnlyHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Optional video source override (e.g. 'gud' or 'auto').",
					},
				},
			},
		},
		{
			"name":        "hid_action",
			"description": "Execute normalized [0..1000] keyboard/mouse HID action or a multi-step 'sequence' (up to 10 steps). 'type' accepts ASCII text or http(s):// URLs containing Chinese/Unicode (auto UTF-8 percent-encoded; never call bash/python3 to URL-encode).",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": hidProps,
				"required":   []string{"action"},
			},
		},
		{
			"name":        "wait",
			"description": "Abortable sleep for 0..5000ms between UI operations (aborts immediately on estop).",
			"annotations": map[string]any{"readOnlyHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ms": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"maximum":     5000,
						"description": "Wait duration in milliseconds [0..5000].",
					},
				},
				"required": []string{"ms"},
			},
		},
		{
			"name":        "speak",
			"description": "Speak text aloud via the device voice/TTS pipeline.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{
						"type":        "string",
						"description": "Text to speak aloud.",
					},
				},
				"required": []string{"text"},
			},
		},
		{
			"name":        "get_status",
			"description": "Query device video connection, display role/topology, active HID backend, and estop status.",
			"annotations": map[string]any{"readOnlyHint": true},
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "set_hid_viewport",
			"description": "Set or reset the normalized [0..1] HID coordinate viewport crop.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"reset": map[string]any{
						"type":        "boolean",
						"description": "If true, reset viewport to full screen (0, 0, 1, 1).",
					},
					"x": map[string]any{
						"type":        "number",
						"minimum":     0,
						"maximum":     1,
						"description": "Normalized viewport left offset [0..1].",
					},
					"y": map[string]any{
						"type":        "number",
						"minimum":     0,
						"maximum":     1,
						"description": "Normalized viewport top offset [0..1].",
					},
					"w": map[string]any{
						"type":        "number",
						"minimum":     0,
						"maximum":     1,
						"description": "Normalized viewport width (0..1].",
					},
					"h": map[string]any{
						"type":        "number",
						"minimum":     0,
						"maximum":     1,
						"description": "Normalized viewport height (0..1].",
					},
				},
			},
		},
		{
			"name":        "switch_video_source",
			"description": "Switch the active video capture source.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"enum":        []string{"gud", "auto"},
						"description": "Target video source ('gud' or 'auto').",
					},
				},
				"required": []string{"source"},
			},
		},
		{
			"name":        "switch_hid_backend",
			"description": "Switch the active HID input backend.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"backend": map[string]any{
						"type":        "string",
						"enum":        []string{"usb_gadget", "bt_hid", "auto"},
						"description": "Target HID backend ('usb_gadget', 'bt_hid', or 'auto').",
					},
				},
				"required": []string{"backend"},
			},
		},
		{
			"name":        "estop",
			"description": "Trigger hardware emergency stop (estop) immediately and release all held HID inputs.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "hid_release",
			"description": "Release all held keyboard keys and mouse buttons on the active HID backend.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "voice_interrupt",
			"description": "Interrupt any active TTS voice playback on the device.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

func (s *GatewayServer) handleMCPToolCall(w http.ResponseWriter, r *http.Request, caller *mcpCaller, reqID any, toolName string, args map[string]any) {
	if toolName == v2.InternalDelegationTool {
		if caller.Kind != "freehand" {
			if caller.Kind == "lan_peer" {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
				return
			}
			writeMCPError(w, reqID, -32602, "Unknown tool: "+toolName)
			return
		}
		tok := strings.TrimSpace(r.Header.Get("Authorization")[7:])
		if _, _, ok := s.V2.FreeHand.ValidateMCPToken(tok, toolName); !ok {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
			return
		}
		callID, _ := args["call_id"].(string)
		if callID == "" {
			callID = "call_" + randHexStr(4)
		}
		targetBackend := strings.TrimSpace(fmt.Sprint(args["target_backend"]))
		if args["target_backend"] == nil || targetBackend == "" {
			targetBackend = strings.TrimSpace(fmt.Sprint(args["backend"]))
		}
		if args["target_backend"] == nil && args["backend"] == nil {
			targetBackend = ""
		}
		task, _ := args["task"].(string)
		if targetBackend == "" || task == "" {
			writeMCPError(w, reqID, -32602, "delegate_task requires target_backend and task")
			return
		}
		bindingID, _ := args["binding_id"].(string)
		var atts []string
		if rawAtts, ok := args["attachments"]; ok && rawAtts != nil {
			arr, isArr := rawAtts.([]any)
			if !isArr {
				writeMCPError(w, reqID, -32602, "Invalid params: attachments must be an array")
				return
			}
			for _, a := range arr {
				atts = append(atts, fmt.Sprint(a))
			}
		}
		rec, err := s.V2.FreeHand.Ledger.RecordDelegation(caller.RunID, callID, targetBackend, bindingID, task, atts)
		if err != nil {
			raw, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
			writeMCPToolErrorText(w, reqID, string(raw))
			return
		}
		raw, _ := json.Marshal(rec)
		writeMCPOK(w, reqID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
			"isError": false,
		})
		return
	}

	if !v2.DeviceMCPToolSet[toolName] {
		writeMCPError(w, reqID, -32602, "Unknown tool: "+toolName)
		return
	}

	if caller.Kind == "freehand" {
		tok := strings.TrimSpace(r.Header.Get("Authorization")[7:])
		if _, _, ok := s.V2.FreeHand.ValidateMCPToken(tok, toolName); !ok {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
			return
		}
	}

	if caller.Kind == "lan_peer" {
		if caller.Role == v2.RolePairedStatusOnly && !v2.DeviceMCPStatusOnlyTools[toolName] {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
			return
		}
		if caller.Role == v2.RolePreferredPC && toolName != "get_status" && toolName != "capture_screen" && toolName != "estop" && toolName != "hid_release" {
			isReleaseAll := toolName == "hid_action" && strings.EqualFold(fmt.Sprint(args["action"]), "release_all")
			if !isReleaseAll && !s.V2.Control.HasActiveGrant(caller.ClientID) {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
				return
			}
		}
	}

	switch toolName {
	case "get_status":
		var payload any
		busy := s.hasBlockingRuns()
		if caller.Kind == "lan_peer" && caller.Role == v2.RolePairedStatusOnly {
			st, err := s.V2.Control.GetStatus(caller.ClientID, true, busy)
			if err != nil {
				writeMCPToolErrorText(w, reqID, err.Error())
				return
			}
			payload = st
		} else {
			payload = s.buildStatusPayload()
		}
		raw, _ := json.Marshal(payload)
		writeMCPOK(w, reqID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
			"isError": false,
		})

	case "capture_screen":
		srcStr, _ := args["source"].(string)
		frame, meta, err := s.Video.GetSnapshotWithMeta(srcStr)
		if err != nil {
			writeMCPToolErrorText(w, reqID, "capture_screen failed: "+err.Error())
			return
		}
		if caller.Kind == "lan_peer" && caller.Role == v2.RolePreferredPC {
			if _, pErr := s.V2.Control.GetPreviewFrame(caller.ClientID, meta); pErr != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied), "detail": pErr.Error()})
				return
			}
		}
		comp, cw, ch := CompressSnapshotForLLM(frame.JPEG, frame.Width, frame.Height)
		b64 := base64.StdEncoding.EncodeToString(comp)
		writeMCPOK(w, reqID, map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("Captured %dx%d from %s", cw, ch, frame.Source)},
				{"type": "image", "data": b64, "mimeType": "image/jpeg"},
			},
			"isError": false,
		})

	case "hid_action":
		act, _ := args["action"].(string)
		actLower := strings.ToLower(strings.TrimSpace(act))
		if actLower == "" {
			writeMCPError(w, reqID, -32602, "Invalid params: hid_action requires non-empty action")
			return
		}
		if actLower == "capture_screen" || actLower == "wait" || actLower == "get_status" || actLower == "hid_release" {
			writeMCPToolErrorText(w, reqID, fmt.Sprintf("'%s' is a top-level pinea_device MCP tool, NOT a hid_action action. Call `%s` directly.", actLower, actLower))
			return
		}
		if actLower != "release_all" && s.isEStopActive() {
			writeMCPToolErrorText(w, reqID, "HID action blocked: estop_active")
			return
		}
		if actLower == "mouse_button" {
			if _, ok := args["down"].(bool); !ok {
				writeMCPError(w, reqID, -32602, "Invalid hid_action params: mouse_button requires strict boolean 'down'")
				return
			}
		}
		res, err := s.executeHIDAction(args)
		if err != nil {
			msgLow := strings.ToLower(err.Error())
			if strings.Contains(msgLow, "ascii") {
				writeMCPToolErrorText(w, reqID, fmt.Sprintf("HID type error: %s. Use ASCII/English/Pinyin or click the visible icon.", err.Error()))
				return
			}
			if strings.Contains(msgLow, "out of range") || strings.Contains(msgLow, "0..1000") {
				writeMCPToolErrorText(w, reqID, fmt.Sprintf("Invalid hid_action coordinate: %s. All x/y coordinates MUST be normalized 0..1000.", err.Error()))
				return
			}
			if caller.Kind == "freehand" || actLower == "sequence" || errorsIsEStop(err) {
				writeMCPToolErrorText(w, reqID, fmt.Sprintf("Invalid hid_action params: %s", err.Error()))
				return
			}
			writeMCPError(w, reqID, -32602, "Invalid hid_action params: "+err.Error())
			return
		}
		raw, _ := json.Marshal(res)
		writeMCPOK(w, reqID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
			"isError": false,
		})

	case "hid_release":
		if err := s.HID.ReleaseAll(); err != nil {
			writeMCPToolErrorText(w, reqID, "hid_release failed: "+err.Error())
			return
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "backend": s.HID.CurrentBackend()})
		writeMCPOK(w, reqID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
			"isError": false,
		})

	case "wait":
		msFloat, ok := args["ms"].(float64)
		ms := int(msFloat)
		if !ok || msFloat != float64(ms) || ms < 0 || ms > 5000 {
			writeMCPError(w, reqID, -32602, "Invalid params: wait requires integer ms in [0, 5000]")
			return
		}
		if err := s.abortableWait(time.Duration(ms) * time.Millisecond); err != nil {
			writeMCPToolErrorText(w, reqID, "wait aborted: estop_active")
			return
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "waited_ms": ms})
		writeMCPOK(w, reqID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
			"isError": false,
		})

	case "switch_video_source":
		src, _ := args["source"].(string)
		selected, err := s.Video.SetSource(src)
		if err != nil {
			writeMCPError(w, reqID, -32602, err.Error())
			return
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "video_source": selected})
		writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})
	case "switch_hid_backend":
		backend, _ := args["backend"].(string)
		selected, err := s.HID.SetBackend(backend)
		if err != nil {
			writeMCPError(w, reqID, -32602, err.Error())
			return
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "hid_backend": selected})
		writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})

	case "set_hid_viewport":
		if reset, _ := args["reset"].(bool); reset {
			vp := s.HID.ResetViewport()
			raw, _ := json.Marshal(map[string]any{"ok": true, "viewport": vp})
			writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})
			return
		}
		x, _ := numFloat(args["x"])
		y, _ := numFloat(args["y"])
		wv, _ := numFloat(args["w"])
		hv, _ := numFloat(args["h"])
		vp, err := s.HID.SetViewport(x, y, wv, hv, "")
		if err != nil {
			writeMCPError(w, reqID, -32602, err.Error())
			return
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "viewport": vp})
		writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})

	case "estop":
		ver := s.V2.Approvals.TriggerEStop("mcp_estop", "mcp")
		s.HID.SetEStop(true)
		raw, _ := json.Marshal(map[string]any{"ok": true, "estop_active": true, "estop_version": ver})
		writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})

	case "speak":
		txt, _ := args["text"].(string)
		s.forwardVoiceSpeak(txt)
		raw, _ := json.Marshal(map[string]any{"ok": true, "text": txt})
		writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})

	case "voice_interrupt":
		s.forwardVoiceInterrupt()
		raw, _ := json.Marshal(map[string]any{"ok": true})
		writeMCPOK(w, reqID, map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": false})
	}
}

func (s *GatewayServer) executeHIDAction(args map[string]any) (map[string]any, error) {
	if s.isEStopActive() && !strings.EqualFold(fmt.Sprint(args["action"]), "release_all") {
		return nil, hid.ErrEStopActive
	}
	res, err := s.HID.Execute(context.Background(), args)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func errorsIsEStop(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "estop")
}

func numFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func randHexStr(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var _ sync.Mutex // keep sync imported if needed
