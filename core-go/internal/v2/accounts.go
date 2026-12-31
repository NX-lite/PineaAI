package v2

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/config"
)

var (
	safeAccountIDRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	mapTicketRe     = regexp.MustCompile(`^mbp2_[A-Za-z0-9_\-]{8,256}$`)
)

type ProviderPreset struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	Badge              string   `json:"badge"`
	SupportsRouter     bool     `json:"supports_router"`
	DefaultProtocol    string   `json:"default_protocol"`
	Protocols          []string `json:"protocols"`
	DefaultBaseURL     string   `json:"default_base_url"`
	DefaultModel       string   `json:"default_model"`
	Models             []string `json:"models"`
	AuthModes          []string `json:"auth_modes"`
	NeedsAPIKey        bool     `json:"needs_api_key"`
	NeedsBaseURL       bool     `json:"needs_base_url"`
	ZenBaseURL         string   `json:"zen_base_url"`
	DefaultRegion      string   `json:"default_region"`
	SubProviders       []string `json:"sub_providers"`
	DefaultSubProvider string   `json:"default_sub_provider"`
}

func V2ProviderPresets() []ProviderPreset {
	specs := config.ProviderSpecs()
	out := make([]ProviderPreset, 0, len(specs)+1)
	hasOpenRouter := false
	for _, s := range specs {
		if s.ID == "openrouter" {
			hasOpenRouter = true
		}
		out = append(out, ProviderPreset{
			ID:                 s.ID,
			Label:              s.Label,
			Badge:              s.Badge,
			SupportsRouter:     s.SupportsRouter,
			DefaultProtocol:    s.DefaultProtocol,
			Protocols:          append([]string{}, s.Protocols...),
			DefaultBaseURL:     s.DefaultBaseURL,
			DefaultModel:       s.DefaultModel,
			Models:             append([]string{}, s.Models...),
			AuthModes:          append([]string{}, s.AuthModes...),
			NeedsAPIKey:        s.NeedsAPIKey,
			NeedsBaseURL:       s.NeedsBaseURL,
			ZenBaseURL:         s.ZenBaseURL,
			DefaultRegion:      s.DefaultRegion,
			SubProviders:       append([]string{}, s.SubProviders...),
			DefaultSubProvider: s.DefaultSubProvider,
		})
	}
	if !hasOpenRouter {
		out = append(out, ProviderPreset{
			ID:              "openrouter",
			Label:           "OpenRouter",
			Badge:           "Router",
			SupportsRouter:  true,
			DefaultProtocol: "openai_chat",
			Protocols:       []string{"openai_chat"},
			DefaultBaseURL:  "https://openrouter.ai/api/v1",
			DefaultModel:    "openai/gpt-4o-mini",
			Models:          []string{"openai/gpt-4o-mini", "openai/gpt-4.1", "anthropic/claude-sonnet-4-5", "google/gemini-2.5-flash", "deepseek/deepseek-chat"},
			AuthModes:       []string{"api_key"},
			NeedsAPIKey:     true,
			NeedsBaseURL:    false,
		})
	}
	return out
}

func GetProviderPreset(provider string) (ProviderPreset, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	for _, pr := range V2ProviderPresets() {
		if pr.ID == p {
			return pr, true
		}
	}
	return ProviderPreset{}, false
}

func SanitizeAccountID(id string) string {
	cleaned := strings.Trim(safeAccountIDRe.ReplaceAllString(strings.TrimSpace(id), "_"), "._-")
	if cleaned == "" {
		return "default"
	}
	if len(cleaned) > 64 {
		cleaned = cleaned[:64]
	}
	return cleaned
}

type ProxyConfig struct {
	Enabled  bool   `json:"enabled"`
	ProxyURL string `json:"proxy_url"`
	NoProxy  string `json:"no_proxy"`
}

func (p ProxyConfig) EffectiveProxyURL() string {
	if !p.Enabled {
		return ""
	}
	return strings.TrimSpace(p.ProxyURL)
}

type RoleRef struct {
	AccountID string `json:"account_id"`
	BindingID string `json:"binding_id"`
}

type BindingEntry struct {
	BindingID        string            `json:"binding_id"`
	Role             string            `json:"role"`
	Provider         string            `json:"provider"`
	Protocol         string            `json:"protocol"`
	AuthMode         string            `json:"auth_mode"`
	BaseURL          string            `json:"base_url"`
	Model            string            `json:"model"`
	APIKey           string            `json:"api_key"`
	SubProvider      string            `json:"sub_provider"`
	Region           string            `json:"region"`
	CLIPath          string            `json:"cli_path"`
	OpenCodeProvider string            `json:"opencode_provider"`
	ExtraHeaders     map[string]string `json:"extra_headers"`
	ModelAliases     map[string]string `json:"model_aliases"`
	FreeHandHome     string            `json:"freehand_home"`
	CodexHome        string            `json:"codex_home"`
	HermesHome       string            `json:"hermes_home"`
	MapStateDir      string            `json:"map_state_dir"`
	AuthGeneration   int               `json:"auth_generation"`
	ApprovalStatus   ApprovalStatus    `json:"approval_status"`
	LoggedIn         bool              `json:"logged_in"`
	BillingMode      string            `json:"billing_mode"`
	Source           string            `json:"source"`
	UpdatedAt        string            `json:"updated_at"`
}

