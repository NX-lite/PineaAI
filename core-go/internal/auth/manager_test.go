package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/llm"
)

func writeFakeScript(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCodexDeviceAuthAndIsolatedCodexHome(t *testing.T) {
	binDir := t.TempDir()
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(32)
	defer cancelSub()

	writeFakeScript(t, binDir, "codex", `#!/bin/sh
set -eu
if [ "${1:-}" = "login" ] && [ "${2:-}" = "--device-auth" ]; then
  echo "Open https://auth.openai.com/codex/device and enter code ABCD-EFGH"
  sleep 0.1
  printf '{"tokens":{"access_token":"tok-codex-fake"}}\n' > "$CODEX_HOME/auth.json"
  exit 0
fi
exit 1
`)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	var activated atomic.Int32
	mgr, err := NewManager(dataDir, b, func(cfg config.LLMConfig) {
		if cfg.Provider == "codex" && cfg.CodexHome != "" {
			activated.Add(1)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	sess, err := mgr.StartAuth(StartAuthRequest{Provider: "codex", AuthMode: "codex_device", AccountID: "codex-1"})
	if err != nil {
		t.Fatalf("StartAuth codex: %v", err)
	}
	if sess.Flow != "device_code" {
		t.Fatalf("expected device_code flow, got %s", sess.Flow)
	}

	deadline := time.After(4 * time.Second)
	var sawDeviceCode, sawSucceeded bool
	for !sawSucceeded {
		select {
		case ev := <-evCh:
			if ev.Type == "auth.updated" {
				payload, _ := ev.Payload.(map[string]any)
				s, _ := payload["session"].(AuthSession)
				if s.UserCode == "ABCD-EFGH" && s.VerificationURL == "https://auth.openai.com/codex/device" {
					sawDeviceCode = true
				}
				if s.State == "succeeded" {
					sawSucceeded = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for codex device auth completion (status=%+v)", mgr.GetAuthStatus())
		}
	}
	if !sawDeviceCode || activated.Load() == 0 {
		t.Fatalf("expected device code & activation, sawDeviceCode=%v activated=%d", sawDeviceCode, activated.Load())
	}

	codexHome := config.AccountCodexHome(dataDir, "codex-1")
	info, err := os.Stat(codexHome)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 codex home, got err=%v perm=%v", err, info)
	}
	if _, err := os.Stat(filepath.Join(codexHome, "auth.json")); err != nil {
		t.Fatalf("expected auth.json in codexHome: %v", err)
	}
}

func TestCodexDeviceAuthANSIStripping(t *testing.T) {
	binDir := t.TempDir()
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(32)
	defer cancelSub()

	envFile := filepath.Join(binDir, "codex_env.txt")
	writeFakeScript(t, binDir, "codex", fmt.Sprintf(`#!/bin/sh
set -eu
printf 'NO_COLOR=%%s\nCLICOLOR=%%s\nTERM=%%s\n' "${NO_COLOR:-}" "${CLICOLOR:-}" "${TERM:-}" > %q
if [ "${1:-}" = "login" ] && [ "${2:-}" = "--device-auth" ]; then
  printf '   \033[94mhttps://auth.openai.com/codex/device\033[0m\r\n'
  printf '   \033[94mFNYK-OVKXX\033[0m\r\n'
  sleep 0.1
  printf '{"tokens":{"access_token":"tok-ansi-ok"}}\n' > "$CODEX_HOME/auth.json"
  exit 0
fi
exit 1
`, envFile))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	mgr, err := NewManager(dataDir, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	_, err = mgr.StartAuth(StartAuthRequest{Provider: "codex", AuthMode: "codex_device", AccountID: "codex-ansi"})
	if err != nil {
		t.Fatalf("StartAuth codex ansi: %v", err)
	}

	deadline := time.After(4 * time.Second)
	var sawURL, sawCode, sawSucceeded bool
	for !sawSucceeded {
		select {
		case ev := <-evCh:
			if ev.Type == "auth.updated" {
				payload, _ := ev.Payload.(map[string]any)
				s, _ := payload["session"].(AuthSession)
				if s.VerificationURL == "https://auth.openai.com/codex/device" {
					sawURL = true
				}
				if strings.Contains(s.VerificationURL, "\x1b") {
					t.Fatalf("verification_url retained ANSI escape: %q", s.VerificationURL)
				}
				if s.UserCode == "FNYK-OVKXX" {
					sawCode = true
				}
				if s.State == "succeeded" {
					sawSucceeded = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ANSI codex auth (status=%+v)", mgr.GetAuthStatus())
		}
	}
	if !sawURL || !sawCode {
		t.Fatalf("expected clean URL and user_code FNYK-OVKXX, got sawURL=%v sawCode=%v", sawURL, sawCode)
	}

	rawEnv, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NO_COLOR=1", "CLICOLOR=0", "TERM=dumb"} {
		if !strings.Contains(string(rawEnv), want) {
			t.Fatalf("missing %s in codex env:\n%s", want, string(rawEnv))
		}
	}
}

func TestHermesOAuthStdinSubmitAndStatusVerify(t *testing.T) {
	binDir := t.TempDir()
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(32)
	defer cancelSub()

	writeFakeScript(t, binDir, "hermes", `#!/bin/sh
set -eu
if [ "${1:-}" = "auth" ] && [ "${2:-}" = "add" ]; then
  if [ "${SSH_TTY:-}" != "1" ]; then
    echo "missing SSH_TTY=1" >&2
    exit 2
  fi
  echo "Visit https://accounts.google.com/o/oauth2/auth?client=official"
  echo "Paste the callback URL or authorization code:"
  read -r CODE
  if [ "$CODE" = "http://localhost/cb?code=xyz123" ]; then
    printf '{"google-ai-ultra":{"ok":true}}\n' > "$HERMES_HOME/auth.json"
    exit 0
  fi
  exit 1
fi
if [ "${1:-}" = "auth" ] && [ "${2:-}" = "status" ] && [ "${3:-}" = "google-ai-ultra" ]; then
  test -f "$HERMES_HOME/auth.json"
  exit 0
fi
exit 1
`)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	mgr, err := NewManager(dataDir, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	sess, err := mgr.StartAuth(StartAuthRequest{Provider: "hermes", SubProvider: "google-ai-ultra"})
	if err != nil {
		t.Fatalf("StartAuth hermes: %v", err)
	}

	deadline := time.After(4 * time.Second)
	for {
		cur := mgr.GetAuthStatus()
		if cur.State == "awaiting_code" && cur.NeedsCodeInput && cur.VerificationURL != "" {
			break
		}
		select {
		case <-evCh:
		case <-deadline:
			t.Fatalf("timed out waiting for hermes awaiting_code (got %+v)", cur)
		}
	}

	if _, err := mgr.SubmitCode(sess.ID, "http://localhost/cb?code=xyz123"); err != nil {
		t.Fatalf("SubmitCode hermes: %v", err)
	}

	deadline2 := time.After(4 * time.Second)
	for {
		cur := mgr.GetAuthStatus()
		if cur.State == "succeeded" {
			break
		}
		if cur.State == "failed" {
			t.Fatalf("hermes auth failed: %s", cur.Error)
		}
		select {
		case <-evCh:
		case <-deadline2:
			t.Fatalf("timed out waiting for hermes succeeded (got %+v)", cur)
		}
	}
}

func TestHermesOAuthLoopbackCallbackAndDocsURLIgnore(t *testing.T) {
	binDir := t.TempDir()
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(32)
	defer cancelSub()

	// Start a loopback HTTP server mimicking `hermes auth add google-ai-ultra --no-browser` callback listener.
	gotCallback := make(chan string, 1)
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCallback <- r.URL.RequestURI()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))
	defer cbSrv.Close()

	cbURL := cbSrv.URL + "/oauth2callback"
	googleAuthURL := "https://accounts.google.com/o/oauth2/v2/auth?client_id=official&redirect_uri=http%3A%2F%2F127.0.0.1%3A9999%2Foauth2callback&state=st123"

	writeFakeScript(t, binDir, "hermes", fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${1:-}" = "auth" ] && [ "${2:-}" = "add" ]; then
  echo "Open this URL to authenticate:"
  echo %q
  echo "Waiting for callback on %s"
  echo "SSH/jump-box guide: https://hermes-agent.nousresearch.com/docs/guides/oauth-over-ssh"
  # Wait until auth.json marker is created by test via callback receipt.
  i=0
  while [ $i -lt 40 ]; do
    if [ -f "$HERMES_HOME/auth.json" ]; then
      exit 0
    fi
    sleep 0.05
    i=$((i+1))
  done
  exit 1
fi
if [ "${1:-}" = "auth" ] && [ "${2:-}" = "status" ]; then
  test -f "$HERMES_HOME/auth.json"
  exit 0
fi
exit 1
`, googleAuthURL, cbURL))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	mgr, err := NewManager(dataDir, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	sess, err := mgr.StartAuth(StartAuthRequest{
		Provider:    "hermes",
		SubProvider: "google-ai-ultra",
		AccountID:   "hermes-cb-1",
	})
	if err != nil {
		t.Fatalf("StartAuth hermes loopback: %v", err)
	}

	deadline := time.After(4 * time.Second)
	for {
		cur := mgr.GetAuthStatus()
		if cur.State == "awaiting_code" && cur.VerificationURL == googleAuthURL && cur.NeedsCodeInput {
			break
		}
		if cur.VerificationURL != "" && strings.Contains(cur.VerificationURL, "nousresearch.com/docs") {
			t.Fatalf("docs URL overwrote Google OAuth VerificationURL: %q", cur.VerificationURL)
		}
		select {
		case <-evCh:
		case <-deadline:
			t.Fatalf("timed out waiting for hermes awaiting_code with Google OAuth URL (got %+v)", cur)
		}
	}

	// Ensure docs URL printed right after didn't overwrite VerificationURL.
	time.Sleep(80 * time.Millisecond)
	cur := mgr.GetAuthStatus()
	if cur.VerificationURL != googleAuthURL {
		t.Fatalf("expected VerificationURL=%q, got %q", googleAuthURL, cur.VerificationURL)
	}

	// Reject mismatched port / non-loopback SSRF attempts.
	if _, err := mgr.SubmitCode(sess.ID, "https://evil.example/oauth2callback?code=bad"); err == nil {
		t.Fatal("expected error for non-loopback callback URL")
	}

	// Submit valid localhost redirected URL (even with localhost hostname, must deliver to 127.0.0.1:<port>).
	port := strings.TrimPrefix(cbSrv.URL, "http://127.0.0.1:")
	submitted := fmt.Sprintf("http://localhost:%s/oauth2callback?code=4/0A_REAL_CODE&state=st123", port)
	if _, err := mgr.SubmitCode(sess.ID, submitted); err != nil {
		t.Fatalf("SubmitCode loopback: %v", err)
	}

	select {
	case uri := <-gotCallback:
		if uri != "/oauth2callback?code=4%2F0A_REAL_CODE&state=st123" && uri != "/oauth2callback?code=4/0A_REAL_CODE&state=st123" {
			t.Fatalf("unexpected callback request URI: %q", uri)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for loopback GET delivery")
	}

	// Write marker file mimicking hermes completing PKCE+DPoP exchange.
	hermesHome := config.AccountHermesHome(dataDir, "hermes-cb-1")
	if err := os.WriteFile(filepath.Join(hermesHome, "auth.json"), []byte(`{"google-ai-ultra":{"ok":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	deadline2 := time.After(4 * time.Second)
	for {
		cur := mgr.GetAuthStatus()
		if cur.State == "succeeded" {
			break
		}
		if cur.State == "failed" {
			t.Fatalf("hermes loopback auth failed: %s", cur.Error)
		}
		select {
		case <-evCh:
		case <-deadline2:
			t.Fatalf("timed out waiting for hermes loopback succeeded (got %+v)", cur)
		}
	}
}

func TestGitHubDeviceFlowRFC8628(t *testing.T) {
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	var polls atomic.Int32
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev_123",
				"user_code":        "GHUB-9999",
				"verification_uri": "https://github.com/login/device",
				"expires_in":       600,
				"interval":         1,
			})
		case "/login/oauth/access_token":
			if polls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ghu_secret_token_456"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	mgr, err := NewManager(dataDir, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.githubDeviceCodeURL = ghSrv.URL + "/login/device/code"
	mgr.githubAccessTokenURL = ghSrv.URL + "/login/oauth/access_token"

	_, err = mgr.StartAuth(StartAuthRequest{
		Provider: "github_copilot",
		AuthMode: "github_device",
		ClientID: "test-client-id",
	})
	if err != nil {
		t.Fatalf("StartAuth github_copilot: %v", err)
	}

	deadline := time.After(5 * time.Second)
	for {
		cur := mgr.GetAuthStatus()
		if cur.State == "succeeded" {
			break
		}
		if cur.State == "failed" {
			t.Fatalf("github device flow failed: %s", cur.Error)
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for github device flow (got %+v)", cur)
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}

	activeID, list := mgr.ListAccounts()
	if activeID == "" || len(list) != 1 || !list[0].HasSecret || strings.Contains(list[0].SecretHint, "secret_token") {
		t.Fatalf("unexpected account list after github auth: active=%q list=%+v", activeID, list)
	}
}

func TestAPIKeyFlowLogoutAndNetworkCheck(t *testing.T) {
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()

	mgr, err := NewManager(dataDir, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.networkTargets = []networkTarget{{Name: "mock_endpoint", URL: probeSrv.URL}}

	sess, err := mgr.StartAuth(StartAuthRequest{
		Provider: "qoder",
		AuthMode: "pat",
		BaseURL:  "https://qoder-router.example/v1",
		Model:    "qoder-model",
	})
	if err != nil {
		t.Fatalf("StartAuth qoder: %v", err)
	}
	if sess.Flow != "api_key" || sess.State != "awaiting_code" || !sess.NeedsCodeInput {
		t.Fatalf("unexpected qoder initial session: %+v", sess)
	}

	doneSess, err := mgr.SubmitCode(sess.ID, "pat-secret-value-8888")
	if err != nil || doneSess.State != "succeeded" {
		t.Fatalf("SubmitCode qoder: err=%v sess=%+v", err, doneSess)
	}

	if err := mgr.Logout(doneSess.AccountID); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	_, accounts := mgr.ListAccounts()
	if len(accounts) != 1 || accounts[0].LoggedIn || accounts[0].HasSecret {
		t.Fatalf("expected account logged out with cleared secret, got %+v", accounts)
	}

	results := mgr.CheckNetwork(context.Background())
	if len(results) != 1 || !results[0].Reachable || results[0].StatusCode != 200 {
		t.Fatalf("unexpected network check results: %+v", results)
	}
	_ = fmt.Sprintf("verified %d probes", len(results))
}

func TestMAPBindingFlowStatusAndNetworkTargets(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	otaPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(otaPath, []byte(`{
  "server": "https://pineapi2.openbmb.cn",
  "device_token": "OTA_SUPER_SECRET_TOKEN_DO_NOT_LEAK",
  "channel": "stable",
  "version": "2.0.0"
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(32)
	defer cancelSub()

	var activatedCfg atomic.Value
	mgr, err := NewManager(dataDir, b, func(cfg config.LLMConfig) {
		activatedCfg.Store(cfg)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Verify defaultNetworkTargets contains map_portal and map_api.
	foundPortal, foundAPI := false, false
	for _, tgt := range mgr.networkTargets {
		if tgt.Name == "map_portal" && tgt.URL == "https://platform.modelbest.cn" {
			foundPortal = true
		}
		if tgt.Name == "map_api" && tgt.URL == "https://api.modelbest.cn/v1/models" {
			foundAPI = true
		}
	}
	if !foundPortal || !foundAPI {
		t.Fatalf("expected map_portal and map_api in defaultNetworkTargets, got %+v", mgr.networkTargets)
	}

	var claimedPubKey *ecdsa.PublicKey
	var redeemCount atomic.Int32
	var modelsVerified atomic.Bool
	const (
		claimUUID   = "11111111-1111-4111-8111-111111111111"
		bindingUUID = "22222222-2222-4222-8222-222222222222"
		issuedKey   = "sk-map-device-secret-token-9999"
	)

	var mapSrvURL string
	verifySig := func(r *http.Request, body []byte) {
		t.Helper()
		if claimedPubKey == nil {
			t.Fatal("missing claimed public key")
		}
		sigHeader := r.Header.Get("Signature")
		sigInput := r.Header.Get("Signature-Input")
		if !strings.HasPrefix(sigInput, "maix=(") || !strings.HasPrefix(sigHeader, "maix=:") {
			t.Fatalf("missing RFC 9421 headers: input=%q sig=%q", sigInput, sigHeader)
		}
		rawSig, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(sigHeader, "maix=:"), ":"))
		if err != nil || len(rawSig) != 64 {
			t.Fatalf("invalid raw signature: len=%d err=%v", len(rawSig), err)
		}
		params := strings.TrimPrefix(sigInput, "maix=")
		open := strings.Index(params, "(")
		close := strings.Index(params, ")")
		fields := strings.Fields(params[open+1 : close])
		lines := make([]string, 0, len(fields)+1)
		for _, tok := range fields {
			name := strings.Trim(tok, `"`)
			var val string
			switch name {
			case "@method":
				val = r.Method
			case "@authority":
				val = strings.ToLower(r.Host)
			case "@path":
				val = r.URL.EscapedPath()
			case "@query":
				val = "?"
			case "authorization":
				val = r.Header.Get("Authorization")
			case "content-type":
				val = r.Header.Get("Content-Type")
			case "content-digest":
				sum := sha256.Sum256(body)
				val = "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
			}
			lines = append(lines, fmt.Sprintf(`"%s": %s`, name, val))
		}
		lines = append(lines, fmt.Sprintf(`"@signature-params": %s`, params))
		digest := sha256.Sum256([]byte(strings.Join(lines, "\n")))
		if !ecdsa.Verify(claimedPubKey, digest[:], new(big.Int).SetBytes(rawSig[:32]), new(big.Int).SetBytes(rawSig[32:])) {
			t.Fatalf("ECDSA verify failed on %s", r.URL.Path)
		}
	}

	mapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/device-bindings/maixcam/claim":
			var req struct {
				Ticket    string `json:"ticket"`
				PublicKey string `json:"public_key"`
				Model     string `json:"model"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatal(err)
			}
			if req.Ticket != "mbp2_validticket12345" || req.Model != "MaixCAM" {
				t.Fatalf("unexpected claim payload: %+v", req)
			}
			spkiDER, err := base64.RawURLEncoding.DecodeString(req.PublicKey)
			if err != nil {
				t.Fatalf("decode claim public_key: %v", err)
			}
			pubAny, err := x509.ParsePKIXPublicKey(spkiDER)
			if err != nil {
				t.Fatalf("parse claim SPKI: %v", err)
			}
			claimedPubKey = pubAny.(*ecdsa.PublicKey)
			verifySig(r, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestId": "req-claim-1",
				"code":      0,
				"data": map[string]any{
					"claim_id":              claimUUID,
					"pairing_code":          "654321",
					"poll_interval_seconds": 1,
				},
			})

		case "/api/device-bindings/maixcam/" + claimUUID + "/redeem":
			verifySig(r, body)
			if redeemCount.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"requestId": "req-redeem-1",
					"code":      0,
					"data":      map[string]any{"status": "waiting_confirmation"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestId": "req-redeem-2",
				"code":      0,
				"data": map[string]any{
					"status":     "issued",
					"binding_id": bindingUUID,
					"api_key":    issuedKey,
					"base_url":   mapSrvURL,
					"account":    "pinea@openbmb",
				},
			})

		case "/v1/models":
			if r.Header.Get("Authorization") != "Bearer "+issuedKey {
				t.Fatalf("unexpected /v1/models auth header: %q", r.Header.Get("Authorization"))
			}
			verifySig(r, nil)
			modelsVerified.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})

		case "/api/device-bindings/maixcam/" + bindingUUID + "/ack":
			if !modelsVerified.Load() {
				t.Fatal("/ack called before /v1/models")
			}
			verifySig(r, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestId": "req-ack-1",
				"code":      0,
				"data":      map[string]any{"status": "bound"},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer mapSrv.Close()
	mapSrvURL = mapSrv.URL

	mgr.mapStateDir = stateDir
	mgr.mapOTAConfigPath = otaPath
	mgr.mapPortalOrigin = mapSrv.URL
	mgr.mapAPIOrigin = mapSrv.URL
	mgr.mapAllowInsecure = true

	// Initial status check: unbound, OTA version present, secret never leaked.
	initStatus, err := mgr.GetMAPBindingStatus()
	if err != nil {
		t.Fatalf("GetMAPBindingStatus: %v", err)
	}
	if initStatus.Bound || initStatus.State != "unbound" || initStatus.OTAVersion != "2.0.0" {
		t.Fatalf("unexpected initial MAP binding status: %+v", initStatus)
	}
	rawInit, _ := json.Marshal(initStatus)
	if strings.Contains(string(rawInit), "OTA_SUPER_SECRET_TOKEN") {
		t.Fatalf("OTA device_token leaked in status: %s", string(rawInit))
	}

	// Reject QR targeting a different environment.
	if _, err := mgr.ClaimMAPBinding(context.Background(), `{"v":2,"type":"maixcam_bind","base_url":"https://evil.example","ticket":"mbp2_validticket12345"}`); err == nil {
		t.Fatal("expected error for mismatching QR base_url")
	}

	qr := fmt.Sprintf(`{"v":2,"type":"maixcam_bind","base_url":%q,"ticket":"mbp2_validticket12345"}`, mapSrv.URL)
	claimRes, err := mgr.ClaimMAPBinding(context.Background(), qr)
	if err != nil {
		t.Fatalf("ClaimMAPBinding: %v", err)
	}
	if claimRes.ClaimID != claimUUID || claimRes.PairingCode != "654321" {
		t.Fatalf("unexpected claim result: %+v", claimRes)
	}

	var sawAccountsUpdated, sawSucceeded bool
	deadline := time.After(6 * time.Second)
	for !sawSucceeded || !sawAccountsUpdated {
		select {
		case ev := <-evCh:
			switch ev.Type {
			case "auth.updated":
				payload, _ := ev.Payload.(map[string]any)
				s, _ := payload["session"].(AuthSession)
				if s.State == "succeeded" {
					sawSucceeded = true
				}
				if s.State == "failed" {
					t.Fatalf("MAP binding failed: %s", s.Error)
				}
			case "accounts.updated":
				sawAccountsUpdated = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for MAP binding completion (status=%+v)", mgr.GetAuthStatus())
		}
	}

	// Verify binding.json and device_p256.pem permissions & bound status.
	for _, fname := range []string{"binding.json", "device_p256.pem"} {
		st, err := os.Stat(filepath.Join(stateDir, fname))
		if err != nil {
			t.Fatalf("stat %s: %v", fname, err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 on %s, got %o", fname, st.Mode().Perm())
		}
	}

	finalStatus, err := mgr.GetMAPBindingStatus()
	if err != nil {
		t.Fatalf("final GetMAPBindingStatus: %v", err)
	}
	if !finalStatus.Bound || finalStatus.State != "bound" || !finalStatus.HasKey || !finalStatus.HasPrivKey || finalStatus.Account != "pinea@openbmb" {
		t.Fatalf("unexpected final MAP binding status: %+v", finalStatus)
	}
	rawFinal, _ := json.Marshal(finalStatus)
	if strings.Contains(string(rawFinal), issuedKey) {
		t.Fatalf("raw api_key leaked in GetMAPBindingStatus: %s", string(rawFinal))
	}

	// Verify auto-imported and activated openbmb account.
	activeID, accounts := mgr.ListAccounts()
	if activeID != "import_openbmb_device" || len(accounts) != 1 || accounts[0].AuthMode != "map_device" {
		t.Fatalf("unexpected accounts after binding: active=%q accounts=%+v", activeID, accounts)
	}
	if cfg, ok := activatedCfg.Load().(config.LLMConfig); !ok || cfg.Provider != "openbmb" || cfg.AuthMode != "map_device" {
		t.Fatalf("expected onActivate with openbmb map_device, got %+v", activatedCfg.Load())
	}

	// StartAuth with openbmb map_device when already bound succeeds immediately.
	sess, err := mgr.StartAuth(StartAuthRequest{Provider: "openbmb", AuthMode: "map_device"})
	if err != nil || sess.State != "succeeded" {
		t.Fatalf("expected StartAuth openbmb map_device when bound to succeed, got err=%v sess=%+v", err, sess)
	}

	// Verify llm.LoadMAPBinding sees bound record.
	loaded, err := llm.LoadMAPBinding(stateDir)
	if err != nil || loaded == nil || loaded.State != "bound" || loaded.APIKey != issuedKey {
		t.Fatalf("unexpected LoadMAPBinding: %+v err=%v", loaded, err)
	}
}

func TestUpdateAccountModelAndSyncActiveAccount(t *testing.T) {
	dataDir := t.TempDir()
	b := bus.New()
	defer b.Close()

	evCh, cancelSub := b.Subscribe(16)
	defer cancelSub()

	var activated atomic.Value
	mgr, err := NewManager(dataDir, b, func(cfg config.LLMConfig) {
		activated.Store(cfg)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Seed an account with MapStateDir, ExtraHeaders, Source, and APIKey.
	_, err = mgr.UpsertAccount(config.AccountProfile{
		ID:           "openbmb-1",
		Name:         "OpenBMB MAP",
		Provider:     "openbmb",
		Protocol:     "openai_chat",
		AuthMode:     "map_device",
		BaseURL:      "https://api.modelbest.cn/v1",
		APIKey:       "sk-map-preserve-9999",
		Model:        "MiniCPM-V-4.7-1B",
		MapStateDir:  "/tmp/map-state-dir",
		ExtraHeaders: map[string]string{"X-Device": "pinea"},
		Source:       "map_binding",
		LoggedIn:     true,
	}, true)
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	// Drain initial accounts.updated event.
	select {
	case <-evCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial accounts.updated")
	}

	// Validation errors.
	if _, _, err := mgr.UpdateAccountModel("openbmb-1", "   "); err == nil {
		t.Fatal("expected error for empty model")
	}
	if _, _, err := mgr.UpdateAccountModel("missing-id", "MiniCPM-o-5.5"); err != ErrAccountNotFound {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}

	redacted, activeID, err := mgr.UpdateAccountModel("openbmb-1", "MiniCPM-o-5.5")
	if err != nil {
		t.Fatalf("UpdateAccountModel: %v", err)
	}
	if activeID != "openbmb-1" || redacted.Model != "MiniCPM-o-5.5" || !redacted.HasSecret {
		t.Fatalf("unexpected redacted result: active=%q redacted=%+v", activeID, redacted)
	}

	// onActivate must receive updated model with preserved credentials and MapStateDir.
	cfg, ok := activated.Load().(config.LLMConfig)
	if !ok || cfg.Model != "MiniCPM-o-5.5" || cfg.APIKey != "sk-map-preserve-9999" || cfg.MapStateDir != "/tmp/map-state-dir" {
		t.Fatalf("unexpected onActivate config: %+v", cfg)
	}

	// accounts.updated event must be emitted.
	select {
	case ev := <-evCh:
		if ev.Type != "accounts.updated" {
			t.Fatalf("expected accounts.updated, got %s", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for accounts.updated after UpdateAccountModel")
	}

	// Verify disk persistence without credential loss.
	diskStore, err := config.LoadAccountStore(dataDir)
	if err != nil {
		t.Fatalf("LoadAccountStore: %v", err)
	}
	diskAcc, _, ok := diskStore.FindAccount("openbmb-1")
	if !ok || diskAcc.Model != "MiniCPM-o-5.5" || diskAcc.APIKey != "sk-map-preserve-9999" ||
		diskAcc.MapStateDir != "/tmp/map-state-dir" || diskAcc.Source != "map_binding" {
		t.Fatalf("unexpected persisted account after UpdateAccountModel: %+v", diskAcc)
	}

	// SyncActiveAccountFromConfig updates model when provider matches, without clearing APIKey/MapStateDir/Source.
	if err := mgr.SyncActiveAccountFromConfig(config.LLMConfig{
		Provider: "openbmb",
		Model:    "MiniCPM-V-4.7-35B-A3B",
		APIKey:   "",
	}); err != nil {
		t.Fatalf("SyncActiveAccountFromConfig: %v", err)
	}
	diskStore2, err := config.LoadAccountStore(dataDir)
	if err != nil {
		t.Fatalf("LoadAccountStore 2: %v", err)
	}
	diskAcc2, _, _ := diskStore2.FindAccount("openbmb-1")
	if diskAcc2.Model != "MiniCPM-V-4.7-35B-A3B" || diskAcc2.APIKey != "sk-map-preserve-9999" ||
		diskAcc2.MapStateDir != "/tmp/map-state-dir" || diskAcc2.Source != "map_binding" {
		t.Fatalf("unexpected persisted account after SyncActiveAccountFromConfig: %+v", diskAcc2)
	}

	// Mismatched provider leaves active account untouched.
	if err := mgr.SyncActiveAccountFromConfig(config.LLMConfig{
		Provider: "openai",
		Model:    "gpt-4o",
	}); err != nil {
		t.Fatalf("SyncActiveAccountFromConfig mismatch: %v", err)
	}
	diskStore3, _ := config.LoadAccountStore(dataDir)
	diskAcc3, _, _ := diskStore3.FindAccount("openbmb-1")
	if diskAcc3.Model != "MiniCPM-V-4.7-35B-A3B" {
		t.Fatalf("mismatched provider mutated active account: %+v", diskAcc3)
	}
}
