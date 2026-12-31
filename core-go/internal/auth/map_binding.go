package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"pinea-core/internal/config"
	"pinea-core/internal/llm"
)

const (
	mapClaimPath        = "/api/device-bindings/maixcam/claim"
	mapModelLabel       = "MaixCAM"
	mapMaxQRBytes       = 1024
	mapMaxResponseBytes = 1 << 20
	mapMaxWait          = 5 * time.Minute
	mapProofRetries     = 2
)

var (
	mapTicketRe  = regexp.MustCompile(`^mbp2_[A-Za-z0-9_\-]{8,256}$`)
	mapUUIDRe    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	mapPairingRe = regexp.MustCompile(`^[0-9]{6}$`)
)

// MAPBindingStatus reports the redacted MAP device binding state and OTA version.
type MAPBindingStatus struct {
	State      string `json:"state"`
	Bound      bool   `json:"bound"`
	BindingID  string `json:"binding_id,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	Account    string `json:"account,omitempty"`
	HasKey     bool   `json:"has_key"`
	KeyHint    string `json:"key_hint,omitempty"`
	HasPrivKey bool   `json:"has_priv_key"`
	StateDir   string `json:"state_dir"`
	OTAVersion string `json:"ota_version,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
}

// MAPClaimResult returns the immediate claim pairing details and active auth session.
type MAPClaimResult struct {
	ClaimID             string      `json:"claim_id"`
	PairingCode         string      `json:"pairing_code"`
	PollIntervalSeconds int         `json:"poll_interval_seconds"`
	Session             AuthSession `json:"session"`
}

type mapEnvironment struct {
	portalOrigin  string
	apiOrigin     string
	requireHTTPS  bool
	allowedHosts  map[string]bool
}

func (m *Manager) effectiveMAPStateDir() string {
	return config.EffectiveMapStateDir(m.mapStateDir)
}

func (m *Manager) currentMAPEnvironment() mapEnvironment {
	portal := strings.TrimRight(strings.TrimSpace(m.mapPortalOrigin), "/")
	api := strings.TrimRight(strings.TrimSpace(m.mapAPIOrigin), "/")
	if portal == "" && api == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("MAP_ENV")), "dev") {
			portal = "https://platform-dev.modelbest.co"
			api = "https://platform-dev.modelbest.co"
		} else {
			portal = "https://platform.modelbest.cn"
			api = "https://api.modelbest.cn"
		}
	}
	if portal == "" {
		portal = api
	}
	if api == "" {
		api = portal
	}

	hosts := make(map[string]bool)
	for _, raw := range []string{portal, api} {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			hosts[strings.ToLower(u.Host)] = true
		}
	}
	requireHTTPS := !m.mapAllowInsecure && strings.HasPrefix(strings.ToLower(portal), "https://") && strings.HasPrefix(strings.ToLower(api), "https://")
	return mapEnvironment{
		portalOrigin: portal,
		apiOrigin:    api,
		requireHTTPS: requireHTTPS,
		allowedHosts: hosts,
	}
}

func (m *Manager) newMAPHTTPClient(timeout time.Duration) (*http.Client, error) {
	if m.mapHTTPClient != nil {
		cp := *m.mapHTTPClient
		cp.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
		if cp.Timeout <= 0 {
			cp.Timeout = timeout
		}
		return &cp, nil
	}
	client, err := llm.NewHTTPClient(m.GetProxyURL(), timeout)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client, nil
}

