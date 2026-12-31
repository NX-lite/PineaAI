package auth

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/llm"
)

var (
	ErrSessionNotFound = errors.New("auth session not found")
	ErrAccountNotFound = errors.New("account not found")
	ErrInvalidInput    = errors.New("invalid auth request")
)

var (
	urlPattern           = regexp.MustCompile(`https://[^\s"'<>]+`)
	localCallbackPattern = regexp.MustCompile(`http://(?:127\.0\.0\.1|localhost):(\d+)(/[^\s"'<>]*)?`)
	deviceCodePattern    = regexp.MustCompile(`\b([A-Z0-9]{4,5}-[A-Z0-9]{4,5})\b`)
	subProviderRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	ansiOSCRe            = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiCSIRe            = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
)

type AuthSession struct {
	ID              string `json:"id"`
	Provider        string `json:"provider"`
	SubProvider     string `json:"sub_provider,omitempty"`
	AccountID       string `json:"account_id"`
	AccountName     string `json:"account_name"`
	Flow            string `json:"flow"`
	State           string `json:"state"`
	VerificationURL string `json:"verification_url"`
	UserCode        string `json:"user_code"`
	PromptHint      string `json:"prompt_hint"`
	ExpiresAt       string `json:"expires_at"`
	RemainingSec    int    `json:"remaining_sec"`
	Error           string `json:"error"`
	NeedsCodeInput  bool   `json:"needs_code_input"`
}

type StartAuthRequest struct {
	Provider     string            `json:"provider"`
	AuthMode     string            `json:"auth_mode"`
	Protocol     string            `json:"protocol"`
	Region       string            `json:"region"`
	SubProvider  string            `json:"sub_provider"`
	AccountID    string            `json:"account_id"`
	AccountName  string            `json:"account_name"`
	BaseURL      string            `json:"base_url"`
	Model        string            `json:"model"`
	CLIPath      string            `json:"cli_path"`
	HermesHome   string            `json:"hermes_home"`
	ClientID     string            `json:"client_id"`
	ExtraHeaders map[string]string `json:"extra_headers"`
	ModelAliases map[string]string `json:"model_aliases"`
}

type NetworkProbeResult struct {
	Name       string `json:"name"`
	URL        string `json:"url"`
	Reachable  bool   `json:"reachable"`
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	Error      string `json:"error,omitempty"`
}

type activeAuthControl struct {
	cancel      context.CancelFunc
	stdin       io.WriteCloser
	callbackURL string
	pending     config.AccountProfile
	expiresAt   time.Time
}

type Manager struct {
	dataDir    string
	bus        *bus.Bus
	onActivate func(config.LLMConfig)

	mu      sync.Mutex
	store   config.AccountStore
	proxy   config.ProxyConfig
	session AuthSession
	active  *activeAuthControl

	// Overridable endpoints for unit tests.
	githubDeviceCodeURL  string
	githubAccessTokenURL string
	networkTargets       []networkTarget
	mapPortalOrigin      string
	mapAPIOrigin         string
	mapStateDir          string
	mapOTAConfigPath     string
	mapHTTPClient        *http.Client
	mapAllowInsecure     bool
}

type networkTarget struct {
	Name string
	URL  string
}

func defaultNetworkTargets() []networkTarget {
	return []networkTarget{
		{Name: "map_portal", URL: "https://platform.modelbest.cn"},
		{Name: "map_api", URL: "https://api.modelbest.cn/v1/models"},
		{Name: "openai", URL: "https://api.openai.com/v1/models"},
		{Name: "auth_openai", URL: "https://auth.openai.com"},
		{Name: "anthropic", URL: "https://api.anthropic.com"},
		{Name: "gemini", URL: "https://generativelanguage.googleapis.com"},
		{Name: "opencode", URL: "https://opencode.ai/zen/go/v1"},
		{Name: "github", URL: "https://github.com"},
		{Name: "github_models", URL: "https://models.github.ai"},
		{Name: "tencent_cloud", URL: "https://api.lkeap.cloud.tencent.com"},
		{Name: "zcode_cn", URL: "https://open.bigmodel.cn"},
		{Name: "zcode_intl", URL: "https://api.z.ai"},
		{Name: "nous", URL: "https://portal.nousresearch.com"},
	}
}

func NewManager(dataDir string, eventBus *bus.Bus, onActivate func(config.LLMConfig)) (*Manager, error) {
	store, err := config.LoadAccountStore(dataDir)
	if err != nil {
		return nil, err
	}
	proxyCfg, _, err := config.LoadProxyConfig(dataDir)
	if err != nil {
		return nil, err
	}
	return &Manager{
		dataDir:              strings.TrimSpace(dataDir),
		bus:                  eventBus,
		onActivate:           onActivate,
		store:                store,
		proxy:                proxyCfg,
		session:              AuthSession{State: "idle"},
		githubDeviceCodeURL:  "https://github.com/login/device/code",
		githubAccessTokenURL: "https://github.com/login/oauth/access_token",
		networkTargets:       defaultNetworkTargets(),
	}, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	ctrl := m.active
	if ctrl != nil {
		m.active = nil
		if m.session.State == "starting" || m.session.State == "awaiting_user" || m.session.State == "awaiting_code" || m.session.State == "polling" {
			m.session.State = "cancelled"
			m.session.NeedsCodeInput = false
		}
	}
	m.mu.Unlock()
	if ctrl != nil {
		if ctrl.stdin != nil {
			_ = ctrl.stdin.Close()
		}
		if ctrl.cancel != nil {
			ctrl.cancel()
		}
	}
}

func (m *Manager) ActiveLLMConfig(fallback config.LLMConfig) (config.LLMConfig, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	acc, ok := m.store.ActiveAccount()
	if !ok {
		if m.proxy.ProxyURL != "" && fallback.ProxyURL == "" {
			fallback.ProxyURL = m.proxy.ProxyURL
		}
		return config.NormalizeLLMConfig(fallback), false
	}
	llmCfg := acc.ToLLMConfig(m.proxy.ProxyURL)
	if fallback.MaxContextMessages > 0 {
		llmCfg.MaxContextMessages = fallback.MaxContextMessages
	}
	if fallback.Temperature != 0 {
		llmCfg.Temperature = fallback.Temperature
	}
	if fallback.TimeoutSeconds > 0 {
		llmCfg.TimeoutSeconds = fallback.TimeoutSeconds
	}
	return llmCfg, true
}

func (m *Manager) ListAccounts() (string, []config.RedactedAccount) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.ActiveID, m.redactedAccountsLocked()
}

func (m *Manager) redactedAccountsLocked() []config.RedactedAccount {
	out := make([]config.RedactedAccount, 0, len(m.store.Accounts))
	for _, a := range m.store.Accounts {
		out = append(out, a.Redact(m.store.ActiveID))
	}
	return out
}

