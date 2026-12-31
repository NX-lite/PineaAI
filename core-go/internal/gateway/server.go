package gateway

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/auth"
	"pinea-core/internal/bthid"
	"pinea-core/internal/hid"
	"pinea-core/internal/v2"
)

//go:embed static/index.html
var embeddedIndexHTML []byte

const maxRequestBodyBytes = 10 * 1024 * 1024

type GatewayOptions struct {
	DataDir       string
	WorkspaceDir  string
	FreeHandBin   string
	DeviceMCPURL  string
	Video         *VideoService
	HID           *hid.Manager
	BTHID         *bthid.Manager
	AuthMgr       *auth.Manager
	VoiceSidecar  string
	LanMCPEnabled bool
	MemoryBudget  *v2.MemoryBudgetConfig
	MemSampler    func() *int
}

// GatewayServer unifies Web Companion UI, V2 control plane, GUD video, HID/BTHID, and /mcp.
type GatewayServer struct {
	V2            *v2.V2Controller
	Video         *VideoService
	HID           *hid.Manager
	BTHID         *bthid.Manager
	AuthMgr       *auth.Manager
	voiceSidecar  string
	lanMCPEnabled bool
	startedAt     time.Time

	cfgMu     sync.Mutex
	uiMode    string
	voicePath string
	videoPath string
	hidPath   string
	voiceCfg  map[string]any
	videoCfg  map[string]any
	hidCfg    map[string]any

	authMu      sync.Mutex
	authSession map[string]any

	mcpMu       sync.Mutex
	mcpSessions map[string]mcpSessionEntry

	estopMu sync.Mutex
	estopCh chan struct{}
}

func NewGatewayServer(opts GatewayOptions) *GatewayServer {
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "/root/.pinea/data"
	}
	_ = os.MkdirAll(dataDir, 0o700)

	hidMgr := opts.HID
	if hidMgr == nil {
		hidMgr = hid.NewManager(hid.Options{BTHIDManager: opts.BTHID})
	}
	vidSvc := opts.Video
	if vidSvc == nil {
		vidSvc = NewVideoService(VideoOptions{
			Mode:      "auto",
			OnDisconn: func() { _ = hidMgr.ResetViewport() },
		})
	}

	ctrl := v2.NewV2Controller(v2.ControllerOptions{
		DataDir:      dataDir,
		WorkspaceDir: opts.WorkspaceDir,
		FreeHandBin:  opts.FreeHandBin,
		DeviceMCPURL: opts.DeviceMCPURL,
		MemoryBudget: opts.MemoryBudget,
		MemSampler:   opts.MemSampler,
		OnReleaseKey: func() { _ = hidMgr.ReleaseAll() },
	})

	s := &GatewayServer{
		V2:            ctrl,
		Video:         vidSvc,
		HID:           hidMgr,
		BTHID:         opts.BTHID,
		AuthMgr:       opts.AuthMgr,
		voiceSidecar:  strings.TrimRight(strings.TrimSpace(opts.VoiceSidecar), "/"),
		lanMCPEnabled: opts.LanMCPEnabled,
		startedAt:     time.Now(),
		uiMode:        "chat",
		voicePath:     filepath.Join(dataDir, "voice.json"),
		videoPath:     filepath.Join(dataDir, "video.json"),
		hidPath:       filepath.Join(dataDir, "hid.json"),
		mcpSessions:   make(map[string]mcpSessionEntry),
	}

	s.loadHardwareConfigs()
	ctrl.SetEStopHooks(func(active bool, reason string) {
		hidMgr.SetEStop(active)
		s.notifyEStopWaiters(active)
	}, func() bool {
		return hidMgr.IsEStop()
	})
	return s
}

func (s *GatewayServer) Close() {
	if s.V2 != nil && s.V2.FreeHand != nil {
		s.V2.FreeHand.HookBridge.Stop()
	}
	if s.Video != nil {
		s.Video.Close()
	}
	if s.HID != nil {
		s.HID.Close()
	}
}

func (s *GatewayServer) loadHardwareConfigs() {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.voiceCfg = readJSONFileOrDefault(s.voicePath, map[string]any{
		"wake_word":      "你好派大星",
		"asr_provider":   "sensevoice_npu",
		"tts_provider":   "melotts_npu",
		"trigger":        "ptt",
		"auto_tts_reply": false,
		"volume":         80,
		"muted":          false,
		"voice_enabled":  true,
	})
	s.videoCfg = readJSONFileOrDefault(s.videoPath, map[string]any{
		"source":   "gud",
		"fps":      20,
		"width":    1280,
		"height":   800,
		"quality":  75,
		"topology": "clone",
	})
	s.hidCfg = readJSONFileOrDefault(s.hidPath, map[string]any{
		"backend":      s.HID.CurrentBackend(),
		"pointer_mode": "touchpad",
		"speed":        1.0,
	})
}

func readJSONFileOrDefault(path string, def map[string]any) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return def
	}
	for k, v := range def {
		if _, exists := m[k]; !exists {
			m[k] = v
		}
	}
	return m
}

func writeJSONConfigFile(path string, m map[string]any) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := path + "." + randHexStr(4) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *GatewayServer) notifyEStopWaiters(active bool) {
	s.estopMu.Lock()
	if active && s.estopCh != nil {
		select {
		case <-s.estopCh:
		default:
			close(s.estopCh)
		}
		s.estopCh = nil
	}
	s.estopMu.Unlock()
}

func (s *GatewayServer) abortableWait(d time.Duration) error {
	if s.isEStopActive() {
		return hid.ErrEStopActive
	}
	s.estopMu.Lock()
	if s.estopCh == nil {
		s.estopCh = make(chan struct{})
	}
	ch := s.estopCh
	s.estopMu.Unlock()
	select {
	case <-ch:
		return hid.ErrEStopActive
	case <-time.After(d):
		if s.isEStopActive() {
			return hid.ErrEStopActive
		}
		return nil
	}
}

func (s *GatewayServer) isEStopActive() bool {
	return s.HID.IsEStop()
}

func (s *GatewayServer) hasBlockingRuns() bool {
	return len(s.V2.Accounts.ListAccountsRaw()) > 0 && s.V2.Scheduler.ReservedMiB() > 0
}

func (s *GatewayServer) buildStatusPayload() map[string]any {
	vMeta := s.Video.StatusMetadata()
	btStat := s.HID.BTStatus()
	ptrMode := s.HID.GetPointerMode()
	vp := s.HID.GetViewport()
	hBackends := s.HID.ListBackends()
	hStat := map[string]any{
		"backend":      s.HID.CurrentBackend(),
		"backends":     hBackends,
		"pointer_mode": ptrMode,
		"viewport":     vp,
		"estop":        s.HID.IsEStop(),
		"bt":           btStat,
	}
	var llmProv, llmModel string
	var llmReady bool
	if _, b, ok := s.V2.Accounts.ResolveCoordinatorBinding(); ok && b != nil {
		llmProv = b.Provider
		llmModel = b.Model
		llmReady = b.ApprovalStatus == v2.ApprovalPassed && (b.LoggedIn || strings.TrimSpace(b.APIKey) != "")
	}
	s.cfgMu.Lock()
	uiMode := s.uiMode
	voiceASR := firstNonEmpty(strVal(s.voiceCfg, "asr_provider"), strVal(s.voiceCfg, "stt_provider"), "sensevoice_npu")
	voiceTTS := firstNonEmpty(strVal(s.voiceCfg, "tts_provider"), "melotts_npu")
	voiceTrig := firstNonEmpty(strVal(s.voiceCfg, "trigger"), strVal(s.voiceCfg, "trigger_mode"), "ptt")
	s.cfgMu.Unlock()
	if uiMode == "" {
		uiMode = "chat"
	}

	return map[string]any{
		"ok":                    true,
		"mode":                  uiMode,
		"uptime_sec":            int(time.Since(s.startedAt).Seconds()),
		"estop":                 s.isEStopActive(),
		"estop_active":          s.isEStopActive(),
		"estop_version":         s.V2.Approvals.EStopVersion(),
		"controller_mode":       string(s.V2.Control.Mode()),
		"control_epoch":         s.V2.Control.ControlEpoch(),
		"video_source":          s.Video.CurrentSource(),
		"video_sources":         vMeta["video_sources"],
		"native_usb_kvm":        true,
		"gud_connected":         vMeta["gud_connected"],
		"baseline_complete":     vMeta["baseline_complete"],
		"connection_epoch":      vMeta["connection_epoch"],
		"video_protocol":        vMeta["video_protocol"],
		"desired_topology":      vMeta["desired_topology"],
		"config_seq":            vMeta["config_seq"],
		"display_config":        vMeta["display_config"],
		"hid_ready":             vMeta["hid_ready"],
		"hid_block_reason":      vMeta["hid_block_reason"],
		"video":                 vMeta,
		"width":                 vMeta["width"],
		"height":                vMeta["height"],
		"hid_backend":           s.HID.CurrentBackend(),
		"hid_backends":          hBackends,
		"hid_viewport":          vp,
		"pointer_mode":          ptrMode,
		"bt_hid_paired":         btStat.Paired,
		"hid":                   hStat,
		"screen_role":           string(s.Video.ScreenRole()),
		"connection_generation": s.Video.ConnectionGeneration(),
		"core_online":           true,
		"llm_provider":          llmProv,
		"llm_model":             llmModel,
		"llm_ready":             llmReady,
		"agent_backend":         "auto",
		"crush_ready":           false,
		"voice_asr":             voiceASR,
		"voice_tts":             voiceTTS,
		"voice_trigger":         voiceTrig,
		"lan_mcp_enabled":       s.lanMCPEnabled,
		"memory_mb":             readMemoryStats(),
	}
}

