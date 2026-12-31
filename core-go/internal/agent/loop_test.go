package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
	"pinea-core/internal/tools"
)

type stubLLM struct {
	fn func(ctx context.Context, req llm.ChatRequest, onDelta func(string)) (*llm.ChatResponse, error)
}

func (s *stubLLM) StreamChat(ctx context.Context, req llm.ChatRequest, onDelta func(string)) (*llm.ChatResponse, error) {
	return s.fn(ctx, req, onDelta)
}

type fakeHighRiskTool struct {
	executed atomic.Bool
}

func (f *fakeHighRiskTool) Name() string        { return "danger_op" }
func (f *fakeHighRiskTool) Description() string { return "A high-risk test tool" }
func (f *fakeHighRiskTool) HighRisk() bool      { return true }
func (f *fakeHighRiskTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (f *fakeHighRiskTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	f.executed.Store(true)
	return "executed-ok", nil
}

func TestAgentPermissionApprovalAndToolFlow(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.CreateSession("perm-test")
	if err != nil {
		t.Fatal(err)
	}

	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(64)
	defer cancelSub()

	reg := tools.NewRegistry()
	danger := &fakeHighRiskTool{}
	reg.Register(danger)

	var callNum atomic.Int32
	client := &stubLLM{
		fn: func(_ context.Context, _ llm.ChatRequest, onDelta func(string)) (*llm.ChatResponse, error) {
			if callNum.Add(1) == 1 {
				return &llm.ChatResponse{
					ToolCalls: []session.ToolCall{
						{
							ID:   "tc_1",
							Type: "function",
							Function: session.ToolFunctionCall{
								Name:      "danger_op",
								Arguments: `{"target":"test"}`,
							},
						},
					},
				}, nil
			}
			onDelta("All ")
			onDelta("done")
			return &llm.ChatResponse{Content: "All done"}, nil
		},
	}

	loop := NewLoop(Options{
		Model:             "test-model",
		MaxIterations:     5,
		ConfirmHighRisk:   true,
		PermissionTimeout: 5 * time.Second,
	}, client, reg, store, b)

	if _, err := loop.StartRun(sess.ID, "run danger", "cli", ""); err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	var sawPermAsked, sawPermResolved, sawToolStart, sawToolEnd, sawDone bool
	deadline := time.After(3 * time.Second)
	for !sawDone {
		select {
		case ev := <-evCh:
			payload, _ := ev.Payload.(map[string]any)
			switch ev.Type {
			case "permission.asked":
				sawPermAsked = true
				permID, _ := payload["id"].(string)
				if !loop.ResolvePermission(permID, true, "approved by test") {
					t.Fatalf("ResolvePermission failed for %s", permID)
				}
			case "permission.resolved":
				sawPermResolved = true
			case "tool.start":
				sawToolStart = true
			case "tool.end":
				sawToolEnd = true
			case "message.done":
				sawDone = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for agent events")
		}
	}

	if !sawPermAsked || !sawPermResolved || !sawToolStart || !sawToolEnd || !danger.executed.Load() {
		t.Fatalf("missing expected lifecycle flags: asked=%v resolved=%v start=%v end=%v exec=%v",
			sawPermAsked, sawPermResolved, sawToolStart, sawToolEnd, danger.executed.Load())
	}
}

func TestAgentEStopCancelsActiveRun(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.CreateSession("estop-test")
	if err != nil {
		t.Fatal(err)
	}

	b := bus.New()
	defer b.Close()
	evCh, cancelSub := b.Subscribe(64)
	defer cancelSub()

	started := make(chan struct{})
	client := &stubLLM{
		fn: func(ctx context.Context, _ llm.ChatRequest, _ func(string)) (*llm.ChatResponse, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	loop := NewLoop(Options{Model: "m", MaxIterations: 3}, client, tools.NewRegistry(), store, b)
	if _, err := loop.StartRun(sess.ID, "hang", "web", ""); err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	<-started
	loop.SetEStop(true, "emergency button")

	var sawEStop, sawDone bool
	deadline := time.After(2 * time.Second)
	for !(sawEStop && sawDone) {
		select {
		case ev := <-evCh:
			if ev.Type == "estop.triggered" {
				sawEStop = true
			}
			if ev.Type == "message.done" {
				sawDone = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for estop cancellation (estop=%v done=%v)", sawEStop, sawDone)
		}
	}
	if !loop.IsEStop() {
		t.Fatalf("expected IsEStop() == true")
	}
}

func TestLoopHotSwitchSnapshotsPerRun(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	sess1, err := store.CreateSession("run-a")
	if err != nil {
		t.Fatal(err)
	}
	sess2, err := store.CreateSession("run-b")
	if err != nil {
		t.Fatal(err)
	}

	b := bus.New()
	defer b.Close()
	evCh, cancelSub := b.Subscribe(64)
	defer cancelSub()

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstCalls atomic.Int32
	initialClient := &stubLLM{
		fn: func(_ context.Context, req llm.ChatRequest, _ func(string)) (*llm.ChatResponse, error) {
			if req.Model != "initial-model" {
				return nil, fmt.Errorf("expected initial-model, got %s", req.Model)
			}
			if firstCalls.Add(1) == 1 {
				close(firstStarted)
				<-releaseFirst
				return &llm.ChatResponse{
					ToolCalls: []session.ToolCall{
						{
							ID:       "tc_1",
							Type:     "function",
							Function: session.ToolFunctionCall{Name: "danger_op", Arguments: `{}`},
						},
					},
				}, nil
			}
			return &llm.ChatResponse{Content: "done-from-initial"}, nil
		},
	}

	mockSwitched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-%s\"},\"finish_reason\":\"stop\"}]}\n\n", body["model"])
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer mockSwitched.Close()

	reg := tools.NewRegistry()
	reg.Register(&fakeHighRiskTool{})
	loop := NewLoop(Options{
		Model:           "initial-model",
		MaxIterations:   5,
		ConfirmHighRisk: false,
	}, initialClient, reg, store, b)

	run1ID, err := loop.StartRun(sess1.ID, "first", "web", "")
	if err != nil {
		t.Fatalf("StartRun 1: %v", err)
	}
	<-firstStarted

	st, err := loop.UpdateProvider(config.LLMConfig{
		Provider:       "openai",
		BaseURL:        mockSwitched.URL,
		APIKey:         "sk-new-secret-9999",
		Model:          "switched-model",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if !st.Ready || st.Model != "switched-model" {
		t.Fatalf("unexpected status after UpdateProvider: %+v", st)
	}

	close(releaseFirst)

	var run1Done, sawProviderUpdated bool
	deadline := time.After(3 * time.Second)
	for !(run1Done && sawProviderUpdated) {
		select {
		case ev := <-evCh:
			if ev.Type == "provider.updated" {
				sawProviderUpdated = true
			}
			if ev.Type == "message.done" {
				payload, _ := ev.Payload.(map[string]any)
				if payload["run_id"] == run1ID {
					if payload["text"] != "done-from-initial" {
						t.Fatalf("expected run1 to finish with initial snapshot, got %v", payload["text"])
					}
					run1Done = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for run1 and provider.updated (run1=%v updated=%v)", run1Done, sawProviderUpdated)
		}
	}

	run2ID, err := loop.StartRun(sess2.ID, "second", "web", "")
	if err != nil {
		t.Fatalf("StartRun 2: %v", err)
	}
	var run2Text string
	deadline2 := time.After(3 * time.Second)
	for run2Text == "" {
		select {
		case ev := <-evCh:
			if ev.Type == "message.done" {
				payload, _ := ev.Payload.(map[string]any)
				if payload["run_id"] == run2ID {
					run2Text, _ = payload["text"].(string)
				}
			}
		case <-deadline2:
			t.Fatal("timed out waiting for run2")
		}
	}
	if run2Text != "from-switched-model" {
		t.Fatalf("expected run2 to use switched provider, got %q", run2Text)
	}
}

func TestLoopHealthStatusCacheAndUpdates(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	initCfg := config.NormalizeLLMConfig(config.LLMConfig{
		Provider: "openai",
		Model:    "gpt-4o-mini",
	})
	loop := NewLoop(Options{LLMConfig: initCfg}, nil, tools.NewRegistry(), store, b)

	hs := loop.GetHealthStatus()
	if hs.Provider != "openai" || hs.Model != "gpt-4o-mini" || hs.Ready {
		t.Fatalf("expected unready initial health status, got %+v", hs)
	}

	if _, err := loop.UpdateProvider(config.LLMConfig{
		Provider:  "claude_code",
		Protocol:  "anthropic",
		APIKey:    "sk-ant-123",
		Model:     "claude-sonnet-4-5",
		AccountID: "acc_claude_1",
	}); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	hs2 := loop.GetHealthStatus()
	if hs2.Provider != "claude_code" || hs2.Protocol != "anthropic" || hs2.Model != "claude-sonnet-4-5" || hs2.AccountID != "acc_claude_1" || !hs2.Ready {
		t.Fatalf("unexpected updated health status: %+v", hs2)
	}

	if _, err := loop.UpdateProxyURL("socks5h://127.0.0.1:1080"); err != nil {
		t.Fatalf("UpdateProxyURL: %v", err)
	}
	hs3 := loop.GetHealthStatus()
	if !hs3.Ready || hs3.AccountID != "acc_claude_1" {
		t.Fatalf("unexpected health status after UpdateProxyURL: %+v", hs3)
	}
}
