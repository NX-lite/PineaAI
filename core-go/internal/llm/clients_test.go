package llm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/session"
)

func TestProxyClientSOCKS5hAndEnv(t *testing.T) {
	if _, err := ValidateProxyURL("ftp://bad:1080"); err == nil {
		t.Fatal("expected error for unsupported proxy scheme")
	}
	env := AppendProxyEnv([]string{"PATH=/usr/bin", "HTTP_PROXY=old"}, "socks5h://127.0.0.1:1080")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "HTTP_PROXY=old") || !strings.Contains(joined, "HTTPS_PROXY=socks5h://127.0.0.1:1080") {
		t.Fatalf("unexpected AppendProxyEnv output: %v", env)
	}

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("via-socks5h"))
	}))
	defer targetSrv.Close()
	targetAddr := strings.TrimPrefix(targetSrv.URL, "http://")

	// Minimal local SOCKS5 server recording ATYP to verify socks5h sends domain (0x03) when hostname is used.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var sawATYP atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var greet [3]byte
				if _, err := io.ReadFull(conn, greet[:]); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00})
				var hdr [4]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				sawATYP.Store(int32(hdr[3]))
				switch hdr[3] {
				case 0x01:
					var rest [6]byte
					_, _ = io.ReadFull(conn, rest[:])
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(conn, l[:])
					rest := make([]byte, int(l[0])+2)
					_, _ = io.ReadFull(conn, rest)
				}
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				upstream, err := net.Dial("tcp", targetAddr)
				if err != nil {
					return
				}
				defer upstream.Close()
				go io.Copy(upstream, conn)
				_, _ = io.Copy(conn, upstream)
			}(c)
		}
	}()

	client, err := NewHTTPClient("socks5h://"+ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	_, port, _ := net.SplitHostPort(targetAddr)
	resp, err := client.Get("http://localhost:" + port + "/test")
	if err != nil {
		t.Fatalf("GET via socks5h: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "via-socks5h" {
		t.Fatalf("unexpected proxied body: %q", string(body))
	}
	if sawATYP.Load() != 0x03 {
		t.Fatalf("expected socks5h to send ATYP=0x03 (domain), got %d", sawATYP.Load())
	}
	_ = binary.BigEndian
}

func TestResponsesClientStreamAndToolCalls(t *testing.T) {
	var captured map[string]any
	var gotHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		gotHeader = r.Header.Get("X-Custom-Router")
		_ = json.NewDecoder(r.Body).Decode(&captured)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		events := []string{
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Look \"}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_r1\",\"name\":\"read_file\"}}\n\n",
			"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{\\\"path\\\":\"}\n\n",
			"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"output_index\":1,\"arguments\":\"{\\\"path\\\":\\\"note.md\\\"}\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n",
		}
		for _, ev := range events {
			_, _ = fmt.Fprint(w, ev)
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := NewClient(config.LLMConfig{
		Provider:     "codex",
		Protocol:     "openai_responses",
		BaseURL:      srv.URL,
		APIKey:       "sk-resp-test",
		Model:        "gpt-5.2-codex",
		ExtraHeaders: map[string]string{"X-Custom-Router": "pinea"},
	})

	var deltas []string
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: "Be concise."},
			{Role: "user", Content: "check", ImageB64: "AAAA"},
			{Role: "assistant", ToolCalls: []session.ToolCall{{ID: "call_prev", Type: "function", Function: session.ToolFunctionCall{Name: "ls", Arguments: `{}`}}}},
			{Role: "tool", ToolCallID: "call_prev", Content: "ok"},
		},
		Tools: []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "read_file", Description: "read"}}},
	}, func(d string) { deltas = append(deltas, d) })
	if err != nil {
		t.Fatalf("ResponsesClient StreamChat: %v", err)
	}
	if gotHeader != "pinea" {
		t.Fatalf("missing ExtraHeaders on ResponsesClient: %q", gotHeader)
	}
	if captured["instructions"] != "Be concise." {
		t.Fatalf("unexpected instructions: %v", captured["instructions"])
	}
	if resp.Content != "Look " || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_r1" || resp.ToolCalls[0].Function.Arguments != `{"path":"note.md"}` {
		t.Fatalf("unexpected ResponsesClient response: %+v", resp)
	}
}

func TestAnthropicClientAliasesAuthAndTools(t *testing.T) {
	var captured map[string]any
	var gotAuth, gotVer string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotVer = r.Header.Get("anthropic-version")
		_ = json.NewDecoder(r.Body).Decode(&captured)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		events := []string{
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi \"}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"bash\",\"input\":{}}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, ev := range events {
			_, _ = fmt.Fprint(w, ev)
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := NewClient(config.LLMConfig{
		Provider:     "claude_code",
		Protocol:     "anthropic",
		AuthMode:     "bearer",
		BaseURL:      srv.URL,
		APIKey:       "tok-anth-123",
		Model:        "sonnet",
		ModelAliases: map[string]string{"sonnet": "claude-sonnet-4-5-custom"},
	})

	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: "sys prompt"},
			{Role: "user", Content: "hi", ImageB64: "AAAA"},
			{Role: "assistant", ToolCalls: []session.ToolCall{{ID: "t1", Type: "function", Function: session.ToolFunctionCall{Name: "bash", Arguments: `{"cmd":"pwd"}`}}}},
			{Role: "tool", ToolCallID: "t1", Content: "/tmp"},
		},
		Tools: []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "bash"}}},
	}, nil)
	if err != nil {
		t.Fatalf("AnthropicClient StreamChat: %v", err)
	}
	if gotAuth != "Bearer tok-anth-123" || gotVer != "2023-06-01" {
		t.Fatalf("unexpected headers auth=%q ver=%q", gotAuth, gotVer)
	}
	if captured["model"] != "claude-sonnet-4-5-custom" || captured["system"] != "sys prompt" {
		t.Fatalf("unexpected payload model=%v system=%v", captured["model"], captured["system"])
	}
	if resp.Content != "Hi " || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "toolu_1" || resp.ToolCalls[0].Function.Arguments != `{"cmd":"ls"}` {
		t.Fatalf("unexpected Anthropic response: %+v", resp)
	}
}

