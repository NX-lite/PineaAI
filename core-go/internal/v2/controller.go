package v2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const BuiltinKVMInstructions = `KVM tips:
- Call native ` + "`pinea_device`" + ` tools directly (` + "`capture_screen({})`" + `, ` + "`hid_action({...})`" + `, ` + "`wait({\"ms\": 700})`" + `, ` + "`use_skill({\"name\": \"...\"})`" + `, ` + "`mcp__<server>__<tool>({...})`" + `); do NOT wrap MCP or skill calls in ` + "`bash`" + `.
- Before opening an app or guessing OS shortcuts, call ` + "`capture_screen({})`" + ` once to inspect the visible desktop/taskbar/OS.
- After calling ` + "`capture_screen({})`" + `, the captured image is automatically attached to your visual context on the next turn; describe only what is actually visible and never guess unseen UI.
- All ` + "`x`" + ` and ` + "`y`" + ` coordinates MUST be normalized ` + "`[0..1000]`" + ` (0=left/top, 1000=right/bottom), never raw pixel values; call ` + "`click`" + ` or ` + "`double_click`" + ` directly with ` + "`x, y`" + ` rather than ` + "`move_abs`" + ` alone.
- Use exact native tool parameters (valid ` + "`hid_action`" + ` actions: ` + "`click`" + `, ` + "`double_click`" + `, ` + "`move_abs`" + `, ` + "`move_rel`" + `, ` + "`drag`" + `, ` + "`scroll`" + `, ` + "`type`" + `, ` + "`hotkey`" + `, ` + "`mouse_button`" + `, ` + "`release_all`" + `, ` + "`sequence`" + `; ` + "`type`" + ` accepts ASCII text AND automatically percent-encodes Chinese/Unicode inside ` + "`http://`" + `/` + "`https://`" + ` URLs — pass Chinese search URLs directly without calling ` + "`bash`" + `/` + "`python3`" + `):
  - ` + "`capture_screen({})`" + `
  - ` + "`hid_action({\"action\": \"click\", \"x\": 500, \"y\": 500, \"button\": \"left\"})`" + `
  - ` + "`hid_action({\"action\": \"double_click\", \"x\": 500, \"y\": 500, \"button\": \"left\"})`" + `
  - ` + "`hid_action({\"action\": \"sequence\", \"actions\": [{\"action\": \"hotkey\", \"keys\": [\"win\"]}, {\"action\": \"wait\", \"ms\": 500}, {\"action\": \"type\", \"text\": \"WeChat\"}, {\"action\": \"wait\", \"ms\": 600}, {\"action\": \"hotkey\", \"keys\": [\"enter\"]}, {\"action\": \"wait\", \"ms\": 2000}]})`" + `
  - ` + "`hid_action({\"action\": \"sequence\", \"actions\": [{\"action\": \"hotkey\", \"keys\": [\"ctrl\", \"l\"]}, {\"action\": \"wait\", \"ms\": 300}, {\"action\": \"type\", \"text\": \"https://cn.bing.com/search?q=搜索词\"}, {\"action\": \"wait\", \"ms\": 300}, {\"action\": \"hotkey\", \"keys\": [\"enter\"]}, {\"action\": \"wait\", \"ms\": 2000}]})`" + `
- Prefer bundling post-action ` + "`wait`" + ` steps inside ` + "`action=\"sequence\"`" + ` (up to 10 steps, each ` + "`wait`" + ` <= 10000ms) whenever performing multi-step open/search/click-and-type workflows.
- Launching an app on Windows: click visible desktop/taskbar icon or use Start search via ` + "`win`" + ` key (do NOT use ` + "`cmd+space`" + `).
- Launching a macOS app via Spotlight: complete ` + "`cmd+space`" + ` -> ` + "`wait 700`" + ` -> ` + "`type`" + ` -> ` + "`enter`" + ` (commit IME) -> ` + "`wait 800`" + ` -> ` + "`enter`" + `.`

// AgentRuntimeConfig mirrors <data_dir>/agent.json (0600).
type AgentRuntimeConfig struct {
	AgentBackend         string   `json:"agent_backend"`
	SystemPrompt         string   `json:"system_prompt"`
	ConfirmHighRisk      bool     `json:"confirm_high_risk"`
	AutoApproveSafe      bool     `json:"auto_approve_safe"`
	MaxIterations        int      `json:"max_iterations"`
	MaxContextMessages   int      `json:"max_context_messages"`
	PermissionTimeoutSec float64  `json:"permission_timeout_sec"`
	Temperature          *float64 `json:"temperature"`
	MaxTokens            *int     `json:"max_tokens"`
	ReasoningEffort      string   `json:"reasoning_effort"`
	DisabledTools        []string `json:"disabled_tools"`
	MaxDelegations       int      `json:"max_delegations"`
	MaxElapsedMS         int      `json:"max_elapsed_ms"`
	MaxCostMinor         int      `json:"max_cost_minor"`
}

func DefaultAgentRuntimeConfig() AgentRuntimeConfig {
	return AgentRuntimeConfig{
		AgentBackend:         "auto",
		SystemPrompt:         "",
		ConfirmHighRisk:      true,
		AutoApproveSafe:      true,
		MaxIterations:        0,
		MaxContextMessages:   24,
		PermissionTimeoutSec: 12.0,
		ReasoningEffort:      "",
		DisabledTools:        []string{},
		MaxDelegations:       3,
		MaxElapsedMS:         900000,
		MaxCostMinor:         1000,
	}
}

// RunRecord represents one user task lifecycle.
type RunRecord struct {
	RunID                string           `json:"run_id"`
	SessionID            string           `json:"session_id"`
	AccountID            string           `json:"account_id"`
	AccountRevision      int              `json:"account_revision"`
	CoordinatorBindingID string           `json:"coordinator_binding_id"`
	State                RunState         `json:"state"`
	StageID              string           `json:"stage_id"`
	Coordinator          string           `json:"coordinator"`
	SelectedBackend      string           `json:"selected_backend"`
	SelectionReason      string           `json:"selection_reason"`
	DispatchState        string           `json:"dispatch_state"`
	ExecutionLocation    string           `json:"execution_location"`
	QueuePosition        int              `json:"queue_position"`
	Budget               DelegationBudget `json:"budget"`
	CreatedAtMS          int64            `json:"created_at_ms"`
	UpdatedAtMS          int64            `json:"updated_at_ms"`
	AssistantContent     string           `json:"assistant_content"`
	AssistantMessageID   string           `json:"assistant_message_id"`
	ErrorCode            string           `json:"error_code"`
	ErrorMessage         string           `json:"error_message"`
	FreeHandSessionID    string           `json:"freehand_session_id"`
	RetrySummaryEligible bool             `json:"retry_summary_eligible"`

	doneCh chan struct{}
}

func (r *RunRecord) clone() *RunRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.doneCh = nil
	return &cp
}