func readMemoryStats() map[string]float64 {
	rss := readRSSMB()
	avail := 0.0
	total := 0.0
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, ln := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(ln)
			if len(fields) < 2 {
				continue
			}
			kb, pErr := strconv.ParseFloat(fields[1], 64)
			if pErr != nil {
				continue
			}
			mb := float64(int(kb/102.4)) / 10.0
			switch {
			case strings.HasPrefix(ln, "MemAvailable:"):
				avail = mb
			case strings.HasPrefix(ln, "MemTotal:"):
				total = mb
			}
		}
	}
	return map[string]float64{
		"rss":       rss,
		"available": avail,
		"total":     total,
	}
}

func readRSSMB() float64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err == nil {
		for _, ln := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(ln, "VmRSS:") {
				fields := strings.Fields(ln)
				if len(fields) >= 2 {
					if kb, pErr := strconv.ParseFloat(fields[1], 64); pErr == nil {
						return float64(int(kb/102.4)) / 10.0
					}
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(int(float64(ms.Sys)/(1024*102.4))) / 10.0
}

func (s *GatewayServer) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("GET /api/v1/state", s.handleState)

	// Sessions & Runs
	mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /api/v1/sessions/{session_id}", s.handleGetSession)
	mux.HandleFunc("PATCH /api/v1/sessions/{session_id}", s.handlePatchSession)
	mux.HandleFunc("DELETE /api/v1/sessions/{session_id}", s.handleDeleteSession)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/compact", s.handleCompactSession)
	mux.HandleFunc("GET /api/v1/sessions/{session_id}/export", s.handleExportSession)
	mux.HandleFunc("GET /api/v1/sessions/{session_id}/messages", s.handleGetSessionMessages)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/messages", s.handlePostSessionMessage)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/attachments", s.handlePostSessionAttachment)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/cancel", s.handleCancelSession)

	mux.HandleFunc("GET /api/v1/runs", s.handleListRuns)
	mux.HandleFunc("GET /api/v1/runs/{run_id}", s.handleGetRun)
	mux.HandleFunc("POST /api/v1/runs/{run_id}/retry-summary", s.handleRetrySummary)
	mux.HandleFunc("POST /api/v1/runs/{run_id}/cancel", s.handleCancelRun)

	// Permissions & SSE & Chat
	mux.HandleFunc("GET /api/v1/permissions", s.handleListPermissions)
	mux.HandleFunc("POST /api/v1/permissions/{perm_id}", s.handleResolvePermission)
	mux.HandleFunc("GET /api/v1/events", s.handleEventsSSE)
	mux.HandleFunc("GET /api/v1/chat/events", s.handleEventsSSE)
	mux.HandleFunc("POST /api/v1/chat/send", s.handleChatSend)

	// Config
	mux.HandleFunc("GET /api/v1/config/agent", s.handleGetAgentConfig)
	mux.HandleFunc("POST /api/v1/config/agent", s.handleSetAgentConfig)
	mux.HandleFunc("PUT /api/v1/config/agent", s.handleSetAgentConfig)
	mux.HandleFunc("PATCH /api/v1/config/agent", s.handleSetAgentConfig)
	mux.HandleFunc("GET /api/v1/config/voice", s.handleGetVoiceConfig)
	mux.HandleFunc("POST /api/v1/config/voice", s.handleSetVoiceConfig)
	mux.HandleFunc("GET /api/v1/config/video", s.handleGetVideoConfig)
	mux.HandleFunc("POST /api/v1/config/video", s.handleSetVideoConfig)
	mux.HandleFunc("GET /api/v1/config/hid", s.handleGetHIDConfig)
	mux.HandleFunc("POST /api/v1/config/hid", s.handleSetHIDConfig)
	mux.HandleFunc("GET /api/v1/config/proxy", s.handleGetProxyConfig)
	mux.HandleFunc("POST /api/v1/config/proxy", s.handleSetProxyConfig)
	mux.HandleFunc("GET /api/v1/config/tools", s.handleGetToolsConfig)
	mux.HandleFunc("GET /api/v1/tools", s.handleGetToolsConfig)
	mux.HandleFunc("POST /api/v1/config/tools", s.handleSetToolsConfig)
	mux.HandleFunc("POST /api/v1/tools", s.handleSetToolsConfig)
	mux.HandleFunc("GET /api/v1/config/provider", s.handleGetProviderPresets)
	mux.HandleFunc("POST /api/v1/config/provider", s.handleSetProviderPreset)

	// External MCP Servers & Skills
	mux.HandleFunc("GET /api/v1/mcp/servers", s.handleListMCPServers)
	mux.HandleFunc("POST /api/v1/mcp/servers", s.handleUpsertMCPServer)
	mux.HandleFunc("PUT /api/v1/mcp/servers/{name}", s.handlePutMCPServer)
	mux.HandleFunc("DELETE /api/v1/mcp/servers/{name}", s.handleDeleteMCPServer)
	mux.HandleFunc("POST /api/v1/mcp/refresh", s.handleRefreshMCPAll)
	mux.HandleFunc("POST /api/v1/mcp/servers/{name}/refresh", s.handleRefreshMCPServer)

	mux.HandleFunc("GET /api/v1/skills", s.handleListSkills)
	mux.HandleFunc("POST /api/v1/skills", s.handleCreateSkill)
	mux.HandleFunc("PUT /api/v1/skills/{name}", s.handlePutSkill)
	mux.HandleFunc("DELETE /api/v1/skills/{name}", s.handleDeleteSkill)

	// Accounts & Role Bindings
	mux.HandleFunc("GET /api/v1/accounts", s.handleListAccounts)
	mux.HandleFunc("POST /api/v1/accounts", s.handleUpsertAccount)
	mux.HandleFunc("PUT /api/v1/accounts/{account_id}", s.handleUpdateAccount)
	mux.HandleFunc("PATCH /api/v1/accounts/{account_id}", s.handleUpdateAccount)
	mux.HandleFunc("POST /api/v1/accounts/import", s.handleImportAccounts)
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/activate", s.handleActivateAccount)
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/model", s.handleUpdateAccountModel)
	mux.HandleFunc("PATCH /api/v1/accounts/{account_id}/model", s.handleUpdateAccountModel)
	mux.HandleFunc("DELETE /api/v1/accounts/{account_id}", s.handleDeleteAccount)
	mux.HandleFunc("GET /api/v1/accounts/{account_id}/bindings", s.handleGetAccountBindings)
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/bindings", s.handleUpsertAccountBinding)
	mux.HandleFunc("DELETE /api/v1/accounts/{account_id}/bindings/{binding_id}", s.handleDeleteAccountBinding)
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/coordinator", s.handleSetCoordinatorBinding)
	mux.HandleFunc("PUT /api/v1/accounts/{account_id}/coordinator", s.handleSetCoordinatorBinding)
	mux.HandleFunc("POST /api/v1/roles/bindings", s.handleSetRoleBindings)
	mux.HandleFunc("GET /api/v1/accounts/{account_id}/models", s.handleDiscoverModels)
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/test", s.handleTestAccount)
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/verify-approval", s.handleVerifyAccountApproval)

	// Auth
	mux.HandleFunc("POST /api/v1/auth/start", s.handleAuthStart)
	mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /api/v1/auth/code", s.handleAuthCode)
	mux.HandleFunc("POST /api/v1/auth/cancel", s.handleAuthCancel)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/v1/auth/network-check", s.handleAuthNetworkCheck)
	mux.HandleFunc("GET /api/v1/auth/map-binding", s.handleAuthMAPBinding)
	mux.HandleFunc("POST /api/v1/auth/map-binding/claim", s.handleAuthMAPBindingClaim)
	mux.HandleFunc("GET /auth/go/{session_id}", s.handleAuthRedirect)

	// Control Plane
	mux.HandleFunc("GET /api/v1/control/preferred", s.handleGetPreferredControl)
	mux.HandleFunc("POST /api/v1/control/preferred", s.handleSetPreferredControl)
	mux.HandleFunc("PUT /api/v1/control/preferred", s.handleSetPreferredControl)
	mux.HandleFunc("DELETE /api/v1/control/preferred", s.handleClearPreferredControl)
	mux.HandleFunc("POST /api/v1/control/peers", s.handlePairControlPeer)
	mux.HandleFunc("POST /api/v1/control/mode", s.handleSetControlMode)
	mux.HandleFunc("GET /api/v1/control/requests", s.handleListControlRequests)
	mux.HandleFunc("POST /api/v1/control/requests", s.handleCreateControlRequest)
	mux.HandleFunc("POST /api/v1/control/requests/{request_id}/approve", s.handleApproveControlRequest)
	mux.HandleFunc("POST /api/v1/control/requests/{request_id}/reject", s.handleRejectControlRequest)
	mux.HandleFunc("POST /api/v1/control/requests/{request_id}/deny", s.handleRejectControlRequest)
	mux.HandleFunc("POST /api/v1/control/revoke", s.handleRevokeControl)
	mux.HandleFunc("POST /api/v1/control/takeover", s.handleRevokeControl)
	mux.HandleFunc("POST /api/v1/control/mcp", s.handleSetLANMCP)

	// Video, HID, Voice, System
	mux.HandleFunc("GET /api/v1/video/snapshot", s.handleVideoSnapshot)
	mux.HandleFunc("GET /api/v1/video/frame", s.handleVideoSnapshot)
	mux.HandleFunc("GET /api/v1/video/stream", s.handleVideoStream)
	mux.HandleFunc("GET /api/v1/video/display-config", s.handleGetDisplayConfig)
	mux.HandleFunc("POST /api/v1/video/display-config", s.handleSetDisplayConfig)
	mux.HandleFunc("POST /api/v1/video/topology", s.handleSetTopology)
	mux.HandleFunc("POST /api/v1/video/calibrate", s.handleCalibrateDisabled)
	mux.HandleFunc("POST /api/v1/video/push", s.handlePushVideoFrame)

	mux.HandleFunc("POST /api/v1/hid/action", s.handleHIDAction)
	mux.HandleFunc("POST /api/v1/hid/viewport", s.handleHIDViewport)
	mux.HandleFunc("GET /api/v1/hid/bt", s.handleGetBTHID)
	mux.HandleFunc("POST /api/v1/hid/bt", s.handlePostBTHID)

	mux.HandleFunc("POST /api/v1/mode", s.handleSetMode)
	mux.HandleFunc("POST /api/v1/estop", s.handleEStop)
	mux.HandleFunc("POST /api/v1/voice/speak", s.handleVoiceSpeak)
	mux.HandleFunc("POST /api/v1/voice/interrupt", s.handleVoiceInterrupt)
	mux.HandleFunc("POST /api/v1/voice/test", s.handleVoiceTest)

	mux.HandleFunc("GET /api/v1/system/diagnostics", s.handleSystemDiagnostics)
	mux.HandleFunc("GET /api/v1/system/logs", s.handleSystemLogs)
	mux.HandleFunc("GET /api/v1/system/network", s.handleSystemNetwork)

	// MCP Streamable HTTP
	mux.HandleFunc("GET /mcp", s.handleGetMCP)
	mux.HandleFunc("POST /mcp", s.handlePostMCP)
	mux.HandleFunc("DELETE /mcp", s.handleDeleteMCP)

	return bodySizeLimitMiddleware(mux, maxRequestBodyBytes)
}

