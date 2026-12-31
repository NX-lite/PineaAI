package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pinea-core/internal/auth"
)

func (s *GatewayServer) handleAuthStart(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(strVal(body, "provider")))
	if provider == "" {
		provider = "openai"
	}
	if s.AuthMgr != nil {
		sess, err := s.AuthMgr.StartAuth(auth.StartAuthRequest{
			Provider:    provider,
			AuthMode:    strVal(body, "auth_mode"),
			Protocol:    strVal(body, "protocol"),
			Region:      strVal(body, "region"),
			SubProvider: strVal(body, "sub_provider"),
			AccountID:   strVal(body, "account_id"),
			AccountName: strVal(body, "account_name"),
			BaseURL:     strVal(body, "base_url"),
			Model:       strVal(body, "model"),
			CLIPath:     strVal(body, "cli_path"),
			ClientID:    strVal(body, "client_id"),
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		sessMap := map[string]any{
			"id":               sess.ID,
			"provider":         sess.Provider,
			"account_id":       sess.AccountID,
			"account_name":     sess.AccountName,
			"flow":             sess.Flow,
			"state":            sess.State,
			"status":           sess.State,
			"verification_url": sess.VerificationURL,
			"user_code":        sess.UserCode,
			"prompt_hint":      sess.PromptHint,
			"expires_at":       sess.ExpiresAt,
			"remaining_sec":    sess.RemainingSec,
			"needs_code_input": sess.NeedsCodeInput,
			"error":            sess.Error,
		}
		s.authMu.Lock()
		s.authSession = sessMap
		s.authMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": sessMap})
		return
	}

	sid := "auth_" + randHexStr(6)
	verifURL := strings.TrimSpace(strVal(body, "verification_url"))
	if verifURL == "" && provider == "github_copilot" {
		verifURL = "https://github.com/login/device"
	}
	sess := map[string]any{
		"id":               sid,
		"provider":         provider,
		"status":           "pending",
		"verification_url": verifURL,
		"user_code":        "",
		"started_at":       time.Now().UTC().Format(time.RFC3339),
	}
	s.authMu.Lock()
	s.authSession = sess
	s.authMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": sess})
}

func (s *GatewayServer) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	_ = r
	if s.AuthMgr != nil {
		st := s.AuthMgr.GetAuthStatus()
		if st.ID != "" {
			sess := map[string]any{
				"id":               st.ID,
				"provider":         st.Provider,
				"account_id":       st.AccountID,
				"account_name":     st.AccountName,
				"flow":             st.Flow,
				"state":            st.State,
				"status":           st.State,
				"verification_url": st.VerificationURL,
				"user_code":        st.UserCode,
				"prompt_hint":      st.PromptHint,
				"expires_at":       st.ExpiresAt,
				"remaining_sec":    st.RemainingSec,
				"needs_code_input": st.NeedsCodeInput,
				"error":            st.Error,
			}
			s.authMu.Lock()
			s.authSession = sess
			s.authMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": sess})
			return
		}
	}
	s.authMu.Lock()
	sess := s.authSession
	s.authMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": sess})
}

func (s *GatewayServer) handleAuthCode(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	code := strings.TrimSpace(strVal(body, "code"))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "code_required"})
		return
	}
	if s.AuthMgr != nil {
		res, err := s.AuthMgr.SubmitCode(strVal(body, "session_id"), code)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": res})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *GatewayServer) handleAuthCancel(w http.ResponseWriter, r *http.Request) {
	body, _ := readJSONObject(w, r, true)
	sid := strVal(body, "session_id")
	s.authMu.Lock()
	if sid == "" && s.authSession != nil {
		sid = strVal(s.authSession, "id")
	}
	s.authSession = nil
	s.authMu.Unlock()
	if s.AuthMgr != nil {
		_, _ = s.AuthMgr.CancelAuth(sid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *GatewayServer) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, true)
	if !ok {
		return
	}
	accID := strings.TrimSpace(strVal(body, "account_id"))
	if accID == "" {
		accID = s.V2.Accounts.ActiveAccountID()
	}
	if accID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "logged_out": false})
		return
	}
	acc, err := s.V2.Accounts.LogoutAccount(accID)
	if err != nil {
		writeV2Error(w, err)
		return
	}
	s.V2.Approvals.OnAccountSwitch()
	_, _ = s.V2.Events.Publish("accounts.updated", map[string]any{"active_id": s.V2.Accounts.ActiveAccountID()}, v2EventOpts())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"logged_out": true,
		"account":    acc.Redact(acc.AccountID == s.V2.Accounts.ActiveAccountID()),
	})
}

func (s *GatewayServer) handleAuthNetworkCheck(w http.ResponseWriter, r *http.Request) {
	proxy := s.V2.Accounts.GetProxyConfig()
	if s.AuthMgr != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		results := s.AuthMgr.CheckNetwork(ctx)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"proxy":     proxy,
			"endpoints": results,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "proxy": proxy, "endpoints": []any{}})
}

func (s *GatewayServer) handleAuthMAPBinding(w http.ResponseWriter, r *http.Request) {
	_ = r
	if s.AuthMgr != nil {
		st, err := s.AuthMgr.GetMAPBindingStatus()
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bound": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": st})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bound": false})
}

func (s *GatewayServer) handleAuthMAPBindingClaim(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONObject(w, r, false)
	if !ok {
		return
	}
	if s.AuthMgr != nil {
		qr := strVal(body, "qr_payload")
		if qr == "" {
			qr = strVal(body, "ticket")
		}
		_, _ = s.AuthMgr.GetMAPBindingStatus()
	res, err := s.AuthMgr.ClaimMAPBinding(r.Context(), qr)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "claim": res})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "auth_manager_unavailable"})
}

func (s *GatewayServer) handleAuthRedirect(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session_id")
	if !isValidPathSegment(sid) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_session_id"})
		return
	}
	s.authMu.Lock()
	sess := s.authSession
	s.authMu.Unlock()
	if sess == nil && s.AuthMgr != nil {
		st := s.AuthMgr.GetAuthStatus()
		if st.ID != "" {
			sess = map[string]any{"id": st.ID, "verification_url": st.VerificationURL}
		}
	}
	if sess == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "auth_session_not_found"})
		return
	}
	if strVal(sess, "id") != sid {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "auth_session_mismatch"})
		return
	}
	vURL := strings.TrimSpace(strVal(sess, "verification_url"))
	if vURL == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "verification_url_missing"})
		return
	}
	u, err := url.Parse(vURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unsafe_verification_url"})
		return
	}
	http.Redirect(w, r, vURL, http.StatusFound)
}
