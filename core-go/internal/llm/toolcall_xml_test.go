package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pinea-core/internal/config"
)

func TestStreamContentFilterOneByteChunks(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "minicpm_xml_and_think",
			in:   "<think>internal plan</think>Hello <tool_call><function=capture_screen></function></tool_call>world",
			want: "Hello world",
		},
		{
			name: "pinea_and_pipe_tags",
			in:   "A<pinea_tool_call>{\"name\":\"ls\"}</pinea_tool_call>B<|tool_call_start|>{\"name\":\"pwd\"}<|tool_call_end|>C",
			want: "ABC",
		},
		{
			name: "unclosed_tool_call_suppressed",
			in:   "Visible<tool_call><function=hid_click><parameter=x>10",
			want: "Visible",
		},
		{
			name: "unclosed_think_suppressed",
			in:   "Start<think>never closed",
			want: "Start",
		},
		{
			name: "non_tag_lt_and_false_prefix",
			in:   "3 < 5 and <t<think>secret</think>ok <",
			want: "3 < 5 and <tok <",
		},
		{
			name: "trailing_partial_prefix_flushed",
			in:   "check <th",
			want: "check <th",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewStreamContentFilter()
			var out strings.Builder
			for i := 0; i < len(tc.in); i++ {
				out.WriteString(f.Feed(tc.in[i : i+1]))
			}
			out.WriteString(f.Flush())
			if out.String() != tc.want {
				t.Fatalf("got %q, want %q", out.String(), tc.want)
			}
		})
	}
}

func TestStripToolCallTags(t *testing.T) {
	raw := "  <think>step 1</think>\nHello there\n<tool_call><function=speak><parameter=text>hi</parameter></function></tool_call>  "
	if got := StripToolCallTags(raw); got != "Hello there" {
		t.Fatalf("StripToolCallTags got %q, want %q", got, "Hello there")
	}
}

func TestExtractTextToolCallsXMLAndJSON(t *testing.T) {
	raw := `<think>reasoning</think>Let me click that.
<tool_call>
<function=hid_click>
<parameter=x>
120
</parameter>
<parameter=y>
340.5
</parameter>
<parameter=double>
true
</parameter>
<parameter=label>
  submit button
</parameter>
<parameter=meta>
{"button":"left"}
</parameter>
<parameter=tags>
["ui","btn"]
</parameter>
</function>
</tool_call>
<pinea_tool_call>{"name":"capture_screen","arguments":{}}</pinea_tool_call>
<|tool_call_start|>{"name":"speak","arguments":{"text":"done"}}<|tool_call_end|>`

	clean, calls := ExtractTextToolCalls(raw)
	if clean != "Let me click that." {
		t.Fatalf("unexpected cleanText: %q", clean)
	}
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls, got %d (%+v)", len(calls), calls)
	}

	if calls[0].Function.Name != "hid_click" {
		t.Fatalf("unexpected call[0] name: %s", calls[0].Function.Name)
	}
	wantArgs0 := `{"double":true,"label":"submit button","meta":{"button":"left"},"tags":["ui","btn"],"x":120,"y":340.5}`
	if calls[0].Function.Arguments != wantArgs0 {
		t.Fatalf("call[0] args got %s, want %s", calls[0].Function.Arguments, wantArgs0)
	}

	if calls[1].Function.Name != "capture_screen" || calls[1].Function.Arguments != "{}" {
		t.Fatalf("unexpected call[1]: %+v", calls[1])
	}
	if calls[2].Function.Name != "speak" || calls[2].Function.Arguments != `{"text":"done"}` {
		t.Fatalf("unexpected call[2]: %+v", calls[2])
	}
}

func TestOpenAIStreamChatExtractsXMLToolCallsAndStripsDeltas(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		full := "<think>check screen</think>Checking now.<tool_call><function=capture_screen></function></tool_call>"
		// Stream in 3-byte chunks so tag boundaries split mid-token.
		for i := 0; i < len(full); i += 3 {
			end := i + 3
			if end > len(full) {
				end = len(full)
			}
			chunk := full[i:end]
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", chunk)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer srv.Close()

	client := NewOpenAIClient(config.LLMConfig{
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		Model:          "MiniCPM-V-4.7-1B",
		TimeoutSeconds: 5,
	})

	var deltas strings.Builder
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "look"}},
	}, func(d string) {
		deltas.WriteString(d)
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if deltas.String() != "Checking now." {
		t.Fatalf("expected stripped deltas %q, got %q", "Checking now.", deltas.String())
	}
	if resp.Content != "Checking now." {
		t.Fatalf("expected clean content %q, got %q", "Checking now.", resp.Content)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("expected finish_reason tool_calls, got %q", resp.FinishReason)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "capture_screen" || resp.ToolCalls[0].Function.Arguments != "{}" {
		t.Fatalf("unexpected extracted tool calls: %+v", resp.ToolCalls)
	}
}
