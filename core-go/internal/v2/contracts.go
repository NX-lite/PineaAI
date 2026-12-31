package v2

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
)

type ErrorCode string

const (
	ErrAccountBusy               ErrorCode = "account_busy"
	ErrSessionBusy               ErrorCode = "session_busy"
	ErrControlBusy               ErrorCode = "control_busy"
	ErrStaleGrant                ErrorCode = "stale_grant"
	ErrStaleFrame                ErrorCode = "stale_frame"
	ErrCoordinatorBindingChanged ErrorCode = "coordinator_binding_changed"
	ErrBackendIncompatible       ErrorCode = "backend_incompatible"
	ErrApprovalNotVerified       ErrorCode = "approval_not_verified"
	ErrCoordinatorUnbound        ErrorCode = "coordinator_unbound"
	ErrEStopLocked               ErrorCode = "estop_locked"
	ErrQueueFull                 ErrorCode = "queue_full"
	ErrScopeDenied               ErrorCode = "scope_denied"
	ErrCoordinatorAuthRequired   ErrorCode = "coordinator_auth_required"
)

var APIErrorHTTPStatus = map[ErrorCode]int{
	ErrAccountBusy:               http.StatusConflict,
	ErrSessionBusy:               http.StatusConflict,
	ErrControlBusy:               http.StatusConflict,
	ErrStaleGrant:                http.StatusConflict,
	ErrStaleFrame:                http.StatusConflict,
	ErrCoordinatorBindingChanged: http.StatusConflict,
	ErrBackendIncompatible:       http.StatusUnprocessableEntity,
	ErrApprovalNotVerified:       http.StatusUnprocessableEntity,
	ErrCoordinatorUnbound:        http.StatusUnprocessableEntity,
	ErrEStopLocked:               http.StatusLocked,
	ErrQueueFull:                 http.StatusTooManyRequests,
	ErrScopeDenied:               http.StatusForbidden,
	ErrCoordinatorAuthRequired:   http.StatusUnauthorized,
}

// DomainError carries a structured V2 error code and HTTP status.
type DomainError struct {
	Code       string
	HTTPStatus int
	Message    string
	Payload    map[string]any
}

func (e *DomainError) Error() string { return e.Message }

func NewDomainError(code ErrorCode, msg string) *DomainError {
	status, ok := APIErrorHTTPStatus[code]
	if !ok {
		status = http.StatusBadRequest
	}
	return &DomainError{Code: string(code), HTTPStatus: status, Message: msg}
}

func NewHTTPError(status int, code, msg string) *DomainError {
	return &DomainError{Code: code, HTTPStatus: status, Message: msg}
}

type RunState string

const (
	RunPreparing               RunState = "preparing"
	RunQueued                  RunState = "queued"
	RunDeciding                RunState = "deciding"
	RunHandover                RunState = "handover"
	RunExecuting               RunState = "executing"
	RunScreenSwitchVerifying   RunState = "screen_switch_verifying"
	RunAwaitingApproval        RunState = "awaiting_approval"
	RunReturning               RunState = "returning"
	RunAwaitingSummary         RunState = "awaiting_summary"
	RunSummarizing             RunState = "summarizing"
	RunVerifyingNextDelegation RunState = "verifying_next_delegation"
	RunCancelling              RunState = "cancelling"
	RunResultPendingCheck      RunState = "result_pending_check"
	RunCompleted               RunState = "completed"
	RunFailed                  RunState = "failed"
	RunCancelled               RunState = "cancelled"
	RunAborted                 RunState = "aborted"
)

func (s RunState) IsTerminal() bool {
	switch s {
	case RunCompleted, RunFailed, RunCancelled, RunAborted:
		return true
	default:
		return false
	}
}

func (s RunState) BlocksAccountSwitch() bool {
	return s != "" && !s.IsTerminal()
}

type ApprovalStatus string

