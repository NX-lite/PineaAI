package v2

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var (
	validSkillNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	frontmatterRe    = regexp.MustCompile(`(?s)\A---\s*\n(.*?)\n---\s*(?:\n|\z)`)
)

type builtinSkillSpec struct {
	Description string
	Content     string
}

var builtinSkills = map[string]builtinSkillSpec{
	"pinea-kvm-desktop": {
		Description: "Desktop KVM automation workflow using pinea_device MCP tools, normalized [0..1000] coordinates, automatic screenshot attachment, and ASCII-safe browser search.",
		Content: `---
name: pinea-kvm-desktop
description: Desktop KVM automation workflow using pinea_device MCP tools, normalized [0..1000] coordinates, automatic screenshot attachment, and ASCII-safe browser search.
---

# PineaCAM KVM Desktop Workflow

1. **Always capture first**: Call ` + "`capture_screen({})`" + ` directly before clicking icons or guessing OS shortcuts.
2. **Screenshots attach automatically**: After ` + "`capture_screen({})`" + `, the captured image is automatically attached to your visual context on the next turn. Never inspect or hand-edit ` + "`transcript.json`" + `.
3. **Batch UI steps with ` + "`sequence`" + `**: Call ` + "`hid_action({\"action\": \"sequence\", \"actions\": [...]})`" + ` (up to 10 steps in one call, each ` + "`wait`" + ` up to ` + "`10000`" + ` ms) to open apps, bundle post-action waits (e.g. ` + "`win -> wait 700 -> type -> wait 800 -> enter -> wait 2000`" + `), focus bars, type, and submit instead of spending extra standalone ` + "`wait`" + ` turns.
4. **Normalized coordinates ` + "`[0..1000]`" + `**: Top-left is ` + "`(0, 0)`" + `, bottom-right is ` + "`(1000, 1000)`" + `. Never send raw pixel coordinates.
5. **ASCII ` + "`type`" + ` & direct Chinese URLs**: ` + "`hid_action`" + ` ` + "`type`" + ` accepts ASCII characters AND automatically percent-encodes non-ASCII/Chinese characters inside ` + "`http://`" + ` / ` + "`https://`" + ` URLs (for example ` + "`https://cn.bing.com/search?q=老年人的生活方式`" + ` or ` + "`https://www.baidu.com/s?wd=老年人的生活方式`" + `). Pass the Chinese URL directly to ` + "`type`" + ` and NEVER call ` + "`bash`" + ` or ` + "`python3`" + ` just to URL-encode text.
`,
	},
	"pinea-cross-model-delegation": {
		Description: "Guidelines for coordinating visual/HID desktop steps directly vs delegating heavy coding or text reasoning subtasks to the configured execution model via delegate_task.",
		Content: `---
name: pinea-cross-model-delegation
description: Guidelines for coordinating visual/HID desktop steps directly vs delegating heavy coding or text reasoning subtasks to the configured execution model via delegate_task.
---

# Cross-Provider Delegation Workflow

- When ` + "`[Delegated Executor Configured]`" + ` appears in system context, handle desktop screenshots (` + "`capture_screen({})`" + `), HID input (` + "`hid_action({...})`" + `), and brief user responses directly in the coordinator loop.
- Call ` + "`delegate_task({\"target_backend\": \"<backend>\", \"task\": \"<clear specification>\"})`" + ` directly when offloading substantial code writing, complex reasoning, or backend synthesis to the execution model.
`,
	},
}

type SkillEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Content     string `json:"content,omitempty"`
	Builtin     bool   `json:"builtin"`
}

func (s SkillEntry) ToMap(includeContent bool) map[string]any {
	out := map[string]any{
		"name":        s.Name,
		"description": s.Description,
		"path":        s.Path,
		"builtin":     s.Builtin,
	}
	if includeContent {
		out["content"] = s.Content
	}
	return out
}

