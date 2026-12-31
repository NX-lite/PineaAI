package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const maxImportFileBytes = 256 * 1024

// ImportLocalAccounts scans standard local CLI/editor config files under homeDir
// using bounded read-only reads (<= 256 KiB per file).
func ImportLocalAccounts(homeDir string) ([]AccountProfile, []string, error) {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		resolved, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, fmt.Errorf("resolve home directory: %w", err)
		}
		home = resolved
	}

	var out []AccountProfile
	var warnings []string

	appendResult := func(acc *AccountProfile, warn string) {
		if warn != "" {
			warnings = append(warnings, warn)
		}
		if acc != nil {
			out = append(out, *acc)
		}
	}

	if accs, warn := importModelBestDevice(home, strings.TrimSpace(homeDir) == ""); len(accs) > 0 || warn != "" {
		if warn != "" {
			warnings = append(warnings, warn)
		}
		out = append(out, accs...)
	}
	if acc, warn := importCodex(home); acc != nil || warn != "" {
		appendResult(acc, warn)
	}
	if accs, warn := importOpenCode(home); len(accs) > 0 || warn != "" {
		if warn != "" {
			warnings = append(warnings, warn)
		}
		out = append(out, accs...)
	}
	if acc, warn := importClaude(home); acc != nil || warn != "" {
		appendResult(acc, warn)
	}
	if acc, warn := importAntigravity(home); acc != nil || warn != "" {
		appendResult(acc, warn)
	}
	if acc, warn := importWorkBuddy(home); acc != nil || warn != "" {
		appendResult(acc, warn)
	}
	if acc, warn := importCodeBuddy(home); acc != nil || warn != "" {
		appendResult(acc, warn)
	}
	if acc, warn := importZCode(home); acc != nil || warn != "" {
		appendResult(acc, warn)
	}
	if accs, warn := importHermes(home); len(accs) > 0 || warn != "" {
		if warn != "" {
			warnings = append(warnings, warn)
		}
		out = append(out, accs...)
	}

	return out, warnings, nil
}

func readBoundedFile(path string) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxImportFileBytes+1))
	if err != nil {
		return nil, true, err
	}
	if len(data) > maxImportFileBytes {
		return nil, true, fmt.Errorf("file %s exceeds %d byte import limit", path, maxImportFileBytes)
	}
	return data, true, nil
}

func importModelBestDevice(home string, allowDefaultFallback bool) ([]AccountProfile, string) {
	var stateDirs []string
	if envDir := strings.TrimSpace(os.Getenv("MAP_STATE_DIR")); envDir != "" {
		stateDirs = append(stateDirs, envDir)
	} else {
		stateDirs = append(stateDirs, filepath.Join(home, ".config", "modelbest"))
		if allowDefaultFallback && filepath.Clean(filepath.Join(home, ".config", "modelbest")) != DefaultMapStateDir {
			stateDirs = append(stateDirs, DefaultMapStateDir)
		}
	}

	var out []AccountProfile
	var warns []string

	for _, dir := range stateDirs {
		bindPath := filepath.Join(dir, "binding.json")
		keyPath := filepath.Join(dir, "device_p256.pem")

		bindBytes, bindExists, bindErr := readBoundedFile(bindPath)
		keyBytes, keyExists, keyErr := readBoundedFile(keyPath)
		if !bindExists && !keyExists {
			continue
		}
		if bindErr != nil {
			warns = append(warns, bindErr.Error())
		}
		if keyErr != nil {
			warns = append(warns, keyErr.Error())
		}
		if !bindExists || !keyExists || len(bindBytes) == 0 || len(bytes.TrimSpace(keyBytes)) == 0 {
			break
		}

		var doc struct {
			Binding *struct {
				State   string `json:"state"`
				APIKey  string `json:"api_key"`
				BaseURL string `json:"base_url"`
				Account string `json:"account"`
			} `json:"binding"`
		}
		if err := json.Unmarshal(bindBytes, &doc); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", bindPath, err))
			break
		}
		if doc.Binding == nil || strings.TrimSpace(doc.Binding.State) != "bound" || strings.TrimSpace(doc.Binding.APIKey) == "" {
			break
		}

		name := "OpenBMB MAP (设备绑定)"
		if acct := strings.TrimSpace(doc.Binding.Account); acct != "" {
			name = fmt.Sprintf("OpenBMB MAP (%s)", acct)
		}
		acc := AccountProfile{
			ID:          "import_openbmb_device",
			Name:        name,
			Provider:    "openbmb",
			Protocol:    "openai_chat",
			AuthMode:    "map_device",
			BaseURL:     NormalizeMAPBaseURL(doc.Binding.BaseURL),
			APIKey:      strings.TrimSpace(doc.Binding.APIKey),
			Model:       "MiniCPM-V-4.7-1B",
			MapStateDir: dir,
			LoggedIn:    true,
			Source:      "local_import",
			UpdatedAt:   time.Now().UTC(),
		}
		out = append(out, acc)
		break
	}

	if envKey := strings.TrimSpace(os.Getenv("MODELBEST_API_KEY")); envKey != "" {
		acc := AccountProfile{
			ID:        "import_openbmb_key",
			Name:      "OpenBMB MAP (环境变量)",
			Provider:  "openbmb",
			Protocol:  "openai_chat",
			AuthMode:  "api_key",
			BaseURL:   "https://api.modelbest.cn/v1",
			APIKey:    envKey,
			Model:     "MiniCPM-V-4.7-1B",
			LoggedIn:  true,
			Source:    "local_import",
			UpdatedAt: time.Now().UTC(),
		}
		out = append(out, acc)
	}

	return out, strings.Join(warns, "; ")
}