func (m *Manager) UpsertAccount(acc config.AccountProfile, activate bool) (config.RedactedAccount, error) {
	acc.Provider = strings.ToLower(strings.TrimSpace(acc.Provider))
	if !config.IsValidProvider(acc.Provider) {
		return config.RedactedAccount{}, fmt.Errorf("%w: unsupported provider %q", ErrInvalidInput, acc.Provider)
	}
	if acc.Protocol != "" && !config.IsValidProtocol(acc.Protocol) {
		return config.RedactedAccount{}, fmt.Errorf("%w: unsupported protocol %q", ErrInvalidInput, acc.Protocol)
	}
	if acc.BaseURL != "" {
		u, err := url.Parse(strings.TrimSpace(acc.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return config.RedactedAccount{}, fmt.Errorf("%w: invalid base_url", ErrInvalidInput)
		}
	}

	m.mu.Lock()
	if acc.ID == "" {
		acc.ID = config.NewAccountID(acc.Provider)
	} else {
		acc.ID = config.SanitizeAccountID(acc.ID)
	}
	if acc.Name == "" {
		acc.Name = defaultAccountName(acc.Provider, acc.SubProvider)
	}
	if existing, _, ok := m.store.FindAccount(acc.ID); ok {
		if acc.APIKey == "" {
			acc.APIKey = existing.APIKey
		}
		if acc.CodexHome == "" {
			acc.CodexHome = existing.CodexHome
		}
		if acc.HermesHome == "" {
			acc.HermesHome = existing.HermesHome
		}
	}
	norm := acc.ToLLMConfig(m.proxy.ProxyURL)
	acc.Protocol = norm.Protocol
	acc.AuthMode = norm.AuthMode
	acc.Region = norm.Region
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	acc.SubProvider = norm.SubProvider
	if acc.APIKey != "" || acc.CodexHome != "" || acc.HermesHome != "" {
		acc.LoggedIn = true
	}
	acc.UpdatedAt = time.Now().UTC()

	m.store.Upsert(acc)
	if activate || m.store.ActiveID == "" {
		m.store.ActiveID = acc.ID
	}
	if err := m.saveStoreLocked(); err != nil {
		m.mu.Unlock()
		return config.RedactedAccount{}, err
	}
	shouldNotify := m.store.ActiveID == acc.ID
	llmCfg := acc.ToLLMConfig(m.proxy.ProxyURL)
	redacted := acc.Redact(m.store.ActiveID)
	m.mu.Unlock()

	if shouldNotify && m.onActivate != nil {
		m.onActivate(llmCfg)
	}
	m.publishAccountsUpdated()
	return redacted, nil
}

func (m *Manager) ActivateAccount(id string) (config.RedactedAccount, error) {
	m.mu.Lock()
	acc, _, ok := m.store.FindAccount(id)
	if !ok {
		m.mu.Unlock()
		return config.RedactedAccount{}, ErrAccountNotFound
	}
	m.store.ActiveID = acc.ID
	if err := m.saveStoreLocked(); err != nil {
		m.mu.Unlock()
		return config.RedactedAccount{}, err
	}
	llmCfg := acc.ToLLMConfig(m.proxy.ProxyURL)
	redacted := acc.Redact(m.store.ActiveID)
	m.mu.Unlock()

	if m.onActivate != nil {
		m.onActivate(llmCfg)
	}
	m.publishAccountsUpdated()
	return redacted, nil
}

// UpdateAccountModel updates only the model and timestamp of an existing account while preserving credentials.
func (m *Manager) UpdateAccountModel(id, model string) (config.RedactedAccount, string, error) {
	trimmedID := strings.TrimSpace(id)
	trimmedModel := strings.TrimSpace(model)
	if trimmedID == "" {
		return config.RedactedAccount{}, "", fmt.Errorf("%w: account id is required", ErrInvalidInput)
	}
	if trimmedModel == "" {
		return config.RedactedAccount{}, "", fmt.Errorf("%w: model is required", ErrInvalidInput)
	}

	m.mu.Lock()
	acc, idx, ok := m.store.FindAccount(trimmedID)
	if !ok {
		m.mu.Unlock()
		return config.RedactedAccount{}, "", ErrAccountNotFound
	}
	prev := acc
	acc.Model = trimmedModel
	acc.UpdatedAt = time.Now().UTC()
	m.store.Accounts[idx] = acc
	if err := m.saveStoreLocked(); err != nil {
		m.store.Accounts[idx] = prev
		m.mu.Unlock()
		return config.RedactedAccount{}, "", err
	}
	activeID := m.store.ActiveID
	isActive := acc.ID == activeID
	llmCfg := acc.ToLLMConfig(m.proxy.ProxyURL)
	redacted := acc.Redact(activeID)
	m.mu.Unlock()

	if isActive && m.onActivate != nil {
		m.onActivate(llmCfg)
	}
	m.publishAccountsUpdated()
	return redacted, activeID, nil
}

// SyncActiveAccountFromConfig persists non-empty provider updates into the active account when providers match.
func (m *Manager) SyncActiveAccountFromConfig(cfg config.LLMConfig) error {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		return nil
	}

	m.mu.Lock()
	if m.store.ActiveID == "" {
		m.mu.Unlock()
		return nil
	}
	acc, idx, ok := m.store.FindAccount(m.store.ActiveID)
	if !ok || !strings.EqualFold(acc.Provider, provider) {
		m.mu.Unlock()
		return nil
	}
	if cfgID := strings.TrimSpace(cfg.AccountID); cfgID != "" && cfgID != acc.ID {
		m.mu.Unlock()
		return nil
	}

	prev := acc
	if v := strings.TrimSpace(cfg.Model); v != "" {
		acc.Model = v
	}
	if v := strings.TrimSpace(cfg.BaseURL); v != "" {
		acc.BaseURL = v
	}
	if v := strings.ToLower(strings.TrimSpace(cfg.Protocol)); v != "" {
		acc.Protocol = v
	}
	if v := strings.ToLower(strings.TrimSpace(cfg.AuthMode)); v != "" {
		acc.AuthMode = v
	}
	if v := strings.ToLower(strings.TrimSpace(cfg.Region)); v != "" {
		acc.Region = v
	}
	if v := strings.TrimSpace(cfg.SubProvider); v != "" {
		acc.SubProvider = v
	}
	if v := strings.TrimSpace(cfg.CLIPath); v != "" {
		acc.CLIPath = v
	}
	if v := strings.TrimSpace(cfg.OpenCodeProvider); v != "" {
		acc.OpenCodeProvider = v
	}
	if len(cfg.ExtraHeaders) > 0 {
		acc.ExtraHeaders = maps.Clone(cfg.ExtraHeaders)
	}
	if len(cfg.ModelAliases) > 0 {
		acc.ModelAliases = maps.Clone(cfg.ModelAliases)
	}
	if v := strings.TrimSpace(cfg.APIKey); v != "" {
		acc.APIKey = v
		acc.LoggedIn = true
	}
	acc.UpdatedAt = time.Now().UTC()
	m.store.Accounts[idx] = acc
	if err := m.saveStoreLocked(); err != nil {
		m.store.Accounts[idx] = prev
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()

	m.publishAccountsUpdated()
	return nil
}

func (m *Manager) DeleteAccount(id string) error {
	m.mu.Lock()
	acc, _, ok := m.store.FindAccount(id)
	if !ok {
		m.mu.Unlock()
		return ErrAccountNotFound
	}
	wasActive := m.store.ActiveID == id
	m.store.Delete(id)
	if wasActive && len(m.store.Accounts) > 0 {
		m.store.ActiveID = m.store.Accounts[0].ID
	}
	if err := m.saveStoreLocked(); err != nil {
		m.mu.Unlock()
		return err
	}
	var nextCfg *config.LLMConfig
	if wasActive {
		if nextAcc, ok := m.store.ActiveAccount(); ok {
			c := nextAcc.ToLLMConfig(m.proxy.ProxyURL)
			nextCfg = &c
		} else {
			c := config.Default().LLM
			c.ProxyURL = m.proxy.ProxyURL
			c = config.NormalizeLLMConfig(c)
			nextCfg = &c
		}
	}
	dataDir := m.dataDir
	m.mu.Unlock()

	if dataDir != "" && acc.ID != "" {
		accDir := config.AccountDir(dataDir, acc.ID)
		_ = os.RemoveAll(accDir)
	}

	if nextCfg != nil && m.onActivate != nil {
		m.onActivate(*nextCfg)
	}
	m.publishAccountsUpdated()
	return nil
}

func (m *Manager) ImportLocalConfigs(homeDir string) ([]config.RedactedAccount, []string, int, error) {
	imported, warnings, err := config.ImportLocalAccounts(homeDir)
	if err != nil {
		return nil, warnings, 0, err
	}

	m.mu.Lock()
	for _, acc := range imported {
		m.store.Upsert(acc)
		if m.store.ActiveID == "" && acc.LoggedIn {
			m.store.ActiveID = acc.ID
		}
	}
	if len(imported) > 0 {
		if err := m.saveStoreLocked(); err != nil {
			m.mu.Unlock()
			return nil, warnings, 0, err
		}
	}
	var activeCfg *config.LLMConfig
	if acc, ok := m.store.ActiveAccount(); ok && len(imported) > 0 {
		c := acc.ToLLMConfig(m.proxy.ProxyURL)
		activeCfg = &c
	}
	list := m.redactedAccountsLocked()
	m.mu.Unlock()

	if len(imported) > 0 {
		if activeCfg != nil && m.onActivate != nil {
			m.onActivate(*activeCfg)
		}
		m.publishAccountsUpdated()
	}
	return list, warnings, len(imported), nil
}

func (m *Manager) GetProxyURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.proxy.ProxyURL
}