func (b *BindingEntry) NormalizeDefaults() {
	b.Provider = strings.ToLower(strings.TrimSpace(b.Provider))
	if pr, ok := GetProviderPreset(b.Provider); ok {
		if b.Protocol == "" {
			b.Protocol = pr.DefaultProtocol
		}
		if b.AuthMode == "" && len(pr.AuthModes) > 0 {
			b.AuthMode = pr.AuthModes[0]
		}
		if b.BaseURL == "" && b.Protocol != "cli" {
			b.BaseURL = pr.DefaultBaseURL
		}
		if b.Model == "" {
			b.Model = pr.DefaultModel
		}
		if b.SubProvider == "" && pr.DefaultSubProvider != "" {
			b.SubProvider = pr.DefaultSubProvider
		}
		if b.Region == "" && pr.DefaultRegion != "" {
			b.Region = pr.DefaultRegion
		}
	}
	if b.Role == "" {
		b.Role = "executor"
	}
	if b.AuthGeneration <= 0 {
		b.AuthGeneration = 1
	}
	if b.ApprovalStatus == "" {
		b.ApprovalStatus = ApprovalUnverified
	}
	if b.BillingMode == "" {
		b.BillingMode = "unknown"
	}
	if b.ExtraHeaders == nil {
		b.ExtraHeaders = map[string]string{}
	}
	if b.ModelAliases == nil {
		b.ModelAliases = map[string]string{}
	}
	if b.UpdatedAt == "" {
		b.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
}

func (b BindingEntry) Redact() map[string]any {
	hasSecret, hint := config.RedactSecret(b.APIKey)
	return map[string]any{
		"binding_id":        b.BindingID,
		"role":              b.Role,
		"provider":          b.Provider,
		"protocol":          b.Protocol,
		"auth_mode":         b.AuthMode,
		"base_url":          b.BaseURL,
		"model":             b.Model,
		"sub_provider":      b.SubProvider,
		"region":            b.Region,
		"cli_path":          b.CLIPath,
		"opencode_provider": b.OpenCodeProvider,
		"extra_headers":     cloneMapStr(b.ExtraHeaders),
		"model_aliases":     cloneMapStr(b.ModelAliases),
		"auth_generation":   b.AuthGeneration,
		"approval_status":   string(b.ApprovalStatus),
		"logged_in":         b.LoggedIn,
		"billing_mode":      b.BillingMode,
		"has_secret":        hasSecret,
		"secret_hint":       hint,
		"source":            b.Source,
		"updated_at":        b.UpdatedAt,
	}
}

type Account struct {
	AccountID            string         `json:"account_id"`
	Name                 string         `json:"name"`
	Provider             string         `json:"provider"`
	CoordinatorBindingID string         `json:"coordinator_binding_id"`
	ExecutionBindingID   string         `json:"execution_binding_id"`
	Bindings             []BindingEntry `json:"bindings"`
	AccountRevision      int            `json:"account_revision"`
	AuthGeneration       int            `json:"auth_generation"`
	ApprovalStatus       ApprovalStatus `json:"approval_status"`
	Source               string         `json:"source"`
	UpdatedAt            string         `json:"updated_at"`
}

func (a Account) Clone() Account {
	cp := a
	cp.Bindings = make([]BindingEntry, len(a.Bindings))
	for i, b := range a.Bindings {
		b.ExtraHeaders = cloneMapStr(b.ExtraHeaders)
		b.ModelAliases = cloneMapStr(b.ModelAliases)
		cp.Bindings[i] = b
	}
	return cp
}

func (a *Account) GetBinding(bindingID string) *BindingEntry {
	for i := range a.Bindings {
		if a.Bindings[i].BindingID == bindingID {
			return &a.Bindings[i]
		}
	}
	return nil
}

func (a *Account) CoordinatorBinding() *BindingEntry {
	if a.CoordinatorBindingID == "" {
		return nil
	}
	return a.GetBinding(a.CoordinatorBindingID)
}

func (a *Account) ExecutionBinding() *BindingEntry {
	if a.ExecutionBindingID != "" {
		if b := a.GetBinding(a.ExecutionBindingID); b != nil {
			return b
		}
	}
	for i := range a.Bindings {
		if a.Bindings[i].BindingID != a.CoordinatorBindingID {
			return &a.Bindings[i]
		}
	}
	if len(a.Bindings) > 0 {
		return &a.Bindings[0]
	}
	return nil
}

func (a Account) Redact(active bool) map[string]any {
	primary := a.ExecutionBinding()
	if primary == nil {
		primary = a.CoordinatorBinding()
	}
	var key string
	if primary != nil {
		key = primary.APIKey
	}
	hasSecret, hint := config.RedactSecret(key)
	redBindings := make([]map[string]any, 0, len(a.Bindings))
	for _, b := range a.Bindings {
		redBindings = append(redBindings, b.Redact())
	}
	return map[string]any{
		"account_id":             a.AccountID,
		"name":                   a.Name,
		"provider":               a.Provider,
		"active":                 active,
		"coordinator_binding_id": a.CoordinatorBindingID,
		"execution_binding_id":   a.ExecutionBindingID,
		"bindings":               redBindings,
		"account_revision":       a.AccountRevision,
		"auth_generation":        a.AuthGeneration,
		"approval_status":        string(a.ApprovalStatus),
		"has_secret":             hasSecret,
		"secret_hint":            hint,
		"source":                 a.Source,
		"updated_at":             a.UpdatedAt,
	}
}

// AccountManager handles multi-account persistence, role bindings, proxy config, and switch lock.
type AccountManager struct {
	mu                 sync.RWMutex
	dataDir            string
	accountsPath       string
	proxyPath          string
	activeRunsCB       func() []map[string]any
	externalControlCB  func() map[string]any

	activeID           string
	accounts           map[string]*Account
	accountOrder       []string
	revokedGenerations map[string]int
	coordinatorRef     *RoleRef
	executionRef       *RoleRef
	proxy              ProxyConfig
}

func NewAccountManager(dataDir string) *AccountManager {
	m := &AccountManager{
		dataDir:            dataDir,
		accountsPath:       filepath.Join(dataDir, "accounts.json"),
		proxyPath:          filepath.Join(dataDir, "proxy.json"),
		accounts:           make(map[string]*Account),
		revokedGenerations: make(map[string]int),
	}
	m.loadFromDiskLocked()
	return m
}

func (m *AccountManager) SetActiveRunsCallback(cb func() []map[string]any) {
	m.mu.Lock()
	m.activeRunsCB = cb
	m.mu.Unlock()
}

func (m *AccountManager) SetExternalControlCallback(cb func() map[string]any) {
	m.mu.Lock()
	m.externalControlCB = cb
	m.mu.Unlock()
}

func (m *AccountManager) DataDir() string { return m.dataDir }

func (m *AccountManager) ActiveAccountID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeID
}

func (m *AccountManager) ActiveAccount() (*Account, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	acc, ok := m.accounts[m.activeID]
	if !ok {
		return nil, false
	}
	cp := acc.Clone()
	return &cp, true
}

func (m *AccountManager) GetAccount(accountID string) (*Account, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	acc, ok := m.accounts[accountID]
	if !ok {
		return nil, false
	}
	cp := acc.Clone()
	return &cp, true
}

func (m *AccountManager) ListAccountsRedacted() []map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]map[string]any, 0, len(m.accounts))
	for _, id := range m.accountOrder {
		if acc, ok := m.accounts[id]; ok {
			out = append(out, acc.Redact(id == m.activeID))
		}
	}
	return out
}

func (m *AccountManager) ListAccountsRaw() []Account {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Account, 0, len(m.accounts))
	for _, id := range m.accountOrder {
		if acc, ok := m.accounts[id]; ok {
			out = append(out, acc.Clone())
		}
	}
	return out
}