// SkillsManager manages persistent Agent Skills (<data_dir>/skills/*/SKILL.md)
// and mirrors them into FREEHAND_HOME/skills.
type SkillsManager struct {
	mu        sync.RWMutex
	dataDir   string
	skillsDir string
}

func NewSkillsManager(dataDir string) *SkillsManager {
	sm := &SkillsManager{
		dataDir:   dataDir,
		skillsDir: filepath.Join(dataDir, "skills"),
	}
	_ = os.MkdirAll(sm.skillsDir, 0o755)
	sm.seedBuiltinsLocked()
	return sm
}

func (s *SkillsManager) ValidateName(name string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if !validSkillNameRe.MatchString(norm) {
		return "", NewHTTPError(http.StatusBadRequest, "bad_request", "skill name must match ^[a-z0-9][a-z0-9_-]{0,63}$")
	}
	return norm, nil
}

func (s *SkillsManager) seedBuiltinsLocked() {
	for name, spec := range builtinSkills {
		target := filepath.Join(s.skillsDir, name, "SKILL.md")
		raw, err := os.ReadFile(target)
		if os.IsNotExist(err) {
			_ = atomicWriteBytes(target, []byte(strings.TrimSpace(spec.Content)+"\n"), 0o644)
			continue
		}
		if err == nil && (strings.Contains(string(raw), "freehand mcp call pinea_device") || strings.Contains(string(raw), "type a percent-encoded search URL")) {
			_ = atomicWriteBytes(target, []byte(strings.TrimSpace(spec.Content)+"\n"), 0o644)
		}
	}
}

func (s *SkillsManager) readEntryLocked(skillDir string) (*SkillEntry, bool) {
	info, err := os.Lstat(skillDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	mdPath := filepath.Join(skillDir, "SKILL.md")
	mdInfo, err := os.Lstat(mdPath)
	if err != nil || mdInfo.IsDir() || mdInfo.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	raw, err := os.ReadFile(mdPath)
	if err != nil {
		return nil, false
	}
	text := string(raw)
	fmName, fmDesc := parseSkillFrontmatter(text)
	dirName := filepath.Base(skillDir)
	name := strings.TrimSpace(fmName)
	if name == "" {
		name = dirName
	}
	desc := fmDesc
	if desc == "" {
		for _, ln := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(ln), "#"))
			if trimmed != "" && !strings.HasPrefix(trimmed, "---") {
				if len(trimmed) > 200 {
					desc = trimmed[:200]
				} else {
					desc = trimmed
				}
				break
			}
		}
	}
	if len(desc) > 500 {
		desc = desc[:500]
	}
	_, isBuiltin := builtinSkills[dirName]
	return &SkillEntry{
		Name:        name,
		Description: desc,
		Path:        mdPath,
		Content:     text,
		Builtin:     isBuiltin,
	}, true
}

func (s *SkillsManager) ListSkills(includeContent bool) []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries, err := os.ReadDir(s.skillsDir)
	if err != nil {
		return []map[string]any{}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	out := make([]map[string]any, 0, len(entries))
	for _, ent := range entries {
		if sk, ok := s.readEntryLocked(filepath.Join(s.skillsDir, ent.Name())); ok {
			out = append(out, sk.ToMap(includeContent))
		}
	}
	return out
}

func (s *SkillsManager) GetSkill(name string) (map[string]any, error) {
	norm, err := s.ValidateName(name)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	sk, ok := s.readEntryLocked(filepath.Join(s.skillsDir, norm))
	if !ok {
		return nil, nil
	}
	return sk.ToMap(true), nil
}