func bodySizeLimitMiddleware(next http.Handler, maxBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "request_body_too_large"})
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *GatewayServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(embeddedIndexHTML)
}

func (s *GatewayServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"status":          "ok",
		"mode":            "v2",
		"core_online":     true,
		"controller_mode": string(s.V2.Control.Mode()),
		"memory_mb":       readRSSMB(),
	})
}

func (s *GatewayServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	cid, role, st, errBody := s.authenticateRESTLANPeer(r)
	if errBody != nil {
		writeJSON(w, st, errBody)
		return
	}
	if role == v2.RolePairedStatusOnly && cid != "" {
		res, err := s.V2.Control.GetStatus(cid, true, s.hasBlockingRuns())
		if err != nil {
			writeV2Error(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	writeJSON(w, http.StatusOK, s.buildStatusPayload())
}

func (s *GatewayServer) handleState(w http.ResponseWriter, r *http.Request) {
	_, role, st, errBody := s.authenticateRESTLANPeer(r)
	if errBody != nil {
		writeJSON(w, st, errBody)
		return
	}
	if role == v2.RolePairedStatusOnly {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
		return
	}
	snap, watermark, sub := s.V2.GetStateSnapshot()
	s.V2.Events.Unsubscribe(sub)
	sessionsPage, _ := s.V2.Sessions.ListSessions("", 0, 50)
	roleRefs := s.V2.Accounts.GetRoleRefs()

	out := map[string]any{
		"ok":        true,
		"watermark": watermark,
		"sessions":  sessionsPage,
		"accounts":  s.V2.Accounts.ListAccountsRedacted(),
		"control": map[string]any{
			"mode":          string(s.V2.Control.Mode()),
			"control_epoch": s.V2.Control.ControlEpoch(),
			"preferred_pc":  s.V2.Control.PreferredPCID(),
			"input_locked":  s.V2.Control.InputLocked(),
			"active_grant":  s.V2.Control.ActiveGrant(),
			"requests":      s.V2.Control.Requests(),
		},
	}
	for k, v := range snap {
		out[k] = v
	}
	for k, v := range roleRefs {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *GatewayServer) handleListSessions(w http.ResponseWriter, r *http.Request) {
	accID := r.URL.Query().Get("account_id")
	cursor, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	items, next := s.V2.Sessions.ListSessions(accID, cursor, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"sessions":    items,
		"next_cursor": next,
	})
}

func (s *GatewayServer) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, true)
	if !ok {
		return
	}
	accID := strings.TrimSpace(strVal(body, "account_id"))
	if accID == "" {
		accID = s.V2.Accounts.ActiveAccountID()
	}
	if accID == "" {
		accID = "default"
	}
	entry, err := s.V2.Sessions.CreateSession(accID, strVal(body, "title"), strVal(body, "session_id"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	_, _ = s.V2.Events.Publish("session.updated", map[string]any{"session": entry}, v2EventOpts(entry.SessionID))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": entry, "session_id": entry.SessionID})
}

func (s *GatewayServer) handleGetSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	if !isValidPathSegment(sid) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_session_id"})
		return
	}
	entry, err := s.V2.Sessions.GetIndexEntry(sid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	msgs, _, err := s.V2.Sessions.GetMessages(sid, 0, 50, 512*1024)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": entry, "messages": msgs})
}

func (s *GatewayServer) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	entry, err := s.V2.Sessions.RenameSession(sid, strVal(body, "title"), optIntPtr(body["expected_version"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": entry})
}

func (s *GatewayServer) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	deleted, err := s.V2.Sessions.DeleteSession(sid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	s.V2.Approvals.OnSessionDelete(sid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}

func (s *GatewayServer) handleCompactSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	keep := 6
	if k := optIntPtr(body["keep_recent"]); k != nil && *k > 0 {
		keep = *k
	}
	entry, err := s.V2.Sessions.CompactMessages(sid, strVal(body, "summary"), keep, optIntPtr(body["expected_version"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": entry})
}

func (s *GatewayServer) handleExportSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}
	incMedia := r.URL.Query().Get("include_media") == "true"
	raw, err := s.V2.Sessions.ExportSession(sid, format, incMedia)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	if format == "jsonl" {
		w.Header().Set("Content-Type", "application/x-ndjson")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(raw))
}

func (s *GatewayServer) handleGetSessionMessages(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	cursor, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	msgs, next, err := s.V2.Sessions.GetMessages(sid, cursor, limit, 512*1024)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": msgs, "next_cursor": next})
}

func (s *GatewayServer) handlePostSessionMessage(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	text := strVal(body, "text")
	if text == "" {
		text = strVal(body, "content")
	}
	asyncExec := true
	if v, exists := body["async"].(bool); exists {
		asyncExec = v
	}
	res, err := s.V2.SubmitMessage(v2.SubmitMessageOpts{
		SessionID:       sid,
		Text:            text,
		ImageB64:        strVal(body, "image_b64"),
		RequestID:       strVal(body, "request_id"),
		AccountRevision: optIntPtr(body["account_revision"]),
		Source:          strVal(body, "source"),
		AsyncExec:       asyncExec,
		ReplaceActive:   boolVal(body["replace_active"]),
	})
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": res, "run_id": res["run_id"], "session_id": sid})
}

func (s *GatewayServer) handlePostSessionAttachment(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	entry, err := s.V2.Sessions.GetIndexEntry(sid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	recs, err := s.V2.Sessions.Attachments.ValidateAndStoreTurnImages(entry.AccountID, sid, nil, strVal(body, "image_b64"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "attachments": recs})
}

func (s *GatewayServer) handleCancelSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	body, _ := readJSONObject(w, r, true)
	res := s.V2.CancelSession(sid, strVal(body, "run_id"))
	writeJSON(w, http.StatusOK, res)
}

func (s *GatewayServer) handleListRuns(w http.ResponseWriter, r *http.Request) {
	snap, _, sub := s.V2.GetStateSnapshot()
	s.V2.Events.Unsubscribe(sub)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runs": snap["runs"]})
}

func (s *GatewayServer) handleGetRun(w http.ResponseWriter, r *http.Request) {
	rid := r.PathValue("run_id")
	run := s.V2.GetRun(rid)
	if run == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "run_not_found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": run})
}

func (s *GatewayServer) handleRetrySummary(w http.ResponseWriter, r *http.Request) {
	rid := r.PathValue("run_id")
	res, err := s.V2.RetrySummary(rid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": res})
}

func (s *GatewayServer) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	rid := r.PathValue("run_id")
	run := s.V2.GetRun(rid)
	if run == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "run_not_found"})
		return
	}
	res := s.V2.CancelSession(run.SessionID, rid)
	writeJSON(w, http.StatusOK, res)
}

