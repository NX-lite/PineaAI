package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pinea-core/internal/agent"
	"pinea-core/internal/bthid"
	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/crush"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
	"pinea-core/internal/tools"
)

func TestHTTPAndSSEEndpointsEndToEnd(t *testing.T) {
	// Mock OpenAI SSE server supporting two turns: tool_call -> final message.
	var turn atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		if turn.Add(1) == 1 {
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"note.txt\",\"content\":\"hello\"}"}}]},"finish_reason":"tool_calls"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"Saved note."},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer mockLLM.Close()

	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := tools.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	tools.RegisterFileTools(reg, ws)

	b := bus.New()
	defer b.Close()

	llmClient := llm.NewOpenAIClient(config.LLMConfig{
		BaseURL:        mockLLM.URL,
		Model:          "mock-model",
		TimeoutSeconds: 5,
	})
	loop := agent.NewLoop(agent.Options{
		Model:             "mock-model",
		MaxIterations:     5,
		ConfirmHighRisk:   true,
		PermissionTimeout: 5 * time.Second,
	}, llmClient, reg, store, b)

	btMgr := bthid.NewManager()
	srv := New("127.0.0.1:0", store, b, loop, btMgr)
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	// 1. GET /health
	resp, err := http.Get(api.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if resp.StatusCode != 200 || health["status"] != "ok" || health["version"] != Version {
		t.Fatalf("unexpected /health: status=%d body=%+v", resp.StatusCode, health)
	}
	for _, key := range []string{"provider", "model", "llm_ready"} {
		if _, ok := health[key]; !ok {
			t.Fatalf("missing %q in /health: %+v", key, health)
		}
	}

	// 2. POST /sessions
	resp, err = http.Post(api.URL+"/sessions", "application/json", strings.NewReader(`{"title":"Demo"}`))
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != 200 || created.ID == "" {
		t.Fatalf("POST /sessions failed: status=%d body=%+v", resp.StatusCode, created)
	}

	// 3. Connect GET /events SSE
	sseResp, err := http.Get(api.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	type sseMsg struct {
		event string
		data  string
	}
	evCh := make(chan sseMsg, 32)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		var curEvent string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				evCh <- sseMsg{event: curEvent, data: strings.TrimPrefix(line, "data: ")}
			}
		}
	}()

	// 4. POST /sessions/{id}/messages -> 202
	msgResp, err := http.Post(api.URL+"/sessions/"+created.ID+"/messages", "application/json",
		strings.NewReader(`{"content":"write a note","source":"web","image_b64":""}`))
	if err != nil {
		t.Fatal(err)
	}
	msgResp.Body.Close()
	if msgResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", msgResp.StatusCode)
	}

	// Wait for permission.asked, approve via POST /permissions/{id}, then wait for message.done.
	var sawDone bool
	var sawToolEnd bool
	deadline := time.After(4 * time.Second)
	for !sawDone {
		select {
		case msg := <-evCh:
			switch msg.event {
			case "permission.asked":
				var p struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal([]byte(msg.data), &p)
				permResp, err := http.Post(api.URL+"/permissions/"+p.ID, "application/json",
					strings.NewReader(`{"approved":true,"reason":"ok"}`))
				if err != nil {
					t.Fatal(err)
				}
				permResp.Body.Close()
				if permResp.StatusCode != 200 {
					t.Fatalf("POST /permissions failed: %d", permResp.StatusCode)
				}
			case "tool.end":
				sawToolEnd = true
			case "message.done":
				sawDone = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE completion")
		}
	}
	if !sawToolEnd {
		t.Fatalf("expected tool.end SSE event")
	}

	// 5. GET /sessions and GET /sessions/{id}
	listResp, err := http.Get(api.URL + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	var listBody struct {
		Sessions []session.Summary `json:"sessions"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listBody)
	listResp.Body.Close()
	if len(listBody.Sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(listBody.Sessions))
	}

	getResp, err := http.Get(api.URL + "/sessions/" + created.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sessView struct {
		ID       string `json:"id"`
		Messages []any  `json:"messages"`
	}
	_ = json.NewDecoder(getResp.Body).Decode(&sessView)
	getResp.Body.Close()
	if sessView.ID != created.ID || len(sessView.Messages) < 3 {
		t.Fatalf("unexpected GET /sessions/{id}: %+v", sessView)
	}

	// 6. POST /estop & GET /internal/bthid/status & POST /internal/bthid/action
	estopResp, err := http.Post(api.URL+"/estop", "application/json", bytes.NewBufferString(`{"active":true,"reason":"halt"}`))
	if err != nil {
		t.Fatal(err)
	}
	var estopBody map[string]any
	_ = json.NewDecoder(estopResp.Body).Decode(&estopBody)
	estopResp.Body.Close()
	if estopBody["estop"] != true || !btMgr.IsEStop() {
		t.Fatalf("expected estop=true on agent and bthid, got %+v (btMgr=%v)", estopBody, btMgr.IsEStop())
	}

	btResp, err := http.Get(api.URL + "/internal/bthid/status")
	if err != nil {
		t.Fatal(err)
	}
	btResp.Body.Close()
	if btResp.StatusCode != 200 {
		t.Fatalf("unexpected bthid status code: %d", btResp.StatusCode)
	}

	btActResp, err := http.Post(api.URL+"/internal/bthid/action", "application/json", strings.NewReader(`{"action":"click","x":10,"y":10}`))
	if err != nil {
		t.Fatal(err)
	}
	btActResp.Body.Close()
	if btActResp.StatusCode != http.StatusLocked {
		t.Fatalf("expected 423 Locked when estop active, got %d", btActResp.StatusCode)
	}

	// Clear estop and verify float coordinates + mouse_button pass JSON validation (503 when bthid unavailable, not 400).
	clearResp, err := http.Post(api.URL+"/estop", "application/json", bytes.NewBufferString(`{"active":false,"reason":"resume"}`))
	if err != nil {
		t.Fatal(err)
	}
	clearResp.Body.Close()
	if btMgr.IsEStop() {
		t.Fatalf("expected bthid estop cleared after /estop active=false")
	}

	floatResp, err := http.Post(api.URL+"/internal/bthid/action", "application/json",
		strings.NewReader(`{"action":"mouse_button","button":"left","down":true,"x":500.0,"y":250.5}`))
	if err != nil {
		t.Fatal(err)
	}
	floatResp.Body.Close()
	if floatResp.StatusCode == http.StatusBadRequest {
		t.Fatalf("unexpected 400 Bad Request for float coords / mouse_button")
	}

	// Verify NaN/Infinity/unsupported action returns 400 Bad Request.
	for _, badBody := range []string{
		`{"action":"move_abs","x":NaN,"y":100}`,
		`{"action":"move_abs","x":100,"y":Infinity}`,
		`{"action":"unknown_op"}`,
	} {
		badResp, err := http.Post(api.URL+"/internal/bthid/action", "application/json", strings.NewReader(badBody))
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %s, got %d", badBody, badResp.StatusCode)
		}
	}

	// Verify MaxBytesReader returns 413 Request Entity Too Large on oversized bodies.
	overControl := `{"title":"` + strings.Repeat("a", maxControlBodyBytes+1024) + `"}`
	for _, path := range []string{"/sessions", "/estop", "/permissions/perm_1", "/internal/bthid/action"} {
		bigResp, err := http.Post(api.URL+path, "application/json", strings.NewReader(overControl))
		if err != nil {
			t.Fatal(err)
		}
		bigResp.Body.Close()
		if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413 on %s, got %d", path, bigResp.StatusCode)
		}
	}

	overMessage := `{"content":"hi","image_b64":"` + strings.Repeat("A", maxMessageBodyBytes+1024) + `"}`
	bigMsgResp, err := http.Post(api.URL+"/sessions/"+created.ID+"/messages", "application/json", strings.NewReader(overMessage))
	if err != nil {
		t.Fatal(err)
	}
	bigMsgResp.Body.Close()
	if bigMsgResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on /sessions/{id}/messages, got %d", bigMsgResp.StatusCode)
	}
}

func TestProviderConfigEndpointsHotSwitchAndPersistence(t *testing.T) {
	mockTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"switched:%s\"},\"finish_reason\":\"stop\"}]}\n\n", body["model"])
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer mockTarget.Close()

	dataDir := t.TempDir()
	store, err := session.NewStore(dataDir, 20)
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	b := bus.New()
	defer b.Close()

	initCfg := config.NormalizeLLMConfig(config.LLMConfig{
		Provider:       "openai",
		BaseURL:        "https://api.openai.com/v1",
		Model:          "gpt-4o-mini",
		TimeoutSeconds: 5,
	})
	loop := agent.NewLoop(agent.Options{
		Model:     initCfg.Model,
		LLMConfig: initCfg,
	}, llm.NewChatClient(initCfg), reg, store, b)

	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	srv.SetDataDir(dataDir)
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	// 1. GET /config/provider
	getResp, err := http.Get(api.URL + "/config/provider")
	if err != nil {
		t.Fatal(err)
	}
	var st llm.ProviderStatus
	_ = json.NewDecoder(getResp.Body).Decode(&st)
	getResp.Body.Close()
	if getResp.StatusCode != 200 || st.Provider != "openai" || st.Ready || len(st.Presets) != 11 {
		t.Fatalf("unexpected initial GET /config/provider: code=%d body=%+v", getResp.StatusCode, st)
	}

	// 2. Reject invalid provider & invalid base_url
	for _, bad := range []string{
		`{"provider":"unknown_vendor"}`,
		`{"provider":"openai","base_url":"ftp://invalid.local"}`,
	} {
		badResp, err := http.Post(api.URL+"/config/provider", "application/json", strings.NewReader(bad))
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", bad, badResp.StatusCode)
		}
	}

	// Connect SSE to observe provider.updated
	evCh, cancelSub := b.Subscribe(16)
	defer cancelSub()

	// 3. POST /config/provider -> gemini_api with persistence and redaction
	postResp, err := http.Post(api.URL+"/config/provider", "application/json",
		strings.NewReader(`{"provider":"gemini_api","api_key":"AIzaSecretValue987654"}`))
	if err != nil {
		t.Fatal(err)
	}
	var rawBody bytes.Buffer
	_, _ = rawBody.ReadFrom(postResp.Body)
	postResp.Body.Close()
	if postResp.StatusCode != 200 {
		t.Fatalf("POST /config/provider gemini_api status=%d body=%s", postResp.StatusCode, rawBody.String())
	}
	if strings.Contains(rawBody.String(), "AIzaSecretValue987654") {
		t.Fatalf("raw api_key leaked in POST /config/provider response: %s", rawBody.String())
	}
	var gemSt llm.ProviderStatus
	if err := json.Unmarshal(rawBody.Bytes(), &gemSt); err != nil {
		t.Fatal(err)
	}
	if !gemSt.Ready || !gemSt.HasAPIKey || gemSt.Model != "gemini-2.5-flash" ||
		gemSt.BaseURL != "https://generativelanguage.googleapis.com/v1beta/openai/" {
		t.Fatalf("unexpected gemini_api status: %+v", gemSt)
	}

	// Verify 0600 file on disk
	overridePath := filepath.Join(dataDir, "provider.json")
	info, err := os.Stat(overridePath)
	if err != nil {
		t.Fatalf("expected persisted provider.json: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 perms on provider.json, got %o", info.Mode().Perm())
	}

	// Verify bus event provider.updated without raw key
	select {
	case ev := <-evCh:
		if ev.Type != "provider.updated" {
			t.Fatalf("expected provider.updated event, got %s", ev.Type)
		}
		evJSON, _ := json.Marshal(ev.Payload)
		if strings.Contains(string(evJSON), "AIzaSecretValue987654") {
			t.Fatalf("raw api_key leaked in bus event: %s", string(evJSON))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for provider.updated event")
	}

	// Verify GET /health reflects updated provider
	hResp, err := http.Get(api.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	hResp.Body.Close()
	if health["provider"] != "gemini_api" || health["model"] != "gemini-2.5-flash" || health["llm_ready"] != true {
		t.Fatalf("unexpected /health after switch: %+v", health)
	}

	// 4. Switch with persist:false to chatgpt_plan without model field -> defaults to chatgpt-plan
	planBody := fmt.Sprintf(`{"provider":"chatgpt_plan","base_url":%q,"persist":false}`, mockTarget.URL)
	planResp, err := http.Post(api.URL+"/config/provider", "application/json", strings.NewReader(planBody))
	if err != nil {
		t.Fatal(err)
	}
	var planSt llm.ProviderStatus
	_ = json.NewDecoder(planResp.Body).Decode(&planSt)
	planResp.Body.Close()
	if planResp.StatusCode != 200 || !planSt.Ready || planSt.Model != "chatgpt-plan" {
		t.Fatalf("expected chatgpt_plan default model chatgpt-plan and ready=true, got code=%d st=%+v", planResp.StatusCode, planSt)
	}

	// 5. Switch with persist:false to mockTarget and verify provider.json was NOT overwritten
	switchBody := fmt.Sprintf(`{"provider":"openai","base_url":%q,"api_key":"sk-temp-123456","model":"mock-v2","persist":false}`, mockTarget.URL)
	swResp, err := http.Post(api.URL+"/config/provider", "application/json", strings.NewReader(switchBody))
	if err != nil {
		t.Fatal(err)
	}
	swResp.Body.Close()
	if swResp.StatusCode != 200 {
		t.Fatalf("expected 200 for persist:false switch, got %d", swResp.StatusCode)
	}
	diskCfg, ok, err := config.LoadProviderOverride(dataDir)
	if err != nil || !ok || diskCfg.Provider != "gemini_api" {
		t.Fatalf("expected provider.json to remain gemini_api when persist=false, got ok=%v err=%v cfg=%+v", ok, err, diskCfg)
	}

	// 5. Verify new session run uses mockTarget
	sess, err := store.CreateSession("hot-switch-run")
	if err != nil {
		t.Fatal(err)
	}
	runResp, err := http.Post(api.URL+"/sessions/"+sess.ID+"/messages", "application/json", strings.NewReader(`{"content":"hello","source":"web"}`))
	if err != nil {
		t.Fatal(err)
	}
	runResp.Body.Close()
	if runResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", runResp.StatusCode)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "message.done" {
				payload, _ := ev.Payload.(map[string]any)
				if payload["text"] != "switched:mock-v2" {
					t.Fatalf("expected response from switched mockTarget, got %v", payload["text"])
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for message.done after hot-switch")
		}
	}
}

func TestAccountsAuthProxyAndRedactionEndpoints(t *testing.T) {
	dataDir := t.TempDir()
	homeDir := t.TempDir()
	claudeDir := filepath.Join(homeDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{
  "env": {
    "ANTHROPIC_BASE_URL": "https://claude-router.example",
    "ANTHROPIC_API_KEY": "sk-ant-import-supersecret-9999"
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := session.NewStore(dataDir, 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	initCfg := config.NormalizeLLMConfig(config.LLMConfig{Provider: "openai", TimeoutSeconds: 5})
	loop := agent.NewLoop(agent.Options{Model: initCfg.Model, LLMConfig: initCfg}, llm.NewChatClient(initCfg), tools.NewRegistry(), store, b)
	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	srv.SetDataDir(dataDir)
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	// 1. GET /accounts
	accResp, err := http.Get(api.URL + "/accounts")
	if err != nil {
		t.Fatal(err)
	}
	var accBody struct {
		OK           bool                 `json:"ok"`
		ActiveID     string               `json:"active_id"`
		Accounts     []any                `json:"accounts"`
		Presets      []llm.ProviderPreset `json:"presets"`
		DetectedCLIs map[string]bool      `json:"detected_clis"`
	}
	_ = json.NewDecoder(accResp.Body).Decode(&accBody)
	accResp.Body.Close()
	if accResp.StatusCode != 200 || !accBody.OK || len(accBody.Presets) != 11 {
		t.Fatalf("unexpected GET /accounts: code=%d body=%+v", accResp.StatusCode, accBody)
	}

	// 2. POST /accounts/import -> strict redaction
	impResp, err := http.Post(api.URL+"/accounts/import", "application/json", strings.NewReader(fmt.Sprintf(`{"home_dir":%q}`, homeDir)))
	if err != nil {
		t.Fatal(err)
	}
	var impRaw bytes.Buffer
	_, _ = impRaw.ReadFrom(impResp.Body)
	impResp.Body.Close()
	if impResp.StatusCode != 200 || strings.Contains(impRaw.String(), "supersecret") {
		t.Fatalf("unexpected POST /accounts/import: code=%d body=%s", impResp.StatusCode, impRaw.String())
	}

	// 3. POST /accounts + POST /accounts/{id}/activate + DELETE /accounts/{id}
	createResp, err := http.Post(api.URL+"/accounts", "application/json", strings.NewReader(`{
  "id": "zcode-intl-1",
  "name": "ZCode Intl",
  "provider": "zcode",
  "region": "intl",
  "protocol": "anthropic",
  "api_key": "zcode-secret-value-5555",
  "extra_headers": {"Authorization": "Bearer header-secret-7777"},
  "activate": false
}`))
	if err != nil {
		t.Fatal(err)
	}
	var createRaw bytes.Buffer
	_, _ = createRaw.ReadFrom(createResp.Body)
	createResp.Body.Close()
	if createResp.StatusCode != 200 || strings.Contains(createRaw.String(), "secret-value") || strings.Contains(createRaw.String(), "header-secret") {
		t.Fatalf("POST /accounts leaked secret or failed: code=%d body=%s", createResp.StatusCode, createRaw.String())
	}

	actResp, err := http.Post(api.URL+"/accounts/zcode-intl-1/activate", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	actResp.Body.Close()
	if actResp.StatusCode != 200 || loop.GetLLMConfig().BaseURL != "https://api.z.ai/api/anthropic" {
		t.Fatalf("POST /accounts/{id}/activate failed: code=%d cfg=%+v", actResp.StatusCode, loop.GetLLMConfig())
	}

	// Invalid path ID rejected with 400
	badAct, err := http.Post(api.URL+"/accounts/bad$id/activate", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	badAct.Body.Close()
	if badAct.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid account id, got %d", badAct.StatusCode)
	}

	// 4. POST /auth/start -> GET /auth/status -> POST /auth/code -> POST /auth/cancel -> POST /auth/logout
	startResp, err := http.Post(api.URL+"/auth/start", "application/json", strings.NewReader(`{"provider":"opencode","base_url":"https://opencode.ai/zen/v1"}`))
	if err != nil {
		t.Fatal(err)
	}
	var startData struct {
		OK      bool `json:"ok"`
		Session struct {
			ID             string `json:"id"`
			Flow           string `json:"flow"`
			State          string `json:"state"`
			NeedsCodeInput bool   `json:"needs_code_input"`
		} `json:"session"`
	}
	_ = json.NewDecoder(startResp.Body).Decode(&startData)
	startResp.Body.Close()
	if startResp.StatusCode != 200 || !startData.OK || startData.Session.Flow != "api_key" || !startData.Session.NeedsCodeInput {
		t.Fatalf("unexpected POST /auth/start: code=%d body=%+v", startResp.StatusCode, startData)
	}

	codeResp, err := http.Post(api.URL+"/auth/code", "application/json",
		strings.NewReader(fmt.Sprintf(`{"session_id":%q,"code":"oc-zen-secret-1234"}`, startData.Session.ID)))
	if err != nil {
		t.Fatal(err)
	}
	var codeRaw bytes.Buffer
	_, _ = codeRaw.ReadFrom(codeResp.Body)
	codeResp.Body.Close()
	if codeResp.StatusCode != 200 || strings.Contains(codeRaw.String(), "oc-zen-secret-1234") {
		t.Fatalf("unexpected POST /auth/code: code=%d body=%s", codeResp.StatusCode, codeRaw.String())
	}

	// 5. GET/POST /config/proxy + GET /auth/network-check
	pxResp, err := http.Post(api.URL+"/config/proxy", "application/json", strings.NewReader(`{"proxy_url":"socks5h://127.0.0.1:1080"}`))
	if err != nil {
		t.Fatal(err)
	}
	pxResp.Body.Close()
	if pxResp.StatusCode != 200 || loop.GetLLMConfig().ProxyURL != "socks5h://127.0.0.1:1080" {
		t.Fatalf("POST /config/proxy failed: code=%d proxy=%q", pxResp.StatusCode, loop.GetLLMConfig().ProxyURL)
	}

	getPx, err := http.Get(api.URL + "/config/proxy")
	if err != nil {
		t.Fatal(err)
	}
	var pxBody map[string]any
	_ = json.NewDecoder(getPx.Body).Decode(&pxBody)
	getPx.Body.Close()
	if pxBody["proxy_url"] != "socks5h://127.0.0.1:1080" {
		t.Fatalf("unexpected GET /config/proxy: %+v", pxBody)
	}

	badPx, err := http.Post(api.URL+"/config/proxy", "application/json", strings.NewReader(`{"proxy_url":"ftp://bad:21"}`))
	if err != nil {
		t.Fatal(err)
	}
	badPx.Body.Close()
	if badPx.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid proxy_url, got %d", badPx.StatusCode)
	}

	// Logout + Delete
	loResp, err := http.Post(api.URL+"/auth/logout", "application/json", strings.NewReader(`{"account_id":"zcode-intl-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	loResp.Body.Close()
	if loResp.StatusCode != 200 {
		t.Fatalf("POST /auth/logout failed: %d", loResp.StatusCode)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, api.URL+"/accounts/zcode-intl-1", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != 200 {
		t.Fatalf("DELETE /accounts/{id} failed: %d", delResp.StatusCode)
	}

	// MaxBytesReader 413 checks on new endpoints
	bigBody := `{"proxy_url":"` + strings.Repeat("a", maxControlBodyBytes+1024) + `"}`
	for _, path := range []string{"/accounts", "/auth/start", "/auth/code", "/auth/cancel", "/auth/logout", "/config/proxy", "/auth/map-binding/claim"} {
		bigR, err := http.Post(api.URL+path, "application/json", strings.NewReader(bigBody))
		if err != nil {
			t.Fatal(err)
		}
		bigR.Body.Close()
		if bigR.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413 on %s, got %d", path, bigR.StatusCode)
		}
	}

	// 6. GET /auth/map-binding & POST /auth/map-binding/claim validation
	mapDir := t.TempDir()
	t.Setenv("MAP_STATE_DIR", mapDir)
	if err := os.WriteFile(filepath.Join(mapDir, "binding.json"), []byte(`{"v":1,"binding":{"state":"bound","binding_id":"11111111-1111-4111-8111-111111111111","api_key":"sk-map-http-secret-1234","base_url":"https://api.modelbest.cn","account":"demo"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mapResp, err := http.Get(api.URL + "/auth/map-binding")
	if err != nil {
		t.Fatal(err)
	}
	var mapRaw bytes.Buffer
	_, _ = mapRaw.ReadFrom(mapResp.Body)
	mapResp.Body.Close()
	if mapResp.StatusCode != 200 || strings.Contains(mapRaw.String(), "sk-map-http-secret-1234") {
		t.Fatalf("unexpected GET /auth/map-binding: code=%d body=%s", mapResp.StatusCode, mapRaw.String())
	}

	badClaim, err := http.Post(api.URL+"/auth/map-binding/claim", "application/json", strings.NewReader(`{"qr_payload":"{\"v\":2,\"type\":\"maixcam_bind\",\"base_url\":\"https://evil.example\",\"ticket\":\"mbp2_12345678\"}"}`))
	if err != nil {
		t.Fatal(err)
	}
	badClaim.Body.Close()
	if badClaim.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid MAP QR payload, got %d", badClaim.StatusCode)
	}
}

func TestOpenAIProxyModelsAndChatCompletions(t *testing.T) {
	var seenModel string
	var seenImageParts int

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModel, _ = body["model"].(string)
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, ok := msgs[0].(map[string]any); ok {
				if parts, ok := m0["content"].([]any); ok {
					seenImageParts = len(parts)
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<think>ok</think>Looking \"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<tool_call><function=capture_screen></function></tool_call>\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer mockUpstream.Close()

	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	llmClient := llm.NewOpenAIClient(config.LLMConfig{
		BaseURL:        mockUpstream.URL,
		APIKey:         "k",
		Model:          "MiniCPM-V-4.7-1B",
		TimeoutSeconds: 5,
	})
	loop := agent.NewLoop(agent.Options{
		Model:     "MiniCPM-V-4.7-1B",
		LLMConfig: config.LLMConfig{Provider: "openai", BaseURL: mockUpstream.URL, APIKey: "k", Model: "MiniCPM-V-4.7-1B"},
	}, llmClient, tools.NewRegistry(), store, b)

	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	// 1. GET /v1/models
	mResp, err := http.Get(api.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	var modelsBody struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(mResp.Body).Decode(&modelsBody)
	mResp.Body.Close()
	if mResp.StatusCode != 200 || modelsBody.Object != "list" || len(modelsBody.Data) != 1 || modelsBody.Data[0].ID != "pinea-active" {
		t.Fatalf("unexpected /v1/models: %+v", modelsBody)
	}

	// 2. Non-streaming POST /v1/chat/completions with multipart image_url
	reqBody := `{"model":"pinea-active","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,AAAA"}}]}]}`
	cResp, err := http.Post(api.URL+"/v1/chat/completions", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	var cmpl struct {
		Object  string `json:"object"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string             `json:"content"`
				ToolCalls []session.ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.NewDecoder(cResp.Body).Decode(&cmpl)
	cResp.Body.Close()
	if cResp.StatusCode != 200 || cmpl.Object != "chat.completion" || len(cmpl.Choices) != 1 {
		t.Fatalf("unexpected non-streaming completion: code=%d body=%+v", cResp.StatusCode, cmpl)
	}
	if seenModel != "MiniCPM-V-4.7-1B" || seenImageParts != 2 {
		t.Fatalf("expected active model & multipart image forwarded, got model=%q parts=%d", seenModel, seenImageParts)
	}
	if cmpl.Choices[0].FinishReason != "tool_calls" || cmpl.Choices[0].Message.Content != "Looking" || len(cmpl.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("unexpected choice: %+v", cmpl.Choices[0])
	}

	// 3. Streaming POST /v1/chat/completions
	sReq := `{"model":"pinea-active","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	sResp, err := http.Post(api.URL+"/v1/chat/completions", "application/json", strings.NewReader(sReq))
	if err != nil {
		t.Fatal(err)
	}
	defer sResp.Body.Close()
	var sseBuf bytes.Buffer
	_, _ = sseBuf.ReadFrom(sResp.Body)
	sseText := sseBuf.String()
	if !strings.Contains(sseText, `"content":"Looking "`) ||
		!strings.Contains(sseText, `"name":"capture_screen"`) ||
		!strings.Contains(sseText, `"finish_reason":"tool_calls"`) ||
		!strings.Contains(sseText, "data: [DONE]") {
		t.Fatalf("unexpected OpenAI proxy SSE output:\n%s", sseText)
	}

	// 4. Health includes agent_backend & crush_ready
	hResp, err := http.Get(api.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	hResp.Body.Close()
	if health["agent_backend"] != "builtin" || health["crush_ready"] != false {
		t.Fatalf("unexpected builtin health fields: %+v", health)
	}
}

func TestServerCrushBridgeRouting(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	var grantAction string
	var cancelCalled, clearCalled bool
	sendPerm := make(chan struct{}, 1)
	mockCrush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws_srv"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_srv/agent/init":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws_srv/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			flusher.Flush()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-sendPerm:
					fmt.Fprint(w, "event: permission_request\ndata: {\"id\":\"p_srv_1\",\"session_id\":\"cs_100\",\"tool_name\":\"bash\",\"description\":\"run cmd\",\"params\":{\"cmd\":\"id\"}}\n\n")
					flusher.Flush()
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_srv/sessions":
			_, _ = w.Write([]byte(`{"id":"cs_100","title":"Crush"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_srv/agent":
			select {
			case sendPerm <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_srv/permissions/grant":
			var body struct {
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			grantAction = body.Action
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_srv/agent/sessions/cs_100/cancel":
			cancelCalled = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws_srv/agent/sessions/cs_100/prompts/clear":
			clearCalled = true
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCrush.Close()

	evCh, unsub := b.Subscribe(16)
	defer unsub()

	bridge := crush.NewBridge(crush.Config{
		DataDir:      t.TempDir(),
		WorkspaceDir: t.TempDir(),
		CrushHost:    mockCrush.URL,
	}, store, b)
	if err := bridge.Attach(t.Context()); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer bridge.Stop(t.Context())

	loop := agent.NewLoop(agent.Options{Model: "m"}, nil, tools.NewRegistry(), store, b)
	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	srv.SetCrushBridge(bridge)

	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	hResp, err := http.Get(api.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	hResp.Body.Close()
	if health["agent_backend"] != "crush" || health["crush_ready"] != true {
		t.Fatalf("expected crush health, got %+v", health)
	}

	sResp, err := http.Post(api.URL+"/sessions", "application/json", strings.NewReader(`{"title":"Crush"}`))
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&created)
	sResp.Body.Close()
	if created.ID != "cs_100" {
		t.Fatalf("expected cs_100, got %q", created.ID)
	}

	mResp, err := http.Post(api.URL+"/sessions/"+created.ID+"/messages", "application/json", strings.NewReader(`{"content":"hello","source":"web"}`))
	if err != nil {
		t.Fatal(err)
	}
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", mResp.StatusCode)
	}

	deadline := time.After(3 * time.Second)
	var permID string
	for permID == "" {
		select {
		case ev := <-evCh:
			if ev.Type == "permission.asked" {
				p := ev.Payload.(map[string]any)
				permID, _ = p["id"].(string)
			}
		case <-deadline:
			t.Fatal("timed out waiting for permission.asked")
		}
	}

	pResp, err := http.Post(api.URL+"/permissions/"+permID, "application/json", strings.NewReader(`{"approved":true,"reason":"ok"}`))
	if err != nil {
		t.Fatal(err)
	}
	pResp.Body.Close()
	if pResp.StatusCode != 200 || grantAction != "allow" {
		t.Fatalf("expected permission forwarded as allow, status=%d action=%q", pResp.StatusCode, grantAction)
	}

	eResp, err := http.Post(api.URL+"/estop", "application/json", strings.NewReader(`{"active":true,"reason":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	eResp.Body.Close()
	if !cancelCalled || !clearCalled {
		t.Fatalf("expected crush cancel (%v) and clear (%v) on /estop", cancelCalled, clearCalled)
	}
}

func TestAccountModelUpdateAndProviderPreserveKey(t *testing.T) {
	dataDir := t.TempDir()
	mapStateDir := filepath.Join(dataDir, "map_state")
	store, err := session.NewStore(dataDir, 20)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	defer b.Close()

	initCfg := config.NormalizeLLMConfig(config.LLMConfig{
		Provider:       "openbmb",
		TimeoutSeconds: 5,
	})
	loop := agent.NewLoop(agent.Options{
		Model:     initCfg.Model,
		LLMConfig: initCfg,
	}, llm.NewChatClient(initCfg), tools.NewRegistry(), store, b)

	srv := New("127.0.0.1:0", store, b, loop, bthid.NewManager())
	srv.SetDataDir(dataDir)

	mgr, err := srv.getAuthManager()
	if err != nil {
		t.Fatalf("getAuthManager: %v", err)
	}
	_, err = mgr.UpsertAccount(config.AccountProfile{
		ID:          "openbmb-map-1",
		Name:        "OpenBMB MAP",
		Provider:    "openbmb",
		Protocol:    "openai_chat",
		AuthMode:    "api_key",
		BaseURL:     "https://api.modelbest.cn/v1",
		APIKey:      "sk-map-secret-preserve-1234",
		Model:       "MiniCPM-V-4.7-1B",
		MapStateDir: mapStateDir,
		Source:      "map_binding",
		LoggedIn:    true,
	}, true)
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	// 1. Validation errors on POST /accounts/{id}/model
	emptyResp, err := http.Post(api.URL+"/accounts/openbmb-map-1/model", "application/json", strings.NewReader(`{"model":"  "}`))
	if err != nil {
		t.Fatal(err)
	}
	emptyResp.Body.Close()
	if emptyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty model, got %d", emptyResp.StatusCode)
	}

	notFoundResp, err := http.Post(api.URL+"/accounts/missing-acct/model", "application/json", strings.NewReader(`{"model":"MiniCPM-o-5.5"}`))
	if err != nil {
		t.Fatal(err)
	}
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown account, got %d", notFoundResp.StatusCode)
	}

	// 2. POST /accounts/{id}/model updates active model, preserves APIKey & MapStateDir, updates /health and accounts.json.
	updResp, err := http.Post(api.URL+"/accounts/openbmb-map-1/model", "application/json", strings.NewReader(`{"model":"MiniCPM-o-5.5"}`))
	if err != nil {
		t.Fatal(err)
	}
	var updRaw bytes.Buffer
	_, _ = updRaw.ReadFrom(updResp.Body)
	updResp.Body.Close()
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /accounts/{id}/model failed: code=%d body=%s", updResp.StatusCode, updRaw.String())
	}
	if strings.Contains(updRaw.String(), "sk-map-secret-preserve-1234") {
		t.Fatalf("raw api_key leaked in POST /accounts/{id}/model response: %s", updRaw.String())
	}
	var updBody struct {
		OK       bool                   `json:"ok"`
		ActiveID string                 `json:"active_id"`
		Account  config.RedactedAccount `json:"account"`
		Status   llm.ProviderStatus     `json:"status"`
	}
	if err := json.Unmarshal(updRaw.Bytes(), &updBody); err != nil {
		t.Fatal(err)
	}
	if !updBody.OK || updBody.ActiveID != "openbmb-map-1" ||
		updBody.Account.Model != "MiniCPM-o-5.5" || !updBody.Account.HasSecret ||
		updBody.Account.MapStateDir != mapStateDir ||
		updBody.Status.Model != "MiniCPM-o-5.5" || !updBody.Status.HasAPIKey {
		t.Fatalf("unexpected POST /accounts/{id}/model response: %+v", updBody)
	}

	// Verify /health immediately reflects the updated model.
	hResp, err := http.Get(api.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	hResp.Body.Close()
	if health["model"] != "MiniCPM-o-5.5" || health["llm_ready"] != true {
		t.Fatalf("unexpected /health after model update: %+v", health)
	}

	// Verify active agent config retained APIKey and MapStateDir.
	curLLM := loop.GetLLMConfig()
	if curLLM.Model != "MiniCPM-o-5.5" || curLLM.APIKey != "sk-map-secret-preserve-1234" || curLLM.MapStateDir != mapStateDir {
		t.Fatalf("active LLMConfig mutated unexpectedly: %+v", curLLM)
	}

	// Verify accounts.json persisted on disk.
	diskStore, err := config.LoadAccountStore(dataDir)
	if err != nil {
		t.Fatalf("LoadAccountStore: %v", err)
	}
	diskAcc, _, ok := diskStore.FindAccount("openbmb-map-1")
	if !ok || diskAcc.Model != "MiniCPM-o-5.5" || diskAcc.APIKey != "sk-map-secret-preserve-1234" || diskAcc.MapStateDir != mapStateDir {
		t.Fatalf("unexpected disk account after POST /accounts/{id}/model: %+v", diskAcc)
	}

	// 3. PATCH /accounts/{id}/model also works.
	patchReq, _ := http.NewRequest(http.MethodPatch, api.URL+"/accounts/openbmb-map-1/model", strings.NewReader(`{"model":"MiniCPM5-15B-A2.5B"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	var patchBody struct {
		OK      bool                   `json:"ok"`
		Account config.RedactedAccount `json:"account"`
	}
	_ = json.NewDecoder(patchResp.Body).Decode(&patchBody)
	patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusOK || !patchBody.OK || patchBody.Account.Model != "MiniCPM5-15B-A2.5B" {
		t.Fatalf("PATCH /accounts/{id}/model failed: code=%d body=%+v", patchResp.StatusCode, patchBody)
	}

	// 4. POST /config/provider with api_key="" on same provider preserves existing APIKey, BaseURL, and syncs accounts.json.
	provResp, err := http.Post(api.URL+"/config/provider", "application/json",
		strings.NewReader(`{"provider":"openbmb","model":"MiniCPM-V-4.7-35B-A3B","api_key":""}`))
	if err != nil {
		t.Fatal(err)
	}
	var provSt llm.ProviderStatus
	_ = json.NewDecoder(provResp.Body).Decode(&provSt)
	provResp.Body.Close()
	if provResp.StatusCode != http.StatusOK || !provSt.HasAPIKey || !provSt.Ready ||
		provSt.Model != "MiniCPM-V-4.7-35B-A3B" || provSt.BaseURL != "https://api.modelbest.cn/v1" {
		t.Fatalf("POST /config/provider with empty api_key failed to preserve credentials: code=%d st=%+v", provResp.StatusCode, provSt)
	}

	afterProvLLM := loop.GetLLMConfig()
	if afterProvLLM.APIKey != "sk-map-secret-preserve-1234" || afterProvLLM.MapStateDir != mapStateDir || afterProvLLM.Model != "MiniCPM-V-4.7-35B-A3B" {
		t.Fatalf("expected preserved APIKey & MapStateDir after POST /config/provider: %+v", afterProvLLM)
	}

	diskStore2, err := config.LoadAccountStore(dataDir)
	if err != nil {
		t.Fatalf("LoadAccountStore 2: %v", err)
	}
	diskAcc2, _, ok := diskStore2.FindAccount("openbmb-map-1")
	if !ok || diskAcc2.Model != "MiniCPM-V-4.7-35B-A3B" || diskAcc2.APIKey != "sk-map-secret-preserve-1234" || diskAcc2.MapStateDir != mapStateDir {
		t.Fatalf("expected accounts.json synced after POST /config/provider: %+v", diskAcc2)
	}

	// 5. Explicit clear_api_key=true clears APIKey, and switching provider clears stale AccountID/MapStateDir.
	clearResp, err := http.Post(api.URL+"/config/provider", "application/json",
		strings.NewReader(`{"provider":"openbmb","model":"MiniCPM-V-4.7-1B","clear_api_key":true,"persist":false}`))
	if err != nil {
		t.Fatal(err)
	}
	var clearSt llm.ProviderStatus
	_ = json.NewDecoder(clearResp.Body).Decode(&clearSt)
	clearResp.Body.Close()
	if clearResp.StatusCode != http.StatusOK || clearSt.HasAPIKey {
		t.Fatalf("expected clear_api_key=true to clear key, got code=%d st=%+v", clearResp.StatusCode, clearSt)
	}

	switchResp, err := http.Post(api.URL+"/config/provider", "application/json",
		strings.NewReader(`{"provider":"openai","api_key":"sk-openai-new","persist":false}`))
	if err != nil {
		t.Fatal(err)
	}
	switchResp.Body.Close()
	if switchResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 switching provider, got %d", switchResp.StatusCode)
	}
	switchedLLM := loop.GetLLMConfig()
	if switchedLLM.AccountID != "" || switchedLLM.MapStateDir != "" || switchedLLM.APIKey != "sk-openai-new" {
		t.Fatalf("expected stale account fields cleared on provider switch, got %+v", switchedLLM)
	}
}
