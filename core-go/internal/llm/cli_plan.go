package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"pinea-core/internal/config"
)

// cliRunMu serializes CLI subprocess execution to protect memory on 447 MiB devices.
var cliRunMu sync.Mutex

type CLIPlanClient struct {
	provider    string
	cliPath     string
	model       string
	apiKey      string
	authMode    string
	proxyURL    string
	subProvider string
	codexHome   string
	hermesHome  string
	timeout     time.Duration
}

func NewCLIPlanClient(cfg config.LLMConfig, cliPath string) *CLIPlanClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &CLIPlanClient{
		provider:    cfg.Provider,
		cliPath:     cliPath,
		model:       cfg.Model,
		apiKey:      cfg.APIKey,
		authMode:    cfg.AuthMode,
		proxyURL:    cfg.ProxyURL,
		subProvider: cfg.SubProvider,
		codexHome:   cfg.CodexHome,
		hermesHome:  cfg.HermesHome,
		timeout:     timeout,
	}
}

func cliBinaryName(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "chatgpt_plan":
		return "codex"
	case "hermes":
		return "hermes"
	case "antigravity", "agy":
		return "agy"
	case "qoder", "qodercli":
		return "qodercli"
	case "codebuddy":
		return "codebuddy"
	case "gemini_plan":
		return "gemini"
	case "claude_plan", "claude_code":
		return "claude"
	default:
		return provider
	}
}

func isVirtualPlanModel(provider, model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "chatgpt_plan":
		return m == "codex-plan" || m == "chatgpt-plan" || m == "chatgpt_plan"
	case "gemini_plan", "antigravity":
		return m == "gemini-plan" || m == "gemini_plan" || m == "agy-plan"
	case "claude_plan", "claude_code":
		return m == "claude-plan" || m == "claude_plan"
	case "hermes":
		return m == "hermes-plan"
	case "qoder":
		return m == "qoder-plan"
	case "codebuddy":
		return m == "codebuddy-plan"
	default:
		return false
	}
}