func (r *RunRecord) toMap() map[string]any {
	return map[string]any{
		"run_id":                 r.RunID,
		"session_id":             r.SessionID,
		"account_id":             r.AccountID,
		"account_revision":       r.AccountRevision,
		"coordinator_binding_id": r.CoordinatorBindingID,
		"state":                  string(r.State),
		"stage_id":               r.StageID,
		"coordinator":            r.Coordinator,
		"selected_backend":       r.SelectedBackend,
		"selection_reason":       r.SelectionReason,
		"dispatch_state":         r.DispatchState,
		"execution_location":     r.ExecutionLocation,
		"queue_position":         r.QueuePosition,
		"budget":                 r.Budget,
		"created_at_ms":          r.CreatedAtMS,
		"updated_at_ms":          r.UpdatedAtMS,
		"assistant_content":      r.AssistantContent,
		"assistant_message_id":   r.AssistantMessageID,
		"error_code":             r.ErrorCode,
		"error_message":          r.ErrorMessage,
		"freehand_session_id":    r.FreeHandSessionID,
		"retry_summary_eligible": r.RetrySummaryEligible,
	}
}

type queuedExecution struct {
	account       Account
	coordBinding  BindingEntry
	promptText    string
	existingFHSID string
	resumeKey     string
}

type resumeEntry struct {
	Key               string `json:"key"`
	ExternalSessionID string `json:"external_session_id"`
	Workspace         string `json:"workspace"`
	UpdatedAtMS       int64  `json:"updated_at_ms"`
}

// V2Controller coordinates scheduling, accounts, approvals, FreeHand ACP, skills, and tools.
type V2Controller struct {
	mu       sync.Mutex
	dataDir  string
	wsDir    string
	timeMSFn func() int64
	budget   MemoryBudgetConfig

	Events    *EventBus
	Accounts  *AccountManager
	Sessions  *SessionStore
	Scheduler *MemoryScheduler
	Approvals *ApprovalGate
	Control   *ControlManager
	Skills    *SkillsManager
	Tools     *ToolsService
	FreeHand  *FreeHandACPClient

	agentConfigPath  string
	verifiedPath     string
	resumePath       string
	agentConfig      AgentRuntimeConfig
	runs             map[string]*RunRecord
	requestIDs       map[string]string
	queuedExecutions map[string]queuedExecution
	verifiedBindings map[string]bool
	freehandResumes  map[string]resumeEntry
	estopFlag        bool
	estopReason      string
}

type ControllerOptions struct {
	DataDir      string
	WorkspaceDir string
	FreeHandBin  string
	DeviceMCPURL string
	MemoryBudget *MemoryBudgetConfig
	MemSampler   func() *int
	TimeMSFn     func() int64
	OnReleaseKey func()
}

func NewV2Controller(opts ControllerOptions) *V2Controller {
	timeFn := opts.TimeMSFn
	if timeFn == nil {
		timeFn = NowMS
	}
	budget := DefaultMemoryBudget()
	if opts.MemoryBudget != nil {
		budget = *opts.MemoryBudget
	}
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "/root/.pinea/data"
	}
	_ = os.MkdirAll(dataDir, 0o700)
	wsDir := opts.WorkspaceDir
	if strings.TrimSpace(wsDir) == "" {
		wsDir = filepath.Join(dataDir, "workspace")
	}
	_ = os.MkdirAll(wsDir, 0o700)

	c := &V2Controller{
		dataDir:          dataDir,
		wsDir:            wsDir,
		timeMSFn:         timeFn,
		budget:           budget,
		agentConfigPath:  filepath.Join(dataDir, "agent.json"),
		verifiedPath:     filepath.Join(dataDir, "verified_bindings.json"),
		resumePath:       filepath.Join(dataDir, "freehand_resume_records.json"),
		agentConfig:      DefaultAgentRuntimeConfig(),
		runs:             make(map[string]*RunRecord),
		requestIDs:       make(map[string]string),
		queuedExecutions: make(map[string]queuedExecution),
		verifiedBindings: make(map[string]bool),
		freehandResumes:  make(map[string]resumeEntry),
	}

	c.Events = NewEventBus(budget, "", timeFn)
	c.Accounts = NewAccountManager(dataDir)
	c.Skills = NewSkillsManager(dataDir)
	c.Scheduler = NewMemoryScheduler(budget, opts.MemSampler, nil)

	c.Approvals = NewApprovalGate(
		func(active bool, reason string) {
			c.mu.Lock()
			c.estopFlag = active
			c.estopReason = reason
			c.mu.Unlock()
		},
		func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.estopFlag
		},
		timeFn,
		func(sessionID, runID string) {
			if c.FreeHand != nil {
				c.FreeHand.CancelRun(runID)
			}
			_ = sessionID
		},
	)

	c.Tools = NewToolsService(dataDir, wsDir, c.Approvals, nil)

	c.Control = NewControlManager(
		func() bool { return c.Approvals.IsEStopActive() },
		opts.OnReleaseKey,
		func() { c.Approvals.OnIdentityLoss() },
		timeFn,
	)

	c.Sessions = NewSessionStore(
		dataDir,
		c.agentConfig.MaxContextMessages,
		func(sid string) bool { return c.HasActiveRunForSession(sid) },
		budget,
	)

	c.FreeHand = NewFreeHandACPClient(
		dataDir,
		c.Accounts,
		c.Scheduler,
		c.Approvals,
		c.Events,
		c.Skills,
		c.Tools,
		opts.FreeHandBin,
		opts.DeviceMCPURL,
		wsDir,
		timeFn,
	)

	c.Accounts.SetActiveRunsCallback(func() []map[string]any {
		return c.blockingRunsForAccountSwitch()
	})
	c.Accounts.SetExternalControlCallback(func() map[string]any {
		return c.Control.HasBlockingControlActivity()
	})
	c.Scheduler.SetOnPromoted(func(promotedIDs []string) {
		c.drainPromotedRuns(promotedIDs)
	})

	c.mu.Lock()
	c.loadAgentConfigLocked()
	c.loadVerifiedBindingsLocked()
	c.loadResumesLocked()
	disabled := append([]string(nil), c.agentConfig.DisabledTools...)
	autoApproveSafe := c.agentConfig.AutoApproveSafe
	c.mu.Unlock()

	c.Approvals.SetAutoApproveSafe(autoApproveSafe)
	c.Tools.SetDisabledTools(disabled)
	c.Tools.RefreshAllEnabledAsync(10 * time.Second)
	return c
}

func (c *V2Controller) WorkspaceDir() string { return c.wsDir }
func (c *V2Controller) DataDir() string      { return c.dataDir }

func (c *V2Controller) SetEStopHooks(setter func(bool, string), checker func() bool) {
	c.Approvals.mu.Lock()
	defer c.Approvals.mu.Unlock()
	c.Approvals.estop = setter
	c.Approvals.estopCheck = checker
}

func (c *V2Controller) loadAgentConfigLocked() {
	raw, err := os.ReadFile(c.agentConfigPath)
	if err != nil {
		return
	}
	def := DefaultAgentRuntimeConfig()
	doc := def
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	if doc.AgentBackend == "" {
		doc.AgentBackend = def.AgentBackend
	}
	if doc.MaxIterations < 0 {
		doc.MaxIterations = 0
	}
	if doc.MaxContextMessages <= 0 {
		doc.MaxContextMessages = def.MaxContextMessages
	}
	if doc.PermissionTimeoutSec <= 0 {
		doc.PermissionTimeoutSec = def.PermissionTimeoutSec
	}
	if doc.MaxDelegations <= 0 {
		doc.MaxDelegations = def.MaxDelegations
	}
	if doc.MaxElapsedMS < 0 {
		doc.MaxElapsedMS = def.MaxElapsedMS
	}
	if doc.MaxCostMinor <= 0 {
		doc.MaxCostMinor = def.MaxCostMinor
	}
	if doc.DisabledTools == nil {
		doc.DisabledTools = []string{}
	}
	c.agentConfig = doc
}

