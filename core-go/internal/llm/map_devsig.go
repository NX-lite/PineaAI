package llm

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pinea-core/internal/config"
)

const (
	MAPSignatureAlg      = "ecdsa-p256-sha256"
	MAPSignatureLabel    = "maix"
	MinValidMAPClockUnix = int64(1767225600) // 2026-01-01T00:00:00Z
	spkiP256Length       = 91
)

var spkiP256Prefix, _ = hex.DecodeString("3059301306072a8648ce3d020106082a8648ce3d030107034200")

// MAPBindingState represents the binding payload persisted inside <stateDir>/binding.json.
type MAPBindingState struct {
	State     string `json:"state"`
	BindingID string `json:"binding_id"`
	APIKey    string `json:"api_key"`
	BaseURL   string `json:"base_url"`
	Account   string `json:"account,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// MAPBindingPending stores an in-flight device claim for crash/power-cut recovery.
type MAPBindingPending struct {
	ClaimID   string `json:"claim_id"`
	RequestID string `json:"request_id"`
}

// MAPBindingRecord matches the on-disk v1 schema of <stateDir>/binding.json.
type MAPBindingRecord struct {
	V       int                `json:"v"`
	Binding *MAPBindingState   `json:"binding"`
	Pending *MAPBindingPending `json:"pending"`
}

// LoadMAPP256PrivateKey parses a PEM-encoded ECDSA P-256 private key in PKCS#8 or SEC1 format.
func LoadMAPP256PrivateKey(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read MAP device key %s: %w", path, err)
	}
	rest := raw
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		switch block.Type {
		case "EC PRIVATE KEY":
			key, err := x509.ParseECPrivateKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parse SEC1 EC private key: %w", err)
			}
			if key.Curve != elliptic.P256() {
				return nil, fmt.Errorf("device key curve must be P-256")
			}
			return key, nil
		case "PRIVATE KEY":
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parse PKCS#8 private key: %w", err)
			}
			key, ok := parsed.(*ecdsa.PrivateKey)
			if !ok || key.Curve != elliptic.P256() {
				return nil, fmt.Errorf("PKCS#8 private key must be ECDSA P-256")
			}
			return key, nil
		}
	}
	return nil, fmt.Errorf("no ECDSA P-256 private key block found in %s", path)
}

// EnsureMAPP256KeyPair loads or creates <stateDir>/device_p256.pem (mode 0600) and returns the key
// along with the base64url-encoded (unpadded) SubjectPublicKeyInfo DER public key for claim calls.
func EnsureMAPP256KeyPair(stateDir string) (*ecdsa.PrivateKey, string, error) {
	dir := config.EffectiveMapStateDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("create MAP state dir %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)

	keyPath := filepath.Join(dir, "device_p256.pem")
	var privKey *ecdsa.PrivateKey
	if _, err := os.Stat(keyPath); err == nil {
		privKey, err = LoadMAPP256PrivateKey(keyPath)
		if err != nil {
			return nil, "", err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		privKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, "", fmt.Errorf("generate P-256 key: %w", err)
		}
		sec1, err := x509.MarshalECPrivateKey(privKey)
		if err != nil {
			return nil, "", fmt.Errorf("marshal P-256 key: %w", err)
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1})
		if err := writeMAPFileAtomic(keyPath, pemBytes, 0o600); err != nil {
			return nil, "", err
		}
	} else {
		return nil, "", fmt.Errorf("stat MAP device key %s: %w", keyPath, err)
	}

	spkiDER, err := x509.MarshalPKIXPublicKey(&privKey.PublicKey)
	if err != nil {
		return nil, "", fmt.Errorf("marshal P-256 public key: %w", err)
	}
	if len(spkiDER) != spkiP256Length || !bytes.HasPrefix(spkiDER, spkiP256Prefix) {
		return nil, "", fmt.Errorf("unexpected P-256 SPKI encoding")
	}
	return privKey, base64.RawURLEncoding.EncodeToString(spkiDER), nil
}

// LoadMAPBindingRecord reads and parses <stateDir>/binding.json.
func LoadMAPBindingRecord(stateDir string) (*MAPBindingRecord, error) {
	dir := config.EffectiveMapStateDir(stateDir)
	path := filepath.Join(dir, "binding.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec MAPBindingRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if rec.Binding == nil && rec.V == 0 {
		var flat MAPBindingState
		if err := json.Unmarshal(raw, &flat); err == nil && (flat.State != "" || flat.APIKey != "" || flat.BindingID != "") {
			rec.V = 1
			rec.Binding = &flat
		}
	}
	return &rec, nil
}

// LoadMAPBinding parses <stateDir>/binding.json and returns its binding state, if present.
func LoadMAPBinding(stateDir string) (*MAPBindingState, error) {
	rec, err := LoadMAPBindingRecord(stateDir)
	if err != nil {
		return nil, err
	}
	return rec.Binding, nil
}

// SaveMAPBindingRecord atomically writes <stateDir>/binding.json with 0600 permissions.
func SaveMAPBindingRecord(stateDir string, rec MAPBindingRecord) error {
	dir := config.EffectiveMapStateDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create MAP state dir %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)
	if rec.V == 0 {
		rec.V = 1
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal binding.json: %w", err)
	}
	data = append(data, '\n')
	return writeMAPFileAtomic(filepath.Join(dir, "binding.json"), data, 0o600)
}

func writeMAPFileAtomic(target string, data []byte, perm os.FileMode) error {
	tmp := target + fmt.Sprintf(".%d.tmp", os.Getpid())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create temp file %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write temp file %s: %w", tmp, err)
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod temp file %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close temp file %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", target, err)
	}
	return nil
}

type mapSigComponent struct {
	name  string
	value string
}

// SignMAPRequest signs an outgoing HTTP request using RFC 9421 ecdsa-p256-sha256 (label `maix`).
func SignMAPRequest(req *http.Request, bodyBytes []byte, apiKey string, privKey *ecdsa.PrivateKey, now time.Time) error {
	if req == nil || req.URL == nil {
		return fmt.Errorf("request and URL are required")
	}
	if privKey == nil || privKey.Curve != elliptic.P256() {
		return fmt.Errorf("ECDSA P-256 private key is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	created := now.Unix()
	if created < MinValidMAPClockUnix {
		return fmt.Errorf("device clock is invalid (unix=%d < %d)", created, MinValidMAPClockUnix)
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method != http.MethodGet && method != http.MethodPost {
		return fmt.Errorf("only GET and POST requests are signed, got %q", req.Method)
	}
	if req.URL.Host == "" {
		return fmt.Errorf("request URL host is required")
	}
	if req.URL.Fragment != "" || req.URL.User != nil {
		return fmt.Errorf("signed URL must not contain fragment or credentials")
	}

	authority := req.Host
	if authority == "" {
		authority = req.URL.Host
	}
	authority = strings.ToLower(authority)

	path := req.URL.EscapedPath()
	query := "?"
	if req.URL.RawQuery != "" {
		query = "?" + req.URL.RawQuery
	}

	components := []mapSigComponent{
		{name: "@method", value: method},
		{name: "@authority", value: authority},
		{name: "@path", value: path},
		{name: "@query", value: query},
	}

	if apiKey != "" {
		authVal := "Bearer " + apiKey
		req.Header.Set("Authorization", authVal)
		components = append(components, mapSigComponent{name: "authorization", value: authVal})
	}

	if method == http.MethodGet {
		if len(bodyBytes) > 0 {
			return fmt.Errorf("GET request must not carry a body")
		}
	} else {
		contentType := req.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json"
			req.Header.Set("Content-Type", contentType)
		}
		sum := sha256.Sum256(bodyBytes)
		digestHeader := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
		req.Header.Set("Content-Digest", digestHeader)
		components = append(components,
			mapSigComponent{name: "content-type", value: contentType},
			mapSigComponent{name: "content-digest", value: digestHeader},
		)
	}

	var nonceBytes [16]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return fmt.Errorf("generate signature nonce: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes[:])

	quotedFields := make([]string, len(components))
	lines := make([]string, 0, len(components)+1)
	for i, comp := range components {
		quotedFields[i] = `"` + comp.name + `"`
		lines = append(lines, fmt.Sprintf(`"%s": %s`, comp.name, comp.value))
	}

	params := fmt.Sprintf(`(%s);created=%d;nonce="%s";alg="%s"`,
		strings.Join(quotedFields, " "), created, nonce, MAPSignatureAlg)
	lines = append(lines, fmt.Sprintf(`"@signature-params": %s`, params))
	sigBase := strings.Join(lines, "\n")

	baseHash := sha256.Sum256([]byte(sigBase))
	r, s, err := ecdsa.Sign(rand.Reader, privKey, baseHash[:])
	if err != nil {
		return fmt.Errorf("sign request base: %w", err)
	}
	var rawSig [64]byte
	r.FillBytes(rawSig[:32])
	s.FillBytes(rawSig[32:])

	req.Header.Set("Signature-Input", MAPSignatureLabel+"="+params)
	req.Header.Set("Signature", MAPSignatureLabel+"=:"+base64.StdEncoding.EncodeToString(rawSig[:])+":")
	return nil
}

// ClassifyMAPError maps MAP HTTP status codes and JSON error types to actionable error strings.
func ClassifyMAPError(statusCode int, body []byte) string {
	var doc struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	errType := ""
	detail := ""
	if len(body) > 0 && json.Unmarshal(body, &doc) == nil {
		errType = strings.ToLower(strings.TrimSpace(doc.Error.Type))
		detail = strings.TrimSpace(doc.Error.Message)
		if detail == "" {
			detail = strings.TrimSpace(doc.Error.Code)
		}
		if detail == "" {
			detail = errType
		}
	}

	switch errType {
	case "device_binding_revoked":
		return "device_binding_revoked: 设备绑定已被解除，请重新扫码绑定"
	case "invalid_device_proof":
		return "invalid_device_proof: 设备签名校验失败，请检查设备时钟是否正确"
	case "device_binding_not_allowed":
		return "device_binding_not_allowed: 当前绑定的 MAP 账号没有 MaixCAM 使用权限"
	case "account_disabled":
		return "account_disabled: MAP 账号已被禁用"
	case "insufficient_quota":
		return "insufficient_quota: MAP 账户额度不足，请充值或领取积分"
	}

	switch {
	case statusCode == http.StatusPaymentRequired:
		return "insufficient_quota: MAP 账户额度不足，请充值或领取积分"
	case statusCode == http.StatusTooManyRequests:
		return "rate_limited: 请求过于频繁，请稍后再试"
	case statusCode >= 500:
		return fmt.Sprintf("map_unavailable: MAP 服务暂时不可用 (HTTP %d)", statusCode)
	case statusCode == http.StatusForbidden:
		return "forbidden: MAP 账号已被禁用或无权限"
	case statusCode == http.StatusUnauthorized:
		return "unauthorized: MAP 拒绝了当前凭据或签名 (401)"
	case statusCode == http.StatusBadRequest && detail != "":
		return "bad_request: " + detail
	}

	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" {
		return trimmed
	}
	return fmt.Sprintf("HTTP %d", statusCode)
}
