package aichat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/amarnathcjd/gogram/telegram"
	"google.golang.org/genai"

	"zeno/config"
)

// Subq speaks the OpenAI chat-completions format. The chat window and the
// tools are the same ones Gemini gets; this file only translates between the
// two shapes and runs the tool loop.

const (
	subqMaxImageBytes = 15 << 20
	subqMaxTextBytes  = 200 << 10
)

const subqPromptNote = `

## This backend
You are running on the %s model, not Gemini. Images are attached inline. PDFs, audio and video are not: to work with one, pull it into the sandbox (copylink or ytdlp give a link, run_code can fetch it) and process it there. Text files arrive as text.`

// oaBackend is one OpenAI-compatible endpoint. Subq is the original; the
// temporary Azure Foundry models (foundry.go) are others.
type oaBackend struct {
	Key, Label, URL, APIKey, Model string
}

func subqBackend() *oaBackend {
	return &oaBackend{Key: ProviderSubq, Label: "Subq", URL: config.SubqBaseURL, APIKey: config.SubqAPIKey, Model: config.SubqModel}
}

var (
	subqHTTP      = &http.Client{Timeout: 5 * time.Minute}
	subqRetryGaps = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}
	errSubqEmpty  = errors.New("model returned an empty response")
)

type oaFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaToolCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Function oaFunction `json:"function"`
}

type oaImageURL struct {
	URL string `json:"url"`
}

type oaPart struct {
	Type     string      `json:"type"`
	Text     string      `json:"text,omitempty"`
	ImageURL *oaImageURL `json:"image_url,omitempty"`
}

type oaMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content"` // string, []oaPart, or nil
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

type oaToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string        `json:"name"`
		Description string        `json:"description"`
		Parameters  *genai.Schema `json:"parameters,omitempty"`
	} `json:"function"`
}