func (m *AccountManager) GetRoleRefs() map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.getRoleRefsLocked()
}

func (m *AccountManager) getRoleRefsLocked() map[string]any {
	var cRef, eRef any
	if m.coordinatorRef != nil {
		cRef = map[string]string{"account_id": m.coordinatorRef.AccountID, "binding_id": m.coordinatorRef.BindingID}
	}
	if m.executionRef != nil {
		eRef = map[string]string{"account_id": m.executionRef.AccountID, "binding_id": m.executionRef.BindingID}
	}
	return map[string]any{
		"coordinator_ref": cRef,
		"execution_ref":   eRef,
	}
}

func (m *AccountManager) ResolveCoordinatorBinding() (*Account, *BindingEntry, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.coordinatorRef != nil {
		if acc, ok := m.accounts[m.coordinatorRef.AccountID]; ok {
			cp := acc.Clone()
			var b *BindingEntry
			if m.coordinatorRef.BindingID != "" {
				b = cp.GetBinding(m.coordinatorRef.BindingID)
			} else {
				b = cp.CoordinatorBinding()
			}
			if b != nil {
				return &cp, b, true
			}
		}
	}
	acc, ok := m.accounts[m.activeID]
	if !ok {
		return nil, nil, false
	}
	cp := acc.Clone()
	b := cp.CoordinatorBinding()
	if b == nil {
		return nil, nil, false
	}
	return &cp, b, true
}

func (m *AccountManager) ResolveExecutionBinding() (*Account, *BindingEntry, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.executionRef != nil {
		if acc, ok := m.accounts[m.executionRef.AccountID]; ok {
			cp := acc.Clone()
			var b *BindingEntry
			if m.executionRef.BindingID != "" {
				b = cp.GetBinding(m.executionRef.BindingID)
			} else {
				b = cp.ExecutionBinding()
			}
			if b != nil {
				return &cp, b, true
			}
		}
	}
	acc, ok := m.accounts[m.activeID]
	if !ok {
		return nil, nil, false
	}
	cp := acc.Clone()
	b := cp.ExecutionBinding()
	if b == nil {
		return nil, nil, false
	}
	return &cp, b, true
}

func (m *AccountManager) FindBindingAcrossAccounts(bindingID, preferredAccountID string) (*Account, *BindingEntry, bool) {
	bid := strings.TrimSpace(bindingID)
	if bid == "" {
		return nil, nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if preferredAccountID != "" {
		if acc, ok := m.accounts[preferredAccountID]; ok {
			cp := acc.Clone()
			if b := cp.GetBinding(bid); b != nil {
				return &cp, b, true
			}
		}
	}
	for _, id := range m.accountOrder {
		if acc, ok := m.accounts[id]; ok {
			cp := acc.Clone()
			if b := cp.GetBinding(bid); b != nil {
				return &cp, b, true
			}
		}
	}
	return nil, nil, false
}

func (m *AccountManager) SetRoleBindings(cAccID, cBindID, eAccID, eBindID *string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	touchCoord := cAccID != nil || cBindID != nil
	if touchCoord {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return nil, err
		}
	}
	nextAccounts := m.cloneAccountsMapLocked()
	var nextCoord *RoleRef
	if m.coordinatorRef != nil {
		cp := *m.coordinatorRef
		nextCoord = &cp
	}
	var nextExec *RoleRef
	if m.executionRef != nil {
		cp := *m.executionRef
		nextExec = &cp
	}

	if touchCoord {
		ca := strings.TrimSpace(derefStr(cAccID))
		cb := strings.TrimSpace(derefStr(cBindID))
		if ca == "" && cb == "" {
			nextCoord = nil
		} else {
			if ca == "" && cb != "" {
				ca = m.findBindingOwnerLocked(cb, m.activeID)
			}
			acc, ok := nextAccounts[ca]
			if !ok {
				return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown coordinator account: "+ca)
			}
			var bind *BindingEntry
			if cb != "" {
				bind = acc.GetBinding(cb)
			} else {
				bind = acc.CoordinatorBinding()
				if bind == nil {
					bind = acc.ExecutionBinding()
				}
			}
			if bind == nil {
				return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "binding not found on coordinator account")
			}
			if strings.EqualFold(bind.Protocol, "cli") {
				return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "coordinator binding cannot use cli protocol")
			}
			acc.CoordinatorBindingID = bind.BindingID
			acc.AccountRevision++
			acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			nextCoord = &RoleRef{AccountID: ca, BindingID: bind.BindingID}
		}
	}

	touchExec := eAccID != nil || eBindID != nil
	if touchExec {
		ea := strings.TrimSpace(derefStr(eAccID))
		eb := strings.TrimSpace(derefStr(eBindID))
		if ea == "" && eb == "" {
			nextExec = nil
		} else {
			if ea == "" && eb != "" {
				ea = m.findBindingOwnerLocked(eb, m.activeID)
			}
			acc, ok := nextAccounts[ea]
			if !ok {
				return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown execution account: "+ea)
			}
			var bind *BindingEntry
			if eb != "" {
				bind = acc.GetBinding(eb)
			} else {
				bind = acc.ExecutionBinding()
			}
			if bind == nil {
				return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "binding not found on execution account")
			}
			acc.ExecutionBindingID = bind.BindingID
			acc.AccountRevision++
			acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			nextExec = &RoleRef{AccountID: ea, BindingID: bind.BindingID}
		}
	}

	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, nextCoord, nextExec); err != nil {
		return nil, err
	}
	m.accounts = nextAccounts
	m.coordinatorRef = nextCoord
	m.executionRef = nextExec
	out := m.getRoleRefsLocked()
	out["active_id"] = m.activeID
	return out, nil
}

type UpsertAccountOpts struct {
	AccountID            string
	Name                 string
	Provider             string
	Model                string
	Protocol             string
	AuthMode             string
	BaseURL              string
	APIKey               *string
	KeyAction            string
	ClearAPIKey          bool
	Activate             bool
	CoordinatorBindingID *string
	ExecutionBindingID   *string
	ApprovalStatus       *ApprovalStatus
	LoggedIn             *bool
	Source               string
	ExtraHeaders         map[string]string
	CLIPath              *string
	Region               *string
	SubProvider          *string
	OpenCodeProvider     *string
	ModelAliases         map[string]string
	BillingMode          *string
}

