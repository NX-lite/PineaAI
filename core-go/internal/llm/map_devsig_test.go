package llm

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"pinea-core/internal/config"
)

func verifyMAPRequestSignature(t *testing.T, r *http.Request, body []byte, pub *ecdsa.PublicKey) {
	t.Helper()

	sigInput := r.Header.Get("Signature-Input")
	sigHeader := r.Header.Get("Signature")
	if !strings.HasPrefix(sigInput, "maix=(") {
		t.Fatalf("unexpected Signature-Input: %q", sigInput)
	}
	if !strings.HasPrefix(sigHeader, "maix=:") || !strings.HasSuffix(sigHeader, ":") {
		t.Fatalf("unexpected Signature header: %q", sigHeader)
	}
	sigB64 := strings.TrimSuffix(strings.TrimPrefix(sigHeader, "maix=:"), ":")
	rawSig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		t.Fatalf("decode Signature base64: %v", err)
	}
	if len(rawSig) != 64 {
		t.Fatalf("expected 64-byte r||s signature, got %d", len(rawSig))
	}

	params := strings.TrimPrefix(sigInput, "maix=")
	re := regexp.MustCompile(`^\(([^)]+)\);created=(\d+);nonce="([A-Za-z0-9_-]+)";alg="ecdsa-p256-sha256"$`)
	m := re.FindStringSubmatch(params)
	if len(m) != 4 {
		t.Fatalf("Signature-Input did not match expected RFC 9421 format: %q", sigInput)
	}

	fieldTokens := strings.Fields(m[1])
	lines := make([]string, 0, len(fieldTokens)+1)
	for _, tok := range fieldTokens {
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
			if r.URL.RawQuery != "" {
				val = "?" + r.URL.RawQuery
			} else {
				val = "?"
			}
		case "authorization":
			val = r.Header.Get("Authorization")
		case "content-type":
			val = r.Header.Get("Content-Type")
		case "content-digest":
			sum := sha256.Sum256(body)
			wantDigest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
			if got := r.Header.Get("Content-Digest"); got != wantDigest {
				t.Fatalf("Content-Digest mismatch: got %q want %q", got, wantDigest)
			}
			val = wantDigest
		default:
			t.Fatalf("unexpected signed component %q", name)
		}
		lines = append(lines, fmt.Sprintf(`"%s": %s`, name, val))
	}
	lines = append(lines, fmt.Sprintf(`"@signature-params": %s`, params))
	sigBase := strings.Join(lines, "\n")
	baseHash := sha256.Sum256([]byte(sigBase))

	rInt := new(big.Int).SetBytes(rawSig[:32])
	sInt := new(big.Int).SetBytes(rawSig[32:])
	if !ecdsa.Verify(pub, baseHash[:], rInt, sInt) {
		t.Fatalf("ECDSA P-256 verification failed for signature base:\n%s", sigBase)
	}
}

