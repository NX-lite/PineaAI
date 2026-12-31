package crush

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"pinea-core/internal/agent"
	"pinea-core/internal/bus"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
)

const (
	DefaultCrushHost     = "http://127.0.0.1:4098"
	DefaultCrushBinPath  = "/root/.pinea/bin/crush"
	crushConfigSchemaURL = "https://charm.land/crush.json"
)

// Config defines startup and routing options for the Crush subprocess bridge.
type Config struct {
	DataDir      string
	WorkspaceDir string
	ListenAddr   string
	HWURL        string
	CrushHost    string
	BackendMode  string
	BinOverride  string
}

// Bridge manages a charmbracelet/crush server subprocess and translates
// pinea-core session, message, permission, and E-Stop flows over HTTP/SSE.
type Bridge struct {
	cfg        Config
	store      *session.Store
	bus        *bus.Bus
	httpClient *http.Client
	sseClient  *http.Client

	crushURL   string
	clientID   string
	configPath string
	dataDir    string
	binPath    string

	ready    atomic.Bool
	mcpReady atomic.Bool
	estop    atomic.Bool

	ctxMu  sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc

	procMu   sync.Mutex
	cmd      *exec.Cmd
	pgid     int
	procDone chan error
	logFile  *os.File

	wsMu sync.RWMutex
	wsID string

	stateMu             sync.Mutex
	localToCrush        map[string]string
	crushToLocal        map[string]string
	activeRuns          map[string]string
	pendingPerms        map[string]json.RawMessage
	pendingPermTools    map[string]string
	sessionAllowedTools map[string]bool
	msgText             map[string]string
	runLastText   map[string]string
	sessLastText  map[string]string
	seenToolStart map[string]bool
	seenToolEnd   map[string]bool
}

// NewBridge initializes a Crush Bridge with the provided configuration.
func NewBridge(cfg Config, store *session.Store, eventBus *bus.Bus) *Bridge {
	if strings.TrimSpace(cfg.CrushHost) == "" {
		cfg.CrushHost = DefaultCrushHost
	}
	if strings.TrimSpace(cfg.BackendMode) == "" {
		cfg.BackendMode = os.Getenv("PINEA_BACKEND")
	}
	if strings.TrimSpace(cfg.BinOverride) == "" {
		cfg.BinOverride = os.Getenv("PINEA_CRUSH_BIN")
	}
	if strings.TrimSpace(cfg.HWURL) == "" {
		cfg.HWURL = "http://127.0.0.1:8080"
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = "127.0.0.1:4096"
	}

	transport := &http.Transport{Proxy: nil}
	return &Bridge{
		cfg:   cfg,
		store: store,
		bus:   eventBus,
		httpClient: &http.Client{
			Timeout:   15 * time.Second,
			Transport: transport,
		},
		sseClient: &http.Client{
			Timeout:   0,
			Transport: transport,
		},
		crushURL:      strings.TrimRight(strings.TrimSpace(cfg.CrushHost), "/"),
		clientID:      newUUIDv4(),
		localToCrush:        make(map[string]string),
		crushToLocal:        make(map[string]string),
		activeRuns:          make(map[string]string),
		pendingPerms:        make(map[string]json.RawMessage),
		pendingPermTools:    make(map[string]string),
		sessionAllowedTools: make(map[string]bool),
		msgText:             make(map[string]string),
		runLastText:   make(map[string]string),
		sessLastText:  make(map[string]string),
		seenToolStart: make(map[string]bool),
		seenToolEnd:   make(map[string]bool),
	}
}

// ResolveBinary locates the crush binary using PINEA_CRUSH_BIN,
// /root/.pinea/bin/crush, or PATH.
func ResolveBinary(override string) (string, bool) {
	if target := strings.TrimSpace(override); target != "" {
		if info, err := os.Stat(target); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return target, true
		}
		if resolved, err := exec.LookPath(target); err == nil {
			return resolved, true
		}
		return "", false
	}

	if info, err := os.Stat(DefaultCrushBinPath); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return DefaultCrushBinPath, true
	}

	if resolved, err := exec.LookPath("crush"); err == nil {
		return resolved, true
	}
	return "", false
}

// BackendMode returns the normalized PINEA_BACKEND mode ("auto", "crush", or "builtin").
func (b *Bridge) BackendMode() string {
	switch strings.ToLower(strings.TrimSpace(b.cfg.BackendMode)) {
	case "builtin":
		return "builtin"
	case "crush":
		return "crush"
	default:
		return "auto"
	}
}

// ShouldEnable reports whether Crush should be started based on PINEA_BACKEND and binary presence.
func (b *Bridge) ShouldEnable() bool {
	if b.BackendMode() == "builtin" {
		return false
	}
	bin, ok := ResolveBinary(b.cfg.BinOverride)
	if !ok {
		return false
	}
	b.binPath = bin
	return true
}

// IsReady reports whether the Crush backend is initialized and SSE-subscribed.
func (b *Bridge) IsReady() bool {
	return b.ready.Load()
}

// CrushURL returns the base URL of the managed Crush server.
func (b *Bridge) CrushURL() string {
	return b.crushURL
}

// ConfigPath returns the path to the generated crush.json file.
func (b *Bridge) ConfigPath() string {
	return b.configPath
}