func ResolveKeyEdit(existingKey string, apiKey *string, keyAction string, clearAPIKey bool) (string, error) {
	if keyAction == "" {
		keyAction = "keep"
	}
	if keyAction != "keep" && keyAction != "replace" && keyAction != "clear" {
		return "", NewHTTPError(http.StatusBadRequest, "validation_error", "unsupported key_action: "+keyAction)
	}
	if clearAPIKey {
		if keyAction == "replace" && apiKey != nil && strings.TrimSpace(*apiKey) != "" {
			return "", NewHTTPError(http.StatusBadRequest, "validation_error", "clear_api_key cannot be combined with key_action='replace'")
		}
		return "", nil
	}
	if keyAction == "clear" {
		return "", nil
	}
	if keyAction == "keep" {
		return existingKey, nil
	}
	if apiKey == nil || strings.TrimSpace(*apiKey) == "" {
		return "", NewHTTPError(http.StatusBadRequest, "validation_error", "key_action='replace' requires a non-empty api_key")
	}
	return strings.TrimSpace(*apiKey), nil
}

func (m *AccountManager) UpsertAccount(opts UpsertAccountOpts) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, exists := m.accounts[opts.AccountID]
	touchesActive := (opts.Activate && opts.AccountID != m.activeID) || (exists && opts.AccountID == m.activeID)
	if touchesActive {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return Account{}, err
		}
	}

	var acc Account
	if !exists {
		nextGen := m.revokedGenerations[opts.AccountID] + 1
		ka := opts.KeyAction
		if ka == "" || (opts.APIKey != nil && strings.TrimSpace(*opts.APIKey) != "" && ka == "keep" && !opts.ClearAPIKey) {
			ka = "replace"
		}
		if opts.APIKey == nil && !opts.ClearAPIKey && ka == "replace" {
			ka = "keep"
		}
		newKey, err := ResolveKeyEdit("", opts.APIKey, ka, opts.ClearAPIKey)
		if err != nil {
			return Account{}, err
		}
		execID := derefStr(opts.ExecutionBindingID)
		if execID == "" {
			execID = "bind_" + randHex(4)
		}
		loggedIn := newKey != ""
		if opts.LoggedIn != nil {
			loggedIn = *opts.LoggedIn
		}
		appStat := ApprovalUnverified
		if opts.ApprovalStatus != nil {
			appStat = *opts.ApprovalStatus
		}
		prov := defaultStr(strings.ToLower(strings.TrimSpace(opts.Provider)), "openai")
		b := BindingEntry{
			BindingID:        execID,
			Provider:         prov,
			Role:             "executor",
			Protocol:         opts.Protocol,
			AuthMode:         opts.AuthMode,
			BaseURL:          opts.BaseURL,
			Model:            opts.Model,
			APIKey:           newKey,
			SubProvider:      derefStr(opts.SubProvider),
			Region:           derefStr(opts.Region),
			CLIPath:          derefStr(opts.CLIPath),
			OpenCodeProvider: derefStr(opts.OpenCodeProvider),
			ExtraHeaders:     cloneMapStr(opts.ExtraHeaders),
			ModelAliases:     cloneMapStr(opts.ModelAliases),
			BillingMode:      defaultStr(derefStr(opts.BillingMode), "unknown"),
			AuthGeneration:   nextGen,
			ApprovalStatus:   appStat,
			LoggedIn:         loggedIn,
			Source:           opts.Source,
		}
		b.NormalizeDefaults()
		acc = Account{
			AccountID:            opts.AccountID,
			Name:                 defaultStr(opts.Name, opts.AccountID),
			Provider:             prov,
			CoordinatorBindingID: derefStr(opts.CoordinatorBindingID),
			ExecutionBindingID:   execID,
			Bindings:             []BindingEntry{b},
			AccountRevision:      1,
			AuthGeneration:       nextGen,
			ApprovalStatus:       appStat,
			Source:               opts.Source,
			UpdatedAt:            time.Now().UTC().Format(time.RFC3339Nano),
		}
	} else {
		acc = existing.Clone()
		if opts.Name != "" {
			acc.Name = opts.Name
		}
		if opts.Source != "" {
			acc.Source = opts.Source
		}
		if opts.CoordinatorBindingID != nil {
			acc.CoordinatorBindingID = *opts.CoordinatorBindingID
		}
		if opts.ExecutionBindingID != nil {
			acc.ExecutionBindingID = *opts.ExecutionBindingID
		}
		tb := acc.ExecutionBinding()
		if tb != nil {
			prevKey, prevProto, prevAuth, prevURL := tb.APIKey, tb.Protocol, tb.AuthMode, tb.BaseURL
			newKey, err := ResolveKeyEdit(tb.APIKey, opts.APIKey, opts.KeyAction, opts.ClearAPIKey)
			if err != nil {
				return Account{}, err
			}
			tb.APIKey = newKey
			if opts.Model != "" {
				tb.Model = opts.Model
			}
			if opts.Protocol != "" {
				tb.Protocol = opts.Protocol
			}
			if opts.AuthMode != "" {
				tb.AuthMode = opts.AuthMode
			}
			if opts.BaseURL != "" {
				tb.BaseURL = opts.BaseURL
			}
			if opts.ExtraHeaders != nil {
				tb.ExtraHeaders = cloneMapStr(opts.ExtraHeaders)
			}
			if opts.CLIPath != nil {
				tb.CLIPath = *opts.CLIPath
			}
			if opts.Region != nil {
				tb.Region = *opts.Region
			}
			if opts.SubProvider != nil {
				tb.SubProvider = *opts.SubProvider
			}
			if opts.OpenCodeProvider != nil {
				tb.OpenCodeProvider = *opts.OpenCodeProvider
			}
			if opts.ModelAliases != nil {
				tb.ModelAliases = cloneMapStr(opts.ModelAliases)
			}
			if opts.BillingMode != nil && strings.TrimSpace(*opts.BillingMode) != "" {
				tb.BillingMode = strings.TrimSpace(*opts.BillingMode)
			}
			credCleared := opts.ClearAPIKey || opts.KeyAction == "clear"
			credChanged := tb.APIKey != prevKey || tb.Protocol != prevProto || tb.AuthMode != prevAuth || tb.BaseURL != prevURL
			if credChanged {
				tb.AuthGeneration++
				acc.AuthGeneration++
			}
			if opts.ApprovalStatus != nil {
				tb.ApprovalStatus = *opts.ApprovalStatus
			} else if credCleared {
				tb.ApprovalStatus = ApprovalStale
			} else if credChanged {
				tb.ApprovalStatus = ApprovalUnverified
			}
			if opts.LoggedIn != nil {
				tb.LoggedIn = *opts.LoggedIn
			} else if credCleared {
				tb.LoggedIn = false
			} else if tb.APIKey != prevKey && tb.APIKey != "" {
				tb.LoggedIn = true
			}
			tb.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			if opts.ApprovalStatus == nil && (credCleared || credChanged) {
				if tb.BindingID == acc.CoordinatorBindingID || (acc.CoordinatorBindingID == "" && tb.BindingID == acc.ExecutionBindingID) || len(acc.Bindings) == 1 {
					acc.ApprovalStatus = tb.ApprovalStatus
				}
			}
		}
		if opts.ApprovalStatus != nil {
			acc.ApprovalStatus = *opts.ApprovalStatus
		}
		acc.AccountRevision++
		acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[opts.AccountID] = &cp
	nextActive := m.activeID
	if opts.Activate {
		nextActive = opts.AccountID
	}
	if err := m.persistAccountsLocked(nextAccounts, nextActive, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	if !exists {
		m.accountOrder = append(m.accountOrder, opts.AccountID)
	}
	m.activeID = nextActive
	return acc.Clone(), nil
}

func (m *AccountManager) ActivateAccount(accountID string) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[accountID]; !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	if err := m.ensureSwitchAllowedLocked(); err != nil {
		return Account{}, err
	}
	nextCoord := m.coordinatorRef
	nextExec := m.executionRef
	if nextCoord != nil && nextExec == nil && nextCoord.AccountID != accountID {
		nextCoord = nil
	} else if nextCoord != nil && nextExec != nil && nextCoord.AccountID == nextExec.AccountID && nextCoord.AccountID != accountID {
		nextCoord = nil
		nextExec = nil
	}
	if err := m.persistAccountsLocked(m.accounts, accountID, m.revokedGenerations, nextCoord, nextExec); err != nil {
		return Account{}, err
	}
	m.activeID = accountID
	m.coordinatorRef = nextCoord
	m.executionRef = nextExec
	return m.accounts[accountID].Clone(), nil
}

