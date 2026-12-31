package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pinea-core/internal/config"
)

func TestWorkspaceFileToolsAndEscapePrevention(t *testing.T) {
	dir := t.TempDir()
	ws, err := NewWorkspace(dir)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	reg := NewRegistry()
	RegisterFileTools(reg, ws)

	if _, err := reg.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"sub/hello.txt","content":"line1\nneedle line2\nline3"}`)); err != nil {
		t.Fatalf("write_file: %v", err)
	}

	got, err := reg.Execute(context.Background(), "read_file", json.RawMessage(`{"path":"sub/hello.txt","offset":2,"limit":1}`))
	if err != nil || got != "needle line2" {
		t.Fatalf("read_file got=%q err=%v", got, err)
	}

	listed, err := reg.Execute(context.Background(), "list_files", json.RawMessage(`{"path":"sub"}`))
	if err != nil || !strings.Contains(listed, "hello.txt") {
		t.Fatalf("list_files got=%q err=%v", listed, err)
	}

	found, err := reg.Execute(context.Background(), "search_files", json.RawMessage(`{"query":"needle"}`))
	if err != nil || !strings.Contains(found, "hello.txt:2:") {
		t.Fatalf("search_files got=%q err=%v", found, err)
	}

	// Verify traversal outside workspace fails.
	outside := filepath.Join(filepath.Dir(dir), "escape.txt")
	_ = os.Remove(outside)
	if _, err := reg.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"../escape.txt","content":"nope"}`)); err == nil {
		t.Fatalf("expected path escape error")
	}

	// Verify dangling symlink write, symlink read, symlink dir, and search_files symlink escape are rejected.
	outsideSecret := filepath.Join(filepath.Dir(dir), "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET_LINE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideWriteTarget := filepath.Join(filepath.Dir(dir), "pwned.txt")
	_ = os.Remove(outsideWriteTarget)

	danglingLink := filepath.Join(dir, "dangling_link.txt")
	if err := os.Symlink(outsideWriteTarget, danglingLink); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"dangling_link.txt","content":"pwned"}`)); err == nil {
		t.Fatalf("expected dangling symlink write_file error")
	}
	if _, err := os.Stat(outsideWriteTarget); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink write leaked outside workspace")
	}

	secretLink := filepath.Join(dir, "secret_link.txt")
	if err := os.Symlink(outsideSecret, secretLink); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Execute(context.Background(), "read_file", json.RawMessage(`{"path":"secret_link.txt"}`)); err == nil {
		t.Fatalf("expected symlink read_file error")
	}

	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "hidden.txt"), []byte("TOP_SECRET_DIR\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(dir, "dir_link")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"dir_link/new.txt","content":"nope"}`)); err == nil {
		t.Fatalf("expected symlink dir write_file error")
	}

	searchOut, err := reg.Execute(context.Background(), "search_files", json.RawMessage(`{"query":"TOP_SECRET"}`))
	if err != nil {
		t.Fatalf("search_files unexpected error: %v", err)
	}
	if strings.Contains(searchOut, "TOP_SECRET") {
		t.Fatalf("search_files leaked symlink target content: %q", searchOut)
	}

	// Verify read_file caps reads at 64KB using io.LimitReader.
	largeData := strings.Repeat("A", 128*1024)
	if err := os.WriteFile(filepath.Join(dir, "large.txt"), []byte(largeData), 0o644); err != nil {
		t.Fatal(err)
	}
	readOut, err := reg.Execute(context.Background(), "read_file", json.RawMessage(`{"path":"large.txt"}`))
	if err != nil {
		t.Fatalf("read_file large.txt: %v", err)
	}
	if !strings.Contains(readOut, "...[truncated at 64KB]") || len(readOut) > maxReadBytes+64 {
		t.Fatalf("expected bounded 64KB read_file output, len=%d", len(readOut))
	}
}