// BuildCrushConfig builds the catwalk v3 crush.json document for pinea-core.
func BuildCrushConfig(listenAddr, hwURL string, contextPaths ...string) map[string]any {
	localBaseURL := resolveLocalBaseURL(listenAddr)
	mcpURL := strings.TrimRight(strings.TrimSpace(hwURL), "/")
	if mcpURL == "" {
		mcpURL = "http://127.0.0.1:8080"
	}
	mcpURL += "/mcp"

	opts := map[string]any{
		"default_mode":                 "normal",
		"auto_lsp":                     false,
		"disable_default_providers":    true,
		"disable_provider_auto_update": true,
		"disable_metrics":              true,
		"disable_subagents":            true,
		"progress":                     false,
		"notifications":                "disabled",
		"max_background_jobs":          4,
		"disabled_tools": []string{
			"sourcegraph",
			"agentic_fetch",
			"list_mcp_resources",
			"read_mcp_resource",
			"todos",
			"multiedit",
			"download",
		},
		"compaction": map[string]any{
			"prune_tool_results": true,
			"observe_memory":     false,
		},
	}
	filteredPaths := make([]string, 0, len(contextPaths))
	for _, p := range contextPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			filteredPaths = append(filteredPaths, trimmed)
		}
	}
	if len(filteredPaths) > 0 {
		opts["context_paths"] = filteredPaths
	}

	return map[string]any{
		"$schema": crushConfigSchemaURL,
		"models": map[string]any{
			"large": map[string]any{"provider": "pinea-local", "model": "pinea-active"},
			"small": map[string]any{"provider": "pinea-local", "model": "pinea-active"},
		},
		"providers": map[string]any{
			"pinea-local": map[string]any{
				"type":            "completions",
				"base_url":        localBaseURL,
				"api_key":         "pinea-local",
				"flat_rate":       true,
				"discover_models": false,
				"models": []map[string]any{
					{
						"id":                 "pinea-active",
						"name":               "Pinea Active Model",
						"context_window":     32768,
						"default_max_tokens": 2048,
						"pricing":            map[string]any{"input": 0, "output": 0},
						"reasoning":          map[string]any{"thinking": "none"},
						"capabilities":       map[string]any{"vision": true, "audio": false},
						"max_attachments":    4,
					},
				},
			},
		},
		"mcp": map[string]any{
			"pinea": map[string]any{
				"type":        "http",
				"url":         mcpURL,
				"timeout":     30,
				"sessionless": true,
			},
		},
		"lsp": map[string]any{},
		"permissions": map[string]any{
			"allowed_tools": []string{
				"mcp_pinea_capture_screen",
				"mcp_pinea_speak",
				"mcp_pinea_estop",
				"view",
				"glob",
				"ls",
				"grep",
			},
		},
		"options": opts,
	}
}

const crushKVMInstructions = `# PineaCAM KVM Agent Instructions

You are an edge AI KVM agent running on a PineaCAM Linux board to observe and control a USB/network-connected host computer (macOS, Windows, or Linux).

Follow a strict visual Observe -> Act -> Verify loop:

1. **Observe first**: Always call ` + "`mcp_pinea_capture_screen`" + ` before any ` + "`mcp_pinea_hid_action`" + ` call to inspect which windows are already open and focused.
2. **Act from visual state** using ` + "`mcp_pinea_hid_action`" + `:
   - ` + "`action: \"type\"`" + ` is ASCII-only: never pass non-ASCII or Chinese text such as ` + "`\"微信\"`" + `.
   - If the target window or editor (such as TextEdit/文本编辑) is already open or visible on screen, click directly inside its editor/content area using normalized ` + "`0..1000`" + ` coordinates (` + "`wait_ms: 250`" + `) and call ` + "`action: \"type\"`" + `. Do not press ` + "`meta+space`" + ` to re-open an already-visible app.
   - If a target macOS app (such as WeChat/微信) is not visible on screen:
     1. Focus Finder globally with ` + "`hotkey([\"meta\", \"alt\", \"space\"], wait_ms=500)`" + `. Do not type into the ` + "`\"正在搜索\"`" + ` / Finder Search bar.
     2. Immediately open Finder's Go-to-Folder sheet with ` + "`hotkey([\"meta\", \"shift\", \"g\"], wait_ms=400)`" + `, type the ASCII POSIX app bundle path (for example ` + "`type(\"/Applications/WeChat.app\")`" + ` for WeChat/微信), press ` + "`hotkey([\"enter\"], wait_ms=500)`" + ` to select the app in ` + "`/Applications`" + `, then press ` + "`hotkey([\"meta\", \"o\"], wait_ms=3000)`" + ` to launch it, and call ` + "`mcp_pinea_capture_screen`" + ` once to verify. If the launched app window (such as ` + "`微信`" + `/WeChat) is visible, or the top-left menu bar shows the app name (` + "`微信`" + `/` + "`WeChat`" + `), or its icon is bouncing or shows a running dot in the bottom Dock (with Finder unfocused), stop immediately and report completion. Never press ` + "`meta+h`" + ` after ` + "`Cmd+O`" + ` (it hides the newly launched app), never click inside WeChat, and never click or double-click Finder ` + "`/Applications`" + ` icons again after ` + "`Cmd+O`" + `.
     3. Only if the exact ` + "`.app`" + ` path is unknown, press ` + "`hotkey([\"meta\", \"shift\", \"a\"], wait_ms=600)`" + ` in Finder to browse ` + "`/Applications`" + `, ` + "`scroll`" + ` inside the visible list (` + "`action: \"scroll\", dy: -10, wait_ms: 350`" + `) and call ` + "`mcp_pinea_capture_screen`" + ` until visible, then ` + "`double_click`" + ` the visible icon (` + "`wait_ms: 800`" + `). Never click Dock ` + "`Messages`" + `/` + "`信息`" + ` (single green speech bubble) or ` + "`Mail`" + `/` + "`邮件`" + ` for ` + "`WeChat`" + `/` + "`微信`" + `, never repeat the exact same click coordinates more than twice if the screen did not change, and note that ` + "`[\"meta\", \"space\"]`" + ` opens Siri instead of Spotlight on some Macs (always call ` + "`mcp_pinea_capture_screen`" + ` after any launcher shortcut).
   - Chinese Pinyin IME handling: if ` + "`mcp_pinea_capture_screen`" + ` after typing shows a Chinese Pinyin IME candidate bar or wrong auto-committed word (such as ` + "`pineapple`" + `), press ` + "`hotkey([\"ctrl\", \"space\"], wait_ms=250)`" + ` to switch to ABC English, clear (` + "`meta+a`" + ` then ` + "`backspace`" + `), and retype cleanly.
3. **Verify after**: Always call ` + "`mcp_pinea_capture_screen`" + ` after typing or launching an app to visually verify that the text appeared or the app window opened before finishing.
- Voice output (` + "`mcp_pinea_speak`" + `) and emergency stop (` + "`mcp_pinea_estop`" + `) are available when needed.
- Never try to open or control host desktop apps (such as WeChat/微信, TextEdit/文本编辑, Calculator, or Finder) with local Linux ` + "`bash`" + `; ` + "`bash`" + ` only runs on the PineaCAM Linux board.
- Respond concisely in Chinese without outputting raw XML ` + "`<tool_call>`" + ` tags.
`