func (m *AccountManager) UpdateExecutionModel(accountID, model, bindingID string) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accOrig, ok := m.accounts[accountID]
	if !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	acc := accOrig.Clone()
	var target *BindingEntry
	if bindingID != "" {
		target = acc.GetBinding(bindingID)
	} else {
		target = acc.ExecutionBinding()
	}
	if target == nil {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "no execution binding available")
	}
	if target.BindingID == acc.CoordinatorBindingID && len(acc.Bindings) > 1 {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "target binding is the coordinator binding")
	}
	target.Model = strings.TrimSpace(model)
	target.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	acc.AccountRevision++
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[accountID] = &cp
	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	return acc.Clone(), nil
}

func (m *AccountManager) SetCoordinatorBinding(accountID, bindingID string, expectedRev *int) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accOrig, ok := m.accounts[accountID]
	if !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	if accountID == m.activeID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return Account{}, err
		}
	}
	acc := accOrig.Clone()
	if expectedRev != nil && acc.AccountRevision != *expectedRev {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "stale account_revision")
	}
	if bindingID != "" && acc.GetBinding(bindingID) == nil {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "binding not found on account")
	}
	acc.CoordinatorBindingID = bindingID
	acc.AccountRevision++
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[accountID] = &cp
	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	return acc.Clone(), nil
}

func (m *AccountManager) AddOrUpdateBinding(accountID string, entry BindingEntry, keyAction string, clearAPIKey bool) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accOrig, ok := m.accounts[accountID]
	if !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	acc := accOrig.Clone()
	if accountID == m.activeID && entry.BindingID == acc.CoordinatorBindingID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return Account{}, err
		}
	}
	entry.NormalizeDefaults()
	idx := -1
	for i := range acc.Bindings {
		if acc.Bindings[i].BindingID == entry.BindingID {
			idx = i
			break
		}
	}
	if idx >= 0 {
		k, err := ResolveKeyEdit(acc.Bindings[idx].APIKey, &entry.APIKey, keyAction, clearAPIKey)
		if err != nil {
			return Account{}, err
		}
		entry.APIKey = k
		acc.Bindings[idx] = entry
	} else {
		if clearAPIKey || keyAction == "clear" {
			entry.APIKey = ""
		}
		acc.Bindings = append(acc.Bindings, entry)
	}
	acc.AccountRevision++
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[accountID] = &cp
	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	return acc.Clone(), nil
}

func (m *AccountManager) RemoveBinding(accountID, bindingID string) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accOrig, ok := m.accounts[accountID]
	if !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	acc := accOrig.Clone()
	if accountID == m.activeID && bindingID == acc.CoordinatorBindingID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return Account{}, err
		}
	}
	kept := acc.Bindings[:0]
	for _, b := range acc.Bindings {
		if b.BindingID != bindingID {
			kept = append(kept, b)
		}
	}
	acc.Bindings = kept
	if acc.CoordinatorBindingID == bindingID {
		acc.CoordinatorBindingID = ""
	}
	if acc.ExecutionBindingID == bindingID {
		if len(acc.Bindings) > 0 {
			acc.ExecutionBindingID = acc.Bindings[0].BindingID
		} else {
			acc.ExecutionBindingID = ""
		}
	}
	acc.AccountRevision++
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	nextCoord := m.coordinatorRef
	if nextCoord != nil && nextCoord.AccountID == accountID && nextCoord.BindingID == bindingID {
		nextCoord = nil
	}
	nextExec := m.executionRef
	if nextExec != nil && nextExec.AccountID == accountID && nextExec.BindingID == bindingID {
		nextExec = nil
	}
	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[accountID] = &cp
	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, nextCoord, nextExec); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	m.coordinatorRef = nextCoord
	m.executionRef = nextExec
	return acc.Clone(), nil
}

func (m *AccountManager) SetBindingApprovalStatus(accountID, bindingID string, status ApprovalStatus) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accOrig, ok := m.accounts[accountID]
	if !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	acc := accOrig.Clone()
	var target *BindingEntry
	if bindingID != "" {
		target = acc.GetBinding(bindingID)
	} else {
		target = acc.CoordinatorBinding()
		if target == nil {
			target = acc.ExecutionBinding()
		}
	}
	if target == nil {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "binding not found")
	}
	if accountID == m.activeID && target.BindingID == acc.CoordinatorBindingID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return Account{}, err
		}
	}
	target.ApprovalStatus = status
	target.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if target.BindingID == acc.CoordinatorBindingID || (acc.CoordinatorBindingID == "" && target.BindingID == acc.ExecutionBindingID) || len(acc.Bindings) == 1 {
		acc.ApprovalStatus = status
	}
	acc.AccountRevision++
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[accountID] = &cp
	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	return acc.Clone(), nil
}

