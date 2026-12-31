package v2

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

type PeerInfo struct {
	ClientID string      `json:"client_id"`
	Role     PairingRole `json:"role"`
	Label    string      `json:"label"`
}

type ControlRequest struct {
	RequestID            string      `json:"request_id"`
	ClientID             string      `json:"client_id"`
	TargetID             string      `json:"target_id"`
	DisplayRole          DisplayRole `json:"display_role"`
	Purpose              string      `json:"purpose"`
	TTLSec               float64     `json:"ttl_sec"`
	RunID                string      `json:"run_id"`
	AccountRevision      int         `json:"account_revision"`
	Status               string      `json:"status"`
	GrantRevision        *int        `json:"grant_revision"`
	CreatedAtMS          int64       `json:"created_at_ms"`
	ScreenID             string      `json:"screen_id"`
	ConnectionGeneration *int        `json:"connection_generation"`
}

// ControlManager manages local vs external controller ownership, RBAC, and idempotent HID actions.
type ControlManager struct {
	mu                  sync.RWMutex
	estopCheck          func() bool
	onReleaseKeys       func()
	onInvalidateFrames  func()
	onInvalidateApprovals func()
	timeMSFn            func() int64

	mode               ControllerMode
	controlEpoch       int
	grantRevision      int
	peers              map[string]PeerInfo
	preferredPCID      *string
	allowedRoles       []DisplayRole
	allowedTargetID    string
	allowedScreenID    string
	allowedConnGen     *int
	activeGrant        *ControlGrant
	requests           map[string]*ControlRequest
	receipts           map[string]ActionReceipt
	inputLocked        bool
	lastVerifiedMS     map[string]int64
}

func NewControlManager(estopCheck func() bool, onReleaseKeys, onInvalidateApprovals func(), timeMSFn func() int64) *ControlManager {
	if timeMSFn == nil {
		timeMSFn = func() int64 { return time.Now().UnixMilli() }
	}
	return &ControlManager{
		estopCheck:            estopCheck,
		onReleaseKeys:         onReleaseKeys,
		onInvalidateApprovals: onInvalidateApprovals,
		timeMSFn:              timeMSFn,
		mode:                  ModeLocal,
		controlEpoch:          1,
		peers:                 make(map[string]PeerInfo),
		allowedRoles:          []DisplayRole{DisplayVirtualSecondary},
		requests:              make(map[string]*ControlRequest),
		receipts:              make(map[string]ActionReceipt),
		lastVerifiedMS:        make(map[string]int64),
	}
}

func (c *ControlManager) SetOnReleaseKeys(fn func()) {
	c.mu.Lock()
	c.onReleaseKeys = fn
	c.mu.Unlock()
}

func (c *ControlManager) Mode() ControllerMode {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mode
}

func (c *ControlManager) ControlEpoch() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.controlEpoch
}

func (c *ControlManager) PreferredPCID() *string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.preferredPCID == nil {
		return nil
	}
	s := *c.preferredPCID
	return &s
}

func (c *ControlManager) InputLocked() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.inputLocked
}

func (c *ControlManager) ActiveGrant() *ControlGrant {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.activeGrant == nil {
		return nil
	}
	cp := *c.activeGrant
	return &cp
}

func (c *ControlManager) Peers() []PeerInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]PeerInfo, 0, len(c.peers))
	for _, p := range c.peers {
		out = append(out, p)
	}
	return out
}

func (c *ControlManager) PeerRole(clientID string) (PairingRole, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.peers[clientID]
	if !ok {
		return RoleUnpaired, false
	}
	return p.Role, true
}

func (c *ControlManager) Requests() []ControlRequest {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]ControlRequest, 0, len(c.requests))
	for _, r := range c.requests {
		out = append(out, *r)
	}
	return out
}