func (m *Manager) SetProxyURL(proxyURL string) (string, error) {
	trimmed := strings.TrimSpace(proxyURL)
	if _, err := llm.ValidateProxyURL(trimmed); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	m.mu.Lock()
	m.proxy.ProxyURL = trimmed
	if m.dataDir != "" {
		if err := config.SaveProxyConfig(m.dataDir, m.proxy); err != nil {
			m.mu.Unlock()
			return "", err
		}
	}
	var activeCfg *config.LLMConfig
	if acc, ok := m.store.ActiveAccount(); ok {
		c := acc.ToLLMConfig(trimmed)
		activeCfg = &c
	}
	m.mu.Unlock()

	if activeCfg != nil && m.onActivate != nil {
		m.onActivate(*activeCfg)
	}
	if m.bus != nil {
		m.bus.Publish(bus.Event{
			Type: "proxy.updated",
			Payload: map[string]any{
				"proxy_url": trimmed,
			},
		})
	}
	return trimmed, nil
}

func (m *Manager) GetAuthStatus() AuthSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotSessionLocked()
}

func (m *Manager) snapshotSessionLocked() AuthSession {
	s := m.session
	if s.State == "" {
		s.State = "idle"
	}
	if m.active != nil && !m.active.expiresAt.IsZero() &&
		(s.State == "starting" || s.State == "awaiting_user" || s.State == "awaiting_code" || s.State == "polling") {
		rem := int(time.Until(m.active.expiresAt).Seconds())
		if rem <= 0 {
			s.RemainingSec = 0
			s.State = "expired"
			s.NeedsCodeInput = false
			if s.Error == "" {
				s.Error = "authorization session expired"
			}
			m.session = s
		} else {
			s.RemainingSec = rem
		}
	} else {
		s.RemainingSec = 0
	}
	return s
}

