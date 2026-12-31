package v2

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func strPtr(s string) *string { return &s }

func TestAccountManagerAndRoles(t *testing.T) {
	dir := t.TempDir()
	am := NewAccountManager(dir)

	_, err := am.UpsertAccount(UpsertAccountOpts{
		AccountID: "acc_coord",
		Name:      "Coord",
		Provider:  "openai",
		Protocol:  "openai_chat",
		Model:     "gpt-4o-mini",
		APIKey:    strPtr("sk-secret-coord-1234"),
		Activate:  true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount coord: %v", err)
	}
	_, err = am.UpsertAccount(UpsertAccountOpts{
		AccountID: "acc_exec",
		Name:      "Exec",
		Provider:  "openrouter",
		Protocol:  "openai_chat",
		Model:     "anthropic/claude-sonnet-4-5",
		APIKey:    strPtr("sk-or-secret-5678"),
	})
	if err != nil {
		t.Fatalf("UpsertAccount exec: %v", err)
	}

	cAcc, ok := am.GetAccount("acc_coord")
	if !ok || len(cAcc.Bindings) == 0 {
		t.Fatalf("missing coord binding")
	}
	eAcc, ok := am.GetAccount("acc_exec")
	if !ok || len(eAcc.Bindings) == 0 {
		t.Fatalf("missing exec binding")
	}

	_, err = am.SetRoleBindings(
		strPtr("acc_coord"), strPtr(cAcc.Bindings[0].BindingID),
		strPtr("acc_exec"), strPtr(eAcc.Bindings[0].BindingID),
	)
	if err != nil {
		t.Fatalf("SetRoleBindings: %v", err)
	}

	rcAcc, rcBind, ok := am.ResolveCoordinatorBinding()
	if !ok || rcAcc.AccountID != "acc_coord" || rcBind.Model != "gpt-4o-mini" {
		t.Fatalf("ResolveCoordinatorBinding unexpected: ok=%v acc=%v bind=%v", ok, rcAcc, rcBind)
	}
	reAcc, reBind, ok := am.ResolveExecutionBinding()
	if !ok || reAcc.AccountID != "acc_exec" || reBind.Provider != "openrouter" {
		t.Fatalf("ResolveExecutionBinding unexpected: ok=%v", ok)
	}

	// Reload from disk verifies persistence & redaction.
	am2 := NewAccountManager(dir)
	redList := am2.ListAccountsRedacted()
	if len(redList) != 2 {
		t.Fatalf("expected 2 accounts after reload, got %d", len(redList))
	}
	rawJSON, _ := json.Marshal(redList)
	if strings.Contains(string(rawJSON), "sk-secret-coord-1234") || strings.Contains(string(rawJSON), "sk-or-secret-5678") {
		t.Fatalf("secret leaked in redacted list: %s", string(rawJSON))
	}

	if got := ComputeOpenCodeSessionID("sess_abc"); !strings.HasPrefix(got, "ses_") || len(got) != 36 {
		t.Fatalf("unexpected ComputeOpenCodeSessionID: %s", got)
	}

	// Switch lock while active run blocks ActivateAccount.
	am2.SetActiveRunsCallback(func() []map[string]any {
		return []map[string]any{{"run_id": "run_1", "state": string(RunExecuting)}}
	})
	if _, err := am2.ActivateAccount("acc_exec"); err == nil {
		t.Fatalf("expected ErrAccountBusy during active run")
	}
}

func TestSessionsAndCompaction(t *testing.T) {
	dir := t.TempDir()
	ss := NewSessionStore(dir, 12, nil, DefaultMemoryBudget())
	entry, err := ss.CreateSession("acc_1", "Demo", "sess_demo")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if entry.SessionID != "sess_demo" {
		t.Fatalf("unexpected session id: %s", entry.SessionID)
	}

	tinyPNG, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=")
	m1, err := ss.AppendMessage("sess_demo", "user", AppendMessageOpts{
		Text:   "hello data:image/png;base64,AAAA",
		Images: []map[string]any{{"data_b64": base64.StdEncoding.EncodeToString(tinyPNG), "mime_type": "image/png"}},
		Source: "web",
	})
	if err != nil {
		t.Fatalf("AppendMessage 1: %v", err)
	}
	if strings.Contains(m1.TextSummary(), "AAAA") {
		t.Fatalf("base64 was not stripped: %s", m1.TextSummary())
	}
	for i := 0; i < 4; i++ {
		if _, err := ss.AppendMessage("sess_demo", "assistant", AppendMessageOpts{Text: "reply"}); err != nil {
			t.Fatalf("AppendMessage %d: %v", i, err)
		}
	}

	updated, err := ss.CompactMessages("sess_demo", "summary text", 2, nil)
	if err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	if updated.CompactionSummary != "summary text" {
		t.Fatalf("missing compaction summary")
	}
	if _, err := ss.CompactMessages("sess_demo", "stale", 2, intPtr(1)); err == nil {
		t.Fatalf("expected CAS error on stale version")
	}
	exported, err := ss.ExportSession("sess_demo", "json", false)
	if err != nil || len(exported) == 0 {
		t.Fatalf("ExportSession failed: %v", err)
	}
}

func intPtr(v int) *int { return &v }

func TestMemorySchedulerARDFAndQueue(t *testing.T) {
	avail := 300
	sched := NewMemoryScheduler(DefaultMemoryBudget(), func() *int { return &avail }, nil)

	promotedCh := make(chan []string, 2)
	sched.SetOnPromoted(func(ids []string) { promotedCh <- ids })

	a1, err := sched.AdmitUserTask("r1", "s1", "coordinator", 48, true)
	if err != nil || !a1.Admitted || a1.Status != "running" {
		t.Fatalf("r1 admission failed: %+v err=%v", a1, err)
	}
	a2, err := sched.AdmitUserTask("r2", "s2", "coordinator", 48, true)
	if err != nil || !a2.Admitted || a2.Status != "running" {
		t.Fatalf("r2 admission failed: %+v err=%v", a2, err)
	}
	a3, err := sched.AdmitUserTask("r3", "s3", "coordinator", 48, true)
	if err != nil || a3.Admitted || a3.Status != "queued" || a3.QueuePosition != 1 {
		t.Fatalf("r3 should be queued: %+v err=%v", a3, err)
	}

	sched.CompleteUserTask("r1", RunCompleted)
	select {
	case ids := <-promotedCh:
		if len(ids) != 1 || ids[0] != "r3" {
			t.Fatalf("unexpected promoted ids: %v", ids)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for r3 promotion")
	}
}

func TestParsePineaToolCommandAndSemanticClassifier(t *testing.T) {
	// Single read-only command
	p1 := ParsePineaToolCommand(`freehand mcp call pinea_device capture_screen '{}'`)
	if p1 == nil || !p1.ReadOnly || p1.RawToolName != "capture_screen" {
		t.Fatalf("expected read-only capture_screen, got %+v", p1)
	}

	// Chained read-only MCP command (`&&` / `;`) stays read_only=true
	p2 := ParsePineaToolCommand(`freehand mcp call pinea_device wait '{"ms":300}' && freehand mcp call pinea_device capture_screen '{}'`)
	if p2 == nil || !p2.ReadOnly || !p2.IsCompound || !strings.Contains(p2.Summary, "→") {
		t.Fatalf("expected read-only compound MCP, got %+v", p2)
	}

	// Chained mutating MCP command parses cleanly as IsCompound=true, ReadOnly=false
	p3 := ParsePineaToolCommand(`freehand mcp call pinea_device hid_action '{"action":"click","x":100,"y":200}'; freehand mcp call pinea_device wait '{"ms":300}'`)
	if p3 == nil || p3.ReadOnly || !p3.IsCompound || p3.RawToolName != "mcp_compound" {
		t.Fatalf("expected mutating compound MCP, got %+v", p3)
	}

	// Unsafe shell construct must return nil so it routes to high-risk shell classifier
	if p4 := ParsePineaToolCommand(`freehand mcp call pinea_device wait '{}' || rm -rf /tmp/x`); p4 != nil {
		t.Fatalf("expected nil for `||` construct, got %+v", p4)
	}

	c1 := ClassifyShellCommand("rm -rf /tmp/foo", false)
	if !strings.Contains(c1.Label, "高危") || c1.RiskLevel != "high" {
		t.Fatalf("unexpected destructive classification: %+v", c1)
	}
	c2 := ClassifyShellCommand("python3 ocr.py", false)
	if !strings.Contains(c2.Label, "Python") {
		t.Fatalf("unexpected python classification: %+v", c2)
	}
	c3 := ClassifyShellCommand("ls -la /tmp", false)
	if !strings.Contains(c3.Label, "只读") {
		t.Fatalf("unexpected readonly classification: %+v", c3)
	}
}

func TestPreBashHookBridgeAndDeadlineExtension(t *testing.T) {
	gate := NewApprovalGate(nil, nil, nil, nil)
	bus := NewEventBus(DefaultMemoryBudget(), "ep_1", nil)
	bridge := NewPreBashHookBridge(gate, bus, t.TempDir(), 5.0, 5.0)
	if _, err := bridge.Start(); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer bridge.Stop()

	bridge.SetActiveContext("run_1", "sess_1", "acc_1", 1, "coordinator", "fh_1")

	// Read-only auto allow
	res := bridge.EvaluateHookRequest(map[string]any{
		"token":   bridge.Token(),
		"session": "fh_1",
		"command": `freehand mcp call pinea_device capture_screen '{}'`,
	})
	if allow, _ := res["allow"].(bool); !allow {
		t.Fatalf("expected read_only auto allow, got %+v", res)
	}

	// Mutating request triggers approval & wait extension
	var permID string
	gotReq := make(chan struct{}, 1)
	bridge.SetOnApprovalRequested(func(m map[string]any) {
		permID, _ = m["permission_id"].(string)
		gotReq <- struct{}{}
	})

	doneCh := make(chan map[string]any, 1)
	go func() {
		doneCh <- bridge.EvaluateHookRequest(map[string]any{
			"token":   bridge.Token(),
			"session": "fh_1",
			"command": `freehand mcp call pinea_device hid_action '{"action":"click","x":500,"y":500}'`,
		})
	}()

	select {
	case <-gotReq:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for approval request")
	}

	time.Sleep(150 * time.Millisecond)
	approved := true
	if _, _, err := gate.ResolveDecision(permID, ResolveDecisionOpts{
		Approved: &approved,
		Scope:    "once",
		Resolved: true,
		Channel:  "web",
	}); err != nil {
		t.Fatalf("ResolveDecision: %v", err)
	}
	bridge.NotifyDecision(permID)

	resp := <-doneCh
	if allow, _ := resp["allow"].(bool); !allow {
		t.Fatalf("expected approval to allow hook, got %+v", resp)
	}
	ext := bridge.DrainWaitExtension("run_1")
	if ext < 100*time.Millisecond {
		t.Fatalf("expected positive wait extension >=100ms, got %v", ext)
	}
}

func TestSkillsAndExternalMCPService(t *testing.T) {
	dir := t.TempDir()
	sm := NewSkillsManager(dir)
	skills := sm.ListSkills(false)
	if len(skills) < 2 {
		t.Fatalf("expected seeded builtin skills >= 2, got %d", len(skills))
	}
	if _, err := sm.UpsertSkill("custom-check", "# Custom Check\nVerify app window", "Verify app"); err != nil {
		t.Fatalf("UpsertSkill: %v", err)
	}
	fhHome := filepath.Join(dir, "fh_home")
	synced, err := sm.SyncToFreehandHome(fhHome)
	if err != nil || len(synced) < 3 {
		t.Fatalf("SyncToFreehandHome failed: synced=%d err=%v", len(synced), err)
	}
	if _, err := os.Stat(filepath.Join(fhHome, "skills", "custom-check", "SKILL.md")); err != nil {
		t.Fatalf("expected synced SKILL.md in FREEHAND_HOME: %v", err)
	}

	// Mock external Streamable HTTP MCP server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "mcp_sess_test")
		switch req["method"] {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"protocolVersion": "2024-11-05"}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "ping_host", "description": "Ping remote host", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	gate := NewApprovalGate(nil, nil, nil, nil)
	ts := NewToolsService(dir, filepath.Join(dir, "ws"), gate, nil)
	if _, err := ts.UpsertServer(map[string]any{"name": "netutils", "url": srv.URL, "enabled": true}, true); err != nil {
		t.Fatalf("UpsertServer: %v", err)
	}
	extTools := ts.ListServerTools("netutils")
	if len(extTools) != 1 || extTools[0].Name != "mcp_netutils_ping_host" {
		t.Fatalf("unexpected external MCP tools: %+v", extTools)
	}
}

type mockACPTransport struct {
	mu      sync.Mutex
	inCh    chan map[string]any
	outCh   chan map[string]any
	closed  bool
	onTurn2 bool
}

func newMockACPTransport() *mockACPTransport {
	return &mockACPTransport{
		inCh:  make(chan map[string]any, 16),
		outCh: make(chan map[string]any, 16),
	}
}

func (m *mockACPTransport) SendMessage(payload map[string]any) error {
	method, _ := payload["method"].(string)
	id := payload["id"]
	switch method {
	case "initialize":
		m.outCh <- map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"promptCapabilities": map[string]any{"image": true}},
			},
		}
	case "session/new", "session/load":
		m.outCh <- map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  map[string]any{"sessionId": "fh_mock_1"},
		}
	case "session/prompt":
		m.mu.Lock()
		turn2 := m.onTurn2
		m.onTurn2 = true
		m.mu.Unlock()
		if !turn2 {
			// Emit streaming chunk then return inline delegation handover.
			m.outCh <- map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "handing over... "},
					},
				},
			}
			m.outCh <- map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"stopReason": "end_turn",
					"delegation": map[string]any{
						"call_id":        "call_del_1",
						"target_backend": "api:openai",
						"task":           "Explain 2+2",
					},
				},
			}
		} else {
			m.outCh <- map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"stopReason": "end_turn",
					"text":       "Summary: 2+2 equals 4.",
				},
			}
		}
	}
	return nil
}

