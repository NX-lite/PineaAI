package v2

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	safeSessionIDRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	dataURLB64Re    = regexp.MustCompile(`(?i)data:image/[A-Za-z0-9.+-]+;base64,[A-Za-z0-9+/=\s]+`)
	allowedMIME     = map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/webp": true,
		"image/gif":  true,
	}
)

type AttachmentRecord struct {
	AttachmentID string `json:"attachment_id"`
	AccountID    string `json:"account_id"`
	SessionID    string `json:"session_id"`
	MimeType     string `json:"mime_type"`
	SizeBytes    int    `json:"size_bytes"`
	SHA256       string `json:"sha256"`
	Path         string `json:"path,omitempty"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
}

type ContentBlock struct {
	Type         string `json:"type"`
	Text         string `json:"text,omitempty"`
	AttachmentID string `json:"attachment_id,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	SizeBytes    int    `json:"size_bytes,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
}

type SessionMessage struct {
	MessageID        string           `json:"message_id"`
	Role             string           `json:"role"`
	ContentBlocks    []ContentBlock   `json:"content_blocks"`
	ToolCalls        []map[string]any `json:"tool_calls"`
	ToolCallID       string           `json:"tool_call_id"`
	ThoughtSignature string           `json:"thought_signature"`
	IsFinalReply     bool             `json:"is_final_reply"`
	Source           string           `json:"source"`
	Timestamp        string           `json:"timestamp"`
}