func (m *Manager) StartAuth(req StartAuthRequest) (AuthSession, error) {
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if !config.IsValidProvider(provider) {
		return AuthSession{}, fmt.Errorf("%w: unsupported provider %q", ErrInvalidInput, req.Provider)
	}
	if req.Protocol != "" && !config.IsValidProtocol(req.Protocol) {
		return AuthSession{}, fmt.Errorf("%w: unsupported protocol %q", ErrInvalidInput, req.Protocol)
	}

	authMode := strings.ToLower(strings.TrimSpace(req.AuthMode))
	if authMode == "" {
		authMode = defaultAuthModeForStart(provider, req.Protocol)
	}

	subProvider := strings.ToLower(strings.TrimSpace(req.SubProvider))
	if provider == "hermes" {
		if subProvider == "" {
			subProvider = "google-ai-ultra"
		}
		if !subProviderRe.MatchString(subProvider) {
			return AuthSession{}, fmt.Errorf("%w: invalid sub_provider %q", ErrInvalidInput, req.SubProvider)
		}
	}

	accountID := config.SanitizeAccountID(req.AccountID)
	if strings.TrimSpace(req.AccountID) == "" {
		accountID = config.NewAccountID(provider)
	}
	accountName := strings.TrimSpace(req.AccountName)
	if accountName == "" {
		accountName = defaultAccountName(provider, subProvider)
	}

	// Cancel any existing session before starting a new one.
	m.Close()

	sessionID := config.NewAccountID("auth")
	expiresAt := time.Now().Add(15 * time.Minute).UTC()

	pending := config.AccountProfile{
		ID:           accountID,
		Name:         accountName,
		Provider:     provider,
		Protocol:     strings.ToLower(strings.TrimSpace(req.Protocol)),
		AuthMode:     authMode,
		Region:       strings.ToLower(strings.TrimSpace(req.Region)),
		BaseURL:      strings.TrimSpace(req.BaseURL),
		Model:        strings.TrimSpace(req.Model),
		CLIPath:      strings.TrimSpace(req.CLIPath),
		ExtraHeaders: req.ExtraHeaders,
		ModelAliases: req.ModelAliases,
		SubProvider:  subProvider,
		HermesHome:   strings.TrimSpace(req.HermesHome),
		Source:       "auth_session",
	}

	ctx, cancel := context.WithDeadline(context.Background(), expiresAt)
	ctrl := &activeAuthControl{
		cancel:    cancel,
		pending:   pending,
		expiresAt: expiresAt,
	}

	sess := AuthSession{
		ID:          sessionID,
		Provider:    provider,
		SubProvider: subProvider,
		AccountID:   accountID,
		AccountName: accountName,
		State:       "starting",
		ExpiresAt:   expiresAt.Format(time.RFC3339),
	}

	switch {
	case provider == "openbmb" && authMode == "map_device":
		stateDir := m.effectiveMAPStateDir()
		if binding, err := llm.LoadMAPBinding(stateDir); err == nil && binding != nil &&
			strings.TrimSpace(binding.State) == "bound" && strings.TrimSpace(binding.APIKey) != "" {
			if _, keyErr := llm.LoadMAPP256PrivateKey(filepath.Join(stateDir, "device_p256.pem")); keyErr == nil {
				acc := pending
				if strings.TrimSpace(req.AccountID) == "" {
					acc.ID = "import_openbmb_device"
				}
				if strings.TrimSpace(req.AccountName) == "" && strings.TrimSpace(binding.Account) != "" {
					acc.Name = fmt.Sprintf("OpenBMB MAP (%s)", strings.TrimSpace(binding.Account))
				}
				acc.Protocol = "openai_chat"
				acc.AuthMode = "map_device"
				if acc.BaseURL == "" {
					acc.BaseURL = config.NormalizeMAPBaseURL(binding.BaseURL)
				}
				if acc.Model == "" {
					acc.Model = "MiniCPM-V-4.7-1B"
				}
				acc.APIKey = strings.TrimSpace(binding.APIKey)
				acc.MapStateDir = stateDir
				acc.LoggedIn = true
				acc.UpdatedAt = time.Now().UTC()

				sess.Flow = "map_binding"
				sess.AccountID = acc.ID
				sess.AccountName = acc.Name
				sess.State = "succeeded"
				m.setSession(sess, ctrl)
				m.succeedSession(sessionID, acc)
				return m.GetAuthStatus(), nil
			}
		}
		env := m.currentMAPEnvironment()
		sess.Flow = "map_binding"
		sess.State = "awaiting_code"
		sess.NeedsCodeInput = true
		sess.VerificationURL = env.portalOrigin
		sess.PromptHint = "请扫描 OpenBMB MAP 设备绑定二维码并提交到 /auth/map-binding/claim"
		m.setSession(sess, ctrl)

	case provider == "codex" && authMode == "codex_device":
		sess.Flow = "device_code"
		sess.PromptHint = "请在手机或浏览器打开链接并输入验证码"
		m.setSession(sess, ctrl)
		go m.runCodexDeviceAuth(ctx, sessionID, ctrl)

	case provider == "hermes" && authMode == "hermes_oauth":
		sess.Flow = "oauth_code"
		sess.PromptHint = "正在启动 Hermes 官方授权流程"
		m.setSession(sess, ctrl)
		go m.runHermesOAuth(ctx, sessionID, ctrl)

	case provider == "antigravity" && authMode == "agy_code":
		sess.Flow = "oauth_code"
		sess.PromptHint = "正在启动 Antigravity 授权流程"
		m.setSession(sess, ctrl)
		go m.runAgyCodeAuth(ctx, sessionID, ctrl)

	case provider == "github_copilot" && authMode == "github_device":
		clientID := strings.TrimSpace(req.ClientID)
		if clientID == "" {
			clientID = strings.TrimSpace(os.Getenv("PINEA_GITHUB_CLIENT_ID"))
		}
		if clientID != "" {
			sess.Flow = "device_code"
			sess.PromptHint = "请访问 GitHub 设备验证页并输入验证码"
			m.setSession(sess, ctrl)
			go m.runGitHubDeviceFlow(ctx, sessionID, clientID, ctrl)
		} else {
			ctrl.pending.AuthMode = "bearer"
			sess.Flow = "api_key"
			sess.State = "awaiting_code"
			sess.NeedsCodeInput = true
			sess.VerificationURL = "https://github.com/settings/tokens"
			sess.PromptHint = "请输入 GitHub Personal Access Token (models:read) 或配置 PINEA_GITHUB_CLIENT_ID"
			m.setSession(sess, ctrl)
		}

	default:
		sess.Flow = "api_key"
		sess.State = "awaiting_code"
		sess.NeedsCodeInput = true
		sess.PromptHint = defaultAPIKeyPromptHint(provider, authMode)
		m.setSession(sess, ctrl)
	}

	snap := m.GetAuthStatus()
	m.publishAuthUpdated(snap)
	return snap, nil
}

func (m *Manager) setSession(sess AuthSession, ctrl *activeAuthControl) {
	m.mu.Lock()
	m.session = sess
	m.active = ctrl
	m.mu.Unlock()
}

func (m *Manager) SubmitCode(sessionID, code string) (AuthSession, error) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return AuthSession{}, fmt.Errorf("%w: code is required", ErrInvalidInput)
	}

	m.mu.Lock()
	if m.session.ID == "" || m.session.State == "idle" {
		m.mu.Unlock()
		return AuthSession{}, ErrSessionNotFound
	}
	if sessionID != "" && sessionID != m.session.ID {
		m.mu.Unlock()
		return AuthSession{}, ErrSessionNotFound
	}
	ctrl := m.active
	if ctrl == nil {
		m.mu.Unlock()
		return AuthSession{}, fmt.Errorf("%w: session is no longer active", ErrInvalidInput)
	}

	if m.session.Flow == "map_binding" {
		m.mu.Unlock()
		res, err := m.ClaimMAPBinding(context.Background(), trimmed)
		if err != nil {
			return m.GetAuthStatus(), err
		}
		return res.Session, nil
	}

	if m.session.Flow == "api_key" {
		acc := ctrl.pending
		acc.APIKey = trimmed
		acc.LoggedIn = true
		acc.UpdatedAt = time.Now().UTC()
		if err := m.finalizeAccountLocked(acc); err != nil {
			m.session.State = "failed"
			m.session.Error = err.Error()
			m.session.NeedsCodeInput = false
			snap := m.snapshotSessionLocked()
			m.mu.Unlock()
			m.publishAuthUpdated(snap)
			return snap, err
		}
		m.session.State = "succeeded"
		m.session.NeedsCodeInput = false
		m.session.Error = ""
		m.active = nil
		llmCfg := acc.ToLLMConfig(m.proxy.ProxyURL)
		snap := m.snapshotSessionLocked()
		m.mu.Unlock()

		if ctrl.cancel != nil {
			ctrl.cancel()
		}
		if m.onActivate != nil {
			m.onActivate(llmCfg)
		}
		m.publishAuthUpdated(snap)
		m.publishAccountsUpdated()
		return snap, nil
	}

	callbackURL := ctrl.callbackURL
	stdin := ctrl.stdin
	if callbackURL == "" && stdin == nil {
		m.mu.Unlock()
		return AuthSession{}, fmt.Errorf("%w: auth process does not accept code input", ErrInvalidInput)
	}
	m.session.State = "polling"
	m.session.NeedsCodeInput = false
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()

	if callbackURL != "" {
		if err := deliverLoopbackCallback(callbackURL, trimmed); err != nil {
			if errors.Is(err, ErrInvalidInput) {
				m.mu.Lock()
				if m.session.ID == snap.ID {
					m.session.State = "awaiting_code"
					m.session.NeedsCodeInput = true
				}
				m.mu.Unlock()
				return m.GetAuthStatus(), err
			}
			m.failSession(snap.ID, fmt.Sprintf("deliver loopback callback: %v", err))
			return m.GetAuthStatus(), err
		}
		m.publishAuthUpdated(snap)
		return snap, nil
	}

	if _, err := io.WriteString(stdin, trimmed+"\n"); err != nil {
		m.failSession(snap.ID, fmt.Sprintf("write code to auth process: %v", err))
		return m.GetAuthStatus(), err
	}
	m.publishAuthUpdated(snap)
	return snap, nil
}

