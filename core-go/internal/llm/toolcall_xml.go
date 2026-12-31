package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"pinea-core/internal/session"
)

// ToolCall aliases session.ToolCall for callers within the llm package.
type ToolCall = session.ToolCall

type tagPair struct {
	open  string
	close string
	think bool
}

var strippedTagPairs = []tagPair{
	{open: "<tool_call>", close: "</tool_call>"},
	{open: "<pinea_tool_call>", close: "</pinea_tool_call>"},
	{open: "<|tool_call_start|>", close: "<|tool_call_end|>"},
	{open: "<think>", close: "</think>", think: true},
}

var maxCloseTagLen = func() int {
	maxLen := 0
	for _, tp := range strippedTagPairs {
		if len(tp.close) > maxLen {
			maxLen = len(tp.close)
		}
	}
	return maxLen
}()

// StreamContentFilter strips tool-call and thinking tag blocks across arbitrary
// streaming chunk boundaries without leaking partial or unclosed tag blocks.
type StreamContentFilter struct {
	buf      string
	inTag    bool
	closeTag string
}

// NewStreamContentFilter constructs a stateful StreamContentFilter.
func NewStreamContentFilter() *StreamContentFilter {
	return &StreamContentFilter{}
}

// Feed consumes the next content chunk and returns safe user-visible prose.
func (f *StreamContentFilter) Feed(chunk string) string {
	if chunk == "" && f.buf == "" {
		return ""
	}
	f.buf += chunk
	var out strings.Builder

	for len(f.buf) > 0 {
		if f.inTag {
			idx := strings.Index(f.buf, f.closeTag)
			if idx >= 0 {
				f.buf = f.buf[idx+len(f.closeTag):]
				f.inTag = false
				f.closeTag = ""
				continue
			}
			// Keep only enough trailing bytes to match a split closing tag.
			keep := len(f.closeTag) - 1
			if keep < 0 {
				keep = 0
			}
			if len(f.buf) > keep {
				f.buf = f.buf[len(f.buf)-keep:]
			}
			break
		}

		ltIdx := strings.IndexByte(f.buf, '<')
		if ltIdx < 0 {
			out.WriteString(f.buf)
			f.buf = ""
			break
		}
		if ltIdx > 0 {
			out.WriteString(f.buf[:ltIdx])
			f.buf = f.buf[ltIdx:]
		}

		matched := false
		ambiguous := false
		for _, tp := range strippedTagPairs {
			if strings.HasPrefix(f.buf, tp.open) {
				f.buf = f.buf[len(tp.open):]
				f.inTag = true
				f.closeTag = tp.close
				matched = true
				break
			}
			if strings.HasPrefix(tp.open, f.buf) {
				ambiguous = true
			}
		}
		if matched {
			continue
		}
		if ambiguous {
			break
		}

		// The leading '<' cannot begin any stripped tag; emit it and re-scan.
		out.WriteByte(f.buf[0])
		f.buf = f.buf[1:]
	}

	return out.String()
}

// Flush finishes the stream, returning any trailing non-tag prefix while
// discarding unclosed tag blocks.
func (f *StreamContentFilter) Flush() string {
	if f.inTag {
		f.buf = ""
		f.inTag = false
		f.closeTag = ""
		return ""
	}
	rem := f.buf
	f.buf = ""
	return rem
}

// StripToolCallTags removes tool-call and thinking tag blocks from s and trims
// surrounding whitespace.
func StripToolCallTags(s string) string {
	if s == "" {
		return ""
	}
	f := NewStreamContentFilter()
	out := f.Feed(s) + f.Flush()
	return strings.TrimSpace(out)
}

var (
	xmlFunctionRe  = regexp.MustCompile(`(?s)<function=([^>\r\n]+?)>(.*?)</function>`)
	xmlParameterRe = regexp.MustCompile(`(?s)<parameter=([^>\r\n]+?)>(.*?)</parameter>`)
)

