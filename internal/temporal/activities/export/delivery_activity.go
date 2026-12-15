package export

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/task"
	"github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/email"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

const (
	defaultMaxEmailsPerHour = 200
	maxExportNameLen        = 120
	emailCounterTTL         = 2 * time.Hour
	emailSentTTL            = 25 * time.Hour
	emailDecisionLimited    = "rate_limited"
	emailDecisionAdmitted   = "admitted"
)

// EmailSendAttempts bounds SendExportEmails retries.
const EmailSendAttempts = 3

type emailSender interface {
	Send(ctx context.Context, msg email.OutboundEmail) (email.SendResult, error)
}

type userLookup interface {
	GetByEmail(ctx context.Context, email string) (*user.User, error)
}

type emailCounter interface {
	IsEnabled() bool
	Get(ctx context.Context, key string) (interface{}, bool)
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	TrySetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error)
}

// DeliveryActivity sends emails, records deliveries.
type DeliveryActivity struct {
	sender   emailSender
	users    userLookup
	counter  emailCounter
	taskRepo task.Repository
	cfg      *config.Configuration
	logger   *logger.Logger
	uncapped sync.Once
}

func NewDeliveryActivity(
	sender emailSender,
	users userLookup,
	counter emailCounter,
	taskRepo task.Repository,
	cfg *config.Configuration,
	logger *logger.Logger,
) *DeliveryActivity {
	return &DeliveryActivity{sender: sender, users: users, counter: counter, taskRepo: taskRepo, cfg: cfg, logger: logger}
}

type SendExportEmailsInput struct {
	TaskID          string
	ScheduledTaskID string
	TenantID        string
	EnvID           string
	ExportName      string
	EntityType      types.ScheduledTaskEntityType
	Interval        types.ScheduledTaskInterval
	Recipients      []string
	RunStatus       types.TaskStatus
	WindowStart     time.Time
	WindowEnd       time.Time
	RecordCount     int
	// FileDelivered is true when the file was written.
	FileDelivered bool
	Destinations  []DestinationOutcome
}

// DestinationOutcome is one file destination's result.
type DestinationOutcome struct {
	Target string
	Status string
}

// SendExportEmailsOutput holds one delivery per recipient.
type SendExportEmailsOutput struct {
	Deliveries []types.ExportDelivery
}

// SendExportEmails reports per-recipient failures as results.
// Temporary send failures retry the activity until the last attempt.
func (a *DeliveryActivity) SendExportEmails(ctx context.Context, in SendExportEmailsInput) (*SendExportEmailsOutput, error) {
	out := &SendExportEmailsOutput{}
	if !in.Interval.SupportsEmail() {
		return out, nil
	}
	record := func(addr, status, detail string) {
		out.Deliveries = append(out.Deliveries, types.ExportDelivery{
			Type:   types.ExportDeliveryTypeEmail,
			Target: email.MaskAddress(addr),
			Status: status,
			Detail: detail,
			At:     clock.Now(),
		})
	}

	if in.TenantID == "" {
		for _, addr := range in.Recipients {
			record(addr, types.ExportDeliveryStatusFailed, "tenant missing")
		}
		return out, nil
	}
	ctx = types.SetTenantID(ctx, in.TenantID)
	ctx = types.SetEnvironmentID(ctx, in.EnvID)

	content, err := a.compose(in)
	if err != nil {
		return nil, err
	}
	limit := int64(a.cfg.Exports.MaxEmailsPerHour)
	if limit <= 0 {
		limit = defaultMaxEmailsPerHour
	}

	retry := false
	for _, addr := range in.Recipients {
		if !a.cfg.ExportEmailAvailable() {
			record(addr, types.ExportDeliveryStatusSkipped, "email not configured")
			continue
		}
		if _, err := a.users.GetByEmail(ctx, addr); err != nil {
			if ierr.IsNotFound(err) {
				record(addr, types.ExportDeliveryStatusSkipped, "not a tenant user")
			} else {
				a.logger.Error(ctx, "export email user lookup failed", "error", "user lookup failed", "task_id", in.TaskID, "recipient", email.MaskAddress(addr))
				record(addr, types.ExportDeliveryStatusFailed, "user lookup failed")
			}
			continue
		}
		if a.counter != nil && a.counter.IsEnabled() {
			decision, err := a.admit(ctx, in, addr, limit)
			if err != nil {
				a.logger.Error(ctx, "export email rate limit check failed", "error", err, "task_id", in.TaskID)
				record(addr, types.ExportDeliveryStatusFailed, "rate limit check failed")
				continue
			}
			if decision == emailDecisionLimited {
				record(addr, types.ExportDeliveryStatusRateLimited, "")
				continue
			}
		} else {
			a.uncapped.Do(func() {
				a.logger.Error(ctx, "export email cap not enforced", "error", "redis cache unavailable")
			})
		}

		sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, err := a.sender.Send(sendCtx, email.OutboundEmail{
			IdempotencyKey: idempotencyKey(in.TaskID, addr),
			From:           a.cfg.ExportEmailSender(),
			ReplyTo:        a.cfg.Email.ReplyTo,
			To:             []string{addr},
			Subject:        content.Subject,
			Text:           content.Text,
			HTML:           content.HTML,
		})
		cancel()
		if err != nil {
			a.logger.Error(ctx, "export email send failed", "error", err, "task_id", in.TaskID, "recipient", email.MaskAddress(addr))
			if isTransient(err) && !finalAttempt(ctx) {
				retry = true
			}
			record(addr, types.ExportDeliveryStatusFailed, "send failed")
			continue
		}
		record(addr, types.ExportDeliveryStatusDelivered, "")
	}
	if retry {
		return nil, ierr.NewError("export email send failed temporarily").
			WithHint("Email delivery will be retried").
			Mark(ierr.ErrServiceUnavailable)
	}
	return out, nil
}

