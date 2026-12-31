package crush

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pinea-core/internal/bus"
	"pinea-core/internal/session"
)

func TestWriteConfigSchemaAndResolveBinary(t *testing.T) {
	dataDir := t.TempDir()
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "crush")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	b := NewBridge(Config{
		DataDir:      dataDir,
		WorkspaceDir: dataDir,
		ListenAddr:   "0.0.0.0:14096",
		HWURL:        "http://127.0.0.1:8080/",
		BackendMode:  "auto",
		BinOverride:  fakeBin,
	}, nil, nil)

	if !b.ShouldEnable() {
		t.Fatal("expected ShouldEnable=true when binary exists in auto mode")
	}

	bBuiltin := NewBridge(Config{
		DataDir:     dataDir,
		BackendMode: "builtin",
		BinOverride: fakeBin,
	}, nil, nil)
	if bBuiltin.ShouldEnable() {
		t.Fatal("expected ShouldEnable=false in builtin mode")
	}

	cfgPath, err := b.WriteConfig()
	if err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal crush.json: %v", err)
	}
	if doc["$schema"] != "https://charm.land/crush.json" {
		t.Fatalf("unexpected $schema: %v", doc["$schema"])
	}

	providers := doc["providers"].(map[string]any)
	local := providers["pinea-local"].(map[string]any)
	if local["type"] != "completions" || local["base_url"] != "http://127.0.0.1:14096/v1" || local["discover_models"] != false {
		t.Fatalf("unexpected provider config: %+v", local)
	}
	models := local["models"].([]any)
	m0 := models[0].(map[string]any)
	if m0["id"] != "pinea-active" || m0["context_window"] != float64(32768) {
		t.Fatalf("unexpected model config: %+v", m0)
	}

	mcpMap := doc["mcp"].(map[string]any)
	pineaMCP := mcpMap["pinea"].(map[string]any)
	if pineaMCP["url"] != "http://127.0.0.1:8080/mcp" || pineaMCP["sessionless"] != true {
		t.Fatalf("unexpected mcp config: %+v", pineaMCP)
	}

	opts := doc["options"].(map[string]any)
	if opts["disable_default_providers"] != true || opts["disable_subagents"] != true {
		t.Fatalf("unexpected options: %+v", opts)
	}
	expectedDisabled := []string{
		"sourcegraph",
		"agentic_fetch",
		"list_mcp_resources",
		"read_mcp_resource",
		"todos",
		"multiedit",
		"download",
	}
	disabledRaw, ok := opts["disabled_tools"].([]any)
	if !ok || len(disabledRaw) != len(expectedDisabled) {
		t.Fatalf("unexpected disabled_tools: %#v", opts["disabled_tools"])
	}
	for i, want := range expectedDisabled {
		if disabledRaw[i] != want {
			t.Fatalf("disabled_tools[%d] = %v, want %q", i, disabledRaw[i], want)
		}
	}

	crushMDPath := filepath.Join(dataDir, "crush", "CRUSH.md")
	ctxPaths, ok := opts["context_paths"].([]any)
	if !ok || len(ctxPaths) != 1 || ctxPaths[0] != crushMDPath {
		t.Fatalf("unexpected context_paths: %#v (want [%q])", opts["context_paths"], crushMDPath)
	}
	mdRaw, err := os.ReadFile(crushMDPath)
	if err != nil {
		t.Fatalf("read CRUSH.md: %v", err)
	}
	mdText := string(mdRaw)
	for _, needle := range []string{"mcp_pinea_capture_screen", "mcp_pinea_hid_action", "mcp_pinea_speak", "mcp_pinea_estop", "bash", "ASCII-only", "double_click", "dy: -10", `["meta", "alt", "space"]`, `["meta", "shift", "g"]`, "/Applications/WeChat.app", `["meta", "o"]`, "wait_ms=3000", "Dock", "Messages", `["ctrl", "space"]`} {
		if !strings.Contains(mdText, needle) {
			t.Fatalf("CRUSH.md missing %q:\n%s", needle, mdText)
		}
	}
	if strings.Contains(mdText, `["meta", "h"]`) {
		t.Fatalf("CRUSH.md should not recommend [\"meta\", \"h\"]:\n%s", mdText)
	}
	lspMap, ok := doc["lsp"].(map[string]any)
	if !ok || len(lspMap) != 0 {
		t.Fatalf("expected empty lsp object, got %#v", doc["lsp"])
	}
}