func (s *GatewayServer) handleListPermissions(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("session_id")
	rid := r.URL.Query().Get("run_id")
	items := s.V2.Approvals.ListPending(sid, rid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "permissions": items})
}

func (s *GatewayServer) handleResolvePermission(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("perm_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	approved, hasBool := body["approved"].(bool)
	if !hasBool {
		dec := strings.ToLower(strVal(body, "decision"))
		if dec == "approve" || dec == "allow" || dec == "approved" {
			approved = true
			hasBool = true
		} else if dec == "deny" || dec == "denied" || dec == "reject" {
			approved = false
			hasBool = true
		}
	}
	if !hasBool {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "approved boolean required"})
		return
	}
	scope := strVal(body, "scope")
	channel := strVal(body, "channel")
	var sidPtr *string
	if sid := strVal(body, "session_id"); sid != "" {
		sidPtr = &sid
	}
	res, err := s.V2.ResolveApproval(pid, approved, scope, channel, sidPtr)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *GatewayServer) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	lastID := r.Header.Get("Last-Event-ID")
	if lastID == "" {
		lastID = r.URL.Query().Get("last_event_id")
	}
	once := r.URL.Query().Get("once") == "1" || strings.EqualFold(r.URL.Query().Get("once"), "true")
	sub := s.V2.Events.Subscribe(lastID)
	defer s.V2.Events.Unsubscribe(sub)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, _ = w.Write([]byte(": connected\n\n"))
	flusher.Flush()

	if once {
		for _, ev := range sub.Drain() {
			_, _ = w.Write([]byte(v2.FormatSSE(ev)))
		}
		flusher.Flush()
		return
	}

	ctx := r.Context()
	go func() {
		<-ctx.Done()
		sub.Close()
	}()

	for {
		ev, ok, closed := sub.Pop(15 * time.Second)
		if !ok {
			if closed || ctx.Err() != nil {
				return
			}
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
			continue
		}
		if _, err := w.Write([]byte(v2.FormatSSE(ev))); err != nil {
			return
		}
		for _, extra := range sub.Drain() {
			if _, err := w.Write([]byte(v2.FormatSSE(extra))); err != nil {
				return
			}
		}
		flusher.Flush()
	}
}

func (s *GatewayServer) handleChatSend(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	sid := strings.TrimSpace(strVal(body, "session_id"))
	if sid == "" {
		items, _ := s.V2.Sessions.ListSessions("", 0, 1)
		if len(items) > 0 {
			sid = items[0].SessionID
		} else {
			accID := s.V2.Accounts.ActiveAccountID()
			if accID == "" {
				accID = "default"
			}
			entry, err := s.V2.Sessions.CreateSession(accID, "New Session", "")
			if err != nil {
				writeV2Error(w, err)
				return
			}
			sid = entry.SessionID
		}
	}
	src := strVal(body, "source")
	if src == "" {
		src = "web"
	}
	res, err := s.V2.SubmitMessage(v2.SubmitMessageOpts{
		SessionID:     sid,
		Text:          strVal(body, "text"),
		ImageB64:      strVal(body, "image_b64"),
		RequestID:     strVal(body, "request_id"),
		Source:        src,
		AsyncExec:     true,
		ReplaceActive: boolVal(body["replace_active"]),
	})
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sid,
		"run_id":     res["run_id"],
	})
}

func (s *GatewayServer) handleGetAgentConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": s.V2.GetAgentConfig()})
}

func (s *GatewayServer) handleSetAgentConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	cfg, err := s.V2.SetAgentConfig(body)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
}

func (s *GatewayServer) findOpenBMBVoiceCreds() (baseURL, apiKey string, hasKey bool) {
	if s.V2 == nil || s.V2.Accounts == nil {
		return "", "", false
	}
	for _, acc := range s.V2.Accounts.ListAccountsRaw() {
		if acc.Provider != "openbmb" {
			continue
		}
		for _, b := range acc.Bindings {
			if strings.TrimSpace(b.APIKey) != "" {
				u := strings.TrimSpace(b.BaseURL)
				if u == "" {
					u = "https://api.modelbest.cn/v1"
				}
				return u, strings.TrimSpace(b.APIKey), true
			}
		}
	}
	return "", "", false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func maskKeyHint(k string) string {
	k = strings.TrimSpace(k)
	if len(k) <= 6 {
		if k == "" {
			return ""
		}
		return "****"
	}
	return k[:3] + "..." + k[len(k)-4:]
}

func (s *GatewayServer) buildVoiceConfigPayloads(raw map[string]any) (redacted map[string]any, internal map[string]any) {
	internal = cloneAnyMap(raw)
	asrProv := strings.ToLower(firstNonEmpty(strVal(internal, "asr_provider"), strVal(internal, "stt_provider"), "sensevoice_npu"))
	if asrProv != "openai" && asrProv != "openbmb" && asrProv != "sensevoice_npu" {
		asrProv = "sensevoice_npu"
	}
	ttsProv := strings.ToLower(firstNonEmpty(strVal(internal, "tts_provider"), "melotts_npu"))
	if ttsProv != "openai" && ttsProv != "openbmb_voxcpm" && ttsProv != "melotts_npu" {
		ttsProv = "melotts_npu"
	}
	trig := strings.ToLower(firstNonEmpty(strVal(internal, "trigger"), strVal(internal, "trigger_mode"), "ptt"))
	if trig != "vad" {
		trig = "ptt"
	}
	internal["asr_provider"] = asrProv
	internal["tts_provider"] = ttsProv
	internal["trigger"] = trig

	obBase, obKey, hasOB := s.findOpenBMBVoiceCreds()
	asrKey := strVal(internal, "asr_api_key")
	ttsKey := strVal(internal, "tts_api_key")
	ttsSource := ""
	if asrProv == "openbmb" {
		if cur := strings.TrimSpace(strVal(internal, "asr_base_url")); cur == "" || cur == "https://api.openai.com/v1" {
			if obBase != "" {
				internal["asr_base_url"] = obBase
			} else {
				internal["asr_base_url"] = "https://api.modelbest.cn/v1"
			}
		}
		if asrKey == "" && hasOB {
			asrKey = obKey
			internal["asr_api_key"] = obKey
		}
	}
	if ttsProv == "openbmb_voxcpm" {
		if cur := strings.TrimSpace(strVal(internal, "tts_base_url")); cur == "" || cur == "https://api.openai.com/v1" {
			if obBase != "" {
				internal["tts_base_url"] = obBase
			} else {
				internal["tts_base_url"] = "https://api.modelbest.cn/v1"
			}
		}
		if curM := strings.TrimSpace(strVal(internal, "tts_model")); curM == "" || curM == "tts-1" {
			internal["tts_model"] = "VoxCPM2"
		}
		if ttsKey == "" && hasOB {
			ttsKey = obKey
			internal["tts_api_key"] = obKey
			ttsSource = "OpenBMB 账号密钥"
		} else if ttsKey != "" {
			ttsSource = "独立密钥"
		}
	} else if ttsKey != "" {
		ttsSource = "独立密钥"
	}

	safeCfg := cloneAnyMap(internal)
	delete(safeCfg, "asr_api_key")
	delete(safeCfg, "tts_api_key")

	redacted = cloneAnyMap(safeCfg)
	redacted["ok"] = true
	redacted["config"] = safeCfg
	redacted["active_asr"] = asrProv
	redacted["active_tts"] = ttsProv
	redacted["has_openbmb_key"] = hasOB
	redacted["has_asr_key"] = asrKey != ""
	redacted["asr_key_hint"] = maskKeyHint(asrKey)
	redacted["has_tts_key"] = ttsKey != ""
	redacted["tts_key_hint"] = maskKeyHint(ttsKey)
	redacted["tts_key_source"] = ttsSource
	return redacted, internal
}

func (s *GatewayServer) forwardVoiceConfig(cfg map[string]any) {
	if s.voiceSidecar == "" || cfg == nil {
		return
	}
	raw, _ := json.Marshal(cfg)
	go func() {
		cli := &http.Client{Timeout: 3 * time.Second}
		resp, err := cli.Post(s.voiceSidecar+"/api/v1/voice/config", "application/json", bytes.NewReader(raw))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
}

func (s *GatewayServer) handleGetVoiceConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.cfgMu.Lock()
	cp := cloneAnyMap(s.voiceCfg)
	s.cfgMu.Unlock()
	redacted, internal := s.buildVoiceConfigPayloads(cp)
	s.forwardVoiceConfig(internal)
	writeJSON(w, http.StatusOK, redacted)
}

func (s *GatewayServer) handleSetVoiceConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	s.cfgMu.Lock()
	if clearASR, _ := body["clear_asr_key"].(bool); clearASR {
		delete(s.voiceCfg, "asr_api_key")
	}
	if clearTTS, _ := body["clear_tts_key"].(bool); clearTTS {
		delete(s.voiceCfg, "tts_api_key")
	}
	for k, v := range body {
		if k == "clear_asr_key" || k == "clear_tts_key" || k == "use_openbmb_key" {
			continue
		}
		s.voiceCfg[k] = v
	}
	if useOB, _ := body["use_openbmb_key"].(bool); useOB {
		s.voiceCfg["tts_provider"] = "openbmb_voxcpm"
		delete(s.voiceCfg, "tts_api_key")
	}
	_ = writeJSONConfigFile(s.voicePath, s.voiceCfg)
	cp := cloneAnyMap(s.voiceCfg)
	s.cfgMu.Unlock()

	redacted, internal := s.buildVoiceConfigPayloads(cp)
	s.forwardVoiceConfig(internal)
	writeJSON(w, http.StatusOK, redacted)
}

