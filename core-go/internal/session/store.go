package session

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("session not found")

type ToolFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolFunctionCall `json:"function"`
}

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Source     string     `json:"source,omitempty"`
	Timestamp  time.Time  `json:"timestamp"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type Session struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Messages  []Message `json:"messages"`
}

type Summary struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	UpdatedAt    time.Time `json:"updated_at"`
	MessageCount int       `json:"message_count"`
}

type jsonlRecord struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id,omitempty"`
	Title     string    `json:"title,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	Message   *Message  `json:"message,omitempty"`
}

type Store struct {
	mu                 sync.RWMutex
	dir                string
	maxContextMessages int
	sessions           map[string]*Session
}

func NewStore(dataDir string, maxContextMessages int) (*Store, error) {
	sessDir := filepath.Join(dataDir, "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}
	s := &Store{
		dir:                sessDir,
		maxContextMessages: maxContextMessages,
		sessions:           make(map[string]*Session),
	}
	if err := s.loadAll(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) loadAll() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("read sessions dir: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		sess, err := loadSessionFile(path)
		if err != nil {
			continue
		}
		if s.maxContextMessages > 0 && len(sess.Messages) > s.maxContextMessages {
			sess.Messages = trimMessages(sess.Messages, s.maxContextMessages)
		}
		s.sessions[sess.ID] = sess
	}
	return nil
}

func loadSessionFile(path string) (*Session, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sess := &Session{
		ID: strings.TrimSuffix(filepath.Base(path), ".jsonl"),
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec jsonlRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		switch rec.Kind {
		case "meta":
			if rec.ID != "" {
				sess.ID = rec.ID
			}
			sess.Title = rec.Title
			sess.CreatedAt = rec.CreatedAt
			sess.UpdatedAt = rec.UpdatedAt
		case "msg":
			if rec.Message != nil {
				sess.Messages = append(sess.Messages, *rec.Message)
				if rec.Message.Timestamp.After(sess.UpdatedAt) {
					sess.UpdatedAt = rec.Message.Timestamp
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now().UTC()
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
	return sess, nil
}

func newID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func (s *Store) CreateSession(title string) (*Session, error) {
	return s.CreateSessionWithID("", title)
}

func (s *Store) CreateSessionWithID(id, title string) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		id = newID("sess")
	}
	if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return nil, fmt.Errorf("invalid session id")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = "New Session"
	}
	now := time.Now().UTC()
	sess := &Session{
		ID:        id,
		Title:     title,
		CreatedAt: now,
		UpdatedAt: now,
		Messages:  []Message{},
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.sessions[id]; ok {
		return cloneSession(existing), nil
	}
	if err := s.rewriteLocked(sess); err != nil {
		return nil, err
	}
	s.sessions[sess.ID] = sess
	return cloneSession(sess), nil
}

func (s *Store) ListSessions() []Summary {
	s.mu.RLock()
	out := make([]Summary, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, Summary{
			ID:           sess.ID,
			Title:        sess.Title,
			UpdatedAt:    sess.UpdatedAt,
			MessageCount: len(sess.Messages),
		})
	}
	s.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

func (s *Store) GetSession(id string) (*Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.sessions[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneSession(sess), nil
}

func (s *Store) AppendMessage(id string, msg Message) error {
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return ErrNotFound
	}
	sess.Messages = append(sess.Messages, msg)
	sess.UpdatedAt = msg.Timestamp

	if s.maxContextMessages > 0 && len(sess.Messages) > s.maxContextMessages {
		sess.Messages = trimMessages(sess.Messages, s.maxContextMessages)
		return s.rewriteLocked(sess)
	}
	return s.appendRecordLocked(id, jsonlRecord{Kind: "msg", Message: &msg})
}

func (s *Store) filePath(id string) string {
	return filepath.Join(s.dir, id+".jsonl")
}

func (s *Store) appendRecordLocked(id string, rec jsonlRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.filePath(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	return err
}

func (s *Store) rewriteLocked(sess *Session) error {
	target := s.filePath(sess.ID)
	tmp := target + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}

	meta := jsonlRecord{
		Kind:      "meta",
		ID:        sess.ID,
		Title:     sess.Title,
		CreatedAt: sess.CreatedAt,
		UpdatedAt: sess.UpdatedAt,
	}
	writeRec := func(r jsonlRecord) error {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = f.Write(append(b, '\n'))
		return err
	}

	if err := writeRec(meta); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	for i := range sess.Messages {
		msg := sess.Messages[i]
		if err := writeRec(jsonlRecord{Kind: "msg", Message: &msg}); err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, target)
}

func trimMessages(msgs []Message, max int) []Message {
	if max <= 0 || len(msgs) <= max {
		return msgs
	}
	trimmed := msgs[len(msgs)-max:]
	// Drop leading orphaned tool outputs whose preceding assistant tool_call was trimmed away.
	for len(trimmed) > 0 && trimmed[0].Role == "tool" {
		trimmed = trimmed[1:]
	}
	out := make([]Message, len(trimmed))
	copy(out, trimmed)
	return out
}

func cloneSession(s *Session) *Session {
	msgs := make([]Message, len(s.Messages))
	copy(msgs, s.Messages)
	return &Session{
		ID:        s.ID,
		Title:     s.Title,
		CreatedAt: s.CreatedAt,
		UpdatedAt: s.UpdatedAt,
		Messages:  msgs,
	}
}
