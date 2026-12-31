package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

const (
	defaultBashTimeout = 15 * time.Second
	maxBashTimeout     = 60 * time.Second
	maxBashOutputBytes = 8 * 1024
	bashWaitDelay      = 200 * time.Millisecond
)

var (
	hardenedRmCombinedRegex = regexp.MustCompile(`(?i)(?:^|[;&|(\s])(?:/bin/|/usr/bin/)?rm\s+(?:-[a-zA-Z]*[rR][a-zA-Z]*f[a-zA-Z]*|-[a-zA-Z]*f[a-zA-Z]*[rR][a-zA-Z]*)\s+(?:-[a-zA-Z-]+\s+)*/\*?(?:\s|$|[;|&)])`)
	hardenedRmSplitRegex    = regexp.MustCompile(`(?i)(?:^|[;&|(\s])(?:/bin/|/usr/bin/)?rm\s+(?:-[rRfF]+\s+|--recursive\s+|--force\s+|--no-preserve-root\s+){2,}/\*?(?:\s|$|[;|&)])`)
	hardenedForkBombRegex   = regexp.MustCompile(`(?i):\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`)
)

type BashTool struct {
	workspaceDir    string
	blockedPatterns []string
	blockedRegexes  []*regexp.Regexp
}

func NewBashTool(workspaceDir string, blockedPatterns []string) *BashTool {
	var regexes []*regexp.Regexp
	var patterns []string
	seenRe := make(map[string]struct{})
	addRegex := func(re *regexp.Regexp) {
		if re == nil {
			return
		}
		if _, ok := seenRe[re.String()]; ok {
			return
		}
		seenRe[re.String()] = struct{}{}
		regexes = append(regexes, re)
	}

	for _, p := range blockedPatterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		lower := strings.ToLower(p)
		if lower == "rm -rf /" || lower == "rm -rf /*" {
			addRegex(hardenedRmCombinedRegex)
			addRegex(hardenedRmSplitRegex)
			continue
		}
		if strings.Contains(lower, ":(){") {
			addRegex(hardenedForkBombRegex)
			continue
		}
		if re, err := regexp.Compile("(?i)" + p); err == nil {
			addRegex(re)
		} else {
			patterns = append(patterns, lower)
			if qre, qerr := regexp.Compile("(?i)" + regexp.QuoteMeta(p)); qerr == nil {
				addRegex(qre)
			}
		}
		if regexp.QuoteMeta(p) == p {
			patterns = append(patterns, lower)
		}
	}
	return &BashTool{
		workspaceDir:    workspaceDir,
		blockedPatterns: patterns,
		blockedRegexes:  regexes,
	}
}

func (t *BashTool) Name() string        { return "bash" }
func (t *BashTool) Description() string { return "Run a shell command in the workspace with timeout and 8KB output cap." }
func (t *BashTool) HighRisk() bool      { return true }
func (t *BashTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":         map[string]any{"type": "string", "description": "Shell command to execute"},
			"timeout_seconds": map[string]any{"type": "integer", "description": "Optional timeout in seconds (max 60)"},
		},
		"required": []string{"command"},
	}
}

func normalizeBashCommand(command string) string {
	var b strings.Builder
	b.Grow(len(command))
	lastSpace := true
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\'' || r == '"' {
			continue
		}
		if r == '\\' && i+1 < len(runes) && !unicode.IsSpace(runes[i+1]) {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

func (t *BashTool) IsBlocked(command string) (string, bool) {
	normalized := normalizeBashCommand(command)
	lowerRaw := strings.ToLower(command)
	lowerNorm := strings.ToLower(normalized)
	for _, pat := range t.blockedPatterns {
		if strings.Contains(lowerRaw, pat) || strings.Contains(lowerNorm, pat) {
			return pat, true
		}
	}
	for _, re := range t.blockedRegexes {
		if re.MatchString(command) || re.MatchString(normalized) {
			return re.String(), true
		}
	}
	return "", false
}

func (t *BashTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}](raw)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Command) == "" {
		return "", fmt.Errorf("command is required")
	}
	if pat, blocked := t.IsBlocked(args.Command); blocked {
		return "", fmt.Errorf("command blocked by safety pattern %q", pat)
	}

	timeout := defaultBashTimeout
	if args.TimeoutSeconds > 0 {
		timeout = time.Duration(args.TimeoutSeconds) * time.Second
		if timeout > maxBashTimeout {
			timeout = maxBashTimeout
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "sh", "-c", args.Command)
	if t.workspaceDir != "" {
		cmd.Dir = t.workspaceDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = bashWaitDelay

	buf := &cappedBuffer{limit: maxBashOutputBytes}
	cmd.Stdout = buf
	cmd.Stderr = buf

	runErr := cmd.Run()
	out := buf.String()
	if buf.Truncated() {
		out += "\n...[output truncated at 8KB]"
	}
	if runErr != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return out, fmt.Errorf("command timed out after %s", timeout)
		}
		if ctx.Err() != nil {
			return out, fmt.Errorf("command canceled: %w", ctx.Err())
		}
		return out, fmt.Errorf("command failed: %w", runErr)
	}
	return out, nil
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	total := len(p)
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.truncated = true
		return total, nil
	}
	if len(p) > remaining {
		c.buf.Write(p[:remaining])
		c.truncated = true
		return total, nil
	}
	c.buf.Write(p)
	return total, nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *cappedBuffer) Truncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}
