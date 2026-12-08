package aichat

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestTranscriptStaysAnchoredWhileWarm(t *testing.T) {
	a := transcriptFor(ProviderSubq, -4242, 100)
	if a.anchor != 100-(historyWindow+5) {
		t.Fatalf("cold anchor = %d", a.anchor)
	}
	if b := transcriptFor(ProviderSubq, -4242, 102); b != a {
		t.Fatal("a warm transcript must be reused, not re-anchored")
	}
	// Idle past the cache lifetime: back to the fixed window.
	a.used.Store(time.Now().Add(-windowTTL - time.Minute).UnixNano())
	c := transcriptFor(ProviderSubq, -4242, 104)
	if c == a || c.anchor != 104-(historyWindow+5) {
		t.Fatalf("expired transcript was kept (anchor %d)", c.anchor)
	}
	// Grown past the span cap: also restarts.
	if d := transcriptFor(ProviderSubq, -4242, 104+windowMaxSpan); d == c {
		t.Fatal("transcript outgrew windowMaxSpan and was kept")
	}
}

func TestTranscriptCommitAppends(t *testing.T) {
	tr := transcriptFor(ProviderSubq, -4343, 10)
	tr.contents = append(tr.contents, userText("q"))
	tl := &turnLog{}
	tl.add(&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "a"}}})
	tl.called(2)
	tr.commit(10, 11, tl)
	if len(tr.contents) != 2 || tr.tools[10] != 2 || !tr.seen[11].own {
		t.Fatalf("commit lost state: %d items, tools=%d", len(tr.contents), tr.tools[10])
	}
}

func TestSubqConvertIsStable(t *testing.T) {
	hist := []*genai.Content{
		userText("hi"),
		{Role: genai.RoleModel, Parts: []*genai.Part{
			{Text: "thinking", Thought: true},
			{FunctionCall: &genai.FunctionCall{Name: "run_code", Args: map[string]any{"language": "bash", "code": "ls"}}},
			{FunctionCall: &genai.FunctionCall{Name: "list_tasks"}},
		}},
		{Role: genai.RoleUser, Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{Name: "run_code", Response: map[string]any{"success": true, "output": "a"}}},
			{FunctionResponse: &genai.FunctionResponse{Name: "list_tasks", Response: map[string]any{"success": true}}},
		}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "done"}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "look"}, {InlineData: &genai.Blob{Data: []byte{1, 2}, MIMEType: "image/png"}}}},
	}
	render := func() ([]oaMessage, string) {
		c := &subqConv{ctx: context.Background()}
		var out []oaMessage
		for _, h := range hist {
			out = append(out, c.convert(h)...)
		}
		b, _ := json.Marshal(out)
		return out, string(b)
	}
	msgs, first := render()
	if _, second := render(); first != second {
		t.Fatal("same history must serialize to the same bytes")
	}
	if len(msgs) != 6 {
		t.Fatalf("got %d messages, want 6", len(msgs))
	}
	calls := msgs[1].ToolCalls
	if len(calls) != 2 || calls[0].ID != "call_0" || calls[1].ID != "call_1" || calls[1].Function.Arguments != "{}" {
		t.Fatalf("tool calls: %+v", calls)
	}
	if msgs[2].ToolCallID != "call_0" || msgs[3].ToolCallID != "call_1" {
		t.Fatal("results must answer the calls in order")
	}
	if parts, ok := msgs[5].Content.([]oaPart); !ok || len(parts) != 2 || parts[1].ImageURL == nil {
		t.Fatalf("image message: %+v", msgs[5].Content)
	}
}