func (m *mockACPTransport) RecvMessage(ctx context.Context) (map[string]any, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case msg, ok := <-m.outCh:
		if !ok {
			return nil, os.ErrClosed
		}
		return msg, nil
	}
}

func (m *mockACPTransport) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.outCh)
	}
	m.mu.Unlock()
	return nil
}

func TestV2ControllerEndToEndDelegationAndAgentValidation(t *testing.T) {
	// Mock OpenAI Chat server for delegated executor LLM call.
	execLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"2+2 equals 4\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer execLLM.Close()

	dir := t.TempDir()
	avail := 512
	ctrl := NewV2Controller(ControllerOptions{
		DataDir:      dir,
		WorkspaceDir: filepath.Join(dir, "ws"),
		MemSampler:   func() *int { return &avail },
	})
	defer ctrl.FreeHand.HookBridge.Stop()

	// Legacy agent_backend != auto must be rejected (422).
	if _, err := ctrl.SetAgentConfig(map[string]any{"agent_backend": "legacy_python"}); err == nil {
		t.Fatalf("expected error rejecting non-auto agent_backend")
	}

	coordAcc, err := ctrl.Accounts.UpsertAccount(UpsertAccountOpts{
		AccountID: "acc_c",
		Provider:  "openai",
		Protocol:  "openai_chat",
		Model:     "gpt-4o-mini",
		APIKey:    strPtr("sk-coord"),
		Activate:  true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount coord: %v", err)
	}
	execAcc, err := ctrl.Accounts.UpsertAccount(UpsertAccountOpts{
		AccountID: "acc_e",
		Provider:  "openai",
		Protocol:  "openai_chat",
		BaseURL:   execLLM.URL + "/v1",
		Model:     "gpt-4.1-mini",
		APIKey:    strPtr("sk-exec"),
	})
	if err != nil {
		t.Fatalf("UpsertAccount exec: %v", err)
	}
	_, _ = ctrl.Accounts.SetRoleBindings(
		strPtr("acc_c"), strPtr(coordAcc.Bindings[0].BindingID),
		strPtr("acc_e"), strPtr(execAcc.Bindings[0].BindingID),
	)

	alwaysPass := func(context.Context, Account, BindingEntry) (bool, string) { return true, "ok" }
	if _, err := ctrl.VerifyBindingApproval(context.Background(), "acc_c", coordAcc.Bindings[0].BindingID, alwaysPass); err != nil {
		t.Fatalf("verify coord: %v", err)
	}
	if _, err := ctrl.VerifyBindingApproval(context.Background(), "acc_e", execAcc.Bindings[0].BindingID, alwaysPass); err != nil {
		t.Fatalf("verify exec: %v", err)
	}

	if _, err := ctrl.Sessions.CreateSession("acc_c", "Test", "sess_e2e"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	ctrl.FreeHand.SetTransportFactory(func([]string, map[string]string, string) (ACPTransport, error) {
		return nil, os.ErrInvalid
	})
	turnCount := 0
	var turnMu sync.Mutex
	ctrl.FreeHand.SetTransportFactory(func([]string, map[string]string, string) (ACPTransport, error) {
		turnMu.Lock()
		turnCount++
		isTurn2 := turnCount >= 2
		turnMu.Unlock()
		mt := newMockACPTransport()
		mt.onTurn2 = isTurn2
		return mt, nil
	})

	runMap, err := ctrl.SubmitMessage(SubmitMessageOpts{
		SessionID: "sess_e2e",
		Text:      "Solve 2+2 using delegated executor",
		AsyncExec: false,
	})
	if err != nil {
		t.Fatalf("SubmitMessage: %v", err)
	}
	if runMap["state"] != string(RunCompleted) {
		t.Fatalf("expected completed run, got state=%v err=%v", runMap["state"], runMap["error_message"])
	}
	if runMap["assistant_content"] != "Summary: 2+2 equals 4." {
		t.Fatalf("unexpected assistant_content: %v", runMap["assistant_content"])
	}

	snap, wm, sub := ctrl.GetStateSnapshot()
	ctrl.Events.Unsubscribe(sub)
	if wm == "" || snap["active_account"] == nil {
		t.Fatalf("unexpected GetStateSnapshot: wm=%s snap=%+v", wm, snap)
	}
}

func TestAutoApproveSafeToggleAndHookGate(t *testing.T) {
	dir := t.TempDir()
	avail := 512
	ctrl := NewV2Controller(ControllerOptions{
		DataDir:      dir,
		WorkspaceDir: filepath.Join(dir, "ws"),
		MemSampler:   func() *int { return &avail },
	})
	defer ctrl.FreeHand.HookBridge.Stop()

	// Default is true
	cfg := ctrl.GetAgentConfig()
	if !cfg.AutoApproveSafe {
		t.Fatalf("expected default AutoApproveSafe=true, got false")
	}
	if !ctrl.Approvals.IsAutoApproveSafe() {
		t.Fatalf("expected gate IsAutoApproveSafe()=true initially")
	}

	// Disable via SetAgentConfig and verify persistence + gate + pre-bash hook
	updated, err := ctrl.SetAgentConfig(map[string]any{
		"auto_approve_safe":   false,
		"system_instructions": "Be concise",
	})
	if err != nil {
		t.Fatalf("SetAgentConfig: %v", err)
	}
	if updated.AutoApproveSafe {
		t.Fatalf("expected updated AutoApproveSafe=false")
	}
	if updated.SystemPrompt != "Be concise" {
		t.Fatalf("expected system_instructions alias to update SystemPrompt, got %q", updated.SystemPrompt)
	}
	if ctrl.Approvals.IsAutoApproveSafe() {
		t.Fatalf("expected gate IsAutoApproveSafe()=false after SetAgentConfig")
	}

	// Re-open controller from same DataDir to verify persisted agent.json
	ctrl2 := NewV2Controller(ControllerOptions{
		DataDir:      dir,
		WorkspaceDir: filepath.Join(dir, "ws"),
		MemSampler:   func() *int { return &avail },
	})
	defer ctrl2.FreeHand.HookBridge.Stop()
	if ctrl2.GetAgentConfig().AutoApproveSafe || ctrl2.Approvals.IsAutoApproveSafe() {
		t.Fatalf("expected persisted AutoApproveSafe=false after reload")
	}

	// Test pre-bash hook requires approval for read-only command when auto_approve_safe=false
	bridge := ctrl2.FreeHand.HookBridge
	bridge.SetActiveContext("run_ro", "sess_ro", "acc_ro", 1, "coordinator", "fh_ro")
	var permID string
	gotReq := make(chan struct{}, 1)
	bridge.SetOnApprovalRequested(func(m map[string]any) {
		permID, _ = m["permission_id"].(string)
		gotReq <- struct{}{}
	})
	doneCh := make(chan map[string]any, 1)
	go func() {
		doneCh <- bridge.EvaluateHookRequest(map[string]any{
			"token":   bridge.Token(),
			"session": "fh_ro",
			"command": `freehand mcp call pinea_device capture_screen '{}'`,
		})
	}()
	select {
	case <-gotReq:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected approval request for read-only call when auto_approve_safe=false")
	}
	approved := true
	if _, _, err := ctrl2.Approvals.ResolveDecision(permID, ResolveDecisionOpts{
		Approved: &approved,
		Scope:    "once",
		Resolved: true,
		Channel:  "web",
	}); err != nil {
		t.Fatalf("ResolveDecision: %v", err)
	}
	bridge.NotifyDecision(permID)
	res := <-doneCh
	if allow, _ := res["allow"].(bool); !allow {
		t.Fatalf("expected allow after approval, got %+v", res)
	}
	if ro, _ := res["read_only_auto"].(bool); ro {
		t.Fatalf("did not expect read_only_auto=true when auto_approve_safe=false")
	}

	// Re-enable and verify immediate read-only auto-allow
	if _, err := ctrl2.SetAgentConfig(map[string]any{"auto_approve_safe": true}); err != nil {
		t.Fatalf("SetAgentConfig enable: %v", err)
	}
	res2 := bridge.EvaluateHookRequest(map[string]any{
		"token":   bridge.Token(),
		"session": "fh_ro",
		"command": `freehand mcp call pinea_device capture_screen '{}'`,
	})
	if allow, _ := res2["allow"].(bool); !allow {
		t.Fatalf("expected auto allow when auto_approve_safe=true, got %+v", res2)
	}
	if ro, _ := res2["read_only_auto"].(bool); !ro {
		t.Fatalf("expected read_only_auto=true, got %+v", res2)
	}
}

func TestParseStructuredToolCallAndWrappedBash(t *testing.T) {
	// Skill tools
	ls := ParseStructuredToolCall("skill", "", "list_skills", nil)
	if ls == nil || !ls.ReadOnly || ls.Label != "查看技能" || ls.Summary != "查看可用技能列表" {
		t.Fatalf("unexpected list_skills parse: %+v", ls)
	}
	us := ParseStructuredToolCall("skill", "", "use_skill", map[string]any{"name": "pinea-kvm-desktop"})
	if us == nil || !us.ReadOnly || us.Label != "加载技能" || us.Summary != "加载技能: pinea-kvm-desktop" {
		t.Fatalf("unexpected use_skill parse: %+v", us)
	}

	// Device MCP tools
	del := ParseStructuredToolCall("mcp", "pinea_device", "delegate_task", map[string]any{"target_backend": "api:openai", "task": "Write tests"})
	if del == nil || del.ReadOnly || del.Label != "委派执行" {
		t.Fatalf("unexpected delegate_task parse: %+v", del)
	}
	estop := ParseStructuredToolCall("mcp", "pinea_device", "estop", nil)
	if estop == nil || estop.ReadOnly || estop.Label != "紧急急停" {
		t.Fatalf("unexpected estop parse: %+v", estop)
	}
	rel := ParseStructuredToolCall("mcp", "pinea_device", "hid_release", nil)
	if rel == nil || rel.Label != "释放按键" {
		t.Fatalf("unexpected hid_release parse: %+v", rel)
	}
	vi := ParseStructuredToolCall("mcp", "pinea_device", "voice_interrupt", nil)
	if vi == nil || vi.Label != "打断播报" {
		t.Fatalf("unexpected voice_interrupt parse: %+v", vi)
	}
	svs := ParseStructuredToolCall("mcp", "pinea_device", "switch_video_source", map[string]any{"source": "gud"})
	if svs == nil || svs.Label != "切换视频源" {
		t.Fatalf("unexpected switch_video_source parse: %+v", svs)
	}
	shb := ParseStructuredToolCall("mcp", "pinea_device", "switch_hid_backend", map[string]any{"backend": "bt_hid"})
	if shb == nil || shb.Label != "切换键鼠后端" {
		t.Fatalf("unexpected switch_hid_backend parse: %+v", shb)
	}

	// hid_action extra variants
	rc := ParseStructuredToolCall("mcp", "pinea_device", "hid_action", map[string]any{"action": "right_click", "x": 100, "y": 200})
	if rc == nil || rc.Label != "右键点击" {
		t.Fatalf("unexpected right_click parse: %+v", rc)
	}
	mc := ParseStructuredToolCall("mcp", "pinea_device", "hid_action", map[string]any{"action": "middle_click", "x": 10, "y": 20})
	if mc == nil || mc.Label != "中键点击" {
		t.Fatalf("unexpected middle_click parse: %+v", mc)
	}
	kp := ParseStructuredToolCall("mcp", "pinea_device", "hid_action", map[string]any{"action": "key_press", "key": "enter"})
	if kp == nil || kp.Label != "按键" || !strings.Contains(kp.Summary, "回车") {
		t.Fatalf("unexpected key_press parse: %+v", kp)
	}
	hw := ParseStructuredToolCall("mcp", "pinea_device", "hid_action", map[string]any{"action": "wait", "ms": 450})
	if hw == nil || hw.Label != "等待" || !strings.Contains(hw.Summary, "450") {
		t.Fatalf("unexpected hid_action wait parse: %+v", hw)
	}

	// External MCP (both explicit server and mcp__server__tool form)
	ext := ParseStructuredToolCall("mcp", "netutils", "ping_host", map[string]any{"host": "1.1.1.1"})
	if ext == nil || ext.ReadOnly || ext.DisplayTool != "netutils.ping_host" {
		t.Fatalf("unexpected external mcp parse: %+v", ext)
	}
	extPrefixed := ParseStructuredToolCall("mcp", "", "mcp__netutils__ping_host", map[string]any{"host": "1.1.1.1"})
	if extPrefixed == nil || extPrefixed.DisplayTool != "netutils.ping_host" {
		t.Fatalf("unexpected prefixed external mcp parse: %+v", extPrefixed)
	}

	// Wrapped freehand mcp call parsing
	wrappedOK := []string{
		`cd /workspace && freehand mcp call pinea_device capture_screen '{}'`,
		`FOO=1 BAR="hello world" freehand mcp call pinea_device get_status '{}' 2>&1`,
		`cd /tmp && ENV_A=x freehand mcp call pinea_device capture_screen '{}' 2>/dev/null | head -n 5`,
		`freehand mcp call pinea_device get_status '{}' | jq -r '.hid_ready'`,
		`freehand mcp call pinea_device get_status '{}' | tail -n 10 | cat`,
		`freehand mcp call pinea_device hid_action '{"action":"type","text":"a|b>c"}' 2>&1`,
	}
	for _, cmd := range wrappedOK {
		if p := ParsePineaToolCommand(cmd); p == nil {
			t.Fatalf("expected wrapped command to parse cleanly: %s", cmd)
		}
	}

	// Unsafe shell injections must be rejected (nil)
	unsafeCmds := []string{
		`freehand mcp call pinea_device wait '{}' | rm -rf /`,
		`freehand mcp call pinea_device wait '{}' | head -n 5; rm -rf /`,
		`freehand mcp call pinea_device wait '{}' >/tmp/pwned`,
		`freehand mcp call pinea_device wait '{}' 2>&1 >/tmp/pwned`,
		`cd $(whoami) && freehand mcp call pinea_device capture_screen '{}'`,
		`VAR=$(id) freehand mcp call pinea_device capture_screen '{}'`,
		`freehand mcp call pinea_device wait '{}' | cat /etc/shadow`,
		`freehand mcp call pinea_device wait '{}' | jq -f /tmp/evil.jq`,
		`cd /tmp && rm -rf / && freehand mcp call pinea_device capture_screen '{}'`,
	}
	for _, cmd := range unsafeCmds {
		if p := ParsePineaToolCommand(cmd); p != nil {
			t.Fatalf("expected unsafe command to return nil, got %+v for: %s", p, cmd)
		}
	}
}

func TestClassifyShellCommandCategoriesAndSafety(t *testing.T) {
	cases := []struct {
		cmd      string
		label    string
		risk     string
		readOnly bool
		compound bool
	}{
		{`cat /data/skills/pinea-kvm-desktop/SKILL.md`, "读取技能文档", "low", true, false},
		{`head -n 40 ~/.pinea/skills/custom/SKILL.md`, "读取技能文档", "low", true, false},
		{`sleep 2`, "等待", "low", true, false},
		{`ls -la /tmp | grep foo | wc -l`, "只读查询", "low", true, false},
		{`grep "foo|bar" /tmp/test.log`, "只读查询", "low", true, false},
		{`journalctl -n 50 --no-pager`, "查看系统日志", "low", true, false},
		{`systemctl status ssh`, "查看系统日志", "low", true, false},
		{`git status`, "Git 只读查询", "low", true, false},
		{`git log -n 5`, "Git 只读查询", "low", true, false},
		{`git branch`, "Git 只读查询", "low", true, false},
		{`git branch -D old-branch`, "Git 操作", "medium", false, false},
		{`git commit -m "wip"`, "Git 操作", "medium", false, false},
		{`curl -s https://example.com`, "网络请求", "medium", false, false},
		{`jq '.a' data.json`, "文本处理", "medium", false, false},
		{`mkdir -p /tmp/demo`, "文件写入/复制", "medium", false, false},
		{`systemctl restart nginx`, "系统服务控制 [高危]", "high", false, false},
		{`find /tmp -delete`, "Shell 命令", "high", false, false},
		// Safety checks: redirects, command substitution, mutating pipes must NOT be ReadOnly
		{`cat /tmp/a > /tmp/b`, "", "high", false, true},
		{`ls $(id)`, "", "high", false, true},
		{`cat /tmp/a | tee /tmp/b`, "文件写入/复制", "medium", false, true},
		{`ls -la && rm -rf /tmp/x`, "修改或删除文件 [高危]", "high", false, true},
	}

	for _, tc := range cases {
		got := ClassifyShellCommand(tc.cmd, containsCompoundBashToken(tc.cmd))
		if got.ReadOnly != tc.readOnly {
			t.Fatalf("cmd=%q ReadOnly=%v want=%v (got=%+v)", tc.cmd, got.ReadOnly, tc.readOnly, got)
		}
		if got.RiskLevel != tc.risk {
			t.Fatalf("cmd=%q RiskLevel=%q want=%q (got=%+v)", tc.cmd, got.RiskLevel, tc.risk, got)
		}
		if got.IsCompound != tc.compound {
			t.Fatalf("cmd=%q IsCompound=%v want=%v (got=%+v)", tc.cmd, got.IsCompound, tc.compound, got)
		}
		if tc.label != "" && got.Label != tc.label {
			t.Fatalf("cmd=%q Label=%q want=%q (got=%+v)", tc.cmd, got.Label, tc.label, got)
		}
	}
}

func TestStructuredPreAndPostToolHookBridge(t *testing.T) {
	gate := NewApprovalGate(nil, nil, nil, nil)
	bus := NewEventBus(DefaultMemoryBudget(), "ep_struct", nil)
	bridge := NewPreBashHookBridge(gate, bus, t.TempDir(), 5.0, 5.0)
	if _, err := bridge.Start(); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer bridge.Stop()

	sub := bus.Subscribe("")
	defer bus.Unsubscribe(sub)

	bridge.SetActiveContext("run_s", "sess_s", "acc_s", 1, "coordinator", "fh_s")

	sendOverBridge := func(req map[string]any) map[string]any {
		t.Helper()
		env := bridge.HookEnv()
		var conn net.Conn
		var err error
		if sock := env["PINEA_HOOK_SOCK"]; sock != "" {
			conn, err = net.Dial("unix", sock)
		} else {
			conn, err = net.Dial("tcp", env["PINEA_HOOK_ADDR"])
		}
		if err != nil {
			t.Fatalf("dial hook bridge: %v", err)
		}
		defer conn.Close()
		b, _ := json.Marshal(req)
		b = append(b, '\n')
		if _, err := conn.Write(b); err != nil {
			t.Fatalf("write hook bridge: %v", err)
		}
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			t.Fatalf("read hook bridge: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(line, &out); err != nil {
			t.Fatalf("decode hook bridge resp: %v", err)
		}
		return out
	}

	// 1. Structured pre_tool without command -> synthesizes command key and auto-approves read-only MCP
	preResp := sendOverBridge(map[string]any{
		"event":     "pre_tool",
		"token":     bridge.Token(),
		"session":   "fh_s",
		"tool_kind": "mcp",
		"server":    "pinea_device",
		"tool":      "capture_screen",
		"arguments": map[string]any{},
	})
	if allow, _ := preResp["allow"].(bool); !allow {
		t.Fatalf("expected structured capture_screen auto-allow, got %+v", preResp)
	}

	// Matching post_tool over socket without command matches inflightCalls entry
	postResp := sendOverBridge(map[string]any{
		"event":          "post_tool",
		"token":          bridge.Token(),
		"session":        "fh_s",
		"tool_kind":      "mcp",
		"server":         "pinea_device",
		"tool":           "capture_screen",
		"exit_code":      0,
		"output_preview": "Captured 1280x800",
	})
	if ok, _ := postResp["ok"].(bool); !ok {
		t.Fatalf("expected post_tool ok=true, got %+v", postResp)
	}

	// 2. Structured skill pre_tool (use_skill) auto-approves
	skillPre := bridge.EvaluateHookRequest(map[string]any{
		"event":     "pre_tool",
		"token":     bridge.Token(),
		"session":   "fh_s",
		"tool_kind": "skill",
		"tool":      "use_skill",
		"arguments": map[string]any{"name": "pinea-kvm-desktop"},
	})
	if allow, _ := skillPre["allow"].(bool); !allow {
		t.Fatalf("expected use_skill auto-allow, got %+v", skillPre)
	}

	// 3. Cache miss post_tool over socket falls back to ParseStructuredToolCall
	missResp := sendOverBridge(map[string]any{
		"event":          "post_tool",
		"token":          bridge.Token(),
		"session":        "fh_s",
		"tool_kind":      "skill",
		"tool":           "list_skills",
		"arguments":      map[string]any{},
		"exit_code":      0,
		"output_preview": "listed 2 skills",
	})
	if ok, _ := missResp["ok"].(bool); !ok {
		t.Fatalf("expected cache-miss post_tool ok=true, got %+v", missResp)
	}

	// 4. Read-only shell pipeline auto-approves cleanly via ClassifyShellCommand
	shResp := bridge.EvaluateHookRequest(map[string]any{
		"event":     "pre_tool",
		"token":     bridge.Token(),
		"session":   "fh_s",
		"tool_kind": "bash",
		"command":   "ls -la /tmp | grep foo",
	})
	if allow, _ := shResp["allow"].(bool); !allow {
		t.Fatalf("expected read-only shell pipeline auto-allow, got %+v", shResp)
	}

	// Drain events and verify tool.start / tool.end payloads
	events := sub.Drain()
	if len(events) < 5 {
		t.Fatalf("expected at least 5 tool events, got %d", len(events))
	}
	foundCaptureEndWithSameCallID := false
	var captureStartCallID string
	foundCacheMissSkillEnd := false
	for _, ev := range events {
		if ev.EventType == "tool.start" && ev.Data["tool_name"] == "capture_screen" && ev.CallID != nil {
			captureStartCallID = *ev.CallID
		}
		if ev.EventType == "tool.end" && ev.Data["tool_name"] == "capture_screen" && ev.CallID != nil && *ev.CallID == captureStartCallID {
			foundCaptureEndWithSameCallID = true
		}
		if ev.EventType == "tool.end" && ev.Data["tool_name"] == "list_skills" && ev.Data["label"] == "查看技能" {
			foundCacheMissSkillEnd = true
		}
	}
	if !foundCaptureEndWithSameCallID {
		t.Fatalf("expected capture_screen tool.end to share CallID %q with tool.start, events=%+v", captureStartCallID, events)
	}
	if !foundCacheMissSkillEnd {
		t.Fatalf("expected tool.end fallback for list_skills, events=%+v", events)
	}
}

func TestInstructionsAndSkillsMigration(t *testing.T) {
	dir := t.TempDir()
	// Pre-populate legacy builtin SKILL.md and a custom skill containing legacy text.
	legacyBuiltinDir := filepath.Join(dir, "skills", "pinea-kvm-desktop")
	if err := os.MkdirAll(legacyBuiltinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyBuiltinDir, "SKILL.md"), []byte("# Legacy\nUse freehand mcp call pinea_device capture_screen '{}'"), 0o644); err != nil {
		t.Fatal(err)
	}
	customDir := filepath.Join(dir, "skills", "my-custom")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customText := "---\nname: my-custom\ndescription: custom\n---\nKeep freehand mcp call pinea_device untouched\n"
	if err := os.WriteFile(filepath.Join(customDir, "SKILL.md"), []byte(customText), 0o644); err != nil {
		t.Fatal(err)
	}

	sm := NewSkillsManager(dir)
	migrated, err := sm.GetSkill("pinea-kvm-desktop")
	if err != nil || migrated == nil {
		t.Fatalf("GetSkill builtin failed: %v", err)
	}
	migratedContent := migrated["content"].(string)
	if strings.Contains(migratedContent, "freehand mcp call pinea_device") || !strings.Contains(migratedContent, "capture_screen({})") {
		t.Fatalf("builtin skill was not migrated cleanly: %s", migratedContent)
	}
	custom, err := sm.GetSkill("my-custom")
	if err != nil || custom == nil || custom["content"].(string) != customText {
		t.Fatalf("custom skill should NOT be modified: %+v err=%v", custom, err)
	}
	summary := sm.BuildPreloadSummary("")
	if !strings.Contains(summary, `use_skill({"name":`) || !strings.Contains(summary, "pinea-kvm-desktop") {
		t.Fatalf("unexpected BuildPreloadSummary: %s", summary)
	}

	// Verify BuiltinKVMInstructions, BuildPreloadedToolsBlock, GetPreloadedCounts
	avail := 512
	ctrl := NewV2Controller(ControllerOptions{
		DataDir:      dir,
		WorkspaceDir: filepath.Join(dir, "ws"),
		MemSampler:   func() *int { return &avail },
	})
	defer ctrl.FreeHand.HookBridge.Stop()

	if strings.Contains(BuiltinKVMInstructions, "freehand mcp call") {
		t.Fatalf("BuiltinKVMInstructions still references freehand mcp call")
	}
	block := ctrl.BuildPreloadedToolsBlock()
	if strings.Contains(block, "freehand mcp call") || strings.Contains(block, "freehand mcp tools") {
		t.Fatalf("BuildPreloadedToolsBlock still references freehand mcp: %s", block)
	}
	for _, want := range []string{"capture_screen({})", "hid_action(", `use_skill({"name":`, "mcp__<server>__<tool>"} {
		if !strings.Contains(block, want) {
			t.Fatalf("BuildPreloadedToolsBlock missing %q: %s", want, block)
		}
	}
	if _, err := ctrl.SetAgentConfig(map[string]any{"disabled_tools": []string{"speak", "nonexistent_tool"}}); err != nil {
		t.Fatalf("SetAgentConfig: %v", err)
	}
	counts := ctrl.GetPreloadedCounts()
	if counts["device_tools"] != len(DeviceMCPTools)-1 {
		t.Fatalf("expected device_tools=%d, got %d", len(DeviceMCPTools)-1, counts["device_tools"])
	}
}

type maxTurnsEmptyACPTransport struct {
	outCh  chan map[string]any
	mu     sync.Mutex
	closed bool
}

func (m *maxTurnsEmptyACPTransport) SendMessage(payload map[string]any) error {
	method, _ := payload["method"].(string)
	id := payload["id"]
	switch method {
	case "initialize":
		m.outCh <- map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"promptCapabilities": map[string]any{"image": true}},
			},
		}
	case "session/new", "session/load":
		m.outCh <- map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "fh_max"}}
	case "session/prompt":
		m.outCh <- map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  map[string]any{"stopReason": "max_turns", "text": ""},
		}
	}
	return nil
}

