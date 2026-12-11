package aichat

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/amarnathcjd/gogram/telegram"
)

func TestResolveThinkingPerModel(t *testing.T) {
	legacy := &ThinkingPrefs{Level: "high", Stream: true}
	st := thinkingStore{models: map[string]ThinkingPrefs{}, legacy: legacy}
	if got := resolveThinking(st, ProviderGemini); got != *legacy {
		t.Fatalf("gemini should fall back to legacy, got %+v", got)
	}
	if got := resolveThinking(st, ProviderDeepSeek); got != (ThinkingPrefs{}) {
		t.Fatalf("deepseek must not inherit legacy gemini prefs, got %+v", got)
	}
	st.models[ProviderGemini] = ThinkingPrefs{Level: "low"}
	st.models[ProviderDeepSeek] = ThinkingPrefs{Level: "max", Stream: true}
	if got := resolveThinking(st, ProviderGemini); got.Level != "low" || got.Stream {
		t.Fatalf("gemini entry should override legacy, got %+v", got)
	}
	if got := resolveThinking(st, ProviderDeepSeek); got.Level != "max" || !got.Stream {
		t.Fatalf("deepseek = %+v", got)
	}
	if got := resolveThinking(thinkingStore{}, ProviderKimi); got != (ThinkingPrefs{}) {
		t.Fatalf("empty store = %+v", got)
	}
}

func TestThinkingStoredJSONCompat(t *testing.T) {
	// The legacy global row and the new per-model row share the same shape.
	var legacy ThinkingPrefs
	if err := json.Unmarshal([]byte(`{"level":"medium","stream":true}`), &legacy); err != nil || legacy.Level != "medium" || !legacy.Stream {
		t.Fatalf("legacy decode: %+v %v", legacy, err)
	}
	var models map[string]ThinkingPrefs
	raw := `{"gemini":{"level":"high","stream":false},"deepseek":{"level":"max","stream":true}}`
	if err := json.Unmarshal([]byte(raw), &models); err != nil {
		t.Fatal(err)
	}
	if models["deepseek"].Level != "max" || !models["deepseek"].Stream || models["gemini"].Level != "high" {
		t.Fatalf("models decode: %+v", models)
	}
}

