package openrouter

import "github.com/flexprice/flexprice/internal/ee/agents/providers/chat"

// request is a chat request with OpenRouter's provider routing, which no other provider takes.
type request struct {
	*chat.Request
	Provider *Provider `json:"provider,omitempty"`
}

type Provider struct {
	DataCollection    string `json:"data_collection,omitempty"`
	ZDR               *bool  `json:"zdr,omitempty"`
	RequireParameters bool   `json:"require_parameters,omitempty"`
}