func deliverLoopbackCallback(callbackBase, submitted string) error {
	baseParsed, err := url.Parse(callbackBase)
	if err != nil || baseParsed.Scheme != "http" || baseParsed.Hostname() != "127.0.0.1" || baseParsed.Port() == "" {
		return fmt.Errorf("invalid internal loopback callback base")
	}

	target := &url.URL{
		Scheme: "http",
		Host:   baseParsed.Host,
		Path:   baseParsed.Path,
	}
	if target.Path == "" {
		target.Path = "/oauth2callback"
	}

	lowerSub := strings.ToLower(submitted)
	switch {
	case strings.HasPrefix(lowerSub, "http://") || strings.HasPrefix(lowerSub, "https://"):
		u, err := url.Parse(submitted)
		if err != nil {
			return fmt.Errorf("%w: invalid callback URL", ErrInvalidInput)
		}
		host := strings.ToLower(u.Hostname())
		if host != "127.0.0.1" && host != "localhost" {
			return fmt.Errorf("%w: callback URL must target loopback host", ErrInvalidInput)
		}
		if p := u.Port(); p != "" && p != baseParsed.Port() {
			return fmt.Errorf("%w: callback URL port mismatch", ErrInvalidInput)
		}
		if u.Path != "" {
			target.Path = u.Path
		}
		target.RawQuery = u.RawQuery
	case strings.HasPrefix(submitted, "?"):
		target.RawQuery = strings.TrimPrefix(submitted, "?")
	case strings.Contains(submitted, "code="):
		target.RawQuery = submitted
	default:
		q := url.Values{}
		q.Set("code", submitted)
		target.RawQuery = q.Encode()
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(target.String())
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("loopback callback returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (m *Manager) CancelAuth(sessionID string) (AuthSession, error) {
	m.mu.Lock()
	if sessionID != "" && m.session.ID != "" && sessionID != m.session.ID {
		m.mu.Unlock()
		return AuthSession{}, ErrSessionNotFound
	}
	ctrl := m.active
	m.active = nil
	if m.session.ID != "" && m.session.State != "succeeded" {
		m.session.State = "cancelled"
		m.session.NeedsCodeInput = false
	}
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()

	if ctrl != nil {
		if ctrl.stdin != nil {
			_ = ctrl.stdin.Close()
		}
		if ctrl.cancel != nil {
			ctrl.cancel()
		}
	}
	m.publishAuthUpdated(snap)
	return snap, nil
}

func (m *Manager) Logout(accountID string) error {
	m.mu.Lock()
	targetID := strings.TrimSpace(accountID)
	if targetID == "" {
		targetID = m.store.ActiveID
	}
	if targetID == "" {
		m.mu.Unlock()
		return ErrAccountNotFound
	}
	acc, _, ok := m.store.FindAccount(targetID)
	if !ok {
		m.mu.Unlock()
		return ErrAccountNotFound
	}
	wasActive := m.store.ActiveID == acc.ID
	codexHome := acc.CodexHome
	hermesHome := acc.HermesHome
	mapStateDir := acc.MapStateDir
	authMode := acc.AuthMode
	subProvider := acc.SubProvider
	provider := acc.Provider
	cliPath := acc.CLIPath

	acc.APIKey = ""
	acc.LoggedIn = false
	acc.UpdatedAt = time.Now().UTC()
	m.store.Upsert(acc)
	if err := m.saveStoreLocked(); err != nil {
		m.mu.Unlock()
		return err
	}
	var nextCfg *config.LLMConfig
	if wasActive {
		c := acc.ToLLMConfig(m.proxy.ProxyURL)
		nextCfg = &c
	}
	proxyURL := m.proxy.ProxyURL
	m.mu.Unlock()

	if (provider == "codex" || provider == "chatgpt_plan") && codexHome != "" {
		_ = os.Remove(filepath.Join(codexHome, "auth.json"))
		if bin, ok := llm.ResolveCLIPath("codex", cliPath); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(ctx, bin, "logout")
			cmd.Env = buildEnvWithMap(os.Environ(), proxyURL, map[string]string{"CODEX_HOME": codexHome})
			_ = cmd.Run()
			cancel()
		}
	}
	if provider == "hermes" && subProvider != "" {
		if bin, ok := llm.ResolveCLIPath("hermes", cliPath); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(ctx, bin, "auth", "logout", subProvider)
			extra := map[string]string{}
			if hermesHome != "" {
				extra["HERMES_HOME"] = hermesHome
			}
			cmd.Env = buildEnvWithMap(os.Environ(), proxyURL, extra)
			_ = cmd.Run()
			cancel()
		}
	}

	if provider == "openbmb" && authMode == "map_device" {
		dir := config.EffectiveMapStateDir(mapStateDir)
		if mapStateDir == "" && m.mapStateDir != "" {
			dir = m.mapStateDir
		}
		_ = llm.SaveMAPBindingRecord(dir, llm.MAPBindingRecord{V: 1})
	}
	if nextCfg != nil && m.onActivate != nil {
		m.onActivate(*nextCfg)
	}
	m.publishAccountsUpdated()
	return nil
}

func (m *Manager) CheckNetwork(ctx context.Context) []NetworkProbeResult {
	proxyURL := m.GetProxyURL()
	client, err := llm.NewHTTPClient(proxyURL, 4*time.Second)
	if err != nil {
		results := make([]NetworkProbeResult, len(m.networkTargets))
		for i, t := range m.networkTargets {
			results[i] = NetworkProbeResult{Name: t.Name, URL: t.URL, Reachable: false, Error: err.Error()}
		}
		return results
	}

	results := make([]NetworkProbeResult, len(m.networkTargets))
	var wg sync.WaitGroup
	for i, target := range m.networkTargets {
		wg.Add(1)
		go func(idx int, tgt networkTarget) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()

			start := time.Now()
			req, reqErr := http.NewRequestWithContext(probeCtx, http.MethodHead, tgt.URL, nil)
			if reqErr != nil {
				results[idx] = NetworkProbeResult{Name: tgt.Name, URL: tgt.URL, Error: reqErr.Error()}
				return
			}
			resp, doErr := client.Do(req)
			lat := time.Since(start).Milliseconds()
			if doErr != nil {
				results[idx] = NetworkProbeResult{
					Name:      tgt.Name,
					URL:       tgt.URL,
					Reachable: false,
					LatencyMS: lat,
					Error:     doErr.Error(),
				}
				return
			}
			_ = resp.Body.Close()
			results[idx] = NetworkProbeResult{
				Name:       tgt.Name,
				URL:        tgt.URL,
				Reachable:  true,
				StatusCode: resp.StatusCode,
				LatencyMS:  lat,
			}
		}(i, target)
	}
	wg.Wait()
	return results
}