// Resends are deduped by the idempotency key.
func isTransient(err error) bool {
	return ierr.IsTooManyRequests(err) || ierr.IsServiceUnavailable(err)
}

func finalAttempt(ctx context.Context) bool {
	if !activity.IsActivity(ctx) {
		return true
	}
	return activity.GetInfo(ctx).Attempt >= EmailSendAttempts
}

// Retries reuse the stored cap decision.
func (a *DeliveryActivity) admit(ctx context.Context, in SendExportEmailsInput, addr string, limit int64) (string, error) {
	marker := sentMarkerKey(in.TaskID, addr)
	if stored, ok := a.counter.Get(ctx, marker); ok {
		if s, _ := stored.(string); s == emailDecisionLimited {
			return emailDecisionLimited, nil
		}
		return emailDecisionAdmitted, nil
	}
	key := fmt.Sprintf("exports:email:%s:%s", in.TenantID, clock.Now().UTC().Format("2006010215"))
	n, err := a.counter.Incr(ctx, key, emailCounterTTL)
	if err != nil {
		return "", err
	}
	decision := emailDecisionAdmitted
	if n > limit {
		decision = emailDecisionLimited
	}
	if _, err := a.counter.TrySetNX(ctx, marker, decision, emailSentTTL); err != nil {
		return "", err
	}
	return decision, nil
}

func (a *DeliveryActivity) compose(in SendExportEmailsInput) (render.Content, error) {
	state := "failed"
	switch {
	case in.RunStatus == types.TaskStatusCompleted && len(failedTargets(in.Destinations)) > 0:
		state = "partial"
	case in.RunStatus == types.TaskStatusCompleted:
		state = "completed"
	case in.FileDelivered:
		state = "delivered"
	}
	link := fmt.Sprintf("%s/exports/%s/runs/%s?env=%s",
		strings.TrimRight(a.cfg.Exports.ConsoleBaseURL, "/"), in.ScheduledTaskID, url.PathEscape(in.TaskID), in.EnvID)

	return render.ExportRunEmail(render.ExportRun{
		Merchant:    "Flexprice",
		Name:        exportLabel(in),
		State:       state,
		WindowStart: in.WindowStart,
		WindowEnd:   in.WindowEnd,
		Rows:        in.RecordCount,
		Summary:     destinationSummary(in.Destinations),
		ViewURL:     link,
	})
}

func destinationSummary(outcomes []DestinationOutcome) string {
	if len(outcomes) < 2 {
		return ""
	}

	failed := failedTargets(outcomes)
	summary := fmt.Sprintf("Delivered to %d of %d destinations", len(outcomes)-len(failed), len(outcomes))
	if len(failed) == 0 {
		return summary
	}
	return summary + ". Failed: " + strings.Join(failed, ", ")
}

func failedTargets(outcomes []DestinationOutcome) []string {
	if len(outcomes) < 2 {
		return nil
	}

	var failed []string
	for _, o := range outcomes {
		if o.Status != types.ExportDeliveryStatusDelivered {
			failed = append(failed, sanitizeName(o.Target))
		}
	}
	return failed
}

func exportLabel(in SendExportEmailsInput) string {
	if name := sanitizeName(in.ExportName); name != "" {
		return name
	}
	return sanitizeName(string(in.EntityType))
}

func sanitizeName(name string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if r := []rune(clean); len(r) > maxExportNameLen {
		clean = string(r[:maxExportNameLen])
	}
	return clean
}

func recipientDigest(recipient string) string {
	sum := sha256.Sum256([]byte(recipient))
	return hex.EncodeToString(sum[:])[:16]
}

func idempotencyKey(taskID, recipient string) string {
	return "exports-" + taskID + "-" + recipientDigest(recipient)
}

func sentMarkerKey(taskID, recipient string) string {
	return "exports:email:sent:" + taskID + ":" + recipientDigest(recipient)
}

type RecordDeliveriesInput struct {
	TaskID     string
	TenantID   string
	EnvID      string
	Deliveries []types.ExportDelivery
}

func (a *DeliveryActivity) RecordDeliveries(ctx context.Context, in RecordDeliveriesInput) error {
	ctx = types.SetTenantID(ctx, in.TenantID)
	ctx = types.SetEnvironmentID(ctx, in.EnvID)

	userID := types.GetUserID(ctx)
	if userID == "" {
		userID = types.DefaultUserID
	}
	ctx = types.SetUserID(ctx, userID)

	if err := a.taskRepo.SetTaskMetadataKey(ctx, in.TaskID, "deliveries", in.Deliveries); err != nil {
		a.logger.Error(ctx, "failed to record deliveries", "error", err, "task_id", in.TaskID)
		return ierr.WithError(err).WithHint("Failed to record deliveries").Mark(ierr.ErrDatabase)
	}
	return nil
}
