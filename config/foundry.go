package config

import (
	"os"
	"strings"
)

// TEMPORARY: Azure AI Foundry models (DeepSeek + Kimi), running on free credits.
// To remove: unset FOUNDRY_API_KEY (both models vanish from the picker), or
// revert the commit that added this file and modules/aichat/foundry.go.
var (
	FoundryAPIKey        string
	FoundryBaseURL       string
	FoundryDeepSeekModel string
	FoundryKimiModel     string
)

func loadFoundry() {
	FoundryAPIKey = strings.TrimSpace(os.Getenv("FOUNDRY_API_KEY"))
	FoundryBaseURL = strings.TrimSpace(os.Getenv("FOUNDRY_BASE_URL"))
	if FoundryBaseURL == "" {
		FoundryBaseURL = "https://aixwegwt.services.ai.azure.com/openai/v1/chat/completions"
	}
	FoundryDeepSeekModel = strings.TrimSpace(os.Getenv("FOUNDRY_DEEPSEEK_MODEL"))
	if FoundryDeepSeekModel == "" {
		FoundryDeepSeekModel = "DeepSeek-V4.1-Flash-1017"
	}
	FoundryKimiModel = strings.TrimSpace(os.Getenv("FOUNDRY_KIMI_MODEL"))
	if FoundryKimiModel == "" {
		FoundryKimiModel = "Kimi-K3.1-Pro"
	}
}
