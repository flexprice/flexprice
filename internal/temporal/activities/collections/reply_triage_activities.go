package collections

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

const errTypeReplyTriage = "ReplyTriageError"

type ReplyTriageActivities struct {
	replies service.ReplyTriageService
}

func NewReplyTriageActivities(replies service.ReplyTriageService) *ReplyTriageActivities {
	return &ReplyTriageActivities{replies: replies}
}

// SuggestReply reads the reply with Ferry. A malformed answer or a refused request fails alike on a retry, so it
// goes straight to the fallback.
func (a *ReplyTriageActivities) SuggestReply(ctx context.Context, input models.ReplyTriageWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeReplyTriage, err)
	}
	err := a.replies.SuggestReply(scoped(ctx, input), input.EmailLogID)
	if ierr.IsInvalidOperation(err) || ierr.IsValidation(err) {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeReplyTriage, err)
	}
	return err
}

func (a *ReplyTriageActivities) RecordReplyFallback(ctx context.Context, input models.ReplyTriageWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeReplyTriage, err)
	}
	return a.replies.RecordReplyFallback(scoped(ctx, input), input.EmailLogID)
}

func scoped(ctx context.Context, input models.ReplyTriageWorkflowInput) context.Context {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, input.TenantID), input.EnvironmentID)
	return types.WithForceWriter(ctx)
}