// GetMAPBindingStatus reads the local MAP binding record, private key availability, and OTA version
// without ever exposing raw device_token or api_key values.
func (m *Manager) GetMAPBindingStatus() (MAPBindingStatus, error) {
	stateDir := m.effectiveMAPStateDir()
	status := MAPBindingStatus{
		State:      "unbound",
		StateDir:   stateDir,
		OTAVersion: readMAPOTAVersion(m.mapOTAConfigPath),
	}

	keyPath := filepath.Join(stateDir, "device_p256.pem")
	if _, err := llm.LoadMAPP256PrivateKey(keyPath); err == nil {
		status.HasPrivKey = true
	}

	rec, err := llm.LoadMAPBindingRecord(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return status, nil
		}
		return status, err
	}
	if rec.Binding != nil {
		status.State = strings.TrimSpace(rec.Binding.State)
		if status.State == "" {
			status.State = "unbound"
		}
		status.BindingID = rec.Binding.BindingID
		status.BaseURL = rec.Binding.BaseURL
		status.Account = rec.Binding.Account
		status.ExpiresAt = rec.Binding.ExpiresAt
		status.HasKey, status.KeyHint = config.RedactSecret(rec.Binding.APIKey)
		status.Bound = status.State == "bound" && status.HasKey && status.HasPrivKey
		return status, nil
	}
	if rec.Pending != nil && rec.Pending.ClaimID != "" {
		status.State = "pending"
	}
	return status, nil
}

