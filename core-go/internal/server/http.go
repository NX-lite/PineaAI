package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/agent"
	"pinea-core/internal/auth"
	"pinea-core/internal/bthid"
	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/crush"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
)

const (
	Version             = "0.1.0"
	maxControlBodyBytes = 1 << 20  // 1 MiB
	maxMessageBodyBytes = 10 << 20 // 10 MiB
)

var validPathIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

type Server struct {
	store   *session.Store
	bus     *bus.Bus
	agent   *agent.Loop
	crush   *crush.Bridge
	bthid   *bthid.Manager
	mux     *http.ServeMux
	listen  string
	dataDir string

	authMu  sync.Mutex
	authMgr *auth.Manager
}

func New(listen string, store *session.Store, eventBus *bus.Bus, agentLoop *agent.Loop, btMgr *bthid.Manager) *Server {
	s := &Server{
		store:  store,
		bus:    eventBus,
		agent:  agentLoop,
		bthid:  btMgr,
		mux:    http.NewServeMux(),
		listen: listen,
	}
	s.routes()
	return s
}

func (s *Server) SetDataDir(dir string) {
	s.dataDir = strings.TrimSpace(dir)
}

func (s *Server) SetCrushBridge(bridge *crush.Bridge) {
	s.crush = bridge
}

func (s *Server) SetAuthManager(mgr *auth.Manager) {
	s.authMu.Lock()
	s.authMgr = mgr
	s.authMu.Unlock()
}

func (s *Server) hasAuthManager() bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	return s.authMgr != nil
}

func (s *Server) getAuthManager() (*auth.Manager, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authMgr != nil {
		return s.authMgr, nil
	}
	mgr, err := auth.NewManager(s.dataDir, s.bus, func(nextCfg config.LLMConfig) {
		if s.agent != nil {
			_, _ = s.agent.UpdateProvider(nextCfg)
		}
	})
	if err != nil {
		return nil, err
	}
	s.authMgr = mgr
	return mgr, nil
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /config/provider", s.handleGetProvider)
	s.mux.HandleFunc("POST /config/provider", s.handleSetProvider)
	s.mux.HandleFunc("GET /config/proxy", s.handleGetProxy)
	s.mux.HandleFunc("POST /config/proxy", s.handleSetProxy)

	s.mux.HandleFunc("GET /accounts", s.handleListAccounts)
	s.mux.HandleFunc("POST /accounts", s.handleUpsertAccount)
	s.mux.HandleFunc("POST /accounts/{id}/activate", s.handleActivateAccount)
	s.mux.HandleFunc("POST /accounts/{id}/model", s.handleUpdateAccountModel)
	s.mux.HandleFunc("PATCH /accounts/{id}/model", s.handleUpdateAccountModel)
	s.mux.HandleFunc("DELETE /accounts/{id}", s.handleDeleteAccount)
	s.mux.HandleFunc("POST /accounts/import", s.handleImportAccounts)

	s.mux.HandleFunc("POST /auth/start", s.handleAuthStart)
	s.mux.HandleFunc("GET /auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /auth/code", s.handleAuthCode)
	s.mux.HandleFunc("POST /auth/cancel", s.handleAuthCancel)
	s.mux.HandleFunc("POST /auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("GET /auth/network-check", s.handleNetworkCheck)
	s.mux.HandleFunc("GET /auth/map-binding", s.handleGetMAPBinding)
	s.mux.HandleFunc("POST /auth/map-binding/claim", s.handleClaimMAPBinding)

	s.mux.HandleFunc("GET /v1/models", s.handleOpenAIModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleOpenAIChatCompletions)

	s.mux.HandleFunc("GET /sessions", s.handleListSessions)
	s.mux.HandleFunc("POST /sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /sessions/{id}", s.handleGetSession)
	s.mux.HandleFunc("POST /sessions/{id}/messages", s.handlePostMessage)
	s.mux.HandleFunc("POST /permissions/{id}", s.handleResolvePermission)
	s.mux.HandleFunc("POST /estop", s.handleEStop)
	s.mux.HandleFunc("GET /events", handleSSE(s.bus))
	s.mux.HandleFunc("GET /internal/bthid/status", s.handleBTHIDStatus)
	s.mux.HandleFunc("POST /internal/bthid/action", s.handleBTHIDAction)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	btReady := false
	if s.bthid != nil {
		btReady = s.bthid.Status().Available
	}
	agentBackend := "builtin"
	crushReady := false
	if s.crush != nil && s.crush.IsReady() {
		agentBackend = "crush"
		crushReady = true
	}
	st := s.agent.GetHealthStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"version":       Version,
		"rss_mb":        readRSSMB(),
		"estop":         s.agent.IsEStop(),
		"bthid_ready":   btReady,
		"provider":      st.Provider,
		"protocol":      st.Protocol,
		"model":         st.Model,
		"account_id":    st.AccountID,
		"llm_ready":     st.Ready,
		"agent_backend": agentBackend,
		"crush_ready":   crushReady,
	})
}

