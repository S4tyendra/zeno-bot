package aichat

import (
	"strings"

	"zeno/config"
)

// TEMPORARY: DeepSeek and Kimi served from Azure AI Foundry on free credits.
// Both reuse the Subq OpenAI-compatible loop, transcript cache and tools; this
// file only describes the two backends. Unset FOUNDRY_API_KEY to disable them,
// or delete this file, config/foundry.go and the "foundry (temporary)" hook
// lines (grep -rn foundry modules config) to remove them for good.

const (
	ProviderDeepSeek = "deepseek"
	ProviderKimi     = "kimi"
)

// foundryBackend returns the backend for key, or nil if key is not a Foundry
// model or Foundry is not configured.
func foundryBackend(key string) *oaBackend {
	if config.FoundryAPIKey == "" {
		return nil
	}
	be := &oaBackend{Key: key, URL: config.FoundryBaseURL, APIKey: config.FoundryAPIKey}
	switch key {
	case ProviderDeepSeek:
		be.Label, be.Model = "DeepSeek", config.FoundryDeepSeekModel
	case ProviderKimi:
		be.Label, be.Model = "Kimi", config.FoundryKimiModel
	default:
		return nil
	}
	return be
}

// foundryProviders lists the Foundry picker buttons, in order.
func foundryProviders() []string {
	if config.FoundryAPIKey == "" {
		return nil
	}
	return []string{ProviderDeepSeek, ProviderKimi}
}

func foundryLabel(key string) string {
	if be := foundryBackend(key); be != nil {
		return be.Label
	}
	return ""
}

// foundryModel is the model name that keys the transcript cache for key.
func foundryModel(key string) string {
	if be := foundryBackend(key); be != nil {
		return be.Model
	}
	return ""
}

// foundryJunk marks this backend's status messages as noise in the history.
func foundryJunk(t string) bool {
	for _, l := range []string{"DeepSeek", "Kimi"} {
		if strings.HasPrefix(t, "❌ "+l+" failed") || strings.HasPrefix(t, "⏳ "+l) {
			return true
		}
	}
	return false
}
