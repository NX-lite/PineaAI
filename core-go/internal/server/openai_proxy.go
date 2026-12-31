package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"pinea-core/internal/agent"
	"pinea-core/internal/llm"
	"pinea-core/internal/session"
)

type openAIChatRequest struct {
	Model       string               `json:"model"`
	Messages    []openAIProxyMessage `json:"messages"`
	Tools       []llm.ToolDefinition `json:"tools"`
	Stream      bool                 `json:"stream"`
	Temperature float64              `json:"temperature"`
	MaxTokens   int                  `json:"max_tokens"`
}

type openAIProxyMessage struct {
	Role       string             `json:"role"`
	Content    json.RawMessage    `json:"content"`
	ToolCalls  []session.ToolCall `json:"tool_calls"`
	ToolCallID string             `json:"tool_call_id"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	ImageURL json.RawMessage `json:"image_url"`
}

type openAIDeltaToolCall struct {
	Index    int                      `json:"index"`
	ID       string                   `json:"id,omitempty"`
	Type     string                   `json:"type,omitempty"`
	Function session.ToolFunctionCall `json:"function"`
}

type openAIStreamDelta struct {
	Role      string                `json:"role,omitempty"`
	Content   string                `json:"content,omitempty"`
	ToolCalls []openAIDeltaToolCall `json:"tool_calls,omitempty"`
}

type openAIStreamChoice struct {
	Index        int               `json:"index"`
	Delta        openAIStreamDelta `json:"delta"`
	FinishReason *string           `json:"finish_reason"`
}

type openAIStreamChunk struct {
	ID      string               `json:"id"`
	Object  string               `json:"object"`
	Created int64                `json:"created"`
	Model   string               `json:"model"`
	Choices []openAIStreamChoice `json:"choices"`
}

func (s *Server) handleOpenAIModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"id":       "pinea-active",
				"object":   "model",
				"owned_by": "pinea",
			},
		},
	})
}

func (s *Server) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req openAIChatRequest
	if !decodeJSONBody(w, r, maxMessageBodyBytes, &req) {
		return
	}
	if len(req.Messages) == 0 {
		writeJSONError(w, http.StatusBadRequest, "messages is required")
		return
	}

	chatMsgs := make([]llm.ChatMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "developer" {
			role = "system"
		}
		text, imageURL := parseOpenAIProxyContent(m.Content)
		toolCalls := make([]session.ToolCall, len(m.ToolCalls))
		for i, tc := range m.ToolCalls {
			if tc.Type == "" {
				tc.Type = "function"
			}
			toolCalls[i] = tc
		}
		chatMsgs = append(chatMsgs, llm.ChatMessage{
			Role:       role,
			Content:    text,
			ImageB64:   imageURL,
			ToolCalls:  toolCalls,
			ToolCallID: m.ToolCallID,
		})
	}

	chatMsgs = injectKVMSystemPrompt(chatMsgs, req.Tools)

	respModel := strings.TrimSpace(req.Model)
	if respModel == "" {
		respModel = "pinea-active"
	}

	chatReq := llm.ChatRequest{
		Model:       req.Model,
		Messages:    chatMsgs,
		Tools:       req.Tools,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}

	cmplID := newOpenAICompletionID()
	created := time.Now().Unix()

	if !req.Stream {
		resp, err := s.agent.StreamRawChat(r.Context(), chatReq, nil)
		if err != nil {
			writeProxyStreamError(w, err)
			return
		}
		toolCalls := canonicalizeProxyToolCalls(normalizeProxyToolCalls(resp.ToolCalls), req.Tools)
		finishReason := resolveProxyFinishReason(resp.FinishReason, len(toolCalls) > 0)
		msg := map[string]any{
			"role":    "assistant",
			"content": resp.Content,
		}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      cmplID,
			"object":  "chat.completion",
			"created": created,
			"model":   respModel,
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       msg,
					"finish_reason": finishReason,
				},
			},
		})
		return
	}

	flusher, _ := w.(http.Flusher)
	headersWritten := false
	ensureSSEHeaders := func() {
		if headersWritten {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		headersWritten = true
	}

	writeChunk := func(chunk openAIStreamChunk) {
		ensureSSEHeaders()
		raw, err := json.Marshal(chunk)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}

	resp, err := s.agent.StreamRawChat(r.Context(), chatReq, func(delta string) {
		if delta == "" {
			return
		}
		writeChunk(openAIStreamChunk{
			ID:      cmplID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   respModel,
			Choices: []openAIStreamChoice{
				{
					Index: 0,
					Delta: openAIStreamDelta{Content: delta},
				},
			},
		})
	})
	if err != nil {
		if !headersWritten {
			writeProxyStreamError(w, err)
			return
		}
		errPayload, _ := json.Marshal(map[string]any{
			"error": map[string]any{"message": err.Error()},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", errPayload)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	toolCalls := canonicalizeProxyToolCalls(normalizeProxyToolCalls(resp.ToolCalls), req.Tools)
	if len(toolCalls) > 0 {
		deltaCalls := make([]openAIDeltaToolCall, len(toolCalls))
		for i, tc := range toolCalls {
			deltaCalls[i] = openAIDeltaToolCall{
				Index:    i,
				ID:       tc.ID,
				Type:     tc.Type,
				Function: tc.Function,
			}
		}
		writeChunk(openAIStreamChunk{
			ID:      cmplID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   respModel,
			Choices: []openAIStreamChoice{
				{
					Index: 0,
					Delta: openAIStreamDelta{ToolCalls: deltaCalls},
				},
			},
		})
	}

	finishReason := resolveProxyFinishReason(resp.FinishReason, len(toolCalls) > 0)
	writeChunk(openAIStreamChunk{
		ID:      cmplID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   respModel,
		Choices: []openAIStreamChoice{
			{
				Index:        0,
				Delta:        openAIStreamDelta{},
				FinishReason: &finishReason,
			},
		},
	})

	ensureSSEHeaders()
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func parseOpenAIProxyContent(raw json.RawMessage) (string, string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, ""
		}
		return "", ""
	}
	if trimmed[0] == '[' {
		var parts []openAIContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", ""
		}
		var textBuf strings.Builder
		var imageURL string
		for _, p := range parts {
			switch strings.ToLower(strings.TrimSpace(p.Type)) {
			case "text", "input_text":
				if p.Text != "" {
					if textBuf.Len() > 0 {
						textBuf.WriteByte('\n')
					}
					textBuf.WriteString(p.Text)
				}
			case "image_url", "input_image":
				if u := extractImageURLField(p.ImageURL); u != "" {
					imageURL = u
				}
			}
		}
		return textBuf.String(), imageURL
	}
	return "", ""
}

func extractImageURLField(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return strings.TrimSpace(obj.URL)
	}
	return ""
}

func normalizeProxyToolCalls(in []session.ToolCall) []session.ToolCall {
	if len(in) == 0 {
		return nil
	}
	out := make([]session.ToolCall, len(in))
	for i, tc := range in {
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", i+1)
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		out[i] = tc
	}
	return out
}

func injectKVMSystemPrompt(msgs []llm.ChatMessage, tools []llm.ToolDefinition) []llm.ChatMessage {
	var captureTool, hidTool, speakTool, estopTool string
	var hasKVM bool
	for _, t := range tools {
		name := strings.TrimSpace(t.Function.Name)
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if !strings.Contains(lower, "pinea") {
			continue
		}
		switch {
		case strings.Contains(lower, "capture_screen"):
			captureTool = name
			hasKVM = true
		case strings.Contains(lower, "hid_action"):
			hidTool = name
			hasKVM = true
		case strings.Contains(lower, "speak"):
			speakTool = name
		case strings.Contains(lower, "estop"):
			estopTool = name
		}
	}
	if !hasKVM {
		return msgs
	}

	var b strings.Builder
	b.WriteString("You are the PineaCAM edge AI KVM agent controlling the USB/network connected host computer (macOS, Windows, or Linux).")
	b.WriteString("\nFollow a strict visual Observe -> Act -> Verify loop:")
	if captureTool != "" {
		b.WriteString("\n1. Observe first: always call `")
		b.WriteString(captureTool)
		b.WriteString("` before any `")
		if hidTool != "" {
			b.WriteString(hidTool)
		} else {
			b.WriteString("hid_action")
		}
		b.WriteString("` call to see what windows are already open and focused.")
	}
	captureRef := "screen capture"
	if captureTool != "" {
		captureRef = "`" + captureTool + "`"
	}
	if hidTool != "" {
		b.WriteString("\n2. Act from visual state using `")
		b.WriteString(hidTool)
		b.WriteString("`:")
		b.WriteString("\n   - `action: \"type\"` is ASCII-only: never pass non-ASCII or Chinese text such as `\"微信\"`.")
		b.WriteString("\n   - If the target window or editor (e.g., TextEdit/文本编辑) is already open or visible on screen, click directly inside its editor/content area with normalized 0..1000 coordinates (`wait_ms: 250`) and call `action: \"type\"`. Do not press `meta+space` to re-open an already-visible app.")
		b.WriteString("\n   - If a target macOS app (e.g., WeChat/微信) is not visible on screen:")
		b.WriteString("\n     1. Focus Finder globally with `hotkey([\"meta\", \"alt\", \"space\"], wait_ms=500)`. Do not type into the `\"正在搜索\"` / Finder Search bar.")
		b.WriteString("\n     2. Immediately open Finder's Go-to-Folder sheet with `hotkey([\"meta\", \"shift\", \"g\"], wait_ms=400)`, type the ASCII POSIX app bundle path (e.g., `type(\"/Applications/WeChat.app\")` for WeChat/微信), press `hotkey([\"enter\"], wait_ms=500)` to select the app in `/Applications`, then press `hotkey([\"meta\", \"o\"], wait_ms=3000)` to launch it, and call ")
		b.WriteString(captureRef)
		b.WriteString(" once to verify. If the launched app window (such as `微信`/WeChat) is visible, or the top-left menu bar shows the app name (`微信`/`WeChat`), or its icon is bouncing or shows a running dot in the bottom Dock (with Finder unfocused), stop immediately and report completion. Never press `meta+h` after `Cmd+O` (it hides the newly launched app), never click inside WeChat, and never click or double-click Finder `/Applications` icons again after `Cmd+O`.")
		b.WriteString("\n     3. Only if the exact `.app` path is unknown, press `hotkey([\"meta\", \"shift\", \"a\"], wait_ms=600)` in Finder to browse `/Applications`, `scroll` inside the visible list (`action: \"scroll\", dy: -10, wait_ms: 350`) and call ")
		b.WriteString(captureRef)
		b.WriteString(" until visible, then `double_click` the visible icon (`wait_ms: 800`). Never click Dock `Messages`/`信息` (single green speech bubble) or `Mail`/`邮件` for `WeChat`/`微信`, never repeat the exact same click coordinates more than twice if the screen did not change, and note that `[\"meta\", \"space\"]` opens Siri instead of Spotlight on some Macs (always call ")
		b.WriteString(captureRef)
		b.WriteString(" after any launcher shortcut).")
		b.WriteString("\n   - Chinese Pinyin IME handling: if ")
		b.WriteString(captureRef)
		b.WriteString(" after typing shows a Chinese Pinyin IME candidate bar or wrong auto-committed word (such as `pineapple`), press `hotkey([\"ctrl\", \"space\"], wait_ms=250)` to switch to ABC English, clear (`meta+a` then `backspace`), and retype cleanly.")
	}
	if captureTool != "" {
		b.WriteString("\n3. Verify after: always call `")
		b.WriteString(captureTool)
		b.WriteString("` after typing or launching an app to visually verify that the text appeared or the app window opened before finishing.")
	}
	if speakTool != "" || estopTool != "" {
		b.WriteString("\n- Additional host tools:")
		if speakTool != "" {
			b.WriteString(" `")
			b.WriteString(speakTool)
			b.WriteString("`")
		}
		if estopTool != "" {
			b.WriteString(" `")
			b.WriteString(estopTool)
			b.WriteString("`")
		}
		b.WriteByte('.')
	}
	b.WriteString("\n- Never try to open or control host desktop apps (WeChat/微信, TextEdit/文本编辑, Calculator, Finder, etc.) via local Linux `bash`; `bash` only runs on the PineaCAM Linux board.")
	b.WriteString("\n- Respond concisely in Chinese without outputting raw XML `<tool_call>` tags.")
	kvmNote := b.String()

	out := make([]llm.ChatMessage, len(msgs))
	copy(out, msgs)
	for i := range out {
		if out[i].Role == "system" {
			if strings.TrimSpace(out[i].Content) == "" {
				out[i].Content = kvmNote
			} else if !strings.Contains(out[i].Content, "PineaCAM edge AI KVM agent") {
				out[i].Content = out[i].Content + "\n\n" + kvmNote
			}
			return out
		}
	}
	return append([]llm.ChatMessage{{Role: "system", Content: kvmNote}}, out...)
}

