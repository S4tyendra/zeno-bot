package aichat

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"zeno/config"
	"zeno/db"
)

// Thinking preferences are kept per model (the provider keys of /ask: gemini,
// subq, deepseek, kimi). Older builds stored one global ThinkingPrefs under
// the "thinking" setting and only Gemini read it, so it stays the fallback for
// Gemini until Gemini gets its own entry.

const (
	thinkingSettingKey = "thinking"        // legacy: one ThinkingPrefs, Gemini only
	thinkingModelsKey  = "thinking_models" // map[provider]ThinkingPrefs
)

type ThinkingPrefs struct {
	Level  string `json:"level"`
	Stream bool   `json:"stream"`
}

type thinkingStore struct {
	models map[string]ThinkingPrefs
	legacy *ThinkingPrefs
}

var (
	thinkingMu    sync.Mutex
	thinkingCache thinkingStore
	thinkingExp   time.Time
)

// resolveThinking picks the prefs for provider from the stored settings.
func resolveThinking(st thinkingStore, provider string) ThinkingPrefs {
	if p, ok := st.models[provider]; ok {
		return p
	}
	if provider == ProviderGemini && st.legacy != nil {
		return *st.legacy
	}
	return ThinkingPrefs{}
}

func loadThinkingStore() thinkingStore {
	thinkingMu.Lock()
	defer thinkingMu.Unlock()
	if time.Now().Before(thinkingExp) {
		return thinkingCache
	}
	st := thinkingStore{models: map[string]ThinkingPrefs{}}
	var models map[string]ThinkingPrefs
	if err := db.GetSetting(context.Background(), thinkingModelsKey, &models); err == nil && models != nil {
		st.models = models
	}
	var legacy ThinkingPrefs
	if err := db.GetSetting(context.Background(), thinkingSettingKey, &legacy); err == nil {
		st.legacy = &legacy
	}
	thinkingCache = st
	thinkingExp = time.Now().Add(15 * time.Second)
	return st
}

// LoadThinkingPrefsFor returns the thinking prefs of one provider.
func LoadThinkingPrefsFor(provider string) ThinkingPrefs {
	return resolveThinking(loadThinkingStore(), provider)
}

// LoadThinkingPrefs returns Gemini's prefs (the Gemini and lite paths).
func LoadThinkingPrefs() ThinkingPrefs { return LoadThinkingPrefsFor(ProviderGemini) }

func saveThinkingFor(provider string, edit func(*ThinkingPrefs)) (ThinkingPrefs, error) {
	st := loadThinkingStore()
	models := make(map[string]ThinkingPrefs, len(st.models)+1)
	for k, v := range st.models {
		models[k] = v
	}
	p := resolveThinking(st, provider)
	edit(&p)
	models[provider] = p
	if err := db.SetSetting(context.Background(), thinkingModelsKey, models); err != nil {
		return p, err
	}
	thinkingMu.Lock()
	thinkingCache = thinkingStore{models: models, legacy: st.legacy}
	thinkingExp = time.Now().Add(15 * time.Second)
	thinkingMu.Unlock()
	return p, nil
}

// SaveThinkingLevelFor stores level for provider. "default" clears it, so the
// model's own default applies.
func SaveThinkingLevelFor(provider, level string) (ThinkingPrefs, error) {
	if !IsThinkingProvider(provider) {
		return ThinkingPrefs{}, fmt.Errorf("unknown model %q", provider)
	}
	lvl := ""
	if !isDefaultLevel(level) {
		if lvl = normalizeLevelName(level); lvl == "" {
			return ThinkingPrefs{}, errInvalidThinking
		}
	}
	return saveThinkingFor(provider, func(p *ThinkingPrefs) { p.Level = lvl })
}

// SaveThinkStreamFor turns live thought streaming on or off for provider.
func SaveThinkStreamFor(provider string, on bool) (ThinkingPrefs, error) {
	if !IsThinkingProvider(provider) {
		return ThinkingPrefs{}, fmt.Errorf("unknown model %q", provider)
	}
	return saveThinkingFor(provider, func(p *ThinkingPrefs) { p.Stream = on })
}

func isDefaultLevel(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "default", "auto", "reset", "clear":
		return true
	}
	return false
}

// NormalizeThinkingLevel validates a /setthinking argument. It returns the
// stored form ("" for default) and whether it is valid.
func NormalizeThinkingLevel(s string) (string, bool) {
	if isDefaultLevel(s) {
		return "", true
	}
	l := normalizeLevelName(s)
	return l, l != ""
}