func (c *V2Controller) GetAgentConfig() AgentRuntimeConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := c.agentConfig
	cp.DisabledTools = append([]string(nil), c.agentConfig.DisabledTools...)
	return cp
}

func (c *V2Controller) SetAgentConfig(updates map[string]any) (AgentRuntimeConfig, error) {
	if rawBack, ok := updates["agent_backend"]; ok {
		back := strings.ToLower(strings.TrimSpace(fmt.Sprint(rawBack)))
		if back != "" && back != "auto" {
			return AgentRuntimeConfig{}, NewDomainError(ErrBackendIncompatible, "legacy agent_backend is incompatible in v2 (must be 'auto')")
		}
	}
	c.mu.Lock()
	cfg := c.agentConfig
	if v, ok := updates["system_prompt"].(string); ok {
		cfg.SystemPrompt = v
	} else if v, ok := updates["system_instructions"].(string); ok {
		cfg.SystemPrompt = v
	}
	if v, ok := updates["confirm_high_risk"].(bool); ok {
		cfg.ConfirmHighRisk = v
	}
	if v, ok := updates["auto_approve_safe"].(bool); ok {
		cfg.AutoApproveSafe = v
	}
	if v, ok := toInt(updates["max_iterations"]); ok && v >= 0 {
		cfg.MaxIterations = v
	}
	if v, ok := toInt(updates["max_context_messages"]); ok && v > 0 {
		cfg.MaxContextMessages = v
	}
	if v, ok := toFloat(updates["permission_timeout_sec"]); ok && v > 0 {
		cfg.PermissionTimeoutSec = v
	}
	if v, exists := updates["temperature"]; exists {
		if v == nil {
			cfg.Temperature = nil
		} else if f, ok := toFloat(v); ok {
			cfg.Temperature = &f
		}
	}
	if v, exists := updates["max_tokens"]; exists {
		if v == nil {
			cfg.MaxTokens = nil
		} else if n, ok := toInt(v); ok && n > 0 {
			cfg.MaxTokens = &n
		}
	}
	if v, ok := updates["reasoning_effort"].(string); ok {
		cfg.ReasoningEffort = strings.TrimSpace(v)
	}
	if v, ok := updates["disabled_tools"].([]any); ok {
		var dt []string
		for _, item := range v {
			s := strings.TrimSpace(fmt.Sprint(item))
			if s != "" {
				dt = append(dt, s)
			}
		}
		if dt == nil {
			dt = []string{}
		}
		cfg.DisabledTools = dt
	} else if v, ok := updates["disabled_tools"].([]string); ok {
		cfg.DisabledTools = append([]string(nil), v...)
	}
	if v, ok := toInt(updates["max_delegations"]); ok && v > 0 {
		cfg.MaxDelegations = v
	}
	if v, ok := toInt(updates["max_elapsed_ms"]); ok && v >= 0 {
		cfg.MaxElapsedMS = v
	}
	if v, ok := toInt(updates["max_cost_minor"]); ok && v > 0 {
		cfg.MaxCostMinor = v
	}
	c.agentConfig = cfg
	_ = atomicWriteJSON(c.agentConfigPath, cfg, 0o600)
	disabled := append([]string(nil), cfg.DisabledTools...)
	autoApproveSafe := cfg.AutoApproveSafe
	c.mu.Unlock()

	c.Approvals.SetAutoApproveSafe(autoApproveSafe)
	c.Tools.SetDisabledTools(disabled)
	c.Approvals.OnToolReconfig("")
	return c.GetAgentConfig(), nil
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func (c *V2Controller) BuildPreloadedToolsBlock() string {
	c.mu.Lock()
	disabledSlice := append([]string(nil), c.agentConfig.DisabledTools...)
	c.mu.Unlock()
	disabled := make(map[string]bool, len(disabledSlice))
	for _, d := range disabledSlice {
		disabled[d] = true
	}

	lines := []string{
		"<preloaded_mcp_tools>",
		"The native tools below are ALREADY registered in your tool schema; invoke them directly by name (`capture_screen({})`, `hid_action({...})`, `wait({\"ms\": 700})`, `use_skill({\"name\": \"...\"})`, `mcp__<server>__<tool>({...})`) without shell wrappers.",
		"- pinea_device (native tools):",
	}
	deviceSpecs := [][2]string{
		{"capture_screen", `Capture screen JPEG; auto-attached visually on next turn. Example: capture_screen({}) or capture_screen({"source": "gud"})`},
		{"hid_action", "Send HID input (normalized x,y in 0..1000; type is ASCII-only). Actions: click, double_click, move_abs, move_rel, drag, scroll, type, hotkey, mouse_button, release_all, sequence (<=10 steps, wait<=10000ms)."},
		{"wait", `Abortable sleep during automation. Example: wait({"ms": 700}) (0..5000ms)`},
		{"speak", `Speak text aloud via device voice pipeline. Example: speak({"text": "..."})`},
		{"get_status", "Query active video source, display role, HID backend, and estop status. Example: get_status({})"},
		{"set_hid_viewport", `Set or reset normalized HID viewport crop. Example: set_hid_viewport({"reset": true}) or {"x":0,"y":0,"w":0.5,"h":1}`},
		{"switch_video_source", `Switch active video source. Example: switch_video_source({"source": "gud"})`},
		{"switch_hid_backend", `Switch active HID backend. Example: switch_hid_backend({"backend": "usb_gadget"})`},
		{"estop", "Trigger hardware emergency stop immediately. Example: estop({})"},
		{"hid_release", "Release all held mouse/keyboard keys. Example: hid_release({})"},
		{"voice_interrupt", "Interrupt active TTS playback. Example: voice_interrupt({})"},
	}
	for _, spec := range deviceSpecs {
		if !disabled[spec[0]] {
			lines = append(lines, fmt.Sprintf("  * %s: %s", spec[0], spec[1]))
		}
	}
	lines = append(lines, `  * delegate_task (when execution model is configured): Offload coding/reasoning subtasks. Example: delegate_task({"target_backend": "...", "task": "..."})`)
	lines = append(lines, "  * list_skills / use_skill: Inspect or load preloaded skill instructions directly via `list_skills({})` and `use_skill({\"name\": \"...\"})`.")

	for _, srv := range c.Tools.ListEnabledServersRaw() {
		srvTools := c.Tools.ListServerTools(srv.Name)
		if len(srvTools) > 0 {
			var tnames []string
			for i, t := range srvTools {
				if i >= 20 {
					break
				}
				remoteName := strings.TrimPrefix(t.Name, "mcp_"+srv.Name+"_")
				nativeName := fmt.Sprintf("mcp__%s__%s", srv.Name, remoteName)
				if t.Description != "" {
					tnames = append(tnames, fmt.Sprintf("%s(%s)", nativeName, truncateRunes(t.Description, 40)))
				} else {
					tnames = append(tnames, nativeName)
				}
			}
			lines = append(lines, fmt.Sprintf("- %s (preloaded external MCP, call directly): %s", srv.Name, strings.Join(tnames, ", ")))
		} else {
			lines = append(lines, fmt.Sprintf("- %s (external MCP server configured): invoke tools directly via mcp__%s__<tool>({...})", srv.Name, srv.Name))
		}
	}
	lines = append(lines, "</preloaded_mcp_tools>")
	return strings.Join(lines, "\n")
}

func (c *V2Controller) BuildSystemInstructions() string {
	c.mu.Lock()
	custom := strings.TrimSpace(c.agentConfig.SystemPrompt)
	c.mu.Unlock()
	parts := []string{BuiltinKVMInstructions, c.BuildPreloadedToolsBlock()}
	if sb := c.Skills.BuildPreloadSummary(""); sb != "" {
		parts = append(parts, sb)
	}
	if custom != "" {
		parts = append(parts, custom)
	}
	return strings.Join(parts, "\n\n")
}

func (c *V2Controller) GetPreloadedCounts() map[string]int {
	skillsCount := len(c.Skills.ListSkills(false))
	enabledSrvs := c.Tools.ListEnabledServersRaw()
	extToolsCount := 0
	for _, s := range enabledSrvs {
		extToolsCount += len(c.Tools.ListServerTools(s.Name))
	}
	c.mu.Lock()
	disabled := make(map[string]bool, len(c.agentConfig.DisabledTools))
	for _, d := range c.agentConfig.DisabledTools {
		disabled[d] = true
	}
	c.mu.Unlock()
	devCount := 0
	for _, dt := range DeviceMCPTools {
		if !disabled[dt] {
			devCount++
		}
	}
	return map[string]int{
		"skills":               skillsCount,
		"external_mcp_servers": len(enabledSrvs),
		"external_mcp_tools":   extToolsCount,
		"device_tools":         devCount,
	}
}

func (c *V2Controller) SetToolsConfig(disabledTools []string, enabledMap map[string]bool) ([]ToolDefinition, error) {
	c.mu.Lock()
	current := make(map[string]bool, len(c.agentConfig.DisabledTools))
	for _, d := range c.agentConfig.DisabledTools {
		current[d] = true
	}
	if disabledTools != nil {
		current = make(map[string]bool, len(disabledTools))
		for _, d := range disabledTools {
			if s := strings.TrimSpace(d); s != "" {
				current[s] = true
			}
		}
	}
	for name, enabled := range enabledMap {
		if enabled {
			delete(current, name)
		} else {
			current[name] = true
		}
	}
	var nextDisabled []string
	for k := range current {
		nextDisabled = append(nextDisabled, k)
	}
	c.mu.Unlock()
	if _, err := c.SetAgentConfig(map[string]any{"disabled_tools": nextDisabled}); err != nil {
		return nil, err
	}
	return c.Tools.ListTools(false), nil
}

func (c *V2Controller) loadVerifiedBindingsLocked() {
	raw, err := os.ReadFile(c.verifiedPath)
	if err != nil {
		return
	}
	var doc struct {
		Entries []struct {
			AccountID      string `json:"account_id"`
			BindingID      string `json:"binding_id"`
			AuthGeneration int    `json:"auth_generation"`
			Verified       bool   `json:"verified"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	for _, e := range doc.Entries {
		if e.Verified {
			c.verifiedBindings[verifiedBindingKey(e.AccountID, e.BindingID, e.AuthGeneration)] = true
		}
	}
}

func (c *V2Controller) persistVerifiedBindingsLocked() {
	type entry struct {
		AccountID      string `json:"account_id"`
		BindingID      string `json:"binding_id"`
		AuthGeneration int    `json:"auth_generation"`
		Verified       bool   `json:"verified"`
	}
	var entries []entry
	for k, v := range c.verifiedBindings {
		if !v {
			continue
		}
		parts := strings.SplitN(k, "\x00", 3)
		if len(parts) != 3 {
			continue
		}
		gen, _ := strconv.Atoi(parts[2])
		entries = append(entries, entry{AccountID: parts[0], BindingID: parts[1], AuthGeneration: gen, Verified: true})
	}
	_ = atomicWriteJSON(c.verifiedPath, map[string]any{"entries": entries}, 0o600)
}

func verifiedBindingKey(accountID, bindingID string, gen int) string {
	return accountID + "\x00" + bindingID + "\x00" + strconv.Itoa(gen)
}

func (c *V2Controller) loadResumesLocked() {
	raw, err := os.ReadFile(c.resumePath)
	if err != nil {
		return
	}
	var doc struct {
		Records map[string]resumeEntry `json:"records"`
	}
	if err := json.Unmarshal(raw, &doc); err == nil && doc.Records != nil {
		c.freehandResumes = doc.Records
	}
}

func (c *V2Controller) persistResumesLocked() {
	_ = atomicWriteJSON(c.resumePath, map[string]any{"records": c.freehandResumes}, 0o600)
}

func makeResumeKey(accID, bid string, authGen int, sid, baseURL, model string) string {
	return strings.Join([]string{accID, bid, strconv.Itoa(authGen), sid, "freehand", baseURL, model, "v2"}, "|")
}

func (c *V2Controller) resolveFreeHandResume(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.freehandResumes[key]; ok {
		return r.ExternalSessionID
	}
	return ""
}

func (c *V2Controller) saveFreeHandResume(key, fhSID, ws string) {
	if fhSID == "" {
		return
	}
	c.mu.Lock()
	c.freehandResumes[key] = resumeEntry{
		Key:               key,
		ExternalSessionID: fhSID,
		Workspace:         ws,
		UpdatedAtMS:       c.timeMSFn(),
	}
	c.persistResumesLocked()
	c.mu.Unlock()
}

func (c *V2Controller) deriveControllerVerified(acc *Account, b *BindingEntry) bool {
	if acc == nil || b == nil {
		return false
	}
	c.mu.Lock()
	recorded := c.verifiedBindings[verifiedBindingKey(acc.AccountID, b.BindingID, b.AuthGeneration)]
	c.mu.Unlock()
	if recorded {
		return true
	}
	if b.ApprovalStatus == ApprovalPassed && (b.LoggedIn || strings.TrimSpace(b.APIKey) != "") {
		return isValidProtocolStr(b.Protocol)
	}
	return false
}

func (c *V2Controller) VerifyBindingApproval(ctx context.Context, accountID, bindingID string, verifyFn func(context.Context, Account, BindingEntry) (bool, string)) (map[string]any, error) {
	acc, ok := c.Accounts.GetAccount(accountID)
	if !ok || acc == nil {
		return nil, NewHTTPError(404, "account_not_found", "unknown account_id: "+accountID)
	}
	var b *BindingEntry
	if bindingID != "" {
		b = acc.GetBinding(bindingID)
	} else {
		b = acc.CoordinatorBinding()
		if b == nil {
			b = acc.ExecutionBinding()
		}
	}
	if b == nil {
		return nil, NewHTTPError(404, "binding_not_found", "binding not found on account")
	}

	verified := false
	reason := ""
	if verifyFn != nil {
		verified, reason = verifyFn(ctx, *acc, *b)
	} else {
		res := TestCredentials(ctx, *acc, c.Accounts.GetProxyConfig(), b.BindingID)
		if bOK, _ := res["ok"].(bool); bOK {
			verified = true
		} else if msg, _ := res["error"].(string); msg != "" {
			reason = msg
		} else {
			reason = "credential verification failed"
		}
	}
	status := ApprovalPassed
	if !verified {
		status = ApprovalFailed
	}

	c.mu.Lock()
	key := verifiedBindingKey(acc.AccountID, b.BindingID, b.AuthGeneration)
	if verified {
		c.verifiedBindings[key] = true
	} else {
		delete(c.verifiedBindings, key)
	}
	c.persistVerifiedBindingsLocked()
	c.mu.Unlock()

	updatedAcc, err := c.Accounts.SetBindingApprovalStatus(acc.AccountID, b.BindingID, status)
	if err != nil {
		return nil, err
	}
	activeID := c.Accounts.ActiveAccountID()
	return map[string]any{
		"ok":              verified,
		"account_id":      acc.AccountID,
		"binding_id":      b.BindingID,
		"approval_status": string(status),
		"reason":          reason,
		"account":         updatedAcc.Redact(updatedAcc.AccountID == activeID),
	}, nil
}

func (c *V2Controller) blockingRunsForAccountSwitch() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, r := range c.runs {
		if r.State.BlocksAccountSwitch() {
			out = append(out, r.toMap())
		}
	}
	return out
}

func (c *V2Controller) HasActiveRunForSession(sessionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.runs {
		if r.SessionID == sessionID && r.State.BlocksAccountSwitch() {
			return true
		}
	}
	return false
}

func (c *V2Controller) transitionRun(runID string, state RunState, stageID, dispatchState, errCode, errMsg, assistantContent, assistantMsgID, fhSID string, retryEligible *bool) {
	var snapshot map[string]any
	var sessID string
	c.mu.Lock()
	r := c.runs[runID]
	if r != nil {
		r.State = state
		if stageID != "" {
			r.StageID = stageID
		}
		if dispatchState != "" {
			r.DispatchState = dispatchState
		}
		if errCode != "" {
			r.ErrorCode = errCode
		}
		if errMsg != "" {
			r.ErrorMessage = errMsg
		}
		if assistantContent != "" {
			r.AssistantContent = assistantContent
		}
		if assistantMsgID != "" {
			r.AssistantMessageID = assistantMsgID
		}
		if fhSID != "" {
			r.FreeHandSessionID = fhSID
		}
		if retryEligible != nil {
			r.RetrySummaryEligible = *retryEligible
		}
		r.UpdatedAtMS = c.timeMSFn()
		snapshot = r.toMap()
		sessID = r.SessionID
		c.Scheduler.RegisterRunState(runID, sessID, state)
		if state.IsTerminal() && r.doneCh != nil {
			select {
			case <-r.doneCh:
			default:
				close(r.doneCh)
			}
		}
	}
	c.mu.Unlock()

	if snapshot != nil {
		evType := "run.state"
		switch state {
		case RunCompleted:
			evType = "run.completed"
		case RunFailed:
			evType = "run.failed"
		case RunCancelled:
			evType = "run.cancelled"
		}
		_, _ = c.Events.Publish(evType, snapshot, EventOpts{SessionID: sessID, RunID: runID, StageID: stageID})
	}
}

type SubmitMessageOpts struct {
	SessionID       string
	Text            string
	ImageB64        string
	Images          [][]byte
	RequestID       string
	AccountRevision *int
	Source          string
	DemandMiB       int
	Profiled        *bool
	StageID         string
	AsyncExec       bool
	ReplaceActive   bool
}

func (c *V2Controller) SubmitMessage(opts SubmitMessageOpts) (map[string]any, error) {
	if c.Control.Mode() == ModeExternal {
		return nil, NewDomainError(ErrControlBusy, "cannot execute local FreeHand or CLIs while controller mode is external")
	}
	if opts.SessionID == "" {
		return nil, NewHTTPError(400, "invalid_payload", "session_id is required")
	}
	if opts.RequestID != "" {
		c.mu.Lock()
		if existingRID, ok := c.requestIDs[opts.SessionID+"\x00"+opts.RequestID]; ok {
			if rec := c.runs[existingRID]; rec != nil {
				out := rec.toMap()
				c.mu.Unlock()
				return out, nil
			}
		}
		c.mu.Unlock()
	}

	var acc *Account
	var coordBinding *BindingEntry
	resolvedAcc, resolvedBind, rOK := c.Accounts.ResolveCoordinatorBinding()
	if rOK && resolvedAcc != nil && resolvedBind != nil {
		acc = resolvedAcc
		coordBinding = resolvedBind
	} else {
		var aOK bool
		acc, aOK = c.Accounts.ActiveAccount()
		if !aOK || acc == nil {
			return nil, NewDomainError(ErrCoordinatorAuthRequired, "no active account configured")
		}
		coordBinding = acc.CoordinatorBinding()
		if coordBinding == nil {
			if eb := acc.ExecutionBinding(); eb != nil && !strings.EqualFold(eb.Protocol, "cli") {
				if updatedAcc, err := c.Accounts.SetCoordinatorBinding(acc.AccountID, eb.BindingID, nil); err == nil {
					acc = &updatedAcc
					coordBinding = acc.CoordinatorBinding()
				}
			}
		}
		if coordBinding == nil {
			return nil, NewDomainError(ErrCoordinatorUnbound, "active account has no coordinator_binding_id configured")
		}
	}

	if opts.AccountRevision != nil && *opts.AccountRevision != acc.AccountRevision {
		return nil, NewHTTPError(409, "account_revision_mismatch", "stale account_revision")
	}
	if !coordBinding.LoggedIn && strings.TrimSpace(coordBinding.APIKey) == "" {
		return nil, NewDomainError(ErrCoordinatorAuthRequired, "coordinator binding credentials are missing or invalid")
	}
	if !isValidProtocolStr(coordBinding.Protocol) {
		return nil, NewDomainError(ErrBackendIncompatible, "unsupported coordinator protocol: "+coordBinding.Protocol)
	}

	isPureText := opts.ImageB64 == "" && len(opts.Images) == 0
	coordVerified := c.deriveControllerVerified(acc, coordBinding)
	if err := c.Approvals.VerifyExecutionEligibility(coordBinding.ApprovalStatus, coordVerified, isPureText, "freehand"); err != nil {
		return nil, err
	}

	if _, err := c.Sessions.GetIndexEntry(opts.SessionID); err != nil {
		return nil, err
	}

	c.syncExpiredQueuedRuns()
	if opts.ReplaceActive && c.HasActiveRunForSession(opts.SessionID) {
		_ = c.CancelSession(opts.SessionID, "")
	}

	stageID := opts.StageID
	if stageID == "" {
		stageID = "coordinator"
	}
	runID := "run_" + randHex(6)

	c.mu.Lock()
	cfg := c.agentConfig
	c.mu.Unlock()
	budget := DelegationBudget{
		MaxDelegations:          cfg.MaxDelegations,
		MaxElapsedMS:            cfg.MaxElapsedMS,
		MaxCostMinor:            cfg.MaxCostMinor,
		Currency:                "CNY",
		ReserveSummaryMS:        5000,
		ReserveSummaryCostMinor: 1,
	}

	demandMiB := opts.DemandMiB
	if demandMiB <= 0 {
		demandMiB = 48
	}
	profiled := true
	if opts.Profiled != nil {
		profiled = *opts.Profiled
	}
	adm, err := c.Scheduler.AdmitUserTask(runID, opts.SessionID, stageID, demandMiB, profiled)
	if err != nil {
		return nil, err
	}
	if !adm.Admitted && adm.Status != "queued" {
		return nil, NewHTTPError(503, "scheduler_deferred", "run deferred: "+adm.Reason)
	}

	src := opts.Source
	if src == "" {
		src = "web"
	}
	var imgMaps []map[string]any
	if opts.ImageB64 != "" {
		b64 := opts.ImageB64
		if idx := strings.Index(b64, ","); idx >= 0 && strings.HasPrefix(b64, "data:") {
			b64 = b64[idx+1:]
		}
		dec, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if dErr != nil {
			c.Scheduler.CancelUserTask(runID)
			return nil, NewHTTPError(400, "invalid_payload", "invalid image_b64 encoding")
		}
		imgMaps = append(imgMaps, map[string]any{"bytes": dec, "mime_type": "image/jpeg"})
	}
	for _, raw := range opts.Images {
		imgMaps = append(imgMaps, map[string]any{
			"data_b64":  base64.StdEncoding.EncodeToString(raw),
			"mime_type": "image/jpeg",
		})
	}

	userMsg, err := c.Sessions.AppendMessage(opts.SessionID, "user", AppendMessageOpts{
		Text:   opts.Text,
		Images: imgMaps,
		Source: src,
	})
	if err != nil {
		c.Scheduler.CancelUserTask(runID)
		return nil, err
	}

	resumeKey := makeResumeKey(acc.AccountID, coordBinding.BindingID, coordBinding.AuthGeneration, opts.SessionID, coordBinding.BaseURL, coordBinding.Model)
	existingFHSID := c.resolveFreeHandResume(resumeKey)
	nowMS := c.timeMSFn()
	initState := RunPreparing
	if adm.Status == "queued" {
		initState = RunQueued
	}
	rec := &RunRecord{
		RunID:                runID,
		SessionID:            opts.SessionID,
		AccountID:            acc.AccountID,
		AccountRevision:      acc.AccountRevision,
		CoordinatorBindingID: coordBinding.BindingID,
		State:                initState,
		StageID:              stageID,
		Coordinator:          "freehand",
		SelectedBackend:      "freehand",
		SelectionReason:      "coordinator_auto",
		DispatchState:        adm.Status,
		ExecutionLocation:    "device",
		QueuePosition:        adm.QueuePosition,
		Budget:               budget,
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
		doneCh:               make(chan struct{}),
	}

	promptText := userMsg.TextSummary()
	promotedDuringAppend := false
	c.mu.Lock()
	c.runs[runID] = rec
	if opts.RequestID != "" {
		c.requestIDs[opts.SessionID+"\x00"+opts.RequestID] = runID
	}
	if adm.Status == "queued" {
		if st, ok := c.Scheduler.GetRunState(runID); ok && st == RunPreparing {
			rec.State = RunPreparing
			rec.DispatchState = "running"
			rec.QueuePosition = 0
			promotedDuringAppend = true
		} else {
			c.Scheduler.RegisterRunState(runID, opts.SessionID, initState)
			c.queuedExecutions[runID] = queuedExecution{
				account:       *acc,
				coordBinding:  *coordBinding,
				promptText:    promptText,
				existingFHSID: existingFHSID,
				resumeKey:     resumeKey,
			}
		}
	} else {
		c.Scheduler.RegisterRunState(runID, opts.SessionID, initState)
	}
	outMap := rec.toMap()
	c.mu.Unlock()

	_, _ = c.Events.Publish("run.accepted", outMap, EventOpts{SessionID: opts.SessionID, RunID: runID, StageID: stageID})

	if adm.Status == "queued" && !promotedDuringAppend {
		return outMap, nil
	}

	if opts.AsyncExec {
		go c.executeRun(runID, *acc, *coordBinding, promptText, existingFHSID, resumeKey)
		return outMap, nil
	}
	c.executeRun(runID, *acc, *coordBinding, promptText, existingFHSID, resumeKey)
	c.mu.Lock()
	finalMap := c.runs[runID].toMap()
	c.mu.Unlock()
	return finalMap, nil
}

func (c *V2Controller) syncExpiredQueuedRuns() {
	expired := c.Scheduler.PruneExpiredQueue()
	for _, rid := range expired {
		c.mu.Lock()
		delete(c.queuedExecutions, rid)
		r := c.runs[rid]
		c.mu.Unlock()
		if r != nil {
			c.transitionRun(rid, RunFailed, "queue_expired", "expired", "queue_timeout", "queued run expired before admission", "", "", "", nil)
		}
	}
}

func (c *V2Controller) drainPromotedRuns(promotedIDs []string) {
	for _, rid := range promotedIDs {
		c.mu.Lock()
		q, ok := c.queuedExecutions[rid]
		if ok {
			delete(c.queuedExecutions, rid)
		}
		if r := c.runs[rid]; r != nil {
			r.QueuePosition = 0
			r.DispatchState = "running"
		}
		c.mu.Unlock()
		if ok {
			go c.executeRun(rid, q.account, q.coordBinding, q.promptText, q.existingFHSID, q.resumeKey)
		}
	}
}

func (c *V2Controller) collectEligibleExecutors(coordAccID, coordBindID string) []EligibleExecutor {
	var out []EligibleExecutor
	for _, acc := range c.Accounts.ListAccountsRaw() {
		for _, b := range acc.Bindings {
			if acc.AccountID == coordAccID && b.BindingID == coordBindID {
				continue
			}
			if b.ApprovalStatus != ApprovalPassed {
				continue
			}
			if !b.LoggedIn && strings.TrimSpace(b.APIKey) == "" {
				continue
			}
			if !isValidProtocolStr(b.Protocol) {
				continue
			}
			out = append(out, EligibleExecutor{
				AccountID: acc.AccountID,
				BindingID: b.BindingID,
				Backend:   "api:" + b.Provider,
				Provider:  b.Provider,
				Protocol:  b.Protocol,
				Model:     b.Model,
			})
		}
	}
	return out
}

func (c *V2Controller) executeRun(runID string, account Account, coordBinding BindingEntry, promptText, existingFHSID, resumeKey string) {
	c.mu.Lock()
	r := c.runs[runID]
	cfg := c.agentConfig
	c.mu.Unlock()
	if r == nil {
		return
	}
	sessionID := r.SessionID
	toolDefs := c.Tools.ListTools(true)
	allowedTools := make([]string, 0, len(toolDefs))
	for _, td := range toolDefs {
		allowedTools = append(allowedTools, td.Name)
	}
	eligible := c.collectEligibleExecutors(account.AccountID, coordBinding.BindingID)

	sysInstr := c.BuildSystemInstructions()
	if eAcc, eBind, eOK := c.Accounts.ResolveExecutionBinding(); eOK && eAcc != nil && eBind != nil {
		if (eAcc.AccountID != account.AccountID || eBind.BindingID != coordBinding.BindingID) &&
			eBind.ApprovalStatus == ApprovalPassed && len(eligible) > 0 {
			sysInstr += fmt.Sprintf("\n[Delegated Executor Configured] execution_provider=%s, model=%s, binding_id=%s, backend=api:%s (use delegate_task when offloading reasoning/coding subtasks to this execution model).",
				eBind.Provider, eBind.Model, eBind.BindingID, eBind.Provider)
		}
	}
	effPrompt := promptText
	if sysInstr != "" {
		effPrompt = strings.TrimSpace(sysInstr + "\n\n" + promptText)
	}

	if c.Approvals.IsRunCancelled(runID) {
		c.transitionRun(runID, RunCancelled, "cancelled", "cancelled", "", "", "", "", "", nil)
		c.Scheduler.CompleteUserTask(runID, RunCancelled)
		return
	}

	c.FreeHand.Ledger.InitRun(runID, sessionID, account.AccountID, coordBinding.BindingID, &r.Budget)
	if len(eligible) > 0 {
		c.FreeHand.Ledger.RegisterEligibleExecutors(runID, eligible)
	}

	c.transitionRun(runID, RunDeciding, "coordinator_decide", "running", "", "", "", "", "", nil)
	coordTimeoutSec := 1800.0
	if r.Budget.MaxElapsedMS > 0 {
		coordTimeoutSec = float64(r.Budget.MaxElapsedMS) / 1000.0
		if coordTimeoutSec < 180.0 {
			coordTimeoutSec = 180.0
		}
	}

	turnRes, err := c.FreeHand.RunCoordinatorTurn(RunCoordinatorTurnOpts{
		RunID:               runID,
		SessionID:           sessionID,
		AccountID:           account.AccountID,
		BindingID:           coordBinding.BindingID,
		AccountRevision:     account.AccountRevision,
		AuthGeneration:      account.AuthGeneration,
		PromptText:          effPrompt,
		WorkspaceCWD:        c.wsDir,
		StageID:             "coordinator_decide",
		FreeHandSessionID:   existingFHSID,
		AllowedTools:        allowedTools,
		IncludeDelegateTask: true,
		EligibleExecutors:   eligible,
		Budget:              &r.Budget,
		TimeoutSec:          coordTimeoutSec,
		ReasoningEffort:     cfg.ReasoningEffort,
	})
	if err != nil {
		if c.Approvals.IsRunCancelled(runID) {
			c.transitionRun(runID, RunCancelled, "cancelled", "cancelled", "", "", "", "", "", nil)
			c.Scheduler.CompleteUserTask(runID, RunCancelled)
			return
		}
		errCode := "acp_error"
		if de, ok := err.(*DomainError); ok {
			errCode = de.Code
		}
		c.transitionRun(runID, RunFailed, "failed", "failed", errCode, err.Error(), "", "", "", nil)
		c.Scheduler.CompleteUserTask(runID, RunFailed)
		return
	}

	c.saveFreeHandResume(resumeKey, turnRes.FreeHandSessionID, c.wsDir)
	if turnRes.Cancelled || c.Approvals.IsRunCancelled(runID) {
		c.transitionRun(runID, RunCancelled, "cancelled", "cancelled", "", "", "", "", turnRes.FreeHandSessionID, nil)
		c.Scheduler.CompleteUserTask(runID, RunCancelled)
		return
	}

	pendingReceipts := turnRes.DelegationReceipts
	if len(pendingReceipts) == 0 && turnRes.DelegationReceipt != nil {
		pendingReceipts = []*DelegationReceipt{turnRes.DelegationReceipt}
	}

	finalContent := turnRes.Content
	if len(pendingReceipts) > 0 {
		c.transitionRun(runID, RunHandover, "handover", "running", "", "", "", "", turnRes.FreeHandSessionID, nil)
		var completed []*DelegationReceipt
		for _, rec := range pendingReceipts {
			if c.Approvals.IsRunCancelled(runID) {
				c.transitionRun(runID, RunCancelled, "cancelled", "cancelled", "", "", "", "", "", nil)
				c.Scheduler.CompleteUserTask(runID, RunCancelled)
				return
			}
			c.transitionRun(runID, RunExecuting, "executor", "running", "", "", "", "", "", nil)
			res := c.runDelegatedExecutor(runID, rec)
			completed = append(completed, res)
		}

		c.transitionRun(runID, RunSummarizing, "summary", "running", "", "", "", "", "", nil)
		sumRes, sErr := c.FreeHand.RetrySummary(runID, "Summarize the delegated execution results for the user concisely and accurately.", completed, 60.0)
		if sErr != nil {
			t := true
			c.FreeHand.Ledger.MarkSummaryResult(runID, "failed", "", sErr.Error())
			c.transitionRun(runID, RunFailed, "summary_failed", "failed", "summary_failed", sErr.Error(), "", "", "", &t)
			c.Scheduler.CompleteUserTask(runID, RunFailed)
			return
		}
		finalContent = sumRes.Content
		c.FreeHand.Ledger.MarkSummaryResult(runID, "completed", finalContent, "")
	}

	var assistantMsgID string
	if strings.TrimSpace(finalContent) == "" && turnRes.StopReason == "max_turns" {
		finalContent = "已达到单轮最大执行步数，操作已暂停。请查看当前电脑画面，如需继续请直接告诉我下一步。"
	}
	if strings.TrimSpace(finalContent) != "" {
		if msg, mErr := c.Sessions.AppendMessage(sessionID, "assistant", AppendMessageOpts{
			Text:         finalContent,
			IsFinalReply: true,
			Source:       "coordinator",
		}); mErr == nil {
			assistantMsgID = msg.MessageID
		}
	}
	f := false
	c.transitionRun(runID, RunCompleted, "completed", "completed", "", "", finalContent, assistantMsgID, turnRes.FreeHandSessionID, &f)
	c.Scheduler.CompleteUserTask(runID, RunCompleted)
}

func (c *V2Controller) runDelegatedExecutor(runID string, rec *DelegationReceipt) *DelegationReceipt {
	acc, accOK := c.Accounts.GetAccount(rec.ExecutorAccountID)
	var bind *BindingEntry
	if accOK && acc != nil {
		bind = acc.GetBinding(rec.ExecutorBindingID)
	}
	if !accOK || acc == nil || bind == nil {
		updated, _ := c.FreeHand.Ledger.MarkExecutorResult(runID, rec.DelegationID, "failed", "", "", 0, "binding_missing", "executor binding no longer available")
		return updated
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	outText, err := ExecuteDelegatedLLM(ctx, *acc, *bind, c.Accounts.GetProxyConfig(), rec.SessionID, rec.Task, nil)
	if err != nil {
		updated, _ := c.FreeHand.Ledger.MarkExecutorResult(runID, rec.DelegationID, "failed", "", "", 0, "executor_failed", err.Error())
		return updated
	}
	updated, _ := c.FreeHand.Ledger.MarkExecutorResult(runID, rec.DelegationID, "completed", outText, "", 0, "", "")
	if c.Events != nil {
		_, _ = c.Events.Publish("delegation.completed", map[string]any{
			"delegation_id":  rec.DelegationID,
			"target_backend": rec.TargetBackend,
			"status":         "completed",
			"summary":        truncateRunes(outText, 400),
		}, EventOpts{SessionID: rec.SessionID, RunID: runID, StageID: "executor", DelegationID: rec.DelegationID})
	}
	return updated
}

func (c *V2Controller) RetrySummary(runID string) (map[string]any, error) {
	c.mu.Lock()
	r := c.runs[runID]
	c.mu.Unlock()
	if r == nil {
		return nil, NewHTTPError(400, "invalid_payload", "unknown run_id: "+runID)
	}
	st := c.FreeHand.Ledger.GetRun(runID)
	if st == nil {
		return nil, NewHTTPError(400, "invalid_payload", "handover ledger missing run: "+runID)
	}
	c.transitionRun(runID, RunSummarizing, "summary", "running", "", "", "", "", "", nil)
	sumRes, err := c.FreeHand.RetrySummary(runID, "Summarize the completed execution results cleanly for the user.", st.Receipts, 60.0)
	if err != nil {
		t := true
		c.FreeHand.Ledger.MarkSummaryResult(runID, "failed", "", err.Error())
		c.transitionRun(runID, RunFailed, "summary_failed", "failed", "summary_failed", err.Error(), "", "", "", &t)
		return nil, err
	}
	var msgID string
	if msg, mErr := c.Sessions.AppendMessage(st.SessionID, "assistant", AppendMessageOpts{
		Text:         sumRes.Content,
		IsFinalReply: true,
		Source:       "summary",
	}); mErr == nil {
		msgID = msg.MessageID
	}
	f := false
	c.FreeHand.Ledger.MarkSummaryResult(runID, "completed", sumRes.Content, "")
	c.transitionRun(runID, RunCompleted, "completed", "completed", "", "", sumRes.Content, msgID, sumRes.FreeHandSessionID, &f)
	c.mu.Lock()
	out := c.runs[runID].toMap()
	c.mu.Unlock()
	return out, nil
}

func (c *V2Controller) CancelSession(sessionID, runID string) map[string]any {
	var targetRunIDs []string
	c.mu.Lock()
	for rid, r := range c.runs {
		if r.SessionID != sessionID {
			continue
		}
		if runID != "" && rid != runID {
			continue
		}
		if r.State.BlocksAccountSwitch() {
			targetRunIDs = append(targetRunIDs, rid)
		}
	}
	c.mu.Unlock()

	for _, rid := range targetRunIDs {
		c.Approvals.CancelRun(sessionID, rid)
		c.FreeHand.CancelRun(rid)
		c.Scheduler.CancelUserTask(rid)
		// Reject any pending approvals associated with this cancelled run & notify SSE subscribers.
		for _, p := range c.Approvals.ListPending(sessionID, rid) {
			denied := false
			sessCopy := sessionID
			if _, resolvedRec, err := c.Approvals.ResolveDecision(p.PermissionID, ResolveDecisionOpts{
				Approved:  &denied,
				Scope:     "once",
				Resolved:  true,
				SessionID: &sessCopy,
				Channel:   "cancel",
			}); err == nil && resolvedRec != nil {
				c.FreeHand.HookBridge.NotifyDecision(p.PermissionID)
				_, _ = c.Events.Publish("permission.resolved", map[string]any{
					"decision":  "deny",
					"reason":    "run_cancelled",
					"actor":     "cancel",
					"tool_name": p.ToolName,
					"label":     p.Label,
					"summary":   p.Summary,
				}, EventOpts{SessionID: sessionID, RunID: rid, StageID: p.StageID, CallID: p.CallID, PermissionID: p.PermissionID})
			}
		}
		c.mu.Lock()
		delete(c.queuedExecutions, rid)
		c.mu.Unlock()
		c.transitionRun(rid, RunCancelled, "cancelled", "cancelled", "", "", "", "", "", nil)
		c.Scheduler.CompleteUserTask(rid, RunCancelled)
	}
	return map[string]any{
		"ok":                true,
		"session_id":        sessionID,
		"cancelled_run_ids": targetRunIDs,
	}
}

func (c *V2Controller) ResolveApproval(permissionID string, approved bool, scope, channel string, sessionID *string) (map[string]any, error) {
	if scope == "" {
		scope = "once"
	}
	if channel == "" {
		channel = "web"
	}
	resMap, rec, err := c.Approvals.ResolveDecision(permissionID, ResolveDecisionOpts{
		Approved:  &approved,
		Scope:     scope,
		Resolved:  true,
		SessionID: sessionID,
		Channel:   channel,
	})
	if err != nil {
		return nil, err
	}
	c.FreeHand.HookBridge.NotifyDecision(permissionID)
	if rec != nil {
		decStr := "deny"
		if approved {
			decStr = "allow"
		}
		_, _ = c.Events.Publish("permission.resolved", map[string]any{
			"decision":  decStr,
			"scope":     scope,
			"actor":     channel,
			"tool_name": rec.ToolName,
			"label":     rec.Label,
			"summary":   rec.Summary,
		}, EventOpts{
			SessionID:    rec.SessionID,
			RunID:        rec.RunID,
			StageID:      rec.StageID,
			CallID:       rec.CallID,
			PermissionID: permissionID,
		})
	}
	return resMap, nil
}

func (c *V2Controller) GetRun(runID string) *RunRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.runs[runID].clone()
}

func (c *V2Controller) WaitForRun(runID string, timeout time.Duration) (*RunRecord, bool) {
	c.mu.Lock()
	r := c.runs[runID]
	if r == nil {
		c.mu.Unlock()
		return nil, false
	}
	ch := r.doneCh
	if r.State.IsTerminal() || ch == nil {
		cp := r.clone()
		c.mu.Unlock()
		return cp, true
	}
	c.mu.Unlock()

	select {
	case <-ch:
	case <-time.After(timeout):
		return c.GetRun(runID), false
	}
	return c.GetRun(runID), true
}

func (c *V2Controller) GetStateSnapshot() (map[string]any, string, *EventSubscription) {
	return c.Events.SnapshotWithWatermark(func() map[string]any {
		c.mu.Lock()
		runs := make([]map[string]any, 0, len(c.runs))
		for _, r := range c.runs {
			runs = append(runs, r.toMap())
		}
		cfg := c.agentConfig
		c.mu.Unlock()

		nowMS := c.timeMSFn()
		pendingRaw := c.Approvals.ListPending("", "")
		pending := make([]map[string]any, 0, len(pendingRaw))
		for _, p := range pendingRaw {
			parsedArgs := map[string]any{}
			if p.ArgsJSON != "" {
				_ = json.Unmarshal([]byte(p.ArgsJSON), &parsedArgs)
			}
			label := p.Label
			if label == "" {
				label = p.ToolName
			}
			summary := p.Summary
			if summary == "" {
				summary = p.ActionScope
			}
			cmdPrev := p.CommandPreview
			if cmdPrev == "" {
				cmdPrev = summary
			}
			risk := p.RiskLevel
			if risk == "" {
				risk = "medium"
			}
			rem := p.ExpiresAtMS - nowMS
			if rem < 0 {
				rem = 0
			}
			pending = append(pending, map[string]any{
				"permission_id":   p.PermissionID,
				"call_id":         p.CallID,
				"run_id":          p.RunID,
				"stage_id":        p.StageID,
				"session_id":      p.SessionID,
				"tool_name":       p.ToolName,
				"label":           label,
				"summary":         summary,
				"command_preview": cmdPrev,
				"cwd":             p.Cwd,
				"risk_level":      risk,
				"args":            parsedArgs,
				"action_scope":    p.ActionScope,
				"is_compound":     p.ActionScope == "bash_compound",
				"expires_at_ms":   p.ExpiresAtMS,
				"remaining_ms":    rem,
			})
		}
		var activeRedacted any
		activeID := c.Accounts.ActiveAccountID()
		if acc, ok := c.Accounts.ActiveAccount(); ok && acc != nil {
			activeRedacted = acc.Redact(acc.AccountID == activeID)
		}
		return map[string]any{
			"controller_mode":     string(c.Control.Mode()),
			"control_epoch":       c.Control.ControlEpoch(),
			"estop_active":        c.Approvals.IsEStopActive(),
			"active_account":      activeRedacted,
			"agent_config":        cfg,
			"preloaded_counts":    c.GetPreloadedCounts(),
			"runs":                runs,
			"pending_permissions": pending,
			"memory": map[string]any{
				"available_mib":  c.Scheduler.AvailableMiB(false),
				"reserved_mib":   c.Scheduler.ReservedMiB(),
				"pressure_state": c.Scheduler.PressureState(false),
			},
		}
	})
}