func (m *AccountManager) DeleteAccount(accountID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	acc, ok := m.accounts[accountID]
	if !ok {
		return false, nil
	}
	if accountID == m.activeID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return false, err
		}
	}
	nextRev := make(map[string]int, len(m.revokedGenerations)+1)
	for k, v := range m.revokedGenerations {
		nextRev[k] = v
	}
	if acc.AuthGeneration > nextRev[accountID] {
		nextRev[accountID] = acc.AuthGeneration
	}
	nextAccounts := m.cloneAccountsMapLocked()
	delete(nextAccounts, accountID)
	nextActive := m.activeID
	if nextActive == accountID {
		nextActive = ""
	}
	nextCoord := m.coordinatorRef
	if nextCoord != nil && nextCoord.AccountID == accountID {
		nextCoord = nil
	}
	nextExec := m.executionRef
	if nextExec != nil && nextExec.AccountID == accountID {
		nextExec = nil
	}
	if err := m.persistAccountsLocked(nextAccounts, nextActive, nextRev, nextCoord, nextExec); err != nil {
		return false, err
	}
	m.accounts = nextAccounts
	m.activeID = nextActive
	m.revokedGenerations = nextRev
	m.coordinatorRef = nextCoord
	m.executionRef = nextExec
	nextOrder := m.accountOrder[:0]
	for _, id := range m.accountOrder {
		if id != accountID {
			nextOrder = append(nextOrder, id)
		}
	}
	m.accountOrder = nextOrder
	return true, nil
}

func (m *AccountManager) LogoutAccount(accountID string) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accOrig, ok := m.accounts[accountID]
	if !ok {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	if accountID == m.activeID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return Account{}, err
		}
	}
	acc := accOrig.Clone()
	acc.AuthGeneration++
	acc.AccountRevision++
	for i := range acc.Bindings {
		acc.Bindings[i].APIKey = ""
		acc.Bindings[i].LoggedIn = false
		acc.Bindings[i].AuthGeneration = acc.AuthGeneration
		acc.Bindings[i].ApprovalStatus = ApprovalStale
	}
	acc.ApprovalStatus = ApprovalStale
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	nextAccounts := m.cloneAccountsMapLocked()
	cp := acc.Clone()
	nextAccounts[accountID] = &cp
	if err := m.persistAccountsLocked(nextAccounts, m.activeID, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return Account{}, err
	}
	m.accounts = nextAccounts
	return acc.Clone(), nil
}

func (m *AccountManager) ImportAccounts(rawItems []map[string]any, activateID string) ([]Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if activateID != "" && activateID != m.activeID {
		if err := m.ensureSwitchAllowedLocked(); err != nil {
			return nil, err
		}
	}
	nextAccounts := m.cloneAccountsMapLocked()
	var imported []Account
	for _, raw := range rawItems {
		acc, err := parseAccountFromMap(raw)
		if err != nil {
			return nil, err
		}
		if acc.AccountID == m.activeID {
			if err := m.ensureSwitchAllowedLocked(); err != nil {
				return nil, err
			}
		}
		nextGen := max(acc.AuthGeneration, m.revokedGenerations[acc.AccountID]+1)
		acc.AuthGeneration = nextGen
		for i := range acc.Bindings {
			acc.Bindings[i].AuthGeneration = nextGen
		}
		if _, seen := nextAccounts[acc.AccountID]; !seen {
			m.accountOrder = append(m.accountOrder, acc.AccountID)
		}
		cp := acc.Clone()
		nextAccounts[acc.AccountID] = &cp
		imported = append(imported, acc.Clone())
	}
	nextActive := m.activeID
	if activateID != "" {
		nextActive = activateID
	}
	if err := m.persistAccountsLocked(nextAccounts, nextActive, m.revokedGenerations, m.coordinatorRef, m.executionRef); err != nil {
		return nil, err
	}
	m.accounts = nextAccounts
	m.activeID = nextActive
	return imported, nil
}

func (m *AccountManager) GetProxyConfig() ProxyConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.proxy
}

func (m *AccountManager) SetProxyConfig(enabled bool, proxyURL *string, noProxy *string, clearProxyURL bool) (ProxyConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	nextURL := m.proxy.ProxyURL
	if clearProxyURL {
		nextURL = ""
	} else if proxyURL != nil {
		nextURL = strings.TrimSpace(*proxyURL)
	}
	nextNP := m.proxy.NoProxy
	if noProxy != nil {
		nextNP = strings.TrimSpace(*noProxy)
	}
	cfg := ProxyConfig{Enabled: enabled, ProxyURL: nextURL, NoProxy: nextNP}
	if err := atomicWriteJSON(m.proxyPath, cfg, 0o600); err != nil {
		return ProxyConfig{}, err
	}
	m.proxy = cfg
	return cfg, nil
}

