package session

import (
	"fmt"
	"testing"
)

func TestSessionCreatePersistAndTrim(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, 4)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	sess, err := store.CreateSession("Test Chat")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	for i := 1; i <= 6; i++ {
		err := store.AppendMessage(sess.ID, Message{
			Role:    "user",
			Content: fmt.Sprintf("msg-%d", i),
		})
		if err != nil {
			t.Fatalf("AppendMessage %d: %v", i, err)
		}
	}

	got, err := store.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(got.Messages) != 4 {
		t.Fatalf("expected 4 trimmed messages, got %d", len(got.Messages))
	}
	if got.Messages[0].Content != "msg-3" || got.Messages[3].Content != "msg-6" {
		t.Fatalf("unexpected trimmed window: %+v", got.Messages)
	}

	// Reload from disk to verify JSONL rewrite persistence.
	reloaded, err := NewStore(dir, 4)
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	got2, err := reloaded.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("reloaded GetSession: %v", err)
	}
	if len(got2.Messages) != 4 || got2.Messages[0].Content != "msg-3" {
		t.Fatalf("unexpected reloaded messages: %+v", got2.Messages)
	}
}

func TestTrimDropsOrphanLeadingToolMessages(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "call_1"}}},
		{Role: "tool", Content: "result-1", ToolCallID: "call_1"},
		{Role: "assistant", Content: "done"},
		{Role: "user", Content: "next"},
	}
	trimmed := trimMessages(msgs, 3)
	if len(trimmed) != 2 {
		t.Fatalf("expected orphan tool message dropped leaving 2 messages, got %d: %+v", len(trimmed), trimmed)
	}
	if trimmed[0].Role != "assistant" || trimmed[1].Role != "user" {
		t.Fatalf("unexpected trimmed roles: %+v", trimmed)
	}
}