func (s *Server) handleGetProvider(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.agent.GetProviderStatus())
}

func (s *Server) handleSetProvider(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider         string            `json:"provider"`
		Protocol         *string           `json:"protocol"`
		AuthMode         *string           `json:"auth_mode"`
		Region           *string           `json:"region"`
		Model            string            `json:"model"`
		BaseURL          string            `json:"base_url"`
		APIKey           *string           `json:"api_key"`
		ClearAPIKey      bool              `json:"clear_api_key"`
		CLIPath          *string           `json:"cli_path"`
		OpenCodeProvider *string           `json:"opencode_provider"`
		ProxyURL         *string           `json:"proxy_url"`
		ExtraHeaders     map[string]string `json:"extra_headers"`
		ModelAliases     map[string]string `json:"model_aliases"`
		SubProvider      *string           `json:"sub_provider"`
		Persist          *bool             `json:"persist"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}

	provider := strings.ToLower(strings.TrimSpace(body.Provider))
	if provider == "" {
		writeJSONError(w, http.StatusBadRequest, "provider is required")
		return
	}
	if !config.IsValidProvider(provider) {
		writeJSONError(w, http.StatusBadRequest, "unsupported provider: "+provider)
		return
	}

	baseURL := strings.TrimSpace(body.BaseURL)
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid base_url")
			return
		}
	}

	curCfg := s.agent.GetLLMConfig()
	sameProvider := provider == curCfg.Provider
	nextCfg := curCfg
	nextCfg.Provider = provider
	if m := strings.TrimSpace(body.Model); m != "" {
		nextCfg.Model = m
	} else if !sameProvider {
		nextCfg.Model = ""
	}
	if baseURL != "" {
		nextCfg.BaseURL = baseURL
	} else if !sameProvider {
		nextCfg.BaseURL = ""
	}

	if body.Protocol != nil {
		p := strings.ToLower(strings.TrimSpace(*body.Protocol))
		if p != "" && !config.IsValidProtocol(p) {
			writeJSONError(w, http.StatusBadRequest, "unsupported protocol: "+p)
			return
		}
		nextCfg.Protocol = p
	} else if !sameProvider {
		nextCfg.Protocol = ""
	}
	if body.AuthMode != nil {
		nextCfg.AuthMode = strings.ToLower(strings.TrimSpace(*body.AuthMode))
	} else if !sameProvider {
		nextCfg.AuthMode = ""
	}
	if body.Region != nil {
		nextCfg.Region = strings.ToLower(strings.TrimSpace(*body.Region))
	} else if !sameProvider {
		nextCfg.Region = ""
	}
	if body.SubProvider != nil {
		nextCfg.SubProvider = strings.TrimSpace(*body.SubProvider)
	} else if !sameProvider {
		nextCfg.SubProvider = ""
	}
	if body.ClearAPIKey {
		nextCfg.APIKey = ""
	} else if body.APIKey != nil {
		if k := strings.TrimSpace(*body.APIKey); k != "" {
			nextCfg.APIKey = k
		} else if !sameProvider {
			nextCfg.APIKey = ""
		}
	} else if !sameProvider {
		nextCfg.APIKey = ""
	}
	if body.CLIPath != nil {
		nextCfg.CLIPath = strings.TrimSpace(*body.CLIPath)
	} else if !sameProvider {
		nextCfg.CLIPath = ""
	}
	if body.OpenCodeProvider != nil {
		nextCfg.OpenCodeProvider = strings.TrimSpace(*body.OpenCodeProvider)
	} else if !sameProvider {
		nextCfg.OpenCodeProvider = ""
	}
	if body.ProxyURL != nil {
		if _, err := llm.ValidateProxyURL(*body.ProxyURL); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		nextCfg.ProxyURL = strings.TrimSpace(*body.ProxyURL)
	}
	if body.ExtraHeaders != nil {
		nextCfg.ExtraHeaders = body.ExtraHeaders
	} else if !sameProvider {
		nextCfg.ExtraHeaders = nil
	}
	if body.ModelAliases != nil {
		nextCfg.ModelAliases = body.ModelAliases
	} else if !sameProvider {
		nextCfg.ModelAliases = nil
	}
	if !sameProvider {
		nextCfg.AccountID = ""
		nextCfg.CodexHome = ""
		nextCfg.HermesHome = ""
		nextCfg.MapStateDir = ""
	}
	nextCfg = config.NormalizeLLMConfig(nextCfg)

	persist := body.Persist == nil || *body.Persist
	if persist && s.dataDir != "" {
		if err := config.SaveProviderOverride(s.dataDir, nextCfg); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	status, err := s.agent.UpdateProvider(nextCfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if persist && (s.dataDir != "" || s.hasAuthManager()) {
		mgr, err := s.getAuthManager()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := mgr.SyncActiveAccountFromConfig(nextCfg); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleListAccounts(w http.ResponseWriter, _ *http.Request) {
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	activeID, accounts := mgr.ListAccounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"active_id":     activeID,
		"accounts":      accounts,
		"presets":       llm.ProviderPresets(),
		"detected_clis": llm.DetectCLIs(),
	})
}

func (s *Server) handleUpsertAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID               string            `json:"id"`
		Name             string            `json:"name"`
		Provider         string            `json:"provider"`
		Protocol         string            `json:"protocol"`
		AuthMode         string            `json:"auth_mode"`
		Region           string            `json:"region"`
		BaseURL          string            `json:"base_url"`
		APIKey           string            `json:"api_key"`
		Model            string            `json:"model"`
		CLIPath          string            `json:"cli_path"`
		OpenCodeProvider string            `json:"opencode_provider"`
		ExtraHeaders     map[string]string `json:"extra_headers"`
		ModelAliases     map[string]string `json:"model_aliases"`
		SubProvider      string            `json:"sub_provider"`
		LoggedIn         *bool             `json:"logged_in"`
		Activate         *bool             `json:"activate"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	if body.ID != "" && !validPathIDRe.MatchString(body.ID) {
		writeJSONError(w, http.StatusBadRequest, "invalid account id")
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	loggedIn := body.APIKey != ""
	if body.LoggedIn != nil {
		loggedIn = *body.LoggedIn
	}
	activate := body.Activate == nil || *body.Activate

	acc := config.AccountProfile{
		ID:               body.ID,
		Name:             body.Name,
		Provider:         body.Provider,
		Protocol:         body.Protocol,
		AuthMode:         body.AuthMode,
		Region:           body.Region,
		BaseURL:          body.BaseURL,
		APIKey:           body.APIKey,
		Model:            body.Model,
		CLIPath:          body.CLIPath,
		OpenCodeProvider: body.OpenCodeProvider,
		ExtraHeaders:     body.ExtraHeaders,
		ModelAliases:     body.ModelAliases,
		SubProvider:      body.SubProvider,
		LoggedIn:         loggedIn,
		Source:           "manual",
	}

	redacted, err := mgr.UpsertAccount(acc, activate)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	activeID, _ := mgr.ListAccounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"active_id": activeID,
		"account":   redacted,
	})
}