// WriteConfig writes CRUSH.md and crush.json under <dataDir>/crush/ and ensures
// <dataDir>/crush-data exists.
func (b *Bridge) WriteConfig() (string, error) {
	if strings.TrimSpace(b.cfg.DataDir) == "" {
		return "", errors.New("data_dir is required for crush config")
	}
	crushDir := filepath.Join(b.cfg.DataDir, "crush")
	crushDataDir := filepath.Join(b.cfg.DataDir, "crush-data")
	if err := os.MkdirAll(crushDir, 0o755); err != nil {
		return "", fmt.Errorf("create crush config dir: %w", err)
	}
	if err := os.MkdirAll(crushDataDir, 0o755); err != nil {
		return "", fmt.Errorf("create crush data dir: %w", err)
	}

	crushMDPath := filepath.Join(crushDir, "CRUSH.md")
	if err := os.WriteFile(crushMDPath, []byte(crushKVMInstructions), 0o600); err != nil {
		return "", fmt.Errorf("write CRUSH.md: %w", err)
	}

	doc := BuildCrushConfig(b.cfg.ListenAddr, b.cfg.HWURL, crushMDPath)
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal crush.json: %w", err)
	}
	cfgPath := filepath.Join(crushDir, "crush.json")
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("write crush.json: %w", err)
	}
	b.configPath = cfgPath
	b.dataDir = crushDataDir
	return cfgPath, nil
}

// Start writes crush.json, stops any stale Crush process on the target port,
// launches the crush server subprocess, initializes a workspace and agent,
// and subscribes to the workspace SSE event stream.
func (b *Bridge) Start(parentCtx context.Context) error {
	if !b.ShouldEnable() {
		return fmt.Errorf("crush backend disabled or binary not found")
	}
	cfgPath, err := b.WriteConfig()
	if err != nil {
		return err
	}

	b.stopStaleCrush(parentCtx)

	runCtx, cancel := context.WithCancel(parentCtx)
	b.ctxMu.Lock()
	b.ctx = runCtx
	b.cancel = cancel
	b.ctxMu.Unlock()

	cmd := exec.Command(b.binPath, "server", "--host", b.crushURL, "--data-dir", b.dataDir)
	if strings.TrimSpace(b.cfg.WorkspaceDir) != "" {
		cmd.Dir = b.cfg.WorkspaceDir
	}
	setCrushSysProcAttr(cmd)
	cmd.Env = mergeChildEnv(os.Environ(), map[string]string{
		"GOMEMLIMIT":                         "48MiB",
		"GOGC":                               "50",
		"CRUSH_GLOBAL_CONFIG":                filepath.Dir(cfgPath),
		"CRUSH_DISABLE_DEFAULT_PROVIDERS":    "1",
		"CRUSH_DISABLE_PROVIDER_AUTO_UPDATE": "1",
		"NO_PROXY":                           "127.0.0.1,localhost",
		"no_proxy":                           "127.0.0.1,localhost",
	})
	logPath := filepath.Join(filepath.Dir(cfgPath), "crush.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		cancel()
		return fmt.Errorf("open crush log: %w", err)
	}
	cmd.Stdout = io.Discard
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		cancel()
		return fmt.Errorf("start crush server: %w", err)
	}

	procDone := make(chan error, 1)
	b.procMu.Lock()
	if b.logFile != nil {
		_ = b.logFile.Close()
	}
	b.cmd = cmd
	b.pgid = cmd.Process.Pid
	b.procDone = procDone
	b.logFile = logFile
	b.procMu.Unlock()

	go func() {
		procDone <- cmd.Wait()
		b.ready.Store(false)
	}()

	if err := b.waitHealth(runCtx, procDone); err != nil {
		_ = b.Stop(context.Background())
		return err
	}
	if err := b.Attach(runCtx); err != nil {
		_ = b.Stop(context.Background())
		return err
	}
	return nil
}

// Attach connects to an already-running Crush server at b.crushURL, creates a
// workspace, initializes the non-interactive agent, and subscribes to SSE events.
func (b *Bridge) Attach(parentCtx context.Context) error {
	b.ctxMu.Lock()
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithCancel(parentCtx)
	}
	runCtx := b.ctx
	b.ctxMu.Unlock()

	wsPath := strings.TrimSpace(b.cfg.WorkspaceDir)
	if wsPath == "" {
		wsPath = strings.TrimSpace(b.cfg.DataDir)
	}
	if wsPath == "" {
		wsPath = "."
	}

	wsReq := map[string]any{
		"path":      wsPath,
		"client_id": b.clientID,
	}
	if strings.TrimSpace(b.dataDir) != "" {
		wsReq["data_dir"] = b.dataDir
	}
	var wsResp struct {
		ID        string `json:"id"`
		Workspace *struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	if err := b.doJSON(runCtx, http.MethodPost, "/v1/workspaces", wsReq, &wsResp); err != nil {
		return fmt.Errorf("create crush workspace: %w", err)
	}
	wsID := strings.TrimSpace(wsResp.ID)
	if wsID == "" && wsResp.Workspace != nil {
		wsID = strings.TrimSpace(wsResp.Workspace.ID)
	}
	if wsID == "" {
		return errors.New("crush workspace creation returned empty id")
	}

	b.wsMu.Lock()
	b.wsID = wsID
	b.wsMu.Unlock()

	initPath := fmt.Sprintf("/v1/workspaces/%s/agent/init", wsID)
	if err := b.doJSON(runCtx, http.MethodPost, initPath, map[string]any{"interactive": false}, nil); err != nil {
		return fmt.Errorf("init crush agent: %w", err)
	}

	sseConnected := make(chan error, 1)
	go b.runEventLoop(runCtx, wsID, sseConnected)

	select {
	case err := <-sseConnected:
		if err != nil {
			return err
		}
		b.ready.Store(true)
		go b.ensurePineaMCPLoop(runCtx, wsID)
		return nil
	case <-runCtx.Done():
		return runCtx.Err()
	}
}

func (b *Bridge) waitHealth(ctx context.Context, procDone <-chan error) error {
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		checkCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		err := b.doJSON(checkCtx, http.MethodGet, "/v1/health", nil, nil)
		cancel()
		if err == nil {
			return nil
		}

		select {
		case waitErr := <-procDone:
			return fmt.Errorf("crush exited during startup: %v", waitErr)
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("crush health check timed out: %w", err)
		case <-ticker.C:
		}
	}
}

