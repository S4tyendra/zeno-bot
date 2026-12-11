package admin

import (
	"fmt"
	"strings"

	"zeno/modules/aichat"

	"github.com/amarnathcjd/gogram/telegram"
)

// /setthinking and /thinkstream are per model. Without a model they ask which
// one with inline buttons (thinkPrefix callbacks); "/setthinking deepseek high"
// and "/thinkstream kimi on" apply directly.

const (
	thinkPrefix = "thk:"
	thinkAll    = "all"
)

var htmlOpts = &telegram.SendOptions{ParseMode: telegram.HTML}

var tgEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func esc(s string) string { return tgEsc.Replace(s) }

func levelLabel(l string) string {
	if l == "" {
		return "default"
	}
	return l
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func parseOnOff(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "true", "1", "enable", "yes":
		return true, true
	case "off", "false", "0", "disable", "no":
		return false, true
	}
	return false, false
}

// providerArg matches a model name typed by the user ("deepseek", "Kimi", "all").
func providerArg(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == thinkAll {
		return thinkAll, true
	}
	for _, k := range aichat.ThinkingProviders() {
		if s == k || s == strings.ToLower(aichat.ProviderLabel(k)) {
			return k, true
		}
	}
	return "", false
}

func thinkingTable() string {
	var b strings.Builder
	b.WriteString("🧠 <b>Thinking per model</b>\n")
	for _, k := range aichat.ThinkingProviders() {
		p := aichat.LoadThinkingPrefsFor(k)
		fmt.Fprintf(&b, "\n<b>%s</b>: level <code>%s</code> → %s · stream <code>%s</code>\n<i>%s</i>\n",
			esc(aichat.ProviderLabel(k)), levelLabel(p.Level), esc(aichat.ThinkingEffective(k, p.Level)), onOff(p.Stream), esc(aichat.ThinkingNote(k)))
	}
	return b.String()
}

const thinkingUsage = "\n<b>Usage</b>\n<code>/setthinking high</code> → pick the model\n<code>/setthinking deepseek high</code> → set directly\nLevels: <code>minimal</code> <code>low</code> <code>medium</code> <code>high</code> <code>max</code> <code>off</code> <code>default</code>\n<code>/thinkstream on|off</code> or <code>/thinkstream kimi on</code>"

// pickerFor builds the model buttons. kind is "l" (level) or "s" (stream).
func pickerFor(kind, value string) *telegram.ReplyInlineMarkup {
	var pairs []string
	for _, k := range aichat.ThinkingProviders() {
		p := aichat.LoadThinkingPrefsFor(k)
		cur := levelLabel(p.Level)
		if kind == "s" {
			cur = onOff(p.Stream)
		}
		pairs = append(pairs, fmt.Sprintf("%s · now %s", aichat.ProviderLabel(k), cur), thinkPrefix+kind+":"+k+":"+value)
	}
	pairs = append(pairs, "All models", thinkPrefix+kind+":"+thinkAll+":"+value)
	return telegram.InlineDataGrid(2, pairs...)
}

func handleSetThinking(m *telegram.NewMessage) error {
	if !isAdmin(m) {
		m.Reply("🚫 Not authorized.")
		return nil
	}
	args := strings.Fields(m.Args())
	switch len(args) {
	case 0:
		m.Reply(thinkingTable()+thinkingUsage, htmlOpts)
	case 1:
		lvl, ok := aichat.NormalizeThinkingLevel(args[0])
		if !ok {
			m.Reply("❌ Unknown level. Use minimal, low, medium, high, max, off or default.")
			return nil
		}
		m.Reply(fmt.Sprintf("🧠 Set thinking <code>%s</code> for which model?", levelLabel(lvl)),
			&telegram.SendOptions{ParseMode: telegram.HTML, ReplyMarkup: pickerFor("l", levelLabel(lvl))})
	default:
		key, ok := providerArg(args[0])
		if !ok {
			m.Reply(fmt.Sprintf("❌ Unknown model <code>%s</code>.\n%s", esc(args[0]), thinkingUsage), htmlOpts)
			return nil
		}
		m.Reply(applyLevel(key, args[1]), htmlOpts)
	}
	return nil
}

func handleGetThinking(m *telegram.NewMessage) error {
	if !isAdmin(m) {
		m.Reply("🚫 Not authorized.")
		return nil
	}
	m.Reply(thinkingTable(), htmlOpts)
	return nil
}

