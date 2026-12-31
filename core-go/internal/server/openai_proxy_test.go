package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pinea-core/internal/agent"
	"pinea-core/internal/bthid"
	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/crush"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
	"pinea-core/internal/tools"
)

func TestInjectKVMSystemPrompt(t *testing.T) {
	base := []llm.ChatMessage{{Role: "user", Content: "open wechat"}}

	// Without pinea KVM tools, messages are returned unchanged.
	unchanged := injectKVMSystemPrompt(base, []llm.ToolDefinition{
		{Type: "function", Function: llm.ToolFunction{Name: "bash"}},
	})
	if len(unchanged) != 1 || unchanged[0].Role != "user" {
		t.Fatalf("expected unchanged messages without pinea KVM tools, got %+v", unchanged)
	}

	// With pinea KVM tools and no system message, prepend a system message citing exact names.
	kvmTools := []llm.ToolDefinition{
		{Type: "function", Function: llm.ToolFunction{Name: "mcp_pinea_capture_screen"}},
		{Type: "function", Function: llm.ToolFunction{Name: "mcp_pinea_hid_action"}},
		{Type: "function", Function: llm.ToolFunction{Name: "mcp_pinea_speak"}},
	}
	prepended := injectKVMSystemPrompt(base, kvmTools)
	if len(prepended) != 2 || prepended[0].Role != "system" {
		t.Fatalf("expected prepended system message, got %+v", prepended)
	}
	sys := prepended[0].Content
	for _, needle := range []string{
		"mcp_pinea_capture_screen",
		"mcp_pinea_hid_action",
		"mcp_pinea_speak",
		"Observe first",
		"Verify after",
		"ASCII-only",
		`["meta", "alt", "space"]`,
		`["meta", "shift", "g"]`,
		"/Applications/WeChat.app",
		`["meta", "o"]`,
		"wait_ms=3000",
		"Dock",
		`["meta", "shift", "a"]`,
		"Messages",
		"double_click",
		`dy: -10`,
		`["ctrl", "space"]`,
		"meta+a",
		"pineapple",
		"Do not press `meta+space`",
		"bash",
	} {
		if !strings.Contains(sys, needle) {
			t.Fatalf("injected system prompt missing %q:\n%s", needle, sys)
		}
	}
	if strings.Contains(sys, `["meta", "h"]`) {
		t.Fatalf("injected system prompt should not recommend [\"meta\", \"h\"]:\n%s", sys)
	}
	if strings.Index(sys, "Observe first") >= strings.Index(sys, "Verify after") {
		t.Fatalf("expected Observe first before Verify after in prompt:\n%s", sys)
	}

	// With existing system message, append without mutating caller slice.
	withSys := []llm.ChatMessage{
		{Role: "system", Content: "Existing system rules."},
		{Role: "user", Content: "open calculator"},
	}
	appended := injectKVMSystemPrompt(withSys, []llm.ToolDefinition{
		{Type: "function", Function: llm.ToolFunction{Name: "mcp__pinea__capture_screen"}},
		{Type: "function", Function: llm.ToolFunction{Name: "mcp__pinea__hid_action"}},
	})
	if withSys[0].Content != "Existing system rules." {
		t.Fatalf("expected original slice not mutated")
	}
	if len(appended) != 2 || !strings.HasPrefix(appended[0].Content, "Existing system rules.\n\n") || !strings.Contains(appended[0].Content, "mcp__pinea__hid_action") {
		t.Fatalf("unexpected appended system message: %+v", appended)
	}
}

func TestCanonicalizeProxyToolCalls(t *testing.T) {
	declared := []llm.ToolDefinition{
		{Type: "function", Function: llm.ToolFunction{Name: "mcp_pinea_capture_screen"}},
		{Type: "function", Function: llm.ToolFunction{Name: "mcp_pinea_hid_action"}},
		{Type: "function", Function: llm.ToolFunction{Name: "bash"}},
	}

	calls := []session.ToolCall{
		{ID: "c1", Type: "function", Function: session.ToolFunctionCall{Name: "hid_action", Arguments: `{"action":"click"}`}},
		{ID: "c2", Type: "function", Function: session.ToolFunctionCall{Name: "mcp__pinea__hid_action", Arguments: `{}`}},
		{ID: "c3", Type: "function", Function: session.ToolFunctionCall{Name: "mcp_pinea__capture_screen", Arguments: `{}`}},
		{ID: "c4", Type: "function", Function: session.ToolFunctionCall{Name: "capture_screen", Arguments: `{}`}},
		{ID: "c5", Type: "function", Function: session.ToolFunctionCall{Name: "bash", Arguments: `{"command":"pwd"}`}},
	}

	got := canonicalizeProxyToolCalls(calls, declared)
	want := []string{
		"mcp_pinea_hid_action",
		"mcp_pinea_hid_action",
		"mcp_pinea_capture_screen",
		"mcp_pinea_capture_screen",
		"bash",
	}
	for i := range want {
		if got[i].Function.Name != want[i] {
			t.Fatalf("call[%d] name = %q, want %q", i, got[i].Function.Name, want[i])
		}
	}

	// Empty declared leaves calls unchanged.
	untouched := canonicalizeProxyToolCalls([]session.ToolCall{
		{ID: "c1", Type: "function", Function: session.ToolFunctionCall{Name: "capture_screen"}},
	}, nil)
	if untouched[0].Function.Name != "capture_screen" {
		t.Fatalf("expected untouched tool name when declared is empty, got %q", untouched[0].Function.Name)
	}
}