func (b *Bridge) runEventLoop(ctx context.Context, wsID string, firstConnect chan<- error) {
	clientID := b.clientID
	if clientID == "" {
		clientID = newUUIDv4()
	}
	signaled := false
	signalOnce := func(err error) {
		if !signaled && firstConnect != nil {
			signaled = true
			firstConnect <- err
		}
	}

	for {
		if ctx.Err() != nil {
			signalOnce(ctx.Err())
			return
		}

		endpoint := fmt.Sprintf("%s/v1/workspaces/%s/events?client_id=%s", b.crushURL, wsID, clientID)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			signalOnce(err)
			return
		}
		req.Header.Set("Accept", "text/event-stream")

		resp, err := b.sseClient.Do(req)
		if err != nil {
			b.ready.Store(false)
			if !signaled {
				signalOnce(fmt.Errorf("subscribe crush events: %w", err))
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
				continue
			}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			b.ready.Store(false)
			statusErr := fmt.Errorf("crush events status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			if !signaled {
				signalOnce(statusErr)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
				continue
			}
		}

		signalOnce(nil)
		b.ready.Store(true)
		b.consumeSSE(resp.Body)
		resp.Body.Close()
		b.ready.Store(false)

		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (b *Bridge) consumeSSE(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var evType string
	var dataLines []string

	flush := func() {
		if len(dataLines) == 0 {
			evType = ""
			return
		}
		raw := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		t := evType
		evType = ""
		if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "[DONE]" {
			return
		}
		b.handleSSEEvent(t, []byte(raw))
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			evType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(dataLines) > 0 {
		flush()
	}
}

func (b *Bridge) handleSSEEvent(evType string, raw []byte) {
	var outer struct {
		Type    string          `json:"type"`
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return
	}

	kind := strings.TrimSpace(evType)
	if kind == "" {
		kind = strings.TrimSpace(outer.Type)
	}
	if kind == "" {
		kind = strings.TrimSpace(outer.Event)
	}

	// Unwrap Crush v1.1.0 nested pubsub envelope:
	// {"type":"<kind>","payload":{"type":"created|updated","payload":{...}}}
	payloadRaw := raw
	if trimmedOuter := bytes.TrimSpace(outer.Payload); len(trimmedOuter) > 0 && trimmedOuter[0] == '{' {
		var mid struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(trimmedOuter, &mid) == nil {
			if trimmedInner := bytes.TrimSpace(mid.Payload); len(trimmedInner) > 0 && trimmedInner[0] == '{' {
				payloadRaw = trimmedInner
			} else {
				payloadRaw = trimmedOuter
			}
		}
	}

	var env struct {
		Type       string          `json:"type"`
		Event      string          `json:"event"`
		SessionID  string          `json:"session_id"`
		RunID      string          `json:"run_id"`
		Role       string          `json:"role"`
		ID         string          `json:"id"`
		MessageID  string          `json:"message_id"`
		ToolCallID string          `json:"tool_call_id"`
		CallID     string          `json:"call_id"`
		Name       string          `json:"name"`
		ToolName   string          `json:"tool_name"`
		Tool       string          `json:"tool"`
		Text       string          `json:"text"`
		Result     string          `json:"result"`
		Output     string          `json:"output"`
		Delta      string          `json:"delta"`
		Error      string          `json:"error"`
		Summary    string          `json:"summary"`
		Desc       string          `json:"description"`
		IsError    bool            `json:"is_error"`
		OK         *bool           `json:"ok"`
		Content    json.RawMessage `json:"content"`
		Parts      json.RawMessage `json:"parts"`
		Input      json.RawMessage `json:"input"`
		Arguments  json.RawMessage `json:"arguments"`
		Args       json.RawMessage `json:"args"`
		Params     json.RawMessage `json:"params"`
		Permission json.RawMessage `json:"permission"`
		Request    json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(payloadRaw, &env); err != nil {
		return
	}

	switch kind {
	case "message":
		localSess := b.resolveLocalSessionID(env.SessionID)
		if strings.EqualFold(env.Role, "tool") {
			b.emitToolResultParts(localSess, env.RunID, env.Parts)
			return
		}
		if env.Role != "" && !strings.EqualFold(env.Role, "assistant") {
			return
		}
		b.emitToolCallParts(localSess, env.RunID, env.Parts)
		msgID := firstNonEmpty(env.ID, env.MessageID, env.RunID, localSess)
		fullText := extractCrushMessageText(env.Content, env.Parts, env.Text)
		if fullText == "" && env.Delta != "" {
			b.stateMu.Lock()
			prevRaw := b.msgText[msgID]
			b.stateMu.Unlock()
			fullText = prevRaw + env.Delta
		}
		clean := llm.StripToolCallTags(fullText)

		b.stateMu.Lock()
		prev := b.msgText[msgID]
		var delta string
		if strings.HasPrefix(clean, prev) {
			delta = clean[len(prev):]
		} else if prev == "" {
			delta = clean
		} else {
			lcp := commonPrefixLen(prev, clean)
			delta = clean[lcp:]
		}
		b.msgText[msgID] = clean
		if localSess != "" || env.RunID != "" {
			b.runLastText[runCacheKey(localSess, env.RunID)] = clean
		}
		if localSess != "" {
			b.sessLastText[localSess] = clean
		}
		b.stateMu.Unlock()

		if delta != "" && b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "message.delta",
				Payload: map[string]any{
					"session_id": localSess,
					"run_id":     env.RunID,
					"delta":      delta,
				},
			})
		}

	case "tool_call":
		localSess := b.resolveLocalSessionID(env.SessionID)
		tcID := firstNonEmpty(env.ToolCallID, env.CallID, env.ID)
		toolName := firstNonEmpty(env.ToolName, env.Name, env.Tool)
		dedupKey := tcID
		if dedupKey == "" {
			dedupKey = fmt.Sprintf("%s:%s:%s", localSess, env.RunID, toolName)
		}

		b.stateMu.Lock()
		already := b.seenToolStart[dedupKey]
		b.seenToolStart[dedupKey] = true
		b.stateMu.Unlock()
		if already {
			return
		}

		argsMap := parseCrushArgsMap(env.Input, env.Arguments, env.Args, env.Params)
		if b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "tool.start",
				Payload: map[string]any{
					"session_id": localSess,
					"run_id":     env.RunID,
					"tool":       toolName,
					"args":       argsMap,
				},
			})
		}

	case "tool_result":
		localSess := b.resolveLocalSessionID(env.SessionID)
		tcID := firstNonEmpty(env.ToolCallID, env.CallID, env.ID)
		toolName := firstNonEmpty(env.ToolName, env.Name, env.Tool)
		dedupKey := tcID
		if dedupKey == "" {
			dedupKey = fmt.Sprintf("%s:%s:%s", localSess, env.RunID, toolName)
		}

		b.stateMu.Lock()
		already := b.seenToolEnd[dedupKey]
		b.seenToolEnd[dedupKey] = true
		b.stateMu.Unlock()
		if already {
			return
		}

		output := firstNonEmpty(extractRawString(env.Content), env.Output, env.Result)
		ok := !env.IsError
		if env.OK != nil {
			ok = *env.OK
		}
		if b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "tool.end",
				Payload: map[string]any{
					"session_id": localSess,
					"run_id":     env.RunID,
					"tool":       toolName,
					"ok":         ok,
					"output":     output,
				},
			})
		}

	case "permission_request":
		rawPerm := extractPermissionObject(payloadRaw, env.Permission, env.Request)
		var perm struct {
			ID          string          `json:"id"`
			SessionID   string          `json:"session_id"`
			ToolName    string          `json:"tool_name"`
			Tool        string          `json:"tool"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Summary     string          `json:"summary"`
			Params      json.RawMessage `json:"params"`
			Args        json.RawMessage `json:"args"`
			Input       json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(rawPerm, &perm)

		permID := firstNonEmpty(perm.ID, env.ID)
		if permID == "" {
			permID = newCrushID("perm")
		}
		crushSess := firstNonEmpty(perm.SessionID, env.SessionID)
		localSess := b.resolveLocalSessionID(crushSess)
		toolName := firstNonEmpty(perm.ToolName, perm.Tool, perm.Name, env.ToolName, env.Name)
		summary := firstNonEmpty(perm.Summary, perm.Description, env.Summary, env.Desc)
		if summary == "" && toolName != "" {
			summary = "Execute " + toolName
		}
		argsMap := parseCrushArgsMap(perm.Params, perm.Args, perm.Input, env.Params, env.Args, env.Input)

		b.stateMu.Lock()
		autoAllow := (toolName != "" && b.sessionAllowedTools[toolName]) || b.sessionAllowedTools["*"]
		if !autoAllow {
			b.pendingPerms[permID] = rawPerm
			if toolName != "" {
				b.pendingPermTools[permID] = toolName
			}
		}
		b.stateMu.Unlock()

		if autoAllow {
			if wsID := b.workspaceID(); wsID != "" {
				go func(ws string, raw json.RawMessage) {
					grantCtx, cancel := context.WithTimeout(b.baseContext(), 5*time.Second)
					defer cancel()
					_ = b.postPermissionGrant(grantCtx, ws, raw, "allow")
				}(wsID, rawPerm)
			}
			return
		}

		if b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "permission.asked",
				Payload: map[string]any{
					"id":         permID,
					"session_id": localSess,
					"tool":       toolName,
					"summary":    summary,
					"args":       argsMap,
				},
			})
		}

	case "run_complete", "run_completed", "run_error":
		localSess := b.resolveLocalSessionID(env.SessionID)
		rawText := firstNonEmpty(extractRawString(env.Content), env.Text, env.Result)
		finalText := llm.StripToolCallTags(rawText)

		b.stateMu.Lock()
		if finalText == "" {
			finalText = b.runLastText[runCacheKey(localSess, env.RunID)]
		}
		if finalText == "" && localSess != "" {
			finalText = b.sessLastText[localSess]
		}
		delete(b.activeRuns, env.RunID)
		delete(b.runLastText, runCacheKey(localSess, env.RunID))
		b.stateMu.Unlock()

		if env.Error != "" && finalText == "" {
			finalText = "error: " + env.Error
		}
		if b.store != nil && localSess != "" && finalText != "" {
			_ = b.store.AppendMessage(localSess, session.Message{
				Role:      "assistant",
				Content:   finalText,
				Timestamp: time.Now().UTC(),
			})
		}
		if b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "message.done",
				Payload: map[string]any{
					"session_id": localSess,
					"run_id":     env.RunID,
					"text":       finalText,
				},
			})
		}
	}
}

// CreateSession creates a session on the Crush server and mirrors it in store.
func (b *Bridge) CreateSession(ctx context.Context, title string) (*session.Session, error) {
	if !b.IsReady() {
		return nil, errors.New("crush bridge is not ready")
	}
	wsID := b.workspaceID()
	if wsID == "" {
		return nil, errors.New("crush workspace not initialized")
	}

	var out struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	path := fmt.Sprintf("/v1/workspaces/%s/sessions", wsID)
	if err := b.doJSON(ctx, http.MethodPost, path, map[string]any{"title": title}, &out); err != nil {
		return nil, fmt.Errorf("create crush session: %w", err)
	}
	crushID := strings.TrimSpace(out.ID)
	if crushID == "" {
		return nil, errors.New("crush create session returned empty id")
	}

	var sess *session.Session
	var err error
	if b.store != nil {
		sess, err = b.store.CreateSessionWithID(crushID, title)
		if err != nil {
			return nil, err
		}
	} else {
		sess = &session.Session{
			ID:        crushID,
			Title:     title,
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
		}
	}

	b.stateMu.Lock()
	b.localToCrush[sess.ID] = crushID
	b.crushToLocal[crushID] = sess.ID
	b.stateMu.Unlock()

	return sess, nil
}

// StartRun submits a user prompt (and optional base64 image attachment) to Crush.
func (b *Bridge) StartRun(ctx context.Context, sessionID, content, source, imageB64 string) (string, error) {
	if b.estop.Load() {
		return "", agent.ErrEStopActive
	}
	if strings.TrimSpace(content) == "" && strings.TrimSpace(imageB64) == "" {
		return "", agent.ErrEmptyPrompt
	}
	if !b.IsReady() {
		return "", errors.New("crush bridge is not ready")
	}
	wsID := b.workspaceID()
	if wsID == "" {
		return "", errors.New("crush workspace not initialized")
	}

	var sessTitle string
	if b.store != nil {
		sess, err := b.store.GetSession(sessionID)
		if err != nil {
			return "", err
		}
		sessTitle = sess.Title
	}

	crushSessID, err := b.ensureCrushSession(ctx, wsID, sessionID, sessTitle)
	if err != nil {
		return "", err
	}

	type crushAttachment struct {
		FilePath string `json:"file_path"`
		FileName string `json:"file_name"`
		MimeType string `json:"mime_type"`
		Content  []byte `json:"content"`
	}

	var attachments []crushAttachment
	if strings.TrimSpace(imageB64) != "" {
		mimeType, rawB64 := splitImageDataURI(imageB64)
		rawBytes, decErr := base64.StdEncoding.DecodeString(rawB64)
		if decErr != nil {
			return "", fmt.Errorf("invalid image_b64: %w", decErr)
		}
		attachments = append(attachments, crushAttachment{
			FilePath: "capture.jpg",
			FileName: "capture.jpg",
			MimeType: mimeType,
			Content:  rawBytes,
		})
	}

	if b.store != nil {
		if err := b.store.AppendMessage(sessionID, session.Message{
			Role:      "user",
			Content:   content,
			Source:    source,
			Timestamp: time.Now().UTC(),
		}); err != nil {
			return "", err
		}
	}

	if b.clientID != "" {
		curSessPath := fmt.Sprintf("/v1/workspaces/%s/current-session?client_id=%s", wsID, b.clientID)
		_ = b.doJSON(ctx, http.MethodPost, curSessPath, map[string]any{"session_id": crushSessID}, nil)
	}
	b.ensurePineaMCPConnected(ctx, wsID)

	runID := newCrushID("run")
	b.stateMu.Lock()
	b.activeRuns[runID] = crushSessID
	delete(b.sessLastText, sessionID)
	b.stateMu.Unlock()

	payload := map[string]any{
		"session_id": crushSessID,
		"run_id":     runID,
		"prompt":     content,
	}
	if len(attachments) > 0 {
		payload["attachments"] = attachments
	}

	agentPath := fmt.Sprintf("/v1/workspaces/%s/agent", wsID)
	if err := b.doJSON(ctx, http.MethodPost, agentPath, payload, nil); err != nil {
		b.stateMu.Lock()
		delete(b.activeRuns, runID)
		b.stateMu.Unlock()
		return "", fmt.Errorf("start crush agent run: %w", err)
	}

	return runID, nil
}

func (b *Bridge) ensureCrushSession(ctx context.Context, wsID, localSessID, title string) (string, error) {
	b.stateMu.Lock()
	existing := b.localToCrush[localSessID]
	b.stateMu.Unlock()
	if existing != "" {
		return existing, nil
	}

	var out struct {
		ID string `json:"id"`
	}
	path := fmt.Sprintf("/v1/workspaces/%s/sessions", wsID)
	if err := b.doJSON(ctx, http.MethodPost, path, map[string]any{"title": title}, &out); err != nil {
		return "", fmt.Errorf("create crush session: %w", err)
	}
	crushID := strings.TrimSpace(out.ID)
	if crushID == "" {
		return "", errors.New("crush create session returned empty id")
	}

	b.stateMu.Lock()
	b.localToCrush[localSessID] = crushID
	b.crushToLocal[crushID] = localSessID
	b.stateMu.Unlock()
	return crushID, nil
}

// HasPermission reports whether id is a pending Crush permission request.
func (b *Bridge) HasPermission(id string) bool {
	b.stateMu.Lock()
	_, ok := b.pendingPerms[id]
	b.stateMu.Unlock()
	return ok
}

// ResolvePermission forwards a permission grant or denial to Crush.
func (b *Bridge) ResolvePermission(ctx context.Context, id string, approved bool, reason string) (bool, error) {
	return b.ResolvePermissionWithScope(ctx, id, approved, reason, "")
}

// ResolvePermissionWithScope forwards a permission grant or denial to Crush,
// supporting optional session-scoped allowance ("once" or "session").
func (b *Bridge) ResolvePermissionWithScope(ctx context.Context, id string, approved bool, _ string, scope string) (bool, error) {
	b.stateMu.Lock()
	rawPerm, ok := b.pendingPerms[id]
	toolName := b.pendingPermTools[id]
	if ok {
		delete(b.pendingPerms, id)
		delete(b.pendingPermTools, id)
	}
	b.stateMu.Unlock()
	if !ok {
		return false, nil
	}
	if toolName == "" {
		toolName = extractPermissionToolName(rawPerm)
	}

	wsID := b.workspaceID()
	if wsID == "" {
		return true, errors.New("crush workspace not initialized")
	}

	normalizedScope := strings.ToLower(strings.TrimSpace(scope))
	if !approved {
		if err := b.postPermissionGrant(ctx, wsID, rawPerm, "deny"); err != nil {
			return true, fmt.Errorf("grant crush permission: %w", err)
		}
	} else if normalizedScope == "session" {
		err := b.postPermissionGrant(ctx, wsID, rawPerm, "allow_session")
		if err != nil {
			var apiErr *crushAPIError
			if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
				err = b.postPermissionGrant(ctx, wsID, rawPerm, "allow")
			}
		}
		if err != nil {
			return true, fmt.Errorf("grant crush permission: %w", err)
		}
		if toolName != "" {
			b.stateMu.Lock()
			b.sessionAllowedTools[toolName] = true
			b.stateMu.Unlock()
		}
	} else {
		if err := b.postPermissionGrant(ctx, wsID, rawPerm, "allow"); err != nil {
			return true, fmt.Errorf("grant crush permission: %w", err)
		}
	}

	if b.bus != nil {
		b.bus.Publish(bus.Event{
			Type: "permission.resolved",
			Payload: map[string]any{
				"id":       id,
				"approved": approved,
			},
		})
	}
	return true, nil
}

func (b *Bridge) postPermissionGrant(ctx context.Context, wsID string, rawPerm json.RawMessage, action string) error {
	path := fmt.Sprintf("/v1/workspaces/%s/permissions/grant", wsID)
	payload := map[string]any{
		"permission": rawPerm,
		"action":     action,
	}
	return b.doJSON(ctx, http.MethodPost, path, payload, nil)
}

// SetEStop updates E-Stop state and cancels any active Crush session runs.
func (b *Bridge) SetEStop(ctx context.Context, active bool) error {
	b.estop.Store(active)
	if !active || !b.IsReady() {
		return nil
	}
	wsID := b.workspaceID()
	if wsID == "" {
		return nil
	}

	b.stateMu.Lock()
	sessSet := make(map[string]struct{}, len(b.activeRuns))
	for _, sid := range b.activeRuns {
		if sid != "" {
			sessSet[sid] = struct{}{}
		}
	}
	b.activeRuns = make(map[string]string)
	b.pendingPerms = make(map[string]json.RawMessage)
	b.pendingPermTools = make(map[string]string)
	b.stateMu.Unlock()

	var firstErr error
	for sid := range sessSet {
		cancelPath := fmt.Sprintf("/v1/workspaces/%s/agent/sessions/%s/cancel", wsID, sid)
		if err := b.doJSON(ctx, http.MethodPost, cancelPath, map[string]any{}, nil); err != nil && firstErr == nil {
			firstErr = err
		}
		clearPath := fmt.Sprintf("/v1/workspaces/%s/agent/sessions/%s/prompts/clear", wsID, sid)
		if err := b.doJSON(ctx, http.MethodPost, clearPath, map[string]any{}, nil); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Stop gracefully shuts down the Crush server and kills its process group if it
// does not exit within the shutdown grace period.
func (b *Bridge) Stop(ctx context.Context) error {
	b.ready.Store(false)
	b.mcpReady.Store(false)

	b.ctxMu.Lock()
	if b.cancel != nil {
		b.cancel()
	}
	b.ctxMu.Unlock()

	b.procMu.Lock()
	cmd := b.cmd
	pgid := b.pgid
	procDone := b.procDone
	b.procMu.Unlock()

	shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if b.crushURL != "" && (cmd != nil || b.workspaceID() != "") {
		_ = b.doJSON(shutCtx, http.MethodPost, "/v1/control", map[string]any{"command": "shutdown"}, nil)
	}

	if cmd == nil || procDone == nil {
		b.closeLogFile()
		return nil
	}

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-procDone:
		b.closeLogFile()
		return nil
	case <-ctx.Done():
	case <-timer.C:
	}

	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	} else if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	select {
	case <-procDone:
	case <-time.After(1 * time.Second):
	}
	b.closeLogFile()
	return nil
}

func (b *Bridge) closeLogFile() {
	b.procMu.Lock()
	f := b.logFile
	b.logFile = nil
	b.procMu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

func (b *Bridge) baseContext() context.Context {
	b.ctxMu.Lock()
	ctx := b.ctx
	b.ctxMu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (b *Bridge) stopStaleCrush(parentCtx context.Context) {
	if strings.TrimSpace(b.crushURL) == "" {
		return
	}
	probeCtx, cancel := context.WithTimeout(parentCtx, 600*time.Millisecond)
	err := b.doJSON(probeCtx, http.MethodGet, "/v1/health", nil, nil)
	cancel()
	if err != nil {
		return
	}
	shutCtx, shutCancel := context.WithTimeout(parentCtx, 800*time.Millisecond)
	_ = b.doJSON(shutCtx, http.MethodPost, "/v1/control", map[string]any{"command": "shutdown"}, nil)
	shutCancel()

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		checkCtx, checkCancel := context.WithTimeout(parentCtx, 300*time.Millisecond)
		err := b.doJSON(checkCtx, http.MethodGet, "/v1/health", nil, nil)
		checkCancel()
		if err != nil {
			return
		}
		select {
		case <-parentCtx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
		}
	}
}

func (b *Bridge) workspaceID() string {
	b.wsMu.RLock()
	id := b.wsID
	b.wsMu.RUnlock()
	return id
}

func (b *Bridge) ensurePineaMCPLoop(ctx context.Context, wsID string) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	for {
		if b.ensurePineaMCPConnected(ctx, wsID) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
		}
	}
}

// ensurePineaMCPConnected checks Crush MCP server states and starts/refreshes
// the pinea HTTP MCP server when device-app finishes binding :8080 after core startup.
func (b *Bridge) ensurePineaMCPConnected(ctx context.Context, wsID string) bool {
	if b.mcpReady.Load() {
		return true
	}
	statesPath := fmt.Sprintf("/v1/workspaces/%s/mcp/states", wsID)
	var states map[string]struct {
		State     string `json:"state"`
		ToolCount int    `json:"tool_count"`
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := b.doJSON(checkCtx, http.MethodGet, statesPath, nil, &states); err != nil {
		return false
	}
	if st, ok := states["pinea"]; ok && st.State == "connected" && st.ToolCount > 0 {
		b.mcpReady.Store(true)
		return true
	}
	startPath := fmt.Sprintf("/v1/workspaces/%s/mcp/start", wsID)
	_ = b.doJSON(checkCtx, http.MethodPost, startPath, map[string]any{"name": "pinea"}, nil)
	refreshPath := fmt.Sprintf("/v1/workspaces/%s/mcp/refresh-tools", wsID)
	_ = b.doJSON(checkCtx, http.MethodPost, refreshPath, map[string]any{"name": "pinea"}, nil)
	if err := b.doJSON(checkCtx, http.MethodGet, statesPath, nil, &states); err == nil {
		if st, ok := states["pinea"]; ok && st.State == "connected" && st.ToolCount > 0 {
			b.mcpReady.Store(true)
			return true
		}
	}
	return false
}

func (b *Bridge) resolveLocalSessionID(crushSessID string) string {
	if crushSessID == "" {
		return ""
	}
	b.stateMu.Lock()
	local := b.crushToLocal[crushSessID]
	b.stateMu.Unlock()
	if local != "" {
		return local
	}
	return crushSessID
}

type crushAPIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *crushAPIError) Error() string {
	return fmt.Sprintf("crush API %s %s returned %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

func (b *Bridge) doJSON(ctx context.Context, method, path string, body any, dst any) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, b.crushURL+path, bodyReader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &crushAPIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(respBytes)),
		}
	}
	if dst != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("decode crush response: %w", err)
		}
	}
	return nil
}

func extractPermissionToolName(rawPerm json.RawMessage) string {
	var perm struct {
		ToolName string `json:"tool_name"`
		Tool     string `json:"tool"`
		Name     string `json:"name"`
	}
	if err := json.Unmarshal(rawPerm, &perm); err != nil {
		return ""
	}
	return firstNonEmpty(perm.ToolName, perm.Tool, perm.Name)
}

func resolveLocalBaseURL(listenAddr string) string {
	raw := strings.TrimSpace(listenAddr)
	if raw == "" {
		return "http://127.0.0.1:4096/v1"
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		u := strings.TrimRight(raw, "/")
		if !strings.HasSuffix(u, "/v1") {
			u += "/v1"
		}
		return u
	}
	host, port, err := net.SplitHostPort(raw)
	if err == nil {
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		return fmt.Sprintf("http://%s/v1", net.JoinHostPort(host, port))
	}
	return "http://" + strings.TrimRight(raw, "/") + "/v1"
}

func mergeChildEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, over := overrides[k]; over {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func (b *Bridge) emitToolCallParts(localSess, runID string, rawParts json.RawMessage) {
	trimmed := bytes.TrimSpace(rawParts)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return
	}
	var parts []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return
	}
	for _, p := range parts {
		if p.Type != "tool_call" || len(bytes.TrimSpace(p.Data)) == 0 {
			continue
		}
		var tc struct {
			ID          string          `json:"id"`
			Name        string          `json:"name"`
			Input       json.RawMessage `json:"input"`
			Finished    bool            `json:"finished"`
			StartedAtMs int64           `json:"started_at_ms"`
		}
		if err := json.Unmarshal(p.Data, &tc); err != nil {
			continue
		}
		if tc.Name == "" || (!tc.Finished && tc.StartedAtMs == 0) {
			continue
		}
		dedupKey := tc.ID
		if dedupKey == "" {
			dedupKey = fmt.Sprintf("%s:%s:%s", localSess, runID, tc.Name)
		}
		b.stateMu.Lock()
		already := b.seenToolStart[dedupKey]
		b.seenToolStart[dedupKey] = true
		b.stateMu.Unlock()
		if already {
			continue
		}
		argsMap := parseCrushArgsMap(tc.Input)
		if b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "tool.start",
				Payload: map[string]any{
					"session_id": localSess,
					"run_id":     runID,
					"tool":       tc.Name,
					"args":       argsMap,
				},
			})
		}
	}
}

func (b *Bridge) emitToolResultParts(localSess, runID string, rawParts json.RawMessage) {
	trimmed := bytes.TrimSpace(rawParts)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return
	}
	var parts []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return
	}
	for _, p := range parts {
		if p.Type != "tool_result" || len(bytes.TrimSpace(p.Data)) == 0 {
			continue
		}
		var tr struct {
			ToolCallID string `json:"tool_call_id"`
			Name       string `json:"name"`
			Content    string `json:"content"`
			IsError    bool   `json:"is_error"`
		}
		if err := json.Unmarshal(p.Data, &tr); err != nil {
			continue
		}
		if tr.Name == "" && tr.ToolCallID == "" {
			continue
		}
		dedupKey := tr.ToolCallID
		if dedupKey == "" {
			dedupKey = fmt.Sprintf("%s:%s:%s", localSess, runID, tr.Name)
		}
		b.stateMu.Lock()
		already := b.seenToolEnd[dedupKey]
		b.seenToolEnd[dedupKey] = true
		b.stateMu.Unlock()
		if already {
			continue
		}
		if b.bus != nil {
			b.bus.Publish(bus.Event{
				Type: "tool.end",
				Payload: map[string]any{
					"session_id": localSess,
					"run_id":     runID,
					"tool":       tr.Name,
					"ok":         !tr.IsError,
					"output":     tr.Content,
				},
			})
		}
	}
}

func extractCrushMessageText(rawContent, rawParts json.RawMessage, fallbackText string) string {
	if s := extractRawString(rawContent); s != "" {
		return s
	}
	var sb strings.Builder
	for _, candidate := range []json.RawMessage{rawParts, rawContent} {
		trimmed := bytes.TrimSpace(candidate)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Data *struct {
				Text string `json:"text"`
			} `json:"data"`
		}
		if err := json.Unmarshal(trimmed, &parts); err == nil {
			for _, p := range parts {
				if p.Type != "" && p.Type != "text" {
					continue
				}
				if p.Text != "" {
					sb.WriteString(p.Text)
				} else if p.Data != nil && p.Data.Text != "" {
					sb.WriteString(p.Data.Text)
				}
			}
			if sb.Len() > 0 {
				return sb.String()
			}
		}
	}
	return fallbackText
}

func extractRawString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return ""
}

func extractPermissionObject(full, permField, reqField json.RawMessage) json.RawMessage {
	for _, cand := range []json.RawMessage{permField, reqField} {
		trimmed := bytes.TrimSpace(cand)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			out := make([]byte, len(trimmed))
			copy(out, trimmed)
			return out
		}
	}
	trimmed := bytes.TrimSpace(full)
	out := make([]byte, len(trimmed))
	copy(out, trimmed)
	return out
}

func parseCrushArgsMap(candidates ...json.RawMessage) map[string]any {
	for _, raw := range candidates {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		if trimmed[0] == '"' {
			var unquoted string
			if err := json.Unmarshal(trimmed, &unquoted); err == nil {
				trimmed = bytes.TrimSpace([]byte(unquoted))
			}
		}
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var m map[string]any
			if err := json.Unmarshal(trimmed, &m); err == nil && m != nil {
				return m
			}
		}
	}
	return map[string]any{}
}

func splitImageDataURI(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "data:") {
		if header, payload, ok := strings.Cut(s, ","); ok {
			mime := "image/jpeg"
			meta := strings.TrimPrefix(header, "data:")
			if mimePart, _, hasSemi := strings.Cut(meta, ";"); hasSemi && strings.TrimSpace(mimePart) != "" {
				mime = strings.TrimSpace(mimePart)
			} else if !hasSemi && strings.TrimSpace(meta) != "" {
				mime = strings.TrimSpace(meta)
			}
			return mime, payload
		}
	}
	return "image/jpeg", s
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func runCacheKey(sessionID, runID string) string {
	return sessionID + "\x00" + runID
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func newCrushID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