func (s *Server) handleActivateAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validPathIDRe.MatchString(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid account id")
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	acc, err := mgr.ActivateAccount(id)
	if err != nil {
		if errors.Is(err, auth.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"active_id": acc.ID,
		"account":   acc,
		"status":    s.agent.GetProviderStatus(),
	})
}

func (s *Server) handleUpdateAccountModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validPathIDRe.MatchString(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid account id")
		return
	}
	var body struct {
		Model string `json:"model"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	model := strings.TrimSpace(body.Model)
	if model == "" {
		writeJSONError(w, http.StatusBadRequest, "model is required")
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	acc, activeID, err := mgr.UpdateAccountModel(id, model)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrAccountNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, auth.ErrInvalidInput):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"account":   acc,
		"active_id": activeID,
		"status":    s.agent.GetProviderStatus(),
	})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validPathIDRe.MatchString(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid account id")
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := mgr.DeleteAccount(id); err != nil {
		if errors.Is(err, auth.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	activeID, accounts := mgr.ListAccounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"active_id": activeID,
		"accounts":  accounts,
	})
}

func (s *Server) handleImportAccounts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HomeDir string `json:"home_dir"`
	}
	if !decodeOptionalJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	accounts, warnings, imported, err := mgr.ImportLocalConfigs(body.HomeDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	activeID, _ := mgr.ListAccounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"imported":  imported,
		"active_id": activeID,
		"accounts":  accounts,
		"warnings":  warnings,
	})
}

func (s *Server) handleAuthStart(w http.ResponseWriter, r *http.Request) {
	var req auth.StartAuthRequest
	if !decodeJSONBody(w, r, maxControlBodyBytes, &req) {
		return
	}
	if req.AccountID != "" && !validPathIDRe.MatchString(req.AccountID) {
		writeJSONError(w, http.StatusBadRequest, "invalid account_id")
		return
	}
	if req.BaseURL != "" {
		u, err := url.Parse(strings.TrimSpace(req.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid base_url")
			return
		}
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess, err := mgr.StartAuth(req)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": sess,
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, _ *http.Request) {
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": mgr.GetAuthStatus(),
	})
}

func (s *Server) handleAuthCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
		Code      string `json:"code"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess, err := mgr.SubmitCode(body.SessionID, body.Code)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrSessionNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, auth.ErrInvalidInput):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": sess,
	})
}

