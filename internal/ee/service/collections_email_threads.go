package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/samber/lo"
)

func (s *reminderService) ListThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	threads, err := s.EmailThreadRepo.ListByInvoice(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	resp := &dto.EmailThreadsResponse{Threads: make([]dto.EmailThreadResponse, 0, len(threads))}
	for _, t := range threads {
		thread := threadResponse(t.Thread)
		for _, m := range t.Messages {
			thread.Messages = append(thread.Messages, messageResponse(m))
		}
		resp.Threads = append(resp.Threads, thread)
	}
	return resp, nil
}

// threadResponse builds a thread without its messages.
func threadResponse(t *emailthread.EmailThread) dto.EmailThreadResponse {
	return dto.EmailThreadResponse{
		ID: t.ID, Provider: t.Provider, Status: t.ThreadStatus, Subject: lo.FromPtr(t.Subject), LastMessageAt: t.LastMessageAt,
		Messages: []dto.EmailMessageResponse{},
	}
}

func messageResponse(m *emailthread.EmailMessage) dto.EmailMessageResponse {
	return dto.EmailMessageResponse{
		ID: m.ID, Direction: m.Direction, FromAddress: m.FromAddress, FromName: m.FromName, ToAddresses: m.ToAddresses,
		Subject: m.Subject, BodyText: m.BodyText, SentAt: lo.ToPtr(m.SentAt), Attachments: m.Attachments,
	}
}
