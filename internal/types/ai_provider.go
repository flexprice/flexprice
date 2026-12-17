package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

func (p AIProvider) Validate() error {
	allowed := []AIProvider{AIProviderOpenRouter, AIProviderOpenAI}
	if !lo.Contains(allowed, p) {
		return ierr.NewErrorf("unknown ai provider %q", p).
			WithHint("ai.provider (FLEXPRICE_AI_PROVIDER) is openrouter or openai").
			WithReportableDetails(map[string]any{"allowed": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

type AIProvider string

const (
	AIProviderOpenRouter AIProvider = "openrouter"
	AIProviderOpenAI     AIProvider = "openai"
)
