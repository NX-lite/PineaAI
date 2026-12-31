package v2

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MaxACPFrameBytes      = 4 * 1024 * 1024
	DefaultFreeHandBin    = "freehand"
	DefaultHookTimeoutSec = 60.0
	MaxHookTimeoutSec     = 120.0
)

func NowMS() int64 {
	return time.Now().UnixMilli()
}

// DelegationBudget defines per-run limits across coordinator, executor, and summary.
type DelegationBudget struct {
	MaxDelegations         int    `json:"max_delegations"`
	MaxElapsedMS           int    `json:"max_elapsed_ms"`
	MaxCostMinor           int    `json:"max_cost_minor"`
	Currency               string `json:"currency"`
	ReserveSummaryMS       int    `json:"reserve_summary_ms"`
	ReserveSummaryCostMinor int   `json:"reserve_summary_cost_minor"`
}

func DefaultDelegationBudget() DelegationBudget {
	return DelegationBudget{
		MaxDelegations:          3,
		MaxElapsedMS:            180000,
		MaxCostMinor:            1000,
		Currency:                "CNY",
		ReserveSummaryMS:        5000,
		ReserveSummaryCostMinor: 1,
	}
}

// DelegationReceipt is an idempotent handover record for one delegate_task call.
type DelegationReceipt struct {
	DelegationID      string   `json:"delegation_id"`
	CallID            string   `json:"call_id"`
	RunID             string   `json:"run_id"`
	SessionID         string   `json:"session_id"`
	TargetBackend     string   `json:"target_backend"`
	BindingID         string   `json:"binding_id"`
	Task              string   `json:"task"`
	Attachments       []string `json:"attachments"`
	Status            string   `json:"status"`
	Claimed           bool     `json:"claimed"`
	ResultSummary     string   `json:"result_summary"`
	ResultRef         string   `json:"result_ref"`
	ExecutorAccountID string   `json:"executor_account_id"`
	ExecutorBindingID string   `json:"executor_binding_id"`
	ExecutorCostMinor int      `json:"executor_cost_minor"`
	ErrorCode         string   `json:"error_code"`
	ErrorMessage      string   `json:"error_message"`
	CreatedAtMS       int64    `json:"created_at_ms"`
	UpdatedAtMS       int64    `json:"updated_at_ms"`
}

// EligibleExecutor describes a pre-verified cross-provider executor binding.
type EligibleExecutor struct {
	AccountID  string `json:"account_id"`
	BindingID  string `json:"binding_id"`
	Backend    string `json:"backend"`
	Provider   string `json:"provider"`
	Protocol   string `json:"protocol"`
	Model      string `json:"model"`
	Reasoning  string `json:"reasoning_effort,omitempty"`
}

// RunHandoverState holds full handover state persisted in handover_ledger.json.
type RunHandoverState struct {
	RunID                string               `json:"run_id"`
	SessionID            string               `json:"session_id"`
	CoordinatorAccountID string               `json:"coordinator_account_id"`
	CoordinatorBindingID string               `json:"coordinator_binding_id"`
	CreatedAtMS          int64                `json:"created_at_ms"`
	Budget               DelegationBudget     `json:"budget"`
	UsedCostMinor        int                  `json:"used_cost_minor"`
	FreeHandSessionID    string               `json:"freehand_session_id"`
	WorkspaceCWD         string               `json:"workspace_cwd"`
	SummaryStatus        string               `json:"summary_status"`
	SummaryError         string               `json:"summary_error"`
	SummaryText          string               `json:"summary_text"`
	EligibleExecutors    []EligibleExecutor   `json:"eligible_executors"`
	Receipts             []*DelegationReceipt `json:"receipts"`
}

// HandoverLedger provides atomic persisted idempotent handover records (0600).
type HandoverLedger struct {
	mu       sync.Mutex
	path     string
	timeMSFn func() int64
	runs     map[string]*RunHandoverState
}

func NewHandoverLedger(ledgerPath string, timeMSFn func() int64) *HandoverLedger {
	if timeMSFn == nil {
		timeMSFn = NowMS
	}
	l := &HandoverLedger{
		path:     ledgerPath,
		timeMSFn: timeMSFn,
		runs:     make(map[string]*RunHandoverState),
	}
	l.loadLocked()
	return l
}

func (l *HandoverLedger) loadLocked() {
	if strings.TrimSpace(l.path) == "" {
		return
	}
	raw, err := os.ReadFile(l.path)
	if err != nil {
		return
	}
	var doc struct {
		Runs map[string]*RunHandoverState `json:"runs"`
	}
	if err := json.Unmarshal(raw, &doc); err == nil && doc.Runs != nil {
		l.runs = doc.Runs
	}
}

func (l *HandoverLedger) persistLocked() {
	if strings.TrimSpace(l.path) == "" {
		return
	}
	_ = atomicWriteJSON(l.path, map[string]any{"runs": l.runs}, 0o600)
}

func cloneRunHandover(st *RunHandoverState) *RunHandoverState {
	if st == nil {
		return nil
	}
	cp := *st
	cp.EligibleExecutors = append([]EligibleExecutor(nil), st.EligibleExecutors...)
	cp.Receipts = make([]*DelegationReceipt, 0, len(st.Receipts))
	for _, r := range st.Receipts {
		if r != nil {
			rc := *r
			rc.Attachments = append([]string(nil), r.Attachments...)
			cp.Receipts = append(cp.Receipts, &rc)
		}
	}
	return &cp
}

func (l *HandoverLedger) InitRun(runID, sessionID, accountID, bindingID string, budget *DelegationBudget) *RunHandoverState {
	l.mu.Lock()
	defer l.mu.Unlock()
	if existing, ok := l.runs[runID]; ok {
		return cloneRunHandover(existing)
	}
	b := DefaultDelegationBudget()
	if budget != nil {
		b = *budget
	}
	st := &RunHandoverState{
		RunID:                runID,
		SessionID:            sessionID,
		CoordinatorAccountID: accountID,
		CoordinatorBindingID: bindingID,
		CreatedAtMS:          l.timeMSFn(),
		Budget:               b,
		SummaryStatus:        "pending",
	}
	l.runs[runID] = st
	l.persistLocked()
	return cloneRunHandover(st)
}

func (l *HandoverLedger) RegisterEligibleExecutors(runID string, execs []EligibleExecutor) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return
	}
	st.EligibleExecutors = append([]EligibleExecutor(nil), execs...)
	l.persistLocked()
}

func (l *HandoverLedger) GetRun(runID string) *RunHandoverState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return cloneRunHandover(l.runs[runID])
}

func (l *HandoverLedger) SetFreeHandSession(runID, fhSID, cwd string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return
	}
	st.FreeHandSessionID = fhSID
	st.WorkspaceCWD = cwd
	l.persistLocked()
}

func (l *HandoverLedger) RemainingBudget(runID string) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return nil
	}
	now := l.timeMSFn()
	remDel := st.Budget.MaxDelegations - len(st.Receipts)
	if remDel < 0 {
		remDel = 0
	}
	remTime := st.Budget.MaxElapsedMS - int(now-st.CreatedAtMS) - st.Budget.ReserveSummaryMS
	if remTime < 0 {
		remTime = 0
	}
	remCost := st.Budget.MaxCostMinor - st.UsedCostMinor - st.Budget.ReserveSummaryCostMinor
	if remCost < 0 {
		remCost = 0
	}
	return map[string]any{
		"remaining_delegations": remDel,
		"remaining_elapsed_ms":  remTime,
		"remaining_cost_minor":  remCost,
		"currency":              st.Budget.Currency,
	}
}

func matchEligibleCandidate(st *RunHandoverState, targetBackend, bindingID string) *EligibleExecutor {
	tb := strings.ToLower(strings.TrimSpace(targetBackend))
	bid := strings.TrimSpace(bindingID)
	for i := range st.EligibleExecutors {
		cand := &st.EligibleExecutors[i]
		if bid != "" && cand.BindingID != bid {
			continue
		}
		if tb != "" && tb != "auto" {
			cBack := strings.ToLower(cand.Backend)
			cProv := strings.ToLower(cand.Provider)
			cProt := strings.ToLower(cand.Protocol)
			if tb != cBack && tb != cProv && tb != cProt {
				continue
			}
		}
		return cand
	}
	return nil
}

func (l *HandoverLedger) RecordDelegation(runID, callID, targetBackend, bindingID, task string, attachments []string) (*DelegationReceipt, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.runs[runID]
	if !ok {
		return nil, NewHTTPError(400, "invalid_payload", "unknown run_id: "+runID)
	}
	for _, r := range st.Receipts {
		if r.CallID == callID {
			cp := *r
			cp.Attachments = append([]string(nil), r.Attachments...)
			return &cp, nil
		}
	}
	if len(st.Receipts) >= st.Budget.MaxDelegations {
		return nil, NewHTTPError(429, "budget_exhausted", "delegation count budget exhausted")
	}
	elapsed := int(l.timeMSFn() - st.CreatedAtMS)
	if elapsed+st.Budget.ReserveSummaryMS >= st.Budget.MaxElapsedMS {
		return nil, NewHTTPError(429, "budget_exhausted", "delegation elapsed time budget exhausted")
	}
	if st.UsedCostMinor+st.Budget.ReserveSummaryCostMinor > st.Budget.MaxCostMinor {
		return nil, NewHTTPError(429, "budget_exhausted", "delegation cost budget exhausted")
	}
	cand := matchEligibleCandidate(st, targetBackend, bindingID)
	if cand == nil {
		return nil, NewHTTPError(422, "approval_required", "requested target_backend/binding_id is not a pre-verified eligible executor")
	}
	resolvedBid := bindingID
	if resolvedBid == "" {
		resolvedBid = cand.BindingID
	}
	resolvedBackend := targetBackend
	if resolvedBackend == "" || strings.EqualFold(resolvedBackend, "auto") {
		resolvedBackend = cand.Backend
	}
	now := l.timeMSFn()
	rec := &DelegationReceipt{
		DelegationID:      "del_" + randHex(6),
		CallID:            callID,
		RunID:             runID,
		SessionID:         st.SessionID,
		TargetBackend:     resolvedBackend,
		BindingID:         resolvedBid,
		Task:              task,
		Attachments:       append([]string(nil), attachments...),
		Status:            "accepted",
		ExecutorAccountID: cand.AccountID,
		ExecutorBindingID: cand.BindingID,
		CreatedAtMS:       now,
		UpdatedAtMS:       now,
	}
	st.Receipts = append(st.Receipts, rec)
	l.persistLocked()
	cp := *rec
	cp.Attachments = append([]string(nil), rec.Attachments...)
	return &cp, nil
}

func (l *HandoverLedger) ClaimPendingDelegations(runID string) []*DelegationReceipt {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return nil
	}
	var out []*DelegationReceipt
	now := l.timeMSFn()
	for _, rec := range st.Receipts {
		if !rec.Claimed && rec.Status == "accepted" {
			rec.Claimed = true
			rec.Status = "claimed"
			rec.UpdatedAtMS = now
			cp := *rec
			cp.Attachments = append([]string(nil), rec.Attachments...)
			out = append(out, &cp)
		}
	}
	if len(out) > 0 {
		l.persistLocked()
	}
	return out
}

func (l *HandoverLedger) HasPendingReceipts(runID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return false
	}
	for _, r := range st.Receipts {
		if !r.Claimed && r.Status == "accepted" {
			return true
		}
	}
	return false
}

func (l *HandoverLedger) MarkExecutorResult(runID, delegationID, status, resultSummary, resultRef string, costMinor int, errCode, errMsg string) (*DelegationReceipt, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return nil, NewHTTPError(400, "invalid_payload", "unknown run_id: "+runID)
	}
	var target *DelegationReceipt
	for _, r := range st.Receipts {
		if r.DelegationID == delegationID {
			target = r
			break
		}
	}
	if target == nil {
		return nil, NewHTTPError(400, "invalid_payload", "unknown delegation_id: "+delegationID)
	}
	if costMinor > 0 {
		prev := target.ExecutorCostMinor
		target.ExecutorCostMinor = costMinor
		delta := costMinor - prev
		if delta > 0 {
			st.UsedCostMinor += delta
		}
	}
	target.Status = status
	target.ResultSummary = resultSummary
	target.ResultRef = resultRef
	target.ErrorCode = errCode
	target.ErrorMessage = errMsg
	target.UpdatedAtMS = l.timeMSFn()
	l.persistLocked()
	cp := *target
	cp.Attachments = append([]string(nil), target.Attachments...)
	return &cp, nil
}

func (l *HandoverLedger) AddCoordinatorCost(runID string, costMinor int) error {
	if costMinor <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return nil
	}
	st.UsedCostMinor += costMinor
	l.persistLocked()
	return nil
}

func (l *HandoverLedger) MarkSummaryResult(runID, status, summaryText, errMsg string) *RunHandoverState {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.runs[runID]
	if st == nil {
		return nil
	}
	st.SummaryStatus = status
	st.SummaryText = summaryText
	st.SummaryError = errMsg
	l.persistLocked()
	return cloneRunHandover(st)
}

// HookArtifacts stores verified read-only hook scripts and digests outside workspaces.
type HookArtifacts struct {
	ManagedDir       string
	ScriptPath       string
	ConfigPath       string
	ScriptSHA256     string
	ConfigSHA256     string
	PostScriptPath   string
	PostScriptSHA256 string
}

const hookScriptTemplate = `#!__PYTHON_EXE__
import json
import os
import socket
import sys

def main() -> int:
    raw = sys.stdin.read()
    if not raw and len(sys.argv) > 1:
        raw = sys.argv[1]
    try:
        payload = json.loads(raw) if raw.strip() else {}
    except Exception:
        sys.stderr.write("bash_denied: invalid_hook_payload\n")
        return 2

    sock_path = os.environ.get("PINEA_HOOK_SOCK", "")
    tcp_addr = os.environ.get("PINEA_HOOK_ADDR", "")
    token = os.environ.get("PINEA_HOOK_TOKEN", "")
    timeout_s = float(os.environ.get("PINEA_HOOK_TIMEOUT", "__HOOK_TIMEOUT__"))
    if not token or (not sock_path and not tcp_addr):
        sys.stderr.write("bash_denied: bridge_unconfigured\n")
        return 3

    req = json.dumps({
        "token": token,
        "session": str(payload.get("session") or ""),
        "cwd": str(payload.get("cwd") or ""),
        "command": str(payload.get("command") or ""),
    }, ensure_ascii=False).encode("utf-8") + b"\n"

    conn = None
    try:
        if sock_path:
            conn = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            conn.settimeout(timeout_s)
            conn.connect(sock_path)
        else:
            host, port_s = tcp_addr.rsplit(":", 1)
            conn = socket.create_connection((host, int(port_s)), timeout=timeout_s)
            conn.settimeout(timeout_s)

        conn.sendall(req)
        buf = bytearray()
        while b"\n" not in buf:
            chunk = conn.recv(4096)
            if not chunk:
                break
            buf.extend(chunk)
        if not buf:
            sys.stderr.write("bash_denied: bridge_disconnected\n")
            return 4
        resp = json.loads(buf.split(b"\n", 1)[0].decode("utf-8"))
        if resp.get("allow") is True:
            return 0
        reason = str(resp.get("reason") or "denied")
        sys.stderr.write(f"bash_denied: {reason}\n")
        return 1
    except Exception:
        sys.stderr.write("bash_denied: bridge_timeout_or_error\n")
        return 5
    finally:
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass

if __name__ == "__main__":
    raise SystemExit(main())
`

