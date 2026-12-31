package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
	"pinea-core/internal/tools"
)

var (
	ErrEStopActive = errors.New("estop is active")
	ErrEmptyPrompt = errors.New("message content is required")
)

const defaultSystemPrompt = `You are PineaCAM, a concise, helpful local AI agent running on an embedded camera and HID controller. Use available tools carefully, respect safety constraints, and summarize results clearly.`

type Options struct {
	Model             string
	MaxIterations     int
	ConfirmHighRisk   bool
	PermissionTimeout time.Duration
	EStopDefault      bool
	SystemPrompt      string
	LLMConfig         config.LLMConfig
}

type PermissionDecision struct {
	Approved bool
	Reason   string
}

type HealthStatus struct {
	Provider  string
	Protocol  string
	Model     string
	AccountID string
	Ready     bool
}

type Loop struct {
	opts  Options
	tools *tools.Registry
	store *session.Store
	bus   *bus.Bus

	llmMu    sync.RWMutex
	llm      llm.ChatClient
	llmCfg   config.LLMConfig
	llmReady bool

	estop        atomic.Bool
	mu           sync.Mutex
	activeRuns   map[string]context.CancelFunc
	pendingPerms map[string]chan PermissionDecision
}

func NewLoop(opts Options, client llm.ChatClient, registry *tools.Registry, store *session.Store, eventBus *bus.Bus) *Loop {
	if opts.MaxIterations <= 0 {
		opts.MaxIterations = 12
	}
	if opts.PermissionTimeout <= 0 {
		opts.PermissionTimeout = 60 * time.Second
	}
	if strings.TrimSpace(opts.SystemPrompt) == "" {
		opts.SystemPrompt = defaultSystemPrompt
	}

	llmCfg := opts.LLMConfig
	if llmCfg.Provider == "" && llmCfg.BaseURL == "" && llmCfg.Model == "" && llmCfg.APIKey == "" {
		llmCfg = config.LLMConfig{
			Provider: "openai",
			Model:    opts.Model,
		}
	} else {
		llmCfg = config.NormalizeLLMConfig(llmCfg)
		if opts.Model != "" && llmCfg.Model == "" {
			llmCfg.Model = opts.Model
		}
	}
	if opts.Model == "" {
		opts.Model = llmCfg.Model
	}
	inspectedClient, initStatus := llm.InspectProvider(llmCfg)
	if client == nil {
		client = inspectedClient
	}

	l := &Loop{
		opts:         opts,
		llm:          client,
		llmCfg:       llmCfg,
		llmReady:     initStatus.Ready,
		tools:        registry,
		store:        store,
		bus:          eventBus,
		activeRuns:   make(map[string]context.CancelFunc),
		pendingPerms: make(map[string]chan PermissionDecision),
	}
	l.estop.Store(opts.EStopDefault)
	return l
}

func (l *Loop) snapshotLLM() (llm.ChatClient, string, float64) {
	l.llmMu.RLock()
	client := l.llm
	model := l.llmCfg.Model
	if model == "" {
		model = l.opts.Model
	}
	temp := l.llmCfg.Temperature
	l.llmMu.RUnlock()
	return client, model, temp
}

// StreamRawChat forwards a raw chat completion request through the currently active LLM client.
func (l *Loop) StreamRawChat(ctx context.Context, req llm.ChatRequest, onDelta func(string)) (*llm.ChatResponse, error) {
	if l.IsEStop() {
		return nil, ErrEStopActive
	}
	client, activeModel, defaultTemp := l.snapshotLLM()
	if client == nil {
		return nil, errors.New("no LLM client configured")
	}
	reqModel := strings.TrimSpace(req.Model)
	if reqModel == "" || strings.EqualFold(reqModel, "pinea-active") {
		req.Model = activeModel
	}
	if req.Temperature == 0 {
		req.Temperature = defaultTemp
	}
	return client.StreamChat(ctx, req, onDelta)
}