func importCodex(home string) (*AccountProfile, string) {
	cfgPath := filepath.Join(home, ".codex", "config.toml")
	authPath := filepath.Join(home, ".codex", "auth.json")

	cfgBytes, cfgExists, cfgErr := readBoundedFile(cfgPath)
	authBytes, authExists, authErr := readBoundedFile(authPath)
	if !cfgExists && !authExists {
		return nil, ""
	}
	var warns []string
	if cfgErr != nil {
		warns = append(warns, cfgErr.Error())
		cfgBytes = nil
	}
	if authErr != nil {
		warns = append(warns, authErr.Error())
		authBytes = nil
	}

	acc := AccountProfile{
		ID:        "import_codex",
		Name:      "Codex (本机导入)",
		Provider:  "codex",
		Protocol:  "openai_responses",
		Source:    "local_import",
		UpdatedAt: time.Now().UTC(),
	}

	if len(cfgBytes) > 0 {
		parsed := parseSimpleTOML(cfgBytes)
		if m := parsed.top["model"]; m != "" {
			acc.Model = m
		}
		mp := parsed.top["model_provider"]
		if mp != "" {
			if sec, ok := parsed.sections["model_providers."+mp]; ok {
				if bu := firstNonEmpty(sec["base_url"], sec["openai_base_url"]); bu != "" {
					acc.BaseURL = bu
				}
				if wa := strings.ToLower(sec["wire_api"]); wa == "chat" || wa == "openai_chat" {
					acc.Protocol = "openai_chat"
				} else if wa == "responses" {
					acc.Protocol = "openai_responses"
				}
			}
		}
		if acc.BaseURL == "" {
			if bu := firstNonEmpty(parsed.top["base_url"], parsed.top["openai_base_url"]); bu != "" {
				acc.BaseURL = bu
			}
		}
	}

	if len(authBytes) > 0 {
		var authDoc struct {
			APIKey   string `json:"OPENAI_API_KEY"`
			AuthMode string `json:"auth_mode"`
			Tokens   *struct {
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
				IDToken      string `json:"id_token"`
			} `json:"tokens"`
		}
		if err := json.Unmarshal(authBytes, &authDoc); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", authPath, err))
		} else {
			if strings.TrimSpace(authDoc.APIKey) != "" {
				acc.APIKey = strings.TrimSpace(authDoc.APIKey)
				acc.AuthMode = "api_key"
				acc.LoggedIn = true
			} else if authDoc.Tokens != nil && (authDoc.Tokens.AccessToken != "" || authDoc.Tokens.RefreshToken != "" || authDoc.Tokens.IDToken != "") {
				acc.AuthMode = "codex_device"
				acc.Protocol = "cli"
				acc.CodexHome = filepath.Join(home, ".codex")
				acc.LoggedIn = true
				if acc.Model == "" {
					acc.Model = "codex-plan"
				}
			}
		}
	}

	if !acc.LoggedIn && acc.BaseURL == "" && acc.Model == "" {
		return nil, strings.Join(warns, "; ")
	}
	norm := acc.ToLLMConfig("")
	acc.Protocol = norm.Protocol
	acc.AuthMode = norm.AuthMode
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	return &acc, strings.Join(warns, "; ")
}

