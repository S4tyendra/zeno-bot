package aichat

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/amarnathcjd/gogram/telegram"
)

const asMediaData = "asmedia"

// IsVideoFile reports whether name is a video Telegram can play inline.
func IsVideoFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mov", ".webm", ".mkv", ".m4v":
		return true
	}
	return false
}

// IsPhotoFile reports whether name is an image Telegram can show as a photo.
func IsPhotoFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

// MediaButton is the "Send as media" keyboard for an image or video sent as a
// document. It is nil for every other file.
func MediaButton(name string) telegram.ReplyMarkup {
	if !IsPhotoFile(name) && !IsVideoFile(name) {
		return nil
	}
	return telegram.InlineDataGrid(1, "🖼 Send as media", asMediaData)
}

// SendDocument sends a file as a document, never as a compressed photo or
// video. Images and videos get a button that re-sends them as normal media.
func SendDocument(chatID any, filePath string, opts *telegram.MediaOptions) (*telegram.NewMessage, error) {
	o := telegram.MediaOptions{}
	if opts != nil {
		o = *opts
	}
	o.ForceDocument = true
	name := o.FileName
	if name == "" {
		name = filePath
	}
	if o.ReplyMarkup == nil {
		if btn := MediaButton(name); btn != nil {
			o.ReplyMarkup = btn
		}
	}
	return botClient.SendMedia(chatID, filePath, &o)
}

var asMediaBusy sync.Map // "chat:msg" -> true while a re-send is running

// handleAsMedia downloads the document under the button and uploads it again
// as a normal photo or video, replying to the document.
func handleAsMedia(cb *telegram.CallbackQuery) error {
	msg, err := cb.GetMessage()
	if err != nil || msg.Media() == nil {
		cb.Answer("That file is gone.", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	key := fmt.Sprintf("%d:%d", msg.ChatID(), msg.ID)
	if _, busy := asMediaBusy.LoadOrStore(key, true); busy {
		cb.Answer("Already uploading it.")
		return nil
	}
	cb.Answer("Uploading as media…")

	go func() {
		defer asMediaBusy.Delete(key)
		fail := func(what string, err error) {
			log.Printf("[AiChat] send as media %s: %s: %v", key, what, err)
			msg.Reply(fmt.Sprintf("❌ Couldn't send as media: `%s`", truncateString(err.Error(), 180)), &telegram.SendOptions{ParseMode: "Markdown"})
		}

		name := historyFileName(msg)
		dir, err := os.MkdirTemp("", "asmedia-*")
		if err != nil {
			fail("tempdir", err)
			return
		}
		defer os.RemoveAll(dir)
		path, err := botClient.DownloadMedia(msg.Media(), &telegram.DownloadOptions{FileName: filepath.Join(dir, gcsSafeName(name))})
		if err != nil {
			fail("download", err)
			return
		}

		opts := &telegram.MediaOptions{ReplyID: msg.ID}
		if IsVideoFile(path) {
			opts.Attributes = []telegram.DocumentAttribute{&telegram.DocumentAttributeVideo{SupportsStreaming: true}}
		}
		if _, err := botClient.SendMedia(msg.ChatID(), path, opts); err != nil {
			fail("upload", err)
		}
	}()
	return nil
}

// executeWebSearch hands the query to the research agent and returns what it found.
func executeWebSearch(args map[string]any, chatID int64) map[string]any {
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return map[string]any{"success": false, "error": "query is required"}
	}
	if WebSearch == nil {
		return map[string]any{"success": false, "error": "web search is not configured on this bot. Use the browser tool's search action instead."}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	log.Printf("[AiChat] web_search: %s", truncateString(query, 200))
	text, err := WebSearch(ctx, chatID, query)
	if err != nil {
		log.Printf("[AiChat] web_search failed: %v", err)
		return map[string]any{"success": false, "error": err.Error()}
	}
	runes := []rune(text)
	const max = 16000
	if len(runes) > max {
		text = string(runes[:max]) + "\n…(truncated)"
	}
	return map[string]any{"success": true, "query": query, "results": text}
}