const (
	ApprovalUnverified ApprovalStatus = "unverified"
	ApprovalPassed     ApprovalStatus = "passed"
	ApprovalFailed     ApprovalStatus = "failed"
	ApprovalStale      ApprovalStatus = "stale"
)

type PairingRole string

const (
	RoleUnpaired         PairingRole = "unpaired"
	RolePairedStatusOnly PairingRole = "paired_status_only"
	RolePreferredPC      PairingRole = "preferred_pc"
)

type ControllerMode string

const (
	ModeLocal    ControllerMode = "local"
	ModeExternal ControllerMode = "external"
)

type DisplayRole string

const (
	DisplayVirtualSecondary   DisplayRole = "virtual_secondary"
	DisplayPrimaryIndependent DisplayRole = "primary_independent"
	DisplayPrimaryMirror      DisplayRole = "primary_mirror"
)

type TargetPlatform string

const (
	PlatformWindows TargetPlatform = "windows"
	PlatformMacOS   TargetPlatform = "macos"
	PlatformLinux   TargetPlatform = "linux"
	PlatformAndroid TargetPlatform = "android"
)

type ScreenFrameMeta struct {
	FrameID               string      `json:"frame_id"`
	Source                string      `json:"source"`
	DisplayRole           DisplayRole `json:"display_role"`
	TargetID              string      `json:"target_id"`
	ScreenID              string      `json:"screen_id"`
	ConnectionGeneration  int         `json:"connection_generation"`
	LayoutRevision        int         `json:"layout_revision"`
	ViewportRevision      int         `json:"viewport_revision"`
	CalibrationRevision   int         `json:"calibration_revision"`
	CaptureSeq            int         `json:"capture_seq"`
	CapturedAtMS          int64       `json:"captured_at_ms"`
	Width                 int         `json:"width"`
	Height                int         `json:"height"`
	PixelFormat           string      `json:"pixel_format"`
	ReconstructedComplete bool        `json:"reconstructed_complete"`
}

type ControlGrant struct {
	ControllerID                string         `json:"controller_id"`
	GrantRevision               int            `json:"grant_revision"`
	RunID                       string         `json:"run_id"`
	AccountRevision             int            `json:"account_revision"`
	TargetID                    string         `json:"target_id"`
	ControlEpoch                int            `json:"control_epoch"`
	ControllerMode              ControllerMode `json:"controller_mode"`
	PairingRole                 PairingRole    `json:"pairing_role"`
	AllowedDisplayRoles         []DisplayRole  `json:"allowed_display_roles"`
	CloudExportAllowed          bool           `json:"cloud_export_allowed"`
	ExpiresAtMS                 int64          `json:"expires_at_ms"`
	Revoked                     bool           `json:"revoked"`
	AllowedTargetID             string         `json:"allowed_target_id"`
	AllowedScreenID             string         `json:"allowed_screen_id"`
	AllowedConnectionGeneration *int           `json:"allowed_connection_generation"`
}

type ActionReceipt struct {
	ActionID        string      `json:"action_id"`
	RunID           string      `json:"run_id"`
	StageID         string      `json:"stage_id"`
	CallID          string      `json:"call_id"`
	ControllerID    string      `json:"controller_id"`
	GrantRevision   int         `json:"grant_revision"`
	ControlEpoch    int         `json:"control_epoch"`
	FrameID         string      `json:"frame_id"`
	TargetID        string      `json:"target_id"`
	DisplayRole     DisplayRole `json:"display_role"`
	Action          string      `json:"action"`
	ParamsDigest    string      `json:"params_digest"`
	Status          string      `json:"status"`
	IssuedAtMS      int64       `json:"issued_at_ms"`
	VerifiedFrameID string      `json:"verified_frame_id,omitempty"`
	ErrorCode       string      `json:"error_code,omitempty"`
}