type simpleTOML struct {
	top      map[string]string
	sections map[string]map[string]string
}

func parseSimpleTOML(raw []byte) simpleTOML {
	res := simpleTOML{
		top:      make(map[string]string),
		sections: make(map[string]map[string]string),
	}
	curSection := ""
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(stripTOMLComment(scanner.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			sec = strings.Trim(sec, `"'`)
			curSection = sec
			if _, ok := res.sections[curSection]; !ok {
				res.sections[curSection] = make(map[string]string)
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.Trim(strings.TrimSpace(k), `"'`)
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if curSection == "" {
			res.top[key] = val
		} else {
			res.sections[curSection][key] = val
		}
	}
	return res
}

func stripTOMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '#' && !inSingle && !inDouble {
			return line[:i]
		}
	}
	return line
}

func importOpenCode(home string) ([]AccountProfile, string) {
	cfgPath := filepath.Join(home, ".config", "opencode", "opencode.json")
	authPath := filepath.Join(home, ".local", "share", "opencode", "auth.json")

	cfgBytes, cfgExists, cfgErr := readBoundedFile(cfgPath)
	authBytes, authExists, authErr := readBoundedFile(authPath)
	if !cfgExists && !authExists {
		return nil, ""
	}
	var warns []string
	if cfgErr != nil {
		warns = append(warns, cfgErr.Error())
		cfgBytes = nil
	}
	if authErr != nil {
		warns = append(warns, authErr.Error())
		authBytes = nil
	}

	var doc openCodeDoc
	if len(cfgBytes) > 0 {
		if err := json.Unmarshal(cfgBytes, &doc); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", cfgPath, err))
		}
	}

	authKeys := make(map[string]string)
	if len(authBytes) > 0 {
		var rawAuth map[string]struct {
			Type   string `json:"type"`
			Key    string `json:"key"`
			APIKey string `json:"api_key"`
			Access string `json:"access"`
			Token  string `json:"token"`
		}
		if err := json.Unmarshal(authBytes, &rawAuth); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", authPath, err))
		} else {
			for k, v := range rawAuth {
				secret := firstNonEmpty(v.Key, v.APIKey, v.Access, v.Token)
				if secret != "" {
					authKeys[k] = secret
				}
			}
		}
	}

	var modelProv, modelID string
	if doc.Model != "" {
		if p, m, ok := strings.Cut(doc.Model, "/"); ok {
			modelProv = p
			modelID = m
		} else {
			modelID = doc.Model
		}
	}

	seen := make(map[string]bool)
	var names []string
	for k := range doc.Provider {
		if !seen[k] {
			seen[k] = true
			names = append(names, k)
		}
	}
	for k := range authKeys {
		if !seen[k] {
			seen[k] = true
			names = append(names, k)
		}
	}
	sort.Strings(names)

	var out []AccountProfile
	for _, name := range names {
		p := doc.Provider[name]
		base := firstNonEmpty(p.Options.BaseURL, p.BaseURL)
		key := firstNonEmpty(p.Options.APIKey, p.APIKey, authKeys[name])
		if base == "" && key == "" {
			continue
		}
		proto := "openai_chat"
		if strings.Contains(strings.ToLower(p.NPM), "anthropic") {
			proto = "anthropic"
		} else if strings.Contains(strings.ToLower(p.NPM), "google") {
			proto = "gemini_native"
		}
		if base == "" && (name == "opencode" || name == "opencode-go") {
			base = "https://opencode.ai/zen/go/v1"
		} else if base == "" && name == "zen" {
			base = "https://opencode.ai/zen/v1"
		}
		accModel := ""
		if name == modelProv && modelID != "" {
			accModel = modelID
		}
		acc := AccountProfile{
			ID:        SanitizeAccountID("import_opencode_" + name),
			Name:      fmt.Sprintf("OpenCode %s (本机导入)", name),
			Provider:  "opencode",
			Protocol:  proto,
			AuthMode:  "api_key",
			BaseURL:   base,
			APIKey:    key,
			Model:     accModel,
			LoggedIn:  key != "",
			Source:    "local_import",
			UpdatedAt: time.Now().UTC(),
		}
		norm := acc.ToLLMConfig("")
		acc.BaseURL = norm.BaseURL
		acc.Model = norm.Model
		out = append(out, acc)
	}
	return out, strings.Join(warns, "; ")
}

