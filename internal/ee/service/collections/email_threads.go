package collections

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
)

func (s *reminderService) ListThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	// An invoice outside the caller's tenant and environment is not found, rather than read as having no threads.
	if _, err := s.InvoiceRepo.Get(ctx, invoiceID); err != nil {
		return nil, err
	}

	return service.NewEmailThreadService(s.ServiceParams).ListInvoiceThreads(ctx, invoiceID)
}

func (s *reminderService) ReplyToThread(ctx context.Context, invoiceID, threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (*dto.EmailMessageResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	return service.NewEmailThreadService(s.ServiceParams).ReplyToThread(ctx, invoiceID, threadID, idempotencyKey, req)
}
