package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	maxReadBytes     = 64 * 1024
	maxSearchMatches = 50
	maxListEntries   = 200
)

type Workspace struct {
	root string
}

func NewWorkspace(rootDir string) (*Workspace, error) {
	if strings.TrimSpace(rootDir) == "" {
		rootDir = "."
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace: %w", err)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return &Workspace{root: abs}, nil
}

func (w *Workspace) Root() string {
	return w.root
}

func (w *Workspace) Resolve(path string) (string, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		p = "."
	}
	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(w.root, p))
	}

	if err := w.checkWithin(candidate); err != nil {
		return "", err
	}
	if err := w.rejectSymlinkComponents(candidate); err != nil {
		return "", err
	}
	// Resolve symlinks on deepest existing ancestor to ensure resolved path stays inside workspace.
	resolved, err := resolveExistingPrefix(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	if err := w.checkWithin(resolved); err != nil {
		return "", err
	}
	return candidate, nil
}

func (w *Workspace) rejectSymlinkComponents(candidate string) error {
	rel, err := filepath.Rel(w.root, candidate)
	if err != nil {
		return fmt.Errorf("path outside workspace: %w", err)
	}
	if rel == "." {
		return nil
	}
	cur := w.root
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return fmt.Errorf("inspect path %q: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not allowed in workspace path: %q", cur)
		}
	}
	return nil
}

func (w *Workspace) checkWithin(target string) error {
	rel, err := filepath.Rel(w.root, target)
	if err != nil {
		return fmt.Errorf("path outside workspace: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("path %q escapes workspace root", target)
	}
	return nil
}

func resolveExistingPrefix(path string) (string, error) {
	cur := path
	var tail []string
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func RegisterFileTools(r *Registry, ws *Workspace) {
	r.Register(&readFileTool{ws: ws})
	r.Register(&writeFileTool{ws: ws})
	r.Register(&listFilesTool{ws: ws})
	r.Register(&searchFilesTool{ws: ws})
}

type readFileTool struct{ ws *Workspace }

func (t *readFileTool) Name() string        { return "read_file" }
func (t *readFileTool) Description() string { return "Read UTF-8 text from a file within the workspace." }
func (t *readFileTool) HighRisk() bool      { return false }
func (t *readFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string", "description": "Relative or workspace-scoped file path"},
			"offset": map[string]any{"type": "integer", "description": "1-based start line (optional)"},
			"limit":  map[string]any{"type": "integer", "description": "Maximum lines to return (optional)"},
		},
		"required": []string{"path"},
	}
}

func (t *readFileTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}](raw)
	if err != nil {
		return "", err
	}
	target, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(target, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("cannot read directory: %s", args.Path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxReadBytes+1))
	if err != nil {
		return "", err
	}
	truncated := false
	if len(data) > maxReadBytes {
		data = data[:maxReadBytes]
		truncated = true
	}
	text := string(data)
	if args.Offset > 0 || args.Limit > 0 {
		lines := strings.Split(text, "\n")
		start := 0
		if args.Offset > 1 {
			start = args.Offset - 1
		}
		if start >= len(lines) {
			return "", nil
		}
		end := len(lines)
		if args.Limit > 0 && start+args.Limit < end {
			end = start + args.Limit
		}
		text = strings.Join(lines[start:end], "\n")
	}
	if truncated {
		text += "\n...[truncated at 64KB]"
	}
	return text, nil
}

type writeFileTool struct{ ws *Workspace }

func (t *writeFileTool) Name() string        { return "write_file" }
func (t *writeFileTool) Description() string { return "Write text content to a file within the workspace." }
func (t *writeFileTool) HighRisk() bool      { return true }
func (t *writeFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "Target file path within workspace"},
			"content": map[string]any{"type": "string", "description": "File contents to write"},
		},
		"required": []string{"path", "content"},
	}
}

func (t *writeFileTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}](raw)
	if err != nil {
		return "", err
	}
	target, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if err := t.ws.rejectSymlinkComponents(target); err != nil {
		return "", err
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write([]byte(args.Content))
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(args.Content), args.Path), nil
}

type listFilesTool struct{ ws *Workspace }

func (t *listFilesTool) Name() string        { return "list_files" }
func (t *listFilesTool) Description() string { return "List files and directories within a workspace path." }
func (t *listFilesTool) HighRisk() bool      { return false }
func (t *listFilesTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "Directory path (defaults to workspace root)"},
		},
	}
}

func (t *listFilesTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Path string `json:"path"`
	}](raw)
	if err != nil {
		return "", err
	}
	target, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	count := 0
	for _, entry := range entries {
		if count >= maxListEntries {
			fmt.Fprintf(&b, "...(%d more entries)\n", len(entries)-count)
			break
		}
		if entry.IsDir() {
			fmt.Fprintf(&b, "%s/\n", entry.Name())
		} else {
			info, err := entry.Info()
			if err == nil {
				fmt.Fprintf(&b, "%s (%d bytes)\n", entry.Name(), info.Size())
			} else {
				fmt.Fprintf(&b, "%s\n", entry.Name())
			}
		}
		count++
	}
	return b.String(), nil
}

type searchFilesTool struct{ ws *Workspace }

func (t *searchFilesTool) Name() string        { return "search_files" }
func (t *searchFilesTool) Description() string { return "Search for a substring across text files in the workspace." }
func (t *searchFilesTool) HighRisk() bool      { return false }
func (t *searchFilesTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "description": "Text to search for"},
			"path":  map[string]any{"type": "string", "description": "Optional directory to search"},
		},
		"required": []string{"query"},
	}
}

func (t *searchFilesTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := decodeArgs[struct {
		Query string `json:"query"`
		Path  string `json:"path"`
	}](raw)
	if err != nil {
		return "", err
	}
	if args.Query == "" {
		return "", fmt.Errorf("query is required")
	}
	root, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}

	var matches []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		realPath, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil
		}
		if err := t.ws.checkWithin(realPath); err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil
		}
		defer f.Close()

		rel, _ := filepath.Rel(t.ws.Root(), p)
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 16*1024), 256*1024)
		lineNum := 0
		for scanner.Scan() {
			lineNum++
			line := scanner.Text()
			if strings.Contains(line, args.Query) {
				if len(line) > 200 {
					line = line[:200] + "..."
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", rel, lineNum, line))
				if len(matches) >= maxSearchMatches {
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil && err != fs.SkipAll {
		return "", err
	}
	if len(matches) == 0 {
		return "no matches found", nil
	}
	return strings.Join(matches, "\n"), nil
}
