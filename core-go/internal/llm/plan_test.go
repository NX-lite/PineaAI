package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"pinea-core/internal/config"
)

func writeFakeCLI(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake cli %s: %v", name, err)
	}
	return path
}

func TestCLIPlanCodexStreamImageAndToolCalls(t *testing.T) {
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "codex_args.txt")
	imgCheckFile := filepath.Join(binDir, "codex_img.bin")

	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$@" > %q
IMG=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then
    IMG="$a"
  fi
  prev="$a"
done
if [ -n "$IMG" ] && [ -f "$IMG" ]; then
  cp "$IMG" %q
fi
cat <<'JSONL'
{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"Checking "}}
{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"Checking <pinea_tool_call>{\"name\":\"read_file\","}}
{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"Checking <pinea_tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.txt\"}}</pinea_tool_call>"}}
JSONL
`, argsFile, imgCheckFile)

	writeFakeCLI(t, binDir, "codex", script)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	client, status := InspectProvider(config.LLMConfig{
		Provider:       "chatgpt_plan",
		Model:          "gpt-5.4",
		TimeoutSeconds: 5,
	})
	if !status.Ready || !status.DetectedCLIs["codex"] {
		t.Fatalf("expected codex detected and ready, got %+v", status)
	}

	rawImg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	var deltas []string
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{
			{Role: "user", Content: "inspect image", ImageB64: base64.StdEncoding.EncodeToString(rawImg)},
		},
		Tools: []ToolDefinition{
			{Type: "function", Function: ToolFunction{Name: "read_file", Description: "Read a file"}},
		},
	}, func(d string) {
		deltas = append(deltas, d)
	})
	if err != nil {
		t.Fatalf("StreamChat codex: %v", err)
	}

	if len(resp.ToolCalls) != 1 {
		t.Fatalf("expected 1 extracted tool call, got %+v", resp.ToolCalls)
	}
	tc := resp.ToolCalls[0]
	if tc.Function.Name != "read_file" || tc.Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("unexpected tool call: %+v", tc)
	}
	if resp.Content != "Checking" {
		t.Fatalf("expected prose content without XML tag, got %q", resp.Content)
	}
	if !strings.HasPrefix(strings.Join(deltas, ""), "Checking ") {
		t.Fatalf("unexpected deltas: %v", deltas)
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	for _, want := range []string{"exec", "--json", "--sandbox", "read-only", "--ephemeral", "--skip-git-repo-check", "-m", "gpt-5.4", "-i"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("expected arg %q in codex args:\n%s", want, argsStr)
		}
	}

	copiedImg, err := os.ReadFile(imgCheckFile)
	if err != nil || string(copiedImg) != string(rawImg) {
		t.Fatalf("expected decoded image passed via -i, got err=%v len=%d", err, len(copiedImg))
	}
}

func TestCLIPlanGeminiAndClaudeStreams(t *testing.T) {
	binDir := t.TempDir()
	geminiArgs := filepath.Join(binDir, "gemini_args.txt")
	claudeArgs := filepath.Join(binDir, "claude_args.txt")

	writeFakeCLI(t, binDir, "gemini", fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
printf '{"type":"init","model":"gemini-2.5-pro"}\n'
printf '{"type":"message","role":"assistant","content":"Hello ","delta":true}\n'
printf '{"type":"message","role":"assistant","content":"Gemini","delta":true}\n'
printf '{"type":"message","role":"assistant","content":"Hello Gemini","delta":false}\n'
printf '{"type":"result","status":"success"}\n'
`, geminiArgs))

	writeFakeCLI(t, binDir, "claude", fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
printf '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi "}}}\n'
printf '{"type":"content_block_delta","delta":{"type":"text_delta","text":"Claude"}}\n'
printf '{"type":"assistant","message":{"content":[{"type":"text","text":"Hi Claude"}]}}\n'
`, claudeArgs))

	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	gClient, gStatus := InspectProvider(config.LLMConfig{Provider: "gemini_plan", TimeoutSeconds: 5})
	if !gStatus.Ready || !gStatus.DetectedCLIs["gemini"] || gStatus.Model != "gemini-plan" {
		t.Fatalf("expected gemini ready with default gemini-plan, got %+v", gStatus)
	}
	var gDeltas []string
	gResp, err := gClient.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, func(d string) { gDeltas = append(gDeltas, d) })
	if err != nil {
		t.Fatalf("gemini StreamChat: %v", err)
	}
	if gResp.Content != "Hello Gemini" || strings.Join(gDeltas, "") != "Hello Gemini" {
		t.Fatalf("unexpected gemini output: resp=%q deltas=%v", gResp.Content, gDeltas)
	}
	gArgsRaw, _ := os.ReadFile(geminiArgs)
	for _, want := range []string{"-p", "-o", "stream-json", "--approval-mode", "plan"} {
		if !strings.Contains(string(gArgsRaw), want) {
			t.Fatalf("missing gemini flag %q in %s", want, string(gArgsRaw))
		}
	}
	if strings.Contains(string(gArgsRaw), "\n-m\n") {
		t.Fatalf("expected default gemini-plan to omit -m flag, got %s", string(gArgsRaw))
	}

	gCustomClient, _ := InspectProvider(config.LLMConfig{Provider: "gemini_plan", Model: "gemini-2.5-pro", TimeoutSeconds: 5})
	if _, err := gCustomClient.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, nil); err != nil {
		t.Fatalf("gemini custom StreamChat: %v", err)
	}
	gCustomArgsRaw, _ := os.ReadFile(geminiArgs)
	for _, want := range []string{"-m", "gemini-2.5-pro"} {
		if !strings.Contains(string(gCustomArgsRaw), want) {
			t.Fatalf("missing custom gemini flag %q in %s", want, string(gCustomArgsRaw))
		}
	}

	cClient, cStatus := InspectProvider(config.LLMConfig{Provider: "claude_plan", TimeoutSeconds: 5})
	if !cStatus.Ready || !cStatus.DetectedCLIs["claude"] || cStatus.Model != "claude-plan" {
		t.Fatalf("expected claude ready with default claude-plan, got %+v", cStatus)
	}
	var cDeltas []string
	cResp, err := cClient.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, func(d string) { cDeltas = append(cDeltas, d) })
	if err != nil {
		t.Fatalf("claude StreamChat: %v", err)
	}
	if cResp.Content != "Hi Claude" || strings.Join(cDeltas, "") != "Hi Claude" {
		t.Fatalf("unexpected claude output: resp=%q deltas=%v", cResp.Content, cDeltas)
	}
	cArgsRaw, _ := os.ReadFile(claudeArgs)
	for _, want := range []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--tools"} {
		if !strings.Contains(string(cArgsRaw), want) {
			t.Fatalf("missing claude flag %q in %s", want, string(cArgsRaw))
		}
	}
	if strings.Contains(string(cArgsRaw), "\n--model\n") {
		t.Fatalf("expected default claude-plan to omit --model flag, got %s", string(cArgsRaw))
	}

	cCustomClient, _ := InspectProvider(config.LLMConfig{Provider: "claude_plan", Model: "claude-sonnet-4-5", TimeoutSeconds: 5})
	if _, err := cCustomClient.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, nil); err != nil {
		t.Fatalf("claude custom StreamChat: %v", err)
	}
	cCustomArgsRaw, _ := os.ReadFile(claudeArgs)
	for _, want := range []string{"--model", "claude-sonnet-4-5"} {
		if !strings.Contains(string(cCustomArgsRaw), want) {
			t.Fatalf("missing custom claude flag %q in %s", want, string(cCustomArgsRaw))
		}
	}
}

func TestCLIPlanEStopKillsProcessGroup(t *testing.T) {
	binDir := t.TempDir()
	childPIDFile := filepath.Join(binDir, "child.pid")

	script := fmt.Sprintf(`#!/bin/sh
sleep 30 &
echo $! > %q
printf '{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"started"}}\n'
wait
`, childPIDFile)
	writeFakeCLI(t, binDir, "codex", script)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	client := NewChatClient(config.LLMConfig{
		Provider:       "chatgpt_plan",
		Model:          "gpt-5.4",
		TimeoutSeconds: 15,
	})

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	var once sync.Once

	errCh := make(chan error, 1)
	go func() {
		_, err := client.StreamChat(ctx, ChatRequest{
			Messages: []ChatMessage{{Role: "user", Content: "hang"}},
		}, func(d string) {
			if d != "" {
				once.Do(func() { close(started) })
			}
		})
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fake codex to emit initial delta")
	}

	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error after context cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("StreamChat did not abort promptly on E-Stop cancel")
	}

	rawPID, err := os.ReadFile(childPIDFile)
	if err == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); convErr == nil {
			deadline := time.Now().Add(1 * time.Second)
			for time.Now().Before(deadline) {
				if killErr := syscall.Kill(pid, 0); killErr != nil {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if killErr := syscall.Kill(pid, 0); killErr == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("expected child process %d in process group to be killed", pid)
			}
		}
	}
}

func TestPlanBridgeRoutesToOpenAIClientWhenBaseURLSet(t *testing.T) {
	var seenModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"via bridge\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client, status := InspectProvider(config.LLMConfig{
		Provider: "claude_plan",
		BaseURL:  srv.URL,
		Model:    "claude-sonnet-4-5",
	})
	if !status.Ready {
		t.Fatalf("expected plan-bridge ready, got %+v", status)
	}
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Model:    "claude-sonnet-4-5",
		Messages: []ChatMessage{{Role: "user", Content: "ping"}},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat bridge: %v", err)
	}
	if resp.Content != "via bridge" || seenModel != "claude-sonnet-4-5" {
		t.Fatalf("unexpected bridge response: content=%q model=%q", resp.Content, seenModel)
	}
}

func TestOpenCodeClientSSEAndPromptAsync(t *testing.T) {
	sseConnected := make(chan struct{})
	promptSent := make(chan map[string]any, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ses_123"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/event":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			flusher.Flush()
			close(sseConnected)

			<-promptSent
			fmt.Fprint(w, "data: {\"type\":\"message.part.delta\",\"properties\":{\"sessionID\":\"ses_other\",\"partID\":\"p0\",\"field\":\"text\",\"delta\":\"IGNORE\"}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"message.part.delta\",\"properties\":{\"sessionID\":\"ses_123\",\"partID\":\"p1\",\"field\":\"text\",\"delta\":\"Hello \"}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"message.part.delta\",\"properties\":{\"sessionID\":\"ses_123\",\"partID\":\"p1\",\"field\":\"text\",\"delta\":\"OpenCode\"}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":\"ses_123\",\"status\":{\"type\":\"idle\"}}}\n\n")
			flusher.Flush()
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_123/prompt_async":
			<-sseConnected
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			promptSent <- payload
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, status := InspectProvider(config.LLMConfig{
		Provider:       "opencode",
		BaseURL:        srv.URL,
		Model:          "anthropic/claude-sonnet-4-5",
		TimeoutSeconds: 5,
	})
	if !status.Ready {
		t.Fatalf("expected opencode ready, got %+v", status)
	}

	var deltas []string
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hello"}},
	}, func(d string) {
		deltas = append(deltas, d)
	})
	if err != nil {
		t.Fatalf("OpenCode StreamChat: %v", err)
	}
	if resp.Content != "Hello OpenCode" || strings.Join(deltas, "") != "Hello OpenCode" {
		t.Fatalf("unexpected opencode response: content=%q deltas=%v", resp.Content, deltas)
	}
}

func TestPresetsAndRedaction(t *testing.T) {
	_, st := InspectProvider(config.LLMConfig{
		Provider: "openai",
		BaseURL:  "https://api.openai.com/v1",
		APIKey:   "sk-supersecret123456",
		Model:    "gpt-4o-mini",
	})
	if !st.Ready || !st.HasAPIKey {
		t.Fatalf("expected ready openai status, got %+v", st)
	}
	if strings.Contains(st.APIKeyHint, "supersecret") {
		t.Fatalf("APIKeyHint leaked secret: %q", st.APIKeyHint)
	}
	if len(st.Presets) != 11 {
		t.Fatalf("expected 11 presets, got %d", len(st.Presets))
	}
	wantModels := map[string]string{
		"openbmb":        "MiniCPM-V-4.7-1B",
		"codex":          "gpt-5.2-codex",
		"opencode":       "glm-5",
		"antigravity":    "gemini-2.5-flash",
		"claude_code":    "claude-sonnet-4-5",
		"github_copilot": "openai/gpt-4.1-mini",
		"workbuddy":      "hunyuan-turbos-latest",
		"codebuddy":      "hunyuan-turbos-latest",
		"zcode":          "glm-4.7",
		"qoder":          "",
		"hermes":         "gemini-4-hydrogen",
	}
	for _, p := range st.Presets {
		want, ok := wantModels[p.ID]
		if !ok {
			t.Fatalf("unexpected preset ID %q", p.ID)
		}
		if p.DefaultModel != want {
			t.Fatalf("preset %s DefaultModel=%q, want %q", p.ID, p.DefaultModel, want)
		}
	}
	for _, k := range []string{"codex", "hermes", "agy", "qodercli", "codebuddy"} {
		if _, ok := st.DetectedCLIs[k]; !ok {
			t.Fatalf("missing detected_clis key %q", k)
		}
	}
}