func (l *Loop) GetLLMConfig() config.LLMConfig {
	l.llmMu.RLock()
	cfg := l.llmCfg
	l.llmMu.RUnlock()
	return cfg
}

func (l *Loop) GetHealthStatus() HealthStatus {
	l.llmMu.RLock()
	st := HealthStatus{
		Provider:  l.llmCfg.Provider,
		Protocol:  l.llmCfg.Protocol,
		Model:     l.llmCfg.Model,
		AccountID: l.llmCfg.AccountID,
		Ready:     l.llmReady,
	}
	if st.Model == "" {
		st.Model = l.opts.Model
	}
	l.llmMu.RUnlock()
	return st
}

func (l *Loop) GetProviderStatus() llm.ProviderStatus {
	l.llmMu.RLock()
	cfg := l.llmCfg
	l.llmMu.RUnlock()
	_, status := llm.InspectProvider(cfg)
	return status
}

func (l *Loop) UpdateProvider(cfg config.LLMConfig) (llm.ProviderStatus, error) {
	cfg = config.NormalizeLLMConfig(cfg)
	if !config.IsValidProvider(cfg.Provider) {
		return llm.ProviderStatus{}, fmt.Errorf("unsupported provider: %s", cfg.Provider)
	}
	l.llmMu.RLock()
	cur := l.llmCfg
	l.llmMu.RUnlock()
	if cfg.MaxContextMessages <= 0 {
		cfg.MaxContextMessages = cur.MaxContextMessages
	}
	if cfg.Temperature == 0 {
		cfg.Temperature = cur.Temperature
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = cur.TimeoutSeconds
	}
	client, status := llm.InspectProvider(cfg)

	l.llmMu.Lock()
	l.llm = client
	l.llmCfg = cfg
	l.llmReady = status.Ready
	l.opts.Model = cfg.Model
	l.llmMu.Unlock()

	if l.bus != nil {
		l.bus.Publish(bus.Event{
			Type: "provider.updated",
			Payload: map[string]any{
				"provider":     status.Provider,
				"protocol":     status.Protocol,
				"auth_mode":    status.AuthMode,
				"region":       status.Region,
				"sub_provider": status.SubProvider,
				"account_id":   status.AccountID,
				"proxy_url":    status.ProxyURL,
				"model":        status.Model,
				"base_url":     status.BaseURL,
				"has_api_key":  status.HasAPIKey,
				"api_key_hint": status.APIKeyHint,
				"ready":        status.Ready,
				"reason":       status.Reason,
			},
		})
	}
	return status, nil
}

func (l *Loop) UpdateProxyURL(proxyURL string) (llm.ProviderStatus, error) {
	cfg := l.GetLLMConfig()
	cfg.ProxyURL = strings.TrimSpace(proxyURL)
	return l.UpdateProvider(cfg)
}

func (l *Loop) IsEStop() bool {
	return l.estop.Load()
}

func (l *Loop) SetEStop(active bool, reason string) {
	l.estop.Store(active)
	if active {
		l.CancelAllRuns()
	}
	if l.bus != nil {
		l.bus.Publish(bus.Event{
			Type: "estop.triggered",
			Payload: map[string]any{
				"active": active,
				"reason": reason,
			},
		})
	}
}

func (l *Loop) CancelAllRuns() {
	l.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(l.activeRuns))
	for _, fn := range l.activeRuns {
		cancels = append(cancels, fn)
	}
	perms := make([]chan PermissionDecision, 0, len(l.pendingPerms))
	for id, ch := range l.pendingPerms {
		perms = append(perms, ch)
		delete(l.pendingPerms, id)
	}
	l.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	for _, ch := range perms {
		select {
		case ch <- PermissionDecision{Approved: false, Reason: "estop triggered"}:
		default:
		}
	}
}

func (l *Loop) ResolvePermission(id string, approved bool, reason string) bool {
	l.mu.Lock()
	ch, ok := l.pendingPerms[id]
	if ok {
		delete(l.pendingPerms, id)
	}
	l.mu.Unlock()

	if !ok {
		return false
	}
	select {
	case ch <- PermissionDecision{Approved: approved, Reason: reason}:
	default:
	}
	return true
}