type oaRequest struct {
	Model           string           `json:"model"`
	Messages        []oaMessage      `json:"messages"`
	Tools           []oaToolDef      `json:"tools,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
	Stream          bool             `json:"stream,omitempty"`
	StreamOptions   *oaStreamOptions `json:"stream_options,omitempty"`
}

type oaChoice struct {
	Message struct {
		Content          *string      `json:"content"`
		ReasoningContent *string      `json:"reasoning_content"`
		Reasoning        *string      `json:"reasoning"`
		ToolCalls        []oaToolCall `json:"tool_calls"`
	} `json:"message"`
	FinishReason string `json:"finish_reason"`
}

type oaResponse struct {
	Model   string     `json:"model"`
	Choices []oaChoice `json:"choices"`
	Usage   oaUsage    `json:"usage"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// subqTools mirrors aiTools as OpenAI function definitions.
func subqTools() []oaToolDef {
	var out []oaToolDef
	for _, t := range aiTools {
		for _, fd := range t.FunctionDeclarations {
			var d oaToolDef
			d.Type = "function"
			d.Function.Name = fd.Name
			d.Function.Description = fd.Description
			d.Function.Parameters = fd.Parameters
			out = append(out, d)
		}
	}
	return out
}

// subqConv turns Gemini-shaped turns into chat-completions messages. Tool call
// ids are counted from the start of the window, so the same history always
// serializes to the same bytes and the provider's prompt cache can match it.
type subqConv struct {
	ctx     context.Context
	t       *transcript
	n       int
	pending []string // ids of tool calls still waiting for their result
}

func subqImageMIME(mime string) bool {
	return mime == "image/png" || mime == "image/jpeg" || mime == "image/webp" || mime == "image/gif"
}

// filePart renders an attachment: an image part, or a line of text standing in for it.
func (c *subqConv) filePart(p *genai.Part) (*oaPart, string) {
	if p.InlineData != nil {
		mime := p.InlineData.MIMEType
		if !subqImageMIME(mime) {
			return nil, fmt.Sprintf("[attachment is %s, which this model cannot open directly]", mime)
		}
		url := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(p.InlineData.Data)
		return &oaPart{Type: "image_url", ImageURL: &oaImageURL{URL: url}}, ""
	}
	mime, uri := p.FileData.MIMEType, p.FileData.FileURI
	name := uri[strings.LastIndex(uri, "/")+1:]
	isText := strings.HasPrefix(mime, "text/") || mime == "application/xml"
	if !isText && !subqImageMIME(mime) {
		return nil, fmt.Sprintf("[attachment %s is %s, which this model cannot open directly]", name, mime)
	}
	max := int64(subqMaxImageBytes)
	if isText {
		max = subqMaxTextBytes
	}
	url, err := c.t.dataURL(c.ctx, uri, mime, max)
	if err != nil {
		log.Printf("[Subq] load %s: %v", uri, err)
		return nil, fmt.Sprintf("[attachment %s could not be loaded: %v]", name, err)
	}
	if !isText {
		return &oaPart{Type: "image_url", ImageURL: &oaImageURL{URL: url}}, ""
	}
	raw, _ := base64.StdEncoding.DecodeString(url[strings.Index(url, ",")+1:])
	return nil, fmt.Sprintf("--- file %s ---\n%s\n--- end of file ---", name, truncateTerminalOutput(string(raw)))
}

func (c *subqConv) convert(content *genai.Content) []oaMessage {
	if content == nil {
		return nil
	}
	var text strings.Builder
	var images []oaPart
	var calls []oaToolCall
	var results []oaMessage
	addText := func(s string) {
		if s == "" {
			return
		}
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(s)
	}

	for _, p := range content.Parts {
		switch {
		case p == nil || p.Thought:
		case p.FunctionCall != nil:
			args, _ := json.Marshal(p.FunctionCall.Args)
			if p.FunctionCall.Args == nil {
				args = []byte("{}")
			}
			id := fmt.Sprintf("call_%d", c.n)
			c.n++
			c.pending = append(c.pending, id)
			calls = append(calls, oaToolCall{ID: id, Type: "function", Function: oaFunction{Name: p.FunctionCall.Name, Arguments: string(args)}})
		case p.FunctionResponse != nil:
			body, _ := json.Marshal(p.FunctionResponse.Response)
			if len(c.pending) == 0 {
				addText(fmt.Sprintf("[result of %s]\n%s", p.FunctionResponse.Name, body))
				continue
			}
			id := c.pending[0]
			c.pending = c.pending[1:]
			results = append(results, oaMessage{Role: "tool", ToolCallID: id, Content: string(body)})
		case p.InlineData != nil || p.FileData != nil:
			img, note := c.filePart(p)
			if img != nil {
				images = append(images, *img)
			}
			addText(note)
		default:
			addText(p.Text)
		}
	}

	var out []oaMessage
	if len(calls) > 0 {
		msg := oaMessage{Role: "assistant", ToolCalls: calls}
		if text.Len() > 0 {
			msg.Content = text.String()
		}
		return append(out, msg)
	}
	out = append(out, results...)
	if text.Len() == 0 && len(images) == 0 {
		return out
	}
	if content.Role == genai.RoleModel {
		if text.Len() > 0 {
			out = append(out, oaMessage{Role: "assistant", Content: text.String()})
		}
		return out
	}
	if len(images) == 0 {
		return append(out, oaMessage{Role: "user", Content: text.String()})
	}
	parts := []oaPart{}
	if text.Len() > 0 {
		parts = append(parts, oaPart{Type: "text", Text: text.String()})
	}
	return append(out, oaMessage{Role: "user", Content: append(parts, images...)})
}

func subqRetryable(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}

// subqCall sends one request body, retrying transient failures.
func subqCall(ctx context.Context, be *oaBackend, body []byte, status func(string), thoughts *thoughtStreamer) (*oaResponse, error) {
	var last error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			gap := subqRetryGaps[attempt-1]
			log.Printf("[%s] retry %d in %s: %v", be.Label, attempt, gap, last)
			if status != nil {
				status(fmt.Sprintf("⏳ %s failed. Retry %d/%d in %s…", be.Label, attempt, len(subqRetryGaps), gap))
			}
			select {
			case <-time.After(gap):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := foundryTake(be); err != nil { // foundry (temporary): every upstream request, retries included
			return nil, err
		}
		thoughts.reset() // a retry streams its thoughts from the start
		out, code, err := subqOnce(ctx, be, body, thoughts)
		if err == nil {
			return out, nil
		}
		last = err
		if ctx.Err() != nil || attempt >= len(subqRetryGaps) || (code != 0 && !subqRetryable(code)) {
			return nil, last
		}
	}
}

func subqOnce(ctx context.Context, be *oaBackend, body []byte, thoughts *thoughtStreamer) (*oaResponse, int, error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, be.URL, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	hreq.Header.Set("Authorization", "Bearer "+be.APIKey)
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := subqHTTP.Do(hreq)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		out, err := readOASSE(io.LimitReader(resp.Body, 32<<20), thoughts.push)
		thoughts.flush()
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", strings.ToLower(be.Label), err)
		}
		return out, resp.StatusCode, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, 0, err
	}
	var out oaResponse
	jerr := json.Unmarshal(raw, &out)
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(truncateString(string(raw), 300))
		if jerr == nil && out.Error != nil && out.Error.Message != "" {
			msg = out.Error.Message
		}
		return nil, resp.StatusCode, fmt.Errorf("%s %d: %s", strings.ToLower(be.Label), resp.StatusCode, msg)
	}
	if jerr != nil {
		return nil, 0, fmt.Errorf("%s: bad response: %w", strings.ToLower(be.Label), jerr)
	}
	if len(out.Choices) == 0 {
		return nil, 0, fmt.Errorf("%s: no choices in response", strings.ToLower(be.Label))
	}
	return &out, resp.StatusCode, nil
}

