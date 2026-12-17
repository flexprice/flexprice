package openai

import "time"

const (
	ProviderName = "openai"

	defaultBaseURL = "https://api.openai.com/v1"
	defaultTimeout = 300 * time.Second

	chatCompletionsEndpoint = "/chat/completions"

	// modelPrefix is the vendor prefix OpenRouter puts on OpenAI's model names; OpenAI names them without it.
	modelPrefix = "openai/"
	// insufficientQuota is the error code of a 429 from an account without credit, which retrying cannot fix.
	insufficientQuota = `"insufficient_quota"`
)