func (m *Manager) runCodexDeviceAuth(ctx context.Context, sessionID string, ctrl *activeAuthControl) {
	codexHome, err := config.EnsureAccountCodexHome(m.dataDir, ctrl.pending.ID)
	if err != nil {
		m.failSession(sessionID, err.Error())
		return
	}
	bin, ok := llm.ResolveCLIPath("codex", ctrl.pending.CLIPath)
	if !ok {
		m.failSession(sessionID, "codex CLI not found; install codex or use api_key")
		return
	}

	cmd := exec.CommandContext(ctx, bin, "login", "--device-auth")
	cmd.Env = buildEnvWithMap(os.Environ(), m.GetProxyURL(), map[string]string{
		"CODEX_HOME": codexHome,
		"NO_COLOR":   "1",
		"CLICOLOR":   "0",
		"TERM":       "dumb",
	})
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
		m.failSession(sessionID, fmt.Sprintf("codex stdout pipe: %v", err))
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("codex stderr pipe: %v", err))
		return
	}
	if err := cmd.Start(); err != nil {
		m.failSession(sessionID, fmt.Sprintf("start codex login: %v", err))
		return
	}

	var outputWG sync.WaitGroup
	var lastLines syncLines
	scanPipe := func(r io.Reader) {
		defer outputWG.Done()
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			line := scanner.Text()
			lastLines.add(line)
			m.parseAuthOutputLine(sessionID, line, false)
		}
	}
	outputWG.Add(2)
	go scanPipe(stdout)
	go scanPipe(stderr)

	outputWG.Wait()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.expireSession(sessionID)
		}
		return
	}
	if waitErr != nil {
		msg := lastLines.summary()
		if msg == "" {
			msg = waitErr.Error()
		}
		m.failSession(sessionID, fmt.Sprintf("codex login failed: %s", msg))
		return
	}

	authFile := filepath.Join(codexHome, "auth.json")
	info, statErr := os.Stat(authFile)
	if statErr != nil || info.Size() == 0 {
		m.failSession(sessionID, "codex login completed without creating auth.json")
		return
	}

	acc := ctrl.pending
	acc.CodexHome = codexHome
	if acc.Protocol == "" {
		acc.Protocol = "cli"
	}
	if acc.Model == "" && acc.Protocol == "cli" {
		acc.Model = "codex-plan"
	}
	acc.LoggedIn = true
	acc.UpdatedAt = time.Now().UTC()
	m.succeedSession(sessionID, acc)
}

func (m *Manager) runHermesOAuth(ctx context.Context, sessionID string, ctrl *activeAuthControl) {
	sub := ctrl.pending.SubProvider
	if sub == "" {
		sub = "google-ai-ultra"
	}
	hermesHome := ctrl.pending.HermesHome
	var err error
	if hermesHome == "" {
		hermesHome, err = config.EnsureAccountHermesHome(m.dataDir, ctrl.pending.ID)
		if err != nil {
			m.failSession(sessionID, err.Error())
			return
		}
	} else {
		if err := os.MkdirAll(hermesHome, 0o700); err != nil {
			m.failSession(sessionID, fmt.Sprintf("create HERMES_HOME: %v", err))
			return
		}
		_ = os.Chmod(hermesHome, 0o700)
	}

	bin, ok := llm.ResolveCLIPath("hermes", ctrl.pending.CLIPath)
	if !ok {
		m.failSession(sessionID, "hermes CLI not found; run install_device_hermes.sh first")
		return
	}

	cmd := exec.CommandContext(ctx, bin, "auth", "add", sub, "--no-browser")
	cmd.Env = buildEnvWithMap(os.Environ(), m.GetProxyURL(), map[string]string{
		"SSH_TTY":     "1",
		"HERMES_HOME": hermesHome,
		"NO_COLOR":    "1",
		"CLICOLOR":    "0",
		"TERM":        "dumb",
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("hermes stdin pipe: %v", err))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("hermes stdout pipe: %v", err))
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("hermes stderr pipe: %v", err))
		return
	}

	m.mu.Lock()
	if m.active == ctrl {
		ctrl.stdin = stdin
	}
	m.mu.Unlock()

	if err := cmd.Start(); err != nil {
		m.failSession(sessionID, fmt.Sprintf("start hermes auth: %v", err))
		return
	}

	var outputWG sync.WaitGroup
	var lastLines syncLines
	scanPipe := func(r io.Reader) {
		defer outputWG.Done()
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			line := scanner.Text()
			lastLines.add(line)
			m.parseAuthOutputLine(sessionID, line, true)
		}
	}
	outputWG.Add(2)
	go scanPipe(stdout)
	go scanPipe(stderr)

	outputWG.Wait()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.expireSession(sessionID)
		}
		return
	}
	if waitErr != nil {
		msg := lastLines.summary()
		if msg == "" {
			msg = waitErr.Error()
		}
		m.failSession(sessionID, fmt.Sprintf("hermes auth failed: %s", msg))
		return
	}

	// Verify via official `hermes auth status <sub_provider>`.
	statusCtx, statusCancel := context.WithTimeout(ctx, 10*time.Second)
	defer statusCancel()
	statusCmd := exec.CommandContext(statusCtx, bin, "auth", "status", sub)
	statusCmd.Env = buildEnvWithMap(os.Environ(), m.GetProxyURL(), map[string]string{
		"HERMES_HOME": hermesHome,
	})
	if out, err := statusCmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		m.failSession(sessionID, fmt.Sprintf("hermes auth status check failed: %s", msg))
		return
	}

	acc := ctrl.pending
	acc.Protocol = "cli"
	acc.AuthMode = "hermes_oauth"
	acc.SubProvider = sub
	acc.HermesHome = hermesHome
	if acc.Model == "" {
		acc.Model = "gemini-4-hydrogen"
	}
	acc.LoggedIn = true
	acc.UpdatedAt = time.Now().UTC()
	m.succeedSession(sessionID, acc)
}