func (c *ControlManager) HasActiveGrant(clientID string) bool {
	if clientID == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	g := c.activeGrant
	if c.mode != ModeExternal || c.inputLocked || g == nil || g.Revoked || g.ControllerID != clientID || g.ControlEpoch != c.controlEpoch {
		return false
	}
	if g.ExpiresAtMS > 0 && c.timeMSFn() > g.ExpiresAtMS {
		return false
	}
	return true
}

func (c *ControlManager) PairClient(clientID string, role PairingRole, label string) PeerInfo {
	if role == RolePreferredPC {
		return c.SetPreferredPC(clientID, []DisplayRole{DisplayVirtualSecondary}, "", "", nil, label)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.preferredPCID != nil && *c.preferredPCID == clientID {
		c.clearPreferredLocked()
	}
	info := PeerInfo{ClientID: clientID, Role: role, Label: label}
	c.peers[clientID] = info
	return info
}

func (c *ControlManager) SetPreferredPC(pcID string, roles []DisplayRole, allowedTargetID, allowedScreenID string, allowedConnGen *int, label string) PeerInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	var prevID string
	if c.preferredPCID != nil {
		prevID = *c.preferredPCID
	}
	hadPrev := (prevID != "" && prevID != pcID) || (c.activeGrant != nil && !c.activeGrant.Revoked)
	if prevID != "" && prevID != pcID {
		old := c.peers[prevID]
		c.peers[prevID] = PeerInfo{ClientID: prevID, Role: RolePairedStatusOnly, Label: old.Label}
	}
	c.revokeActiveGrantLocked(true)
	if hadPrev {
		c.controlEpoch++
	}
	cp := pcID
	c.preferredPCID = &cp
	if len(roles) == 0 {
		roles = []DisplayRole{DisplayVirtualSecondary}
	}
	c.allowedRoles = append([]DisplayRole{}, roles...)
	c.allowedTargetID = allowedTargetID
	c.allowedScreenID = allowedScreenID
	c.allowedConnGen = allowedConnGen
	info := PeerInfo{ClientID: pcID, Role: RolePreferredPC, Label: label}
	c.peers[pcID] = info
	return info
}

func (c *ControlManager) ClearPreferredPC() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearPreferredLocked()
}

func (c *ControlManager) clearPreferredLocked() {
	if c.preferredPCID != nil {
		oldID := *c.preferredPCID
		old := c.peers[oldID]
		c.peers[oldID] = PeerInfo{ClientID: oldID, Role: RolePairedStatusOnly, Label: old.Label}
		c.preferredPCID = nil
	}
	c.allowedTargetID = ""
	c.allowedScreenID = ""
	c.allowedConnGen = nil
	c.revokeActiveGrantLocked(true)
	c.controlEpoch++
}