func (l *Loop) StartRun(sessionID, content, source, imageB64 string) (string, error) {
	if l.IsEStop() {
		return "", ErrEStopActive
	}
	if strings.TrimSpace(content) == "" && strings.TrimSpace(imageB64) == "" {
		return "", ErrEmptyPrompt
	}
	if _, err := l.store.GetSession(sessionID); err != nil {
		return "", err
	}

	userMsg := session.Message{
		Role:      "user",
		Content:   content,
		Source:    source,
		Timestamp: time.Now().UTC(),
	}
	if err := l.store.AppendMessage(sessionID, userMsg); err != nil {
		return "", err
	}

	runID := newID("run")
	ctx, cancel := context.WithCancel(context.Background())

	l.mu.Lock()
	l.activeRuns[runID] = cancel
	l.mu.Unlock()

	go l.executeRun(ctx, cancel, runID, sessionID, imageB64)
	return runID, nil
}

func (l *Loop) executeRun(ctx context.Context, cancel context.CancelFunc, runID, sessionID, imageB64 string) {
	defer func() {
		cancel()
		l.mu.Lock()
		delete(l.activeRuns, runID)
		l.mu.Unlock()
	}()

	emitDone := func(text string) {
		if l.bus != nil {
			l.bus.Publish(bus.Event{
				Type: "message.done",
				Payload: map[string]any{
					"session_id": sessionID,
					"run_id":     runID,
					"text":       text,
				},
			})
		}
	}

	client, model, _ := l.snapshotLLM()

	var toolDefs []llm.ToolDefinition
	if l.tools != nil {
		toolDefs = l.tools.Definitions()
	}

	for iter := 0; iter < l.opts.MaxIterations; iter++ {
		if ctx.Err() != nil || l.IsEStop() {
			emitDone("[stopped]")
			return
		}

		sess, err := l.store.GetSession(sessionID)
		if err != nil {
			emitDone("error: " + err.Error())
			return
		}

		chatMsgs := make([]llm.ChatMessage, 0, len(sess.Messages)+1)
		if l.opts.SystemPrompt != "" {
			chatMsgs = append(chatMsgs, llm.ChatMessage{
				Role:    "system",
				Content: l.opts.SystemPrompt,
			})
		}
		lastUserIdx := -1
		for i, m := range sess.Messages {
			if m.Role == "user" {
				lastUserIdx = i
			}
		}
		for i, m := range sess.Messages {
			cm := llm.ChatMessage{
				Role:       m.Role,
				Content:    m.Content,
				ToolCalls:  m.ToolCalls,
				ToolCallID: m.ToolCallID,
			}
			if iter == 0 && i == lastUserIdx && imageB64 != "" {
				cm.ImageB64 = imageB64
			}
			chatMsgs = append(chatMsgs, cm)
		}

		resp, err := client.StreamChat(ctx, llm.ChatRequest{
			Model:    model,
			Messages: chatMsgs,
			Tools:    toolDefs,
		}, func(delta string) {
			if l.bus != nil && delta != "" {
				l.bus.Publish(bus.Event{
					Type: "message.delta",
					Payload: map[string]any{
						"session_id": sessionID,
						"run_id":     runID,
						"delta":      delta,
					},
				})
			}
		})
		if err != nil {
			if ctx.Err() != nil || l.IsEStop() {
				emitDone("[stopped]")
				return
			}
			emitDone("error: " + err.Error())
			return
		}

		_ = l.store.AppendMessage(sessionID, session.Message{
			Role:      "assistant",
			Content:   resp.Content,
			Timestamp: time.Now().UTC(),
			ToolCalls: resp.ToolCalls,
		})

		if len(resp.ToolCalls) == 0 {
			emitDone(resp.Content)
			return
		}

		for _, tc := range resp.ToolCalls {
			if ctx.Err() != nil || l.IsEStop() {
				emitDone("[stopped]")
				return
			}

			argsMap := parseArgsMap(tc.Function.Arguments)
			toolName := tc.Function.Name

			if l.opts.ConfirmHighRisk && l.tools != nil {
				if t, ok := l.tools.Get(toolName); ok && t.HighRisk() {
					dec := l.askPermission(ctx, sessionID, toolName, tc.Function.Arguments, argsMap)
					if !dec.Approved {
						msg := "permission denied"
						if dec.Reason != "" {
							msg = "permission denied: " + dec.Reason
						}
						if l.bus != nil {
							l.bus.Publish(bus.Event{
								Type: "tool.end",
								Payload: map[string]any{
									"session_id": sessionID,
									"run_id":     runID,
									"tool":       toolName,
									"ok":         false,
									"output":     msg,
								},
							})
						}
						_ = l.store.AppendMessage(sessionID, session.Message{
							Role:       "tool",
							Content:    msg,
							ToolCallID: tc.ID,
							Timestamp:  time.Now().UTC(),
						})
						continue
					}
				}
			}

			if l.bus != nil {
				l.bus.Publish(bus.Event{
					Type: "tool.start",
					Payload: map[string]any{
						"session_id": sessionID,
						"run_id":     runID,
						"tool":       toolName,
						"args":       argsMap,
					},
				})
			}

			var out string
			var execErr error
			if l.tools == nil {
				execErr = fmt.Errorf("no tool registry configured")
			} else {
				out, execErr = l.tools.Execute(ctx, toolName, json.RawMessage(tc.Function.Arguments))
			}

			ok := execErr == nil
			if execErr != nil {
				if out == "" {
					out = execErr.Error()
				} else {
					out = out + "\nerror: " + execErr.Error()
				}
			}

			if l.bus != nil {
				l.bus.Publish(bus.Event{
					Type: "tool.end",
					Payload: map[string]any{
						"session_id": sessionID,
						"run_id":     runID,
						"tool":       toolName,
						"ok":         ok,
						"output":     out,
					},
				})
			}

			_ = l.store.AppendMessage(sessionID, session.Message{
				Role:       "tool",
				Content:    out,
				ToolCallID: tc.ID,
				Timestamp:  time.Now().UTC(),
			})
		}
	}

	emitDone("Reached maximum tool iterations.")
}

