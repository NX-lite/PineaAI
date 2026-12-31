package v2

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

type SessionPermit struct {
	SessionID            string
	AccountRevision      int
	ToolName             string
	ServiceInstanceID    string
	ConfigRevision       int
	ScreenID             string
	ConnectionGeneration int
	GrantedByPermID      string
}

type permitKey struct {
	SessionID       string
	AccountRevision int
	ToolName        string
}

// ApprovalGate enforces single-use and session-scoped tool approvals, first-decision-wins
// resolution, run cancellation, and manual E-Stop unlocking.
type ApprovalGate struct {
	mu                 sync.RWMutex
	estop              func(active bool, reason string)
	estopCheck         func() bool
	timeMSFn           func() int64
	onCancelRun        func(sessionID, runID string)
	records            map[string]*ApprovalRecord
	consumedPermits    map[string]bool
	sessionPermits     map[permitKey]SessionPermit
	mutedRuns          map[string]bool
	cancelledRuns      map[string]string
	estopVersion       int
	toolConfigRevision int
	autoApproveSafe    bool
}

func NewApprovalGate(estopSetter func(bool, string), estopChecker func() bool, timeMSFn func() int64, onCancelRun func(string, string)) *ApprovalGate {
	if timeMSFn == nil {
		timeMSFn = func() int64 { return time.Now().UnixMilli() }
	}
	return &ApprovalGate{
		estop:              estopSetter,
		estopCheck:         estopChecker,
		timeMSFn:           timeMSFn,
		onCancelRun:        onCancelRun,
		records:            make(map[string]*ApprovalRecord),
		consumedPermits:    make(map[string]bool),
		sessionPermits:     make(map[permitKey]SessionPermit),
		mutedRuns:          make(map[string]bool),
		cancelledRuns:      make(map[string]string),
		estopVersion:       1,
		toolConfigRevision: 1,
		autoApproveSafe:    true,
	}
}

func (g *ApprovalGate) SetAutoApproveSafe(enabled bool) {
	g.mu.Lock()
	g.autoApproveSafe = enabled
	g.mu.Unlock()
}

func (g *ApprovalGate) IsAutoApproveSafe() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.autoApproveSafe
}

func (g *ApprovalGate) EStopVersion() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.estopVersion
}

func (g *ApprovalGate) ToolConfigRevision() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.toolConfigRevision
}

func (g *ApprovalGate) IsEStopActive() bool {
	if g.estopCheck != nil {
		return g.estopCheck()
	}
	return false
}

func (g *ApprovalGate) VerifyExecutionEligibility(status ApprovalStatus, controllerVerified bool, isPureText bool, executorName string) error {
	if status != ApprovalPassed {
		kind := "execution"
		if isPureText {
			kind = "pure_text"
		}
		if executorName == "" {
			executorName = "executor"
		}
		return NewDomainError(ErrApprovalNotVerified, fmt.Sprintf("%s blocked for %s: approval_status=%s", kind, executorName, status))
	}
	if !controllerVerified {
		return NewDomainError(ErrApprovalNotVerified, "controller approval verification required")
	}
	return nil
}

type CreateApprovalOpts struct {
	PermissionID        string
	CallID              string
	RunID               string
	StageID             string
	SessionID           string
	AccountID           string
	AccountRevision     int
	Executor            string
	ServiceInstance     string
	RawToolName         string
	Scope               string
	ArgDigest           string
	ConfigVersion       int
	TTLSec              float64
	ScreenID            string
	DisplayRole         DisplayRole
	Source              string
	ConnectionGen       int
	LayoutVersion       int
	CalibrationVersion  int
	Label               string
	Summary             string
	CommandPreview      string
	Cwd                 string
	RiskLevel           string
	ArgsJSON            string
}

func (g *ApprovalGate) CreateApproval(opts CreateApprovalOpts) (*ApprovalRecord, error) {
	if opts.PermissionID == "" || opts.CallID == "" || opts.RunID == "" || opts.SessionID == "" {
		return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "missing required approval identifiers")
	}
	if opts.TTLSec <= 0 {
		return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "ttl_sec must be positive")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if existing, ok := g.records[opts.PermissionID]; ok {
		cp := *existing
		return &cp, nil
	}
	nowMS := g.timeMSFn()
	rec := &ApprovalRecord{
		PermissionID:         opts.PermissionID,
		CallID:               opts.CallID,
		RunID:                opts.RunID,
		StageID:              defaultStr(opts.StageID, "main"),
		SessionID:            opts.SessionID,
		AccountID:            opts.AccountID,
		AccountRevision:      opts.AccountRevision,
		Backend:              opts.Executor,
		ServiceInstanceID:    opts.ServiceInstance,
		ToolName:             opts.RawToolName,
		ActionScope:          opts.Scope,
		ParamsDigest:         opts.ArgDigest,
		ConfigRevision:       opts.ConfigVersion,
		ExpiresAtMS:          nowMS + int64(opts.TTLSec*1000),
		ScreenID:             opts.ScreenID,
		DisplayRole:          opts.DisplayRole,
		VideoSource:          opts.Source,
		ConnectionGeneration: opts.ConnectionGen,
		LayoutRevision:       opts.LayoutVersion,
		CalibrationRevision:  opts.CalibrationVersion,
		Decision:             "pending",
		DecisionScope:        "once",
		Label:                opts.Label,
		Summary:              opts.Summary,
		CommandPreview:       opts.CommandPreview,
		Cwd:                  opts.Cwd,
		RiskLevel:            defaultStr(opts.RiskLevel, "medium"),
		ArgsJSON:             opts.ArgsJSON,
	}
	g.records[opts.PermissionID] = rec
	cp := *rec
	return &cp, nil
}