func (s *GatewayServer) handleGetVideoConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.cfgMu.Lock()
	cp := cloneAnyMap(s.videoCfg)
	s.cfgMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cp})
}

func (s *GatewayServer) handleSetVideoConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	if src := strVal(body, "source"); src != "" {
		if _, err := s.Video.SetSource(src); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	s.cfgMu.Lock()
	for k, v := range body {
		s.videoCfg[k] = v
	}
	_ = writeJSONConfigFile(s.videoPath, s.videoCfg)
	cp := cloneAnyMap(s.videoCfg)
	s.cfgMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cp})
}

func (s *GatewayServer) handleGetHIDConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.cfgMu.Lock()
	cp := cloneAnyMap(s.hidCfg)
	cp["backend"] = s.HID.CurrentBackend()
	cp["pointer_mode"] = s.HID.GetPointerMode()
	s.cfgMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cp})
}

func (s *GatewayServer) handleSetHIDConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	if back := strVal(body, "backend"); back != "" {
		if _, err := s.HID.SetBackend(back); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	if pm := strVal(body, "pointer_mode"); pm != "" {
		if _, err := s.HID.ConfigurePointerMode(pm, nil, nil, nil, nil, nil, nil, nil, nil); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	s.cfgMu.Lock()
	for k, v := range body {
		s.hidCfg[k] = v
	}
	_ = writeJSONConfigFile(s.hidPath, s.hidCfg)
	cp := cloneAnyMap(s.hidCfg)
	s.cfgMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cp})
}

func (s *GatewayServer) handleGetProxyConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "proxy": s.V2.Accounts.GetProxyConfig()})
}

func (s *GatewayServer) handleSetProxyConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	enabled := boolVal(body["enabled"])
	if _, exists := body["enabled"]; !exists {
		enabled = strings.TrimSpace(strVal(body, "proxy_url")) != ""
	}
	cfg, err := s.V2.Accounts.SetProxyConfig(enabled, optStrPtr(body["proxy_url"]), optStrPtr(body["no_proxy"]), boolVal(body["clear_proxy_url"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "proxy": cfg})
}

func (s *GatewayServer) handleGetToolsConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": s.V2.Tools.ListTools(false)})
}

func (s *GatewayServer) handleSetToolsConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	var disabled []string
	if raw, ok := body["disabled_tools"].([]any); ok {
		for _, item := range raw {
			disabled = append(disabled, fmt.Sprint(item))
		}
	}
	var enabledMap map[string]bool
	if raw, ok := body["enabled_map"].(map[string]any); ok {
		enabledMap = make(map[string]bool, len(raw))
		for k, v := range raw {
			if b, isB := v.(bool); isB {
				enabledMap[k] = b
			}
		}
	}
	tools, err := s.V2.SetToolsConfig(disabled, enabledMap)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": tools})
}

func (s *GatewayServer) handleGetProviderPresets(w http.ResponseWriter, r *http.Request) {
	_ = r
	var activeRedacted any
	aid := s.V2.Accounts.ActiveAccountID()
	if acc, ok := s.V2.Accounts.ActiveAccount(); ok && acc != nil {
		activeRedacted = acc.Redact(acc.AccountID == aid)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"presets":        v2.V2ProviderPresets(),
		"active_account": activeRedacted,
	})
}

func (s *GatewayServer) handleSetProviderPreset(w http.ResponseWriter, r *http.Request) {
	s.handleUpsertAccount(w, r)
}

func (s *GatewayServer) handleListMCPServers(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "servers": s.V2.Tools.ListServers()})
}

func (s *GatewayServer) handleUpsertMCPServer(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	refresh := boolVal(body["refresh"])
	srv, err := s.V2.Tools.UpsertServer(body, refresh)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server": srv, "servers": s.V2.Tools.ListServers()})
}

func (s *GatewayServer) handlePutMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	body["name"] = name
	refresh := boolVal(body["refresh"])
	srv, err := s.V2.Tools.UpsertServer(body, refresh)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server": srv, "servers": s.V2.Tools.ListServers()})
}

func (s *GatewayServer) handleDeleteMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	deleted := s.V2.Tools.DeleteServer(name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "servers": s.V2.Tools.ListServers()})
}

func (s *GatewayServer) handleRefreshMCPAll(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.V2.Tools.RefreshAllEnabledAsync(10 * time.Second)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "servers": s.V2.Tools.ListServers()})
}

func (s *GatewayServer) handleRefreshMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	tools, err := s.V2.Tools.RefreshServer(r.Context(), name)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "tools": tools})
}

func (s *GatewayServer) handleListSkills(w http.ResponseWriter, r *http.Request) {
	inc := r.URL.Query().Get("include_content") == "true" || r.URL.Query().Get("include_content") == "1"
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skills": s.V2.Skills.ListSkills(inc)})
}

func (s *GatewayServer) handleCreateSkill(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	sk, err := s.V2.Skills.UpsertSkill(strVal(body, "name"), strVal(body, "content"), strVal(body, "description"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": sk})
}

func (s *GatewayServer) handlePutSkill(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	sk, err := s.V2.Skills.UpsertSkill(name, strVal(body, "content"), strVal(body, "description"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": sk})
}

func (s *GatewayServer) handleDeleteSkill(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	deleted, err := s.V2.Skills.DeleteSkill(name)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}

func (s *GatewayServer) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	_ = r
	refs := s.V2.Accounts.GetRoleRefs()
	out := map[string]any{
		"ok":        true,
		"active_id": s.V2.Accounts.ActiveAccountID(),
		"accounts":  s.V2.Accounts.ListAccountsRedacted(),
	}
	for k, v := range refs {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *GatewayServer) handleUpsertAccount(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	accID := strings.TrimSpace(strVal(body, "account_id"))
	if accID == "" {
		accID = "acc_" + randHexStr(4)
	}
	opts := buildUpsertAccountOpts(accID, body)
	acc, err := s.V2.Accounts.UpsertAccount(opts)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	if acc.AccountID == s.V2.Accounts.ActiveAccountID() {
		s.V2.Approvals.OnAccountSwitch()
	}
	_, _ = s.V2.Events.Publish("accounts.updated", map[string]any{"active_id": s.V2.Accounts.ActiveAccountID()}, v2EventOpts())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"account":   acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID()),
		"active_id": s.V2.Accounts.ActiveAccountID(),
		"accounts":  s.V2.Accounts.ListAccountsRedacted(),
	})
}

func (s *GatewayServer) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	if !isValidPathSegment(accID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_account_id"})
		return
	}
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	opts := buildUpsertAccountOpts(accID, body)
	acc, err := s.V2.Accounts.UpsertAccount(opts)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	_, _ = s.V2.Events.Publish("accounts.updated", map[string]any{"active_id": s.V2.Accounts.ActiveAccountID()}, v2EventOpts())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"account":  acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID()),
		"accounts": s.V2.Accounts.ListAccountsRedacted(),
	})
}

