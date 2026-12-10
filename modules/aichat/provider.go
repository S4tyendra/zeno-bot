package aichat

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"github.com/amarnathcjd/gogram/telegram"

	"zeno/config"
)

const (
	ProviderGrok   = "grok"
	ProviderGemini = "gemini"
	ProviderSubq   = "subq"

	pickPrefix = "aip:"
	pickText   = "Who should answer this?"
)

// ProviderFunc answers m. query is the user's text without the trigger, and
// status is the bot message to edit into the reply.
type ProviderFunc func(m *telegram.NewMessage, query string, status *telegram.NewMessage)

var (
	extraProviders sync.Map // key -> ProviderFunc, registered by other modules
	pickClaims     sync.Map // "chat:statusMsg" -> true, so a double tap runs once
	turnProviders  sync.Map // "chat:userMsg" -> provider that answered it
)

// RegisterProvider adds a backend to the picker (used by the grok module,
// which this package cannot import).
func RegisterProvider(key string, fn ProviderFunc) {
	extraProviders.Store(key, fn)
}

// WebSearch runs a live web search and returns the findings as text. The grok
// module sets it when its webhook is configured.
var WebSearch func(ctx context.Context, chatID int64, query string) (string, error)

func turnProvider(chatID int64, msgID int32) string {
	if v, ok := turnProviders.Load(fmt.Sprintf("%d:%d", chatID, msgID)); ok {
		return v.(string)
	}
	return ProviderGemini
}

func providerLabel(key string) string {
	switch key {
	case ProviderGrok:
		return "Grok"
	case ProviderSubq:
		return "Subq"
	}
	if l := foundryLabel(key); l != "" { // foundry (temporary)
		return l
	}
	return "Gemini"
}

// availableProviders lists the backends that can answer right now, in button order.
func availableProviders() []string {
	var out []string
	if _, ok := extraProviders.Load(ProviderGrok); ok {
		out = append(out, ProviderGrok)
	}
	out = append(out, ProviderGemini)
	if config.SubqAPIKey != "" {
		out = append(out, ProviderSubq)
	}
	out = append(out, foundryProviders()...) // foundry (temporary)
	return out
}

// offerProviders replies to m with one button per backend. With a single
// backend there is nothing to choose, so it just answers.
func offerProviders(m *telegram.NewMessage, query string) error {
	avail := availableProviders()
	if len(avail) == 1 {
		return runAITurn(m, query, "")
	}
	var pairs []string
	for _, key := range avail {
		pairs = append(pairs, providerLabel(key), fmt.Sprintf("%s%s:%d", pickPrefix, key, m.ID))
	}
	if _, err := m.Reply(pickText, &telegram.SendOptions{ReplyMarkup: telegram.InlineDataGrid(len(avail), pairs...)}); err != nil {
		log.Printf("[AiChat] Failed to send provider picker: %v", err)
	}
	return nil
}

// queryFor strips the trigger (command, @ask, or a mention of the bot) from m's text.
func queryFor(m *telegram.NewMessage) string {
	text := m.Text()
	if strings.HasPrefix(text, "/") {
		return strings.TrimSpace(m.Args())
	}
	text = askPattern.ReplaceAllString(text, "")
	if botUsername != "" {
		want := "@" + strings.ToLower(botUsername)
		if i := strings.Index(strings.ToLower(text), want); i >= 0 {
			text = text[:i] + text[i+len(want):]
		}
	}
	return strings.TrimSpace(text)
}

// handlePick runs the backend the user tapped. The button carries the id of
// the message being answered, so nothing is kept in memory between the
// question and the tap.
func handlePick(cb *telegram.CallbackQuery) error {
	parts := strings.Split(strings.TrimPrefix(cb.DataString(), pickPrefix), ":")
	if len(parts) != 2 {
		cb.Answer("Invalid choice", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	key := parts[0]
	origID, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		cb.Answer("Invalid choice", &telegram.CallbackOptions{Alert: true})
		return nil
	}

	status, err := cb.GetMessage()
	if err != nil {
		cb.Answer("Couldn't load this message, ask again.", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	chatID := status.ChatID()
	orig, err := botClient.GetMessageByID(chatID, int32(origID))
	if err != nil || orig == nil {
		cb.Answer("The original message is gone.", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	// The asker picks; the admin (s4tyendra) can override and pick for anyone.
	if orig.SenderID() != cb.GetSenderID() && cb.GetSenderID() != adminUserID {
		cb.Answer("Only the person who asked can pick.", &telegram.CallbackOptions{Alert: true})
		return nil
	}

	var run ProviderFunc
	switch key {
	case ProviderGemini:
		run = func(m *telegram.NewMessage, q string, st *telegram.NewMessage) { runGeminiTurn(m, q, "", st) }
	case ProviderSubq:
		if config.SubqAPIKey != "" {
			run = func(m *telegram.NewMessage, q string, st *telegram.NewMessage) { runSubqTurn(m, q, "", st) }
		}
	default:
		if be := foundryBackend(key); be != nil { // foundry (temporary)
			run = func(m *telegram.NewMessage, q string, st *telegram.NewMessage) { runOATurn(be, m, q, "", st) }
		} else if v, ok := extraProviders.Load(key); ok {
			run = v.(ProviderFunc)
		}
	}
	if run == nil {
		cb.Answer(providerLabel(key)+" is not configured.", &telegram.CallbackOptions{Alert: true})
		return nil
	}

	if _, taken := pickClaims.LoadOrStore(fmt.Sprintf("%d:%d", chatID, status.ID), true); taken {
		cb.Answer("Already on it.")
		return nil
	}
	cb.Answer(providerLabel(key))
	turnProviders.Store(fmt.Sprintf("%d:%d", chatID, orig.ID), key)
	// Editing the text also drops the buttons.
	if _, err := status.Edit("..."); err != nil {
		log.Printf("[AiChat] picker edit failed: %v", err)
	}
	log.Printf("[AiChat] %s picked for msg %d in chat %d", key, orig.ID, chatID)
	go run(orig, queryFor(orig), status)
	return nil
}