func (c *CLIPlanClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(string)) (*ChatResponse, error) {
	if strings.TrimSpace(c.cliPath) == "" {
		return nil, fmt.Errorf("%s CLI not found in PATH", cliBinaryName(c.provider))
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(c.model)
	}
	if isVirtualPlanModel(c.provider, model) {
		model = ""
	}

	isCodex := c.provider == "codex" || c.provider == "chatgpt_plan"
	isHermes := c.provider == "hermes"
	prompt := buildFlatPrompt(req, !isCodex && !isHermes)

	var args []string
	var cleanupImg func()
	envOverrides := make(map[string]string)

	switch c.provider {
	case "codex", "chatgpt_plan":
		args = []string{"exec", "--json", "--sandbox", "read-only", "--ephemeral", "--skip-git-repo-check"}
		if model != "" {
			args = append(args, "-m", model)
		}
		if imgB64 := lastUserImageB64(req.Messages); imgB64 != "" {
			imgPath, cleanup, err := writeTempJPEG(imgB64)
			if err != nil {
				return nil, err
			}
			cleanupImg = cleanup
			args = append(args, "-i", imgPath)
		}
		args = append(args, prompt)
		if c.codexHome != "" {
			if err := os.MkdirAll(c.codexHome, 0o700); err != nil {
				if cleanupImg != nil {
					cleanupImg()
				}
				return nil, fmt.Errorf("create CODEX_HOME %s: %w", c.codexHome, err)
			}
			_ = os.Chmod(c.codexHome, 0o700)
			envOverrides["CODEX_HOME"] = c.codexHome
		}
		if c.apiKey != "" && c.authMode == "api_key" {
			envOverrides["OPENAI_API_KEY"] = c.apiKey
		}

	case "hermes":
		args = []string{"chat", "-q", prompt, "--format", "stream-json", "--safe-mode"}
		if model != "" {
			args = append(args, "-m", model)
		}
		if c.subProvider != "" {
			args = append(args, "--provider", c.subProvider)
		}
		if imgB64 := lastUserImageB64(req.Messages); imgB64 != "" {
			imgPath, cleanup, err := writeTempJPEG(imgB64)
			if err != nil {
				return nil, err
			}
			cleanupImg = cleanup
			args = append(args, "--image", imgPath)
		}
		if c.hermesHome != "" {
			if err := os.MkdirAll(c.hermesHome, 0o700); err != nil {
				if cleanupImg != nil {
					cleanupImg()
				}
				return nil, fmt.Errorf("create HERMES_HOME %s: %w", c.hermesHome, err)
			}
			_ = os.Chmod(c.hermesHome, 0o700)
			envOverrides["HERMES_HOME"] = c.hermesHome
		}
		if c.apiKey != "" {
			switch c.subProvider {
			case "openrouter":
				envOverrides["OPENROUTER_API_KEY"] = c.apiKey
			case "anthropic":
				envOverrides["ANTHROPIC_API_KEY"] = c.apiKey
			case "gemini":
				envOverrides["GEMINI_API_KEY"] = c.apiKey
			case "zai":
				envOverrides["ZAI_API_KEY"] = c.apiKey
			case "nous":
				envOverrides["NOUS_API_KEY"] = c.apiKey
			}
		}

	case "antigravity", "agy":
		args = []string{"-p", prompt, "--output-format", "stream-json", "--no-server", "--disable-slash-commands"}
		if model != "" {
			args = append(args, "-m", model)
		}
		if c.apiKey != "" {
			envOverrides["GEMINI_API_KEY"] = c.apiKey
		}

	case "gemini_plan":
		args = []string{"-p", prompt, "-o", "stream-json", "--approval-mode", "plan"}
		if model != "" {
			args = append(args, "-m", model)
		}

	case "claude_plan", "claude_code":
		args = []string{"-p", prompt, "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--tools", ""}
		if model != "" {
			args = append(args, "--model", model)
		}
		if c.apiKey != "" {
			if c.authMode == "bearer" {
				envOverrides["ANTHROPIC_AUTH_TOKEN"] = c.apiKey
			} else {
				envOverrides["ANTHROPIC_API_KEY"] = c.apiKey
			}
		}

	case "qoder", "qodercli":
		args = []string{"-p", prompt}
		if c.apiKey != "" {
			envOverrides["QODER_PERSONAL_ACCESS_TOKEN"] = c.apiKey
		}

	case "codebuddy":
		args = []string{"-p", prompt}
		if c.apiKey != "" {
			envOverrides["CODEBUDDY_API_KEY"] = c.apiKey
		}

	default:
		return nil, fmt.Errorf("unsupported CLI plan provider: %s", c.provider)
	}
	if cleanupImg != nil {
		defer cleanupImg()
	}

	cliRunMu.Lock()
	defer cliRunMu.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if c.timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, c.cliPath, args...)
	cmd.Env = buildChildEnv(os.Environ(), c.proxyURL, envOverrides)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("cli stdout pipe: %w", err)
	}
	stderrBuf := &limitedBuffer{limit: 16 * 1024}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", c.cliPath, err)
	}

	var fullText strings.Builder
	emitDelta := func(delta string) {
		if delta == "" {
			return
		}
		fullText.WriteString(delta)
		if onDelta != nil {
			onDelta(delta)
		}
	}

	parser := newCLIStreamParser(c.provider, emitDelta)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		parser.feedLine(scanner.Text())
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	if runCtx.Err() != nil {
		return nil, runCtx.Err()
	}
	if scanErr != nil {
		return nil, fmt.Errorf("read %s stdout: %w", cliBinaryName(c.provider), scanErr)
	}
	if waitErr != nil {
		errMsg := parser.lastError
		if errMsg == "" {
			errMsg = strings.TrimSpace(stderrBuf.String())
		}
		if errMsg != "" {
			return nil, fmt.Errorf("%s failed: %s: %w", cliBinaryName(c.provider), errMsg, waitErr)
		}
		return nil, fmt.Errorf("%s failed: %w", cliBinaryName(c.provider), waitErr)
	}

	content := fullText.String()
	if len(req.Tools) > 0 {
		clean, calls := ExtractTextToolCalls(content)
		if len(calls) > 0 {
			return &ChatResponse{
				Content:      clean,
				ToolCalls:    calls,
				FinishReason: "tool_calls",
			}, nil
		}
	}
	return &ChatResponse{
		Content:      content,
		FinishReason: "stop",
	}, nil
}