func (s *SkillsManager) UpsertSkill(name, content, description string) (map[string]any, error) {
	norm, err := s.ValidateName(name)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(content) == "" {
		return nil, NewHTTPError(http.StatusBadRequest, "bad_request", "skill content is required")
	}
	normalized := ensureSkillFrontmatter(norm, content, description)

	s.mu.Lock()
	defer s.mu.Unlock()
	targetDir := filepath.Join(s.skillsDir, norm)
	if info, err := os.Lstat(targetDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, NewHTTPError(http.StatusBadRequest, "bad_request", "invalid symlink skill directory")
	}
	if err := atomicWriteBytes(filepath.Join(targetDir, "SKILL.md"), []byte(normalized), 0o644); err != nil {
		return nil, err
	}
	sk, ok := s.readEntryLocked(targetDir)
	if !ok {
		return nil, fmt.Errorf("failed to read saved skill %s", norm)
	}
	return sk.ToMap(true), nil
}

func (s *SkillsManager) DeleteSkill(name string) (bool, error) {
	norm, err := s.ValidateName(name)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	targetDir := filepath.Join(s.skillsDir, norm)
	info, err := os.Lstat(targetDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true, os.Remove(targetDir)
	}
	return true, os.RemoveAll(targetDir)
}

func (s *SkillsManager) SyncToFreehandHome(fhHome string) ([]SkillEntry, error) {
	fhSkills := filepath.Join(fhHome, "skills")
	if err := os.MkdirAll(fhSkills, 0o755); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.skillsDir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	activeNames := make(map[string]bool)
	var synced []SkillEntry
	for _, ent := range entries {
		sk, ok := s.readEntryLocked(filepath.Join(s.skillsDir, ent.Name()))
		if !ok {
			continue
		}
		activeNames[ent.Name()] = true
		destDir := filepath.Join(fhSkills, ent.Name())
		_ = os.MkdirAll(destDir, 0o755)
		destMD := filepath.Join(destDir, "SKILL.md")
		existing, rErr := os.ReadFile(destMD)
		if rErr != nil || string(existing) != sk.Content {
			_ = atomicWriteBytes(destMD, []byte(sk.Content), 0o644)
		}
		cp := *sk
		cp.Path = destMD
		synced = append(synced, cp)
	}

	existingEntries, _ := os.ReadDir(fhSkills)
	for _, ex := range existingEntries {
		if !activeNames[ex.Name()] {
			_ = os.RemoveAll(filepath.Join(fhSkills, ex.Name()))
		}
	}
	return synced, nil
}

func (s *SkillsManager) BuildPreloadSummary(freehandHome string) string {
	var items []SkillEntry
	if freehandHome != "" {
		items, _ = s.SyncToFreehandHome(freehandHome)
	} else {
		for _, m := range s.ListSkills(false) {
			items = append(items, SkillEntry{
				Name:        fmt.Sprint(m["name"]),
				Description: fmt.Sprint(m["description"]),
				Path:        fmt.Sprint(m["path"]),
			})
		}
	}
	if len(items) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<preloaded_skills>\n")
	sb.WriteString("Call `use_skill({\"name\": \"<skill_name>\"})` to load full instructions for any skill below (or `list_skills({})` to list skills):\n")
	for _, sk := range items {
		sb.WriteString(fmt.Sprintf("- %s: %s\n", sk.Name, sk.Description))
	}
	sb.WriteString("</preloaded_skills>")
	return sb.String()
}

func parseSkillFrontmatter(text string) (string, string) {
	m := frontmatterRe.FindStringSubmatch(text)
	if len(m) < 2 {
		return "", ""
	}
	var name, desc string
	for _, line := range strings.Split(m[1], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		ks := strings.ToLower(strings.TrimSpace(k))
		vs := strings.Trim(strings.TrimSpace(v), `"'`)
		if ks == "name" && vs != "" {
			name = vs
		} else if ks == "description" && vs != "" {
			desc = vs
		}
	}
	return name, desc
}

func ensureSkillFrontmatter(name, content, description string) string {
	raw := strings.TrimSpace(content)
	if frontmatterRe.MatchString(raw) {
		return raw + "\n"
	}
	descLine := strings.TrimSpace(strings.ReplaceAll(description, "\n", " "))
	if descLine == "" {
		descLine = "Custom skill " + name
	}
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s\n", name, descLine, raw)
}