func buildUpsertAccountOpts(accID string, body map[string]any) v2.UpsertAccountOpts {
	var apiKeyPtr *string
	if v, ok := body["api_key"].(string); ok {
		apiKeyPtr = &v
	}
	var loggedInPtr *bool
	if v, ok := body["logged_in"].(bool); ok {
		loggedInPtr = &v
	}
	activate := true
	if v, ok := body["activate"].(bool); ok {
		activate = v
	}
	return v2.UpsertAccountOpts{
		AccountID:            accID,
		Name:                 strVal(body, "name"),
		Provider:             strVal(body, "provider"),
		Protocol:             strVal(body, "protocol"),
		AuthMode:             strVal(body, "auth_mode"),
		BaseURL:              strVal(body, "base_url"),
		Model:                strVal(body, "model"),
		APIKey:               apiKeyPtr,
		KeyAction:            strVal(body, "key_action"),
		ClearAPIKey:          boolVal(body["clear_api_key"]),
		Activate:             activate,
		SubProvider:          optStrPtr(body["sub_provider"]),
		Region:               optStrPtr(body["region"]),
		CLIPath:              optStrPtr(body["cli_path"]),
		OpenCodeProvider:     optStrPtr(body["opencode_provider"]),
		BillingMode:          optStrPtr(body["billing_mode"]),
		CoordinatorBindingID: optStrPtr(body["coordinator_binding_id"]),
		ExecutionBindingID:   optStrPtr(body["execution_binding_id"]),
		ExtraHeaders:         strMapFromAnyVal(body["extra_headers"]),
		ModelAliases:         strMapFromAnyVal(body["model_aliases"]),
		LoggedIn:             loggedInPtr,
		Source:               strVal(body, "source"),
	}
}

func (s *GatewayServer) handleImportAccounts(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	var items []map[string]any
	if rawArr, ok := body["accounts"].([]any); ok {
		for _, item := range rawArr {
			if m, ok := item.(map[string]any); ok {
				items = append(items, m)
			}
		}
	}
	imported, err := s.V2.Accounts.ImportAccounts(items, strVal(body, "activate_id"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "imported": imported, "accounts": s.V2.Accounts.ListAccountsRedacted()})
}

func (s *GatewayServer) handleActivateAccount(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	acc, err := s.V2.Accounts.ActivateAccount(accID)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	s.V2.Approvals.OnAccountSwitch()
	_, _ = s.V2.Events.Publish("accounts.updated", map[string]any{"active_id": accID}, v2EventOpts())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active_id": accID, "account": acc.Redact(true)})
}

func (s *GatewayServer) handleUpdateAccountModel(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	acc, err := s.V2.Accounts.UpdateExecutionModel(accID, strVal(body, "model"), strVal(body, "binding_id"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID())})
}

func (s *GatewayServer) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	deleted, err := s.V2.Accounts.DeleteAccount(accID)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	s.V2.Approvals.OnAccountSwitch()
	_, _ = s.V2.Events.Publish("accounts.updated", map[string]any{"active_id": s.V2.Accounts.ActiveAccountID()}, v2EventOpts())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "accounts": s.V2.Accounts.ListAccountsRedacted()})
}

func (s *GatewayServer) handleGetAccountBindings(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	acc, ok := s.V2.Accounts.GetAccount(accID)
	if !ok || acc == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account_not_found"})
		return
	}
	red := acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"account_id":             acc.AccountID,
		"coordinator_binding_id": acc.CoordinatorBindingID,
		"execution_binding_id":   acc.ExecutionBindingID,
		"bindings":               red["bindings"],
	})
}

func (s *GatewayServer) handleUpsertAccountBinding(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	bid := strings.TrimSpace(strVal(body, "binding_id"))
	if bid == "" {
		bid = "bind_" + randHexStr(4)
	}
	entry := v2.BindingEntry{
		BindingID:        bid,
		Role:             strVal(body, "role"),
		Provider:         strVal(body, "provider"),
		Protocol:         strVal(body, "protocol"),
		AuthMode:         strVal(body, "auth_mode"),
		BaseURL:          strVal(body, "base_url"),
		Model:            strVal(body, "model"),
		APIKey:           strVal(body, "api_key"),
		SubProvider:      strVal(body, "sub_provider"),
		Region:           strVal(body, "region"),
		CLIPath:          strVal(body, "cli_path"),
		OpenCodeProvider: strVal(body, "opencode_provider"),
		ExtraHeaders:     strMapFromAnyVal(body["extra_headers"]),
		ModelAliases:     strMapFromAnyVal(body["model_aliases"]),
		LoggedIn:         boolVal(body["logged_in"]),
		BillingMode:      strVal(body, "billing_mode"),
		Source:           strVal(body, "source"),
	}
	if entry.APIKey != "" {
		entry.LoggedIn = true
	}
	acc, err := s.V2.Accounts.AddOrUpdateBinding(accID, entry, strVal(body, "key_action"), boolVal(body["clear_api_key"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID())})
}

func (s *GatewayServer) handleDeleteAccountBinding(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	bid := r.PathValue("binding_id")
	acc, err := s.V2.Accounts.RemoveBinding(accID, bid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID())})
}

func (s *GatewayServer) handleSetCoordinatorBinding(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	acc, err := s.V2.Accounts.SetCoordinatorBinding(accID, strVal(body, "binding_id"), optIntPtr(body["expected_revision"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID())})
}

func (s *GatewayServer) handleSetRoleBindings(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	cAcc := optStrPtr(body["coordinator_account_id"])
	cBid := optStrPtr(body["coordinator_binding_id"])
	eAcc := optStrPtr(body["execution_account_id"])
	eBid := optStrPtr(body["execution_binding_id"])

	for _, pair := range []struct {
		key   string
		coord bool
	}{{"coordinator_ref", true}, {"execution_ref", false}} {
		if raw := body[pair.key]; raw != nil {
			var aP, bP string
			if refStr, ok := raw.(string); ok && strings.Contains(refStr, "::") {
				parts := strings.SplitN(refStr, "::", 2)
				aP, bP = parts[0], parts[1]
			} else if refMap, ok := raw.(map[string]any); ok {
				aP = strVal(refMap, "account_id")
				bP = strVal(refMap, "binding_id")
			}
			if aP != "" || bP != "" {
				if pair.coord {
					cAcc, cBid = &aP, &bP
				} else {
					eAcc, eBid = &aP, &bP
				}
			}
		}
	}

	res, err := s.V2.Accounts.SetRoleBindings(cAcc, cBid, eAcc, eBid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	_, _ = s.V2.Events.Publish("accounts.updated", res, v2EventOpts())
	out := map[string]any{"ok": true, "accounts": s.V2.Accounts.ListAccountsRedacted()}
	for k, v := range res {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *GatewayServer) handleDiscoverModels(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	bid := r.URL.Query().Get("binding_id")
	acc, ok := s.V2.Accounts.GetAccount(accID)
	if !ok || acc == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account_not_found"})
		return
	}
	res := v2.DiscoverModels(r.Context(), *acc, s.V2.Accounts.GetProxyConfig(), bid)
	res["ok"] = true
	writeJSON(w, http.StatusOK, res)
}

func (s *GatewayServer) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	body, _ := readJSONObject(w, r, true)
	acc, ok := s.V2.Accounts.GetAccount(accID)
	if !ok || acc == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account_not_found"})
		return
	}
	res := v2.TestCredentials(r.Context(), *acc, s.V2.Accounts.GetProxyConfig(), strVal(body, "binding_id"))
	writeJSON(w, http.StatusOK, res)
}

func (s *GatewayServer) handleVerifyAccountApproval(w http.ResponseWriter, r *http.Request) {
	accID := r.PathValue("account_id")
	body, _ := readJSONObject(w, r, true)
	res, err := s.V2.VerifyBindingApproval(r.Context(), accID, strVal(body, "binding_id"), nil)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *GatewayServer) handleGetPreferredControl(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"mode":          string(s.V2.Control.Mode()),
		"control_epoch": s.V2.Control.ControlEpoch(),
		"preferred_pc":  s.V2.Control.PreferredPCID(),
		"peers":         s.V2.Control.Peers(),
		"active_grant":  s.V2.Control.ActiveGrant(),
	})
}