func readMAPOTAVersion(configPath string) string {
	path := strings.TrimSpace(configPath)
	isDefault := path == ""
	if isDefault {
		path = "/maixapp/modelbest/config.json"
	}
	if raw, err := os.ReadFile(path); err == nil {
		var doc struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(raw, &doc) == nil && strings.TrimSpace(doc.Version) != "" {
			return strings.TrimSpace(doc.Version)
		}
	}
	if isDefault {
		if raw, err := os.ReadFile("/maixapp/modelbest/current/updater/VERSION"); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

func parseMAPQRPayload(raw, expectedAPIOrigin string) (string, error) {
	if len(raw) == 0 || len(raw) > mapMaxQRBytes || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: QR payload is empty or too large", ErrInvalidInput)
	}
	var doc struct {
		V       int    `json:"v"`
		Type    string `json:"type"`
		BaseURL string `json:"base_url"`
		Ticket  string `json:"ticket"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", fmt.Errorf("%w: invalid MAP QR JSON payload", ErrInvalidInput)
	}
	if doc.Type != "maixcam_bind" {
		return "", fmt.Errorf("%w: unsupported QR payload type", ErrInvalidInput)
	}
	if doc.V != 2 {
		return "", fmt.Errorf("%w: unsupported MAP QR version %d", ErrInvalidInput, doc.V)
	}
	if strings.TrimRight(strings.TrimSpace(doc.BaseURL), "/") != strings.TrimRight(expectedAPIOrigin, "/") {
		return "", fmt.Errorf("%w: QR base_url does not match configured MAP environment", ErrInvalidInput)
	}
	if !mapTicketRe.MatchString(doc.Ticket) {
		return "", fmt.Errorf("%w: invalid MAP binding ticket format", ErrInvalidInput)
	}
	return doc.Ticket, nil
}

// ClaimMAPBinding validates the scanned QR payload, submits a signed claim request to MAP,
// persists the pending claim, and starts background polling through redeem -> models -> ack.
func (m *Manager) ClaimMAPBinding(ctx context.Context, qrPayload string) (MAPClaimResult, error) {
	env := m.currentMAPEnvironment()
	ticket, err := parseMAPQRPayload(qrPayload, env.apiOrigin)
	if err != nil {
		return MAPClaimResult{}, err
	}
	if time.Now().Unix() < llm.MinValidMAPClockUnix {
		return MAPClaimResult{}, fmt.Errorf("device clock is not calibrated; connect to network to sync NTP")
	}

	stateDir := m.effectiveMAPStateDir()
	privKey, pubSPKI, err := llm.EnsureMAPP256KeyPair(stateDir)
	if err != nil {
		return MAPClaimResult{}, err
	}

	httpClient, err := m.newMAPHTTPClient(15 * time.Second)
	if err != nil {
		return MAPClaimResult{}, err
	}

	claimCtx, claimCancel := context.WithTimeout(ctx, 15*time.Second)
	defer claimCancel()

	claimReqBody := map[string]string{
		"ticket":     ticket,
		"public_key": pubSPKI,
		"model":      mapModelLabel,
	}
	reply, err := callMAPSignedWithRetry(claimCtx, httpClient, env, privKey, http.MethodPost, env.portalOrigin+mapClaimPath, claimReqBody, "", true)
	if err != nil {
		return MAPClaimResult{}, err
	}
	if !reply.ok() {
		return MAPClaimResult{}, fmt.Errorf("%s", formatMAPEnvelopeFailure(reply, true))
	}

	var claimData struct {
		ClaimID             string  `json:"claim_id"`
		PairingCode         string  `json:"pairing_code"`
		PollIntervalSeconds float64 `json:"poll_interval_seconds"`
	}
	if err := json.Unmarshal(reply.Data, &claimData); err != nil {
		return MAPClaimResult{}, fmt.Errorf("unexpected MAP claim response")
	}
	if !mapUUIDRe.MatchString(claimData.ClaimID) || !mapPairingRe.MatchString(claimData.PairingCode) {
		return MAPClaimResult{}, fmt.Errorf("invalid claim_id or pairing_code in MAP response")
	}
	pollSec := claimData.PollIntervalSeconds
	if pollSec <= 0 {
		pollSec = 2
	}
	if pollSec < 1 {
		pollSec = 1
	} else if pollSec > 10 {
		pollSec = 10
	}
	pollInterval := time.Duration(pollSec * float64(time.Second))

	requestID, err := newUUIDv4()
	if err != nil {
		return MAPClaimResult{}, err
	}

	// Preserve any existing bound record while storing the new pending claim.
	existingBinding, _ := llm.LoadMAPBinding(stateDir)
	if err := llm.SaveMAPBindingRecord(stateDir, llm.MAPBindingRecord{
		V:       1,
		Binding: existingBinding,
		Pending: &llm.MAPBindingPending{
			ClaimID:   claimData.ClaimID,
			RequestID: requestID,
		},
	}); err != nil {
		return MAPClaimResult{}, err
	}

	m.Close()

	sessionID := config.NewAccountID("auth")
	expiresAt := time.Now().Add(mapMaxWait).UTC()
	pollCtx, pollCancel := context.WithDeadline(context.Background(), expiresAt)

	acc := config.AccountProfile{
		ID:          "import_openbmb_device",
		Name:        "OpenBMB MAP (设备绑定)",
		Provider:    "openbmb",
		Protocol:    "openai_chat",
		AuthMode:    "map_device",
		BaseURL:     config.NormalizeMAPBaseURL(env.apiOrigin),
		Model:       "MiniCPM-V-4.7-1B",
		MapStateDir: stateDir,
		Source:      "local_import",
	}
	ctrl := &activeAuthControl{
		cancel:    pollCancel,
		pending:   acc,
		expiresAt: expiresAt,
	}
	sess := AuthSession{
		ID:              sessionID,
		Provider:        "openbmb",
		AccountID:       acc.ID,
		AccountName:     acc.Name,
		Flow:            "map_binding",
		State:           "awaiting_user",
		VerificationURL: env.portalOrigin,
		UserCode:        claimData.PairingCode,
		PromptHint:      "请在 OpenBMB MAP 网页端输入 6 位配对码完成设备绑定",
		ExpiresAt:       expiresAt.Format(time.RFC3339),
	}
	m.setSession(sess, ctrl)
	snap := m.GetAuthStatus()
	m.publishAuthUpdated(snap)

	go m.runMAPBindingPoll(pollCtx, pollCancel, sessionID, stateDir, env, httpClient, privKey, claimData.ClaimID, requestID, pollInterval, acc)

	return MAPClaimResult{
		ClaimID:             claimData.ClaimID,
		PairingCode:         claimData.PairingCode,
		PollIntervalSeconds: int(pollSec),
		Session:             snap,
	}, nil
}

func (m *Manager) runMAPBindingPoll(
	ctx context.Context,
	cancel context.CancelFunc,
	sessionID string,
	stateDir string,
	env mapEnvironment,
	httpClient *http.Client,
	privKey *ecdsa.PrivateKey,
	claimID string,
	requestID string,
	pollInterval time.Duration,
	baseAcc config.AccountProfile,
) {
	defer cancel()
	clearPending := func() {
		b, _ := llm.LoadMAPBinding(stateDir)
		_ = llm.SaveMAPBindingRecord(stateDir, llm.MAPBindingRecord{V: 1, Binding: b, Pending: nil})
	}

	redeemURL := fmt.Sprintf("%s/api/device-bindings/maixcam/%s/redeem", env.portalOrigin, claimID)
	var issued *llm.MAPBindingState

	for {
		if ctx.Err() != nil {
			clearPending()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				m.expireSession(sessionID)
			}
			return
		}

		reply, err := callMAPSignedWithRetry(ctx, httpClient, env, privKey, http.MethodPost, redeemURL, map[string]string{
			"request_id": requestID,
		}, "", true)
		if err != nil {
			if ctx.Err() != nil {
				clearPending()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					m.expireSession(sessionID)
				}
				return
			}
			clearPending()
			m.failSession(sessionID, err.Error())
			return
		}
		if !reply.ok() {
			clearPending()
			m.failSession(sessionID, formatMAPEnvelopeFailure(reply, true))
			return
		}

		var redeemData struct {
			Status    string `json:"status"`
			BindingID string `json:"binding_id"`
			APIKey    string `json:"api_key"`
			BaseURL   string `json:"base_url"`
			Account   string `json:"account"`
			ExpiresAt string `json:"expires_at"`
		}
		if err := json.Unmarshal(reply.Data, &redeemData); err != nil {
			clearPending()
			m.failSession(sessionID, "invalid redeem response from MAP")
			return
		}

		if redeemData.Status == "waiting_confirmation" {
			timer := time.NewTimer(pollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				clearPending()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					m.expireSession(sessionID)
				}
				return
			case <-timer.C:
				continue
			}
		}

		if redeemData.Status != "issued" {
			clearPending()
			m.failSession(sessionID, fmt.Sprintf("unexpected redeem status %q", redeemData.Status))
			return
		}

		if !mapUUIDRe.MatchString(redeemData.BindingID) || strings.TrimSpace(redeemData.APIKey) == "" {
			clearPending()
			m.failSession(sessionID, "MAP issued response missing valid binding_id or api_key")
			return
		}
		if strings.TrimRight(strings.TrimSpace(redeemData.BaseURL), "/") != strings.TrimRight(env.apiOrigin, "/") {
			clearPending()
			m.failSession(sessionID, "MAP returned mismatching base_url; refused")
			return
		}

		issued = &llm.MAPBindingState{
			State:     "issued",
			BindingID: redeemData.BindingID,
			APIKey:    strings.TrimSpace(redeemData.APIKey),
			BaseURL:   env.apiOrigin,
			Account:   strings.TrimSpace(redeemData.Account),
			ExpiresAt: strings.TrimSpace(redeemData.ExpiresAt),
		}
		// Persist the issued key immediately before /v1/models and /ack so an interruption cannot lose it.
		if err := llm.SaveMAPBindingRecord(stateDir, llm.MAPBindingRecord{
			V:       1,
			Binding: issued,
			Pending: nil,
		}); err != nil {
			m.failSession(sessionID, err.Error())
			return
		}
		break
	}

	verifyModels := func() error {
		modelsReply, err := callMAPSignedWithRetry(ctx, httpClient, env, privKey, http.MethodGet, env.apiOrigin+"/v1/models", nil, issued.APIKey, false)
		if err != nil {
			return err
		}
		if modelsReply.Status == http.StatusOK {
			return nil
		}
		if modelsReply.Status == http.StatusUnauthorized && modelsReply.ErrType == "device_binding_revoked" {
			_ = llm.SaveMAPBindingRecord(stateDir, llm.MAPBindingRecord{V: 1})
		}
		return fmt.Errorf("%s", llm.ClassifyMAPError(modelsReply.Status, modelsReply.RawBody))
	}

	if err := verifyModels(); err != nil {
		m.failSession(sessionID, err.Error())
		return
	}

	ackURL := fmt.Sprintf("%s/api/device-bindings/maixcam/%s/ack", env.portalOrigin, issued.BindingID)
	retriedModels := false
	for {
		ackReply, err := callMAPSignedWithRetry(ctx, httpClient, env, privKey, http.MethodPost, ackURL, map[string]any{}, issued.APIKey, true)
		if err != nil {
			m.failSession(sessionID, err.Error())
			return
		}
		if ackReply.ok() {
			var ackData struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(ackReply.Data, &ackData)
			if ackData.Status == "bound" {
				break
			}
			m.failSession(sessionID, fmt.Sprintf("unexpected ack status %q", ackData.Status))
			return
		}
		if ackReply.HasCode && ackReply.Code == 30007 && !retriedModels {
			retriedModels = true
			if err := verifyModels(); err != nil {
				m.failSession(sessionID, err.Error())
				return
			}
			continue
		}
		if ackReply.HasCode && ackReply.Code == 30001 {
			_ = verifyModels()
		}
		m.failSession(sessionID, formatMAPEnvelopeFailure(ackReply, false))
		return
	}

	bound := &llm.MAPBindingState{
		State:     "bound",
		BindingID: issued.BindingID,
		APIKey:    issued.APIKey,
		BaseURL:   issued.BaseURL,
		Account:   issued.Account,
		ExpiresAt: "",
	}
	if err := llm.SaveMAPBindingRecord(stateDir, llm.MAPBindingRecord{
		V:       1,
		Binding: bound,
		Pending: nil,
	}); err != nil {
		m.failSession(sessionID, err.Error())
		return
	}

	acc := baseAcc
	if bound.Account != "" {
		acc.Name = fmt.Sprintf("OpenBMB MAP (%s)", bound.Account)
	}
	acc.APIKey = bound.APIKey
	acc.BaseURL = config.NormalizeMAPBaseURL(bound.BaseURL)
	acc.LoggedIn = true
	acc.UpdatedAt = time.Now().UTC()
	m.succeedSession(sessionID, acc)
}

type mapReply struct {
	Status    int
	HasCode   bool
	Code      int
	Data      json.RawMessage
	RequestID string
	ErrType   string
	Bad       bool
	RawBody   []byte
}

func (r mapReply) ok() bool {
	return r.Status == http.StatusOK && !r.Bad && (!r.HasCode || r.Code == 0)
}

func (r mapReply) proofFailed() bool {
	return (r.HasCode && r.Code == 20006) || r.ErrType == "invalid_device_proof"
}

func (r mapReply) transient() bool {
	return r.Status == http.StatusTooManyRequests || r.Status >= 500
}

func callMAPSignedWithRetry(
	ctx context.Context,
	client *http.Client,
	env mapEnvironment,
	privKey *ecdsa.PrivateKey,
	method string,
	targetURL string,
	payload any,
	apiKey string,
	envelope bool,
) (mapReply, error) {
	backoffs := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	proofAttempts := 0
	netAttempts := 0

	for {
		if ctx.Err() != nil {
			return mapReply{}, ctx.Err()
		}
		reply, err := callMAPSignedOnce(ctx, client, env, privKey, method, targetURL, payload, apiKey, envelope)
		if err != nil {
			if netAttempts < len(backoffs) && !errors.Is(err, ErrInvalidInput) && ctx.Err() == nil {
				timer := time.NewTimer(backoffs[netAttempts])
				netAttempts++
				select {
				case <-ctx.Done():
					timer.Stop()
					return mapReply{}, ctx.Err()
				case <-timer.C:
					continue
				}
			}
			return mapReply{}, err
		}
		if reply.proofFailed() && proofAttempts < mapProofRetries {
			proofAttempts++
			continue
		}
		if reply.transient() && netAttempts < len(backoffs) {
			timer := time.NewTimer(backoffs[netAttempts])
			netAttempts++
			select {
			case <-ctx.Done():
				timer.Stop()
				return mapReply{}, ctx.Err()
			case <-timer.C:
				continue
			}
		}
		return reply, nil
	}
}

func callMAPSignedOnce(
	ctx context.Context,
	client *http.Client,
	env mapEnvironment,
	privKey *ecdsa.PrivateKey,
	method string,
	targetURL string,
	payload any,
	apiKey string,
	envelope bool,
) (mapReply, error) {
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" {
		return mapReply{}, fmt.Errorf("%w: invalid MAP target URL", ErrInvalidInput)
	}
	if env.requireHTTPS && !strings.EqualFold(u.Scheme, "https") {
		return mapReply{}, fmt.Errorf("%w: MAP requests require HTTPS", ErrInvalidInput)
	}
	if !env.allowedHosts[strings.ToLower(u.Host)] {
		return mapReply{}, fmt.Errorf("%w: host %q is not in configured MAP environment", ErrInvalidInput, u.Host)
	}

	var bodyBytes []byte
	var bodyReader io.Reader
	if method == http.MethodPost {
		if payload == nil {
			bodyBytes = []byte("{}")
		} else {
			bodyBytes, err = json.Marshal(payload)
			if err != nil {
				return mapReply{}, err
			}
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return mapReply{}, err
	}
	if err := llm.SignMAPRequest(req, bodyBytes, apiKey, privKey, time.Now()); err != nil {
		return mapReply{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return mapReply{}, err
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, mapMaxResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return mapReply{}, readErr
	}
	if len(rawBody) > mapMaxResponseBytes {
		return mapReply{}, fmt.Errorf("MAP response exceeded %d bytes", mapMaxResponseBytes)
	}

	return parseMAPReply(resp.StatusCode, rawBody, envelope), nil
}

func parseMAPReply(status int, body []byte, envelope bool) mapReply {
	reply := mapReply{
		Status:  status,
		RawBody: body,
	}
	var doc map[string]json.RawMessage
	if len(body) > 0 && json.Unmarshal(body, &doc) == nil {
		if errRaw, ok := doc["error"]; ok {
			var errObj struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(errRaw, &errObj) == nil {
				reply.ErrType = strings.ToLower(strings.TrimSpace(errObj.Type))
			}
		}
	}
	if status != http.StatusOK || !envelope {
		return reply
	}
	if doc == nil {
		reply.Bad = true
		return reply
	}
	codeRaw, hasCode := doc["code"]
	if !hasCode {
		reply.Bad = true
		return reply
	}
	var code int
	if err := json.Unmarshal(codeRaw, &code); err != nil {
		reply.Bad = true
		return reply
	}
	reply.HasCode = true
	reply.Code = code
	if reqRaw, ok := doc["requestId"]; ok {
		var reqID string
		if json.Unmarshal(reqRaw, &reqID) == nil {
			reply.RequestID = reqID
		}
	}
	if dataRaw, ok := doc["data"]; ok {
		reply.Data = dataRaw
	}
	return reply
}

func formatMAPEnvelopeFailure(reply mapReply, claimPhase bool) string {
	if reply.proofFailed() {
		return "invalid_device_proof: 设备签名未通过，请检查设备时钟"
	}
	if claimPhase && reply.HasCode && reply.Code == 30001 {
		return "binding_expired: 二维码已过期或已被使用，请刷新后重试"
	}
	if claimPhase && reply.HasCode && reply.Code == 30007 {
		return "binding_conflict: 二维码已被其他设备使用，请刷新后重试"
	}
	if reply.Status != http.StatusOK || reply.Bad {
		return fmt.Sprintf("MAP 服务异常 (HTTP %d)", reply.Status)
	}
	return fmt.Sprintf("MAP 返回错误码 %d", reply.Code)
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
