package service

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// unrecordedSend is a mailbox email that Nylas accepted but whose thread could not be recorded.
type unrecordedSend struct {
	logID, tenantID, environmentID string
}

// unmatchedThread is what the database holds about a grant's provider thread that had no dunning thread, all read in
// one statement so a send committing in between cannot hide.
type unmatchedThread struct {
	threadVisible bool            // the thread was recorded after the first lookup
	unrecorded    *unrecordedSend // the sent email whose recording failed, when exactly one
	sendActive    bool            // a send from the grant's mailbox may be out and is not yet recorded
}

// matchUnrecordedSend places a message whose provider thread has no dunning thread, from one snapshot: a thread
// recorded since the first lookup is matched, one whose recording failed is rebuilt from its email, and a send that
// may be out unrecorded gets a retryable error so Nylas redelivers. Other mail is ignored.
func (s *reminderService) matchUnrecordedSend(ctx context.Context, grantID, providerThreadID string) (*threadMatch, error) {
	state, err := s.unmatchedThreadState(ctx, s.EncryptionService.Hash(grantID), providerThreadID)
	if err != nil {
		return nil, err
	}
	switch {
	case state.threadVisible:
		return s.findNylasThread(ctx, grantID, providerThreadID)
	case state.unrecorded != nil:
		u := state.unrecorded
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, u.tenantID), u.environmentID)
		if err := s.recoverMailboxThread(envCtx, grantID, u.logID); err != nil {
			return nil, err
		}
		return s.findNylasThread(ctx, grantID, providerThreadID)
	case state.sendActive:
		return nil, ierr.NewError("mailbox send is still being recorded").
			WithHint("The message may answer an email that is still being recorded; deliver it again shortly").
			Mark(ierr.ErrServiceUnavailable)
	}
	return nil, nil
}

// unmatchedThreadState reads the thread, failed-recording marks and in-progress sends of the grant's mailboxes in one
// statement. A queued email with a stamped key may be out unrecorded: the stamp is committed before each send and
// cleared by a 429. Each lookup is tenant-scoped and served by a partial index, so ordinary mail never scans.
func (s *reminderService) unmatchedThreadState(ctx context.Context, grantHash, providerThreadID string) (*unmatchedThread, error) {
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		WITH conns AS (
			SELECT id, tenant_id, environment_id FROM connections
			WHERE provider_type = 'nylas' AND status = 'published' AND metadata->>'grant_hash' = $2
		)
		SELECT
			EXISTS (
				SELECT 1 FROM email_threads t JOIN conns c
				  ON t.tenant_id = c.tenant_id AND t.environment_id = c.environment_id AND t.connection_id = c.id
				WHERE t.provider = 'nylas' AND t.provider_thread_id = $1 AND t.status = 'published'),
			COALESCE((
				SELECT json_agg(json_build_array(l.id, l.tenant_id, l.environment_id)) FROM (
					SELECT l.id, l.tenant_id, l.environment_id FROM email_logs l JOIN conns c
					  ON l.tenant_id = c.tenant_id AND l.environment_id = c.environment_id AND l.metadata->>'nylas_connection_id' = c.id
					WHERE (l.metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL
					  AND l.metadata->>'nylas_unrecorded_thread' = $1 AND l.provider = 'nylas' AND l.status = 'published'
					LIMIT 2) l), '[]'),
			EXISTS (
				SELECT 1 FROM email_logs l JOIN conns c
				  ON l.tenant_id = c.tenant_id AND l.environment_id = c.environment_id AND l.metadata->>'nylas_connection_id' = c.id
				WHERE ((l.delivery_status)::text = 'queued'::text) AND l.provider = 'nylas' AND l.status = 'published'
				  AND COALESCE(l.metadata->>'nylas_key_first_used_at', '') <> '')`,
		providerThreadID, grantHash)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var state unmatchedThread
	var marked []byte
	if rows.Next() {
		if err := rows.Scan(&state.threadVisible, &marked, &state.sendActive); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	var found [][3]string
	if err := json.Unmarshal(marked, &found); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	// Two marked emails for one provider thread cannot be placed safely, as in findNylasThread.
	if len(found) == 1 {
		state.unrecorded = &unrecordedSend{logID: found[0][0], tenantID: found[0][1], environmentID: found[0][2]}
	}
	return &state, nil
}

// recoverMailboxThread records the case, thread and first message of a sent mailbox email whose recording failed,
// from the copy of the message in the mailbox. The provider read happens before the transaction; under the log's
// lock the thread is recorded once, and the mark is cleared so later messages match the thread directly.
func (s *reminderService) recoverMailboxThread(ctx context.Context, grantID, logID string) error {
	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return err
	}
	sent, err := client.GetMessage(ctx, grantID, lo.FromPtr(e.ProviderMessageID))
	if err != nil {
		return err
	}
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}
		providerThreadID := cur.Metadata[emailMetaUnrecordedThread]
		if providerThreadID == "" {
			return nil // Another delivery of the message recovered it first.
		}
		sentAt := lo.FromPtr(cur.SentAt)
		caseID, err := upsertCollectionCase(txCtx, s.ServiceParams, cur.EntityID, sentAt)
		if err != nil {
			return err
		}
		threadID, err := upsertEmailThread(txCtx, s.ServiceParams, caseID, cur.Metadata[emailMetaNylasConnectionID], providerThreadID, cur.Subject, sentAt)
		if err != nil {
			return err
		}
		row := nylasMessageRow(threadID, sent)
		row.Direction, row.SentAt = "outbound", sentAt
		messageID, _, err := insertEmailMessage(txCtx, s.ServiceParams, row)
		if err != nil {
			return err
		}
		next := emaillog.NewEmailLogBuilder(cur).
			WithMetadata("email_thread_id", threadID).
			WithMetadata("email_message_id", messageID).
			Build()
		delete(next.Metadata, emailMetaUnrecordedThread)
		return s.EmailLogRepo.Update(txCtx, next)
	})
	if err == nil {
		s.Logger.Info(ctx, "recorded the thread of a sent mailbox email from a later message", "email_log_id", logID)
	}
	return err
}