func (c *ControlManager) HandoffMode(target ControllerMode, actor string) (map[string]any, error) {
	if actor != "user" {
		return nil, NewDomainError(ErrScopeDenied, "controller handoff requires explicit user action")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revokeActiveGrantLocked(true)
	c.mode = target
	c.inputLocked = false
	c.controlEpoch++
	return map[string]any{
		"mode":           string(c.mode),
		"control_epoch":  c.controlEpoch,
		"grant_revision": c.grantRevision,
	}, nil
}

func (c *ControlManager) GetStatus(clientID string, online, busy bool) (map[string]bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.peers[clientID]
	if !ok || p.Role == RoleUnpaired {
		return nil, NewDomainError(ErrCoordinatorAuthRequired, "client is not paired")
	}
	estop := c.estopCheck != nil && c.estopCheck()
	return map[string]bool{"online": online, "busy": busy, "estop": estop}, nil
}

func (c *ControlManager) GetPreviewFrame(clientID string, frame ScreenFrameMeta) (ScreenFrameMeta, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.peers[clientID]
	if !ok || p.Role == RoleUnpaired {
		return ScreenFrameMeta{}, NewDomainError(ErrCoordinatorAuthRequired, "client is not paired")
	}
	if p.Role != RolePreferredPC || c.preferredPCID == nil || *c.preferredPCID != clientID {
		return ScreenFrameMeta{}, NewDomainError(ErrScopeDenied, "status-only peer cannot read frames")
	}
	allowedRoles := make(map[DisplayRole]bool)
	for _, r := range c.allowedRoles {
		allowedRoles[r] = true
	}
	allowedTarget := c.allowedTargetID
	allowedScreen := c.allowedScreenID
	allowedGen := c.allowedConnGen

	if g := c.activeGrant; g != nil && !g.Revoked && g.ControllerID == clientID {
		for _, r := range g.AllowedDisplayRoles {
			allowedRoles[r] = true
		}
		if g.AllowedTargetID != "" {
			allowedTarget = g.AllowedTargetID
		}
		if g.AllowedScreenID != "" {
			allowedScreen = g.AllowedScreenID
		}
		if g.AllowedConnectionGeneration != nil {
			allowedGen = g.AllowedConnectionGeneration
		}
	}

	if !allowedRoles[frame.DisplayRole] {
		return ScreenFrameMeta{}, NewDomainError(ErrScopeDenied, fmt.Sprintf("display role %s not authorized for preview", frame.DisplayRole))
	}
	if allowedTarget != "" && frame.TargetID != allowedTarget {
		return ScreenFrameMeta{}, NewDomainError(ErrScopeDenied, "target_id not authorized for preview")
	}
	if allowedScreen != "" && frame.ScreenID != allowedScreen {
		return ScreenFrameMeta{}, NewDomainError(ErrScopeDenied, "screen_id not authorized for preview")
	}
	if allowedGen != nil && frame.ConnectionGeneration != *allowedGen {
		return ScreenFrameMeta{}, NewDomainError(ErrScopeDenied, "connection_generation not authorized for preview")
	}
	return frame, nil
}

func (c *ControlManager) RequestControl(clientID, reqID, targetID string, role DisplayRole, purpose string, ttlSec float64, runID string, accRev int, screenID string, connGen *int) (int, ControlRequest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	nowMS := c.timeMSFn()
	c.expirePendingLocked(nowMS)
	p, ok := c.peers[clientID]
	if !ok || p.Role == RoleUnpaired {
		return 0, ControlRequest{}, NewDomainError(ErrCoordinatorAuthRequired, "client is not paired")
	}
	if p.Role != RolePreferredPC || c.preferredPCID == nil || *c.preferredPCID != clientID {
		return 0, ControlRequest{}, NewDomainError(ErrScopeDenied, "only preferred_pc may request control")
	}
	if existing, ok := c.requests[reqID]; ok {
		if existing.ClientID != clientID {
			return 0, ControlRequest{}, NewDomainError(ErrScopeDenied, "request_id belongs to another client")
		}
		return http.StatusAccepted, *existing, nil
	}
	if c.activeGrant != nil && !c.activeGrant.Revoked && c.activeGrant.ControllerID != clientID {
		return 0, ControlRequest{}, NewDomainError(ErrControlBusy, "another controller holds an active grant")
	}
	if runID == "" {
		runID = "run_" + randHex(4)
	}
	req := &ControlRequest{
		RequestID:            reqID,
		ClientID:             clientID,
		TargetID:             targetID,
		DisplayRole:          role,
		Purpose:              purpose,
		TTLSec:               ttlSec,
		RunID:                runID,
		AccountRevision:      accRev,
		Status:               "pending",
		CreatedAtMS:          nowMS,
		ScreenID:             screenID,
		ConnectionGeneration: connGen,
	}
	c.requests[reqID] = req
	return http.StatusAccepted, *req, nil
}

func (c *ControlManager) ApproveControlRequest(reqID, approvedBy string, cloudExport bool) (ControlGrant, error) {
	if approvedBy != "user" {
		return ControlGrant{}, NewDomainError(ErrScopeDenied, "control requests require explicit user approval")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	nowMS := c.timeMSFn()
	c.expirePendingLocked(nowMS)
	req, ok := c.requests[reqID]
	if !ok {
		return ControlGrant{}, NewDomainError(ErrStaleGrant, "unknown control request: "+reqID)
	}
	if req.Status != "pending" {
		return ControlGrant{}, NewDomainError(ErrStaleGrant, "control request is "+req.Status)
	}
	if c.preferredPCID == nil || req.ClientID != *c.preferredPCID {
		return ControlGrant{}, NewDomainError(ErrStaleGrant, "preferred_pc changed before approval")
	}
	c.revokeActiveGrantLocked(false)
	c.grantRevision++
	c.controlEpoch++
	c.mode = ModeExternal
	c.inputLocked = false

	allowedScreen := req.ScreenID
	if allowedScreen == "" {
		allowedScreen = c.allowedScreenID
	}
	allowedGen := req.ConnectionGeneration
	if allowedGen == nil {
		allowedGen = c.allowedConnGen
	}
	grant := ControlGrant{
		ControllerID:                req.ClientID,
		GrantRevision:               c.grantRevision,
		RunID:                       req.RunID,
		AccountRevision:             req.AccountRevision,
		TargetID:                    req.TargetID,
		ControlEpoch:                c.controlEpoch,
		ControllerMode:              ModeExternal,
		PairingRole:                 RolePreferredPC,
		AllowedDisplayRoles:         []DisplayRole{req.DisplayRole},
		CloudExportAllowed:          cloudExport,
		ExpiresAtMS:                 nowMS + int64(req.TTLSec*1000),
		AllowedTargetID:             c.allowedTargetID,
		AllowedScreenID:             allowedScreen,
		AllowedConnectionGeneration: allowedGen,
	}
	c.activeGrant = &grant
	req.Status = "approved"
	rev := grant.GrantRevision
	req.GrantRevision = &rev
	return grant, nil
}

func (c *ControlManager) RejectControlRequest(reqID string) (ControlRequest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	req, ok := c.requests[reqID]
	if !ok {
		return ControlRequest{}, NewDomainError(ErrStaleGrant, "unknown control request: "+reqID)
	}
	req.Status = "rejected"
	return *req, nil
}

func (c *ControlManager) HasBlockingControlActivity() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	nowMS := c.timeMSFn()
	c.expirePendingLocked(nowMS)
	g := c.activeGrant
	grantActive := g != nil && !g.Revoked && (g.ExpiresAtMS <= 0 || nowMS < g.ExpiresAtMS)
	if c.mode == ModeExternal || grantActive {
		rid := "external_control"
		if g != nil {
			rid = g.RunID
		}
		return map[string]any{"active": true, "run_id": rid, "state": string(RunExecuting), "can_cancel": true, "reason": "external_control_active"}
	}
	if c.inputLocked {
		return map[string]any{"active": true, "run_id": "external_control_locked", "state": string(RunCancelling), "can_cancel": true, "reason": "input_locked_pending_recovery"}
	}
	for _, req := range c.requests {
		if req.Status == "pending" {
			return map[string]any{"active": true, "pending": true, "request_id": req.RequestID, "run_id": req.RunID, "state": string(RunAwaitingApproval), "can_cancel": true, "reason": "pending_control_request"}
		}
	}
	return nil
}

func (c *ControlManager) ExecuteAction(actionID string, grant ControlGrant, frame ScreenFrameMeta, stageID, callID, action, paramsDigest string, viewportRev *int, actionRunner func() error) (ActionReceipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rec, ok := c.receipts[actionID]; ok {
		return rec, nil
	}
	if c.estopCheck != nil && c.estopCheck() {
		return ActionReceipt{}, NewDomainError(ErrEStopLocked, "E-Stop is active")
	}
	if c.inputLocked {
		return ActionReceipt{}, NewDomainError(ErrStaleGrant, "inputs locked pending user recovery")
	}
	if c.activeGrant == nil || c.activeGrant.Revoked || grant.Revoked {
		return ActionReceipt{}, NewDomainError(ErrStaleGrant, "control grant revoked or missing")
	}
	if grant.ControllerID != c.activeGrant.ControllerID || grant.GrantRevision != c.activeGrant.GrantRevision || grant.ControlEpoch != c.controlEpoch || grant.RunID != c.activeGrant.RunID {
		return ActionReceipt{}, NewDomainError(ErrStaleGrant, "control grant mismatch")
	}
	nowMS := c.timeMSFn()
	if grant.ExpiresAtMS > 0 && nowMS > grant.ExpiresAtMS {
		return ActionReceipt{}, NewDomainError(ErrStaleGrant, "control grant expired")
	}
	if !frame.ReconstructedComplete {
		return ActionReceipt{}, NewDomainError(ErrStaleFrame, "incomplete frame cannot drive HID action")
	}
	if frame.TargetID != grant.TargetID {
		return ActionReceipt{}, NewDomainError(ErrStaleFrame, "frame target_id mismatch")
	}
	if grant.AllowedScreenID != "" && frame.ScreenID != grant.AllowedScreenID {
		return ActionReceipt{}, NewDomainError(ErrScopeDenied, "frame screen_id not authorized")
	}
	if grant.AllowedConnectionGeneration != nil && frame.ConnectionGeneration != *grant.AllowedConnectionGeneration {
		return ActionReceipt{}, NewDomainError(ErrStaleFrame, "frame connection_generation mismatch")
	}
	if viewportRev != nil && frame.ViewportRevision != *viewportRev {
		return ActionReceipt{}, NewDomainError(ErrStaleFrame, "viewport_revision mismatch")
	}
	if lastMS, ok := c.lastVerifiedMS[frame.TargetID]; ok && frame.CapturedAtMS <= lastMS {
		return ActionReceipt{}, NewDomainError(ErrStaleFrame, "fresh frame required after prior action")
	}

	if actionRunner != nil {
		if err := actionRunner(); err != nil {
			return ActionReceipt{}, err
		}
	}
	issuedMS := c.timeMSFn()
	if frame.CapturedAtMS > issuedMS {
		c.lastVerifiedMS[frame.TargetID] = frame.CapturedAtMS
	} else {
		c.lastVerifiedMS[frame.TargetID] = issuedMS
	}
	rec := ActionReceipt{
		ActionID:      actionID,
		RunID:         grant.RunID,
		StageID:       stageID,
		CallID:        callID,
		ControllerID:  grant.ControllerID,
		GrantRevision: grant.GrantRevision,
		ControlEpoch:  grant.ControlEpoch,
		FrameID:       frame.FrameID,
		TargetID:      grant.TargetID,
		DisplayRole:   frame.DisplayRole,
		Action:        action,
		ParamsDigest:  paramsDigest,
		Status:        "executed",
		IssuedAtMS:    issuedMS,
	}
	c.receipts[actionID] = rec
	return rec, nil
}

func (c *ControlManager) expirePendingLocked(nowMS int64) {
	for _, req := range c.requests {
		if req.Status == "pending" && req.CreatedAtMS > 0 && req.TTLSec > 0 {
			if nowMS >= req.CreatedAtMS+int64(req.TTLSec*1000) {
				req.Status = "expired"
			}
		}
	}
}

func (c *ControlManager) revokeActiveGrantLocked(invalidateRequests bool) {
	if c.activeGrant != nil && !c.activeGrant.Revoked {
		c.activeGrant.Revoked = true
	}
	if invalidateRequests {
		for _, req := range c.requests {
			if req.Status == "pending" {
				req.Status = "invalidated"
			}
		}
	}
	if c.onReleaseKeys != nil {
		c.onReleaseKeys()
	}
	if c.onInvalidateFrames != nil {
		c.onInvalidateFrames()
	}
	if c.onInvalidateApprovals != nil {
		c.onInvalidateApprovals()
	}
}
