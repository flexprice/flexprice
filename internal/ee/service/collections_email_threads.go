package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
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
			message, err := messageResponse(m)
			if err != nil {
				return nil, err
			}
			thread.Messages = append(thread.Messages, message)
		}
		resp.Threads = append(resp.Threads, thread)
	}
	return resp, nil
}

// threadResponse builds a thread without its messages; an unreadable reading is left out rather than failing the list.
func threadResponse(t *emailthread.EmailThread) dto.EmailThreadResponse {
	return dto.EmailThreadResponse{
		ID: t.ID, Provider: t.Provider, Status: t.ThreadStatus, Subject: lo.FromPtr(t.Subject), LastMessageAt: t.LastMessageAt,
		Insight: t.Insight(), Messages: []dto.EmailMessageResponse{},
	}
}

func messageResponse(m *emailthread.EmailMessage) (dto.EmailMessageResponse, error) {
	attachments, err := m.Attachments()
	if err != nil {
		return dto.EmailMessageResponse{}, ierr.WithError(err).WithHint("Failed to read email message attachments").Mark(ierr.ErrDatabase)
	}
	return dto.EmailMessageResponse{
		ID: m.ID, Direction: m.Direction, FromAddress: m.FromAddress, FromName: m.FromName(), ToAddresses: m.ToAddresses,
		Subject: m.Subject, BodyText: m.BodyText, QuotedText: m.QuotedText, SentAt: m.SentAt, Attachments: attachments,
	}, nil
}