func buildChildEnv(base []string, proxyURL string, overrides map[string]string) []string {
	env := AppendProxyEnv(base, proxyURL)
	if len(overrides) == 0 {
		return env
	}
	out := make([]string, 0, len(env)+len(overrides))
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, over := overrides[key]; over {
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

type cliStreamParser struct {
	provider            string
	emit                func(string)
	codexItems          map[string]string
	geminiSawDelta      bool
	claudeSawDelta      bool
	claudePrevAssistant string
	hermesSawDelta      bool
	hermesPrevText      string
	plainLineSeen       bool
	lastError           string
}

func newCLIStreamParser(provider string, emit func(string)) *cliStreamParser {
	return &cliStreamParser{
		provider:   provider,
		emit:       emit,
		codexItems: make(map[string]string),
	}
}

func (p *cliStreamParser) feedLine(raw string) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	if !strings.HasPrefix(line, "{") {
		if p.provider == "qoder" || p.provider == "qodercli" || p.provider == "codebuddy" {
			if p.plainLineSeen {
				p.emit("\n" + raw)
			} else {
				p.plainLineSeen = true
				p.emit(raw)
			}
		}
		return
	}

	switch p.provider {
	case "codex", "chatgpt_plan":
		p.feedCodexLine(line)
	case "gemini_plan":
		p.feedGeminiLine(line)
	case "claude_plan", "claude_code":
		p.feedClaudeLine(line)
	case "hermes":
		p.feedHermesLine(line)
	case "antigravity", "agy":
		p.feedAgyLine(line)
	case "qoder", "qodercli", "codebuddy":
		p.feedHermesLine(line)
	}
}

func (p *cliStreamParser) feedCodexLine(line string) {
	var ev struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}
	switch ev.Type {
	case "item.updated", "item.completed":
		if ev.Item.Type != "agent_message" {
			return
		}
		if ev.Delta != "" && ev.Item.Text == "" {
			id := ev.Item.ID
			p.codexItems[id] += ev.Delta
			p.emit(ev.Delta)
			return
		}
		if ev.Item.Text == "" {
			return
		}
		id := ev.Item.ID
		prev := p.codexItems[id]
		if strings.HasPrefix(ev.Item.Text, prev) {
			delta := ev.Item.Text[len(prev):]
			p.codexItems[id] = ev.Item.Text
			p.emit(delta)
		} else if ev.Item.Text != prev {
			p.codexItems[id] = ev.Item.Text
			p.emit(ev.Item.Text)
		}
	case "turn.failed", "error":
		if ev.Error.Message != "" {
			p.lastError = ev.Error.Message
		} else if ev.Message != "" {
			p.lastError = ev.Message
		}
	}
}