func (l *Loop) askPermission(ctx context.Context, sessionID, toolName, rawArgs string, argsMap map[string]any) PermissionDecision {
	permID := newID("perm")
	ch := make(chan PermissionDecision, 1)

	l.mu.Lock()
	l.pendingPerms[permID] = ch
	l.mu.Unlock()

	summary := fmt.Sprintf("Execute %s(%s)", toolName, strings.TrimSpace(rawArgs))
	if len(summary) > 160 {
		summary = summary[:157] + "..."
	}

	if l.bus != nil {
		l.bus.Publish(bus.Event{
			Type: "permission.asked",
			Payload: map[string]any{
				"id":         permID,
				"session_id": sessionID,
				"tool":       toolName,
				"summary":    summary,
				"args":       argsMap,
			},
		})
	}

	timer := time.NewTimer(l.opts.PermissionTimeout)
	defer timer.Stop()

	var dec PermissionDecision
	select {
	case dec = <-ch:
	case <-ctx.Done():
		l.mu.Lock()
		delete(l.pendingPerms, permID)
		l.mu.Unlock()
		dec = PermissionDecision{Approved: false, Reason: "cancelled"}
	case <-timer.C:
		l.mu.Lock()
		delete(l.pendingPerms, permID)
		l.mu.Unlock()
		dec = PermissionDecision{Approved: false, Reason: "approval timed out"}
	}

	if l.bus != nil {
		l.bus.Publish(bus.Event{
			Type: "permission.resolved",
			Payload: map[string]any{
				"id":       permID,
				"approved": dec.Approved,
			},
		})
	}
	return dec
}

func parseArgsMap(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func newID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}