func (s *GatewayServer) handleSetPreferredControl(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	pcID := strVal(body, "pc_id")
	if pcID == "" {
		pcID = strVal(body, "client_id")
	}
	if pcID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "pc_id_required"})
		return
	}
	info := s.V2.Control.SetPreferredPC(pcID, nil, strVal(body, "allowed_target_id"), strVal(body, "allowed_screen_id"), optIntPtr(body["allowed_connection_generation"]), strVal(body, "label"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer": info, "control_epoch": s.V2.Control.ControlEpoch()})
}

func (s *GatewayServer) handleClearPreferredControl(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.V2.Control.ClearPreferredPC()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "control_epoch": s.V2.Control.ControlEpoch()})
}

func (s *GatewayServer) handlePairControlPeer(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	cid := strVal(body, "client_id")
	role := v2.PairingRole(strVal(body, "role"))
	if role == "" {
		role = v2.RolePairedStatusOnly
	}
	info := s.V2.Control.PairClient(cid, role, strVal(body, "label"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer": info})
}

func (s *GatewayServer) handleSetControlMode(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	res, err := s.V2.Control.HandoffMode(v2.ControllerMode(strVal(body, "mode")), defaultStrVal(strVal(body, "actor"), "user"))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *GatewayServer) handleListControlRequests(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "requests": s.V2.Control.Requests()})
}

func (s *GatewayServer) handleCreateControlRequest(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	cid := strVal(body, "client_id")
	if cid == "" {
		cid = r.Header.Get("X-Pinea-Client-Id")
	}
	reqID := strVal(body, "request_id")
	if reqID == "" {
		reqID = "creq_" + randHexStr(4)
	}
	ttl := 60.0
	if v, ok := body["ttl_sec"].(float64); ok && v > 0 {
		ttl = v
	}
	status, req, err := s.V2.Control.RequestControl(cid, reqID, defaultStrVal(strVal(body, "target_id"), "pc_primary"), v2.DisplayRole(strVal(body, "display_role")), strVal(body, "purpose"), ttl, strVal(body, "run_id"), intFromAnyVal(body["account_revision"]), strVal(body, "screen_id"), optIntPtr(body["connection_generation"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, status, map[string]any{"ok": true, "request": req})
}

func (s *GatewayServer) handleApproveControlRequest(w http.ResponseWriter, r *http.Request) {
	rid := r.PathValue("request_id")
	body, _ := readJSONObject(w, r, true)
	actor := defaultStrVal(strVal(body, "approved_by"), "user")
	grant, err := s.V2.Control.ApproveControlRequest(rid, actor, boolVal(body["cloud_export"]))
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "grant": grant})
}

func (s *GatewayServer) handleRejectControlRequest(w http.ResponseWriter, r *http.Request) {
	rid := r.PathValue("request_id")
	req, err := s.V2.Control.RejectControlRequest(rid)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "request": req})
}

func (s *GatewayServer) handleRevokeControl(w http.ResponseWriter, r *http.Request) {
	_ = r
	res, err := s.V2.Control.HandoffMode(v2.ModeLocal, "user")
	if err != nil {
		writeV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *GatewayServer) handleSetLANMCP(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	if en, has := body["enabled"].(bool); has {
		s.lanMCPEnabled = en
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lan_mcp_enabled": s.lanMCPEnabled})
}

func (s *GatewayServer) handleVideoSnapshot(w http.ResponseWriter, r *http.Request) {
	cid, role, st, errBody := s.authenticateRESTLANPeer(r)
	if errBody != nil {
		writeJSON(w, st, errBody)
		return
	}
	if role == v2.RolePairedStatusOnly {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
		return
	}
	src := r.URL.Query().Get("source")
	frame, meta, err := s.Video.GetSnapshotWithMeta(src)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "video capture unavailable: " + err.Error()})
		return
	}
	if role == v2.RolePreferredPC && cid != "" {
		if _, pErr := s.V2.Control.GetPreviewFrame(cid, meta); pErr != nil {
			writeV2Error(w, pErr)
			return
		}
	}
	if r.URL.Query().Get("format") == "json" {
		writeJSON(w, http.StatusOK, map[string]any{
			"image_b64":             base64.StdEncoding.EncodeToString(frame.JPEG),
			"width":                 frame.Width,
			"height":                frame.Height,
			"timestamp":             frame.Timestamp,
			"source":                frame.Source,
			"frame_id":              meta.FrameID,
			"connection_generation": meta.ConnectionGeneration,
			"screen_role":           string(meta.DisplayRole),
		})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Width", strconv.Itoa(frame.Width))
	w.Header().Set("X-Frame-Height", strconv.Itoa(frame.Height))
	w.Header().Set("X-Frame-Timestamp", fmt.Sprintf("%.6f", frame.Timestamp))
	w.Header().Set("X-Video-Source", frame.Source)
	w.Header().Set("X-Frame-Id", meta.FrameID)
	w.Header().Set("X-Connection-Generation", strconv.Itoa(meta.ConnectionGeneration))
	w.Header().Set("X-Screen-Role", string(meta.DisplayRole))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(frame.JPEG)
}

func (s *GatewayServer) handleVideoStream(w http.ResponseWriter, r *http.Request) {
	_, role, st, errBody := s.authenticateRESTLANPeer(r)
	if errBody != nil {
		writeJSON(w, st, errBody)
		return
	}
	if role == v2.RolePairedStatusOnly {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": string(v2.ErrScopeDenied)})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	fps := 20.0
	if q := r.URL.Query().Get("fps"); q != "" {
		if f, err := strconv.ParseFloat(q, 64); err == nil && f >= 1 && f <= 30 {
			fps = f
		}
	}
	maxFrames, _ := strconv.Atoi(r.URL.Query().Get("max_frames"))
	src := r.URL.Query().Get("source")

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	w.Header().Set("Cache-Control", "no-store")

	interval := time.Duration(float64(time.Second) / fps)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	count := 0
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			frame, err := s.Video.GetSnapshot(src)
			if err != nil {
				continue
			}
			hdr := fmt.Sprintf("--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame.JPEG))
			if _, err := io.WriteString(w, hdr); err != nil {
				return
			}
			if _, err := w.Write(frame.JPEG); err != nil {
				return
			}
			if _, err := io.WriteString(w, "\r\n"); err != nil {
				return
			}
			flusher.Flush()
			count++
			if maxFrames > 0 && count >= maxFrames {
				return
			}
		}
	}
}

func (s *GatewayServer) handleGetDisplayConfig(w http.ResponseWriter, r *http.Request) {
	_ = r
	cfg := s.Video.GetDisplayConfig()
	topo := strVal(cfg, "topology")
	if topo == "" {
		topo = "clone"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"topology":         topo,
		"desired_topology": topo,
		"config_seq":       intFromAnyVal(cfg["config_seq"]),
		"display_config":   cfg,
		"pointer_mode":     s.HID.GetPointerMode(),
	})
}

func (s *GatewayServer) applyVideoDisplayConfig(w http.ResponseWriter, body map[string]any, requireTopo bool) {
	topoRaw, hasTopo := body["topology"]
	var topoPtr *string
	if hasTopo && topoRaw != nil {
		ts, ok := topoRaw.(string)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "topology must be string"})
			return
		}
		topoPtr = &ts
	} else if requireTopo {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "topology is required ('clone', 'extend', or 'internal')"})
		return
	}

	cfg, err := s.Video.SetDisplayConfig(
		optIntPtrStrict(body, "width"),
		optIntPtrStrict(body, "height"),
		optIntPtrStrict(body, "refresh_hz"),
		topoPtr,
		optIntPtrStrict(body, "stream_max_width"),
		optIntPtrStrict(body, "stream_max_height"),
		optIntPtrStrict(body, "max_refresh_hz"),
	)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	effTopo := strVal(cfg, "topology")
	if effTopo == "" {
		effTopo = "clone"
	}
	ptr, _ := s.HID.SyncTopology(effTopo, intFromAnyVal(cfg["width"]), intFromAnyVal(cfg["height"]))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"topology":         effTopo,
		"desired_topology": effTopo,
		"config_seq":       intFromAnyVal(cfg["config_seq"]),
		"display_config":   cfg,
		"pointer_mode":     ptr,
	})
}

func (s *GatewayServer) handleSetDisplayConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	s.applyVideoDisplayConfig(w, body, false)
}

func (s *GatewayServer) handleSetTopology(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	s.applyVideoDisplayConfig(w, body, true)
}

func (s *GatewayServer) handleCalibrateDisabled(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusForbidden, map[string]any{
		"ok":     false,
		"error":  "camera_calibration_disabled",
		"detail": "9-point camera calibration is disabled in native USB KVM mode",
	})
}