// ExtractTextToolCalls parses MiniCPM/Qwen3 XML and JSON tool-call blocks from
// raw model output, returning cleaned prose and structured tool calls.
func ExtractTextToolCalls(raw string) (cleanText string, calls []ToolCall) {
	if raw == "" {
		return "", nil
	}

	var clean strings.Builder
	pos := 0
	now := time.Now().UnixMilli()

	for pos < len(raw) {
		nextIdx := -1
		var nextPair tagPair
		for _, tp := range strippedTagPairs {
			idx := strings.Index(raw[pos:], tp.open)
			if idx >= 0 {
				absIdx := pos + idx
				if nextIdx < 0 || absIdx < nextIdx {
					nextIdx = absIdx
					nextPair = tp
				}
			}
		}

		if nextIdx < 0 {
			clean.WriteString(raw[pos:])
			break
		}

		clean.WriteString(raw[pos:nextIdx])
		innerStart := nextIdx + len(nextPair.open)
		closeRel := strings.Index(raw[innerStart:], nextPair.close)
		if closeRel < 0 {
			// Unclosed tag block at EOF: omit from user-facing prose.
			break
		}

		inner := raw[innerStart : innerStart+closeRel]
		pos = innerStart + closeRel + len(nextPair.close)

		if nextPair.think {
			continue
		}

		parsed := parseToolCallBlock(inner, now, len(calls))
		calls = append(calls, parsed...)
	}

	return strings.TrimSpace(clean.String()), calls
}

func parseToolCallBlock(inner string, tsMillis int64, offset int) []ToolCall {
	trimmed := strings.TrimSpace(inner)
	if trimmed == "" {
		return nil
	}

	if xmlCalls := parseXMLFunctionCalls(trimmed, tsMillis, offset); len(xmlCalls) > 0 {
		return xmlCalls
	}

	if tc, ok := parseJSONToolCall(trimmed, tsMillis, offset+1); ok {
		return []ToolCall{tc}
	}

	return nil
}

func parseXMLFunctionCalls(block string, tsMillis int64, offset int) []ToolCall {
	matches := xmlFunctionRe.FindAllStringSubmatch(block, -1)
	if len(matches) == 0 {
		return nil
	}

	calls := make([]ToolCall, 0, len(matches))
	for _, m := range matches {
		name := trimTagIdentifier(m[1])
		if name == "" {
			continue
		}
		argsJSON := parseXMLParameters(m[2])
		calls = append(calls, ToolCall{
			ID:   fmt.Sprintf("call_text_%d_%d", tsMillis, offset+len(calls)+1),
			Type: "function",
			Function: session.ToolFunctionCall{
				Name:      name,
				Arguments: argsJSON,
			},
		})
	}
	return calls
}

func parseXMLParameters(body string) string {
	paramMatches := xmlParameterRe.FindAllStringSubmatch(body, -1)
	if len(paramMatches) == 0 {
		return "{}"
	}
	args := make(map[string]any, len(paramMatches))
	for _, pm := range paramMatches {
		key := trimTagIdentifier(pm[1])
		if key == "" {
			continue
		}
		val := strings.TrimSpace(pm[2])
		args[key] = parseXMLParameterValue(val)
	}
	if len(args) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func parseXMLParameterValue(val string) any {
	if val == "" {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(val))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err == nil {
		var extra any
		if dec.Decode(&extra) == io.EOF {
			switch parsed.(type) {
			case bool, json.Number, map[string]any, []any:
				return parsed
			}
		}
	}
	return val
}

func trimTagIdentifier(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`)
	return strings.TrimSpace(s)
}

func parseJSONToolCall(payload string, tsMillis int64, seq int) (ToolCall, bool) {
	var parsed struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil || strings.TrimSpace(parsed.Name) == "" {
		return ToolCall{}, false
	}

	argsStr := "{}"
	trimmedArgs := bytes.TrimSpace(parsed.Arguments)
	if len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) {
		if trimmedArgs[0] == '"' {
			var unquoted string
			if err := json.Unmarshal(trimmedArgs, &unquoted); err == nil {
				argsStr = unquoted
			} else {
				argsStr = string(trimmedArgs)
			}
		} else {
			argsStr = string(trimmedArgs)
		}
	}

	id := strings.TrimSpace(parsed.ID)
	if id == "" {
		id = fmt.Sprintf("call_text_%d_%d", tsMillis, seq)
	}

	return ToolCall{
		ID:   id,
		Type: "function",
		Function: session.ToolFunctionCall{
			Name:      strings.TrimSpace(parsed.Name),
			Arguments: argsStr,
		},
	}, true
}
