package service

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *reminderService) ListThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	rows, err := s.DB.Reader(ctx).QueryContext(ctx, `
		SELECT t.id, t.provider, t.subject, t.thread_status, t.last_message_at, t.metadata->'ferry',
		       m.id, m.direction, m.from_address, m.headers->>'from_name', m.to_addresses, m.subject, m.body_text, m.quoted_text, m.sent_at, m.headers->'attachments'
		FROM email_threads t
	LEFT JOIN email_messages m ON m.thread_id = t.id AND m.status = 'published'
	WHERE t.invoice_id = $1 AND t.tenant_id = $2 AND t.environment_id = $3
	  AND t.status = 'published'
	ORDER BY t.last_message_at DESC NULLS LAST, m.sent_at ASC NULLS LAST, m.created_at ASC`,
		invoiceID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list email threads").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	resp := &dto.EmailThreadsResponse{Threads: []dto.EmailThreadResponse{}}
	threadIndexes := make(map[string]int)
	for rows.Next() {
		var threadID, provider, threadStatus string
		var threadSubject sql.NullString
		var lastMessageAt sql.NullTime
		var messageID, direction, fromAddress, fromName, messageSubject, bodyText, quotedText sql.NullString
		var insight []byte
		var toAddresses []byte
		var sentAt sql.NullTime
		var attachments []byte
		if err := rows.Scan(&threadID, &provider, &threadSubject, &threadStatus, &lastMessageAt, &insight,
			&messageID, &direction, &fromAddress, &fromName, &toAddresses, &messageSubject, &bodyText, &quotedText, &sentAt, &attachments); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to read email threads").Mark(ierr.ErrDatabase)
		}

		threadIndex, ok := threadIndexes[threadID]
		if !ok {
			threadIndexes[threadID] = len(resp.Threads)
			resp.Threads = append(resp.Threads, threadResponse(threadID, provider, threadStatus, threadSubject, lastMessageAt, insight))
			threadIndex = len(resp.Threads) - 1
		}
		if !messageID.Valid {
			continue
		}

		// A NULL column reads as its zero value: sql.NullString.String is "" when not valid.
		message := dto.EmailMessageResponse{
			ID: messageID.String, Direction: direction.String, FromAddress: fromAddress.String, FromName: fromName.String,
			Subject: messageSubject.String, BodyText: bodyText.String, QuotedText: quotedText.String,
		}
		if len(toAddresses) > 0 {
			if err := json.Unmarshal(toAddresses, &message.ToAddresses); err != nil {
				return nil, ierr.WithError(err).WithHint("Failed to read email message recipients").Mark(ierr.ErrDatabase)
			}
		}
		if sentAt.Valid {
			message.SentAt = &sentAt.Time
		}
		if len(attachments) > 0 {
			if err := json.Unmarshal(attachments, &message.Attachments); err != nil {
				return nil, ierr.WithError(err).WithHint("Failed to read email message attachments").Mark(ierr.ErrDatabase)
			}
		}
		resp.Threads[threadIndex].Messages = append(resp.Threads[threadIndex].Messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list email threads").Mark(ierr.ErrDatabase)
	}
	return resp, nil
}

// threadResponse builds a thread from its row; an unreadable reading is left out rather than failing the list.
func threadResponse(id, provider, status string, subject sql.NullString, lastMessageAt sql.NullTime, insight []byte) dto.EmailThreadResponse {
	thread := dto.EmailThreadResponse{ID: id, Provider: provider, Status: status, Subject: subject.String, Messages: []dto.EmailMessageResponse{}}
	if lastMessageAt.Valid {
		thread.LastMessageAt = &lastMessageAt.Time
	}
	if len(insight) > 0 {
		var read types.ReplyInsight
		if json.Unmarshal(insight, &read) == nil {
			thread.Insight = &read
		}
	}
	return thread
}