// ThinkingProviders lists the models whose thinking can be set, in /ask order.
func ThinkingProviders() []string {
	var out []string
	for _, k := range availableProviders() {
		if IsThinkingProvider(k) {
			out = append(out, k)
		}
	}
	return out
}

// IsThinkingProvider reports whether key is a configured model with thinking settings.
func IsThinkingProvider(key string) bool {
	switch key {
	case ProviderGemini:
		return true
	case ProviderSubq:
		return config.SubqAPIKey != ""
	}
	return foundryBackend(key) != nil // foundry (temporary)
}

// ProviderLabel is the display name of a provider key.
func ProviderLabel(key string) string { return providerLabel(key) }

// oaReasoningEffort maps a stored level to the reasoning_effort value the
// provider accepts ("" = leave the parameter out). Verified live on 2026-12-11:
//   - DeepSeek-V4.1-Flash (Azure Foundry): none|low|high|max only (minimal and
//     medium are rejected); with no parameter it does not think at all.
//   - Kimi-K3.1-Pro (Azure Foundry): none|minimal|low|medium|high|max; thinks by default.
//   - Subq: minimal|low|medium|high|max; "none" is rejected (thinking can't be disabled).
func oaReasoningEffort(provider, level string) string {
	l := normalizeLevelName(level)
	if l == "" {
		return ""
	}
	switch provider {
	case ProviderDeepSeek:
		switch l {
		case "off":
			return "none"
		case "minimal", "low":
			return "low"
		case "medium", "high":
			return "high"
		case "max":
			return "max"
		}
	case ProviderKimi:
		if l == "off" {
			return "none"
		}
		return l
	case ProviderSubq:
		if l == "off" {
			return "minimal"
		}
		return l
	}
	return ""
}

// ThinkingEffective describes what a stored level does on provider.
func ThinkingEffective(provider, level string) string {
	if provider == ProviderGemini {
		return EffectiveThinkingLevel(db.GetRuntimeModel("default", config.DefaultModel), level)
	}
	eff := oaReasoningEffort(provider, level)
	if eff == "" {
		return "model default (" + oaDefaultNote(provider) + ")"
	}
	return "reasoning_effort=" + eff
}

func oaDefaultNote(provider string) string {
	switch provider {
	case ProviderDeepSeek:
		return "no thinking"
	case ProviderKimi, ProviderSubq:
		return "thinks"
	}
	return "unknown"
}

// ThinkingNote explains how provider treats levels and streaming.
func ThinkingNote(provider string) string {
	switch provider {
	case ProviderGemini:
		return "Gemini 3 thinking levels; stream shows thought summaries."
	case ProviderDeepSeek:
		return "DeepSeek accepts none/low/high/max: minimal→low, medium→high, off→none. Without a level it doesn't think."
	case ProviderKimi:
		return "Kimi accepts every level; off→none. Thinks by default."
	case ProviderSubq:
		return "Subq can't disable thinking: off→minimal."
	}
	return ""
}

// thinkingQuoteMax bounds the thought text shown in the progress message.
// Telegram caps a message at 4096 characters.
const thinkingQuoteMax = 3500

// renderThinkingHTML renders thoughts as Telegram HTML: a heading line and the
// thought text inside a collapsed (expandable) blockquote. Everything from the
// model is escaped, so <, > and & in thoughts can't break the markup.
func renderThinkingHTML(thoughts string) string {
	heading, _ := parseThoughtHeading(thoughts)
	body := strings.TrimSpace(thoughts)
	if heading == "" {
		heading = "Thinking…"
	}
	if r := []rune(body); len(r) > thinkingQuoteMax {
		body = "…" + strings.TrimLeft(string(r[len(r)-thinkingQuoteMax:]), " \n")
	}
	out := "💭 <b>" + tgEscapeHTML(heading) + "</b>"
	if body != "" {
		out += "\n<blockquote expandable>" + tgEscapeHTML(body) + "</blockquote>"
	}
	return out
}

// tgEscape escapes text for Telegram HTML. Only &, < and > need it, and
// gogram's parser does not decode numeric entities such as &#34;, so
// html.EscapeString would show them literally.
var tgEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func tgEscapeHTML(s string) string { return tgEscape.Replace(s) }
