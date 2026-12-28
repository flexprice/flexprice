package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *reminderService) ListThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	threads, err := listInvoiceThreads(ctx, s.ServiceParams, invoiceID)
	if err != nil {
		return nil, err
	}

	readings, err := messageReadings(ctx, s.ServiceParams, invoiceID)
	if err != nil {
		return nil, err
	}

	resp := &dto.EmailThreadsResponse{Threads: make([]*dto.EmailThreadResponse, 0, len(threads))}
	for _, t := range threads {
		thread := threadResponse(t.thread)
		for _, m := range t.messages {
			msg := messageResponse(m)
			if m.Direction == types.EmailDirectionInbound {
				msg.Suggestion = dto.NewSuggestionResponse(readings[m.ID])
			}
			thread.Messages = append(thread.Messages, msg)
		}
		resp.Threads = append(resp.Threads, thread)
	}
	return resp, nil
}

// threadResponse builds a thread without its messages.
func threadResponse(t *emailthread.EmailThread) *dto.EmailThreadResponse {
	return &dto.EmailThreadResponse{
		ID: t.ID, Provider: string(t.Provider), Status: string(t.ThreadStatus), Subject: lo.FromPtr(t.Subject), LastMessageAt: t.LastMessageAt,
		Messages: []*dto.EmailMessageResponse{},
	}
}

// messageResponse shows a thread message by its email log; a sent email's From may carry a display name, which the
// thread shows apart.
func messageResponse(m *emaillog.EmailLog) *dto.EmailMessageResponse {
	return &dto.EmailMessageResponse{
		ID: m.ID, Direction: string(m.Direction), FromAddress: bareAddress(m.FromAddress), FromName: lo.FromPtr(m.FromName),
		ToAddresses: m.ToAddresses, Subject: m.Subject, BodyText: lo.FromPtr(m.BodyText), SentAt: m.SentAt, Attachments: m.Attachments,
		AutoReply: m.IsAutoReply(),
	}
}
