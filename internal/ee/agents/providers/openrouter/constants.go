package openrouter

import "time"

const (
	ProviderName = "openrouter"

	defaultBaseURL = "https://openrouter.ai/api/v1"
	defaultTimeout = 300 * time.Second
	appTitle       = "Flexprice"

	chatCompletionsEndpoint = "/chat/completions"
)

const dataCollectionDeny = "deny"
