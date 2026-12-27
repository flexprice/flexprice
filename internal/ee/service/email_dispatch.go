package service

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	// emailAttachmentWait is how long a queued email waits for its attachments before it is sent without them.
	emailAttachmentWait = 10 * time.Minute
	// emailSendDeadline is how long a queued email may wait for the provider before it is marked failed.
	emailSendDeadline = 24 * time.Hour
	// emailDispatchBatchSize is how many queued emails one dispatch run takes.
	emailDispatchBatchSize = 400
	// emailProviderFailureLimit is how many provider outage errors in a row end a dispatch run; high
	// enough that a few emails failing on their own cannot hold up the rest of the queue.
	emailProviderFailureLimit = 20
)

// errAttachmentUnavailable marks an email whose attachment could not be produced this run.
var errAttachmentUnavailable = errors.New("email attachment unavailable")

// EmailDispatchResult counts what one dispatch run did with the emails it took.
type EmailDispatchResult struct {
	Sent     int
	Failed   int
	Skipped  int
	Deferred int
}

// deliveryOutcome is also the outcome label on the email.deliveries metric.
type deliveryOutcome string

const (
	deliverySent     deliveryOutcome = "sent"
	deliveryFailed   deliveryOutcome = "failed"
	deliverySkipped  deliveryOutcome = "skipped"
	deliveryDeferred deliveryOutcome = "deferred"
	// deliveryProviderDown counts toward ending the run; deliveryRateLimited ends it at once.
	deliveryProviderDown deliveryOutcome = "provider_down"
	deliveryRateLimited  deliveryOutcome = "rate_limited"
)

// DispatchEmails sends queued emails from every environment, taking one email from each environment in
// turn. An email that cannot be sent now stays queued for the next run.
func (s *emailNotificationService) DispatchEmails(ctx context.Context) (*EmailDispatchResult, error) {
	res := &EmailDispatchResult{}
	// Threads of sent mailbox emails whose reading from the mailbox has not finished yet; none for most runs.
	(&reminderService{ServiceParams: s.ServiceParams}).reconcileMarkedMailboxEmails(ctx)
	// Console replies whose request stopped mid-send; none for most runs.
	(&reminderService{ServiceParams: s.ServiceParams}).settleStalledConsoleReplies(ctx)
	// Promises past their grace, so the reminders they held are queued again; none for most runs.
	(&reminderService{ServiceParams: s.ServiceParams}).sweepBrokenPromises(ctx)
	if !s.Config.Email.IsProviderConfigured() {
		return res, nil
	}

	envs, err := s.EmailLogRepo.ListEnvironmentsWithQueuedEmails(ctx)
	if err != nil {
		return nil, err
	}
	queues := make([][]*emaillog.EmailLog, 0, len(envs))
	for _, env := range envs {
		queued, err := s.queuedForDispatch(types.WithForceWriter(envContext(ctx, env.TenantID, env.EnvironmentID)), emailDispatchBatchSize)
		if err != nil {
			return nil, err
		}
		queues = append(queues, queued)
	}

	providerFailures := 0
	for _, e := range takeTurns(queues, emailDispatchBatchSize) {
		envCtx := envContext(ctx, e.TenantID, e.EnvironmentID)
		outcome := s.dispatchOne(envCtx, e)
		metrics.RecordCounter(envCtx, metrics.EmailDeliveries, 1, metrics.L(metrics.KeyOutcome, string(outcome)))
		switch outcome {
		case deliverySent:
			res.Sent++
			providerFailures = 0
		case deliveryFailed:
			res.Failed++
		case deliverySkipped:
			res.Skipped++
		case deliveryDeferred:
			res.Deferred++
		case deliveryProviderDown:
			res.Deferred++
			providerFailures++
			if providerFailures >= emailProviderFailureLimit {
				s.Logger.Info(ctx, "email dispatch stopped: provider unavailable", "sent", res.Sent)
				return res, nil
			}
		case deliveryRateLimited:
			res.Deferred++
			s.Logger.Info(ctx, "email dispatch stopped: provider rate limit reached", "sent", res.Sent)
			return res, nil
		}
	}
	return res, nil
}

// dispatchOne sends one queued email, skips it once the environment has turned emails off, gives up on
// it past the send deadline, or leaves it queued.
func (s *emailNotificationService) dispatchOne(ctx context.Context, e *emaillog.EmailLog) deliveryOutcome {
	cfg, err := GetSetting[types.EmailNotificationConfig](NewSettingsService(s.ServiceParams).(*settingsService), ctx, types.SettingKeyEmailNotificationConfig)
	if err != nil {
		s.Logger.Error(ctx, "failed to read email settings", "error", err, "email_log_id", e.ID)
		return deliveryDeferred
	}
	if !cfg.Enabled {
		if err := s.skipQueued(ctx, e.ID, "Emails were turned off for this environment before this email was sent"); err != nil {
			s.Logger.Error(ctx, "failed to skip queued email", "error", err, "email_log_id", e.ID)
			return deliveryDeferred
		}
		return deliverySkipped
	}

	age := clock.Now().Sub(e.CreatedAt)
	if age >= emailSendDeadline {
		if err := s.MarkEmailFailed(ctx, e.ID, "The email could not be sent within 24 hours"); err != nil {
			s.Logger.Error(ctx, "failed to mark expired email failed", "error", err, "email_log_id", e.ID)
			return deliveryDeferred
		}
		return deliveryFailed
	}

	err = s.DeliverEmail(ctx, e.ID, age >= emailAttachmentWait)
	outcome := classifyDelivery(err)
	if outcome == deliveryDeferred && !errors.Is(err, errMailboxBackoff) && !errors.Is(err, errSenderSwitched) {
		s.Logger.Error(ctx, "email delivery deferred", "error", err, "email_log_id", e.ID)
	}
	return outcome
}

// skipQueued records that a queued email will not be sent.
func (s *emailNotificationService) skipQueued(ctx context.Context, emailLogID string, reason string) error {
	return s.transition(ctx, emailLogID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if !cur.DeliveryStatus.CanMoveTo(types.EmailDeliveryStatusSkipped) {
			return nil
		}
		return emaillog.NewEmailLogBuilder(cur).
			WithDeliveryStatus(types.EmailDeliveryStatusSkipped).
			WithStatusReason(reason).
			Build()
	})
}

// classifyDelivery maps DeliverEmail's result to what the dispatch run does next.
func classifyDelivery(err error) deliveryOutcome {
	switch {
	case err == nil:
		return deliverySent
	case ierr.IsValidation(err):
		return deliveryFailed
	case errors.Is(err, errAttachmentUnavailable), errors.Is(err, errMailboxBackoff), errors.Is(err, errSenderSwitched):
		return deliveryDeferred
	case ierr.IsTooManyRequests(err):
		return deliveryRateLimited
	case ierr.IsServiceUnavailable(err):
		return deliveryProviderDown
	default:
		return deliveryDeferred
	}
}

// takeTurns takes one email from each queue in turn, up to limit emails.
func takeTurns(queues [][]*emaillog.EmailLog, limit int) []*emaillog.EmailLog {
	out := make([]*emaillog.EmailLog, 0, limit)
	for round := 0; len(out) < limit; round++ {
		took := false
		for _, q := range queues {
			if round < len(q) && len(out) < limit {
				out = append(out, q[round])
				took = true
			}
		}
		if !took {
			break
		}
	}
	return out
}

func envContext(ctx context.Context, tenantID, environmentID string) context.Context {
	return types.SetEnvironmentID(types.SetTenantID(ctx, tenantID), environmentID)
}