func (m *maxTurnsEmptyACPTransport) RecvMessage(ctx context.Context) (map[string]any, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case msg, ok := <-m.outCh:
		if !ok {
			return nil, os.ErrClosed
		}
		return msg, nil
	}
}

func (m *maxTurnsEmptyACPTransport) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.outCh)
	}
	m.mu.Unlock()
	return nil
}

func TestExecuteRunMaxTurnsEmptyFallback(t *testing.T) {
	dir := t.TempDir()
	avail := 512
	ctrl := NewV2Controller(ControllerOptions{
		DataDir:      dir,
		WorkspaceDir: filepath.Join(dir, "ws"),
		MemSampler:   func() *int { return &avail },
	})
	defer ctrl.FreeHand.HookBridge.Stop()

	acc, err := ctrl.Accounts.UpsertAccount(UpsertAccountOpts{
		AccountID: "acc_m",
		Provider:  "openai",
		Protocol:  "openai_chat",
		Model:     "gpt-4o-mini",
		APIKey:    strPtr("sk-max"),
		Activate:  true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	alwaysPass := func(context.Context, Account, BindingEntry) (bool, string) { return true, "ok" }
	if _, err := ctrl.VerifyBindingApproval(context.Background(), "acc_m", acc.Bindings[0].BindingID, alwaysPass); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if _, err := ctrl.Sessions.CreateSession("acc_m", "MaxTurns", "sess_max"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	ctrl.FreeHand.SetTransportFactory(func([]string, map[string]string, string) (ACPTransport, error) {
		return &maxTurnsEmptyACPTransport{outCh: make(chan map[string]any, 8)}, nil
	})

	runMap, err := ctrl.SubmitMessage(SubmitMessageOpts{
		SessionID: "sess_max",
		Text:      "Do something multi-step",
		AsyncExec: false,
	})
	if err != nil {
		t.Fatalf("SubmitMessage: %v", err)
	}
	if runMap["state"] != string(RunCompleted) {
		t.Fatalf("expected completed state, got %+v", runMap)
	}
	reply, _ := runMap["assistant_content"].(string)
	if !strings.Contains(reply, "已达到单轮最大执行步数") {
		t.Fatalf("expected max_turns Chinese fallback message, got %q", reply)
	}
}

func TestHumanizeInputEventsAndSafePythonAndMaxTurnsZero(t *testing.T) {
	// 1. Sequence formatting decodes percent-encoded Chinese text & prettifies hotkeys without 12-rune cutoff.
	seq := ParseStructuredToolCall("mcp", "pinea_device", "hid_action", map[string]any{
		"action": "sequence",
		"actions": []any{
			map[string]any{"action": "hotkey", "keys": []any{"ctrl", "l"}},
			map[string]any{"action": "wait", "ms": 300},
			map[string]any{"action": "type", "text": "https://cn.bing.com/search?q=%E8%80%81%E5%B9%B4%E4%BA%BA%E7%9A%84%E7%94%9F%E6%B4%BB%E6%96%B9%E5%BC%8F"},
			map[string]any{"action": "hotkey", "keys": []any{"enter"}},
		},
	})
	if seq == nil || !strings.Contains(seq.Summary, "Ctrl+L") || !strings.Contains(seq.Summary, "老年人的生活方式") || !strings.Contains(seq.Summary, "回车") {
		t.Fatalf("expected decoded readable sequence summary, got %+v", seq)
	}

	// 2. Single HID type decodes percent-encoded UTF-8.
	tp := ParseStructuredToolCall("mcp", "pinea_device", "hid_action", map[string]any{
		"action": "type",
		"text":   "https://www.baidu.com/s?wd=%E8%80%81%E5%B9%B4%E4%BA%BA%E7%9A%84%E7%94%9F%E6%B4%BB%E6%96%B9%E5%BC%8F",
	})
	if tp == nil || !strings.Contains(tp.Summary, "老年人的生活方式") {
		t.Fatalf("expected decoded readable type summary, got %+v", tp)
	}

	// 3. Safe read-only python3 -c text/URL encoder is parsed to readable Chinese; dangerous python remains high-risk.
	safePy := ClassifyShellCommand(`python3 -c "import urllib.parse;print(urllib.parse.quote('老年人的生活方式'))"`, false)
	if !safePy.ReadOnly || safePy.RiskLevel != "low" || safePy.Label != "文本编码 (只读)" || !strings.Contains(safePy.Summary, "老年人的生活方式") {
		t.Fatalf("expected safe python URL encoder parsed as read-only Chinese, got %+v", safePy)
	}
	dangerPy := ClassifyShellCommand(`python3 -c "import os; os.system('rm -rf /tmp/x')"`, false)
	if dangerPy.ReadOnly || dangerPy.RiskLevel != "high" {
		t.Fatalf("expected dangerous python command blocked as high risk, got %+v", dangerPy)
	}

	// 4. Builtin skill auto-upgrade + BuildFreeHandEnv writes max_turns: 0.
	dir := t.TempDir()
	skillFile := filepath.Join(dir, "skills", "pinea-kvm-desktop", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillFile), 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := os.WriteFile(skillFile, []byte("# Old\ntype a percent-encoded search URL\n"), 0o644); err != nil {
		t.Fatalf("write legacy skill: %v", err)
	}
	ctrl := NewV2Controller(ControllerOptions{DataDir: dir, WorkspaceDir: filepath.Join(dir, "ws")})
	defer ctrl.FreeHand.HookBridge.Stop()
	upgraded, err := os.ReadFile(skillFile)
	if err != nil || !strings.Contains(string(upgraded), "NEVER call `bash` or `python3` just to URL-encode text") {
		t.Fatalf("expected legacy builtin SKILL.md upgraded automatically, got %q err=%v", string(upgraded), err)
	}
	if cfg := ctrl.GetAgentConfig(); cfg.MaxIterations != 0 || cfg.MaxElapsedMS != 900000 {
		t.Fatalf("unexpected default AgentRuntimeConfig: %+v", cfg)
	}
	acc, err := ctrl.Accounts.UpsertAccount(UpsertAccountOpts{
		AccountID: "acc_u",
		Provider:  "openai",
		Protocol:  "openai_chat",
		Model:     "gpt-4o-mini",
		APIKey:    strPtr("sk-u"),
		Activate:  true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	art, err := ctrl.FreeHand.EnsureVerifiedHooks(ctrl.wsDir, false)
	if err != nil {
		t.Fatalf("EnsureVerifiedHooks: %v", err)
	}
	env, err := ctrl.FreeHand.BuildFreeHandEnv("acc_u", acc.Bindings[0].BindingID, 1, art, "low")
	if err != nil {
		t.Fatalf("BuildFreeHandEnv: %v", err)
	}
	cfgRaw, err := os.ReadFile(env["FREEHAND_CONFIG"])
	if err != nil || !strings.Contains(string(cfgRaw), `"max_turns": 0`) {
		t.Fatalf("expected max_turns: 0 in generated freehand config.json, got %s err=%v", string(cfgRaw), err)
	}
}