func TestOpenAIProxyKVMInjectionAndCanonicalizationEndToEnd(t *testing.T) {
	var seenSystem string
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if m.Role == "system" {
				seenSystem = m.Content
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<tool_call><function=hid_action><parameter=action>hotkey</parameter></function></tool_call>\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer mockUpstream.Close()

	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	llmClient := llm.NewOpenAIClient(config.LLMConfig{
		BaseURL:        mockUpstream.URL,
		APIKey:         "k",
		Model:          "mock-kvm",
		TimeoutSeconds: 5,
	})
	loop := agent.NewLoop(agent.Options{
		Model:     "mock-kvm",
		LLMConfig: config.LLMConfig{Provider: "openai", BaseURL: mockUpstream.URL, APIKey: "k", Model: "mock-kvm"},
	}, llmClient, tools.NewRegistry(), store, b)

	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	toolsJSON := `[{"type":"function","function":{"name":"mcp_pinea_capture_screen"}},{"type":"function","function":{"name":"mcp_pinea_hid_action"}}]`

	// Non-streaming
	nonStreamReq := fmt.Sprintf(`{"model":"pinea-active","stream":false,"tools":%s,"messages":[{"role":"user","content":"open wechat"}]}`, toolsJSON)
	resp, err := http.Post(api.URL+"/v1/chat/completions", "application/json", strings.NewReader(nonStreamReq))
	if err != nil {
		t.Fatal(err)
	}
	var cmpl struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []session.ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&cmpl)
	resp.Body.Close()

	if !strings.Contains(seenSystem, "mcp_pinea_capture_screen") || !strings.Contains(seenSystem, "mcp_pinea_hid_action") {
		t.Fatalf("expected KVM system prompt injected upstream, got %q", seenSystem)
	}
	if len(cmpl.Choices) != 1 || len(cmpl.Choices[0].Message.ToolCalls) != 1 || cmpl.Choices[0].Message.ToolCalls[0].Function.Name != "mcp_pinea_hid_action" {
		t.Fatalf("expected canonicalized non-stream tool call mcp_pinea_hid_action, got %+v", cmpl)
	}

	// Streaming
	streamReq := fmt.Sprintf(`{"model":"pinea-active","stream":true,"tools":%s,"messages":[{"role":"user","content":"open wechat"}]}`, toolsJSON)
	sResp, err := http.Post(api.URL+"/v1/chat/completions", "application/json", strings.NewReader(streamReq))
	if err != nil {
		t.Fatal(err)
	}
	var sseBuf bytes.Buffer
	_, _ = sseBuf.ReadFrom(sResp.Body)
	sResp.Body.Close()
	if !strings.Contains(sseBuf.String(), `"name":"mcp_pinea_hid_action"`) {
		t.Fatalf("expected canonicalized streaming tool call mcp_pinea_hid_action, got:\n%s", sseBuf.String())
	}
}

func TestServerResolvePermissionSessionScope(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	var grantMu sync.Mutex
	var grantActions []string
	sendPerm := make(chan struct{}, 1)
	mockCrush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws_scope"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_scope/agent/init":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws_scope/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			flusher.Flush()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-sendPerm:
					fmt.Fprint(w, "event: permission_request\ndata: {\"id\":\"p_scope_1\",\"session_id\":\"cs_scope\",\"tool_name\":\"mcp_pinea_hid_action\",\"description\":\"click\"}\n\n")
					flusher.Flush()
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_scope/sessions":
			_, _ = w.Write([]byte(`{"id":"cs_scope","title":"Scope"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_scope/agent":
			select {
			case sendPerm <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_scope/permissions/grant":
			var body struct {
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			grantMu.Lock()
			grantActions = append(grantActions, body.Action)
			grantMu.Unlock()
			if body.Action == "allow_session" {
				http.Error(w, "invalid", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCrush.Close()

	evCh, unsub := b.Subscribe(16)
	defer unsub()

	bridge := crush.NewBridge(crush.Config{
		DataDir:      t.TempDir(),
		WorkspaceDir: t.TempDir(),
		CrushHost:    mockCrush.URL,
	}, store, b)
	if err := bridge.Attach(t.Context()); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer bridge.Stop(t.Context())

	loop := agent.NewLoop(agent.Options{Model: "m"}, nil, tools.NewRegistry(), store, b)
	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	srv.SetCrushBridge(bridge)

	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	sResp, err := http.Post(api.URL+"/sessions", "application/json", strings.NewReader(`{"title":"Scope"}`))
	if err != nil {
		t.Fatal(err)
	}
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on POST /sessions, got %d", sResp.StatusCode)
	}

	mResp, err := http.Post(api.URL+"/sessions/cs_scope/messages", "application/json", strings.NewReader(`{"content":"hi","source":"web"}`))
	if err != nil {
		t.Fatal(err)
	}
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on POST /sessions/cs_scope/messages, got %d", mResp.StatusCode)
	}

	var permID string
	deadline := time.After(3 * time.Second)
	for permID == "" {
		select {
		case ev := <-evCh:
			if ev.Type == "permission.asked" {
				p := ev.Payload.(map[string]any)
				permID, _ = p["id"].(string)
			}
		case <-deadline:
			t.Fatal("timed out waiting for permission.asked")
		}
	}

	pResp, err := http.Post(api.URL+"/permissions/"+permID, "application/json", strings.NewReader(`{"approved":true,"reason":"session","scope":"session"}`))
	if err != nil {
		t.Fatal(err)
	}
	pResp.Body.Close()
	if pResp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", pResp.StatusCode)
	}
	grantMu.Lock()
	gotActions := append([]string(nil), grantActions...)
	grantMu.Unlock()
	if len(gotActions) != 2 || gotActions[0] != "allow_session" || gotActions[1] != "allow" {
		t.Fatalf("expected allow_session -> allow fallback, got %v", gotActions)
	}
}