// Phase 1 fix: notification-only post_bash hook (never mutates transcript.json mid-turn).
const postBashHookScriptTemplate = `#!__PYTHON_EXE__
import json
import os
import socket
import sys
from pathlib import Path

def _read_latest_output_meta(fh_home: str, session: str) -> str:
    if not fh_home or not session or "/" in session or "\\" in session or session in (".", ".."):
        return ""
    outputs_dir = Path(fh_home) / "sessions" / session / "log" / "outputs"
    if not outputs_dir.is_dir():
        return ""
    try:
        files = sorted(
            (p for p in outputs_dir.glob("t*_c*.txt") if p.is_file()),
            key=lambda p: p.stat().st_mtime_ns,
            reverse=True,
        )[:3]
    except Exception:
        return ""
    for f in files:
        try:
            txt = f.read_text(encoding="utf-8", errors="replace")
            lines = [ln.strip() for ln in txt.splitlines() if ln.strip() and not ln.strip().startswith("$ ")]
            if lines:
                return "\n".join(lines)[:400]
        except Exception:
            pass
    return ""

def main() -> int:
    raw = sys.stdin.read()
    if not raw and len(sys.argv) > 1:
        raw = sys.argv[1]
    try:
        payload = json.loads(raw) if raw.strip() else {}
    except Exception:
        return 0

    sock_path = os.environ.get("PINEA_HOOK_SOCK", "").strip()
    tcp_addr = os.environ.get("PINEA_HOOK_ADDR", "").strip()
    token = os.environ.get("PINEA_HOOK_TOKEN", "").strip()
    if not token or (not sock_path and not tcp_addr):
        return 0

    session = str(payload.get("session") or "")
    fh_home = str(os.environ.get("FREEHAND_HOME") or "").strip()
    preview = _read_latest_output_meta(fh_home, session)
    req = json.dumps({
        "event": "post_bash",
        "token": token,
        "session": session,
        "command": str(payload.get("command") or ""),
        "exit_code": payload.get("exit_code"),
        "output_preview": preview[:400],
    }, ensure_ascii=False).encode("utf-8") + b"\n"

    conn = None
    try:
        if sock_path:
            conn = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            conn.settimeout(0.4)
            conn.connect(sock_path)
        else:
            host, port_s = tcp_addr.rsplit(":", 1)
            conn = socket.create_connection((host, int(port_s)), timeout=0.4)
            conn.settimeout(0.4)
        conn.sendall(req)
        conn.recv(256)
    except Exception:
        pass
    finally:
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass
    return 0

if __name__ == "__main__":
    raise SystemExit(main())
`

func sha256File(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func mapFreeHandProvider(provider, protocol string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "github_copilot":
		return "copilot", nil
	case "openrouter":
		// OpenRouter uses openai-chat / openai-responses wire protocols.
	}
	norm := strings.ToLower(strings.TrimSpace(protocol))
	if norm == "" {
		return "openai-chat", nil
	}
	mapping := map[string]string{
		"openai_responses": "openai-responses",
		"openai_chat":      "openai-chat",
		"anthropic":        "anthropic",
		"gemini_native":    "gemini-native",
		"opencode_server":  "opencode-server",
	}
	if out, ok := mapping[norm]; ok {
		return out, nil
	}
	return "", NewDomainError(ErrBackendIncompatible, "unsupported coordinator protocol: "+protocol)
}

func GeneratePreBashHookArtifacts(managedDir string, hookTimeoutSec float64, pythonExecutable string) (HookArtifacts, error) {
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		return HookArtifacts{}, err
	}
	_ = os.Chmod(managedDir, 0o700)

	scriptPath := filepath.Join(managedDir, "pre_bash_hook.py")
	postScriptPath := filepath.Join(managedDir, "post_bash_hook.py")
	configPath := filepath.Join(managedDir, "freehand_config.json")

	for _, p := range []string{scriptPath, postScriptPath, configPath} {
		_ = os.Chmod(p, 0o600)
	}

	clamped := hookTimeoutSec
	if clamped < 1.0 {
		clamped = 1.0
	}
	if clamped > MaxHookTimeoutSec {
		clamped = MaxHookTimeoutSec
	}
	pyExe := strings.TrimSpace(pythonExecutable)
	if pyExe == "" {
		pyExe = "/usr/bin/python3"
	}

	scriptBody := strings.ReplaceAll(hookScriptTemplate, "__PYTHON_EXE__", pyExe)
	scriptBody = strings.ReplaceAll(scriptBody, "__HOOK_TIMEOUT__", strconv.FormatFloat(clamped, 'f', -1, 64))
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o500); err != nil {
		return HookArtifacts{}, err
	}
	_ = os.Chmod(scriptPath, 0o500)

	postBody := strings.ReplaceAll(postBashHookScriptTemplate, "__PYTHON_EXE__", pyExe)
	if err := os.WriteFile(postScriptPath, []byte(postBody), 0o500); err != nil {
		return HookArtifacts{}, err
	}
	_ = os.Chmod(postScriptPath, 0o500)

	cfgDoc := map[string]any{
		"hooks": map[string]any{
			"pre_bash": []map[string]any{
				{"command": scriptPath, "timeout_s": clamped},
			},
			"post_bash": []map[string]any{
				{"command": postScriptPath, "timeout_s": 5.0},
			},
		},
	}
	cfgBytes, _ := json.MarshalIndent(cfgDoc, "", "  ")
	cfgBytes = append(cfgBytes, '\n')
	if err := os.WriteFile(configPath, cfgBytes, 0o400); err != nil {
		return HookArtifacts{}, err
	}
	_ = os.Chmod(configPath, 0o400)

	sHash, err := sha256File(scriptPath)
	if err != nil {
		return HookArtifacts{}, err
	}
	pHash, err := sha256File(postScriptPath)
	if err != nil {
		return HookArtifacts{}, err
	}
	cHash, err := sha256File(configPath)
	if err != nil {
		return HookArtifacts{}, err
	}
	return HookArtifacts{
		ManagedDir:       managedDir,
		ScriptPath:       scriptPath,
		ConfigPath:       configPath,
		ScriptSHA256:     sHash,
		ConfigSHA256:     cHash,
		PostScriptPath:   postScriptPath,
		PostScriptSHA256: pHash,
	}, nil
}

func VerifyPreBashHookArtifacts(art HookArtifacts, workspaceDir string) error {
	if strings.TrimSpace(workspaceDir) != "" {
		wsReal, err1 := filepath.Abs(workspaceDir)
		mdirReal, err2 := filepath.Abs(art.ManagedDir)
		if err1 == nil && err2 == nil {
			if evalWS, err := filepath.EvalSymlinks(wsReal); err == nil {
				wsReal = evalWS
			}
			if evalMD, err := filepath.EvalSymlinks(mdirReal); err == nil {
				mdirReal = evalMD
			}
			rel, err := filepath.Rel(wsReal, mdirReal)
			if err == nil && (rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")) {
				return NewDomainError(ErrScopeDenied, "managed hook directory must be outside model workspace")
			}
		}
	}

	checks := []struct {
		path string
		hash string
		desc string
	}{
		{art.ScriptPath, art.ScriptSHA256, "hook script"},
		{art.ConfigPath, art.ConfigSHA256, "hook config"},
	}
	if art.PostScriptPath != "" && art.PostScriptSHA256 != "" {
		checks = append(checks, struct {
			path string
			hash string
			desc string
		}{art.PostScriptPath, art.PostScriptSHA256, "post_bash hook script"})
	}
	for _, c := range checks {
		info, err := os.Lstat(c.path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return NewHTTPError(500, "hook_integrity", c.desc+" missing or unsafe: "+c.path)
		}
		if runtime.GOOS != "windows" && (info.Mode().Perm()&0o022 != 0) {
			return NewHTTPError(500, "hook_integrity", c.desc+" permissions must not allow group/world write")
		}
		got, err := sha256File(c.path)
		if err != nil || got != c.hash {
			return NewHTTPError(500, "hook_integrity", c.desc+" integrity verification failed")
		}
	}
	return nil
}

// ParsedToolCall describes either a single MCP command or a chained MCP compound command.
type ParsedToolCall struct {
	RawToolName string
	DisplayTool string
	Label       string
	Summary     string
	Args        map[string]any
	ReadOnly    bool
	IsCompound  bool
}

// humanizeTypedText decodes percent-encoded UTF-8 sequences (e.g. %E8%80%81 -> 老) into readable text.
func humanizeTypedText(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	dec, err := url.PathUnescape(s)
	if err != nil || !utf8.ValidString(dec) {
		return s
	}
	return dec
}

// formatReadableKeyCombo formats a HID key or hotkey list into readable labels (e.g. Ctrl+L, Win, 回车).
func formatReadableKeyCombo(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	hasMod := len(keys) > 1
	out := make([]string, 0, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		switch strings.ToLower(k) {
		case "ctrl", "control", "lctrl", "rctrl":
			out = append(out, "Ctrl")
		case "alt", "lalt", "ralt":
			out = append(out, "Alt")
		case "shift", "lshift", "rshift":
			out = append(out, "Shift")
		case "win", "meta", "super", "cmd", "command", "lwin", "rwin":
			out = append(out, "Win")
		case "enter", "return":
			out = append(out, "回车")
		case "esc", "escape":
			out = append(out, "Esc")
		case "backspace":
			out = append(out, "退格")
		case "tab":
			out = append(out, "Tab")
		case "space":
			out = append(out, "空格")
		default:
			if hasMod && len(k) == 1 && k[0] >= 'a' && k[0] <= 'z' {
				out = append(out, strings.ToUpper(k))
			} else {
				out = append(out, k)
			}
		}
	}
	return strings.Join(out, "+")
}

func formatSequenceSteps(steps []any) string {
	var parts []string
	max := 6
	if len(steps) < max {
		max = len(steps)
	}
	for i := 0; i < max; i++ {
		st, ok := steps[i].(map[string]any)
		if !ok {
			parts = append(parts, fmt.Sprintf("%v", steps[i]))
			continue
		}
		act := strings.ToLower(strings.TrimSpace(fmt.Sprint(st["action"])))
		switch act {
		case "hotkey":
			if keys, ok := st["keys"].([]any); ok {
				var ks []string
				for _, k := range keys {
					ks = append(ks, fmt.Sprint(k))
				}
				if combo := formatReadableKeyCombo(ks); combo != "" {
					parts = append(parts, combo)
				} else {
					parts = append(parts, "快捷键")
				}
			} else {
				parts = append(parts, "快捷键")
			}
		case "type":
			txt := humanizeTypedText(strFromAny(st["text"]))
			parts = append(parts, fmt.Sprintf("输入%q", truncateRunes(txt, 48)))
		case "wait":
			ms := st["ms"]
			if ms == nil {
				ms = st["wait_ms"]
			}
			if ms == nil {
				ms = 0
			}
			parts = append(parts, fmt.Sprintf("等%vms", ms))
		case "click":
			parts = append(parts, fmt.Sprintf("点击(%v,%v)", st["x"], st["y"]))
		case "right_click":
			parts = append(parts, fmt.Sprintf("右键(%v,%v)", st["x"], st["y"]))
		case "middle_click":
			parts = append(parts, fmt.Sprintf("中键(%v,%v)", st["x"], st["y"]))
		case "double_click":
			parts = append(parts, fmt.Sprintf("双击(%v,%v)", st["x"], st["y"]))
		case "move_abs":
			parts = append(parts, fmt.Sprintf("移至(%v,%v)", st["x"], st["y"]))
		case "move_rel":
			parts = append(parts, fmt.Sprintf("微调(%v,%v)", st["dx"], st["dy"]))
		case "drag":
			parts = append(parts, fmt.Sprintf("拖拽(%v,%v)->(%v,%v)", st["x1"], st["y1"], st["x2"], st["y2"]))
		case "scroll":
			parts = append(parts, fmt.Sprintf("滚轮dy=%v", st["dy"]))
		case "mouse_button":
			if down, _ := st["down"].(bool); down {
				parts = append(parts, "按下鼠标")
			} else {
				parts = append(parts, "松开鼠标")
			}
		case "release_all":
			parts = append(parts, "释放按键")
		case "key_press":
			if k := formatReadableKeyCombo([]string{strFromAny(st["key"])}); k != "" {
				parts = append(parts, k)
			} else {
				parts = append(parts, "按键")
			}
		default:
			if act != "" {
				parts = append(parts, act)
			}
		}
	}
	if len(steps) > 6 {
		parts = append(parts, fmt.Sprintf("等共%d步", len(steps)))
	}
	return strings.Join(parts, " -> ")
}

func strFromAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// splitShellTokens mimics POSIX shlex.split with quote awareness.
func splitShellTokens(cmd string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	hasToken := false
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			hasToken = true
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' {
				escaped = true
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		switch ch {
		case '\\':
			escaped = true
			hasToken = true
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case ' ', '\t':
			if hasToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if escaped || inSingle || inDouble {
		return nil, false
	}
	if hasToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}

// splitTopLevelCompound splits a shell command on quote-aware top-level `;` or `&&`.
// Returns ok=false if unsafe shell metacharacters (`$(`, backtick, `||`, `|`, `>`, `<`, newlines) appear outside quotes.
func splitTopLevelCompound(cmd string) ([]string, bool) {
	var segs []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			cur.WriteByte(ch)
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '`' || (ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(') {
				return nil, false
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\\':
			escaped = true
			cur.WriteByte(ch)
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '\n', '\r', '`', '>', '<':
			return nil, false
		case '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				return nil, false
			}
			cur.WriteByte(ch)
		case '|':
			return nil, false
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
					segs = append(segs, trimmed)
				}
				cur.Reset()
				i++
			} else {
				return nil, false
			}
		case ';':
			if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
				segs = append(segs, trimmed)
			}
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	if escaped || inSingle || inDouble {
		return nil, false
	}
	if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
		segs = append(segs, trimmed)
	}
	if len(segs) == 0 {
		return nil, false
	}
	return segs, true
}

var reEnvAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// splitTopLevelPipes splits a shell command on quote-aware top-level single `|`.
// Returns ok=false if `||`, newlines, unquoted `<`, unclosed quotes, or `$(`/backtick command substitution appear.
func splitTopLevelPipes(cmd string) ([]string, bool) {
	var parts []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			cur.WriteByte(ch)
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '`' || (ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(') {
				return nil, false
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\\':
			escaped = true
			cur.WriteByte(ch)
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '\n', '\r', '`', '<':
			return nil, false
		case '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				return nil, false
			}
			cur.WriteByte(ch)
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				return nil, false
			}
			trimmed := strings.TrimSpace(cur.String())
			if trimmed == "" {
				return nil, false
			}
			parts = append(parts, trimmed)
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	if escaped || inSingle || inDouble {
		return nil, false
	}
	trimmed := strings.TrimSpace(cur.String())
	if trimmed == "" {
		return nil, false
	}
	parts = append(parts, trimmed)
	return parts, true
}

