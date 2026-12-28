package collections

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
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

	resp := &dto.EmailThreadsResponse{Threads: make([]*dto.EmailThreadResponse, 0, len(threads))}
	for _, t := range threads {
		thread := &dto.EmailThreadResponse{
			ID: t.thread.ID, Provider: string(t.thread.Provider), Status: string(t.thread.ThreadStatus),
			Subject: lo.FromPtr(t.thread.Subject), LastMessageAt: t.thread.LastMessageAt,
			Messages: make([]*dto.EmailMessageResponse, 0, len(t.messages)),
		}
		// A sent email's From may carry a display name, which the thread shows apart.
		for _, m := range t.messages {
			thread.Messages = append(thread.Messages, &dto.EmailMessageResponse{
				ID: m.ID, Direction: string(m.Direction), FromAddress: service.BareAddress(m.FromAddress), FromName: lo.FromPtr(m.FromName),
				ToAddresses: m.ToAddresses, Subject: m.Subject, BodyText: lo.FromPtr(m.BodyText), SentAt: m.SentAt, Attachments: m.Attachments,
			})
		}

		resp.Threads = append(resp.Threads, thread)
	}

	return resp, nil
}
