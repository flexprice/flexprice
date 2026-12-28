package service

import (
	"context"
	"reflect"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/promise"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// TriageReply settles one reading of a customer reply. Lock order: the suggestion row, then the invoice's
// conversation lock, then (for a promise) the invoice row and its promises; recording a reading locks the pending
// rows before the conversation lock too. The guard is review_status = pending read under the row lock: a second
// decision gets 409. The reply is sent after commit through the console reply path, keyed by the suggestion id.
func (s *reminderService) TriageReply(ctx context.Context, invoiceID string, req *dto.TriageReplyRequest) (*dto.TriageReplyResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var reviewed *suggestion.StoredSuggestion
	var created []*promise.Promise
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		sug, err := s.pendingReading(txCtx, invoiceID, req.SuggestionID)
		if err != nil {
			return err
		}
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, invoiceID); err != nil {
			return err
		}
		reviewed = sug.NewReview(req.Decision.ReviewStatus(), reviewedPayload(sug, req), types.GetUserID(txCtx), clock.Now())
		if req.SendReply && strings.TrimSpace(reviewed.EffectivePayload().DraftReply.Body) == "" {
			return ierr.NewError("empty reply").WithHint("The reply to send is empty. Write it in edited_draft_body.").Mark(ierr.ErrValidation)
		}
		if err := s.SuggestionRepo.Update(txCtx, reviewed); err != nil {
			return err
		}
		if req.Decision == types.ReplyTriageReject || reviewed.EffectivePayload().Intent != types.ReplyIntentPromiseToPay {
			return nil
		}
		created, err = s.recordPromises(txCtx, invoiceID, reviewed)
		return err
	})
	if err != nil {
		if req.SendReply && ierr.IsVersionConflict(err) {
			return s.retryTriageSend(ctx, invoiceID, req, err)
		}
		return nil, err
	}
	resp := &dto.TriageReplyResponse{Suggestion: dto.NewSuggestionResponse(reviewed), Promises: dto.NewPromiseResponses(created)}
	if req.SendReply {
		if resp.ReplyEmailLogID, err = s.sendTriageReply(ctx, invoiceID, reviewed, req); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// retryTriageSend resends the reply of a decision already saved when its send failed. Guard (retry-same-decision):
// only the same operator repeating the same decision may resend; anything else keeps conflict. The send is keyed by
// the suggestion id, so a reply that did go out is replayed, not sent twice.
func (s *reminderService) retryTriageSend(ctx context.Context, invoiceID string, req *dto.TriageReplyRequest, conflict error) (*dto.TriageReplyResponse, error) {
	sug, err := s.SuggestionRepo.Get(ctx, req.SuggestionID)
	if err != nil {
		return nil, err
	}
	if sug.EntityID != invoiceID || !sameDecision(ctx, sug, req) {
		return nil, conflict
	}
	resp := &dto.TriageReplyResponse{Suggestion: dto.NewSuggestionResponse(sug), Promises: dto.NewPromiseResponses(nil)}
	if resp.ReplyEmailLogID, err = s.sendTriageReply(ctx, invoiceID, sug, req); err != nil {
		return nil, err
	}
	return resp, nil
}

// sameDecision reports whether req, by the current operator, is the decision already saved on sug.
func sameDecision(ctx context.Context, sug *suggestion.StoredSuggestion, req *dto.TriageReplyRequest) bool {
	if sug.ReviewStatus != req.Decision.ReviewStatus() || lo.FromPtr(sug.ReviewedBy) != types.GetUserID(ctx) {
		return false
	}
	want := reviewedPayload(sug, req)
	if want == nil || sug.OverridePayload == nil {
		return want == nil && sug.OverridePayload == nil
	}
	return reflect.DeepEqual(*want, *sug.OverridePayload)
}

// pendingReading locks the invoice's reply reading id and refuses one already settled.
func (s *reminderService) pendingReading(ctx context.Context, invoiceID, id string) (*suggestion.StoredSuggestion, error) {
	sug, err := s.SuggestionRepo.GetForUpdate(ctx, id)
	if err != nil {
		return nil, err
	}
	if sug.EntityType != types.SystemEntityTypeInvoice || sug.EntityID != invoiceID || sug.SuggestionType != types.SuggestionTypeReplyTriage {
		return nil, ierr.NewError("suggestion not found").WithHint("This reply reading was not found for the invoice").Mark(ierr.ErrNotFound)
	}
	if sug.ReviewStatus != types.SuggestionStatusPending {
		return nil, ierr.NewError("suggestion already reviewed").
			WithHint("This reply was already triaged. Reload to see the decision.").
			WithReportableDetails(map[string]any{"suggestion_id": id, "review_status": sug.ReviewStatus}).
			Mark(ierr.ErrVersionConflict)
	}
	return sug, nil
}

// reviewedPayload is what the decision settles on instead of the suggestion, or nil when it keeps it as suggested.
func reviewedPayload(sug *suggestion.StoredSuggestion, req *dto.TriageReplyRequest) *types.ReplyTriagePayload {
	if req.Decision == types.ReplyTriageReject {
		return nil
	}
	if req.Decision == types.ReplyTriageAccept && req.EditedDraftBody == nil {
		return nil
	}
	p := sug.Payload
	if req.EditedPayload != nil {
		p = *req.EditedPayload
	}
	if req.OverrideIntent != nil {
		p.Intent = *req.OverrideIntent
	}
	p.SuggestedAction = p.Intent.SuggestedAction()
	if req.EditedDraftBody != nil {
		p.DraftReply.Body = *req.EditedDraftBody
	}
	if p.Extracted.Tranches == nil {
		p.Extracted.Tranches = []types.PromiseTranche{}
	}
	return &p
}

// sendTriageReply sends the settled draft into the reply's thread, or thread_id, through the console reply path,
// keyed by the suggestion so a retry sends it once. The decision is already saved when this runs.
func (s *reminderService) sendTriageReply(ctx context.Context, invoiceID string, sug *suggestion.StoredSuggestion, req *dto.TriageReplyRequest) (*string, error) {
	threadID := lo.FromPtr(req.ThreadID)
	if threadID == "" {
		msg, err := s.EmailLogRepo.Get(ctx, lo.FromPtr(sug.SourceEmailLogID))
		if err != nil {
			return nil, err
		}
		threadID = lo.FromPtr(msg.EmailThreadID)
	}
	sent, err := s.ReplyToThread(ctx, invoiceID, threadID, sug.ID, &dto.SendEmailThreadReplyRequest{BodyText: sug.EffectivePayload().DraftReply.Body})
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("The decision was saved, but the reply was not sent. Retry the same decision or send it from the conversation.").
			Error() // keeps the send failure's own mark
	}
	return &sent.ID, nil
}