type ApprovalRecord struct {
	PermissionID         string      `json:"permission_id"`
	CallID               string      `json:"call_id"`
	RunID                string      `json:"run_id"`
	StageID              string      `json:"stage_id"`
	SessionID            string      `json:"session_id"`
	AccountID            string      `json:"account_id"`
	AccountRevision      int         `json:"account_revision"`
	Backend              string      `json:"backend"`
	ServiceInstanceID    string      `json:"service_instance_id"`
	ToolName             string      `json:"tool_name"`
	ActionScope          string      `json:"action_scope"`
	ParamsDigest         string      `json:"params_digest"`
	ConfigRevision       int         `json:"config_revision"`
	ExpiresAtMS          int64       `json:"expires_at_ms"`
	ScreenID             string      `json:"screen_id"`
	DisplayRole          DisplayRole `json:"display_role,omitempty"`
	VideoSource          string      `json:"video_source"`
	ConnectionGeneration int         `json:"connection_generation"`
	LayoutRevision       int         `json:"layout_revision"`
	CalibrationRevision  int         `json:"calibration_revision"`
	Decision             string      `json:"decision"`
	DecisionScope        string      `json:"decision_scope"`
	Label                string      `json:"label"`
	Summary              string      `json:"summary"`
	CommandPreview       string      `json:"command_preview"`
	Cwd                  string      `json:"cwd"`
	RiskLevel            string      `json:"risk_level"`
	ArgsJSON             string      `json:"args_json"`
}

type MemoryBudgetConfig struct {
	ReserveFloorMiB            int
	EmergencyMiB               int
	RecoveryMiB                int
	RecoveryHoldSec            int
	MaxRunningUserTasks        int
	MaxQueuedUserTasks         int
	QueueTTLSec                int
	MaxHeavySlots              int
	MaxUserImagesPerTurn       int
	MaxUserImageBytes          int
	MaxUserImagesTotalBytes    int
	ToolScreenshotReserveBytes int
	SSEReplayMaxEvents         int
	SSEReplayMaxBytes          int
	SSESubMaxEvents            int
	SSESubMaxBytes             int
}

func DefaultMemoryBudget() MemoryBudgetConfig {
	return MemoryBudgetConfig{
		ReserveFloorMiB:            64,
		EmergencyMiB:               48,
		RecoveryMiB:                80,
		RecoveryHoldSec:            10,
		MaxRunningUserTasks:        2,
		MaxQueuedUserTasks:         2,
		QueueTTLSec:                120,
		MaxHeavySlots:              1,
		MaxUserImagesPerTurn:       4,
		MaxUserImageBytes:          1048576,
		MaxUserImagesTotalBytes:    2097152,
		ToolScreenshotReserveBytes: 1048576,
		SSEReplayMaxEvents:         256,
		SSEReplayMaxBytes:          524288,
		SSESubMaxEvents:            256,
		SSESubMaxBytes:             262144,
	}
}

func (b MemoryBudgetConfig) CanAdmit(availableMiB, reservedMiB, demandMiB int) bool {
	return (availableMiB - reservedMiB - demandMiB) >= b.ReserveFloorMiB
}

func (b MemoryBudgetConfig) PressureLevel(availableMiB int) string {
	if availableMiB < b.EmergencyMiB {
		return "emergency"
	}
	if availableMiB < b.ReserveFloorMiB {
		return "tight"
	}
	return "normal"
}

const InternalDelegationTool = "delegate_task"

var DeviceMCPTools = []string{
	"capture_screen",
	"hid_action",
	"speak",
	"estop",
	"get_status",
	"hid_release",
	"wait",
	"switch_video_source",
	"switch_hid_backend",
	"set_hid_viewport",
	"voice_interrupt",
}

var DeviceMCPToolSet = func() map[string]bool {
	m := make(map[string]bool, len(DeviceMCPTools))
	for _, t := range DeviceMCPTools {
		m[t] = true
	}
	return m
}()

var DeviceMCPStatusOnlyTools = map[string]bool{
	"get_status": true,
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func atomicWriteBytes(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%s.tmp", path, randHex(4))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = f.Chmod(mode)
	_ = f.Sync()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func atomicWriteJSON(path string, v any, mode os.FileMode) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteBytes(path, raw, mode)
}