func TestCrushBridgeHTTPAndSSETranslation(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	eventBus := bus.New()
	defer eventBus.Close()

	evCh, unsub := eventBus.Subscribe(64)
	defer unsub()

	var mu sync.Mutex
	var capturedInit map[string]any
	var capturedAgent map[string]any
	var capturedGrant map[string]any
	var cancelCalled bool
	var clearCalled bool
	sseReady := make(chan func(event, data string), 1)

	mockCrush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			var wsBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&wsBody)
			if strings.TrimSpace(fmt.Sprint(wsBody["client_id"])) == "" {
				http.Error(w, `{"message":"invalid client_id"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ws_1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/current-session":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws_1/mcp/states":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pinea":{"name":"pinea","state":"connected","tool_count":4}}`))
		case r.Method == http.MethodPost && (r.URL.Path == "/v1/workspaces/ws_1/mcp/start" || r.URL.Path == "/v1/workspaces/ws_1/mcp/refresh-tools"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/agent/init":
			_ = json.NewDecoder(r.Body).Decode(&capturedInit)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws_1/events":
			if r.URL.Query().Get("client_id") == "" {
				http.Error(w, "missing client_id", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			flusher.Flush()

			msgCh := make(chan [2]string, 16)
			sseReady <- func(event, data string) {
				msgCh <- [2]string{event, data}
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case ev := <-msgCh:
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev[0], ev[1])
					flusher.Flush()
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/sessions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"csess_1","title":"Test"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/agent":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&capturedAgent)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/permissions/grant":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&capturedGrant)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/agent/sessions/csess_1/cancel":
			mu.Lock()
			cancelCalled = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_1/agent/sessions/csess_1/prompts/clear":
			mu.Lock()
			clearCalled = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCrush.Close()

	bridge := NewBridge(Config{
		DataDir:      t.TempDir(),
		WorkspaceDir: t.TempDir(),
		CrushHost:    mockCrush.URL,
	}, store, eventBus)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := bridge.Attach(ctx); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if !bridge.IsReady() {
		t.Fatal("expected bridge ready after Attach")
	}
	if capturedInit["interactive"] != false {
		t.Fatalf("expected interactive=false in agent/init, got %+v", capturedInit)
	}

	sendSSE := <-sseReady

	sess, err := bridge.CreateSession(ctx, "Cam Session")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.ID != "csess_1" {
		t.Fatalf("expected mirrored session id csess_1, got %s", sess.ID)
	}

	imgRaw := []byte{0xff, 0xd8, 0xff, 0xe0}
	runID, err := bridge.StartRun(ctx, sess.ID, "inspect screen", "web", base64.StdEncoding.EncodeToString(imgRaw))
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if runID == "" {
		t.Fatal("expected non-empty runID")
	}

	mu.Lock()
	atts, _ := capturedAgent["attachments"].([]any)
	mu.Unlock()
	if capturedAgent["session_id"] != "csess_1" || capturedAgent["prompt"] != "inspect screen" || len(atts) != 1 {
		t.Fatalf("unexpected agent payload: %+v", capturedAgent)
	}

	// Emit progressive text with <think> and duplicate tool_call/tool_result + permission_request + run_complete.
	sendSSE("message", fmt.Sprintf(`{"id":"m1","session_id":"csess_1","run_id":%q,"role":"assistant","content":"<think>plan</think>Hi"}`, runID))
	sendSSE("message", fmt.Sprintf(`{"id":"m1","session_id":"csess_1","run_id":%q,"role":"assistant","content":"<think>plan</think>Hi there"}`, runID))
	sendSSE("tool_call", fmt.Sprintf(`{"id":"tc1","session_id":"csess_1","run_id":%q,"tool_name":"mcp_pinea_capture_screen","input":{"quality":80}}`, runID))
	sendSSE("tool_call", fmt.Sprintf(`{"id":"tc1","session_id":"csess_1","run_id":%q,"tool_name":"mcp_pinea_capture_screen","input":{"quality":80}}`, runID))
	sendSSE("tool_result", fmt.Sprintf(`{"tool_call_id":"tc1","session_id":"csess_1","run_id":%q,"tool_name":"mcp_pinea_capture_screen","content":"ok"}`, runID))
	sendSSE("tool_result", fmt.Sprintf(`{"tool_call_id":"tc1","session_id":"csess_1","run_id":%q,"tool_name":"mcp_pinea_capture_screen","content":"ok"}`, runID))
	sendSSE("permission_request", `{"id":"perm_9","session_id":"csess_1","tool_name":"bash","description":"run ls","params":{"cmd":"ls"}}`)

	var deltas []string
	var toolStarts, toolEnds int
	var permAskedID string
	deadline := time.After(3 * time.Second)
	for permAskedID == "" || toolEnds == 0 {
		select {
		case ev := <-evCh:
			p, _ := ev.Payload.(map[string]any)
			switch ev.Type {
			case "message.delta":
				deltas = append(deltas, p["delta"].(string))
			case "tool.start":
				toolStarts++
			case "tool.end":
				toolEnds++
			case "permission.asked":
				permAskedID, _ = p["id"].(string)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for translated SSE events (toolStarts=%d toolEnds=%d perm=%q)", toolStarts, toolEnds, permAskedID)
		}
	}

	if strings.Join(deltas, "") != "Hi there" {
		t.Fatalf("unexpected progressive deltas: %v", deltas)
	}
	if toolStarts != 1 || toolEnds != 1 {
		t.Fatalf("expected deduplicated tool events (1/1), got starts=%d ends=%d", toolStarts, toolEnds)
	}
	if permAskedID != "perm_9" {
		t.Fatalf("expected permission id perm_9, got %q", permAskedID)
	}

	ok, err := bridge.ResolvePermission(ctx, "perm_9", true, "approved")
	if err != nil || !ok {
		t.Fatalf("ResolvePermission failed: ok=%v err=%v", ok, err)
	}
	mu.Lock()
	grantAction := capturedGrant["action"]
	grantPerm, _ := capturedGrant["permission"].(map[string]any)
	mu.Unlock()
	if grantAction != "allow" || grantPerm["id"] != "perm_9" || grantPerm["tool_name"] != "bash" {
		t.Fatalf("unexpected permission grant payload: %+v", capturedGrant)
	}

	// Test E-Stop cancels active Crush session runs.
	if err := bridge.SetEStop(ctx, true); err != nil {
		t.Fatalf("SetEStop: %v", err)
	}
	mu.Lock()
	cc, cl := cancelCalled, clearCalled
	mu.Unlock()
	if !cc || !cl {
		t.Fatalf("expected cancel (%v) and prompts/clear (%v) called on E-Stop", cc, cl)
	}

	// Emit run_complete for a fresh run and verify message.done + store persistence.
	_ = bridge.SetEStop(ctx, false)
	runID2, err := bridge.StartRun(ctx, sess.ID, "second", "web", "")
	if err != nil {
		t.Fatalf("StartRun 2: %v", err)
	}
	sendSSE("run_complete", fmt.Sprintf(`{"session_id":"csess_1","run_id":%q,"text":"<think>x</think>All done."}`, runID2))

	var doneText string
	deadline = time.After(3 * time.Second)
	for doneText == "" {
		select {
		case ev := <-evCh:
			if ev.Type == "message.done" {
				p := ev.Payload.(map[string]any)
				doneText, _ = p["text"].(string)
			}
		case <-deadline:
			t.Fatal("timed out waiting for message.done")
		}
	}
	if doneText != "All done." {
		t.Fatalf("expected clean done text, got %q", doneText)
	}

	saved, err := store.GetSession(sess.ID)
	if err != nil || len(saved.Messages) < 3 {
		t.Fatalf("expected mirrored messages in store, got err=%v msgs=%+v", err, saved)
	}

	// Verify Crush v1.1.0 nested pubsub SSE envelopes (no SSE event: header, nested payload.payload).
	sendSSE("", `{"type":"message","payload":{"type":"updated","payload":{"id":"m_v11","role":"assistant","session_id":"csess_1","parts":[{"type":"tool_call","data":{"id":"tc_v11","name":"bash","input":"{\"command\":\"ls\",\"description\":\"list\"}","finished":true}}]}}}`)
	sendSSE("", `{"type":"message","payload":{"type":"created","payload":{"id":"m_v11_tool","role":"tool","session_id":"csess_1","parts":[{"type":"tool_result","data":{"tool_call_id":"tc_v11","name":"bash","content":"main.py","is_error":false}}]}}}`)
	sendSSE("", `{"type":"permission_request","payload":{"type":"created","payload":{"id":"perm_v11","session_id":"csess_1","tool_call_id":"tc_v11_2","tool_name":"bash","description":"Execute command","action":"execute","params":{"command":"rm -f /tmp/x"},"path":"/tmp"}}}`)
	sendSSE("", `{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"csess_1","message_id":"m_v11_done","text":"<think>t</think>Nested ok."}}}`)

	var gotNestedStart, gotNestedEnd, gotNestedPerm, gotNestedDone bool
	deadline = time.After(3 * time.Second)
	for !(gotNestedStart && gotNestedEnd && gotNestedPerm && gotNestedDone) {
		select {
		case ev := <-evCh:
			p, _ := ev.Payload.(map[string]any)
			switch ev.Type {
			case "tool.start":
				if p["tool"] == "bash" {
					gotNestedStart = true
				}
			case "tool.end":
				if p["tool"] == "bash" && p["output"] == "main.py" {
					gotNestedEnd = true
				}
			case "permission.asked":
				if p["id"] == "perm_v11" {
					gotNestedPerm = true
				}
			case "message.done":
				if p["text"] == "Nested ok." {
					gotNestedDone = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for nested v1.1.0 events (start=%v end=%v perm=%v done=%v)", gotNestedStart, gotNestedEnd, gotNestedPerm, gotNestedDone)
		}
	}
	okPerm, err := bridge.ResolvePermission(ctx, "perm_v11", true, "ok")
	if err != nil || !okPerm {
		t.Fatalf("ResolvePermission perm_v11 failed: ok=%v err=%v", okPerm, err)
	}
}

func TestCrushSubprocessStartAndShutdown(t *testing.T) {
	if os.Getenv("PINEA_TEST_CRUSH_HELPER") == "1" {
		host := strings.TrimPrefix(os.Getenv("PINEA_TEST_CRUSH_HOST"), "http://")
		argsLine := os.Getenv("PINEA_TEST_CRUSH_ARGS")
		if !strings.Contains(argsLine, "server --host ") || !strings.Contains(argsLine, "--data-dir ") {
			os.Exit(3)
		}
		if os.Getenv("GOMEMLIMIT") != "48MiB" || os.Getenv("GOGC") != "50" {
			os.Exit(2)
		}
		cfgDir := os.Getenv("CRUSH_GLOBAL_CONFIG")
		if info, err := os.Stat(cfgDir); err != nil || !info.IsDir() {
			os.Exit(4)
		}
		if _, err := os.Stat(filepath.Join(cfgDir, "crush.json")); err != nil {
			os.Exit(5)
		}
		shutCh := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"ws_sub"}`))
		})
		mux.HandleFunc("POST /v1/workspaces/ws_sub/agent/init", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("GET /v1/workspaces/ws_sub/events", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-shutCh:
			}
		})
		mux.HandleFunc("POST /v1/control", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			close(shutCh)
		})
		srv := &http.Server{Addr: host, Handler: mux}
		go func() {
			<-shutCh
			_ = srv.Close()
		}()
		_ = srv.ListenAndServe()
		os.Exit(0)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	portAddr := ln.Addr().String()
	_ = ln.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "crush")
	script := fmt.Sprintf("#!/bin/sh\nexport PINEA_TEST_CRUSH_HELPER=1\nexport PINEA_TEST_CRUSH_HOST=%q\nexport PINEA_TEST_CRUSH_ARGS=\"$*\"\nexec %q -test.run=^TestCrushSubprocessStartAndShutdown$\n", "http://"+portAddr, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	bridge := NewBridge(Config{
		DataDir:      t.TempDir(),
		WorkspaceDir: t.TempDir(),
		CrushHost:    "http://" + portAddr,
		BackendMode:  "crush",
		BinOverride:  wrapper,
	}, store, b)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := bridge.Start(ctx); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	if !bridge.IsReady() {
		t.Fatal("expected bridge ready after Start")
	}
	logPath := filepath.Join(filepath.Dir(bridge.ConfigPath()), "crush.log")
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("expected crush.log to exist: %v", err)
	}
	if err := bridge.Stop(context.Background()); err != nil {
		t.Fatalf("bridge.Stop: %v", err)
	}
	if bridge.IsReady() {
		t.Fatal("expected bridge not ready after Stop")
	}
}

func TestCrushStartStopsStaleOrphanBeforeSpawn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	portAddr := ln.Addr().String()

	staleMux := http.NewServeMux()
	var staleServer *http.Server
	staleShut := make(chan struct{})
	staleMux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	staleMux.HandleFunc("POST /v1/control", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		go func() {
			_ = staleServer.Close()
			close(staleShut)
		}()
	})
	staleServer = &http.Server{Handler: staleMux}
	go func() {
		_ = staleServer.Serve(ln)
	}()
	defer func() {
		_ = staleServer.Close()
	}()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "crush")
	script := fmt.Sprintf("#!/bin/sh\nexport PINEA_TEST_CRUSH_HELPER=1\nexport PINEA_TEST_CRUSH_HOST=%q\nexport PINEA_TEST_CRUSH_ARGS=\"$*\"\nexec %q -test.run=^TestCrushSubprocessStartAndShutdown$\n", "http://"+portAddr, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	bridge := NewBridge(Config{
		DataDir:      t.TempDir(),
		WorkspaceDir: t.TempDir(),
		CrushHost:    "http://" + portAddr,
		BackendMode:  "crush",
		BinOverride:  wrapper,
	}, store, b)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := bridge.Start(ctx); err != nil {
		t.Fatalf("bridge.Start with stale orphan: %v", err)
	}
	defer bridge.Stop(context.Background())

	select {
	case <-staleShut:
	case <-time.After(2 * time.Second):
		t.Fatal("expected stale crush server to be shut down before spawn")
	}
	if !bridge.IsReady() {
		t.Fatal("expected bridge ready after replacing stale crush")
	}
}

func TestCrushSessionPermissionGrantFallbackAndAutoAllow(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	eventBus := bus.New()
	defer eventBus.Close()

	evCh, unsub := eventBus.Subscribe(32)
	defer unsub()

	type grantCall struct {
		Action string
		PermID string
	}
	var mu sync.Mutex
	var grants []grantCall
	grantNotif := make(chan grantCall, 8)
	rejectAllowSession := true
	sseReady := make(chan func(event, data string), 1)

	mockCrush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws_perm"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_perm/agent/init":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws_perm/mcp/states":
			_, _ = w.Write([]byte(`{"pinea":{"name":"pinea","state":"connected","tool_count":4}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws_perm/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			flusher.Flush()
			msgCh := make(chan [2]string, 16)
			sseReady <- func(event, data string) {
				msgCh <- [2]string{event, data}
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case ev := <-msgCh:
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev[0], ev[1])
					flusher.Flush()
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_perm/permissions/grant":
			var body struct {
				Action     string `json:"action"`
				Permission struct {
					ID string `json:"id"`
				} `json:"permission"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			call := grantCall{Action: body.Action, PermID: body.Permission.ID}
			mu.Lock()
			grants = append(grants, call)
			shouldReject := rejectAllowSession && body.Action == "allow_session"
			mu.Unlock()
			grantNotif <- call
			if shouldReject {
				http.Error(w, `{"error":"unsupported action"}`, http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCrush.Close()

	bridge := NewBridge(Config{
		DataDir:      t.TempDir(),
		WorkspaceDir: t.TempDir(),
		CrushHost:    mockCrush.URL,
	}, store, eventBus)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := bridge.Attach(ctx); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer bridge.Stop(context.Background())
	sendSSE := <-sseReady

	// 1. Session-scoped grant where Crush rejects allow_session with 400 -> fallback to allow.
	sendSSE("permission_request", `{"id":"perm_s1","session_id":"cs_1","tool_name":"mcp_pinea_hid_action","description":"click"}`)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "permission.asked" {
				goto asked1
			}
		case <-deadline:
			t.Fatal("timed out waiting for perm_s1 permission.asked")
		}
	}
asked1:
	ok, err := bridge.ResolvePermissionWithScope(ctx, "perm_s1", true, "allow session", "session")
	if err != nil || !ok {
		t.Fatalf("ResolvePermissionWithScope failed: ok=%v err=%v", ok, err)
	}
	mu.Lock()
	gotGrants := append([]grantCall(nil), grants...)
	mu.Unlock()
	if len(gotGrants) != 2 || gotGrants[0] != (grantCall{Action: "allow_session", PermID: "perm_s1"}) || gotGrants[1] != (grantCall{Action: "allow", PermID: "perm_s1"}) {
		t.Fatalf("expected allow_session -> allow fallback, got %+v", gotGrants)
	}

	// Drain permission.resolved.
	select {
	case <-evCh:
	case <-time.After(1 * time.Second):
	}

	// 2. Subsequent permission_request for same tool should auto-grant without emitting permission.asked.
	sendSSE("permission_request", `{"id":"perm_s2","session_id":"cs_1","tool_name":"mcp_pinea_hid_action","description":"type"}`)
	var autoGrant grantCall
	deadline = time.After(2 * time.Second)
	for autoGrant.PermID != "perm_s2" {
		select {
		case g := <-grantNotif:
			autoGrant = g
		case <-deadline:
			t.Fatal("timed out waiting for auto-grant of perm_s2")
		}
	}
	if autoGrant.Action != "allow" {
		t.Fatalf("expected auto-grant action allow, got %+v", autoGrant)
	}
	select {
	case ev := <-evCh:
		if ev.Type == "permission.asked" {
			t.Fatalf("did not expect permission.asked for session-allowed tool, got %+v", ev)
		}
	case <-time.After(100 * time.Millisecond):
	}

	// 3. Session-scoped grant when Crush accepts allow_session directly (200 OK).
	mu.Lock()
	rejectAllowSession = false
	grants = nil
	mu.Unlock()

	sendSSE("permission_request", `{"id":"perm_s3","session_id":"cs_1","tool_name":"bash","description":"ls"}`)
	deadline = time.After(2 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "permission.asked" {
				goto asked3
			}
		case <-deadline:
			t.Fatal("timed out waiting for perm_s3 permission.asked")
		}
	}
asked3:
	ok, err = bridge.ResolvePermissionWithScope(ctx, "perm_s3", true, "allow session", "session")
	if err != nil || !ok {
		t.Fatalf("ResolvePermissionWithScope perm_s3 failed: ok=%v err=%v", ok, err)
	}
	mu.Lock()
	gotGrants3 := append([]grantCall(nil), grants...)
	mu.Unlock()
	if len(gotGrants3) != 1 || gotGrants3[0] != (grantCall{Action: "allow_session", PermID: "perm_s3"}) {
		t.Fatalf("expected single allow_session grant, got %+v", gotGrants3)
	}
}
