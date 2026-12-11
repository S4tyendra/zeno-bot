package aichat

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// OpenAI-compatible SSE streaming. DeepSeek and Kimi on Azure Foundry stream
// thoughts as choices[0].delta.reasoning_content; Subq uses delta.reasoning.
// Tool calls arrive as fragments keyed by index and are stitched together, and
// usage comes in a final chunk when stream_options.include_usage is set (Kimi
// also puts it on the finishing choice, so the last one seen wins).

type oaStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaUsage struct {
	PromptTokens        int32 `json:"prompt_tokens"`
	CompletionTokens    int32 `json:"completion_tokens"`
	TotalTokens         int32 `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int32 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int32 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type oaStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int     `json:"index"`
				ID       *string `json:"id"`
				Type     *string `json:"type"`
				Function struct {
					Name      *string `json:"name"`
					Arguments *string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string  `json:"finish_reason"`
		Usage        *oaUsage `json:"usage"`
	} `json:"choices"`
	Usage *oaUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// readOASSE reads a chat-completions event stream into one response. Every
// reasoning fragment is passed to onReasoning as it arrives.
func readOASSE(r io.Reader, onReasoning func(string)) (*oaResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)

	var content, reasoning strings.Builder
	sawContent := false
	type pending struct {
		id, typ, name string
		args          strings.Builder
	}
	calls := map[int]*pending{}
	out := &oaResponse{}
	finish := ""
	done := false

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			done = true
			break
		}
		var ch oaStreamChunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return nil, fmt.Errorf("bad stream chunk: %w", err)
		}
		if ch.Error != nil && ch.Error.Message != "" {
			return nil, fmt.Errorf("stream error: %s", ch.Error.Message)
		}
		if ch.Model != "" {
			out.Model = ch.Model
		}
		if ch.Usage != nil {
			out.Usage = *ch.Usage
		}
		for _, c := range ch.Choices {
			if c.Usage != nil {
				out.Usage = *c.Usage
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				finish = *c.FinishReason
			}
			d := c.Delta
			for _, rs := range []*string{d.ReasoningContent, d.Reasoning} {
				if rs != nil && *rs != "" {
					reasoning.WriteString(*rs)
					if onReasoning != nil {
						onReasoning(*rs)
					}
				}
			}
			if d.Content != nil {
				sawContent = true
				content.WriteString(*d.Content)
			}
			for _, tc := range d.ToolCalls {
				p := calls[tc.Index]
				if p == nil {
					p = &pending{}
					calls[tc.Index] = p
				}
				if tc.ID != nil && *tc.ID != "" {
					p.id = *tc.ID
				}
				if tc.Type != nil && *tc.Type != "" {
					p.typ = *tc.Type
				}
				if tc.Function.Name != nil && *tc.Function.Name != "" {
					p.name += *tc.Function.Name
				}
				if tc.Function.Arguments != nil {
					p.args.WriteString(*tc.Function.Arguments)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !done && finish == "" {
		return nil, fmt.Errorf("stream ended early")
	}

	var choice oaChoice
	choice.FinishReason = finish
	if sawContent || content.Len() > 0 {
		s := content.String()
		choice.Message.Content = &s
	}
	if reasoning.Len() > 0 {
		s := reasoning.String()
		choice.Message.ReasoningContent = &s
	}
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		p := calls[i]
		typ := p.typ
		if typ == "" {
			typ = "function"
		}
		choice.Message.ToolCalls = append(choice.Message.ToolCalls, oaToolCall{ID: p.id, Type: typ, Function: oaFunction{Name: p.name, Arguments: p.args.String()}})
	}
	out.Choices = []oaChoice{choice}
	return out, nil
}