// runSubqTurn answers m with Subq, editing placeholder into the reply.
func runSubqTurn(m *telegram.NewMessage, query, followUp string, placeholder *telegram.NewMessage) error {
	return runOATurn(subqBackend(), m, query, followUp, placeholder)
}

// runOATurn answers m with the given OpenAI-compatible backend.
func runOATurn(be *oaBackend, m *telegram.NewMessage, query, followUp string, placeholder *telegram.NewMessage) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	prog := newProgress(placeholder)
	contents, tr, err := buildDynamicTurns(ctx, m, query, be.Key, prog)
	if err != nil {
		log.Printf("[%s] Failed to build turns: %v", be.Label, err)
		editFinal(placeholder, "❌ Couldn't load chat context.")
		return nil
	}
	tl := &turnLog{}
	defer func() { tr.commit(m.ID, placeholder.ID, tl) }()
	if followUp != "" {
		note := userText(followUp)
		contents = append(contents, note)
		tl.add(note)
	}
	prog.step("Thinking")

	start := time.Now()
	text, usage, err := subqLoop(ctx, be, contents, tr, tl, m.ChatID(), m.ID, placeholder, m.SenderID(), m.IsPrivate())
	usage.Elapsed = time.Since(start)
	go postAIUsageLog(m, query, usage, err)
	if err != nil {
		log.Printf("[%s] error: %v", be.Label, err)
		if t, ok := foundryErrText(err); ok { // foundry (temporary)
			editFinal(placeholder, t)
			return nil
		}
		editFinal(placeholder, fmt.Sprintf("❌ %s failed: `%s`", be.Label, truncateString(err.Error(), 180)))
		return nil
	}
	if strings.TrimSpace(text) == "" {
		// The model finished by delivering a file or message itself.
		placeholder.Delete()
		return nil
	}
	return sendLargeResponse(m, placeholder, text)
}