func (m *Manager) runAgyCodeAuth(ctx context.Context, sessionID string, ctrl *activeAuthControl) {
	bin, ok := llm.ResolveCLIPath("agy", ctrl.pending.CLIPath)
	if !ok {
		m.failSession(sessionID, "agy CLI not found; install agy or use Gemini API Key")
		return
	}

	cmd := exec.CommandContext(ctx, bin, "login", "--no-browser")
	cmd.Env = buildEnvWithMap(os.Environ(), m.GetProxyURL(), map[string]string{
		"NO_COLOR": "1",
		"CLICOLOR": "0",
		"TERM":     "dumb",
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("agy stdin pipe: %v", err))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("agy stdout pipe: %v", err))
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("agy stderr pipe: %v", err))
		return
	}

	m.mu.Lock()
	if m.active == ctrl {
		ctrl.stdin = stdin
	}
	m.mu.Unlock()

	if err := cmd.Start(); err != nil {
		m.failSession(sessionID, fmt.Sprintf("start agy login: %v", err))
		return
	}

	var outputWG sync.WaitGroup
	var lastLines syncLines
	scanPipe := func(r io.Reader) {
		defer outputWG.Done()
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			line := scanner.Text()
			lastLines.add(line)
			m.parseAuthOutputLine(sessionID, line, true)
		}
	}
	outputWG.Add(2)
	go scanPipe(stdout)
	go scanPipe(stderr)

	outputWG.Wait()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.expireSession(sessionID)
		}
		return
	}
	if waitErr != nil {
		msg := lastLines.summary()
		if msg == "" {
			msg = waitErr.Error()
		}
		m.failSession(sessionID, fmt.Sprintf("agy login failed: %s", msg))
		return
	}

	acc := ctrl.pending
	acc.Protocol = "cli"
	acc.AuthMode = "agy_code"
	if acc.Model == "" {
		acc.Model = "gemini-2.5-flash"
	}
	acc.LoggedIn = true
	acc.UpdatedAt = time.Now().UTC()
	m.succeedSession(sessionID, acc)
}