func TestNormalizeThinkingLevel(t *testing.T) {
	for in, want := range map[string]string{"default": "", "AUTO": "", "max": "max", "none": "off", "med": "medium"} {
		got, ok := NormalizeThinkingLevel(in)
		if !ok || got != want {
			t.Errorf("NormalizeThinkingLevel(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	if _, ok := NormalizeThinkingLevel("bogus"); ok {
		t.Error("bogus accepted")
	}
}

func TestOAReasoningEffort(t *testing.T) {
	cases := []struct{ p, lvl, want string }{
		{ProviderDeepSeek, "", ""},
		{ProviderDeepSeek, "off", "none"},
		{ProviderDeepSeek, "minimal", "low"},
		{ProviderDeepSeek, "low", "low"},
		{ProviderDeepSeek, "medium", "high"},
		{ProviderDeepSeek, "high", "high"},
		{ProviderDeepSeek, "max", "max"},
		{ProviderKimi, "off", "none"},
		{ProviderKimi, "minimal", "minimal"},
		{ProviderKimi, "medium", "medium"},
		{ProviderKimi, "max", "max"},
		{ProviderSubq, "off", "minimal"},
		{ProviderSubq, "high", "high"},
		{ProviderGemini, "high", ""},
	}
	for _, c := range cases {
		if got := oaReasoningEffort(c.p, c.lvl); got != c.want {
			t.Errorf("oaReasoningEffort(%s, %q) = %q, want %q", c.p, c.lvl, got, c.want)
		}
	}
}

// TestThinkingHTMLCollapsed runs the rendered HTML through gogram's own parser
// (the one msg.Edit uses with ParseMode HTML) and checks the thoughts end up
// in one collapsed blockquote entity with the text intact.
func TestThinkingHTMLCollapsed(t *testing.T) {
	thoughts := "**Checking <tags>**\n\nif a < b && c > d then \"quote\" 'x' <script>alert(1)</script> &amp;"
	out := renderThinkingHTML(thoughts)
	if !strings.Contains(out, "<blockquote expandable>") || !strings.HasSuffix(out, "</blockquote>") {
		t.Fatalf("not an expandable blockquote: %q", out)
	}
	if strings.Contains(out, "<script>") || strings.Contains(out, "<tags>") {
		t.Fatalf("model text not escaped: %q", out)
	}
	ents, text := (&telegram.Client{}).FormatMessage(out, telegram.HTML)
	var quote *telegram.MessageEntityBlockquote
	bold := false
	for _, e := range ents {
		switch v := e.(type) {
		case *telegram.MessageEntityBlockquote:
			quote = v
		case *telegram.MessageEntityBold:
			bold = true
		}
	}
	if quote == nil || !quote.Collapsed {
		t.Fatalf("no collapsed blockquote entity: %#v (text %q)", ents, text)
	}
	if !bold {
		t.Fatalf("heading should be bold: %#v", ents)
	}
	if !strings.HasPrefix(text, "💭 Checking <tags>\n") {
		t.Fatalf("heading text = %q", text)
	}
	if !strings.Contains(text, `if a < b && c > d then "quote" 'x' <script>alert(1)</script> &amp;`) {
		t.Fatalf("thought text mangled: %q", text)
	}
	// The quote covers the thought body (UTF-16 offsets).
	u16 := func(s string) int32 {
		n := int32(0)
		for _, r := range s {
			if r > 0xFFFF {
				n += 2
			} else {
				n++
			}
		}
		return n
	}
	head := "💭 Checking <tags>\n"
	if quote.Offset != u16(head) || quote.Offset+quote.Length != u16(text) {
		t.Fatalf("quote span %d+%d, text len %d", quote.Offset, quote.Length, u16(text))
	}
}

func TestThinkingHTMLNoHeadingAndTruncate(t *testing.T) {
	out := renderThinkingHTML("plain thoughts")
	if !strings.HasPrefix(out, "💭 <b>Thinking…</b>\n<blockquote expandable>plain thoughts</blockquote>") {
		t.Fatalf("got %q", out)
	}
	long := strings.Repeat("a<b ", 3000)
	out = renderThinkingHTML(long)
	_, text := (&telegram.Client{}).FormatMessage(out, telegram.HTML)
	if n := len([]rune(text)); n > 4096 {
		t.Fatalf("rendered text %d runes, over Telegram's limit", n)
	}
	if renderThinkingHTML("") != "💭 <b>Thinking…</b>" {
		t.Fatalf("empty: %q", renderThinkingHTML(""))
	}
}

func TestThoughtStreamerNilSafe(t *testing.T) {
	var ts *thoughtStreamer
	ts.reset()
	ts.push("x")
	ts.flush()
	off := &thoughtStreamer{}
	off.push("x")
	off.flush()
}

func readFixture(t *testing.T, name string, onR func(string)) *oaResponse {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	resp, err := readOASSE(f, onR)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestReadOASSEDeepSeekTools(t *testing.T) {
	resp := readFixture(t, "sse_deepseek_tools.txt", nil)
	c := resp.Choices[0]
	if c.FinishReason != "tool_calls" || len(c.Message.ToolCalls) != 1 {
		t.Fatalf("choice = %+v", c)
	}
	tc := c.Message.ToolCalls[0]
	if tc.ID == "" || tc.Type != "function" || tc.Function.Name != "get_weather" {
		t.Fatalf("tool call = %+v", tc)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil || args["city"] != "Paris" {
		t.Fatalf("args %q: %v", tc.Function.Arguments, err)
	}
	if resp.Usage.PromptTokens == 0 || resp.Usage.TotalTokens == 0 {
		t.Fatalf("usage not captured: %+v", resp.Usage)
	}
	if resp.Model != "DeepSeek-V4.1-Flash-1017" {
		t.Fatalf("model %q", resp.Model)
	}
}

func TestReadOASSEKimiReasoning(t *testing.T) {
	var live strings.Builder
	resp := readFixture(t, "sse_kimi.txt", func(s string) { live.WriteString(s) })
	m := resp.Choices[0].Message
	if m.ReasoningContent == nil || *m.ReasoningContent == "" || *m.ReasoningContent != live.String() {
		t.Fatalf("reasoning not streamed: live=%q", live.String())
	}
	if m.Content == nil || !strings.Contains(*m.Content, "17") {
		t.Fatalf("content = %v", m.Content)
	}
	if resp.Usage.CompletionTokensDetails.ReasoningTokens == 0 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
}

func TestReadOASSESubqReasoningField(t *testing.T) {
	var live strings.Builder
	resp := readFixture(t, "sse_subq.txt", func(s string) { live.WriteString(s) })
	if live.Len() == 0 {
		t.Fatal("subq delta.reasoning not streamed")
	}
	if c := resp.Choices[0].Message.Content; c == nil || *c == "" {
		t.Fatal("no content")
	}
}

func TestReadOASSEErrors(t *testing.T) {
	if _, err := readOASSE(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"), nil); err == nil {
		t.Fatal("a stream cut off before finish/[DONE] must fail so it is retried")
	}
	if _, err := readOASSE(strings.NewReader("data: {\"error\":{\"message\":\"boom\"}}\n\n"), nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	resp, err := readOASSE(strings.NewReader(": keepalive\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"), nil)
	if err != nil || *resp.Choices[0].Message.Content != "pong" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestOARequestJSON(t *testing.T) {
	b, _ := json.Marshal(&oaRequest{Model: "m"})
	if strings.Contains(string(b), "reasoning_effort") || strings.Contains(string(b), "stream") {
		t.Fatalf("defaults must not send new fields: %s", b)
	}
	b, _ = json.Marshal(&oaRequest{Model: "m", ReasoningEffort: "high", Stream: true, StreamOptions: &oaStreamOptions{IncludeUsage: true}})
	for _, want := range []string{`"reasoning_effort":"high"`, `"stream":true`, `"stream_options":{"include_usage":true}`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}
}