func (g *ApprovalGate) HasSessionPermit(sessionID string, accountRev int, rawToolName, serviceInstance string, configVersion *int) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	p, ok := g.sessionPermits[permitKey{SessionID: sessionID, AccountRevision: accountRev, ToolName: rawToolName}]
	if !ok {
		return false
	}
	if serviceInstance != "" && p.ServiceInstanceID != serviceInstance {
		return false
	}
	if configVersion != nil && p.ConfigRevision != *configVersion {
		return false
	}
	return true
}

type ResolveDecisionOpts struct {
	Approved           *bool
	Scope              string
	Resolved           bool
	SessionID          *string
	AccountID          *string
	AccountRevision    *int
	ConfigVersion      *int
	ScreenID           *string
	ConnectionGen      *int
	LayoutVersion      *int
	CalibrationVersion *int
	Channel            string
}

func (g *ApprovalGate) ResolveDecision(permissionID string, opts ResolveDecisionOpts) (map[string]any, *ApprovalRecord, error) {
	if permissionID == "" {
		return nil, nil, NewHTTPError(http.StatusBadRequest, "validation_error", "permission_id is required")
	}
	if !opts.Resolved {
		return map[string]any{"permission_id": permissionID, "applied": false, "status": "pending_check", "reason": "unresolved_response"}, nil, nil
	}
	if opts.Approved == nil {
		return nil, nil, NewHTTPError(http.StatusBadRequest, "validation_error", "approved must be a strict boolean")
	}
	scope := defaultStr(opts.Scope, "once")
	if scope != "once" && scope != "session" {
		return nil, nil, NewHTTPError(http.StatusBadRequest, "validation_error", "unsupported decision scope: "+scope)
	}
	channel := defaultStr(opts.Channel, "web")

	g.mu.Lock()
	defer g.mu.Unlock()
	rec, ok := g.records[permissionID]
	if !ok {
		return nil, nil, NewHTTPError(http.StatusNotFound, "validation_error", "unknown permission_id: "+permissionID)
	}
	if rec.Decision != "pending" {
		cp := *rec
		return map[string]any{
			"permission_id":    permissionID,
			"applied":          false,
			"already_resolved": true,
			"decision":         rec.Decision,
			"decision_scope":   rec.DecisionScope,
			"channel":          channel,
		}, &cp, nil
	}
	if _, cancelled := g.cancelledRuns[rec.RunID]; cancelled {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "run already cancelled")
	}
	nowMS := g.timeMSFn()
	if nowMS > rec.ExpiresAtMS {
		rec.Decision = "expired"
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "approval request expired")
	}
	if opts.SessionID != nil && *opts.SessionID != rec.SessionID {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "session mismatch")
	}
	if opts.AccountID != nil && *opts.AccountID != rec.AccountID {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "account mismatch")
	}
	if opts.AccountRevision != nil && *opts.AccountRevision != rec.AccountRevision {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "stale account_revision")
	}
	if opts.ConfigVersion != nil && *opts.ConfigVersion != rec.ConfigRevision {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "stale config_version")
	}
	if opts.ScreenID != nil && *opts.ScreenID != rec.ScreenID {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "screen_id mismatch")
	}
	if opts.ConnectionGen != nil && *opts.ConnectionGen != rec.ConnectionGeneration {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "stale connection_generation")
	}
	if opts.LayoutVersion != nil && *opts.LayoutVersion != rec.LayoutRevision {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "stale layout_revision")
	}
	if opts.CalibrationVersion != nil && *opts.CalibrationVersion != rec.CalibrationRevision {
		return nil, nil, NewHTTPError(http.StatusConflict, "validation_error", "stale calibration_revision")
	}

	decisionStr := "denied"
	effScope := "once"
	if *opts.Approved {
		decisionStr = "approved"
		effScope = scope
	}
	rec.Decision = decisionStr
	rec.DecisionScope = effScope

	if *opts.Approved && effScope == "session" {
		g.sessionPermits[permitKey{SessionID: rec.SessionID, AccountRevision: rec.AccountRevision, ToolName: rec.ToolName}] = SessionPermit{
			SessionID:            rec.SessionID,
			AccountRevision:      rec.AccountRevision,
			ToolName:             rec.ToolName,
			ServiceInstanceID:    rec.ServiceInstanceID,
			ConfigRevision:       rec.ConfigRevision,
			ScreenID:             rec.ScreenID,
			ConnectionGeneration: rec.ConnectionGeneration,
			GrantedByPermID:      permissionID,
		}
	}
	cp := *rec
	return map[string]any{
		"permission_id":    permissionID,
		"applied":          true,
		"already_resolved": false,
		"decision":         decisionStr,
		"decision_scope":   effScope,
		"channel":          channel,
	}, &cp, nil
}