var safeEnvAllowlist = []string{
	"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ", "TMPDIR", "USER", "LOGNAME", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

func (m *AccountManager) BuildCleanEnv(accountID, bindingID string) ([]string, error) {
	m.mu.RLock()
	acc, ok := m.accounts[accountID]
	if !ok {
		m.mu.RUnlock()
		return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "unknown account: "+accountID)
	}
	cp := acc.Clone()
	proxy := m.proxy
	m.mu.RUnlock()

	var binding *BindingEntry
	if bindingID != "" {
		binding = cp.GetBinding(bindingID)
	} else {
		binding = cp.ExecutionBinding()
	}
	if binding == nil {
		return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "account has no binding")
	}

	envMap := make(map[string]string)
	for _, k := range safeEnvAllowlist {
		if v := os.Getenv(k); v != "" {
			envMap[k] = v
		}
	}
	pineaBin := "/root/.pinea/bin"
	if info, err := os.Stat(pineaBin); err == nil && info.IsDir() {
		curPath := envMap["PATH"]
		if curPath == "" {
			envMap["PATH"] = pineaBin
		} else if !strings.Contains(curPath, pineaBin) {
			envMap["PATH"] = pineaBin + string(os.PathListSeparator) + curPath
		}
	}

	safeAcc := SanitizeAccountID(cp.AccountID)
	accRoot := filepath.Join(m.dataDir, "accounts", safeAcc)
	_ = os.MkdirAll(accRoot, 0o700)
	_ = os.Chmod(accRoot, 0o700)

	homeDirs := map[string]string{
		"HOME":              filepath.Join(accRoot, "home"),
		"FREEHAND_HOME":     defaultStr(binding.FreeHandHome, filepath.Join(accRoot, "freehand")),
		"CODEX_HOME":        defaultStr(binding.CodexHome, filepath.Join(accRoot, "codex")),
		"HERMES_HOME":       defaultStr(binding.HermesHome, filepath.Join(accRoot, "hermes")),
		"CLAUDE_CONFIG_DIR": filepath.Join(accRoot, "claude"),
		"OPENCODE_HOME":     filepath.Join(accRoot, "opencode"),
		"QODER_HOME":        filepath.Join(accRoot, "qoder"),
		"CODEBUDDY_HOME":    filepath.Join(accRoot, "codebuddy"),
		"MAP_STATE_DIR":     defaultStr(binding.MapStateDir, filepath.Join(accRoot, "map")),
	}
	for k, dir := range homeDirs {
		_ = os.MkdirAll(dir, 0o700)
		_ = os.Chmod(dir, 0o700)
		envMap[k] = dir
	}

	envMap["PINEA_ACCOUNT_ID"] = cp.AccountID
	envMap["PINEA_ACCOUNT_REVISION"] = strconv.Itoa(cp.AccountRevision)
	envMap["PINEA_BINDING_ID"] = binding.BindingID
	envMap["PINEA_AUTH_GENERATION"] = strconv.Itoa(binding.AuthGeneration)

	if effProxy := proxy.EffectiveProxyURL(); effProxy != "" {
		for _, pk := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			envMap[pk] = effProxy
		}
		if proxy.NoProxy != "" {
			envMap["NO_PROXY"] = proxy.NoProxy
			envMap["no_proxy"] = proxy.NoProxy
		}
	}

	key := strings.TrimSpace(binding.APIKey)
	isSub := binding.AuthMode == "codex_device" || binding.AuthMode == "hermes_oauth" || binding.AuthMode == "map_device" || binding.AuthMode == "github_device" || binding.AuthMode == "agy_code"
	if key != "" && !isSub {
		switch binding.Provider {
		case "codex":
			envMap["OPENAI_API_KEY"] = key
		case "claude_code":
			if binding.AuthMode == "bearer" {
				envMap["ANTHROPIC_AUTH_TOKEN"] = key
			} else {
				envMap["ANTHROPIC_API_KEY"] = key
			}
		case "antigravity":
			envMap["GEMINI_API_KEY"] = key
		case "openrouter":
			envMap["OPENROUTER_API_KEY"] = key
		case "qoder":
			envMap["QODER_PERSONAL_ACCESS_TOKEN"] = key
		case "codebuddy":
			envMap["CODEBUDDY_API_KEY"] = key
		case "hermes":
			subMap := map[string]string{
				"openrouter": "OPENROUTER_API_KEY",
				"anthropic":  "ANTHROPIC_API_KEY",
				"gemini":     "GEMINI_API_KEY",
				"zai":        "ZAI_API_KEY",
				"nous":       "NOUS_API_KEY",
			}
			v := subMap[strings.ToLower(binding.SubProvider)]
			if v == "" {
				v = "HERMES_API_KEY"
			}
			envMap[v] = key
		default:
			envMap["OPENAI_API_KEY"] = key
		}
	}

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out, nil
}

func (m *AccountManager) ensureSwitchAllowedLocked() error {
	var blocking []map[string]any
	if m.activeRunsCB != nil {
		for _, item := range m.activeRunsCB() {
			st := RunState(fmt.Sprint(item["state"]))
			if st.BlocksAccountSwitch() {
				blocking = append(blocking, map[string]any{
					"run_id":     fmt.Sprint(item["run_id"]),
					"session_id": fmt.Sprint(item["session_id"]),
					"state":      string(st),
					"can_cancel": true,
				})
			}
		}
	}
	if m.externalControlCB != nil {
		if ext := m.externalControlCB(); ext != nil {
			if active, _ := ext["active"].(bool); active {
				blocking = append(blocking, map[string]any{
					"run_id":     defaultStr(fmt.Sprint(ext["run_id"]), "external_control"),
					"session_id": "",
					"state":      defaultStr(fmt.Sprint(ext["state"]), string(RunExecuting)),
					"can_cancel": true,
				})
			}
		}
	}
	if len(blocking) > 0 {
		first := blocking[0]
		err := NewDomainError(ErrAccountBusy, fmt.Sprintf("account switch blocked by %d active item(s)", len(blocking)))
		err.Payload = map[string]any{
			"error":          string(ErrAccountBusy),
			"run_id":         first["run_id"],
			"session_id":     first["session_id"],
			"state":          first["state"],
			"can_cancel":     true,
			"blocking_count": len(blocking),
			"blocking_runs":  blocking,
		}
		return err
	}
	return nil
}

func (m *AccountManager) findBindingOwnerLocked(bindingID, preferredAccID string) string {
	if preferredAccID != "" {
		if acc, ok := m.accounts[preferredAccID]; ok && acc.GetBinding(bindingID) != nil {
			return preferredAccID
		}
	}
	for _, id := range m.accountOrder {
		if acc, ok := m.accounts[id]; ok && acc.GetBinding(bindingID) != nil {
			return id
		}
	}
	return ""
}

func (m *AccountManager) cloneAccountsMapLocked() map[string]*Account {
	out := make(map[string]*Account, len(m.accounts))
	for k, v := range m.accounts {
		cp := v.Clone()
		out[k] = &cp
	}
	return out
}