func (m SessionMessage) TextSummary() string {
	var parts []string
	for _, b := range m.ContentBlocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

type SessionIndexEntry struct {
	SessionID             string `json:"session_id"`
	AccountID             string `json:"account_id"`
	Title                 string `json:"title"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
	MessageCount          int    `json:"message_count"`
	CompactionSummary     string `json:"compaction_summary"`
	CompactionKeepRecent  int    `json:"compaction_keep_recent"`
	FinalReplyMessageID   string `json:"final_reply_message_id"`
	Version               int    `json:"version"`
	ArchiveRelpath        string `json:"archive_relpath"`
}

type ResumeKey struct {
	AccountID      string `json:"account_id"`
	BindingID      string `json:"binding_id"`
	AuthGeneration int    `json:"auth_generation"`
	SessionID      string `json:"session_id"`
	Backend        string `json:"backend"`
	Endpoint       string `json:"endpoint"`
	Model          string `json:"model"`
	ProfileVersion string `json:"profile_version"`
}

type ResumeRecord struct {
	ResumeKey
	ExternalSessionID string `json:"external_session_id"`
	Cursor            int    `json:"cursor"`
	Workspace         string `json:"workspace"`
	UpdatedAt         string `json:"updated_at"`
}

// StripBase64FromText replaces embedded data URLs with a compact placeholder.
func StripBase64FromText(text string) string {
	return dataURLB64Re.ReplaceAllString(text, "[image:base64_redacted]")
}

func redactPayload(v any) any {
	switch t := v.(type) {
	case string:
		return StripBase64FromText(t)
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = redactPayload(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if (k == "image_b64" || k == "data_b64") && val != nil {
				if s, ok := val.(string); ok && s != "" {
					out[k] = "[base64_redacted]"
					continue
				}
			}
			out[k] = redactPayload(val)
		}
		return out
	default:
		return v
	}
}

func detectImageMIME(raw []byte, declared string) (string, error) {
	var detected string
	switch {
	case bytes.HasPrefix(raw, []byte{0xFF, 0xD8, 0xFF}):
		detected = "image/jpeg"
	case bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}):
		detected = "image/png"
	case len(raw) >= 12 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WEBP":
		detected = "image/webp"
	case bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")):
		detected = "image/gif"
	default:
		detected = strings.ToLower(strings.TrimSpace(declared))
	}
	if !allowedMIME[detected] {
		return "", NewHTTPError(http.StatusBadRequest, "validation_error", fmt.Sprintf("unsupported image MIME type: %s", detected))
	}
	dec := strings.ToLower(strings.TrimSpace(declared))
	if dec != "" && dec != detected {
		return "", NewHTTPError(http.StatusBadRequest, "validation_error", fmt.Sprintf("declared MIME %s does not match image header %s", declared, detected))
	}
	return detected, nil
}

// AttachmentManager validates and stores turn image attachments on disk.
type AttachmentManager struct {
	dir    string
	budget MemoryBudgetConfig
}

func NewAttachmentManager(dir string, budget MemoryBudgetConfig) *AttachmentManager {
	return &AttachmentManager{dir: dir, budget: budget}
}

func (a *AttachmentManager) ValidateAndStoreTurnImages(accountID, sessionID string, images []map[string]any, imageB64 string) ([]AttachmentRecord, error) {
	if imageB64 != "" && len(images) > 0 {
		return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "conflicting image_b64 and images fields")
	}
	items := images
	if imageB64 != "" {
		items = []map[string]any{{"data_b64": imageB64}}
	}
	if len(items) > a.budget.MaxUserImagesPerTurn {
		return nil, NewHTTPError(http.StatusRequestEntityTooLarge, "validation_error", fmt.Sprintf("too many user images: %d > %d", len(items), a.budget.MaxUserImagesPerTurn))
	}

	safeAcc := safeSessionIDRe.ReplaceAllString(defaultStr(accountID, "default"), "_")
	safeSess := safeSessionIDRe.ReplaceAllString(sessionID, "_")
	sessDir := filepath.Join(a.dir, safeAcc, safeSess)

	records := make([]AttachmentRecord, 0, len(items))
	totalBytes := 0
	for _, item := range items {
		rawBytes, declaredMIME, w, h, err := decodeImageItem(item)
		if err != nil {
			return nil, err
		}
		if len(rawBytes) == 0 {
			return nil, NewHTTPError(http.StatusBadRequest, "validation_error", "empty image payload")
		}
		if len(rawBytes) > a.budget.MaxUserImageBytes {
			return nil, NewHTTPError(http.StatusRequestEntityTooLarge, "validation_error", fmt.Sprintf("image size %d exceeds %d bytes", len(rawBytes), a.budget.MaxUserImageBytes))
		}
		totalBytes += len(rawBytes)
		if totalBytes > a.budget.MaxUserImagesTotalBytes {
			return nil, NewHTTPError(http.StatusRequestEntityTooLarge, "validation_error", fmt.Sprintf("total turn images %d exceeds %d bytes", totalBytes, a.budget.MaxUserImagesTotalBytes))
		}
		mimeType, err := detectImageMIME(rawBytes, declaredMIME)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(rawBytes)
		digest := hex.EncodeToString(sum[:])
		attID := "att_" + digest[:16]
		ext := strings.ReplaceAll(strings.TrimPrefix(mimeType, "image/"), "jpeg", "jpg")
		targetPath := filepath.Join(sessDir, attID+"."+ext)
		if err := atomicWriteBytes(targetPath, rawBytes, 0o600); err != nil {
			return nil, err
		}
		records = append(records, AttachmentRecord{
			AttachmentID: attID,
			AccountID:    accountID,
			SessionID:    sessionID,
			MimeType:     mimeType,
			SizeBytes:    len(rawBytes),
			SHA256:       digest,
			Path:         targetPath,
			Width:        w,
			Height:       h,
		})
	}
	return records, nil
}

func decodeImageItem(item map[string]any) ([]byte, string, int, int, error) {
	declaredMIME, _ := item["mime_type"].(string)
	if declaredMIME == "" {
		declaredMIME, _ = item["mimeType"].(string)
	}
	w, _ := intFromAny(item["width"])
	h, _ := intFromAny(item["height"])

	var b64Text string
	for _, k := range []string{"data_b64", "b64", "image_b64", "data"} {
		if s, ok := item[k].(string); ok && strings.TrimSpace(s) != "" {
			b64Text = strings.TrimSpace(s)
			break
		}
	}
	if strings.HasPrefix(b64Text, "data:") {
		if idx := strings.Index(b64Text, ";base64,"); idx > 0 {
			if declaredMIME == "" {
				declaredMIME = b64Text[5:idx]
			}
			b64Text = b64Text[idx+8:]
		}
	}
	raw, err := base64.StdEncoding.DecodeString(b64Text)
	if err != nil {
		return nil, "", 0, 0, NewHTTPError(http.StatusBadRequest, "validation_error", "invalid Base64 image data")
	}
	return raw, declaredMIME, w, h, nil
}

func (a *AttachmentManager) DeleteSessionAttachments(accountID, sessionID string) {
	safeAcc := safeSessionIDRe.ReplaceAllString(defaultStr(accountID, "default"), "_")
	safeSess := safeSessionIDRe.ReplaceAllString(sessionID, "_")
	_ = os.RemoveAll(filepath.Join(a.dir, safeAcc, safeSess))
}

// SessionStore manages two-tier sessions/index.json and lazy-loaded sessions/*.jsonl.
type SessionStore struct {
	mu                 sync.RWMutex
	dataDir            string
	sessionsDir        string
	indexPath          string
	resumePath         string
	maxContextMessages int
	activeRunChecker   func(sessionID string) bool
	Attachments        *AttachmentManager

	index         map[string]*SessionIndexEntry
	resumeRecords map[string]ResumeRecord
	archiveCache  map[string][]SessionMessage
}

func NewSessionStore(dataDir string, maxContextMessages int, activeRunChecker func(string) bool, budget MemoryBudgetConfig) *SessionStore {
	if maxContextMessages <= 0 {
		maxContextMessages = 24
	}
	sessDir := filepath.Join(dataDir, "sessions")
	st := &SessionStore{
		dataDir:            dataDir,
		sessionsDir:        sessDir,
		indexPath:          filepath.Join(sessDir, "index.json"),
		resumePath:         filepath.Join(sessDir, "resume_records.json"),
		maxContextMessages: maxContextMessages,
		activeRunChecker:   activeRunChecker,
		Attachments:        NewAttachmentManager(filepath.Join(dataDir, "attachments"), budget),
		index:              make(map[string]*SessionIndexEntry),
		resumeRecords:      make(map[string]ResumeRecord),
		archiveCache:       make(map[string][]SessionMessage),
	}
	st.loadIndexOnlyLocked()
	return st
}

func (s *SessionStore) CreateSession(accountID, title, sessionID string) (SessionIndexEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = "sess_" + randHex(6)
	}
	if strings.ContainsAny(sid, "/\\") || sid == "." || sid == ".." {
		return SessionIndexEntry{}, NewHTTPError(http.StatusBadRequest, "validation_error", "invalid session_id")
	}
	if existing, ok := s.index[sid]; ok {
		return *existing, nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rel := sid + ".jsonl"
	t := strings.TrimSpace(title)
	if t == "" {
		t = "New Session"
	}
	entry := &SessionIndexEntry{
		SessionID:      sid,
		AccountID:      accountID,
		Title:          t,
		CreatedAt:      now,
		UpdatedAt:      now,
		MessageCount:   0,
		Version:        1,
		ArchiveRelpath: rel,
	}
	metaLine, _ := json.Marshal(map[string]any{"kind": "meta", "session": entry})
	metaLine = append(metaLine, '\n')
	if err := atomicWriteBytes(filepath.Join(s.sessionsDir, rel), metaLine, 0o600); err != nil {
		return SessionIndexEntry{}, err
	}
	s.index[sid] = entry
	if err := s.persistIndexLocked(); err != nil {
		return SessionIndexEntry{}, err
	}
	return *entry, nil
}

func (s *SessionStore) ListSessions(accountID string, cursor, limit int) ([]SessionIndexEntry, *int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var entries []SessionIndexEntry
	for _, e := range s.index {
		if accountID == "" || e.AccountID == accountID {
			entries = append(entries, *e)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].UpdatedAt > entries[j].UpdatedAt
	})
	if cursor < 0 {
		cursor = 0
	}
	if limit <= 0 {
		limit = 20
	}
	if cursor >= len(entries) {
		return []SessionIndexEntry{}, nil
	}
	end := cursor + limit
	var next *int
	if end < len(entries) {
		n := end
		next = &n
	} else {
		end = len(entries)
	}
	return entries[cursor:end], next
}

func (s *SessionStore) GetIndexEntry(sessionID string) (SessionIndexEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.index[sessionID]
	if !ok {
		return SessionIndexEntry{}, NewHTTPError(http.StatusNotFound, "not_found", sessionID)
	}
	return *e, nil
}

func (s *SessionStore) RenameSession(sessionID, title string, expectedVersion *int) (SessionIndexEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[sessionID]
	if !ok {
		return SessionIndexEntry{}, NewHTTPError(http.StatusNotFound, "not_found", sessionID)
	}
	if expectedVersion != nil && e.Version != *expectedVersion {
		return SessionIndexEntry{}, NewHTTPError(http.StatusConflict, "version_conflict", "stale session version")
	}
	cleaned := strings.TrimSpace(title)
	if cleaned == "" {
		return SessionIndexEntry{}, NewHTTPError(http.StatusBadRequest, "validation_error", "title cannot be empty")
	}
	e.Title = cleaned
	e.Version++
	e.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_ = s.persistIndexLocked()
	return *e, nil
}

func (s *SessionStore) DeleteSession(sessionID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[sessionID]
	if !ok {
		return false, nil
	}
	if s.activeRunChecker != nil && s.activeRunChecker(sessionID) {
		return false, NewDomainError(ErrSessionBusy, fmt.Sprintf("session %s has active runs", sessionID))
	}
	accID := e.AccountID
	rel := defaultStr(e.ArchiveRelpath, sessionID+".jsonl")
	delete(s.index, sessionID)
	delete(s.archiveCache, sessionID)
	delete(s.resumeRecords, sessionID)
	_ = s.persistIndexLocked()
	_ = s.persistResumeLocked()
	s.Attachments.DeleteSessionAttachments(accID, sessionID)
	_ = os.Remove(filepath.Join(s.sessionsDir, rel))
	return true, nil
}

type AppendMessageOpts struct {
	Text             string
	Images           []map[string]any
	ImageB64         string
	ContentBlocks    []ContentBlock
	ToolCalls        []map[string]any
	ToolCallID       string
	ThoughtSignature string
	IsFinalReply     bool
	MessageID        string
	Source           string
}

func (s *SessionStore) AppendMessage(sessionID, role string, opts AppendMessageOpts) (SessionMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[sessionID]
	if !ok {
		return SessionMessage{}, NewHTTPError(http.StatusNotFound, "not_found", sessionID)
	}
	if opts.ImageB64 != "" && len(opts.Images) > 0 {
		return SessionMessage{}, NewHTTPError(http.StatusBadRequest, "validation_error", "conflicting image_b64 and images fields")
	}

	var blocks []ContentBlock
	if len(opts.ContentBlocks) > 0 {
		for _, blk := range opts.ContentBlocks {
			if blk.Type == "text" {
				blk.Text = StripBase64FromText(blk.Text)
			}
			blocks = append(blocks, blk)
		}
	} else {
		if opts.Text != "" {
			blocks = append(blocks, ContentBlock{Type: "text", Text: StripBase64FromText(opts.Text)})
		}
		if opts.ImageB64 != "" || len(opts.Images) > 0 {
			stored, err := s.Attachments.ValidateAndStoreTurnImages(e.AccountID, sessionID, opts.Images, opts.ImageB64)
			if err != nil {
				return SessionMessage{}, err
			}
			for _, rec := range stored {
				blocks = append(blocks, ContentBlock{
					Type:         "image",
					AttachmentID: rec.AttachmentID,
					MimeType:     rec.MimeType,
					SizeBytes:    rec.SizeBytes,
					SHA256:       rec.SHA256,
					Width:        rec.Width,
					Height:       rec.Height,
				})
			}
		}
	}

	mid := opts.MessageID
	if mid == "" {
		mid = "msg_" + randHex(6)
	}
	archive, err := s.loadArchiveLocked(sessionID)
	if err != nil {
		return SessionMessage{}, err
	}
	for _, existing := range archive {
		if existing.MessageID == mid {
			return existing, nil
		}
	}

	var cleanCalls []map[string]any
	for _, tc := range opts.ToolCalls {
		if m, ok := redactPayload(tc).(map[string]any); ok {
			cleanCalls = append(cleanCalls, m)
		}
	}

	msg := SessionMessage{
		MessageID:        mid,
		Role:             role,
		ContentBlocks:    blocks,
		ToolCalls:        cleanCalls,
		ToolCallID:       opts.ToolCallID,
		ThoughtSignature: opts.ThoughtSignature,
		IsFinalReply:     opts.IsFinalReply,
		Source:           opts.Source,
		Timestamp:        time.Now().UTC().Format(time.RFC3339Nano),
	}

	rel := defaultStr(e.ArchiveRelpath, sessionID+".jsonl")
	archivePath := filepath.Join(s.sessionsDir, rel)
	lineBytes, _ := json.Marshal(map[string]any{"kind": "msg", "message": msg})
	lineBytes = append(lineBytes, '\n')
	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return SessionMessage{}, err
	}
	_, wErr := f.Write(lineBytes)
	_ = f.Sync()
	_ = f.Close()
	if wErr != nil {
		return SessionMessage{}, wErr
	}

	archive = append(archive, msg)
	s.archiveCache[sessionID] = archive
	e.MessageCount = len(archive)
	e.UpdatedAt = msg.Timestamp
	e.Version++
	if opts.IsFinalReply {
		e.FinalReplyMessageID = msg.MessageID
	}
	_ = s.persistIndexLocked()
	return msg, nil
}

func (s *SessionStore) GetMessages(sessionID string, cursor, limit, maxBytes int) ([]SessionMessage, *int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	archive, err := s.loadArchiveLocked(sessionID)
	if err != nil {
		return nil, nil, err
	}
	if cursor < 0 {
		cursor = 0
	}
	if limit <= 0 {
		limit = 20
	}
	if maxBytes < 256 {
		maxBytes = 256
	}
	var page []SessionMessage
	usedBytes := 0
	idx := cursor
	for idx < len(archive) && len(page) < limit {
		msg := archive[idx]
		raw, _ := json.Marshal(msg)
		if len(page) > 0 && usedBytes+len(raw) > maxBytes {
			break
		}
		page = append(page, msg)
		usedBytes += len(raw)
		idx++
	}
	if page == nil {
		page = []SessionMessage{}
	}
	var next *int
	if idx < len(archive) {
		n := idx
		next = &n
	}
	return page, next, nil
}

func (s *SessionStore) CompactMessages(sessionID, summary string, keepRecent int, expectedVersion *int) (SessionIndexEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[sessionID]
	if !ok {
		return SessionIndexEntry{}, NewHTTPError(http.StatusNotFound, "not_found", sessionID)
	}
	if s.activeRunChecker != nil && s.activeRunChecker(sessionID) {
		return SessionIndexEntry{}, NewDomainError(ErrSessionBusy, fmt.Sprintf("session %s has active runs", sessionID))
	}
	if expectedVersion != nil && e.Version != *expectedVersion {
		return SessionIndexEntry{}, NewHTTPError(http.StatusConflict, "version_conflict", "stale session version")
	}
	if keepRecent < 1 {
		keepRecent = 1
	}
	e.CompactionSummary = StripBase64FromText(summary)
	e.CompactionKeepRecent = keepRecent
	e.Version++
	e.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_ = s.persistIndexLocked()
	return *e, nil
}

func (s *SessionStore) ExportSession(sessionID, format string, includeRawMedia bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[sessionID]
	if !ok {
		return "", NewHTTPError(http.StatusNotFound, "not_found", sessionID)
	}
	archive, err := s.loadArchiveLocked(sessionID)
	if err != nil {
		return "", err
	}
	if format == "json" {
		doc := map[string]any{
			"session":  e,
			"messages": archive,
		}
		if !includeRawMedia {
			doc = redactPayload(doc).(map[string]any)
		}
		b, _ := json.MarshalIndent(doc, "", "  ")
		return string(b), nil
	}
	var sb strings.Builder
	sb.WriteString("# " + e.Title + "\n\n")
	for _, m := range archive {
		sb.WriteString("## " + m.Role + " (" + m.Timestamp + ")\n")
		for _, b := range m.ContentBlocks {
			if b.Type == "text" {
				sb.WriteString(StripBase64FromText(b.Text) + "\n")
			} else if b.Type == "image" {
				sb.WriteString(fmt.Sprintf("[image attachment=%s mime=%s bytes=%d]\n", b.AttachmentID, b.MimeType, b.SizeBytes))
			}
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

func (s *SessionStore) ReadAttachmentBytes(sessionID, attachmentID string) ([]byte, string, error) {
	attID := strings.TrimSpace(attachmentID)
	if attID == "" || strings.ContainsAny(attID, "/\\") || attID == "." || attID == ".." {
		return nil, "", NewHTTPError(http.StatusBadRequest, "validation_error", "invalid attachment_id")
	}
	e, err := s.GetIndexEntry(sessionID)
	if err != nil {
		return nil, "", err
	}
	safeAcc := safeSessionIDRe.ReplaceAllString(defaultStr(e.AccountID, "default"), "_")
	safeSess := safeSessionIDRe.ReplaceAllString(sessionID, "_")
	sessDir := filepath.Join(s.Attachments.dir, safeAcc, safeSess)
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		return nil, "", NewHTTPError(http.StatusNotFound, "not_found", "attachment bytes not found: "+attID)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		if stem == attID || name == attID {
			raw, err := os.ReadFile(filepath.Join(sessDir, name))
			if err != nil {
				return nil, "", err
			}
			mime, _ := detectImageMIME(raw, "")
			return raw, mime, nil
		}
	}
	return nil, "", NewHTTPError(http.StatusNotFound, "not_found", "attachment bytes not found: "+attID)
}

func (s *SessionStore) loadIndexOnlyLocked() {
	_ = os.MkdirAll(s.sessionsDir, 0o700)
	if raw, err := os.ReadFile(s.indexPath); err == nil {
		var doc struct {
			Sessions []SessionIndexEntry `json:"sessions"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			for i := range doc.Sessions {
				cp := doc.Sessions[i]
				s.index[cp.SessionID] = &cp
			}
		}
	}
	if raw, err := os.ReadFile(s.resumePath); err == nil {
		var doc struct {
			Records map[string]ResumeRecord `json:"records"`
		}
		if json.Unmarshal(raw, &doc) == nil && doc.Records != nil {
			s.resumeRecords = doc.Records
		}
	}
}