func (s *GatewayServer) handlePushVideoFrame(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	_ = body
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *GatewayServer) handleHIDAction(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	res, err := s.executeHIDAction(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *GatewayServer) handleHIDViewport(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	if boolVal(body["reset"]) {
		vp := s.HID.ResetViewport()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "viewport": vp})
		return
	}
	x, _ := numFloat(body["x"])
	y, _ := numFloat(body["y"])
	wv, _ := numFloat(body["w"])
	hv, _ := numFloat(body["h"])
	vp, err := s.HID.SetViewport(x, y, wv, hv, strVal(body, "monitor_name"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "viewport": vp})
}

func (s *GatewayServer) handleGetBTHID(w http.ResponseWriter, r *http.Request) {
	_ = r
	if s.BTHID == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "available": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "available": true, "status": s.BTHID.Status()})
}

func (s *GatewayServer) handlePostBTHID(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	if s.BTHID == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "bt_hid_unavailable"})
		return
	}
	act := strings.ToLower(strVal(body, "action"))
	if act == "backend" || boolVal(body["activate"]) {
		b, err := s.HID.SetBackend("bt")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hid_backend": b, "status": s.BTHID.Status()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.BTHID.Status()})
}

func (s *GatewayServer) handleSetMode(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	mode := strings.TrimSpace(strVal(body, "mode"))
	videoSrc := strings.TrimSpace(strVal(body, "video_source"))
	hidBackend := strings.TrimSpace(strVal(body, "hid_backend"))
	if mode == "" && videoSrc == "" && hidBackend == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode, video_source, or hid_backend is required"})
		return
	}

	var handoffRes any
	if mode != "" {
		switch mode {
		case "chat", "remote":
			s.cfgMu.Lock()
			s.uiMode = mode
			s.cfgMu.Unlock()
		default:
			res, err := s.V2.Control.HandoffMode(v2.ControllerMode(mode), "user")
			if err != nil {
				writeV2Error(w, err)
				return
			}
			handoffRes = res
		}
	}

	if videoSrc != "" {
		if s.Video != nil {
			if _, err := s.Video.SetSource(videoSrc); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
				return
			}
		}
		s.cfgMu.Lock()
		if s.videoCfg == nil {
			s.videoCfg = make(map[string]any)
		}
		s.videoCfg["source"] = videoSrc
		err := writeJSONConfigFile(s.videoPath, s.videoCfg)
		s.cfgMu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}

	if hidBackend != "" {
		if s.HID != nil {
			if _, err := s.HID.SetBackend(hidBackend); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
				return
			}
		}
		s.cfgMu.Lock()
		if s.hidCfg == nil {
			s.hidCfg = make(map[string]any)
		}
		s.hidCfg["backend"] = hidBackend
		err := writeJSONConfigFile(s.hidPath, s.hidCfg)
		s.cfgMu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}

	resp := map[string]any{"ok": true, "status": s.buildStatusPayload()}
	if handoffRes != nil {
		resp["result"] = handoffRes
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *GatewayServer) handleEStop(w http.ResponseWriter, r *http.Request) {
	body, _ := readJSONObject(w, r, true)
	active := true
	if v, exists := body["active"].(bool); exists {
		active = v
	}
	if active {
		ver := s.V2.Approvals.TriggerEStop(strVal(body, "reason"), defaultStrVal(strVal(body, "source"), "web"))
		s.HID.SetEStop(true)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "estop_active": true, "estop_version": ver})
		return
	}
	expVer := s.V2.Approvals.EStopVersion()
	if v := optIntPtr(body["expected_version"]); v != nil {
		expVer = *v
	}
	ver, err := s.V2.Approvals.ClearEStop(strVal(body, "reason"), true, expVer)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	s.HID.SetEStop(false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "estop_active": false, "estop_version": ver})
}

func (s *GatewayServer) forwardVoiceSpeak(text string) {
	if s.voiceSidecar == "" || strings.TrimSpace(text) == "" {
		return
	}
	raw, _ := json.Marshal(map[string]string{"text": text})
	go func() {
		cli := &http.Client{Timeout: 3 * time.Second}
		resp, err := cli.Post(s.voiceSidecar+"/api/v1/voice/speak", "application/json", bytes.NewReader(raw))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
}

func (s *GatewayServer) forwardVoiceInterrupt() {
	if s.voiceSidecar == "" {
		return
	}
	go func() {
		cli := &http.Client{Timeout: 2 * time.Second}
		resp, err := cli.Post(s.voiceSidecar+"/api/v1/voice/interrupt", "application/json", bytes.NewReader([]byte("{}")))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
}

func (s *GatewayServer) handleVoiceSpeak(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	txt := strVal(body, "text")
	s.forwardVoiceSpeak(txt)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "text": txt})
}

func (s *GatewayServer) handleVoiceInterrupt(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.forwardVoiceInterrupt()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *GatewayServer) handleVoiceTest(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	if s.voiceSidecar != "" {
		cli := &http.Client{Timeout: 40 * time.Second}
		resp, err := cli.Post(s.voiceSidecar+"/api/v1/voice/test", "application/json", bytes.NewReader(raw))
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"ok":                 false,
				"sidecar_configured": true,
				"error":              err.Error(),
			})
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		var parsed map[string]any
		if err := json.Unmarshal(body, &parsed); err == nil && parsed != nil {
			parsed["sidecar_configured"] = true
			writeJSON(w, resp.StatusCode, parsed)
			return
		}
		writeJSON(w, resp.StatusCode, map[string]any{
			"ok":                 resp.StatusCode < 400,
			"sidecar_configured": true,
		})
		return
	}
	s.forwardVoiceSpeak("Voice test OK")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sidecar_configured": false})
}

func (s *GatewayServer) handleSystemDiagnostics(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"status":         s.buildStatusPayload(),
		"memory_mb":      readMemoryStats(),
		"counts":         s.V2.GetPreloadedCounts(),
		"go_version":     runtime.Version(),
		"arch":           runtime.GOARCH,
		"num_goroutines": runtime.NumGoroutine(),
	})
}

func (s *GatewayServer) handleSystemLogs(w http.ResponseWriter, r *http.Request) {
	limit := 120
	if raw := strings.TrimSpace(r.URL.Query().Get("lines")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	lines := []string{}
	cmd := exec.Command("journalctl", "-u", "pinea-gateway", "-u", "pinea-ui", "-u", "pinea-usb-gud", "-n", strconv.Itoa(limit), "--no-pager", "-o", "short")
	if out, err := cmd.Output(); err == nil {
		for _, ln := range strings.Split(strings.TrimRight(string(out), "\r\n"), "\n") {
			if strings.TrimSpace(ln) != "" {
				lines = append(lines, ln)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lines": lines})
}

func (s *GatewayServer) handleSystemNetwork(w http.ResponseWriter, r *http.Request) {
	s.handleAuthNetworkCheck(w, r)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeV2Error(w http.ResponseWriter, err error) {
	if de, ok := err.(*v2.DomainError); ok {
		out := map[string]any{
			"ok":     false,
			"error":  de.Code,
			"detail": de.Message,
		}
		for k, v := range de.Payload {
			out[k] = v
		}
		writeJSON(w, de.HTTPStatus, out)
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "request_error", "detail": err.Error()})
}

func readJSONObject(w http.ResponseWriter, r *http.Request, allowEmpty bool) (map[string]any, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "request_body_too_large"})
		return nil, false
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		if allowEmpty {
			return map[string]any{}, true
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "empty_json_body"})
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil || m == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json_object"})
		return nil, false
	}
	return m, true
}

func isValidPathSegment(seg string) bool {
	return seg != "" && seg != "." && seg != ".." && !strings.ContainsAny(seg, "/\\\x00")
}

func strVal(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return s
}

func defaultStrVal(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func optStrPtr(v any) *string {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return nil
	}
	return &s
}

func optIntPtr(v any) *int {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case float64:
		n := int(x)
		return &n
	case int:
		n := x
		return &n
	}
	return nil
}

func optIntPtrStrict(m map[string]any, k string) *int {
	v, exists := m[k]
	if !exists || v == nil {
		return nil
	}
	switch x := v.(type) {
	case float64:
		if x == float64(int(x)) {
			n := int(x)
			return &n
		}
	case int:
		n := x
		return &n
	}
	return nil
}

func intFromAnyVal(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	default:
		return 0
	}
}

func strMapFromAnyVal(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}

func cloneAnyMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func v2EventOpts(sid ...string) v2.EventOpts {
	if len(sid) > 0 && sid[0] != "" {
		return v2.EventOpts{SessionID: sid[0]}
	}
	return v2.EventOpts{}
}