func canonicalizeProxyToolCalls(calls []session.ToolCall, declared []llm.ToolDefinition) []session.ToolCall {
	if len(calls) == 0 || len(declared) == 0 {
		return calls
	}
	exact := make(map[string]struct{}, len(declared))
	normMap := make(map[string]string, len(declared))
	normAmbiguous := make(map[string]bool)
	suffixMap := make(map[string]string, len(declared))
	suffixAmbiguous := make(map[string]bool)

	for _, td := range declared {
		name := strings.TrimSpace(td.Function.Name)
		if name == "" {
			continue
		}
		exact[name] = struct{}{}
		key := normalizeProxyToolKey(name)
		if key != "" {
			if prev, exists := normMap[key]; exists && prev != name {
				normAmbiguous[key] = true
			} else {
				normMap[key] = name
			}
		}
		if idx := strings.LastIndex(name, "__"); idx >= 0 && idx+2 < len(name) {
			suf := normalizeProxyToolKey(name[idx+2:])
			if suf != "" {
				if prev, exists := suffixMap[suf]; exists && prev != name {
					suffixAmbiguous[suf] = true
				} else {
					suffixMap[suf] = name
				}
			}
		}
	}

	out := make([]session.ToolCall, len(calls))
	for i, tc := range calls {
		rawName := strings.TrimSpace(tc.Function.Name)
		if _, ok := exact[rawName]; !ok && rawName != "" {
			key := normalizeProxyToolKey(rawName)
			if target, ok := normMap[key]; ok && !normAmbiguous[key] {
				tc.Function.Name = target
			} else if target, ok := suffixMap[key]; ok && !suffixAmbiguous[key] {
				tc.Function.Name = target
			}
		}
		out[i] = tc
	}
	return out
}

func normalizeProxyToolKey(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"mcp__pinea__",
		"mcp_pinea__",
		"mcp__pinea_",
		"mcp_pinea_",
		"pinea__",
		"pinea_",
	} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimPrefix(s, prefix)
			break
		}
	}
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func resolveProxyFinishReason(raw string, hasTools bool) string {
	if hasTools {
		return "tool_calls"
	}
	if strings.TrimSpace(raw) != "" {
		return raw
	}
	return "stop"
}

func writeProxyStreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, agent.ErrEStopActive) {
		writeJSON(w, http.StatusLocked, map[string]any{"error": "estop_active"})
		return
	}
	writeJSONError(w, http.StatusBadGateway, err.Error())
}

func newOpenAICompletionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "chatcmpl-" + hex.EncodeToString(b[:])
}