func (s *SessionStore) persistIndexLocked() error {
	list := make([]*SessionIndexEntry, 0, len(s.index))
	for _, e := range s.index {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SessionID < list[j].SessionID })
	return atomicWriteJSON(s.indexPath, map[string]any{"sessions": list}, 0o600)
}

func (s *SessionStore) persistResumeLocked() error {
	return atomicWriteJSON(s.resumePath, map[string]any{"records": s.resumeRecords}, 0o600)
}

func (s *SessionStore) loadArchiveLocked(sessionID string) ([]SessionMessage, error) {
	if cached, ok := s.archiveCache[sessionID]; ok {
		return cached, nil
	}
	e, ok := s.index[sessionID]
	if !ok {
		return nil, NewHTTPError(http.StatusNotFound, "not_found", sessionID)
	}
	rel := defaultStr(e.ArchiveRelpath, sessionID+".jsonl")
	path := filepath.Join(s.sessionsDir, rel)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.archiveCache[sessionID] = nil
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var msgs []SessionMessage
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row struct {
			Kind    string          `json:"kind"`
			Message *SessionMessage `json:"message"`
		}
		if json.Unmarshal([]byte(line), &row) == nil && row.Kind == "msg" && row.Message != nil {
			msgs = append(msgs, *row.Message)
		}
	}
	s.archiveCache[sessionID] = msgs
	return msgs, scanner.Err()
}

func defaultStr(val, def string) string {
	if strings.TrimSpace(val) == "" {
		return def
	}
	return val
}

func intFromAny(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	default:
		return 0, false
	}
}