func handleThinkStream(m *telegram.NewMessage) error {
	if !isAdmin(m) {
		m.Reply("🚫 Not authorized.")
		return nil
	}
	args := strings.Fields(m.Args())
	switch len(args) {
	case 0:
		m.Reply(thinkingTable()+thinkingUsage, htmlOpts)
	case 1:
		on, ok := parseOnOff(args[0])
		if !ok {
			m.Reply("ℹ️ Usage: <code>/thinkstream on|off</code> or <code>/thinkstream deepseek on</code>", htmlOpts)
			return nil
		}
		m.Reply(fmt.Sprintf("💭 Thought streaming <b>%s</b> for which model?", onOff(on)),
			&telegram.SendOptions{ParseMode: telegram.HTML, ReplyMarkup: pickerFor("s", onOff(on))})
	default:
		key, ok := providerArg(args[0])
		if !ok {
			m.Reply(fmt.Sprintf("❌ Unknown model <code>%s</code>.\n%s", esc(args[0]), thinkingUsage), htmlOpts)
			return nil
		}
		m.Reply(applyStream(key, args[1]), htmlOpts)
	}
	return nil
}

func targets(key string) []string {
	if key == thinkAll {
		return aichat.ThinkingProviders()
	}
	return []string{key}
}

// applyLevel stores level for key (or every model) and describes the result.
func applyLevel(key, level string) string {
	if _, ok := aichat.NormalizeThinkingLevel(level); !ok {
		return "❌ Unknown level. Use minimal, low, medium, high, max, off or default."
	}
	var b strings.Builder
	for _, k := range targets(key) {
		p, err := aichat.SaveThinkingLevelFor(k, level)
		if err != nil {
			fmt.Fprintf(&b, "❌ %s: %s\n", esc(aichat.ProviderLabel(k)), esc(err.Error()))
			continue
		}
		fmt.Fprintf(&b, "✅ <b>%s</b> thinking → <code>%s</code> (%s)\n<i>%s</i>\n",
			esc(aichat.ProviderLabel(k)), levelLabel(p.Level), esc(aichat.ThinkingEffective(k, p.Level)), esc(aichat.ThinkingNote(k)))
	}
	return b.String()
}

func applyStream(key, value string) string {
	on, ok := parseOnOff(value)
	if !ok {
		return "❌ Use on or off."
	}
	var b strings.Builder
	for _, k := range targets(key) {
		if _, err := aichat.SaveThinkStreamFor(k, on); err != nil {
			fmt.Fprintf(&b, "❌ %s: %s\n", esc(aichat.ProviderLabel(k)), esc(err.Error()))
			continue
		}
		fmt.Fprintf(&b, "✅ <b>%s</b> thought streaming <b>%s</b>\n", esc(aichat.ProviderLabel(k)), onOff(on))
		if on {
			note := "thoughts stream live into a collapsed quote while it works"
			if k != aichat.ProviderGemini {
				p := aichat.LoadThinkingPrefsFor(k)
				if k == aichat.ProviderDeepSeek && p.Level == "" {
					note += " (DeepSeek only thinks once a level is set, e.g. <code>/setthinking deepseek high</code>)"
				}
			}
			fmt.Fprintf(&b, "<i>%s</i>\n", note)
		}
	}
	return b.String()
}

// handleThinkPick applies the model the admin tapped: thk:<l|s>:<model>:<value>.
func handleThinkPick(cb *telegram.CallbackQuery) error {
	if cb.GetSenderID() != adminUserID {
		cb.Answer("🚫 Not authorized.", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(cb.DataString(), thinkPrefix), ":")
	if len(parts) != 3 {
		cb.Answer("Invalid choice", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	kind, key, value := parts[0], parts[1], parts[2]
	if key != thinkAll && !aichat.IsThinkingProvider(key) {
		cb.Answer(aichat.ProviderLabel(key)+" is not configured.", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	var text string
	switch kind {
	case "l":
		text = applyLevel(key, value)
	case "s":
		text = applyStream(key, value)
	default:
		cb.Answer("Invalid choice", &telegram.CallbackOptions{Alert: true})
		return nil
	}
	cb.Answer("Saved")
	// Editing the text also drops the buttons.
	cb.Edit(text, htmlOpts)
	return nil
}