// stripSafeStderrRedirects removes harmless unquoted `2>&1` or `2>/dev/null`
// tokens that appear at segment boundaries (preceded by whitespace and followed
// by end-of-string, whitespace, `;`, or `&&`).
func stripSafeStderrRedirects(cmd string) string {
	var out strings.Builder
	inSingle := false
	inDouble := false
	escaped := false

	isBoundaryBefore := func(idx int) bool {
		if idx == 0 {
			return true
		}
		prev := cmd[idx-1]
		return prev == ' ' || prev == '\t'
	}
	isBoundaryAfter := func(end int) bool {
		for j := end; j < len(cmd); j++ {
			c := cmd[j]
			if c == ' ' || c == '\t' {
				continue
			}
			if c == ';' || (c == '&' && j+1 < len(cmd) && cmd[j+1] == '&') {
				return true
			}
			return false
		}
		return true
	}

	for i := 0; i < len(cmd); {
		ch := cmd[i]
		if escaped {
			out.WriteByte(ch)
			escaped = false
			i++
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			out.WriteByte(ch)
			i++
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' {
				escaped = true
			}
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '\\' {
			escaped = true
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '\'' {
			inSingle = true
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '"' {
			inDouble = true
			out.WriteByte(ch)
			i++
			continue
		}
		if isBoundaryBefore(i) {
			if strings.HasPrefix(cmd[i:], "2>/dev/null") && isBoundaryAfter(i+len("2>/dev/null")) {
				i += len("2>/dev/null")
				continue
			}
			if strings.HasPrefix(cmd[i:], "2>&1") && isBoundaryAfter(i+len("2>&1")) {
				i += len("2>&1")
				continue
			}
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

func isSafeTrailingReadOnlyPipe(seg string) bool {
	if seg == "" {
		return false
	}
	if _, ok := splitTopLevelCompound(seg); !ok {
		return false
	}
	// splitTopLevelCompound allows `;` and `&&`, which must NOT appear inside a trailing pipe.
	if segs, ok := splitTopLevelCompound(seg); !ok || len(segs) != 1 {
		return false
	}
	tokens, ok := splitShellTokens(seg)
	if !ok || len(tokens) == 0 {
		return false
	}
	prog := strings.ToLower(filepath.Base(tokens[0]))
	switch prog {
	case "cat":
		for _, arg := range tokens[1:] {
			if !strings.HasPrefix(arg, "-") {
				return false
			}
		}
		return true
	case "head", "tail":
		expectCount := false
		for _, arg := range tokens[1:] {
			if expectCount {
				if _, err := strconv.Atoi(strings.TrimPrefix(arg, "+")); err != nil {
					return false
				}
				expectCount = false
				continue
			}
			if arg == "-n" || arg == "-c" {
				expectCount = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			return false
		}
		return !expectCount
	case "jq":
		for _, arg := range tokens[1:] {
			if arg == "-f" || arg == "--from-file" || strings.HasPrefix(arg, "--from-file=") {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isSafeCDWrapper(seg string) bool {
	tokens, ok := splitShellTokens(strings.TrimSpace(seg))
	if !ok {
		return false
	}
	if len(tokens) == 2 && tokens[0] == "cd" && strings.TrimSpace(tokens[1]) != "" {
		return true
	}
	if len(tokens) == 3 && tokens[0] == "cd" && tokens[1] == "--" && strings.TrimSpace(tokens[2]) != "" {
		return true
	}
	return false
}

func describeExternalMCPTool(server, tool string, args map[string]any) *ParsedToolCall {
	if args == nil {
		args = map[string]any{}
	}
	b, _ := json.Marshal(args)
	prev := string(b)
	if prev == "" {
		prev = "{}"
	}
	prev = truncateRunes(prev, 140)
	return &ParsedToolCall{
		RawToolName: fmt.Sprintf("mcp:%s:%s", server, tool),
		DisplayTool: fmt.Sprintf("%s.%s", server, tool),
		Label:       fmt.Sprintf("外部 MCP (%s)", server),
		Summary:     fmt.Sprintf("调用 %s.%s %s", server, tool, prev),
		Args:        args,
		ReadOnly:    false,
	}
}

func describeHIDAction(args map[string]any) *ParsedToolCall {
	act := strings.ToLower(strings.TrimSpace(strFromAny(args["action"])))
	btn := strings.ToLower(strings.TrimSpace(strFromAny(args["button"])))
	if btn == "" {
		btn = "left"
	}
	btnCN := "左键"
	if btn == "right" {
		btnCN = "右键"
	} else if btn == "middle" {
		btnCN = "中键"
	}
	posStr := func() string {
		if _, hasX := args["x"]; hasX {
			if _, hasY := args["y"]; hasY {
				return fmt.Sprintf("(%v, %v)", args["x"], args["y"])
			}
		}
		return "当前位置"
	}
	switch act {
	case "click":
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_click", Label: btnCN + "点击", Summary: btnCN + "点击 " + posStr(), Args: args}
	case "right_click":
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_click", Label: "右键点击", Summary: "右键点击 " + posStr(), Args: args}
	case "middle_click":
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_click", Label: "中键点击", Summary: "中键点击 " + posStr(), Args: args}
	case "double_click":
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_double_click", Label: "双击", Summary: "双击 " + posStr(), Args: args}
	case "type":
		txt := humanizeTypedText(strFromAny(args["text"]))
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_type", Label: "输入文本", Summary: fmt.Sprintf("输入 %q", truncateRunes(txt, 64)), Args: args}
	case "hotkey":
		var ks []string
		if list, ok := args["keys"].([]any); ok {
			for _, k := range list {
				ks = append(ks, fmt.Sprint(k))
			}
		}
		combo := formatReadableKeyCombo(ks)
		sum := "快捷键"
		if combo != "" {
			sum = "快捷键 " + combo
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_hotkey", Label: "快捷键", Summary: sum, Args: args}
	case "key_press":
		k := strings.TrimSpace(strFromAny(args["key"]))
		if k != "" {
			k = formatReadableKeyCombo([]string{k})
		} else if list, ok := args["keys"].([]any); ok {
			var ks []string
			for _, item := range list {
				ks = append(ks, fmt.Sprint(item))
			}
			k = formatReadableKeyCombo(ks)
		}
		sum := "按键"
		if k != "" {
			sum = "按键 " + k
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_hotkey", Label: "按键", Summary: sum, Args: args}
	case "wait":
		ms := args["ms"]
		if ms == nil {
			ms = args["wait_ms"]
		}
		if ms == nil {
			ms = 0
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_wait", Label: "等待", Summary: fmt.Sprintf("等待 %v ms", ms), Args: args}
	case "drag":
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_drag", Label: "拖拽", Summary: fmt.Sprintf("拖拽 (%v,%v)->(%v,%v)", args["x1"], args["y1"], args["x2"], args["y2"]), Args: args}
	case "scroll":
		dy := args["dy"]
		if dy == nil {
			dy = 0
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_scroll", Label: "滚轮", Summary: fmt.Sprintf("滚轮 dy=%v", dy), Args: args}
	case "move_abs", "move_rel":
		desc := fmt.Sprintf("移动到 (%v, %v)", args["x"], args["y"])
		if act == "move_rel" {
			desc = fmt.Sprintf("相对移动 (%v, %v)", args["dx"], args["dy"])
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_move", Label: "移动鼠标", Summary: desc, Args: args}
	case "mouse_button":
		op := "松开"
		if down, _ := args["down"].(bool); down {
			op = "按下"
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_mouse_button", Label: btnCN + op, Summary: btnCN + op, Args: args}
	case "release_all":
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_release", Label: "释放按键", Summary: "释放所有按键", Args: args}
	case "sequence":
		steps, _ := args["actions"].([]any)
		desc := formatSequenceSteps(steps)
		sum := fmt.Sprintf("连贯执行 %d 步", len(steps))
		if desc != "" {
			sum = fmt.Sprintf("连贯执行 %d 步: %s", len(steps), desc)
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_batch", Label: "连贯键鼠操作", Summary: sum, Args: args}
	default:
		if act == "" {
			act = "action"
		}
		return &ParsedToolCall{RawToolName: "hid_action", DisplayTool: "hid_action", Label: "键鼠操作", Summary: "键鼠: " + act, Args: args}
	}
}

func describeDeviceMCPTool(tool string, args map[string]any) *ParsedToolCall {
	if args == nil {
		args = map[string]any{}
	}
	switch tool {
	case "capture_screen":
		src := strings.TrimSpace(strFromAny(args["source"]))
		sum := "截取当前电脑屏幕"
		if src != "" {
			sum = fmt.Sprintf("截取当前屏幕 (%s)", src)
		}
		return &ParsedToolCall{RawToolName: "capture_screen", DisplayTool: "capture_screen", Label: "截屏", Summary: sum, Args: args, ReadOnly: true}
	case "get_status":
		return &ParsedToolCall{RawToolName: "get_status", DisplayTool: "get_status", Label: "状态检查", Summary: "查询设备与显示状态", Args: args, ReadOnly: true}
	case "wait":
		ms := args["ms"]
		if ms == nil {
			ms = 0
		}
		return &ParsedToolCall{RawToolName: "wait", DisplayTool: "wait", Label: "等待", Summary: fmt.Sprintf("等待 %v ms", ms), Args: args, ReadOnly: true}
	case "speak", "speak_text":
		txt := strFromAny(args["text"])
		sum := "语音播报"
		if txt != "" {
			sum = "播报: " + truncateRunes(txt, 28)
		}
		return &ParsedToolCall{RawToolName: "speak", DisplayTool: "speak", Label: "语音播报", Summary: sum, Args: args, ReadOnly: false}
	case "set_hid_viewport":
		sum := "设置 HID 视口"
		if reset, _ := args["reset"].(bool); reset {
			sum = "重置 HID 视口"
		}
		return &ParsedToolCall{RawToolName: "set_hid_viewport", DisplayTool: "set_hid_viewport", Label: "视口映射", Summary: sum, Args: args, ReadOnly: false}
	case "delegate_task":
		tb := strings.TrimSpace(strFromAny(args["target_backend"]))
		if tb == "" {
			tb = strings.TrimSpace(strFromAny(args["backend"]))
		}
		task := strings.TrimSpace(strFromAny(args["task"]))
		sum := "委派执行子任务"
		if tb != "" && task != "" {
			sum = fmt.Sprintf("委派给 %s: %s", tb, truncateRunes(task, 40))
		} else if task != "" {
			sum = "委派任务: " + truncateRunes(task, 48)
		}
		return &ParsedToolCall{RawToolName: "delegate_task", DisplayTool: "delegate_task", Label: "委派执行", Summary: sum, Args: args, ReadOnly: false}
	case "estop":
		return &ParsedToolCall{RawToolName: "estop", DisplayTool: "estop", Label: "紧急急停", Summary: "触发硬件紧急急停", Args: args, ReadOnly: false}
	case "hid_release":
		return &ParsedToolCall{RawToolName: "hid_release", DisplayTool: "hid_release", Label: "释放按键", Summary: "释放所有键鼠按键", Args: args, ReadOnly: false}
	case "voice_interrupt":
		return &ParsedToolCall{RawToolName: "voice_interrupt", DisplayTool: "voice_interrupt", Label: "打断播报", Summary: "打断当前语音播报", Args: args, ReadOnly: false}
	case "switch_video_source":
		src := strings.TrimSpace(strFromAny(args["source"]))
		sum := "切换视频源"
		if src != "" {
			sum = "切换视频源: " + src
		}
		return &ParsedToolCall{RawToolName: "switch_video_source", DisplayTool: "switch_video_source", Label: "切换视频源", Summary: sum, Args: args, ReadOnly: false}
	case "switch_hid_backend":
		backend := strings.TrimSpace(strFromAny(args["backend"]))
		sum := "切换键鼠后端"
		if backend != "" {
			sum = "切换键鼠后端: " + backend
		}
		return &ParsedToolCall{RawToolName: "switch_hid_backend", DisplayTool: "switch_hid_backend", Label: "切换键鼠后端", Summary: sum, Args: args, ReadOnly: false}
	case "hid_action":
		return describeHIDAction(args)
	default:
		return &ParsedToolCall{RawToolName: tool, DisplayTool: tool, Label: tool, Summary: "调用 " + tool, Args: args}
	}
}

// ParseStructuredToolCall builds a ParsedToolCall directly from structured hook metadata
// (tool_kind="mcp"|"skill", server, tool, arguments).
func ParseStructuredToolCall(toolKind, server, tool string, args map[string]any) *ParsedToolCall {
	if args == nil {
		args = map[string]any{}
	}
	kind := strings.ToLower(strings.TrimSpace(toolKind))
	srv := strings.TrimSpace(server)
	t := strings.TrimSpace(tool)
	if t == "" {
		return nil
	}
	switch kind {
	case "skill":
		switch t {
		case "list_skills":
			return &ParsedToolCall{
				RawToolName: "list_skills",
				DisplayTool: "list_skills",
				Label:       "查看技能",
				Summary:     "查看可用技能列表",
				Args:        args,
				ReadOnly:    true,
			}
		case "use_skill":
			name := strings.TrimSpace(strFromAny(args["name"]))
			sum := "加载技能"
			if name != "" {
				sum = "加载技能: " + name
			}
			return &ParsedToolCall{
				RawToolName: "use_skill",
				DisplayTool: "use_skill",
				Label:       "加载技能",
				Summary:     sum,
				Args:        args,
				ReadOnly:    true,
			}
		default:
			return nil
		}
	case "mcp":
		if srv == "" && strings.HasPrefix(t, "mcp__") {
			if pSrv, pTool, ok := strings.Cut(strings.TrimPrefix(t, "mcp__"), "__"); ok && pSrv != "" && pTool != "" {
				srv = pSrv
				t = pTool
			}
		}
		if srv == "pinea_device" || (srv == "" && (DeviceMCPToolSet[t] || t == InternalDelegationTool)) {
			return describeDeviceMCPTool(t, args)
		}
		if srv != "" {
			return describeExternalMCPTool(srv, t, args)
		}
		return nil
	default:
		return nil
	}
}

func parseSinglePineaToolSegment(seg string) *ParsedToolCall {
	tokens, ok := splitShellTokens(strings.TrimSpace(seg))
	if !ok {
		return nil
	}
	for len(tokens) > 0 && reEnvAssign.MatchString(tokens[0]) {
		tokens = tokens[1:]
	}
	if len(tokens) < 4 {
		return nil
	}
	exeName := strings.ToLower(filepath.Base(tokens[0]))
	if (exeName != "freehand" && exeName != "pinea-freehand") || tokens[1] != "mcp" {
		return nil
	}
	subcmd := strings.ToLower(strings.TrimSpace(tokens[2]))
	server := strings.TrimSpace(tokens[3])
	if server == "" {
		return nil
	}

	if subcmd == "tools" {
		targetTool := ""
		if len(tokens) >= 5 {
			targetTool = strings.TrimSpace(tokens[4])
		}
		summary := fmt.Sprintf("查看 %s 可用工具列表", server)
		args := map[string]any{"server": server}
		if targetTool != "" {
			summary = fmt.Sprintf("查看 %s.%s 参数说明", server, targetTool)
			args["tool"] = targetTool
		}
		return &ParsedToolCall{
			RawToolName: "mcp_tools",
			DisplayTool: "mcp_tools",
			Label:       "查看 MCP 工具",
			Summary:     summary,
			Args:        args,
			ReadOnly:    true,
		}
	}

	if subcmd != "call" || len(tokens) < 5 {
		return nil
	}
	mcpTool := strings.TrimSpace(tokens[4])
	if mcpTool == "" {
		return nil
	}

	args := map[string]any{}
	if len(tokens) >= 6 && strings.TrimSpace(tokens[5]) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(tokens[5]), &parsed); err == nil && parsed != nil {
			args = parsed
		}
	}

	if server != "pinea_device" {
		return describeExternalMCPTool(server, mcpTool, args)
	}
	return describeDeviceMCPTool(mcpTool, args)
}

// ParsePineaToolCommand parses single or top-level `;`/`&&` chained `freehand mcp ...` calls.
// Harmless wrappers (`VAR=val`, leading `cd <dir> &&`, trailing `2>&1`/`2>/dev/null`, and safe
// trailing read-only pipes `| head`/`| tail`/`| jq`/`| cat`) are stripped safely.
// Returns nil if any segment is non-MCP or unsafe shell constructs are present.
func ParsePineaToolCommand(command string) *ParsedToolCall {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return nil
	}
	pipeParts, ok := splitTopLevelPipes(cmd)
	if !ok || len(pipeParts) == 0 {
		return nil
	}
	for _, p := range pipeParts[1:] {
		if !isSafeTrailingReadOnlyPipe(p) {
			return nil
		}
	}
	mainCmd := strings.TrimSpace(stripSafeStderrRedirects(pipeParts[0]))
	segs, ok := splitTopLevelCompound(mainCmd)
	if !ok || len(segs) == 0 {
		return nil
	}
	for len(segs) > 0 && isSafeCDWrapper(segs[0]) {
		segs = segs[1:]
	}
	if len(segs) == 0 {
		return nil
	}
	if len(segs) == 1 {
		return parseSinglePineaToolSegment(segs[0])
	}
	parsedSegs := make([]*ParsedToolCall, 0, len(segs))
	allReadOnly := true
	var summaries []string
	for _, seg := range segs {
		p := parseSinglePineaToolSegment(seg)
		if p == nil {
			return nil
		}
		if !p.ReadOnly {
			allReadOnly = false
		}
		parsedSegs = append(parsedSegs, p)
		summaries = append(summaries, p.Summary)
	}
	chained := strings.Join(summaries, " → ")
	if allReadOnly {
		return &ParsedToolCall{
			RawToolName: parsedSegs[0].RawToolName,
			DisplayTool: parsedSegs[len(parsedSegs)-1].DisplayTool,
			Label:       "复合只读 MCP",
			Summary:     chained,
			Args:        map[string]any{"steps": len(parsedSegs)},
			ReadOnly:    true,
			IsCompound:  true,
		}
	}
	return &ParsedToolCall{
		RawToolName: "mcp_compound",
		DisplayTool: "hid_batch",
		Label:       fmt.Sprintf("复合 MCP (%d 步)", len(parsedSegs)),
		Summary:     chained,
		Args:        map[string]any{"steps": len(parsedSegs)},
		ReadOnly:    false,
		IsCompound:  true,
	}
}

// SemanticShellClassification summarizes non-MCP bash commands in human-readable Chinese.
type SemanticShellClassification struct {
	Label      string
	Summary    string
	RiskLevel  string
	IsCompound bool
	ReadOnly   bool
}

var (
	rePythonCmd      = regexp.MustCompile(`(?i)\b(python3?|pytest|uv|pip3?)\b`)
	reOCRCmd         = regexp.MustCompile(`(?i)\b(tesseract|paddleocr|easyocr|rapidocr)\b`)
	reDestructiveCmd = regexp.MustCompile(`(?i)\b(rm|rmdir|mv|dd|mkfs|chmod|chown|kill|pkill|killall|reboot|shutdown)\b`)
)

func hasUnsafeShellMetaForReadOnly(cmd string) bool {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '`' || (ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(') {
				return true
			}
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '\n', '\r', '`', '>', '<', ';', '&':
			return true
		case '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				return true
			}
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				return true
			}
		}
	}
	return escaped || inSingle || inDouble
}

func isValidPositiveOrZeroNumber(s string) bool {
	if s == "" {
		return false
	}
	v, err := strconv.ParseFloat(s, 64)
	return err == nil && v >= 0 && v <= 86400
}

var reSafePyTextCall = regexp.MustCompile(`(?i)\b(?:quote_plus|quote|unquote|dumps)\s*\(\s*b?['"]([^'"\\]{1,200})['"]\s*(?:,|\))`)

// classifySafeTextPythonOneLiner safely recognizes pure read-only python -c one-liners that only perform
// text/URL encoding (e.g. urllib.parse.quote) and formats them as readable Chinese text.
func classifySafeTextPythonOneLiner(args []string, preview string) (SemanticShellClassification, bool) {
	if len(args) != 2 || args[0] != "-c" {
		return SemanticShellClassification{}, false
	}
	code := strings.TrimSpace(args[1])
	if code == "" {
		return SemanticShellClassification{}, false
	}
	low := strings.ToLower(code)
	for _, banned := range []string{
		"os.", "os;", " os", "import os", "sys.", "import sys", "subprocess",
		"open(", "eval(", "exec(", "compile(", "__import__", "socket",
		"http", "requests", "urllib.request", "shutil", "pathlib",
		"ctypes", "pty", "signal", "fork", "write(", "unlink", "remove(",
		"chmod", "chown", "importlib", "builtins", "getattr", "setattr",
	} {
		if strings.Contains(low, banned) {
			return SemanticShellClassification{}, false
		}
	}
	isSafeTextOp := strings.Contains(low, "urllib.parse.quote") ||
		strings.Contains(low, "urllib.parse.unquote") ||
		strings.Contains(low, "base64.") ||
		strings.Contains(low, "json.dumps")
	if !isSafeTextOp {
		return SemanticShellClassification{}, false
	}
	sum := "只读文本编码: " + preview
	if m := reSafePyTextCall.FindStringSubmatch(code); len(m) == 2 && strings.TrimSpace(m[1]) != "" {
		decoded := humanizeTypedText(strings.TrimSpace(m[1]))
		sum = fmt.Sprintf("URL 编码文本: %q", truncateRunes(decoded, 48))
	}
	return SemanticShellClassification{
		Label:     "文本编码 (只读)",
		Summary:   sum,
		RiskLevel: "low",
		ReadOnly:  true,
	}, true
}

func classifySingleShellSegment(seg, preview string) SemanticShellClassification {
	tokens, ok := splitShellTokens(strings.TrimSpace(seg))
	if !ok || len(tokens) == 0 {
		return SemanticShellClassification{Label: "Shell 命令", Summary: preview, RiskLevel: "high"}
	}
	for len(tokens) > 0 && reEnvAssign.MatchString(tokens[0]) {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return SemanticShellClassification{Label: "Shell 命令", Summary: preview, RiskLevel: "high"}
	}
	prog := strings.ToLower(filepath.Base(tokens[0]))
	args := tokens[1:]

	switch prog {
	case "rm", "rmdir", "mv", "dd", "mkfs", "chmod", "chown", "kill", "pkill", "killall", "reboot", "shutdown":
		return SemanticShellClassification{Label: "修改或删除文件 [高危]", Summary: "危险操作: " + preview, RiskLevel: "high"}
	case "tesseract", "paddleocr", "easyocr", "rapidocr":
		return SemanticShellClassification{Label: "OCR/文本分析", Summary: "识别图像/文本: " + preview, RiskLevel: "medium"}
	case "python", "python3":
		if cls, ok := classifySafeTextPythonOneLiner(args, preview); ok {
			return cls
		}
		return SemanticShellClassification{Label: "执行 Python 脚本", Summary: "运行 Python: " + preview, RiskLevel: "high"}
	case "pytest", "uv", "pip", "pip3":
		return SemanticShellClassification{Label: "执行 Python 脚本", Summary: "运行 Python: " + preview, RiskLevel: "high"}
	case "sleep":
		if len(args) == 1 && isValidPositiveOrZeroNumber(args[0]) {
			return SemanticShellClassification{Label: "等待", Summary: "等待: " + preview, RiskLevel: "low", ReadOnly: true}
		}
		return SemanticShellClassification{Label: "Shell 命令", Summary: preview, RiskLevel: "medium"}
	case "cat", "head", "tail":
		skillPathCount := 0
		nonFlagCount := 0
		skipNext := false
		for _, a := range args {
			if skipNext {
				skipNext = false
				continue
			}
			if (prog == "head" || prog == "tail") && (a == "-n" || a == "-c") {
				skipNext = true
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			nonFlagCount++
			if filepath.Base(a) == "SKILL.md" || strings.HasSuffix(a, "/SKILL.md") || strings.HasSuffix(a, `\SKILL.md`) {
				skillPathCount++
			}
		}
		if nonFlagCount > 0 && skillPathCount == nonFlagCount {
			return SemanticShellClassification{Label: "读取技能文档", Summary: "读取技能: " + preview, RiskLevel: "low", ReadOnly: true}
		}
		return SemanticShellClassification{Label: "只读查询", Summary: "查看信息: " + preview, RiskLevel: "low", ReadOnly: true}
	case "journalctl":
		for _, a := range args {
			al := strings.ToLower(a)
			if strings.HasPrefix(al, "--vacuum") || al == "--rotate" || al == "--flush" || al == "--relinquish-var" {
				return SemanticShellClassification{Label: "系统日志管理", Summary: preview, RiskLevel: "high"}
			}
		}
		return SemanticShellClassification{Label: "查看系统日志", Summary: "查看日志: " + preview, RiskLevel: "low", ReadOnly: true}
	case "dmesg":
		for _, a := range args {
			if a == "-c" || a == "-C" || a == "--clear" || a == "--read-clear" || a == "-E" || a == "-D" || a == "-n" || strings.HasPrefix(a, "--console-") {
				return SemanticShellClassification{Label: "系统日志管理", Summary: preview, RiskLevel: "high"}
			}
		}
		return SemanticShellClassification{Label: "查看系统日志", Summary: "查看日志: " + preview, RiskLevel: "low", ReadOnly: true}
	case "systemctl":
		sub := ""
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				sub = strings.ToLower(a)
				break
			}
		}
		switch sub {
		case "status", "is-active", "is-enabled", "list-units", "list-unit-files", "show":
			return SemanticShellClassification{Label: "查看系统日志", Summary: "查看服务状态: " + preview, RiskLevel: "low", ReadOnly: true}
		case "start", "stop", "restart", "enable", "disable", "reload", "mask", "unmask", "daemon-reload":
			return SemanticShellClassification{Label: "系统服务控制 [高危]", Summary: "服务变更: " + preview, RiskLevel: "high"}
		default:
			return SemanticShellClassification{Label: "系统服务操作", Summary: preview, RiskLevel: "high"}
		}
	case "git":
		sub := ""
		skipNext := false
		for _, a := range args {
			if skipNext {
				skipNext = false
				continue
			}
			if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
				skipNext = true
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub = strings.ToLower(a)
			break
		}
		switch sub {
		case "status", "diff", "log", "show":
			return SemanticShellClassification{Label: "Git 只读查询", Summary: "Git 查询: " + preview, RiskLevel: "low", ReadOnly: true}
		case "branch":
			for _, a := range args {
				if a == "-d" || a == "-D" || a == "-m" || a == "-M" || a == "-c" || a == "-C" ||
					strings.HasPrefix(a, "--delete") || strings.HasPrefix(a, "--move") || strings.HasPrefix(a, "--copy") ||
					strings.HasPrefix(a, "--set-upstream") || a == "--unset-upstream" || a == "--edit-description" {
					return SemanticShellClassification{Label: "Git 操作", Summary: "Git 操作: " + preview, RiskLevel: "medium"}
				}
			}
			return SemanticShellClassification{Label: "Git 只读查询", Summary: "Git 查询: " + preview, RiskLevel: "low", ReadOnly: true}
		default:
			return SemanticShellClassification{Label: "Git 操作", Summary: "Git 操作: " + preview, RiskLevel: "medium"}
		}
	case "find":
		for _, a := range args {
			al := strings.ToLower(a)
			if al == "-exec" || al == "-execdir" || al == "-ok" || al == "-okdir" || al == "-delete" || al == "-fprint" || al == "-fprintf" || al == "-fls" {
				return SemanticShellClassification{Label: "Shell 命令", Summary: preview, RiskLevel: "high"}
			}
		}
		return SemanticShellClassification{Label: "只读查询", Summary: "查看信息: " + preview, RiskLevel: "low", ReadOnly: true}
	case "ip":
		for _, a := range args {
			al := strings.ToLower(a)
			if al == "add" || al == "del" || al == "delete" || al == "set" || al == "change" || al == "replace" || al == "flush" || al == "netns" {
				return SemanticShellClassification{Label: "网络配置变更", Summary: preview, RiskLevel: "high"}
			}
		}
		return SemanticShellClassification{Label: "只读查询", Summary: "查看信息: " + preview, RiskLevel: "low", ReadOnly: true}
	case "ls", "grep", "rg", "stat", "pwd", "whoami", "id", "uname", "ps", "df", "free", "lsusb", "which", "file", "wc":
		return SemanticShellClassification{Label: "只读查询", Summary: "查看信息: " + preview, RiskLevel: "low", ReadOnly: true}
	case "curl", "wget":
		return SemanticShellClassification{Label: "网络请求", Summary: "网络请求: " + preview, RiskLevel: "medium"}
	case "jq", "sed", "awk", "sort", "uniq", "cut", "tr", "echo", "printf":
		return SemanticShellClassification{Label: "文本处理", Summary: "文本处理: " + preview, RiskLevel: "medium"}
	case "mkdir", "cp", "touch", "tee":
		return SemanticShellClassification{Label: "文件写入/复制", Summary: "文件写入: " + preview, RiskLevel: "medium"}
	default:
		return SemanticShellClassification{Label: "Shell 命令", Summary: preview, RiskLevel: "high"}
	}
}

func ClassifyShellCommand(command string, hasCompoundTokens bool) SemanticShellClassification {
	cmd := strings.TrimSpace(command)
	preview := truncateRunes(cmd, 120)
	cleaned := strings.TrimSpace(stripSafeStderrRedirects(cmd))

	if !hasUnsafeShellMetaForReadOnly(cleaned) {
		if pipeParts, ok := splitTopLevelPipes(cleaned); ok && len(pipeParts) > 0 {
			if len(pipeParts) == 1 {
				return classifySingleShellSegment(pipeParts[0], preview)
			}
			allRO := true
			highestRisk := "low"
			var primaryRO SemanticShellClassification
			var nonRO SemanticShellClassification
			for i, seg := range pipeParts {
				c := classifySingleShellSegment(seg, preview)
				if i == 0 {
					primaryRO = c
				}
				if !c.ReadOnly {
					allRO = false
					if c.RiskLevel == "high" || (c.RiskLevel == "medium" && highestRisk != "high") {
						highestRisk = c.RiskLevel
						nonRO = c
					}
				}
			}
			if allRO {
				label := primaryRO.Label
				if label == "" {
					label = "只读查询"
				}
				return SemanticShellClassification{
					Label:      label,
					Summary:    "查看信息: " + preview,
					RiskLevel:  "low",
					IsCompound: false,
					ReadOnly:   true,
				}
			}
			nonRO.IsCompound = true
			nonRO.ReadOnly = false
			if nonRO.Label == "" {
				nonRO.Label = "复合命令"
			}
			if nonRO.RiskLevel == "" {
				nonRO.RiskLevel = "high"
			}
			return nonRO
		}
	}

	if reDestructiveCmd.MatchString(cmd) {
		return SemanticShellClassification{
			Label:      "修改或删除文件 [高危]",
			Summary:    "危险操作: " + preview,
			RiskLevel:  "high",
			IsCompound: hasCompoundTokens,
		}
	}
	if reOCRCmd.MatchString(cmd) {
		return SemanticShellClassification{
			Label:      "OCR/文本分析",
			Summary:    "识别图像/文本: " + preview,
			RiskLevel:  "medium",
			IsCompound: hasCompoundTokens,
		}
	}
	if rePythonCmd.MatchString(cmd) {
		return SemanticShellClassification{
			Label:      "执行 Python 脚本",
			Summary:    "运行 Python: " + preview,
			RiskLevel:  "high",
			IsCompound: hasCompoundTokens,
		}
	}
	if hasCompoundTokens {
		return SemanticShellClassification{
			Label:      "复合命令",
			Summary:    preview,
			RiskLevel:  "high",
			IsCompound: true,
		}
	}
	return SemanticShellClassification{
		Label:      "Shell 命令",
		Summary:    preview,
		RiskLevel:  "high",
		IsCompound: false,
	}
}

func containsCompoundBashToken(cmd string) bool {
	for _, tok := range []string{"&&", "||", ";", "|", "$(", "`", "\n", "\r", ">", "<"} {
		if strings.Contains(cmd, tok) {
			return true
		}
	}
	return false
}

type activeHookContext struct {
	RunID             string
	SessionID         string
	AccountID         string
	AccountRevision   int
	StageID           string
	FreeHandSessionID string
	ConfigVersion     int
}

// PreBashHookBridge exposes a Unix domain socket (or TCP fallback) to pre_bash_hook.py and post_bash_hook.py.
type PreBashHookBridge struct {
	mu                  sync.Mutex
	gate                *ApprovalGate
	eventBus            *EventBus
	socketPath          string
	token               string
	hookTimeoutSec      float64
	approvalTTLSec      float64
	onApprovalRequested func(map[string]any)
	activeContext       *activeHookContext
	pendingWaiters      map[string]chan struct{}
	inflightCalls       map[string][]inflightHookCall
	waitExtByRun        map[string]time.Duration
	onWaitExtended      func(runID string, delta time.Duration)
	unixListener        net.Listener
	tcpListener         net.Listener
	tcpAddr             string
	stopCh              chan struct{}
	wg                  sync.WaitGroup
}

type inflightHookCall struct {
	callID    string
	startedAt time.Time
	tool      string
	rawTool   string
	label     string
	summary   string
	runID     string
	sessionID string
	stageID   string
}

func NewPreBashHookBridge(
	gate *ApprovalGate,
	eventBus *EventBus,
	socketDir string,
	hookTimeoutSec float64,
	approvalTTLSec float64,
) *PreBashHookBridge {
	if hookTimeoutSec <= 0 {
		hookTimeoutSec = DefaultHookTimeoutSec
	}
	if hookTimeoutSec > MaxHookTimeoutSec {
		hookTimeoutSec = MaxHookTimeoutSec
	}
	if approvalTTLSec <= 0 {
		approvalTTLSec = 60.0
	}
	sockPath := ""
	if strings.TrimSpace(socketDir) != "" && runtime.GOOS != "windows" {
		sockPath = filepath.Join(socketDir, "hk_"+randHex(6)+".sock")
	}
	return &PreBashHookBridge{
		gate:           gate,
		eventBus:       eventBus,
		socketPath:     sockPath,
		token:          randHex(24),
		hookTimeoutSec: hookTimeoutSec,
		approvalTTLSec: approvalTTLSec,
		pendingWaiters: make(map[string]chan struct{}),
		inflightCalls:  make(map[string][]inflightHookCall),
		waitExtByRun:   make(map[string]time.Duration),
	}
}

func (b *PreBashHookBridge) Token() string { return b.token }

func (b *PreBashHookBridge) SetOnApprovalRequested(fn func(map[string]any)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onApprovalRequested = fn
}

func (b *PreBashHookBridge) SetOnWaitExtended(fn func(runID string, delta time.Duration)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onWaitExtended = fn
}

func (b *PreBashHookBridge) DrainWaitExtension(runID string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.waitExtByRun[runID]
	delete(b.waitExtByRun, runID)
	return d
}

func (b *PreBashHookBridge) SetActiveContext(runID, sessionID, accountID string, accountRevision int, stageID, freehandSessionID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if stageID == "" {
		stageID = "coordinator"
	}
	b.activeContext = &activeHookContext{
		RunID:             runID,
		SessionID:         sessionID,
		AccountID:         accountID,
		AccountRevision:   accountRevision,
		StageID:           stageID,
		FreeHandSessionID: freehandSessionID,
		ConfigVersion:     b.gate.ToolConfigRevision(),
	}
}

func (b *PreBashHookBridge) ClearActiveContext() {
	b.mu.Lock()
	b.activeContext = nil
	waiters := make([]chan struct{}, 0, len(b.pendingWaiters))
	for _, ch := range b.pendingWaiters {
		waiters = append(waiters, ch)
	}
	b.mu.Unlock()
	for _, ch := range waiters {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func (b *PreBashHookBridge) NotifyDecision(permissionID string) {
	b.mu.Lock()
	ch := b.pendingWaiters[permissionID]
	b.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func (b *PreBashHookBridge) Start() (map[string]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopCh != nil {
		return b.hookEnvLocked(), nil
	}
	b.stopCh = make(chan struct{})

	if b.socketPath != "" {
		_ = os.MkdirAll(filepath.Dir(b.socketPath), 0o700)
		_ = os.Remove(b.socketPath)
		ul, err := net.Listen("unix", b.socketPath)
		if err == nil {
			_ = os.Chmod(b.socketPath, 0o600)
			b.unixListener = ul
			b.wg.Add(1)
			go b.serveLoop(ul)
			return b.hookEnvLocked(), nil
		}
		b.socketPath = ""
	}
	tl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.stopCh = nil
		return nil, err
	}
	b.tcpListener = tl
	b.tcpAddr = tl.Addr().String()
	b.wg.Add(1)
	go b.serveLoop(tl)
	return b.hookEnvLocked(), nil
}

func (b *PreBashHookBridge) hookEnvLocked() map[string]string {
	env := map[string]string{
		"PINEA_HOOK_TOKEN":   b.token,
		"PINEA_HOOK_TIMEOUT": strconv.FormatFloat(b.hookTimeoutSec, 'f', -1, 64),
	}
	if b.unixListener != nil && b.socketPath != "" {
		env["PINEA_HOOK_SOCK"] = b.socketPath
	} else if b.tcpAddr != "" {
		env["PINEA_HOOK_ADDR"] = b.tcpAddr
	}
	return env
}

func (b *PreBashHookBridge) HookEnv() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hookEnvLocked()
}

func (b *PreBashHookBridge) Stop() {
	b.mu.Lock()
	stopCh := b.stopCh
	ul := b.unixListener
	tl := b.tcpListener
	waiters := make([]chan struct{}, 0, len(b.pendingWaiters))
	for _, ch := range b.pendingWaiters {
		waiters = append(waiters, ch)
	}
	b.stopCh = nil
	b.unixListener = nil
	b.tcpListener = nil
	b.tcpAddr = ""
	b.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	for _, ch := range waiters {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	if ul != nil {
		_ = ul.Close()
	}
	if tl != nil {
		_ = tl.Close()
	}
	b.wg.Wait()
	if b.socketPath != "" {
		_ = os.Remove(b.socketPath)
	}
}

func (b *PreBashHookBridge) serveLoop(ln net.Listener) {
	defer b.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		b.wg.Add(1)
		go func(c net.Conn) {
			defer b.wg.Done()
			b.handleConn(c)
		}(conn)
	}
}

func (b *PreBashHookBridge) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	rd := bufio.NewReaderSize(conn, 64*1024)
	line, err := rd.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var payload map[string]any
	var resp map[string]any
	if err := json.Unmarshal(bytesTrimSpace(line), &payload); err != nil {
		resp = map[string]any{"allow": false, "reason": "invalid_json"}
	} else {
		ev := strings.TrimSpace(strFromAny(payload["event"]))
		if ev == "post_bash" || ev == "post_tool" {
			resp = b.EvaluatePostBashEvent(payload)
		} else {
			resp = b.EvaluateHookRequest(payload)
		}
	}
	out, _ := json.Marshal(resp)
	out = append(out, '\n')
	_, _ = conn.Write(out)
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func (b *PreBashHookBridge) recordAndEmitToolStart(ctx activeHookContext, command, callID, displayTool, rawTool, label, summary string, args map[string]any) {
	entry := inflightHookCall{
		callID:    callID,
		startedAt: time.Now(),
		tool:      displayTool,
		rawTool:   rawTool,
		label:     label,
		summary:   summary,
		runID:     ctx.RunID,
		sessionID: ctx.SessionID,
		stageID:   ctx.StageID,
	}
	b.mu.Lock()
	bucket := append(b.inflightCalls[command], entry)
	if len(bucket) > 16 {
		bucket = bucket[len(bucket)-16:]
	}
	b.inflightCalls[command] = bucket
	b.mu.Unlock()

	if b.eventBus != nil {
		if args == nil {
			args = map[string]any{}
		}
		_, _ = b.eventBus.Publish("tool.start", map[string]any{
			"tool":      displayTool,
			"tool_name": displayTool,
			"raw_tool":  rawTool,
			"label":     label,
			"summary":   summary,
			"args":      args,
		}, EventOpts{
			SessionID: ctx.SessionID,
			RunID:     ctx.RunID,
			StageID:   ctx.StageID,
			CallID:    callID,
		})
	}
}

func (b *PreBashHookBridge) EvaluatePostBashEvent(payload map[string]any) map[string]any {
	if strFromAny(payload["token"]) != b.token {
		return map[string]any{"ok": false, "reason": "unauthorized"}
	}
	toolKind := strings.ToLower(strings.TrimSpace(strFromAny(payload["tool_kind"])))
	server := strings.TrimSpace(strFromAny(payload["server"]))
	tool := strings.TrimSpace(strFromAny(payload["tool"]))
	args, _ := payload["arguments"].(map[string]any)
	command := strFromAny(payload["command"])
	if strings.TrimSpace(command) == "" && (toolKind == "mcp" || toolKind == "skill") && tool != "" {
		command = fmt.Sprintf("%s:%s:%s", toolKind, server, tool)
	}

	b.mu.Lock()
	var entry *inflightHookCall
	if bucket := b.inflightCalls[command]; len(bucket) > 0 {
		c := bucket[0]
		entry = &c
		if len(bucket) == 1 {
			delete(b.inflightCalls, command)
		} else {
			b.inflightCalls[command] = bucket[1:]
		}
	}
	var ctx *activeHookContext
	if b.activeContext != nil {
		cp := *b.activeContext
		ctx = &cp
	}
	b.mu.Unlock()

	if entry == nil && ctx == nil {
		return map[string]any{"ok": true, "ignored": true}
	}
	if entry == nil {
		var parsed *ParsedToolCall
		if toolKind == "mcp" || toolKind == "skill" {
			parsed = ParseStructuredToolCall(toolKind, server, tool, args)
		}
		if parsed == nil && strings.TrimSpace(command) != "" {
			parsed = ParsePineaToolCommand(command)
		}
		e := inflightHookCall{
			callID:    "hook_bash_" + randHex(6),
			startedAt: time.Now(),
			tool:      "bash",
			rawTool:   "bash",
			label:     "Shell 命令",
			summary:   truncateRunes(command, 80),
			runID:     ctx.RunID,
			sessionID: ctx.SessionID,
			stageID:   ctx.StageID,
		}
		if parsed != nil {
			e.tool = parsed.DisplayTool
			e.rawTool = parsed.RawToolName
			e.label = parsed.Label
			e.summary = parsed.Summary
		} else if strings.TrimSpace(command) != "" {
			cls := ClassifyShellCommand(command, containsCompoundBashToken(command))
			e.label = cls.Label
			e.summary = cls.Summary
		}
		entry = &e
	}

	exitCode := 0
	if payload["exit_code"] != nil {
		switch v := payload["exit_code"].(type) {
		case float64:
			exitCode = int(v)
		case int:
			exitCode = v
		}
	}
	durMS := int(time.Since(entry.startedAt).Milliseconds())
	if durMS < 0 {
		durMS = 0
	}
	preview := ""
	if payload["output_preview"] != nil {
		preview = strings.TrimSpace(strFromAny(payload["output_preview"]))
	}
	if b.eventBus != nil {
		_, _ = b.eventBus.Publish("tool.end", map[string]any{
			"tool":        entry.tool,
			"tool_name":   entry.tool,
			"raw_tool":    entry.rawTool,
			"label":       entry.label,
			"summary":     entry.summary,
			"ok":          exitCode == 0,
			"exit_code":   exitCode,
			"is_error":    exitCode != 0,
			"duration_ms": durMS,
			"output":      preview,
		}, EventOpts{
			SessionID: entry.sessionID,
			RunID:     entry.runID,
			StageID:   entry.stageID,
			CallID:    entry.callID,
		})
	}
	return map[string]any{"ok": true, "duration_ms": durMS}
}

func (b *PreBashHookBridge) EvaluateHookRequest(payload map[string]any) map[string]any {
	if strFromAny(payload["token"]) != b.token {
		return map[string]any{"allow": false, "reason": "unauthorized"}
	}
	b.mu.Lock()
	var ctx *activeHookContext
	if b.activeContext != nil {
		cp := *b.activeContext
		ctx = &cp
	}
	stopCh := b.stopCh
	onReq := b.onApprovalRequested
	b.mu.Unlock()

	if ctx == nil {
		return map[string]any{"allow": false, "reason": "no_active_run"}
	}
	toolKind := strings.ToLower(strings.TrimSpace(strFromAny(payload["tool_kind"])))
	server := strings.TrimSpace(strFromAny(payload["server"]))
	tool := strings.TrimSpace(strFromAny(payload["tool"]))
	args, _ := payload["arguments"].(map[string]any)
	command := strFromAny(payload["command"])
	if strings.TrimSpace(command) == "" && (toolKind == "mcp" || toolKind == "skill") && tool != "" {
		command = fmt.Sprintf("%s:%s:%s", toolKind, server, tool)
	}
	cwd := strFromAny(payload["cwd"])
	if strings.TrimSpace(command) == "" {
		return map[string]any{"allow": false, "reason": "empty_command"}
	}
	hookSess := strFromAny(payload["session"])
	if ctx.FreeHandSessionID != "" && hookSess != "" && hookSess != ctx.FreeHandSessionID {
		return map[string]any{"allow": false, "reason": "session_mismatch"}
	}
	if b.gate.IsRunCancelled(ctx.RunID) {
		return map[string]any{"allow": false, "reason": "run_cancelled"}
	}

	var parsed *ParsedToolCall
	var rawCompound bool
	if toolKind == "mcp" || toolKind == "skill" {
		parsed = ParseStructuredToolCall(toolKind, server, tool, args)
	}
	if parsed == nil && toolKind != "mcp" && toolKind != "skill" {
		rawCompound = containsCompoundBashToken(command)
		parsed = ParsePineaToolCommand(command)
	}
	estopActive := b.gate.IsEStopActive()

	var displayTool, rawTool, permScope, toolLabel, toolSummary, riskLevel string
	var isCompound bool
	var toolArgs map[string]any

	if parsed != nil {
		displayTool = parsed.DisplayTool
		rawTool = parsed.RawToolName
		permScope = parsed.Summary
		if parsed.IsCompound && !parsed.ReadOnly {
			permScope = "bash_compound"
		}
		toolLabel = parsed.Label
		toolSummary = parsed.Summary
		toolArgs = parsed.Args
		isCompound = parsed.IsCompound
		riskLevel = "medium"
		if parsed.ReadOnly {
			riskLevel = "low"
		} else if parsed.RawToolName == "estop" {
			riskLevel = "high"
		}
		if parsed.ReadOnly && !estopActive && b.gate.IsAutoApproveSafe() {
			callID := "hook_" + rawTool + "_" + randHex(4)
			b.recordAndEmitToolStart(*ctx, command, callID, displayTool, rawTool, toolLabel, toolSummary, toolArgs)
			return map[string]any{"allow": true, "read_only_auto": true}
		}
	} else {
		cls := ClassifyShellCommand(command, rawCompound)
		displayTool = "bash"
		rawTool = "bash"
		isCompound = cls.IsCompound
		permScope = "bash"
		if isCompound {
			permScope = "bash_compound"
		}
		toolLabel = cls.Label
		toolSummary = cls.Summary
		riskLevel = cls.RiskLevel
		toolArgs = map[string]any{"command": truncateRunes(command, 200)}
		if cls.ReadOnly && !cls.IsCompound && !estopActive && b.gate.IsAutoApproveSafe() {
			callID := "hook_" + rawTool + "_" + randHex(4)
			b.recordAndEmitToolStart(*ctx, command, callID, displayTool, rawTool, toolLabel, toolSummary, toolArgs)
			return map[string]any{"allow": true, "read_only_auto": true}
		}
	}

	fhService := ctx.FreeHandSessionID
	if fhService == "" {
		fhService = "freehand"
	}
	cfgVer := ctx.ConfigVersion
	hasPermit := !isCompound && !estopActive && (b.gate.HasSessionPermit(ctx.SessionID, ctx.AccountRevision, rawTool, fhService, &cfgVer) ||
		(rawTool != "bash" && b.gate.HasSessionPermit(ctx.SessionID, ctx.AccountRevision, "bash", fhService, &cfgVer)))
	if hasPermit {
		callID := "hook_" + rawTool + "_" + randHex(4)
		b.recordAndEmitToolStart(*ctx, command, callID, displayTool, rawTool, toolLabel, toolSummary, toolArgs)
		return map[string]any{"allow": true, "session_permit": true}
	}

	permissionID := "perm_bash_" + randHex(6)
	callID := "hook_bash_" + randHex(6)
	digestPayload, _ := json.Marshal(map[string]string{"command": command, "cwd": cwd})
	digestSum := sha256.Sum256(digestPayload)
	digest := hex.EncodeToString(digestSum[:])
	cmdPreview := truncateRunes(strings.TrimSpace(command), 400)
	argsBytes, _ := json.Marshal(toolArgs)
	argsJSON := truncateRunes(string(argsBytes), 1000)

	rec, err := b.gate.CreateApproval(CreateApprovalOpts{
		PermissionID:    permissionID,
		CallID:          callID,
		RunID:           ctx.RunID,
		StageID:         ctx.StageID,
		SessionID:       ctx.SessionID,
		AccountID:       ctx.AccountID,
		AccountRevision: ctx.AccountRevision,
		Executor:        "freehand",
		ServiceInstance: fhService,
		RawToolName:     rawTool,
		Scope:           permScope,
		ArgDigest:       digest,
		ConfigVersion:   ctx.ConfigVersion,
		TTLSec:          b.approvalTTLSec,
		Label:           toolLabel,
		Summary:         toolSummary,
		CommandPreview:  cmdPreview,
		Cwd:             cwd,
		RiskLevel:       riskLevel,
		ArgsJSON:        argsJSON,
	})
	if err != nil {
		return map[string]any{"allow": false, "reason": "create_approval_failed"}
	}

	waiter := make(chan struct{})
	b.mu.Lock()
	b.pendingWaiters[permissionID] = waiter
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pendingWaiters, permissionID)
		b.mu.Unlock()
	}()

	nowMS := b.gate.timeMSFn()
	remainingMS := rec.ExpiresAtMS - nowMS
	if remainingMS < 0 {
		remainingMS = 0
	}
	if b.eventBus != nil {
		_, _ = b.eventBus.Publish("permission.requested", map[string]any{
			"tool_name":       displayTool,
			"raw_tool_name":   rawTool,
			"label":           toolLabel,
			"summary":         toolSummary,
			"args":            toolArgs,
			"scope":           permScope,
			"action_scope":    permScope,
			"command_preview": cmdPreview,
			"cwd":             cwd,
			"risk_level":      riskLevel,
			"is_compound":     isCompound,
			"expires_at_ms":   rec.ExpiresAtMS,
			"remaining_ms":    remainingMS,
		}, EventOpts{
			SessionID:    ctx.SessionID,
			RunID:        ctx.RunID,
			StageID:      ctx.StageID,
			CallID:       callID,
			PermissionID: permissionID,
		})
	}
	if onReq != nil {
		onReq(map[string]any{
			"permission_id":    permissionID,
			"call_id":          callID,
			"run_id":           ctx.RunID,
			"session_id":       ctx.SessionID,
			"account_id":       ctx.AccountID,
			"account_revision": ctx.AccountRevision,
			"config_version":   ctx.ConfigVersion,
			"command":          command,
			"command_preview":  cmdPreview,
			"cwd":              cwd,
			"scope":            permScope,
			"tool_name":        displayTool,
			"raw_tool_name":    rawTool,
			"label":            toolLabel,
			"summary":          toolSummary,
			"risk_level":       riskLevel,
			"is_compound":      isCompound,
			"expires_at_ms":    rec.ExpiresAtMS,
			"remaining_ms":     remainingMS,
		})
	}

	waitStarted := time.Now()
	defer func() {
		waitDur := time.Since(waitStarted)
		if waitDur > 100*time.Millisecond {
			b.mu.Lock()
			b.waitExtByRun[ctx.RunID] += waitDur
			cb := b.onWaitExtended
			b.mu.Unlock()
			if cb != nil {
				cb(ctx.RunID, waitDur)
			}
		}
	}()

	deadline := time.Now().Add(time.Duration(b.approvalTTLSec * float64(time.Second)))
	for {
		if b.gate.IsRunCancelled(ctx.RunID) {
			return map[string]any{"allow": false, "reason": "cancelled"}
		}
		if b.gate.ConsumePermit(permissionID, callID, ctx.RunID, ctx.SessionID) {
			b.recordAndEmitToolStart(*ctx, command, callID, displayTool, rawTool, toolLabel, toolSummary, toolArgs)
			return map[string]any{"allow": true, "permission_id": permissionID}
		}
		pending := b.gate.ListPending(ctx.SessionID, ctx.RunID)
		stillPending := false
		for _, p := range pending {
			if p.PermissionID == permissionID {
				stillPending = true
				break
			}
		}
		if !stillPending {
			reason := "denied"
			if finalRec, ok := b.gate.GetRecord(permissionID); ok && finalRec.Decision != "" {
				reason = finalRec.Decision
			}
			return map[string]any{"allow": false, "reason": reason}
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			denied := false
			sessID := ctx.SessionID
			_, _, _ = b.gate.ResolveDecision(permissionID, ResolveDecisionOpts{
				Approved:  &denied,
				Scope:     "once",
				Resolved:  true,
				SessionID: &sessID,
				Channel:   "timeout",
			})
			if b.eventBus != nil {
				_, _ = b.eventBus.Publish("permission.resolved", map[string]any{
					"decision":  "deny",
					"reason":    "approval_timeout",
					"actor":     "timeout",
					"tool_name": displayTool,
					"label":     toolLabel,
					"summary":   toolSummary,
				}, EventOpts{
					SessionID:    ctx.SessionID,
					RunID:        ctx.RunID,
					StageID:      ctx.StageID,
					CallID:       callID,
					PermissionID: permissionID,
				})
			}
			return map[string]any{"allow": false, "reason": "approval_timeout"}
		}
		waitStep := rem
		if waitStep > 250*time.Millisecond {
			waitStep = 250 * time.Millisecond
		}
		select {
		case <-stopCh:
			return map[string]any{"allow": false, "reason": "bridge_stopped"}
		case <-waiter:
		case <-time.After(waitStep):
		}
	}
}

// ACPTransport defines the low-level JSON-RPC message transport to FreeHand.
type ACPTransport interface {
	SendMessage(payload map[string]any) error
	RecvMessage(ctx context.Context) (map[string]any, error)
	Close() error
}

// SubprocessACPTransport manages `freehand acp` over NDJSON or Content-Length stdio.
type SubprocessACPTransport struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	waitDone chan error
	framing  string
	closed   bool
}

func ResolveFreeHandBinary(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	if envBin := strings.TrimSpace(os.Getenv("PINEA_FREEHAND_BIN")); envBin != "" {
		return envBin
	}
	if p, err := exec.LookPath("freehand"); err == nil && p != "" {
		return p
	}
	if _, err := os.Stat("/root/.pinea/bin/freehand"); err == nil {
		return "/root/.pinea/bin/freehand"
	}
	return DefaultFreeHandBin
}

func NewSubprocessACPTransport(cmdArgs []string, env map[string]string, cwd string) (*SubprocessACPTransport, error) {
	if len(cmdArgs) == 0 {
		return nil, NewHTTPError(502, "acp_error", "empty freehand command")
	}
	framing := "content-length"
	for _, tok := range cmdArgs {
		if strings.ToLower(filepath.Base(tok)) == "freehand" || strings.Contains(strings.ToLower(tok), "freehand") {
			framing = "ndjson"
			break
		}
	}
	// Preserve caller env cleanly while ensuring clean isolated child env passed in `env`.
	envSlice := make([]string, 0, len(env))
	for k, v := range env {
		envSlice = append(envSlice, k+"="+v)
	}
	sort.Strings(envSlice)

	cmd := SpawnManagedCommand(cmdArgs[0], cmdArgs[1:], envSlice, cwd)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, NewHTTPError(502, "acp_error", "stdin pipe failed: "+err.Error())
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, NewHTTPError(502, "acp_error", "stdout pipe failed: "+err.Error())
	}
	if err := cmd.Start(); err != nil {
		return nil, NewHTTPError(502, "acp_error", "spawn freehand acp failed: "+err.Error())
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	return &SubprocessACPTransport{
		cmd:      cmd,
		stdin:    stdinPipe,
		stdout:   bufio.NewReaderSize(stdoutPipe, 64*1024),
		waitDone: waitDone,
		framing:  framing,
	}, nil
}

func (t *SubprocessACPTransport) SendMessage(payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var frame []byte
	if t.framing == "ndjson" {
		frame = append(body, '\n')
	} else {
		hdr := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
		frame = append([]byte(hdr), body...)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.stdin == nil {
		return errors.New("acp transport closed")
	}
	_, err = t.stdin.Write(frame)
	return err
}

func (t *SubprocessACPTransport) RecvMessage(ctx context.Context) (map[string]any, error) {
	type readRes struct {
		msg map[string]any
		err error
	}
	ch := make(chan readRes, 1)
	go func() {
		msg, err := readACPFrame(t.stdout)
		ch <- readRes{msg: msg, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		return res.msg, res.err
	}
}

func readACPFrame(r *bufio.Reader) (map[string]any, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if len(line) == 0 {
				if err == io.EOF {
					return nil, io.EOF
				}
				return nil, err
			}
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			var doc map[string]any
			if jErr := json.Unmarshal([]byte(trimmed), &doc); jErr != nil {
				return nil, jErr
			}
			return doc, nil
		}
		// Content-Length header framing.
		contentLen := -1
		if idx := strings.IndexByte(trimmed, ':'); idx > 0 && strings.EqualFold(strings.TrimSpace(trimmed[:idx]), "content-length") {
			if n, pErr := strconv.Atoi(strings.TrimSpace(trimmed[idx+1:])); pErr == nil {
				contentLen = n
			}
		}
		for {
			hline, hErr := r.ReadString('\n')
			ht := strings.TrimSpace(hline)
			if ht == "" {
				break
			}
			if idx := strings.IndexByte(ht, ':'); idx > 0 && strings.EqualFold(strings.TrimSpace(ht[:idx]), "content-length") {
				if n, pErr := strconv.Atoi(strings.TrimSpace(ht[idx+1:])); pErr == nil {
					contentLen = n
				}
			}
			if hErr != nil {
				break
			}
		}
		if contentLen <= 0 || contentLen > MaxACPFrameBytes {
			return nil, fmt.Errorf("invalid acp frame length: %d", contentLen)
		}
		buf := make([]byte, contentLen)
		if _, rErr := io.ReadFull(r, buf); rErr != nil {
			return nil, rErr
		}
		var doc map[string]any
		if jErr := json.Unmarshal(buf, &doc); jErr != nil {
			return nil, jErr
		}
		return doc, nil
	}
}

func (t *SubprocessACPTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	stdin := t.stdin
	cmd := t.cmd
	waitDone := t.waitDone
	t.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil {
		if waitDone != nil {
			select {
			case <-waitDone:
				return nil
			case <-time.After(300 * time.Millisecond):
			}
		}
		TerminateProcessGroup(cmd, 2*time.Second)
		if waitDone != nil {
			select {
			case <-waitDone:
			case <-time.After(2 * time.Second):
			}
		}
	}
	return nil
}

// ACPTurnResult captures the result of one ACP turn.
type ACPTurnResult struct {
	FreeHandSessionID  string
	Content            string
	StopReason         string
	DelegationReceipt  *DelegationReceipt
	DelegationReceipts []*DelegationReceipt
	Usage              map[string]any
	Cancelled          bool
}

type acpConnection struct {
	transport       ACPTransport
	onNotification  func(method string, params map[string]any)
	onServerRequest func(method string, params map[string]any) (any, error)

	mu      sync.Mutex
	nextID  int
	pending map[int]chan map[string]any
	closed  bool
	doneCh  chan struct{}
}

func newACPConnection(
	transport ACPTransport,
	onNotification func(method string, params map[string]any),
	onServerRequest func(method string, params map[string]any) (any, error),
) *acpConnection {
	c := &acpConnection{
		transport:       transport,
		onNotification:  onNotification,
		onServerRequest: onServerRequest,
		nextID:          1,
		pending:         make(map[int]chan map[string]any),
		doneCh:          make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *acpConnection) readLoop() {
	defer close(c.doneCh)
	for {
		msg, err := c.transport.RecvMessage(context.Background())
		if err != nil || msg == nil {
			c.failAllPending("acp transport closed")
			return
		}
		method, hasMethod := msg["method"].(string)
		rawID, hasID := msg["id"]
		if !hasMethod && hasID {
			idNum, ok := toInt(rawID)
			if !ok {
				continue
			}
			c.mu.Lock()
			ch := c.pending[idNum]
			delete(c.pending, idNum)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		if hasMethod && !hasID {
			params, _ := msg["params"].(map[string]any)
			if params == nil {
				params = map[string]any{}
			}
			if c.onNotification != nil {
				c.onNotification(method, params)
			}
			continue
		}
		if hasMethod && hasID {
			params, _ := msg["params"].(map[string]any)
			if params == nil {
				params = map[string]any{}
			}
			if c.onServerRequest == nil {
				_ = c.transport.SendMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"error":   map[string]any{"code": -32601, "message": "unsupported request: " + method},
				})
				continue
			}
			res, rErr := c.onServerRequest(method, params)
			if rErr != nil {
				_ = c.transport.SendMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"error":   map[string]any{"code": -32000, "message": rErr.Error()},
				})
			} else {
				_ = c.transport.SendMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"result":  res,
				})
			}
		}
	}
}

func (c *acpConnection) failAllPending(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	for id, ch := range c.pending {
		ch <- map[string]any{"error": map[string]any{"code": -32099, "message": reason}}
		delete(c.pending, id)
	}
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

func (c *acpConnection) Request(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, NewHTTPError(502, "acp_error", "acp connection closed")
	}
	id := c.nextID
	c.nextID++
	ch := make(chan map[string]any, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	if params == nil {
		params = map[string]any{}
	}
	if err := c.transport.SendMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, NewHTTPError(502, "acp_error", "acp write error: "+err.Error())
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, NewHTTPError(502, "acp_error", "acp request timed out waiting for "+method)
	case resp := <-ch:
		if errObj, ok := resp["error"].(map[string]any); ok {
			msg := fmt.Sprint(errObj["message"])
			return nil, NewHTTPError(502, "acp_error", msg)
		}
		res, _ := resp["result"].(map[string]any)
		if res == nil {
			res = map[string]any{}
		}
		return res, nil
	}
}

func (c *acpConnection) Notify(method string, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	return c.transport.SendMessage(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *acpConnection) Close() {
	c.failAllPending("closed")
	_ = c.transport.Close()
	select {
	case <-c.doneCh:
	case <-time.After(1 * time.Second):
	}
}

type mcpTokenEntry struct {
	RunID        string
	SessionID    string
	AllowedTools map[string]bool
	ExpiresAt    time.Time
}

// ACPTransportFactory allows tests to inject mock stdio/in-memory ACP transports.
type ACPTransportFactory func(cmdArgs []string, env map[string]string, cwd string) (ACPTransport, error)

// FreeHandACPClient runs bounded coordinator/summary turns via FreeHand ACP stdio.
type FreeHandACPClient struct {
	mu               sync.Mutex
	dataDir          string
	accounts         *AccountManager
	scheduler        *MemoryScheduler
	gate             *ApprovalGate
	eventBus         *EventBus
	skillsMgr        *SkillsManager
	toolsSvc         *ToolsService
	deviceMCPURL     string
	freehandCmd      []string
	managedHooksDir  string
	workspaceRoot    string
	pythonExe        string
	transportFactory ACPTransportFactory

	Ledger     *HandoverLedger
	HookBridge *PreBashHookBridge

	mcpTokens             map[string]mcpTokenEntry
	activeConns           map[string]*acpConnection
	activeFreeHandSession map[string]string
	activeCancelFns       map[string]context.CancelFunc
	verifiedArtifacts     *HookArtifacts
}

func NewFreeHandACPClient(
	dataDir string,
	accounts *AccountManager,
	scheduler *MemoryScheduler,
	gate *ApprovalGate,
	eventBus *EventBus,
	skillsMgr *SkillsManager,
	toolsSvc *ToolsService,
	freehandBin string,
	deviceMCPURL string,
	workspaceRoot string,
	timeMSFn func() int64,
) *FreeHandACPClient {
	if timeMSFn == nil {
		timeMSFn = NowMS
	}
	bin := ResolveFreeHandBinary(freehandBin)
	managedDir := filepath.Join(dataDir, "managed_hooks")
	socksDir := filepath.Join(dataDir, "sockets")
	pyExe := "python3"
	if p, err := exec.LookPath("python3"); err == nil && p != "" {
		pyExe = p
	}
	if strings.TrimSpace(deviceMCPURL) == "" {
		deviceMCPURL = "http://127.0.0.1:8080/mcp"
	}
	c := &FreeHandACPClient{
		dataDir:               dataDir,
		accounts:              accounts,
		scheduler:             scheduler,
		gate:                  gate,
		eventBus:              eventBus,
		skillsMgr:             skillsMgr,
		toolsSvc:              toolsSvc,
		deviceMCPURL:          deviceMCPURL,
		freehandCmd:           []string{bin, "acp"},
		managedHooksDir:       managedDir,
		workspaceRoot:         workspaceRoot,
		pythonExe:             pyExe,
		Ledger:                NewHandoverLedger(filepath.Join(dataDir, "handover_ledger.json"), timeMSFn),
		HookBridge:            NewPreBashHookBridge(gate, eventBus, socksDir, DefaultHookTimeoutSec, 60.0),
		mcpTokens:             make(map[string]mcpTokenEntry),
		activeConns:           make(map[string]*acpConnection),
		activeFreeHandSession: make(map[string]string),
		activeCancelFns:       make(map[string]context.CancelFunc),
	}
	c.HookBridge.SetOnWaitExtended(func(runID string, _ time.Duration) {
		// Wait extension is drained inside run loop; notification is handled via WaitExt.
		_ = runID
	})
	return c
}

func (c *FreeHandACPClient) SetDeviceMCPURL(u string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.TrimSpace(u) != "" {
		c.deviceMCPURL = strings.TrimSpace(u)
	}
}

func (c *FreeHandACPClient) SetTransportFactory(fn ACPTransportFactory) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.transportFactory = fn
}

func (c *FreeHandACPClient) IssueMCPToken(runID, sessionID string, allowedTools []string, ttlSec float64) string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := "mcp_" + hex.EncodeToString(b)
	allowSet := make(map[string]bool, len(allowedTools))
	for _, t := range allowedTools {
		allowSet[t] = true
	}
	if ttlSec < 30 {
		ttlSec = 30
	}
	c.mu.Lock()
	c.mcpTokens[tok] = mcpTokenEntry{
		RunID:        runID,
		SessionID:    sessionID,
		AllowedTools: allowSet,
		ExpiresAt:    time.Now().Add(time.Duration(ttlSec * float64(time.Second))),
	}
	c.mu.Unlock()
	return tok
}

func (c *FreeHandACPClient) ValidateMCPToken(tok, toolName string) (runID, sessionID string, ok bool) {
	c.mu.Lock()
	entry, exists := c.mcpTokens[tok]
	if !exists {
		c.mu.Unlock()
		return "", "", false
	}
	if time.Now().After(entry.ExpiresAt) {
		delete(c.mcpTokens, tok)
		c.mu.Unlock()
		return "", "", false
	}
	c.mu.Unlock()
	if toolName != "" && !entry.AllowedTools[toolName] {
		return "", "", false
	}
	return entry.RunID, entry.SessionID, true
}

func (c *FreeHandACPClient) RevokeMCPTokensForRun(runID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for tok, entry := range c.mcpTokens {
		if entry.RunID == runID {
			delete(c.mcpTokens, tok)
		}
	}
}

func (c *FreeHandACPClient) EnsureVerifiedHooks(workspaceDir string, forceRegenerate bool) (HookArtifacts, error) {
	c.mu.Lock()
	art := c.verifiedArtifacts
	c.mu.Unlock()
	ws := workspaceDir
	if ws == "" {
		ws = c.workspaceRoot
	}
	if art == nil || forceRegenerate {
		generated, err := GeneratePreBashHookArtifacts(c.managedHooksDir, DefaultHookTimeoutSec, c.pythonExe)
		if err != nil {
			return HookArtifacts{}, err
		}
		art = &generated
		c.mu.Lock()
		c.verifiedArtifacts = art
		c.mu.Unlock()
	}
	if err := VerifyPreBashHookArtifacts(*art, ws); err != nil {
		return HookArtifacts{}, err
	}
	return *art, nil
}

func (c *FreeHandACPClient) BuildFreeHandEnv(accountID, bindingID string, authGeneration int, art HookArtifacts, reasoningEffort string) (map[string]string, error) {
	envSlice, err := c.accounts.BuildCleanEnv(accountID, bindingID)
	if err != nil {
		return nil, err
	}
	env := make(map[string]string, len(envSlice)+8)
	for _, kv := range envSlice {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	safeAcc := SanitizeAccountID(accountID)
	fhHome := filepath.Join(c.dataDir, "accounts", safeAcc, "freehand", fmt.Sprintf("gen_%d", authGeneration))
	if err := os.MkdirAll(fhHome, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(fhHome, 0o700)
	if c.skillsMgr != nil {
		_, _ = c.skillsMgr.SyncToFreehandHome(fhHome)
	}

	var hookCfg map[string]any
	if raw, err := os.ReadFile(art.ConfigPath); err == nil {
		_ = json.Unmarshal(raw, &hookCfg)
	}
	eff := strings.TrimSpace(reasoningEffort)
	if eff == "" {
		eff = "low"
	}
	configData := map[string]any{
		"hooks":                   hookCfg["hooks"],
		"max_turns":               0,
		"reasoning_effort":        eff,
		"stream_idle_timeout_ms":  30000,
		"request_max_retries":     4,
		"stream_max_retries":      4,
	}

	acc, accOK := c.accounts.GetAccount(accountID)
	var binding *BindingEntry
	if accOK && acc != nil {
		if bindingID != "" {
			binding = acc.GetBinding(bindingID)
		} else {
			binding = acc.ExecutionBinding()
		}
	}
	if binding != nil {
		prov, err := mapFreeHandProvider(binding.Provider, binding.Protocol)
		if err != nil {
			return nil, err
		}
		configData["provider"] = prov
		if model := strings.TrimSpace(binding.Model); model != "" {
			configData["model"] = model
		}
		if base := strings.TrimSpace(binding.BaseURL); base != "" {
			configData["api_base"] = base
		}
		if key := strings.TrimSpace(binding.APIKey); key != "" {
			configData["auth"] = "api_key"
			configData["api_key_env"] = "PINEA_FREEHAND_API_KEY"
			env["PINEA_FREEHAND_API_KEY"] = key
		}
		if len(binding.ExtraHeaders) > 0 {
			hdrs, _ := json.Marshal(binding.ExtraHeaders)
			env["PINEA_FREEHAND_EXTRA_HEADERS"] = string(hdrs)
		}
	}

	cfgPath := filepath.Join(fhHome, "config.json")
	if err := atomicWriteJSON(cfgPath, configData, 0o600); err != nil {
		return nil, err
	}
	env["FREEHAND_HOME"] = fhHome
	env["FREEHAND_CONFIG"] = cfgPath
	env["PINEA_FREEHAND_PROVIDER"] = fmt.Sprint(configData["provider"])
	for k, v := range c.HookBridge.HookEnv() {
		env[k] = v
	}
	return env, nil
}

func (c *FreeHandACPClient) BuildMCPServersPayload(runID, sessionID string, allowedTools []string, includeDelegateTask bool, ttlSec float64) []map[string]any {
	effTools := make([]string, 0, len(allowedTools)+1)
	for _, t := range allowedTools {
		if t != InternalDelegationTool {
			effTools = append(effTools, t)
		}
	}
	if includeDelegateTask {
		effTools = append(effTools, InternalDelegationTool)
	}
	tok := c.IssueMCPToken(runID, sessionID, effTools, ttlSec)
	servers := []map[string]any{
		{
			"name": "pinea_device",
			"type": "http",
			"url":  c.deviceMCPURL,
			"headers": []map[string]string{
				{"name": "Authorization", "value": "Bearer " + tok},
			},
		},
	}
	if c.toolsSvc != nil {
		for _, srv := range c.toolsSvc.ListEnabledServersRaw() {
			if srv.Name == "" || srv.URL == "" || srv.Name == "pinea_device" {
				continue
			}
			var hdrs []map[string]string
			for k, v := range srv.Headers {
				hdrs = append(hdrs, map[string]string{"name": k, "value": v})
			}
			servers = append(servers, map[string]any{
				"name":    srv.Name,
				"type":    "http",
				"url":     srv.URL,
				"headers": hdrs,
			})
		}
	}
	return servers
}

type RunCoordinatorTurnOpts struct {
	RunID               string
	SessionID           string
	AccountID           string
	BindingID           string
	AccountRevision     int
	AuthGeneration      int
	PromptText          string
	WorkspaceCWD        string
	StageID             string
	FreeHandSessionID   string
	AllowedTools        []string
	IncludeDelegateTask bool
	EligibleExecutors   []EligibleExecutor
	Budget              *DelegationBudget
	TimeoutSec          float64
	ReasoningEffort     string
	PromptBlocks        []map[string]any
	OnDelta             func(string)
}

func (c *FreeHandACPClient) RunCoordinatorTurn(opts RunCoordinatorTurnOpts) (*ACPTurnResult, error) {
	if opts.StageID == "" {
		opts.StageID = "coordinator"
	}
	if opts.TimeoutSec <= 0 {
		opts.TimeoutSec = 120.0
	}
	if len(opts.AllowedTools) == 0 {
		opts.AllowedTools = DeviceMCPTools
	}
	resolvedCWD := strings.TrimSpace(opts.WorkspaceCWD)
	if resolvedCWD == "" {
		resolvedCWD = c.workspaceRoot
	}
	if resolvedCWD == "" {
		resolvedCWD, _ = os.Getwd()
	}

	art, err := c.EnsureVerifiedHooks(resolvedCWD, false)
	if err != nil {
		return nil, err
	}
	if _, err := c.HookBridge.Start(); err != nil {
		return nil, NewHTTPError(502, "acp_error", "failed to start pre_bash bridge: "+err.Error())
	}

	c.Ledger.InitRun(opts.RunID, opts.SessionID, opts.AccountID, opts.BindingID, opts.Budget)
	if len(opts.EligibleExecutors) > 0 {
		c.Ledger.RegisterEligibleExecutors(opts.RunID, opts.EligibleExecutors)
	}

	env, err := c.BuildFreeHandEnv(opts.AccountID, opts.BindingID, opts.AuthGeneration, art, opts.ReasoningEffort)
	if err != nil {
		return nil, err
	}

	var wireBlocks []map[string]any
	if len(opts.PromptBlocks) > 0 {
		for _, blk := range opts.PromptBlocks {
			btype := fmt.Sprint(blk["type"])
			if btype == "image" {
				wireBlocks = append(wireBlocks, blk)
			} else if txt, _ := blk["text"].(string); txt != "" {
				wireBlocks = append(wireBlocks, map[string]any{"type": "text", "text": txt})
			}
		}
	} else {
		wireBlocks = []map[string]any{{"type": "text", "text": opts.PromptText}}
	}
	hasImages := false
	for _, b := range wireBlocks {
		if b["type"] == "image" {
			hasImages = true
			break
		}
	}

	ownerID := fmt.Sprintf("freehand:%s:%s", opts.RunID, opts.StageID)
	waitTimeout := 30 * time.Second
	if opts.TimeoutSec < 30 {
		waitTimeout = time.Duration(opts.TimeoutSec * float64(time.Second))
	}
	lease := c.scheduler.AcquireHeavySlot(ownerID, opts.RunID, opts.StageID, "freehand", waitTimeout)
	if lease == nil {
		return nil, NewHTTPError(503, "scheduler_busy", "unable to acquire heavy slot for FreeHand")
	}
	defer c.scheduler.ReleaseHeavySlot(ownerID)

	c.HookBridge.SetActiveContext(opts.RunID, opts.SessionID, opts.AccountID, opts.AccountRevision, opts.StageID, opts.FreeHandSessionID)
	defer c.HookBridge.ClearActiveContext()
	defer c.RevokeMCPTokensForRun(opts.RunID)

	var collected strings.Builder
	var collectedMu sync.Mutex
	var delegationHolder []*DelegationReceipt

	onNotif := func(method string, params map[string]any) {
		if method != "session/update" {
			return
		}
		delta, _ := params["text"].(string)
		if delta == "" {
			delta, _ = params["delta"].(string)
		}
		if delta == "" {
			if upd, ok := params["update"].(map[string]any); ok {
				updType, _ := upd["sessionUpdate"].(string)
				contentObj, _ := upd["content"].(map[string]any)
				switch updType {
				case "agent_message_chunk":
					if contentObj != nil && contentObj["type"] == "text" {
						delta, _ = contentObj["text"].(string)
					}
				case "agent_thought_chunk":
					thought := ""
					if contentObj != nil {
						thought, _ = contentObj["text"].(string)
					} else {
						thought, _ = upd["text"].(string)
					}
					if thought != "" && c.eventBus != nil {
						_, _ = c.eventBus.Publish("agent.thinking", map[string]any{"delta": thought}, EventOpts{
							SessionID: opts.SessionID, RunID: opts.RunID, StageID: opts.StageID,
						})
					}
				}
			}
		}
		if delta != "" {
			collectedMu.Lock()
			collected.WriteString(delta)
			collectedMu.Unlock()
			if opts.OnDelta != nil {
				opts.OnDelta(delta)
			}
			if c.eventBus != nil {
				_, _ = c.eventBus.Publish("message.delta", map[string]any{"delta": delta}, EventOpts{
					SessionID: opts.SessionID, RunID: opts.RunID, StageID: opts.StageID,
				})
			}
		}
	}

	onSrvReq := func(method string, params map[string]any) (any, error) {
		if (method == "tools/call" && params["name"] == InternalDelegationTool) || method == "internal/delegate_task" {
			if !opts.IncludeDelegateTask {
				return nil, NewDomainError(ErrScopeDenied, "delegate_task is disabled in summary-only mode")
			}
			args := params
			if nested, ok := params["arguments"].(map[string]any); ok {
				args = nested
			}
			callID, _ := args["call_id"].(string)
			if callID == "" {
				callID, _ = params["call_id"].(string)
			}
			if callID == "" {
				callID = "call_" + randHex(4)
			}
			reqBid, _ := args["binding_id"].(string)
			reqBack, _ := args["target_backend"].(string)
			if reqBack == "" {
				reqBack, _ = args["backend"].(string)
			}
			var atts []string
			if rawAtts, ok := args["attachments"].([]any); ok {
				for _, a := range rawAtts {
					atts = append(atts, fmt.Sprint(a))
				}
			}
			rec, rErr := c.Ledger.RecordDelegation(opts.RunID, callID, reqBack, reqBid, fmt.Sprint(args["task"]), atts)
			if rErr != nil {
				return nil, rErr
			}
			collectedMu.Lock()
			delegationHolder = append(delegationHolder, rec)
			collectedMu.Unlock()
			if c.eventBus != nil {
				b, _ := json.Marshal(rec)
				var rm map[string]any
				_ = json.Unmarshal(b, &rm)
				_, _ = c.eventBus.Publish("delegation.accepted", rm, EventOpts{
					SessionID:    opts.SessionID,
					RunID:        opts.RunID,
					StageID:      opts.StageID,
					DelegationID: rec.DelegationID,
					CallID:       callID,
				})
			}
			return map[string]any{
				"delegation_id": rec.DelegationID,
				"status":        rec.Status,
				"handover":      "pending_coordinator_exit",
			}, nil
		}
		return nil, NewHTTPError(502, "acp_error", "unsupported ACP client callback: "+method)
	}

	c.mu.Lock()
	tf := c.transportFactory
	cmdArgs := append([]string(nil), c.freehandCmd...)
	c.mu.Unlock()

	var transport ACPTransport
	if tf != nil {
		transport, err = tf(cmdArgs, env, resolvedCWD)
	} else {
		transport, err = NewSubprocessACPTransport(cmdArgs, env, resolvedCWD)
	}
	if err != nil {
		return nil, err
	}

	conn := newACPConnection(transport, onNotif, onSrvReq)
	c.mu.Lock()
	c.activeConns[opts.RunID] = conn
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.activeConns, opts.RunID)
		delete(c.activeFreeHandSession, opts.RunID)
		delete(c.activeCancelFns, opts.RunID)
		c.mu.Unlock()
		conn.Close()
	}()

	initTimeout := 15 * time.Second
	if opts.TimeoutSec < 15 {
		initTimeout = time.Duration(opts.TimeoutSec * float64(time.Second))
	}
	initCtx, initCancel := context.WithTimeout(context.Background(), initTimeout)
	initRes, err := conn.Request(initCtx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "pinea-device", "version": "2.0.0"},
	})
	initCancel()
	if err != nil {
		return nil, err
	}

	if hasImages {
		if ac, ok := initRes["agentCapabilities"].(map[string]any); ok {
			if pc, ok := ac["promptCapabilities"].(map[string]any); ok {
				if imgOK, exists := pc["image"].(bool); exists && !imgOK {
					return nil, NewDomainError(ErrBackendIncompatible, "ACP peer does not support image content blocks")
				}
			}
		}
	}

	mcpServers := c.BuildMCPServersPayload(opts.RunID, opts.SessionID, opts.AllowedTools, opts.IncludeDelegateTask, opts.TimeoutSec+30.0)
	sessTimeout := 20 * time.Second
	if opts.TimeoutSec < 20 {
		sessTimeout = time.Duration(opts.TimeoutSec * float64(time.Second))
	}
	sessCtx, sessCancel := context.WithTimeout(context.Background(), sessTimeout)
	var sessRes map[string]any
	resolvedFHSID := opts.FreeHandSessionID
	if resolvedFHSID != "" {
		sessRes, err = conn.Request(sessCtx, "session/load", map[string]any{
			"sessionId":  resolvedFHSID,
			"cwd":        resolvedCWD,
			"mcpServers": mcpServers,
		})
	} else {
		sessRes, err = conn.Request(sessCtx, "session/new", map[string]any{
			"cwd":        resolvedCWD,
			"mcpServers": mcpServers,
		})
	}
	sessCancel()
	if err != nil {
		return nil, err
	}
	if sid, _ := sessRes["sessionId"].(string); sid != "" {
		resolvedFHSID = sid
	}
	if resolvedFHSID == "" {
		resolvedFHSID = "fh_" + randHex(6)
	}

	c.Ledger.SetFreeHandSession(opts.RunID, resolvedFHSID, resolvedCWD)
	c.HookBridge.SetActiveContext(opts.RunID, opts.SessionID, opts.AccountID, opts.AccountRevision, opts.StageID, resolvedFHSID)
	c.mu.Lock()
	c.activeFreeHandSession[opts.RunID] = resolvedFHSID
	c.mu.Unlock()

	// Dynamic deadline loop: pauses deadline countdown while human approval is pending.
	promptCtx, promptCancel := context.WithCancel(context.Background())
	c.mu.Lock()
	c.activeCancelFns[opts.RunID] = promptCancel
	c.mu.Unlock()
	defer promptCancel()

	type promptOut struct {
		res map[string]any
		err error
	}
	outCh := make(chan promptOut, 1)
	go func() {
		r, e := conn.Request(promptCtx, "session/prompt", map[string]any{
			"sessionId": resolvedFHSID,
			"prompt":    wireBlocks,
		})
		outCh <- promptOut{res: r, err: e}
	}()

	deadline := time.Now().Add(time.Duration(opts.TimeoutSec * float64(time.Second)))
	var promptRes map[string]any
	for {
		ext := c.HookBridge.DrainWaitExtension(opts.RunID)
		if ext > 0 {
			deadline = deadline.Add(ext)
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			_ = conn.Notify("session/cancel", map[string]any{"sessionId": resolvedFHSID})
			promptCancel()
			return nil, NewHTTPError(502, "acp_error", "acp request timed out waiting for session/prompt")
		}
		step := rem
		if step > 250*time.Millisecond {
			step = 250 * time.Millisecond
		}
		select {
		case po := <-outCh:
			if po.err != nil {
				return nil, po.err
			}
			promptRes = po.res
			goto PROMPT_DONE
		case <-time.After(step):
		}
	}

PROMPT_DONE:
	stopReason, _ := promptRes["stopReason"].(string)
	if stopReason == "" {
		stopReason = "end_turn"
	}
	cancelled := stopReason == "cancelled" || c.gate.IsRunCancelled(opts.RunID)
	finalText, _ := promptRes["text"].(string)
	if finalText == "" {
		collectedMu.Lock()
		finalText = collected.String()
		collectedMu.Unlock()
	}

	if !cancelled && opts.IncludeDelegateTask && !c.Ledger.HasPendingReceipts(opts.RunID) {
		if dArg, ok := promptRes["delegation"].(map[string]any); ok {
			collectedMu.Lock()
			emptyHolder := len(delegationHolder) == 0
			collectedMu.Unlock()
			if emptyHolder {
				callID, _ := dArg["call_id"].(string)
				if callID == "" {
					callID = "call_" + randHex(4)
				}
				var atts []string
				if rawAtts, ok := dArg["attachments"].([]any); ok {
					for _, a := range rawAtts {
						atts = append(atts, fmt.Sprint(a))
					}
				}
				tbStr, _ := dArg["target_backend"].(string)
				bidStr, _ := dArg["binding_id"].(string)
				taskStr, _ := dArg["task"].(string)
				rec, rErr := c.Ledger.RecordDelegation(
					opts.RunID,
					callID,
					tbStr,
					bidStr,
					taskStr,
					atts,
				)
				if rErr == nil {
					delegationHolder = append(delegationHolder, rec)
				}
			}
		}
	}

	var claimed []*DelegationReceipt
	if !cancelled {
		claimed = c.Ledger.ClaimPendingDelegations(opts.RunID)
	}
	var firstClaim *DelegationReceipt
	if len(claimed) > 0 {
		firstClaim = claimed[0]
	}
	usage, _ := promptRes["usage"].(map[string]any)
	return &ACPTurnResult{
		FreeHandSessionID:  resolvedFHSID,
		Content:            finalText,
		StopReason:         stopReason,
		DelegationReceipt:  firstClaim,
		DelegationReceipts: claimed,
		Usage:              usage,
		Cancelled:          cancelled,
	}, nil
}

func (c *FreeHandACPClient) RetrySummary(runID, promptText string, receipts []*DelegationReceipt, timeoutSec float64) (*ACPTurnResult, error) {
	st := c.Ledger.GetRun(runID)
	if st == nil {
		return nil, NewHTTPError(400, "invalid_payload", "unknown run_id for retry_summary: "+runID)
	}
	acc, ok := c.accounts.GetAccount(st.CoordinatorAccountID)
	if !ok || acc == nil {
		return nil, NewHTTPError(404, "account_not_found", "coordinator account unavailable for summary retry")
	}
	var parts []string
	parts = append(parts, promptText)
	for _, r := range receipts {
		if r == nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("[Delegation %s (%s) status=%s]\n%s", r.DelegationID, r.TargetBackend, r.Status, r.ResultSummary))
	}
	summaryPrompt := strings.Join(parts, "\n\n")
	if timeoutSec <= 0 {
		timeoutSec = 60.0
	}
	return c.RunCoordinatorTurn(RunCoordinatorTurnOpts{
		RunID:               runID,
		SessionID:           st.SessionID,
		AccountID:           st.CoordinatorAccountID,
		BindingID:           st.CoordinatorBindingID,
		AccountRevision:     acc.AccountRevision,
		AuthGeneration:      acc.AuthGeneration,
		PromptText:          summaryPrompt,
		WorkspaceCWD:        st.WorkspaceCWD,
		StageID:             "summary",
		FreeHandSessionID:   st.FreeHandSessionID,
		AllowedTools:        []string{"capture_screen", "get_status", "wait"},
		IncludeDelegateTask: false,
		TimeoutSec:          timeoutSec,
	})
}

func (c *FreeHandACPClient) CancelRun(runID string) bool {
	c.mu.Lock()
	conn := c.activeConns[runID]
	fhSID := c.activeFreeHandSession[runID]
	cancelFn := c.activeCancelFns[runID]
	c.mu.Unlock()
	if conn == nil {
		return false
	}
	if fhSID != "" {
		_ = conn.Notify("session/cancel", map[string]any{"sessionId": fhSID})
	}
	if cancelFn != nil {
		cancelFn()
	}
	return true
}

func isValidProtocolStr(p string) bool {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "openai_chat", "openai_responses", "anthropic", "gemini_native", "opencode_server":
		return true
	default:
		return false
	}
}