func (s *Server) handleAuthCancel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
	}
	if !decodeOptionalJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess, err := mgr.CancelAuth(body.SessionID)
	if err != nil {
		if errors.Is(err, auth.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": sess,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"account_id"`
	}
	if !decodeOptionalJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	if body.AccountID != "" && !validPathIDRe.MatchString(body.AccountID) {
		writeJSONError(w, http.StatusBadRequest, "invalid account_id")
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := mgr.Logout(body.AccountID); err != nil {
		if errors.Is(err, auth.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	activeID, accounts := mgr.ListAccounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"active_id": activeID,
		"accounts":  accounts,
	})
}

func (s *Server) handleGetProxy(w http.ResponseWriter, _ *http.Request) {
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"proxy_url": mgr.GetProxyURL(),
	})
}

func (s *Server) handleSetProxy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, err := mgr.SetProxyURL(body.ProxyURL)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.agent != nil {
		_, _ = s.agent.UpdateProxyURL(updated)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"proxy_url": updated,
	})
}

func (s *Server) handleNetworkCheck(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	results := mgr.CheckNetwork(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"proxy_url": mgr.GetProxyURL(),
		"results":   results,
	})
}

func (s *Server) handleGetMAPBinding(w http.ResponseWriter, _ *http.Request) {
	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	status, err := mgr.GetMAPBindingStatus()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"binding": status,
	})
}

func (s *Server) handleClaimMAPBinding(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var envelope struct {
		QRPayload json.RawMessage `json:"qr_payload"`
		Payload   json.RawMessage `json:"payload"`
		QR        json.RawMessage `json:"qr"`
		Type      string          `json:"type"`
	}
	if err := json.Unmarshal(rawBody, &envelope); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	extractQR := func(raw json.RawMessage) (string, bool) {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" {
			return "", false
		}
		if strings.HasPrefix(trimmed, `"`) {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return s, true
			}
		}
		return trimmed, true
	}

	var qrString string
	for _, cand := range []json.RawMessage{envelope.QRPayload, envelope.Payload, envelope.QR} {
		if s, ok := extractQR(cand); ok {
			qrString = s
			break
		}
	}
	if qrString == "" && envelope.Type == "maixcam_bind" {
		qrString = string(rawBody)
	}
	if strings.TrimSpace(qrString) == "" {
		writeJSONError(w, http.StatusBadRequest, "qr_payload is required")
		return
	}

	mgr, err := s.getAuthManager()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res, err := mgr.ClaimMAPBinding(r.Context(), qrString)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"claim_id":              res.ClaimID,
		"pairing_code":          res.PairingCode,
		"poll_interval_seconds": res.PollIntervalSeconds,
		"session":               res.Session,
	})
}