func TestBashToolSafetyAndOutputCap(t *testing.T) {
	dir := t.TempDir()
	bash := NewBashTool(dir, config.Default().Safety.BlockedBashPatterns)

	blockedCases := []string{
		"rm -rf /tmp/foo && rm -rf /",
		"rm  -rf  /",
		"rm -fr /",
		"rm -r -f /",
		"rm --recursive --force /",
		"rm -rf /*",
		"'rm' -rf /",
		`r\m -rf /`,
		":(){ :|:& };:",
		":(){:|:&};:",
		"chmod  -R  777  /",
		"'mkfs'.ext4 /dev/sda1",
		"dd   if=/dev/zero of=/dev/sda",
	}
	for _, cmd := range blockedCases {
		if _, err := bash.Execute(context.Background(), json.RawMessage(`{"command":`+mustJSON(cmd)+`}`)); err == nil {
			t.Fatalf("expected blocked pattern error for %q", cmd)
		}
	}

	// Legacy literal pattern config must also normalize & block bypasses.
	legacyBash := NewBashTool(dir, []string{"rm -rf /", ":(){ :|:& };:"})
	for _, cmd := range []string{"rm -fr /", "'rm'  -rf /", ":(){:|:&};:"} {
		if _, err := legacyBash.Execute(context.Background(), json.RawMessage(`{"command":`+mustJSON(cmd)+`}`)); err == nil {
			t.Fatalf("expected legacy pattern to block %q", cmd)
		}
	}

	// Safe rm inside a subdir must still be allowed.
	if _, err := bash.Execute(context.Background(), json.RawMessage(`{"command":"mkdir -p subtmp && rm -rf ./subtmp"}`)); err != nil {
		t.Fatalf("unexpected block on safe subdir rm: %v", err)
	}

	out, err := bash.Execute(context.Background(), json.RawMessage(`{"command":"python3 -c 'print(\"A\"*12000)' || yes A | head -c 12000"}`))
	if err != nil {
		t.Fatalf("bash 12KB command: %v", err)
	}
	if len(out) > 8*1024+64 || !strings.Contains(out, "truncated at 8KB") {
		t.Fatalf("expected 8KB cap marker, len=%d", len(out))
	}
}

func TestBashToolProcessGroupKillOnCancel(t *testing.T) {
	dir := t.TempDir()
	bash := NewBashTool(dir, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := bash.Execute(ctx, json.RawMessage(`{"command":"sleep 5 & echo spawned"}`))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error when grandchild holds pipe past context cancel")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("process group kill took too long (%s); background grandchild leaked", elapsed)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestHardwareTools(t *testing.T) {
	var seenPath string
	var seenAction string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		if r.URL.Path == "/api/v1/video/snapshot" {
			_, _ = w.Write([]byte(`{"image_b64":"Zm9v","width":1280,"height":720,"source":"mock"}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenAction, _ = body["action"].(string)
		_, _ = w.Write([]byte(`{"ok":true,"backend":"mock"}`))
	}))
	defer srv.Close()

	reg := NewRegistry()
	RegisterHardwareTools(reg, NewHardwareClient(srv.URL))

	snap, err := reg.Execute(context.Background(), "capture_screen", nil)
	if err != nil || seenPath != "/api/v1/video/snapshot" || !strings.Contains(snap, "1280") {
		t.Fatalf("capture_screen snap=%q err=%v", snap, err)
	}

	if _, err := reg.Execute(context.Background(), "hid_click", json.RawMessage(`{"x":500,"y":300,"button":"left"}`)); err != nil || seenAction != "click" {
		t.Fatalf("hid_click action=%q err=%v", seenAction, err)
	}

	if _, err := reg.Execute(context.Background(), "speak_text", json.RawMessage(`{"text":"hello","interrupt":true}`)); err != nil || seenPath != "/api/v1/voice/speak" {
		t.Fatalf("speak_text path=%q err=%v", seenPath, err)
	}
}

func TestMCPClientOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "mcp-sess-1")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2024-11-05"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "echo", "description": "Echo input", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pong"}},
				},
			})
		}
	}))
	defer srv.Close()

	reg := NewRegistry()
	errs := RegisterMCPServers(context.Background(), reg, []config.MCPServerConfig{
		{Name: "demo", URL: srv.URL},
	})
	if len(errs) != 0 {
		t.Fatalf("RegisterMCPServers errs: %v", errs)
	}
	out, err := reg.Execute(context.Background(), "mcp_demo_echo", json.RawMessage(`{"msg":"hi"}`))
	if err != nil || out != "pong" {
		t.Fatalf("mcp tool out=%q err=%v", out, err)
	}
}