func importClaude(home string) (*AccountProfile, string) {
	path := filepath.Join(home, ".claude", "settings.json")
	raw, exists, err := readBoundedFile(path)
	if !exists {
		return nil, ""
	}
	if err != nil {
		return nil, err.Error()
	}

	var doc struct {
		Model string            `json:"model"`
		Env   map[string]string `json:"env"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Sprintf("parse %s: %v", path, err)
	}

	env := doc.Env
	baseURL := strings.TrimSpace(env["ANTHROPIC_BASE_URL"])
	authToken := strings.TrimSpace(env["ANTHROPIC_AUTH_TOKEN"])
	apiKey := strings.TrimSpace(env["ANTHROPIC_API_KEY"])
	model := firstNonEmpty(env["ANTHROPIC_MODEL"], doc.Model)

	aliases := make(map[string]string)
	if v := strings.TrimSpace(env["ANTHROPIC_DEFAULT_SONNET_MODEL"]); v != "" {
		aliases["sonnet"] = v
	}
	if v := strings.TrimSpace(env["ANTHROPIC_DEFAULT_OPUS_MODEL"]); v != "" {
		aliases["opus"] = v
	}
	if v := strings.TrimSpace(env["ANTHROPIC_DEFAULT_HAIKU_MODEL"]); v != "" {
		aliases["haiku"] = v
	}
	if v := strings.TrimSpace(env["ANTHROPIC_SMALL_FAST_MODEL"]); v != "" && aliases["haiku"] == "" {
		aliases["haiku"] = v
	}

	secret := apiKey
	authMode := "api_key"
	if secret == "" && authToken != "" {
		secret = authToken
		authMode = "bearer"
	}

	if baseURL == "" && secret == "" && model == "" && len(aliases) == 0 {
		return nil, ""
	}

	acc := AccountProfile{
		ID:           "import_claude_code",
		Name:         "Claude Code (本机导入)",
		Provider:     "claude_code",
		Protocol:     "anthropic",
		AuthMode:     authMode,
		BaseURL:      baseURL,
		APIKey:       secret,
		Model:        model,
		ModelAliases: aliases,
		LoggedIn:     secret != "",
		Source:       "local_import",
		UpdatedAt:    time.Now().UTC(),
	}
	norm := acc.ToLLMConfig("")
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	return &acc, ""
}

func importAntigravity(home string) (*AccountProfile, string) {
	path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	raw, exists, err := readBoundedFile(path)
	if !exists {
		return nil, ""
	}
	if err != nil {
		return nil, err.Error()
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Sprintf("parse %s: %v", path, err)
	}

	key := firstNonEmpty(
		mapString(doc, "apiKey"),
		mapString(doc, "api_key"),
		mapString(doc, "gemini_api_key"),
	)
	baseURL := firstNonEmpty(mapString(doc, "baseUrl"), mapString(doc, "base_url"))
	model := mapString(doc, "model")
	authType := strings.ToLower(firstNonEmpty(mapString(doc, "authType"), mapString(doc, "auth_mode"), mapString(doc, "selectedAuthType")))

	proto := "gemini_native"
	authMode := "api_key"
	loggedIn := key != ""
	if strings.Contains(authType, "oauth") || strings.Contains(authType, "agy") || strings.Contains(authType, "login") {
		proto = "cli"
		authMode = "agy_code"
		if doc["oauth"] != nil || doc["credentials"] != nil {
			loggedIn = true
		}
	}

	if !loggedIn && baseURL == "" && model == "" {
		return nil, ""
	}

	acc := AccountProfile{
		ID:        "import_antigravity",
		Name:      "Antigravity (本机导入)",
		Provider:  "antigravity",
		Protocol:  proto,
		AuthMode:  authMode,
		BaseURL:   baseURL,
		APIKey:    key,
		Model:     model,
		LoggedIn:  loggedIn,
		Source:    "local_import",
		UpdatedAt: time.Now().UTC(),
	}
	norm := acc.ToLLMConfig("")
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	return &acc, ""
}

func importWorkBuddy(home string) (*AccountProfile, string) {
	path := filepath.Join(home, ".workbuddy", "models.json")
	return importBuddyModelsFile(path, "import_workbuddy", "WorkBuddy (本机导入)", "workbuddy")
}

func importCodeBuddy(home string) (*AccountProfile, string) {
	modelsPath := filepath.Join(home, ".codebuddy", "models.json")
	settingsPath := filepath.Join(home, ".codebuddy", "settings.json")

	acc, warn := importBuddyModelsFile(modelsPath, "import_codebuddy", "CodeBuddy (本机导入)", "codebuddy")
	raw, exists, err := readBoundedFile(settingsPath)
	if !exists {
		return acc, warn
	}
	if err != nil {
		if warn != "" {
			return acc, warn + "; " + err.Error()
		}
		return acc, err.Error()
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		msg := fmt.Sprintf("parse %s: %v", settingsPath, err)
		if warn != "" {
			return acc, warn + "; " + msg
		}
		return acc, msg
	}

	if acc == nil {
		acc = &AccountProfile{
			ID:        "import_codebuddy",
			Name:      "CodeBuddy (本机导入)",
			Provider:  "codebuddy",
			Protocol:  "openai_chat",
			AuthMode:  "api_key",
			Source:    "local_import",
			UpdatedAt: time.Now().UTC(),
		}
	}
	if envMap, ok := doc["env"].(map[string]any); ok {
		if acc.APIKey == "" {
			acc.APIKey = firstNonEmpty(mapString(envMap, "CODEBUDDY_API_KEY"), mapString(envMap, "API_KEY"))
		}
		if acc.BaseURL == "" {
			acc.BaseURL = firstNonEmpty(mapString(envMap, "CODEBUDDY_BASE_URL"), mapString(envMap, "BASE_URL"))
		}
	}
	if acc.APIKey == "" {
		acc.APIKey = firstNonEmpty(mapString(doc, "apiKey"), mapString(doc, "api_key"))
	}
	if acc.BaseURL == "" {
		acc.BaseURL = firstNonEmpty(mapString(doc, "baseUrl"), mapString(doc, "base_url"))
	}
	if acc.Model == "" {
		acc.Model = mapString(doc, "model")
	}
	if acc.APIKey != "" {
		acc.LoggedIn = true
	}
	if !acc.LoggedIn && acc.BaseURL == "" && acc.Model == "" {
		return nil, warn
	}
	norm := acc.ToLLMConfig("")
	acc.Protocol = norm.Protocol
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	return acc, warn
}

func importBuddyModelsFile(path, id, name, provider string) (*AccountProfile, string) {
	raw, exists, err := readBoundedFile(path)
	if !exists {
		return nil, ""
	}
	if err != nil {
		return nil, err.Error()
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Sprintf("parse %s: %v", path, err)
	}

	var baseURL, apiKey, model, proto string
	extractEntry := func(m map[string]any) {
		if baseURL == "" {
			baseURL = firstNonEmpty(mapString(m, "baseUrl"), mapString(m, "base_url"), mapString(m, "url"))
		}
		if apiKey == "" {
			apiKey = firstNonEmpty(mapString(m, "apiKey"), mapString(m, "api_key"), mapString(m, "token"))
		}
		if model == "" {
			model = firstNonEmpty(mapString(m, "model"), mapString(m, "id"), mapString(m, "name"))
		}
		if proto == "" {
			p := strings.ToLower(firstNonEmpty(mapString(m, "protocol"), mapString(m, "api")))
			if strings.Contains(p, "anthropic") {
				proto = "anthropic"
			} else if p != "" {
				proto = "openai_chat"
			}
		}
	}

	extractEntry(doc)
	if arr, ok := doc["models"].([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				extractEntry(m)
			}
		}
	}
	if provMap, ok := doc["providers"].(map[string]any); ok {
		var keys []string
		for k := range provMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if m, ok := provMap[k].(map[string]any); ok {
				extractEntry(m)
			}
		}
	}

	if baseURL == "" && apiKey == "" && model == "" {
		return nil, ""
	}
	if proto == "" {
		proto = "openai_chat"
	}
	acc := AccountProfile{
		ID:        id,
		Name:      name,
		Provider:  provider,
		Protocol:  proto,
		AuthMode:  "api_key",
		BaseURL:   baseURL,
		APIKey:    apiKey,
		Model:     model,
		LoggedIn:  apiKey != "",
		Source:    "local_import",
		UpdatedAt: time.Now().UTC(),
	}
	norm := acc.ToLLMConfig("")
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	return &acc, ""
}

func importZCode(home string) (*AccountProfile, string) {
	paths := []string{
		filepath.Join(home, ".zcode", "cli", "config.json"),
		filepath.Join(home, ".zcode", "v2", "provider_config.json"),
	}
	var found bool
	var warns []string
	var apiKey, baseURL, region, model, proto string

	for _, path := range paths {
		raw, exists, err := readBoundedFile(path)
		if !exists {
			continue
		}
		found = true
		if err != nil {
			warns = append(warns, err.Error())
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", path, err))
			continue
		}
		extractZCodeMap := func(m map[string]any) {
			if apiKey == "" {
				apiKey = firstNonEmpty(mapString(m, "apiKey"), mapString(m, "api_key"), mapString(m, "key"))
			}
			if baseURL == "" {
				baseURL = firstNonEmpty(mapString(m, "baseUrl"), mapString(m, "base_url"))
			}
			if region == "" {
				region = strings.ToLower(mapString(m, "region"))
			}
			if model == "" {
				model = firstNonEmpty(mapString(m, "model"), mapString(m, "defaultModel"))
			}
			if proto == "" {
				p := strings.ToLower(firstNonEmpty(mapString(m, "protocol"), mapString(m, "apiType")))
				if strings.Contains(p, "anthropic") {
					proto = "anthropic"
				} else if p != "" {
					proto = "openai_chat"
				}
			}
		}
		extractZCodeMap(doc)
		if provMap, ok := doc["providers"].(map[string]any); ok {
			var keys []string
			for k := range provMap {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if m, ok := provMap[k].(map[string]any); ok {
					extractZCodeMap(m)
				}
			}
		}
		if prov, ok := doc["provider"].(map[string]any); ok {
			extractZCodeMap(prov)
		}
	}

	if !found || (apiKey == "" && baseURL == "" && model == "") {
		return nil, strings.Join(warns, "; ")
	}
	if proto == "" && strings.Contains(baseURL, "/anthropic") {
		proto = "anthropic"
	}
	if region == "" {
		if strings.Contains(baseURL, "api.z.ai") {
			region = "intl"
		} else {
			region = "cn"
		}
	}
	acc := AccountProfile{
		ID:        "import_zcode",
		Name:      "ZCode (本机导入)",
		Provider:  "zcode",
		Protocol:  proto,
		AuthMode:  "api_key",
		Region:    region,
		BaseURL:   baseURL,
		APIKey:    apiKey,
		Model:     model,
		LoggedIn:  apiKey != "",
		Source:    "local_import",
		UpdatedAt: time.Now().UTC(),
	}
	norm := acc.ToLLMConfig("")
	acc.Protocol = norm.Protocol
	acc.Region = norm.Region
	acc.BaseURL = norm.BaseURL
	acc.Model = norm.Model
	return &acc, strings.Join(warns, "; ")
}

func importHermes(home string) ([]AccountProfile, string) {
	authPath := filepath.Join(home, ".hermes", "auth.json")
	cfgPath := filepath.Join(home, ".hermes", "config.yaml")

	authBytes, authExists, authErr := readBoundedFile(authPath)
	cfgBytes, cfgExists, cfgErr := readBoundedFile(cfgPath)
	if !authExists && !cfgExists {
		return nil, ""
	}
	var warns []string
	if authErr != nil {
		warns = append(warns, authErr.Error())
		authBytes = nil
	}
	if cfgErr != nil {
		warns = append(warns, cfgErr.Error())
		cfgBytes = nil
	}

	knownSubProviders := map[string]bool{
		"google-ai-ultra": true,
		"openai-codex":    true,
		"nous":            true,
		"xai-oauth":       true,
		"minimax-oauth":   true,
		"openrouter":      true,
		"gemini":          true,
		"zai":             true,
		"anthropic":       true,
	}

	detectedSubs := make(map[string]bool)
	defaultModel := ""
	configSubProvider := ""

	if len(cfgBytes) > 0 {
		var yamlDoc map[string]any
		if err := yaml.Unmarshal(cfgBytes, &yamlDoc); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", cfgPath, err))
		} else {
			if m, ok := yamlDoc["model"].(string); ok {
				defaultModel = strings.TrimSpace(m)
			} else if mm, ok := yamlDoc["model"].(map[string]any); ok {
				defaultModel = firstNonEmpty(mapString(mm, "default"), mapString(mm, "name"))
				configSubProvider = firstNonEmpty(mapString(mm, "provider"))
			}
			if configSubProvider == "" {
				configSubProvider = firstNonEmpty(mapString(yamlDoc, "provider"), mapString(yamlDoc, "default_provider"))
			}
		}
	}

	// Only inspect logged-in sub-provider names; never extract tokens, client IDs, or DPoP keys.
	if len(authBytes) > 0 {
		var authDoc map[string]any
		if err := json.Unmarshal(authBytes, &authDoc); err != nil {
			warns = append(warns, fmt.Sprintf("parse %s: %v", authPath, err))
		} else {
			inspectEntry := func(sub string, rawVal any) {
				sub = strings.ToLower(strings.TrimSpace(sub))
				if !knownSubProviders[sub] {
					return
				}
				switch v := rawVal.(type) {
				case map[string]any:
					if len(v) > 0 {
						detectedSubs[sub] = true
					}
				case bool:
					if v {
						detectedSubs[sub] = true
					}
				}
			}
			if active := strings.ToLower(strings.TrimSpace(mapString(authDoc, "active_provider"))); knownSubProviders[active] {
				detectedSubs[active] = true
			}
			for k, v := range authDoc {
				if k == "providers" || k == "accounts" || k == "oauth" {
					if nested, ok := v.(map[string]any); ok {
						for nk, nv := range nested {
							inspectEntry(nk, nv)
						}
					}
					continue
				}
				inspectEntry(k, v)
			}
		}
	}

	if len(detectedSubs) == 0 && configSubProvider != "" {
		sub := strings.ToLower(strings.TrimSpace(configSubProvider))
		if knownSubProviders[sub] {
			detectedSubs[sub] = true
		}
	}

	var subs []string
	for s := range detectedSubs {
		subs = append(subs, s)
	}
	sort.Strings(subs)

	hermesHome := filepath.Join(home, ".hermes")
	var out []AccountProfile
	for _, sub := range subs {
		acc := AccountProfile{
			ID:          SanitizeAccountID("import_hermes_" + sub),
			Name:        fmt.Sprintf("Hermes (%s)", sub),
			Provider:    "hermes",
			Protocol:    "cli",
			AuthMode:    "hermes_oauth",
			SubProvider: sub,
			HermesHome:  hermesHome,
			Model:       defaultModel,
			LoggedIn:    true,
			Source:      "local_import",
			UpdatedAt:   time.Now().UTC(),
		}
		norm := acc.ToLLMConfig("")
		acc.Model = norm.Model
		out = append(out, acc)
	}
	return out, strings.Join(warns, "; ")
}

func mapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