func (p *cliStreamParser) feedGeminiLine(line string) {
	var ev struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content string `json:"content"`
		Delta   bool   `json:"delta"`
		Status  string `json:"status"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}
	switch ev.Type {
	case "message":
		if ev.Role != "assistant" || ev.Content == "" {
			return
		}
		if ev.Delta {
			p.geminiSawDelta = true
			p.emit(ev.Content)
			return
		}
		if !p.geminiSawDelta {
			p.emit(ev.Content)
		}
	case "error":
		if ev.Message != "" {
			p.lastError = ev.Message
		} else if ev.Error.Message != "" {
			p.lastError = ev.Error.Message
		}
	case "result":
		if ev.Status == "error" && ev.Error.Message != "" {
			p.lastError = ev.Error.Message
		}
	}
}

func (p *cliStreamParser) feedAgyLine(line string) {
	var probe struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Delta   json.RawMessage `json:"delta"`
		Event   json.RawMessage `json:"event"`
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &probe); err != nil {
		return
	}
	if len(probe.Event) > 0 || probe.Type == "stream_event" || probe.Type == "content_block_delta" || probe.Type == "assistant" {
		p.feedClaudeLine(line)
		return
	}
	if probe.Type == "message" && probe.Role == "assistant" {
		p.feedGeminiLine(line)
		return
	}
	p.feedHermesLine(line)
}

func (p *cliStreamParser) feedHermesLine(line string) {
	var ev struct {
		Type    string          `json:"type"`
		Event   string          `json:"event"`
		Role    string          `json:"role"`
		Text    string          `json:"text"`
		Delta   json.RawMessage `json:"delta"`
		Content string          `json:"content"`
		Result  string          `json:"result"`
		Status  string          `json:"status"`
		IsError bool            `json:"is_error"`
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}
	evType := strings.ToLower(strings.TrimSpace(ev.Type))
	if evType == "" {
		evType = strings.ToLower(strings.TrimSpace(ev.Event))
	}

	if evType == "error" || evType == "turn.failed" || ev.IsError || ev.Status == "error" {
		errMsg := parseFlexibleError(ev.Error)
		if errMsg == "" {
			errMsg = ev.Message
		}
		if errMsg == "" && ev.IsError {
			errMsg = ev.Result
		}
		if errMsg != "" {
			p.lastError = errMsg
		}
		return
	}

	deltaStr, deltaBool := parseFlexibleDelta(ev.Delta)
	if deltaStr != "" {
		p.hermesSawDelta = true
		p.hermesPrevText += deltaStr
		p.emit(deltaStr)
		return
	}
	if deltaBool && (ev.Content != "" || ev.Text != "") {
		chunk := ev.Content
		if chunk == "" {
			chunk = ev.Text
		}
		p.hermesSawDelta = true
		p.hermesPrevText += chunk
		p.emit(chunk)
		return
	}
	if (evType == "delta" || evType == "text_delta" || evType == "chunk") && (ev.Text != "" || ev.Content != "") {
		chunk := ev.Text
		if chunk == "" {
			chunk = ev.Content
		}
		p.hermesSawDelta = true
		p.hermesPrevText += chunk
		p.emit(chunk)
		return
	}

	candidate := ev.Text
	if candidate == "" {
		candidate = ev.Content
	}
	if candidate == "" && evType == "result" {
		candidate = ev.Result
	}
	if candidate == "" && ev.Result != "" {
		candidate = ev.Result
	}
	if candidate == "" {
		return
	}

	if evType == "result" && p.hermesSawDelta {
		return
	}
	if p.hermesPrevText != "" && strings.HasPrefix(candidate, p.hermesPrevText) {
		rem := candidate[len(p.hermesPrevText):]
		p.hermesPrevText = candidate
		p.emit(rem)
	} else if !p.hermesSawDelta && candidate != p.hermesPrevText {
		p.hermesPrevText = candidate
		p.emit(candidate)
	}
}

func parseFlexibleDelta(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, false
		}
	}
	if bytes.Equal(trimmed, []byte("true")) {
		return "", true
	}
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj.Text != "" {
		return obj.Text, false
	}
	return "", false
}

func parseFlexibleError(raw json.RawMessage) string {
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
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return obj.Message
	}
	return ""
}

func (p *cliStreamParser) feedClaudeLine(line string) {
	var ev struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
		Event   *struct {
			Type  string `json:"type"`
			Delta *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		} `json:"event"`
		Delta *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
		Message *struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
		Content json.RawMessage `json:"content"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}

	evType := ev.Type
	delta := ev.Delta
	if evType == "stream_event" && ev.Event != nil {
		evType = ev.Event.Type
		delta = ev.Event.Delta
	}

	switch evType {
	case "content_block_delta":
		if delta != nil && delta.Text != "" {
			p.claudeSawDelta = true
			p.emit(delta.Text)
		}
	case "assistant":
		if p.claudeSawDelta {
			return
		}
		text := extractClaudeAssistantText(ev.Message, ev.Content)
		if text == "" {
			return
		}
		if p.claudePrevAssistant != "" && strings.HasPrefix(text, p.claudePrevAssistant) {
			rem := text[len(p.claudePrevAssistant):]
			p.claudePrevAssistant = text
			p.emit(rem)
		} else {
			p.claudePrevAssistant = text
			p.emit(text)
		}
	case "result":
		if ev.IsError {
			if ev.Result != "" {
				p.lastError = ev.Result
			} else if ev.Error.Message != "" {
				p.lastError = ev.Error.Message
			}
		}
	case "error":
		if ev.Error.Message != "" {
			p.lastError = ev.Error.Message
		}
	}
}