func (m *AccountManager) loadFromDiskLocked() {
	_ = os.MkdirAll(m.dataDir, 0o700)
	if raw, err := os.ReadFile(m.accountsPath); err == nil {
		var doc struct {
			ActiveID           string           `json:"active_id"`
			RevokedGenerations map[string]int   `json:"revoked_generations"`
			CoordinatorRef     *RoleRef         `json:"coordinator_ref"`
			ExecutionRef       *RoleRef         `json:"execution_ref"`
			Accounts           []map[string]any `json:"accounts"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			m.activeID = doc.ActiveID
			if doc.RevokedGenerations != nil {
				m.revokedGenerations = doc.RevokedGenerations
			}
			if doc.CoordinatorRef != nil && strings.TrimSpace(doc.CoordinatorRef.AccountID) != "" {
				m.coordinatorRef = doc.CoordinatorRef
			}
			if doc.ExecutionRef != nil && strings.TrimSpace(doc.ExecutionRef.AccountID) != "" {
				m.executionRef = doc.ExecutionRef
			}
			for _, item := range doc.Accounts {
				acc, err := parseAccountFromMap(item)
				if err != nil || acc.AccountID == "" {
					continue
				}
				if _, seen := m.accounts[acc.AccountID]; !seen {
					m.accountOrder = append(m.accountOrder, acc.AccountID)
				}
				cp := acc.Clone()
				m.accounts[acc.AccountID] = &cp
			}
		}
	}
	if raw, err := os.ReadFile(m.proxyPath); err == nil {
		var p struct {
			Enabled  *bool  `json:"enabled"`
			ProxyURL string `json:"proxy_url"`
			NoProxy  string `json:"no_proxy"`
		}
		if json.Unmarshal(raw, &p) == nil {
			en := strings.TrimSpace(p.ProxyURL) != ""
			if p.Enabled != nil {
				en = *p.Enabled
			}
			m.proxy = ProxyConfig{Enabled: en, ProxyURL: strings.TrimSpace(p.ProxyURL), NoProxy: strings.TrimSpace(p.NoProxy)}
		}
	}
}

func (m *AccountManager) persistAccountsLocked(accounts map[string]*Account, activeID string, revoked map[string]int, coordRef, execRef *RoleRef) error {
	list := make([]Account, 0, len(accounts))
	seen := make(map[string]bool, len(accounts))
	for _, id := range m.accountOrder {
		if acc, ok := accounts[id]; ok {
			list = append(list, acc.Clone())
			seen[id] = true
		}
	}
	var extra []string
	for id := range accounts {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		list = append(list, accounts[id].Clone())
	}

	doc := map[string]any{
		"active_id":           activeID,
		"revoked_generations": revoked,
		"accounts":            list,
	}
	if coordRef != nil && coordRef.AccountID != "" {
		doc["coordinator_ref"] = coordRef
	}
	if execRef != nil && execRef.AccountID != "" {
		doc["execution_ref"] = execRef
	}
	return atomicWriteJSON(m.accountsPath, doc, 0o600)
}

func parseAccountFromMap(raw map[string]any) (Account, error) {
	accID := strings.TrimSpace(strFromMap(raw, "account_id"))
	if accID == "" {
		accID = strings.TrimSpace(strFromMap(raw, "id"))
	}
	if accID == "" {
		return Account{}, NewHTTPError(http.StatusBadRequest, "validation_error", "account_id is required")
	}
	provider := strings.ToLower(defaultStr(strFromMap(raw, "provider"), "openai"))
	execID := strFromMap(raw, "execution_binding_id")
	coordID := strFromMap(raw, "coordinator_binding_id")
	appStat := ApprovalStatus(defaultStr(strFromMap(raw, "approval_status"), string(ApprovalUnverified)))

	var bindings []BindingEntry
	if rawList, ok := raw["bindings"].([]any); ok && len(rawList) > 0 {
		for _, item := range rawList {
			bm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			b := parseBindingFromMap(bm, provider)
			bindings = append(bindings, b)
		}
	}
	if len(bindings) == 0 {
		if execID == "" {
			execID = accID + "_primary"
		}
		b := parseBindingFromMap(raw, provider)
		b.BindingID = execID
		b.ApprovalStatus = appStat
		if _, hasLogged := raw["logged_in"]; !hasLogged {
			b.LoggedIn = b.APIKey != "" || b.MapStateDir != ""
		}
		bindings = []BindingEntry{b}
	}

	accRev, _ := intFromAny(raw["account_revision"])
	if accRev <= 0 {
		accRev = 1
	}
	authGen, _ := intFromAny(raw["auth_generation"])
	if authGen <= 0 {
		authGen = 1
	}
	return Account{
		AccountID:            accID,
		Name:                 defaultStr(strFromMap(raw, "name"), accID),
		Provider:             provider,
		CoordinatorBindingID: coordID,
		ExecutionBindingID:   execID,
		Bindings:             bindings,
		AccountRevision:      accRev,
		AuthGeneration:       authGen,
		ApprovalStatus:       appStat,
		Source:               strFromMap(raw, "source"),
		UpdatedAt:            defaultStr(strFromMap(raw, "updated_at"), time.Now().UTC().Format(time.RFC3339Nano)),
	}, nil
}

func parseBindingFromMap(raw map[string]any, fallbackProvider string) BindingEntry {
	prov := strings.ToLower(defaultStr(strFromMap(raw, "provider"), fallbackProvider))
	authGen, _ := intFromAny(raw["auth_generation"])
	if authGen <= 0 {
		authGen = 1
	}
	loggedIn, _ := raw["logged_in"].(bool)
	b := BindingEntry{
		BindingID:        strFromMap(raw, "binding_id"),
		Role:             defaultStr(strFromMap(raw, "role"), "executor"),
		Provider:         prov,
		Protocol:         strFromMap(raw, "protocol"),
		AuthMode:         strFromMap(raw, "auth_mode"),
		BaseURL:          strFromMap(raw, "base_url"),
		Model:            strFromMap(raw, "model"),
		APIKey:           strFromMap(raw, "api_key"),
		SubProvider:      strFromMap(raw, "sub_provider"),
		Region:           strFromMap(raw, "region"),
		CLIPath:          strFromMap(raw, "cli_path"),
		OpenCodeProvider: strFromMap(raw, "opencode_provider"),
		ExtraHeaders:     strMapFromAny(raw["extra_headers"]),
		ModelAliases:     strMapFromAny(raw["model_aliases"]),
		FreeHandHome:     strFromMap(raw, "freehand_home"),
		CodexHome:        strFromMap(raw, "codex_home"),
		HermesHome:       strFromMap(raw, "hermes_home"),
		MapStateDir:      strFromMap(raw, "map_state_dir"),
		AuthGeneration:   authGen,
		ApprovalStatus:   ApprovalStatus(defaultStr(strFromMap(raw, "approval_status"), string(ApprovalUnverified))),
		LoggedIn:         loggedIn,
		BillingMode:      defaultStr(strFromMap(raw, "billing_mode"), "unknown"),
		Source:           strFromMap(raw, "source"),
		UpdatedAt:        strFromMap(raw, "updated_at"),
	}
	b.NormalizeDefaults()
	return b
}

func strFromMap(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func strMapFromAny(v any) map[string]string {
	out := make(map[string]string)
	if m, ok := v.(map[string]any); ok {
		for k, val := range m {
			if s, ok := val.(string); ok {
				out[k] = s
			}
		}
	} else if m, ok := v.(map[string]string); ok {
		for k, val := range m {
			out[k] = val
		}
	}
	return out
}

func cloneMapStr(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ComputeOpenCodeSessionID derives a deterministic session ID header ("ses_<hex>") when hitting opencode.ai.
func ComputeOpenCodeSessionID(sessionID string) string {
	sum := sha256.Sum256([]byte("pinea-opencode:" + sessionID))
	return fmt.Sprintf("ses_%x", sum[:16])
}