// subqLoop runs the tool loop. Each step is recorded as Gemini-shaped content
// in tl and sent through the same converter as the history, so what the next
// request rebuilds from the transcript matches what was sent here byte for byte.
func subqLoop(ctx context.Context, be *oaBackend, contents []*genai.Content, tr *transcript, tl *turnLog, chatID int64, msgID int32, placeholder *telegram.NewMessage, userID int64, private bool) (string, usageAcc, error) {
	usage := usageAcc{Model: be.Model}

	beginBrowserTurn(private, chatID, userID)
	defer endBrowserTurn(private, chatID, userID)

	conv := &subqConv{ctx: ctx, t: tr}
	messages := []oaMessage{{Role: "system", Content: SYSTEM_PROMPT + fmt.Sprintf(subqPromptNote, be.Label)}}
	for _, c := range contents {
		messages = append(messages, conv.convert(c)...)
	}
	push := func(c *genai.Content) {
		tl.add(c)
		messages = append(messages, conv.convert(c)...)
	}
	req := &oaRequest{Model: be.Model}
	prefs := LoadThinkingPrefsFor(be.Key)
	usage.Thinking, usage.Stream = prefs.Level, prefs.Stream
	req.ReasoningEffort = oaReasoningEffort(be.Key, prefs.Level)
	if prefs.Stream {
		req.Stream = true
		req.StreamOptions = &oaStreamOptions{IncludeUsage: true}
	}
	pol := foundryPolicy(be, chatID, userID, private) // foundry (temporary)

	status := func(s string) { editStatus(placeholder, s) }
	var final strings.Builder
	var toolsUsed []string
	delivered, nudged := false, false

	for i := 0; i < pol.steps; i++ {
		req.Tools = pol.tools(i)
		req.Messages = messages
		if nudged && i > 0 {
			// The nudge is for this request only; it never enters the transcript.
			req.Messages = append(append([]oaMessage{}, messages...), oaMessage{Role: "user", Content: emptyNudge.Parts[0].Text})
		}
		body, err := json.Marshal(req)
		if err != nil {
			return "", usage, err
		}
		log.Printf("[%s] iteration %d, messages=%d model=%s effort=%q stream=%v %s", be.Label, i+1, len(req.Messages), req.Model, req.ReasoningEffort, req.Stream, tr.prefixReport(req.Messages, body))
		thoughts := &thoughtStreamer{msg: placeholder, enabled: prefs.Stream}
		resp, err := subqCall(ctx, be, body, status, thoughts)
		if err != nil {
			if final.Len() > 0 || delivered {
				break
			}
			return "", usage, err
		}
		u := resp.Usage
		log.Printf("[%s] usage: prompt=%d cached=%d", be.Label, u.PromptTokens, u.PromptTokensDetails.CachedTokens)
		usage.add(&genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:        u.PromptTokens,
			CachedContentTokenCount: u.PromptTokensDetails.CachedTokens,
			CandidatesTokenCount:    u.CompletionTokens - u.CompletionTokensDetails.ReasoningTokens,
			ThoughtsTokenCount:      u.CompletionTokensDetails.ReasoningTokens,
			TotalTokenCount:         u.TotalTokens,
		})
		if resp.Model != "" {
			usage.Version = resp.Model
		}

		msg := resp.Choices[0].Message
		content := ""
		if msg.Content != nil {
			content = *msg.Content
		}
		if strings.TrimSpace(content) == "" && len(msg.ToolCalls) == 0 {
			if delivered || final.Len() > 0 {
				break
			}
			if nudged {
				return "", usage, errSubqEmpty
			}
			nudged = true
			continue
		}
		nudged = false

		var parts []*genai.Part
		if content != "" {
			parts = append(parts, &genai.Part{Text: content})
		}
		type call struct {
			fc  *genai.FunctionCall
			bad string
		}
		var calls []call
		for _, tc := range msg.ToolCalls {
			c := call{fc: &genai.FunctionCall{Name: tc.Function.Name, Args: map[string]any{}}}
			if raw := strings.TrimSpace(tc.Function.Arguments); raw != "" {
				if err := json.Unmarshal([]byte(raw), &c.fc.Args); err != nil {
					c.bad = "arguments were not valid JSON: " + err.Error()
					c.fc.Args = map[string]any{}
				}
			}
			if c.bad == "" && !pol.allow(c.fc.Name) { // foundry (temporary)
				c.bad = "this tool is not available to you"
			}
			calls = append(calls, c)
			parts = append(parts, &genai.Part{FunctionCall: c.fc})
		}
		push(&genai.Content{Role: genai.RoleModel, Parts: parts})
		if answer := stripStatusNoise(content); answer != "" {
			if final.Len() > 0 {
				final.WriteString("\n")
			}
			final.WriteString(answer)
		}
		if len(calls) == 0 {
			break
		}

		var results, attached []*genai.Part
		delivered = false
		tl.called(len(calls))
		for _, c := range calls {
			status(toolStatus(c.fc.Name))
			toolsUsed = append(toolsUsed, c.fc.Name)
			pub := map[string]any{"success": false, "error": c.bad}
			if c.bad == "" {
				log.Printf("[%s] Function call: %s with args: %v", be.Label, c.fc.Name, c.fc.Args)
				var attach []*genai.Part
				var done bool
				pub, attach, done = runToolCall(ctx, c.fc, nil, chatID, msgID, userID, private, &usage)
				attached = append(attached, attach...)
				if done {
					delivered = true
				}
			}
			results = append(results, &genai.Part{FunctionResponse: &genai.FunctionResponse{Name: c.fc.Name, Response: pub}})
		}
		push(&genai.Content{Role: genai.RoleUser, Parts: results})
		if len(attached) > 0 {
			push(&genai.Content{Role: genai.RoleUser, Parts: append([]*genai.Part{{Text: "[Files loaded by the tool call above]"}}, attached...)})
		}
	}

	out := strings.TrimSpace(final.String())
	if out == "" && !delivered {
		if len(toolsUsed) == 0 {
			return "", usage, errSubqEmpty
		}
		out = fmt.Sprintf("😮‍💨 ran out of steps mid-task (used: `%s`). reply \"continue\" and i'll pick it up.", strings.Join(dedupe(toolsUsed), "`, `"))
	}
	return out, usage, nil
}