func extractClaudeAssistantText(msg *struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}, rawContent json.RawMessage) string {
	var sb strings.Builder
	if msg != nil {
		for _, part := range msg.Content {
			if part.Type == "" || part.Type == "text" {
				sb.WriteString(part.Text)
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	trimmed := bytes.TrimSpace(rawContent)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	if trimmed[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &parts); err == nil {
			for _, part := range parts {
				if part.Type == "" || part.Type == "text" {
					sb.WriteString(part.Text)
				}
			}
		}
	}
	return sb.String()
}

func buildToolInstructionBlock(tools []ToolDefinition) string {
	if len(tools) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("Available tools (invoke ONLY by emitting exact <pinea_tool_call> JSON tags, no markdown fences around the tag):\n")
	for _, t := range tools {
		paramsJSON := "{}"
		if len(t.Function.Parameters) > 0 {
			if raw, err := json.Marshal(t.Function.Parameters); err == nil {
				paramsJSON = string(raw)
			}
		}
		sb.WriteString(fmt.Sprintf("- %s: %s (parameters: %s)\n", t.Function.Name, t.Function.Description, paramsJSON))
	}
	sb.WriteString(`Format: <pinea_tool_call>{"name":"tool_name","arguments":{...}}</pinea_tool_call>`)
	return sb.String()
}

func buildFlatPrompt(req ChatRequest, includeImageNote bool) string {
	var sb strings.Builder
	for _, m := range req.Messages {
		if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
			sb.WriteString("[System]\n")
			sb.WriteString(m.Content)
			sb.WriteString("\n\n")
		}
	}
	if toolBlock := buildToolInstructionBlock(req.Tools); toolBlock != "" {
		sb.WriteString(toolBlock)
		sb.WriteString("\n\n")
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			continue
		case "user":
			sb.WriteString("[User]\n")
			sb.WriteString(m.Content)
			if includeImageNote && m.ImageB64 != "" {
				sb.WriteString("\n[Image attached]")
			}
			sb.WriteString("\n\n")
		case "assistant":
			sb.WriteString("[Assistant]\n")
			if m.Content != "" {
				sb.WriteString(m.Content)
				sb.WriteString("\n")
			}
			for _, tc := range m.ToolCalls {
				args := strings.TrimSpace(tc.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				sb.WriteString(fmt.Sprintf(`<pinea_tool_call>{"name":%q,"arguments":%s}</pinea_tool_call>`+"\n", tc.Function.Name, args))
			}
			sb.WriteString("\n")
		case "tool":
			sb.WriteString(fmt.Sprintf("[Tool Result (%s)]\n%s\n\n", m.ToolCallID, m.Content))
		}
	}
	return strings.TrimSpace(sb.String())
}

func lastUserImageB64(msgs []ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && strings.TrimSpace(msgs[i].ImageB64) != "" {
			return msgs[i].ImageB64
		}
	}
	return ""
}

func stripDataURIPrefix(b64 string) string {
	b64 = strings.TrimSpace(b64)
	if strings.HasPrefix(b64, "data:") {
		if idx := strings.Index(b64, ","); idx >= 0 {
			return b64[idx+1:]
		}
	}
	return b64
}

func writeTempJPEG(b64 string) (string, func(), error) {
	raw, err := base64.StdEncoding.DecodeString(stripDataURIPrefix(b64))
	if err != nil {
		return "", nil, fmt.Errorf("decode image_b64: %w", err)
	}
	f, err := os.CreateTemp("", "pinea-cli-img-*.jpg")
	if err != nil {
		return "", nil, fmt.Errorf("create temp image: %w", err)
	}
	path := f.Name()
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(path)
		return "", nil, fmt.Errorf("write temp image: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", nil, fmt.Errorf("close temp image: %w", err)
	}
	return path, func() { _ = os.Remove(path) }, nil
}

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