func (g *ApprovalGate) ConsumePermit(permissionID, callID, runID, sessionID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	rec, ok := g.records[permissionID]
	if !ok || rec.Decision != "approved" {
		return false
	}
	if _, cancelled := g.cancelledRuns[rec.RunID]; cancelled {
		return false
	}
	if callID != "" && rec.CallID != callID {
		return false
	}
	if runID != "" && rec.RunID != runID {
		return false
	}
	if sessionID != "" && rec.SessionID != sessionID {
		return false
	}
	if g.consumedPermits[permissionID] {
		return false
	}
	g.consumedPermits[permissionID] = true
	return true
}

func (g *ApprovalGate) ListPending(sessionID, runID string) []ApprovalRecord {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []ApprovalRecord
	for _, rec := range g.records {
		if rec.Decision != "pending" {
			continue
		}
		if sessionID != "" && rec.SessionID != sessionID {
			continue
		}
		if runID != "" && rec.RunID != runID {
			continue
		}
		out = append(out, *rec)
	}
	return out
}

func (g *ApprovalGate) GetRecord(permissionID string) (ApprovalRecord, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	rec, ok := g.records[permissionID]
	if !ok {
		return ApprovalRecord{}, false
	}
	return *rec, true
}

func (g *ApprovalGate) OnAccountSwitch() {
	g.mu.Lock()
	clear(g.sessionPermits)
	g.mu.Unlock()
}

func (g *ApprovalGate) OnSessionDelete(sessionID string) {
	g.mu.Lock()
	for k := range g.sessionPermits {
		if k.SessionID == sessionID {
			delete(g.sessionPermits, k)
		}
	}
	g.mu.Unlock()
}

func (g *ApprovalGate) OnToolReconfig(toolName string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.toolConfigRevision++
	if toolName == "" {
		clear(g.sessionPermits)
	} else {
		for k := range g.sessionPermits {
			if k.ToolName == toolName {
				delete(g.sessionPermits, k)
			}
		}
	}
	return g.toolConfigRevision
}

func (g *ApprovalGate) OnIdentityLoss() {
	g.mu.Lock()
	clear(g.sessionPermits)
	g.mu.Unlock()
}

func (g *ApprovalGate) MuteTTS(runID string) {
	g.mu.Lock()
	g.mutedRuns[runID] = true
	g.mu.Unlock()
}

func (g *ApprovalGate) IsTTSMuted(runID string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.mutedRuns[runID]
}

func (g *ApprovalGate) CancelRun(sessionID, runID string) ([]ApprovalRecord, map[string]any) {
	g.mu.Lock()
	g.cancelledRuns[runID] = sessionID
	var invalidated []ApprovalRecord
	for _, rec := range g.records {
		if rec.RunID == runID && (sessionID == "" || rec.SessionID == sessionID) && rec.Decision == "pending" {
			rec.Decision = "cancelled"
			invalidated = append(invalidated, *rec)
		}
	}
	cb := g.onCancelRun
	g.mu.Unlock()
	if cb != nil {
		cb(sessionID, runID)
	}
	return invalidated, map[string]any{
		"session_id":            sessionID,
		"run_id":                runID,
		"status":                "cancelling",
		"invalidated_approvals": len(invalidated),
	}
}

func (g *ApprovalGate) IsRunCancelled(runID string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.cancelledRuns[runID]
	return ok
}

func (g *ApprovalGate) TriggerEStop(reason, source string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.estop != nil {
		r := reason
		if r == "" {
			r = source
		}
		g.estop(true, r)
	}
	return g.estopVersion
}

func (g *ApprovalGate) ClearEStop(reason string, verifiedManual bool, expectedVersion int) (int, error) {
	if !verifiedManual {
		return 0, NewDomainError(ErrScopeDenied, "automatic channels cannot clear E-Stop")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if expectedVersion != g.estopVersion {
		return 0, NewHTTPError(http.StatusConflict, "validation_error", "stale estop_version")
	}
	if g.estop != nil {
		g.estop(false, reason)
	}
	g.estopVersion++
	return g.estopVersion, nil
}