func (m *Manager) runGitHubDeviceFlow(ctx context.Context, sessionID, clientID string, ctrl *activeAuthControl) {
	httpClient, err := llm.NewHTTPClient(m.GetProxyURL(), 15*time.Second)
	if err != nil {
		m.failSession(sessionID, err.Error())
		return
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("scope", "read:user")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.githubDeviceCodeURL, strings.NewReader(form.Encode()))
	if err != nil {
		m.failSession(sessionID, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		m.failSession(sessionID, fmt.Sprintf("github device code request failed: %v", err))
		return
	}
	var dc struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
		ErrorDesc       string `json:"error_description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&dc)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || dc.DeviceCode == "" {
		msg := dc.ErrorDesc
		if msg == "" {
			msg = dc.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("status %d", resp.StatusCode)
		}
		m.failSession(sessionID, "github device flow error: "+msg)
		return
	}

	interval := time.Duration(dc.Interval) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	if dc.ExpiresIn > 0 {
		exp := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second).UTC()
		m.mu.Lock()
		if m.session.ID == sessionID && m.active == ctrl {
			ctrl.expiresAt = exp
			m.session.ExpiresAt = exp.Format(time.RFC3339)
		}
		m.mu.Unlock()
	}

	m.mu.Lock()
	if m.session.ID != sessionID {
		m.mu.Unlock()
		return
	}
	m.session.Flow = "device_code"
	m.session.State = "awaiting_user"
	m.session.VerificationURL = dc.VerificationURI
	m.session.UserCode = dc.UserCode
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()
	m.publishAuthUpdated(snap)

	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				m.expireSession(sessionID)
			}
			return
		case <-timer.C:
		}

		pollForm := url.Values{}
		pollForm.Set("client_id", clientID)
		pollForm.Set("device_code", dc.DeviceCode)
		pollForm.Set("grant_type", "urn:ietf:params:oauth:grant-type:device-code")

		pollReq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.githubAccessTokenURL, strings.NewReader(pollForm.Encode()))
		if err != nil {
			m.failSession(sessionID, err.Error())
			return
		}
		pollReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		pollReq.Header.Set("Accept", "application/json")

		pollResp, err := httpClient.Do(pollReq)
		if err != nil {
			continue
		}
		var tok struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			ErrorDesc   string `json:"error_description"`
		}
		_ = json.NewDecoder(io.LimitReader(pollResp.Body, 64*1024)).Decode(&tok)
		pollResp.Body.Close()

		if tok.AccessToken != "" {
			acc := ctrl.pending
			acc.Protocol = "openai_chat"
			acc.AuthMode = "github_device"
			acc.APIKey = tok.AccessToken
			if acc.BaseURL == "" {
				acc.BaseURL = "https://models.github.ai/inference"
			}
			if acc.Model == "" {
				acc.Model = "openai/gpt-4.1-mini"
			}
			acc.LoggedIn = true
			acc.UpdatedAt = time.Now().UTC()
			m.succeedSession(sessionID, acc)
			return
		}
		switch tok.Error {
		case "authorization_pending", "":
			continue
		case "slow_down":
			interval += 5 * time.Second
		case "expired_token":
			m.expireSession(sessionID)
			return
		default:
			msg := tok.ErrorDesc
			if msg == "" {
				msg = tok.Error
			}
			m.failSession(sessionID, "github authorization failed: "+msg)
			return
		}
	}
}

func stripANSIAndControl(s string) string {
	s = ansiOSCRe.ReplaceAllString(s, "")
	s = ansiCSIRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r", "")
	return s
}

func isDocsOrHelpURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	if strings.HasPrefix(host, "docs.") || strings.Contains(path, "/docs/") || strings.Contains(path, "oauth-over-ssh") {
		return true
	}
	if host == "hermes-agent.nousresearch.com" && (path == "/docs" || strings.HasPrefix(path, "/docs/")) {
		return true
	}
	return false
}

func normalizeLoopbackCallbackURL(raw string) string {
	trimmed := strings.TrimRight(raw, ".,;)]")
	u, err := url.Parse(trimmed)
	if err != nil || u.Port() == "" {
		return ""
	}
	path := u.Path
	if path == "" {
		path = "/oauth2callback"
	}
	return fmt.Sprintf("http://127.0.0.1:%s%s", u.Port(), path)
}

func (m *Manager) parseAuthOutputLine(sessionID, line string, allowCodeInput bool) {
	line = stripANSIAndControl(line)

	var urlMatch string
	for _, candidate := range urlPattern.FindAllString(line, -1) {
		candidate = strings.TrimRight(candidate, ".,;)]")
		if isDocsOrHelpURL(candidate) {
			continue
		}
		urlMatch = candidate
		break
	}

	lineWithoutHTTPS := urlPattern.ReplaceAllString(line, " ")
	callbackMatch := ""
	if cb := localCallbackPattern.FindString(lineWithoutHTTPS); cb != "" {
		callbackMatch = normalizeLoopbackCallbackURL(cb)
	}

	codeMatch := ""
	if sub := deviceCodePattern.FindStringSubmatch(lineWithoutHTTPS); len(sub) > 1 {
		codeMatch = sub[1]
	}

	lower := strings.ToLower(line)
	explicitCodePrompt := allowCodeInput && (callbackMatch != "" ||
		strings.Contains(lower, "callback") ||
		strings.Contains(lower, "redirect") ||
		strings.Contains(lower, "paste") ||
		strings.Contains(lower, "authorization code") ||
		strings.Contains(lower, "enter code") ||
		strings.Contains(lower, "enter the"))

	if urlMatch == "" && callbackMatch == "" && codeMatch == "" && !explicitCodePrompt {
		return
	}

	m.mu.Lock()
	if m.session.ID != sessionID {
		m.mu.Unlock()
		return
	}
	changed := false
	if callbackMatch != "" && m.active != nil && m.active.callbackURL == "" {
		m.active.callbackURL = callbackMatch
	}
	if urlMatch != "" && m.session.VerificationURL == "" {
		m.session.VerificationURL = urlMatch
		changed = true
	}
	if codeMatch != "" && m.session.UserCode != codeMatch {
		m.session.UserCode = codeMatch
		changed = true
	}

	if codeMatch != "" && !explicitCodePrompt {
		if m.session.Flow != "device_code" {
			m.session.Flow = "device_code"
			changed = true
		}
		if m.session.State != "awaiting_user" {
			m.session.State = "awaiting_user"
			changed = true
		}
		if m.session.NeedsCodeInput {
			m.session.NeedsCodeInput = false
			changed = true
		}
	} else if allowCodeInput && (explicitCodePrompt || (urlMatch != "" && m.session.UserCode == "")) {
		if m.session.Flow != "oauth_code" {
			m.session.Flow = "oauth_code"
			changed = true
		}
		if m.session.State != "awaiting_code" {
			m.session.State = "awaiting_code"
			changed = true
		}
		if !m.session.NeedsCodeInput {
			m.session.NeedsCodeInput = true
			changed = true
		}
		m.session.PromptHint = "扫码登录后，复制浏览器跳转后的完整回调链接或授权码提交"
	} else if (m.session.VerificationURL != "" || m.session.UserCode != "") && m.session.State == "starting" {
		if m.session.UserCode != "" {
			m.session.Flow = "device_code"
		}
		m.session.State = "awaiting_user"
		changed = true
	}
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()

	if changed {
		m.publishAuthUpdated(snap)
	}
}

func (m *Manager) succeedSession(sessionID string, acc config.AccountProfile) {
	m.mu.Lock()
	if m.session.ID != sessionID {
		m.mu.Unlock()
		return
	}
	if err := m.finalizeAccountLocked(acc); err != nil {
		m.session.State = "failed"
		m.session.Error = err.Error()
		m.session.NeedsCodeInput = false
		m.active = nil
		snap := m.snapshotSessionLocked()
		m.mu.Unlock()
		m.publishAuthUpdated(snap)
		return
	}
	m.session.State = "succeeded"
	m.session.NeedsCodeInput = false
	m.session.Error = ""
	m.active = nil
	llmCfg := acc.ToLLMConfig(m.proxy.ProxyURL)
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()

	if m.onActivate != nil {
		m.onActivate(llmCfg)
	}
	m.publishAuthUpdated(snap)
	m.publishAccountsUpdated()
}

func (m *Manager) finalizeAccountLocked(acc config.AccountProfile) error {
	norm := acc.ToLLMConfig(m.proxy.ProxyURL)
	acc.Protocol = norm.Protocol
	acc.AuthMode = norm.AuthMode
	acc.Region = norm.Region
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	acc.SubProvider = norm.SubProvider
	m.store.Upsert(acc)
	m.store.ActiveID = acc.ID
	return m.saveStoreLocked()
}

func (m *Manager) failSession(sessionID, errMsg string) {
	m.mu.Lock()
	if m.session.ID != sessionID {
		m.mu.Unlock()
		return
	}
	if m.session.State == "cancelled" {
		m.mu.Unlock()
		return
	}
	m.session.State = "failed"
	m.session.NeedsCodeInput = false
	m.session.Error = errMsg
	m.active = nil
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()

	m.publishAuthUpdated(snap)
}

func (m *Manager) expireSession(sessionID string) {
	m.mu.Lock()
	if m.session.ID != sessionID {
		m.mu.Unlock()
		return
	}
	m.session.State = "expired"
	m.session.NeedsCodeInput = false
	m.session.Error = "authorization session expired"
	m.active = nil
	snap := m.snapshotSessionLocked()
	m.mu.Unlock()

	m.publishAuthUpdated(snap)
}

func (m *Manager) saveStoreLocked() error {
	if m.dataDir == "" {
		return nil
	}
	return config.SaveAccountStore(m.dataDir, m.store)
}

func (m *Manager) publishAuthUpdated(sess AuthSession) {
	if m.bus == nil {
		return
	}
	m.bus.Publish(bus.Event{
		Type: "auth.updated",
		Payload: map[string]any{
			"session": sess,
		},
	})
}

func (m *Manager) publishAccountsUpdated() {
	if m.bus == nil {
		return
	}
	activeID, accounts := m.ListAccounts()
	m.bus.Publish(bus.Event{
		Type: "accounts.updated",
		Payload: map[string]any{
			"active_id": activeID,
			"accounts":  accounts,
		},
	})
}

func defaultAuthModeForStart(provider, protocol string) string {
	switch provider {
	case "openbmb":
		return "map_device"
	case "codex":
		if protocol == "openai_responses" || protocol == "openai_chat" {
			return "api_key"
		}
		return "codex_device"
	case "hermes":
		if protocol == "openai_chat" {
			return "api_key"
		}
		return "hermes_oauth"
	case "antigravity":
		if protocol == "cli" {
			return "agy_code"
		}
		return "api_key"
	case "github_copilot":
		return "github_device"
	case "qoder":
		return "pat"
	default:
		return "api_key"
	}
}

func defaultAccountName(provider, subProvider string) string {
	label := provider
	if spec, ok := config.LookupProviderSpec(provider); ok {
		label = spec.Label
	}
	if subProvider != "" {
		return fmt.Sprintf("%s (%s)", label, subProvider)
	}
	return label
}

func defaultAPIKeyPromptHint(provider, authMode string) string {
	switch provider {
	case "openbmb":
		return "请输入 OpenBMB MAP API Key"
	case "qoder":
		if authMode == "pat" {
			return "请输入 Qoder Personal Access Token (PAT)"
		}
		return "请输入 Qoder BYOK API Key"
	case "opencode":
		return "请输入 OpenCode Go/Zen API Key"
	case "claude_code":
		return "请输入 Claude Code / 路由 API Key 或 Auth Token"
	case "zcode":
		return "请输入 ZCode (智谱/Z.ai) API Key"
	case "workbuddy", "codebuddy":
		return "请输入腾讯云 Coding Plan API Key"
	default:
		return "请输入 API Key 或授权码"
	}
}

func buildEnvWithMap(base []string, proxyURL string, overrides map[string]string) []string {
	env := llm.AppendProxyEnv(base, proxyURL)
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

type syncLines struct {
	mu    sync.Mutex
	lines []string
}

func (s *syncLines) add(line string) {
	t := strings.TrimSpace(line)
	if t == "" {
		return
	}
	s.mu.Lock()
	if len(s.lines) >= 8 {
		s.lines = s.lines[1:]
	}
	s.lines = append(s.lines, t)
	s.mu.Unlock()
}

func (s *syncLines) summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.lines, " | ")
}