func (s *Server) handleListSessions(w http.ResponseWriter, _ *http.Request) {
	summaries := s.store.ListSessions()
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": summaries,
	})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	var sess *session.Session
	var err error
	if s.crush != nil && s.crush.IsReady() {
		sess, err = s.crush.CreateSession(r.Context(), body.Title)
	} else {
		sess, err = s.store.CreateSession(body.Title)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         sess.ID,
		"title":      sess.Title,
		"created_at": sess.CreatedAt,
	})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(id)
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "session not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	type messageView struct {
		Role      string    `json:"role"`
		Content   string    `json:"content"`
		Timestamp time.Time `json:"timestamp"`
	}
	msgs := make([]messageView, 0, len(sess.Messages))
	for _, m := range sess.Messages {
		msgs = append(msgs, messageView{
			Role:      m.Role,
			Content:   m.Content,
			Timestamp: m.Timestamp,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       sess.ID,
		"title":    sess.Title,
		"messages": msgs,
	})
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Content  string `json:"content"`
		Source   string `json:"source"`
		ImageB64 string `json:"image_b64"`
	}
	if !decodeJSONBody(w, r, maxMessageBodyBytes, &body) {
		return
	}

	var runID string
	var err error
	if s.agent != nil && s.agent.IsEStop() {
		err = agent.ErrEStopActive
	} else if s.crush != nil && s.crush.IsReady() {
		runID, err = s.crush.StartRun(r.Context(), id, body.Content, body.Source, body.ImageB64)
	} else {
		runID, err = s.agent.StartRun(id, body.Content, body.Source, body.ImageB64)
	}
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrEStopActive):
			writeJSON(w, http.StatusLocked, map[string]any{"error": "estop_active"})
		case errors.Is(err, session.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, "session not found")
		case errors.Is(err, agent.ErrEmptyPrompt):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id":     runID,
		"session_id": id,
	})
}

func (s *Server) handleResolvePermission(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Approved bool   `json:"approved"`
		Reason   string `json:"reason"`
		Scope    string `json:"scope"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	if s.crush != nil && s.crush.HasPermission(id) {
		ok, err := s.crush.ResolvePermissionWithScope(r.Context(), id, body.Approved, body.Reason, body.Scope)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		if ok {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
	}
	if !s.agent.ResolvePermission(id, body.Approved, body.Reason) {
		writeJSONError(w, http.StatusNotFound, "permission request not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleEStop(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Active bool   `json:"active"`
		Reason string `json:"reason"`
	}
	if !decodeJSONBody(w, r, maxControlBodyBytes, &body) {
		return
	}
	if s.bthid != nil {
		s.bthid.SetEStop(body.Active)
	}
	if s.crush != nil {
		_ = s.crush.SetEStop(r.Context(), body.Active)
	}
	s.agent.SetEStop(body.Active, body.Reason)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"estop": s.agent.IsEStop(),
	})
}

func (s *Server) handleBTHIDStatus(w http.ResponseWriter, _ *http.Request) {
	if s.bthid == nil {
		writeJSON(w, http.StatusOK, bthid.Status{
			Available: false,
			Paired:    false,
			Reason:    "bthid manager disabled",
		})
		return
	}
	writeJSON(w, http.StatusOK, s.bthid.Status())
}

func (s *Server) handleBTHIDAction(w http.ResponseWriter, r *http.Request) {
	if s.agent.IsEStop() {
		writeJSON(w, http.StatusLocked, map[string]any{
			"ok":    false,
			"error": "estop_active",
		})
		return
	}
	var act bthid.HIDAction
	if !decodeJSONBody(w, r, maxControlBodyBytes, &act) {
		return
	}
	if err := bthid.ValidateAction(act); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.bthid == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "bthid manager disabled",
		})
		return
	}
	if err := s.bthid.ExecuteAction(r.Context(), act); err != nil {
		switch {
		case errors.Is(err, bthid.ErrInvalidAction):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, bthid.ErrEStopActive):
			writeJSON(w, http.StatusLocked, map[string]any{
				"ok":    false,
				"error": "estop_active",
			})
		default:
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok":    false,
				"error": err.Error(),
			})
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"backend": "bt_hid",
	})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return false
	}
	return true
}

func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	if r.Body == nil {
		return true
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func readRSSMB() float64 {
	if raw, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) >= 2 {
			if pages, err := strconv.ParseFloat(fields[1], 64); err == nil {
				mb := (pages * float64(os.Getpagesize())) / (1024 * 1024)
				return float64(int(mb*100)) / 100
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	mb := float64(ms.Sys-ms.HeapReleased) / (1024 * 1024)
	return float64(int(mb*100)) / 100
}
