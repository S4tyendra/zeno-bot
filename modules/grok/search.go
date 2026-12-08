package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"zeno/modules/aichat"
)

// Web search for the other models rides on the same webhook as /grok. The
// request has the usual shape with a prompt that asks for search results, so
// the automation needs no change: it answers on reply_url like always, and
// handleReply hands an answer with a search id to the waiting tool call
// instead of posting it to Telegram.

const (
	searchPrefix  = "ws-"
	searchTimeout = 4 * time.Minute
)

var searches sync.Map // id -> chan string

const searchPrompt = `You are the web search backend for another AI assistant. No person reads your reply; it is passed to that assistant as the result of a tool call.

Research this on the live web like a professional researcher. Run as many searches as it takes, open the pages that matter, prefer primary and recent sources, and cross-check anything that sources disagree on.

Query: %s

Today is %s.

Send exactly one reply, text only, no files, in this layout:

SUMMARY
The answer in a few tight paragraphs, with the dates, numbers and names that matter. Say plainly what is unconfirmed or disputed.

RESULTS
1. Title — URL
   What this page says that is relevant, in one or two lines. Include its publication date when it has one.
2. ...

Give 5 to 10 results, the most useful first. Use the full real URLs you opened and never invent one. If you find nothing reliable, say so in SUMMARY.`

// searchWeb asks Grok to research query and waits for its callback.
func searchWeb(ctx context.Context, chatID int64, query string) (string, error) {
	if !configured() {
		return "", errors.New("web search is not configured")
	}
	id := searchPrefix + uuid.NewString()
	ch := make(chan string, 1)
	searches.Store(id, ch)
	// Keep the id known for a while after we stop waiting so a late callback is acknowledged, not rejected.
	defer time.AfterFunc(10*time.Minute, func() { searches.Delete(id) })

	now := time.Now().In(time.FixedZone("IST", 5*3600+1800))
	out := outRequest{
		ID:       id,
		Prompt:   fmt.Sprintf(searchPrompt, query, now.Format("Monday, 2 January 2006")),
		ReplyURL: ReplyURL(),
		From:     "Zeno web_search tool",
		ChatID:   chatID,
		Memories: []aichat.UserMemories{},
		Message: aichat.HistoryEntry{
			Role:    "user",
			User:    "Zeno web_search tool",
			TimeIST: now.Format("2006-01-02 15:04:05"),
			Text:    query,
			Current: true,
		},
	}
	body, _ := json.Marshal(out)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+webhookToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("search webhook: %w", err)
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("search webhook: %s %s", resp.Status, strings.TrimSpace(string(snippet)))
	}

	timer := time.NewTimer(searchTimeout)
	defer timer.Stop()
	select {
	case text := <-ch:
		return text, nil
	case <-timer.C:
		return "", fmt.Errorf("web search timed out after %s", searchTimeout)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// deliverSearch routes a callback that answers a search. It reports whether
// id was a search id at all; those never go to a chat.
func deliverSearch(id, text string, files []localFile) bool {
	if !strings.HasPrefix(id, searchPrefix) {
		return false
	}
	v, ok := searches.Load(id)
	if !ok {
		return true
	}
	text = strings.TrimSpace(text)
	if len(files) > 0 {
		var names []string
		for _, f := range files {
			names = append(names, f.name)
		}
		text = strings.TrimSpace(text + "\n\n(Files were attached but are not passed on: " + strings.Join(names, ", ") + ")")
	}
	if text == "" {
		return true
	}
	select {
	case v.(chan string) <- text:
	default: // the first answer already went through
	}
	return true
}