func TestGeminiNativeClientStreamAndFunctionCall(t *testing.T) {
	var captured map[string]any
	var gotKey string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-2.5-flash:streamGenerateContent" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("alt") != "sse" {
			t.Fatalf("missing alt=sse: %s", r.URL.RawQuery)
		}
		gotKey = r.Header.Get("x-goog-api-key")
		_ = json.NewDecoder(r.Body).Decode(&captured)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Gem \"},{\"functionCall\":{\"name\":\"capture_screen\",\"args\":{\"quality\":80}}}]},\"finishReason\":\"STOP\"}]}\n\n")
		flusher.Flush()
	}))
	defer srv.Close()

	client := NewClient(config.LLMConfig{
		Provider: "antigravity",
		Protocol: "gemini_native",
		BaseURL:  srv.URL,
		APIKey:   "AIzaNativeTest",
		Model:    "gemini-2.5-flash",
	})

	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "snap", ImageB64: "AAAA"},
		},
		Tools: []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "capture_screen"}}},
	}, nil)
	if err != nil {
		t.Fatalf("GeminiNativeClient StreamChat: %v", err)
	}
	if gotKey != "AIzaNativeTest" {
		t.Fatalf("missing x-goog-api-key: %q", gotKey)
	}
	if captured["systemInstruction"] == nil || captured["tools"] == nil {
		t.Fatalf("expected systemInstruction and tools in payload: %+v", captured)
	}
	if resp.Content != "Gem " || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "capture_screen" {
		t.Fatalf("unexpected Gemini response: %+v", resp)
	}
}

func TestCLIPlanHermesQoderCodeBuddyAndMutex(t *testing.T) {
	binDir := t.TempDir()
	hermesArgs := filepath.Join(binDir, "hermes_args.txt")
	hermesEnv := filepath.Join(binDir, "hermes_env.txt")
	hermesHome := filepath.Join(t.TempDir(), "hermes-home")

	writeFakeCLI(t, binDir, "hermes", fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
printf 'HERMES_HOME=%%s\nHTTPS_PROXY=%%s\n' "${HERMES_HOME:-}" "${HTTPS_PROXY:-}" > %q
printf '{"type":"delta","delta":"Ultra "}\n'
printf '{"type":"delta","delta":"OK"}\n'
printf '{"type":"result","result":"Ultra OK"}\n'
`, hermesArgs, hermesEnv))

	writeFakeCLI(t, binDir, "qodercli", `#!/bin/sh
printf '{"text":"qoder:%s"}\n' "${QODER_PERSONAL_ACCESS_TOKEN:-}"
`)
	writeFakeCLI(t, binDir, "codebuddy", `#!/bin/sh
printf 'cb:%s\n' "${CODEBUDDY_API_KEY:-}"
`)

	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	hClient, hSt := InspectProvider(config.LLMConfig{
		Provider:    "hermes",
		Protocol:    "cli",
		SubProvider: "google-ai-ultra",
		Model:       "gemini-4-hydrogen",
		HermesHome:  hermesHome,
		ProxyURL:    "http://127.0.0.1:7890",
	})
	if !hSt.Ready {
		t.Fatalf("expected hermes ready, got %+v", hSt)
	}
	hResp, err := hClient.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "ping", ImageB64: "AAAA"}},
	}, nil)
	if err != nil {
		t.Fatalf("hermes StreamChat: %v", err)
	}
	if hResp.Content != "Ultra OK" {
		t.Fatalf("unexpected hermes content: %q", hResp.Content)
	}
	argsRaw, _ := os.ReadFile(hermesArgs)
	for _, want := range []string{"chat", "-q", "--format", "stream-json", "--safe-mode", "-m", "gemini-4-hydrogen", "--provider", "google-ai-ultra", "--image"} {
		if !strings.Contains(string(argsRaw), want) {
			t.Fatalf("missing hermes arg %q in:\n%s", want, string(argsRaw))
		}
	}
	envRaw, _ := os.ReadFile(hermesEnv)
	if !strings.Contains(string(envRaw), "HERMES_HOME="+hermesHome) || !strings.Contains(string(envRaw), "HTTPS_PROXY=http://127.0.0.1:7890") {
		t.Fatalf("unexpected hermes env:\n%s", string(envRaw))
	}

	qClient := NewClient(config.LLMConfig{Provider: "qoder", Protocol: "cli", APIKey: "pat-qoder-999"})
	qResp, err := qClient.StreamChat(context.Background(), ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "hi"}}}, nil)
	if err != nil || qResp.Content != "qoder:pat-qoder-999" {
		t.Fatalf("unexpected qodercli result: resp=%+v err=%v", qResp, err)
	}

	cbClient := NewClient(config.LLMConfig{Provider: "codebuddy", Protocol: "cli", APIKey: "cb-secret-777"})
	cbResp, err := cbClient.StreamChat(context.Background(), ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "hi"}}}, nil)
	if err != nil || cbResp.Content != "cb:cb-secret-777" {
		t.Fatalf("unexpected codebuddy result: resp=%+v err=%v", cbResp, err)
	}
}