func TestMAPKeyPairAndRFC9421Signing(t *testing.T) {
	stateDir := t.TempDir()

	privKey, spkiB64, err := EnsureMAPP256KeyPair(stateDir)
	if err != nil {
		t.Fatalf("EnsureMAPP256KeyPair: %v", err)
	}
	keyPath := filepath.Join(stateDir, "device_p256.pem")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 key permissions, got %o", info.Mode().Perm())
	}
	spkiBytes, err := base64.RawURLEncoding.DecodeString(spkiB64)
	if err != nil || len(spkiBytes) != 91 {
		t.Fatalf("unexpected SPKI DER length=%d err=%v", len(spkiBytes), err)
	}

	// Reloading returns the exact same public key.
	_, spkiB64Reload, err := EnsureMAPP256KeyPair(stateDir)
	if err != nil || spkiB64Reload != spkiB64 {
		t.Fatalf("reload mismatch: %v %q vs %q", err, spkiB64Reload, spkiB64)
	}

	// Verify PKCS#8 PEM loading also works.
	pkcs8Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(pkcs8Key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8Path := filepath.Join(t.TempDir(), "pkcs8.pem")
	if err := os.WriteFile(pkcs8Path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadedPKCS8, err := LoadMAPP256PrivateKey(pkcs8Path); err != nil || !loadedPKCS8.PublicKey.Equal(&pkcs8Key.PublicKey) {
		t.Fatalf("LoadMAPP256PrivateKey PKCS8 failed: %v", err)
	}

	now := time.Unix(1770000000, 0)

	// Clock skew below 2026-01-01 must fail.
	badReq, _ := http.NewRequest(http.MethodGet, "https://api.modelbest.cn/v1/models", nil)
	if err := SignMAPRequest(badReq, nil, "sk-map", privKey, time.Unix(1700000000, 0)); err == nil {
		t.Fatal("expected error for pre-2026 device clock")
	}

	// POST with body and Content-Digest.
	postBody := []byte(`{"ticket":"mbp2_test"}`)
	postReq, _ := http.NewRequest(http.MethodPost, "https://platform.modelbest.cn/api/device-bindings/maixcam/claim", nil)
	if err := SignMAPRequest(postReq, postBody, "", privKey, now); err != nil {
		t.Fatalf("SignMAPRequest POST: %v", err)
	}
	verifyMAPRequestSignature(t, postReq, postBody, &privKey.PublicKey)

	// GET with query string (@query = ?foo=bar&n=1) and Authorization.
	getReq, _ := http.NewRequest(http.MethodGet, "https://api.modelbest.cn/v1/models?foo=bar&n=1", nil)
	if err := SignMAPRequest(getReq, nil, "sk-device-key-123", privKey, now); err != nil {
		t.Fatalf("SignMAPRequest GET: %v", err)
	}
	if !strings.Contains(getReq.Header.Get("Signature-Input"), `"@method" "@authority" "@path" "@query" "authorization"`) {
		t.Fatalf("unexpected GET Signature-Input: %s", getReq.Header.Get("Signature-Input"))
	}
	verifyMAPRequestSignature(t, getReq, nil, &privKey.PublicKey)
}

func TestMAPErrorClassificationAndInspectProvider(t *testing.T) {
	if msg := ClassifyMAPError(401, []byte(`{"error":{"type":"device_binding_revoked"}}`)); !strings.Contains(msg, "device_binding_revoked") {
		t.Fatalf("unexpected revoked msg: %q", msg)
	}
	if msg := ClassifyMAPError(401, []byte(`{"error":{"type":"invalid_device_proof"}}`)); !strings.Contains(msg, "invalid_device_proof") {
		t.Fatalf("unexpected proof msg: %q", msg)
	}
	if msg := ClassifyMAPError(402, []byte(`{"error":{"type":"insufficient_quota"}}`)); !strings.Contains(msg, "insufficient_quota") {
		t.Fatalf("unexpected quota msg: %q", msg)
	}

	stateDir := t.TempDir()
	_, stUnbound := InspectProvider(config.LLMConfig{
		Provider:    "openbmb",
		AuthMode:    "map_device",
		MapStateDir: stateDir,
	})
	if stUnbound.Ready {
		t.Fatalf("expected unbound openbmb to be not ready, got %+v", stUnbound)
	}

	if _, _, err := EnsureMAPP256KeyPair(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := SaveMAPBindingRecord(stateDir, MAPBindingRecord{
		V: 1,
		Binding: &MAPBindingState{
			State:     "bound",
			BindingID: "11111111-1111-4111-8111-111111111111",
			APIKey:    "sk-map-device-secret-9999",
			BaseURL:   "https://api.modelbest.cn",
		},
	}); err != nil {
		t.Fatal(err)
	}

	_, stBound := InspectProvider(config.LLMConfig{
		Provider:    "openbmb",
		AuthMode:    "map_device",
		MapStateDir: stateDir,
	})
	if !stBound.Ready || !stBound.HasAPIKey || strings.Contains(stBound.APIKeyHint, "secret") {
		t.Fatalf("expected bound openbmb ready with redacted hint, got %+v", stBound)
	}
}

func TestOpenAIClientMAPSignedVisionToolsAndNoRedirect(t *testing.T) {
	stateDir := t.TempDir()
	privKey, _, err := EnsureMAPP256KeyPair(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	// Verify 3xx redirects are never followed and Authorization/Signature never leak.
	leakedToTarget := false
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Signature") != "" {
			leakedToTarget = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
	}))
	defer redirector.Close()

	if err := SaveMAPBindingRecord(stateDir, MAPBindingRecord{
		V: 1,
		Binding: &MAPBindingState{
			State:     "bound",
			BindingID: "22222222-2222-4222-8222-222222222222",
			APIKey:    "sk-map-live-secret-4321",
			BaseURL:   redirector.URL,
		},
	}); err != nil {
		t.Fatal(err)
	}

	redirClient := NewOpenAIClient(config.LLMConfig{
		Provider:       "openbmb",
		AuthMode:       "map_device",
		BaseURL:        redirector.URL,
		MapStateDir:    stateDir,
		TimeoutSeconds: 5,
	})
	if _, err := redirClient.StreamChat(t.Context(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, nil); err == nil {
		t.Fatal("expected error on 302 redirect")
	}
	if leakedToTarget {
		t.Fatal("redirect leaked Authorization or Signature header")
	}

	// Mock MAP chat completions endpoint verifying ECDSA signature, vision payload, and tool calls.
	var captured map[string]any
	mapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if r.Header.Get("Authorization") != "Bearer sk-map-live-secret-4321" {
			t.Fatalf("missing resolved Authorization header: %q", r.Header.Get("Authorization"))
		}
		verifyMAPRequestSignature(t, r, body, &privKey.PublicKey)

		if err := json.Unmarshal(body, &captured); err != nil {
			t.Fatal(err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"看到一只猫。"}}]}`, )
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_map_1","type":"function","function":{"name":"hardware_info","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer mapSrv.Close()

	if err := SaveMAPBindingRecord(stateDir, MAPBindingRecord{
		V: 1,
		Binding: &MAPBindingState{
			State:     "bound",
			BindingID: "22222222-2222-4222-8222-222222222222",
			APIKey:    "sk-map-live-secret-4321",
			BaseURL:   mapSrv.URL,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Pass empty BaseURL & APIKey so OpenAIClient resolves both from binding.json.
	client := NewOpenAIClient(config.LLMConfig{
		Provider:       "openbmb",
		AuthMode:       "map_device",
		Model:          "MiniCPM-V-4.7-1B",
		MapStateDir:    stateDir,
		TimeoutSeconds: 5,
	})

	resp, err := client.StreamChat(t.Context(), ChatRequest{
		Messages: []ChatMessage{
			{Role: "user", Content: "图里有什么？", ImageB64: "/9j/4AAQ"},
		},
		Tools: []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "hardware_info"}}},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat MAP: %v", err)
	}
	if resp.Content != "看到一只猫。" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "hardware_info" {
		t.Fatalf("unexpected MAP StreamChat response: %+v", resp)
	}
	msgs, ok := captured["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("unexpected captured messages: %+v", captured["messages"])
	}
	parts, ok := msgs[0].(map[string]any)["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected vision content parts, got %+v", msgs[0])
	}
}
